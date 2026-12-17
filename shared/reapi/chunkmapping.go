// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package reapi

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
)

const (
	// The largest chunk has one byte less than two times the minimum. With the message around it, it must fit in the
	// 4 MiB that gRPC clients and servers accept by default.
	minChunkSize = 2<<20 - 64<<10
	// Blobs below cutSize are never cut.
	cutSize = 2 * minChunkSize

	cutWorkers = 8
	// cutTimeout only ends a cut that hangs.
	cutTimeout = time.Hour

	// maxJoinChunks limits the list that a client can make the server keep. It is enough for a blob of 200 GB.
	maxJoinChunks = 100_000

	digestsPerMessage = 10_000
)

// ChunkIndex finds the chunks of large blobs. An entry does not mean that the blob or its chunks still exist.
type ChunkIndex interface {
	// LookupChunks returns the chunks of a blob in order, or nil if there is no usable entry.
	LookupChunks(ctx context.Context, function re.DigestFunction_Value, hash string) ([]*re.Digest, error)
	// StoreChunks adds or replaces an entry. The caller must have verified that the chunks make up the blob.
	StoreChunks(ctx context.Context, function re.DigestFunction_Value, hash string, chunks []*re.Digest) error
}

// chunksToCut returns the chunks that RepMaxCDC without a horizon makes of d, still without their hashes: all have the
// minimum size, and the last one also takes the rest.
func chunksToCut(d blobDigest) []blobDigest {
	chunks := make([]blobDigest, d.size/minChunkSize)
	for i := range chunks {
		chunks[i] = blobDigest{function: d.function, size: minChunkSize}
	}
	chunks[len(chunks)-1].size += d.size % minChunkSize
	return chunks
}

// isCut tells whether the chunks of d have the sizes that the server cuts itself.
func isCut(d blobDigest, chunks []blobDigest) bool {
	return d.size >= cutSize && slices.EqualFunc(chunks, chunksToCut(d), func(a, b blobDigest) bool { return a.size == b.size })
}

// GetChunkMapping implements ContentAddressableStorageServer. It ignores the chunking function that the client prefers,
// as the protocol allows.
func (s *Server) GetChunkMapping(req *re.GetChunkMappingRequest, stream re.ContentAddressableStorage_GetChunkMappingServer) error {
	if s.chunks == nil {
		return s.UnimplementedContentAddressableStorageServer.GetChunkMapping(req, stream)
	}
	ctx := stream.Context()
	d, err := s.parseDigest(req.DigestFunction, req.BlobDigest)
	if err != nil {
		return err
	}
	_, missing, err := s.findBlobs(ctx, []blobDigest{d})
	if err != nil {
		return toStatus(err)
	}
	if len(missing) > 0 {
		return status.Errorf(codes.NotFound, "no blob %s of %d bytes", d.hash, d.size)
	}
	chunks := []blobDigest{d}
	if d.size >= cutSize {
		if chunks, err = s.chunksOf(ctx, d); err != nil {
			return toStatus(err)
		}
	}
	function := re.ChunkingFunction_REP_MAX_CDC
	for part := range slices.Chunk(chunks, digestsPerMessage) {
		if err := stream.Send(&re.GetChunkMappingResponse{ChunkDigests: protoDigests(part), ChunkingFunction: function}); err != nil {
			return err
		}
		function = re.ChunkingFunction_UNKNOWN
	}
	return nil
}

func protoDigests(digests []blobDigest) []*re.Digest {
	protos := make([]*re.Digest, len(digests))
	for i, d := range digests {
		protos[i] = d.proto()
	}
	return protos
}

// chunksOf returns the chunks of d, which the server has as blobs. Concurrent calls for one blob share the work, so it
// does not end when the first caller leaves.
func (s *Server) chunksOf(ctx context.Context, d blobDigest) ([]blobDigest, error) {
	done := s.cuts.DoChan(d.function.String()+"/"+d.hash, func() (any, error) {
		cutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cutTimeout)
		defer cancel()
		chunks, err := s.storedChunks(cutCtx, d)
		if err != nil || chunks != nil {
			return chunks, err
		}
		return s.cut(cutCtx, d)
	})
	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case result := <-done:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.([]blobDigest), nil
	}
}

