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
	"bytes"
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

// A ByteStream read holds a buffer of this size and a decoder until the client has read all of it. It takes nothing from
// the read budget, like the reads of ABFS clients, so that many clients can stream at once.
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
		return nil, contentError(d, err)
	}
	if objType != string(entities.ObjectTypeBlob) || size != d.size {
		_ = reader.Close()
		return nil, entities.NotExistErrf("%s is a %s of %d bytes, not a blob of %d bytes", d.hash, objType, size, d.size)
	}
	return reader, nil
}

// Read implements ByteStreamServer.
func (s *Server) Read(req *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) error {
	d, err := s.digestFunctions().parseReadResource(req.ResourceName)
	if err != nil {
		return err
	}
	return sendBlob(stream, req, d, func() (io.ReadCloser, error) {
		names, err := s.resolve(stream.Context(), []blobDigest{d})
		if err != nil {
			return nil, err
		}
		return s.openBlob(stream.Context(), names[0], d)
	})
}

// sendBlob answers a read with the part of d that the client asks for. It does not open an empty blob.
func sendBlob(stream bytestream.ByteStream_ReadServer, req *bytestream.ReadRequest, d blobDigest, open func() (io.ReadCloser, error)) (retErr error) {
	if req.ReadOffset < 0 || req.ReadOffset > d.size {
		return status.Errorf(codes.OutOfRange, "read offset %d is outside of blob %s of %d bytes", req.ReadOffset, d.hash, d.size)
	}
	if req.ReadLimit < 0 {
		return status.Errorf(codes.InvalidArgument, "negative read limit %d", req.ReadLimit)
	}
	if d.isEmpty() {
		return nil
	}
	reader, err := open()
	if err != nil {
		return toStatus(err)
	}
	defer entities.CloseErrCheck(reader, &retErr)

	if _, err := io.CopyN(io.Discard, reader, req.ReadOffset); err != nil {
		return toStatus(contentError(d, err))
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
			return toStatus(contentError(d, err))
		}
		if err := stream.Send(&bytestream.ReadResponse{Data: buf}); err != nil {
			return err
		}
		left -= int64(len(buf))
	}
	return nil
}

// readBlob returns the content of a blob that is known to fit in memory.
func (s *Server) readBlob(ctx context.Context, name entities.Hash, d blobDigest) (_ []byte, retErr error) {
	if d.isEmpty() {
		return nil, nil
	}
	reader, err := s.openBlob(ctx, name, d)
	if err != nil {
		return nil, err
	}
	defer entities.CloseErrCheck(reader, &retErr)
	data := make([]byte, d.size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, contentError(d, err)
	}
	return data, nil
}

// contentError wraps an error from reading the content of d. Content that is lost must not look like a missing blob:
// FindMissingBlobs still reports the blob as present, so the client would never upload it again.
func contentError(d blobDigest, err error) error {
	if !entities.IsNotExist(err) && status.Code(err) == codes.NotFound {
		return status.Errorf(codes.DataLoss, "failed to read %s: %v", d.hash, err)
	}
	return fmt.Errorf("failed to read %s: %w", d.hash, err)
}

func uploadCost(d blobDigest) int64 {
	if d.size > smallUploadSize {
		return largeUploadCost
	}
	return smallUploadCost
}

// putBlob stores the content of d. The reader must return an error in place of io.EOF if the content is not the blob.
func (s *Server) putBlob(ctx context.Context, d blobDigest, content io.Reader) error {
	if d.isSHA256() {
		return s.putSHA256Blob(ctx, d, content)
	}
	return s.putObject(ctx, d, entities.NewHash(d.hash), content)
}

// putBytes stores a blob that is in memory. The caller must have checked that data has the digest d.
func (s *Server) putBytes(ctx context.Context, d blobDigest, data []byte) error {
	var name entities.Hash
	if d.isSHA256() {
		name = objects.HashBlobBytes(data)
	} else {
		name = entities.NewHash(d.hash)
	}
	return s.putObject(ctx, d, name, bytes.NewReader(data))
}

// putObject stores the content of d under its name in ABFS and adds d to the index if its hash is not that name.
func (s *Server) putObject(ctx context.Context, d blobDigest, name entities.Hash, content io.Reader) error {
	putCtx := ctx
	if d.size >= minChunkSize {
		// Remote execution stores each large file whole and once more in chunks. The database would hold the first part of
		// the file and of every chunk, which is most of the content of a chunk.
		putCtx = remote.WithBulkContent(ctx)
	}
	if err := s.server.PutObject(putCtx, name, remote.NewBlobReader(io.NopCloser(content), d.size)); err != nil {
		return err
	}
	if !d.isSHA256() {
		return nil
	}
	if err := s.index.StoreSHA256(ctx, entities.NewSHA256(d.hash), IndexedBlob{Hash: name, Size: d.size}); err != nil {
		return fmt.Errorf("failed to store the SHA-256 hash of %s: %w", name, err)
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
	d, err := s.digestFunctions().parseWriteResource(first.ResourceName)
	if err != nil {
		return err
	}
	cost := uploadCost(d)
	if err := s.uploads.Acquire(ctx, cost); err != nil {
		return status.FromContextError(err).Err()
	}
	defer s.uploads.Release(cost)

	return receiveUpload(stream, first, d, func(content io.Reader) error {
		return s.putBlob(ctx, d, content)
	})
}

// receiveUpload passes the content of an upload to store and answers the client.
func receiveUpload(stream bytestream.ByteStream_WriteServer, first *bytestream.WriteRequest, d blobDigest, store func(content io.Reader) error) error {
	upload := newUploadReader(stream, first, d)
	defer upload.stop()
	if !d.isEmpty() {
		err := store(upload)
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

// States of the stream of an uploadReader.
const (
	recvIdle int32 = iota
	recvBusy
	recvStopped
)

// uploadReader reads the content of an upload and returns io.EOF only if it is the blob that the client named.
type uploadReader struct {
	stream bytestream.ByteStream_WriteServer
	name   string
	digest blobDigest
	recv   atomic.Int32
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

// stop makes the reader fail where it would wait for another message. Write calls it before it returns, because the
// compressor can still read then, and a stream must not be read after its handler returned. A Recv that is in progress
// at that time ends when gRPC cancels the stream.
func (r *uploadReader) stop() {
	r.recv.Store(recvStopped)
}

func (r *uploadReader) receive() (*bytestream.WriteRequest, error) {
	if !r.recv.CompareAndSwap(recvIdle, recvBusy) {
		return nil, status.Errorf(codes.Aborted, "the upload of %s has ended", r.digest.hash)
	}
	defer r.recv.CompareAndSwap(recvBusy, recvIdle)
	return r.stream.Recv()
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
		req, err := r.receive()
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
