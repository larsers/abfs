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
	"hash"
	"io"
	"slices"
	"sync"
	"sync/atomic"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
)

const readChunkSize = 256 << 10

var readBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, readChunkSize)
		return &buf
	},
}

// findBlobs returns the names of the blobs in ABFS and the indexes of the digests that the server does not have as a blob
// of that size.
func (s *Server) findBlobs(ctx context.Context, digests []blobDigest) (names []entities.Hash, missing []int, err error) {
	names, err = s.resolve(ctx, digests)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]entities.Hash, 0, len(digests))
	indexes := make([]int, 0, len(digests))
	for i, d := range digests {
		switch {
		case d.isEmpty(): // The empty blob exists in REAPI even if nobody stored it.
		case names[i].IsZero():
			missing = append(missing, i)
		default:
			keys = append(keys, names[i])
			indexes = append(indexes, i)
		}
	}
	if len(keys) == 0 {
		return names, missing, nil
	}
	headers, err := s.server.Headers(ctx, keys)
	if err != nil {
		return nil, nil, err
	}
	if len(headers) != len(keys) {
		return nil, nil, fmt.Errorf("expected %d headers, got %d", len(keys), len(headers))
	}
	for i, h := range headers {
		if !h.IsBlob() || h.Size != digests[indexes[i]].size {
			missing = append(missing, indexes[i])
		}
	}
	slices.Sort(missing)
	return names, missing, nil
}

// FindMissingBlobs implements ContentAddressableStorageServer.
func (s *Server) FindMissingBlobs(ctx context.Context, req *re.FindMissingBlobsRequest) (*re.FindMissingBlobsResponse, error) {
	digests := make([]blobDigest, len(req.BlobDigests))
	for i, d := range req.BlobDigests {
		var err error
		if digests[i], err = s.parseDigest(req.DigestFunction, d); err != nil {
			return nil, err
		}
	}
	_, missing, err := s.findBlobs(ctx, digests)
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &re.FindMissingBlobsResponse{}
	for _, i := range missing {
		resp.MissingBlobDigests = append(resp.MissingBlobDigests, req.BlobDigests[i])
	}
	return resp, nil
}

// openBlob returns a reader for the content of the blob, without the object header. name is what resolve returned for d.
func (s *Server) openBlob(ctx context.Context, name entities.Hash, d blobDigest) (io.ReadCloser, error) {
	if name.IsZero() {
		return nil, entities.NotExistErrf("no blob %s of %d bytes", d.hash, d.size)
	}
	reader, err := s.server.GetObject(ctx, name)
	if err != nil {
		return nil, err
	}
	objType, size, err := objects.ReadHeader(reader)
	if err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("failed to read the header of %s: %w", d.hash, err)
	}
	if objType != string(entities.ObjectTypeBlob) || size != d.size {
		_ = reader.Close()
		return nil, entities.NotExistErrf("%s is a %s of %d bytes, not a blob of %d bytes", d.hash, objType, size, d.size)
	}
	return reader, nil
}

// Read implements ByteStreamServer.
func (s *Server) Read(req *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) (retErr error) {
	d, err := s.parseReadResource(req.ResourceName)
	if err != nil {
		return err
	}
	if req.ReadOffset < 0 || req.ReadOffset > d.size {
		return status.Errorf(codes.OutOfRange, "read offset %d is outside of blob %s of %d bytes", req.ReadOffset, d.hash, d.size)
	}
	if req.ReadLimit < 0 {
		return status.Errorf(codes.InvalidArgument, "negative read limit %d", req.ReadLimit)
	}
	if d.isEmpty() {
		return nil
	}
	names, err := s.resolve(stream.Context(), []blobDigest{d})
	if err != nil {
		return toStatus(err)
	}
	reader, err := s.openBlob(stream.Context(), names[0], d)
	if err != nil {
		return toStatus(err)
	}
	defer entities.CloseErrCheck(reader, &retErr)

	if _, err := io.CopyN(io.Discard, reader, req.ReadOffset); err != nil {
		return toStatus(fmt.Errorf("failed to skip to offset %d of %s: %w", req.ReadOffset, d.hash, err))
	}
	left := d.size - req.ReadOffset
	if req.ReadLimit > 0 {
		left = min(left, req.ReadLimit)
	}
	bufPtr := readBufferPool.Get().(*[]byte)
	defer readBufferPool.Put(bufPtr)
	for left > 0 {
		buf := (*bufPtr)[:min(left, readChunkSize)]
		if _, err := io.ReadFull(reader, buf); err != nil {
			return toStatus(fmt.Errorf("failed to read %s: %w", d.hash, err))
		}
		if err := stream.Send(&bytestream.ReadResponse{Data: buf}); err != nil {
			return err
		}
		left -= int64(len(buf))
	}
	return nil
}