// storedChunks returns the chunks of d in the index, or nil if there are none, if the server would cut d in another way
// or if a chunk is missing.
func (s *Server) storedChunks(ctx context.Context, d blobDigest) ([]blobDigest, error) {
	stored, err := s.chunks.LookupChunks(ctx, d.function, d.hash)
	if err != nil {
		return nil, fmt.Errorf("failed to look up the chunks of %s: %w", d.hash, err)
	}
	chunks := make([]blobDigest, len(stored))
	for i, c := range stored {
		if chunks[i], err = s.parseDigest(d.function, c); err != nil {
			return nil, nil
		}
	}
	if !isCut(d, chunks) {
		return nil, nil
	}
	_, missing, err := s.findBlobs(ctx, chunks)
	if err != nil || len(missing) > 0 {
		return nil, err
	}
	return chunks, nil
}

// cut stores the chunks of d as blobs and adds them to the index.
func (s *Server) cut(ctx context.Context, d blobDigest) ([]blobDigest, error) {
	chunks := chunksToCut(d)
	cost := int64(min(cutWorkers, len(chunks))) * largeUploadCost
	if err := s.cutBudget.Acquire(ctx, cost); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer s.cutBudget.Release(cost)
	names, err := s.resolve(ctx, []blobDigest{d})
	if err != nil {
		return nil, err
	}
	reader, err := s.openBlob(ctx, names[0], d)
	if err != nil {
		return nil, err
	}
	// The digest tells whether the content is right, so an error of Close does not matter.
	defer func() { _ = reader.Close() }()

	whole := d.newHasher()
	// Concurrent uploads of one object would each store its content, and a file can repeat a chunk.
	var seen sync.Map
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(cutWorkers)
	var readErr error
	for i := range chunks {
		if readErr = gctx.Err(); readErr != nil {
			break
		}
		data := make([]byte, chunks[i].size)
		if _, readErr = io.ReadFull(reader, data); readErr != nil {
			break
		}
		whole.Write(data)
		g.Go(func() error {
			chunks[i].hash = chunks[i].hashOf(data)
			if _, ok := seen.LoadOrStore(chunks[i].hash, true); ok {
				return nil
			}
			return s.putBytes(gctx, chunks[i], data)
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("failed to store the chunks of %s: %w", d.hash, err)
	}
	if readErr != nil {
		return nil, contentError(d, readErr)
	}
	// The reader reports damage at the end of the stored content only here.
	if _, err := io.ReadFull(reader, make([]byte, 1)); !errors.Is(err, io.EOF) {
		return nil, status.Errorf(codes.DataLoss, "the content of %s does not end after %d bytes: %v", d.hash, d.size, err)
	}
	if got := hex.EncodeToString(whole.Sum(nil)); got != d.hash {
		return nil, status.Errorf(codes.DataLoss, "the content of %s has the hash %s", d.hash, got)
	}
	if err := s.chunks.StoreChunks(ctx, d.function, d.hash, protoDigests(chunks)); err != nil {
		return nil, fmt.Errorf("failed to store the list of chunks of %s: %w", d.hash, err)
	}
	return chunks, nil
}

// RegisterChunkMapping implements ContentAddressableStorageServer. It joins the chunks to the whole blob, which ABFS
// clients and action results need.
func (s *Server) RegisterChunkMapping(stream re.ContentAddressableStorage_RegisterChunkMappingServer) error {
	if s.chunks == nil {
		return s.UnimplementedContentAddressableStorageServer.RegisterChunkMapping(stream)
	}
	ctx := stream.Context()
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "no request with a blob digest")
	}
	if err != nil {
		return err
	}
	d, err := s.parseDigest(first.DigestFunction, first.BlobDigest)
	if err != nil {
		return err
	}
	_, missing, err := s.findBlobs(ctx, []blobDigest{d})
	if err != nil {
		return toStatus(err)
	}
	if len(missing) > 0 {
		if err := s.join(stream, first, d); err != nil {
			return err
		}
	} else {
		// Some clients take an answer before the end of their list for an error.
		for err == nil {
			_, err = stream.Recv()
		}
		if !errors.Is(err, io.EOF) {
			return err
		}
	}
	return stream.SendAndClose(&re.RegisterChunkMappingResponse{BlobDigest: d.proto()})
}

