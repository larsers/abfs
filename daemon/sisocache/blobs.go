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

package sisocache

import (
	"bytes"
	"context"
	"fmt"
	"io"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
)

const (
	// treePageSize is when GetTree starts another response.
	treePageSize = 1 << 20
	// maxMessageSize limits what the server reads into memory as one message.
	maxMessageSize = 64 << 20
)

// openBlob finds a blob in the messages that the client can ask for, in its uploads, or in ABFS.
func (s *Server) openBlob(ctx context.Context, sess *session, d reapi.SHA256Digest) (io.ReadCloser, error) {
	if d.IsEmpty() {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if message, ok := sess.messages.Get(d.Hash); ok && int64(len(message)) == d.Size {
		return io.NopCloser(bytes.NewReader(message)), nil
	}
	if upload, ok := sess.scratch.open(d); ok {
		return io.NopCloser(upload), nil
	}
	if pair, ok := s.pairs.BySHA256(d.Hash); ok && pair.Size == d.Size {
		return s.store.OpenBlob(ctx, pair.Hash)
	}
	return nil, entities.NotExistErrf("no blob %s of %d bytes", d.Hash, d.Size)
}

func (s *Server) readBlob(ctx context.Context, sess *session, d reapi.SHA256Digest) (_ []byte, retErr error) {
	if d.Size > maxMessageSize {
		return nil, fmt.Errorf("%w: %s has %d bytes, the limit is %d", errInvalidMessage, d.Hash, d.Size, maxMessageSize)
	}
	reader, err := s.openBlob(ctx, sess, d)
	if err != nil {
		return nil, err
	}
	defer entities.CloseErrCheck(reader, &retErr)
	data := make([]byte, d.Size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", d.Hash, err)
	}
	return data, nil
}

// hasBlob reports whether the client does not have to upload a blob.
func (s *Server) hasBlob(sess *session, d reapi.SHA256Digest) bool {
	if d.IsEmpty() {
		return true
	}
	if pair, ok := s.pairs.BySHA256(d.Hash); ok && pair.Size == d.Size {
		return true
	}
	_, ok := sess.scratch.open(d)
	return ok
}

// FindMissingBlobs implements ContentAddressableStorageServer.
func (s *Server) FindMissingBlobs(ctx context.Context, req *re.FindMissingBlobsRequest) (*re.FindMissingBlobsResponse, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	resp := &re.FindMissingBlobsResponse{}
	for _, reqDigest := range req.BlobDigests {
		d, err := reapi.ParseSHA256Digest(req.DigestFunction, reqDigest)
		if err != nil {
			return nil, err
		}
		// No result of a client without an environment is stored, so uploads would be for nothing.
		if !sess.env.IsZero() && !s.hasBlob(sess, d) {
			resp.MissingBlobDigests = append(resp.MissingBlobDigests, reqDigest)
		}
	}
	return resp, nil
}

func (s *Server) putBlob(sess *session, d reapi.SHA256Digest, content io.Reader) error {
	if sess.env.IsZero() {
		return errNoEnvironment
	}
	if s.hasBlob(sess, d) {
		return nil
	}
	if err := sess.scratch.put(d, content); err != nil {
		// Another try would not help, for example if the disk is full.
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return nil
}

// BatchUpdateBlobs implements ContentAddressableStorageServer.
func (s *Server) BatchUpdateBlobs(ctx context.Context, req *re.BatchUpdateBlobsRequest) (*re.BatchUpdateBlobsResponse, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	resp := &re.BatchUpdateBlobsResponse{}
	for _, r := range req.Requests {
		d, err := reapi.CheckSHA256Update(req.DigestFunction, r)
		if err == nil {
			err = s.putBlob(sess, d, bytes.NewReader(r.Data))
		}
		resp.Responses = append(resp.Responses, &re.BatchUpdateBlobsResponse_Response{Digest: r.GetDigest(), Status: blobStatus(err)})
	}
	return resp, nil
}

func blobStatus(err error) *spb.Status {
	if err == nil {
		return &spb.Status{}
	}
	return status.Convert(toStatus(err)).Proto()
}

// BatchReadBlobs implements ContentAddressableStorageServer.
func (s *Server) BatchReadBlobs(ctx context.Context, req *re.BatchReadBlobsRequest) (*re.BatchReadBlobsResponse, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	resp := &re.BatchReadBlobsResponse{}
	left := int64(maxBatchSize)
	for _, reqDigest := range req.Digests {
		r := &re.BatchReadBlobsResponse_Response{Digest: reqDigest}
		resp.Responses = append(resp.Responses, r)
		d, err := reapi.ParseSHA256Digest(req.DigestFunction, reqDigest)
		if err != nil {
			r.Status = blobStatus(err)
			continue
		}
		if d.Size > left {
			return nil, status.Errorf(codes.InvalidArgument, "the blobs of the batch have more than %d bytes together", maxBatchSize)
		}
		left -= d.Size
		data, err := s.readBlob(ctx, sess, d)
		r.Data, r.Status = data, blobStatus(err)
	}
	return resp, nil
}

// GetTree implements ContentAddressableStorageServer.
func (s *Server) GetTree(req *re.GetTreeRequest, stream re.ContentAddressableStorage_GetTreeServer) error {
	ctx := stream.Context()
	sess, err := sessionOf(ctx)
	if err != nil {
		return err
	}
	root, err := reapi.ParseSHA256Digest(req.DigestFunction, req.RootDigest)
	if err != nil {
		return err
	}
	tree, err := readInputTree(root, func(d reapi.SHA256Digest) ([]byte, error) {
		return s.readBlob(ctx, sess, d)
	})
	if err != nil {
		return toStatus(err)
	}
	resp := &re.GetTreeResponse{}
	size := 0
	for i, message := range tree.messages {
		if size > 0 && size+len(message) > treePageSize {
			if err := stream.Send(resp); err != nil {
				return err
			}
			resp, size = &re.GetTreeResponse{}, 0
		}
		resp.Directories = append(resp.Directories, tree.order[i])
		size += len(message)
	}
	return stream.Send(resp)
}

// Read implements ByteStreamServer.
func (s *Server) Read(req *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) error {
	ctx := stream.Context()
	sess, err := sessionOf(ctx)
	if err != nil {
		return err
	}
	d, err := reapi.ParseSHA256ReadResource(req.ResourceName)
	if err != nil {
		return err
	}
	return toStatus(reapi.SendSHA256Blob(stream, req, d, func() (io.ReadCloser, error) {
		reader, err := s.openBlob(ctx, sess, d)
		return reader, toStatus(err)
	}))
}

// Write implements ByteStreamServer.
func (s *Server) Write(stream bytestream.ByteStream_WriteServer) error {
	sess, err := sessionOf(stream.Context())
	if err != nil {
		return err
	}
	return reapi.ReceiveSHA256Upload(stream, func(d reapi.SHA256Digest, content io.Reader) error {
		return toStatus(s.putBlob(sess, d, content))
	})
}