// Write implements ByteStreamServer.
func (s *Server) Write(stream bytestream.ByteStream_WriteServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "no write request")
	}
	if err != nil {
		return err
	}
	d, err := s.parseWriteResource(first.ResourceName)
	if err != nil {
		return err
	}
	cost := int64(smallUploadCost)
	if d.size > smallUploadSize {
		cost = largeUploadCost
	}
	if err := s.uploads.Acquire(ctx, cost); err != nil {
		return status.FromContextError(err).Err()
	}
	defer s.uploads.Release(cost)

	upload := newUploadReader(stream, first, d)
	if !d.isEmpty() {
		if d.isSHA256() {
			err = s.putSHA256Blob(ctx, d, upload)
		} else {
			err = s.server.PutObject(ctx, entities.NewHash(d.hash), remote.NewBlobReader(io.NopCloser(upload), d.size))
		}
		// The reader knows why a bad upload failed; the store only sees a failed read.
		if uploadErr := upload.failure(); uploadErr != nil {
			return uploadErr
		}
		if err != nil {
			return toStatus(err)
		}
	}
	// The server does not read a blob that it has already. Some clients take an answer before the end of their upload for
	// an error, so the rest is read here.
	if _, err := io.Copy(io.Discard, upload); err != nil {
		return err
	}
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: d.size})
}

// uploadReader reads the content of an upload and returns io.EOF only if it is the blob that the client named.
type uploadReader struct {
	stream bytestream.ByteStream_WriteServer
	name   string
	digest blobDigest
	// The compressor can still read in its goroutine when PutObject has returned.
	mu       sync.Mutex
	hasher   hash.Hash
	data     []byte
	received int64
	finished bool
	err      error
	failed   atomic.Pointer[error]
}

func newUploadReader(stream bytestream.ByteStream_WriteServer, first *bytestream.WriteRequest, d blobDigest) *uploadReader {
	r := &uploadReader{stream: stream, name: first.ResourceName, digest: d, hasher: d.newHasher()}
	if err := r.accept(first); err != nil {
		r.fail(err)
	}
	return r
}

func (r *uploadReader) fail(err error) {
	r.err = err
	if !errors.Is(err, io.EOF) {
		r.failed.Store(&err)
	}
}

// failure returns the error that ended the upload, or nil. It does not wait for a Read in progress.
func (r *uploadReader) failure() error {
	if err := r.failed.Load(); err != nil {
		return *err
	}
	return nil
}

func (r *uploadReader) accept(req *bytestream.WriteRequest) error {
	if req.ResourceName != "" && req.ResourceName != r.name {
		return status.Errorf(codes.InvalidArgument, "resource name changed from %q to %q", r.name, req.ResourceName)
	}
	if req.WriteOffset != r.received {
		return status.Errorf(codes.InvalidArgument, "write offset is %d, expected %d", req.WriteOffset, r.received)
	}
	if int64(len(req.Data)) > r.digest.size-r.received {
		return status.Errorf(codes.InvalidArgument, "upload of %s is longer than %d bytes", r.digest.hash, r.digest.size)
	}
	r.received += int64(len(req.Data))
	r.hasher.Write(req.Data)
	r.data = req.Data
	r.finished = req.FinishWrite
	if !r.finished {
		return nil
	}
	if r.received != r.digest.size {
		return status.Errorf(codes.InvalidArgument, "upload of %s has %d bytes, expected %d", r.digest.hash, r.received, r.digest.size)
	}
	if got := hex.EncodeToString(r.hasher.Sum(nil)); got != r.digest.hash {
		return status.Errorf(codes.InvalidArgument, "upload has the hash %s, expected %s", got, r.digest.hash)
	}
	return nil
}

func (r *uploadReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.err == nil && len(r.data) == 0 {
		if r.finished {
			r.fail(io.EOF)
			break
		}
		req, err := r.stream.Recv()
		if errors.Is(err, io.EOF) {
			err = status.Errorf(codes.InvalidArgument, "upload of %s ended before finish_write", r.digest.hash)
		}
		if err == nil {
			err = r.accept(req)
		}
		if err != nil {
			r.fail(err)
		}
	}
	if r.err != nil {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