// join stores the blob d that the chunks in the requests of stream make up.
func (s *Server) join(stream re.ContentAddressableStorage_RegisterChunkMappingServer, first *re.RegisterChunkMappingRequest, d blobDigest) error {
	ctx := stream.Context()
	chunks, err := s.receiveChunks(stream, first, d)
	if err != nil {
		return err
	}
	// The upload of the joined blob and the chunks that are read ahead.
	cost := largeUploadCost + int64(min(joinWindow, len(chunks)))*cutSize
	if err := s.uploads.Acquire(ctx, cost); err != nil {
		return status.FromContextError(err).Err()
	}
	defer s.uploads.Release(cost)
	names, missing, err := s.findBlobs(ctx, chunks)
	if err != nil {
		return toStatus(err)
	}
	if len(missing) > 0 {
		return status.Errorf(codes.NotFound, "%d chunks of %s are missing, the first is %s", len(missing), d.hash, chunks[missing[0]].hash)
	}

	verified, err := s.putJoined(ctx, d, chunks, names)
	if err != nil {
		return toStatus(err)
	}
	// A list with other cuts is of no use, because GetChunkMapping names RepMaxCDC as its function.
	if !verified || !isCut(d, chunks) {
		return nil
	}
	if err := s.chunks.StoreChunks(ctx, d.function, d.hash, protoDigests(chunks)); err != nil {
		return toStatus(fmt.Errorf("failed to store the list of chunks of %s: %w", d.hash, err))
	}
	return nil
}

// putJoined stores the blob d that chunks make up and tells whether it verified that they do. The store reads nothing if
// another upload was faster.
func (s *Server) putJoined(ctx context.Context, d blobDigest, chunks []blobDigest, names []entities.Hash) (verified bool, err error) {
	var name entities.Hash
	if d.isSHA256() {
		// PutObject needs the Git hash first, so the chunks are read twice.
		hasher := newGitBlobHasher(d.size)
		hashed := newJoinReader(ctx, s, d, chunks, names)
		defer hashed.stop()
		if _, err := io.Copy(hasher, hashed); err != nil {
			return false, err
		}
		name, verified = entities.Hash(hasher.Sum(nil)), true
	} else {
		name = entities.NewHash(d.hash)
	}
	joined := newJoinReader(ctx, s, d, chunks, names)
	defer joined.stop()
	if err := s.putObject(ctx, d, name, joined); err != nil {
		// The reader knows why a join failed; the store only sees a failed read.
		if joinErr := joined.failure(); joinErr != nil {
			return false, joinErr
		}
		return false, err
	}
	return verified || joined.verified.Load(), nil
}

// receiveChunks reads the rest of the requests and returns the chunks of d that they name.
func (s *Server) receiveChunks(stream re.ContentAddressableStorage_RegisterChunkMappingServer, first *re.RegisterChunkMappingRequest, d blobDigest) ([]blobDigest, error) {
	var chunks []blobDigest
	left := d.size
	for req := first; ; {
		if len(chunks)+len(req.ChunkDigests) > maxJoinChunks {
			return nil, status.Errorf(codes.InvalidArgument, "blob %s has more than %d chunks", d.hash, maxJoinChunks)
		}
		for _, c := range req.ChunkDigests {
			chunk, err := s.parseDigest(d.function, c)
			if err != nil {
				return nil, err
			}
			if chunk.size >= cutSize {
				return nil, status.Errorf(codes.InvalidArgument, "chunk %s has %d bytes, the limit is %d", chunk.hash, chunk.size, cutSize-1)
			}
			if chunk.size > left {
				return nil, status.Errorf(codes.InvalidArgument, "the chunks of %s have more than %d bytes", d.hash, d.size)
			}
			left -= chunk.size
			chunks = append(chunks, chunk)
		}
		var err error
		req, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if len(chunks) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "no chunks of %s", d.hash)
	}
	if left > 0 {
		return nil, status.Errorf(codes.InvalidArgument, "the chunks of %s have %d bytes, expected %d", d.hash, d.size-left, d.size)
	}
	return chunks, nil
}
