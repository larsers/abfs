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

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/errgroup"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxBatchSize lets every blob that is never cut travel in a batch.
	maxBatchSize = cutSize
	batchWorkers = 16
)

// batchStatus returns the status of one blob of a batch.
func batchStatus(err error) *spb.Status {
	if err == nil {
		return &spb.Status{}
	}
	return status.Convert(toStatus(err)).Proto()
}

func errBatchTooLarge() error {
	return status.Errorf(codes.InvalidArgument, "the blobs of the batch have more than %d bytes together", maxBatchSize)
}

// BatchReadBlobs implements ContentAddressableStorageServer.
func (s *Server) BatchReadBlobs(ctx context.Context, req *re.BatchReadBlobsRequest) (*re.BatchReadBlobsResponse, error) {
	resp := &re.BatchReadBlobsResponse{Responses: make([]*re.BatchReadBlobsResponse_Response, len(req.Digests))}
	var digests []blobDigest
	var valid []*re.BatchReadBlobsResponse_Response
	left := int64(maxBatchSize)
	for i, reqDigest := range req.Digests {
		r := &re.BatchReadBlobsResponse_Response{Digest: reqDigest}
		resp.Responses[i] = r
		d, err := s.parseDigest(req.DigestFunction, reqDigest)
		if err != nil {
			r.Status = batchStatus(err)
			continue
		}
		if d.size > left {
			return nil, errBatchTooLarge()
		}
		left -= d.size
		digests = append(digests, d)
		valid = append(valid, r)
	}
	names, err := s.resolve(ctx, digests)
	if err != nil {
		return nil, toStatus(err)
	}
	// The data and the copy that gRPC makes of it for the response. Charging the whole batch at once keeps calls that
	// each hold a part of the budget from waiting for each other.
	cost := 2 * (maxBatchSize - left)
	if err := s.readBudget.Acquire(ctx, cost); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer s.readBudget.Release(cost)
	var g errgroup.Group
	g.SetLimit(batchWorkers)
	for i, r := range valid {
		g.Go(func() error {
			data, err := s.readBlob(ctx, names[i], digests[i])
			r.Data, r.Status = data, batchStatus(err)
			return nil
		})
	}
	_ = g.Wait()
	return resp, nil
}

// BatchUpdateBlobs implements ContentAddressableStorageServer.
func (s *Server) BatchUpdateBlobs(ctx context.Context, req *re.BatchUpdateBlobsRequest) (*re.BatchUpdateBlobsResponse, error) {
	resp := &re.BatchUpdateBlobsResponse{Responses: make([]*re.BatchUpdateBlobsResponse_Response, len(req.Requests))}
	var digests []blobDigest
	var valid []int
	left := int64(maxBatchSize)
	for i, r := range req.Requests {
		size := int64(len(r.GetData()))
		if size > left {
			return nil, errBatchTooLarge()
		}
		left -= size
		d, err := s.digestFunctions().checkUpdate(req.DigestFunction, r)
		resp.Responses[i] = &re.BatchUpdateBlobsResponse_Response{Digest: r.GetDigest(), Status: batchStatus(err)}
		if err == nil {
			digests = append(digests, d)
			valid = append(valid, i)
		}
	}
	_, missing, err := s.findBlobs(ctx, digests)
	if err != nil {
		return nil, toStatus(err)
	}
	var g errgroup.Group
	g.SetLimit(batchWorkers)
	for _, m := range missing {
		g.Go(func() error {
			i := valid[m]
			resp.Responses[i].Status = batchStatus(s.putUpdate(ctx, digests[m], req.Requests[i].Data))
			return nil
		})
	}
	_ = g.Wait()
	return resp, nil
}

// checkUpdate returns the digest of an upload if its data is that blob.
func (f digestFunctions) checkUpdate(function re.DigestFunction_Value, r *re.BatchUpdateBlobsRequest_Request) (blobDigest, error) {
	d, err := f.parseDigest(function, r.GetDigest())
	if err != nil {
		return blobDigest{}, err
	}
	if r.Compressor != re.Compressor_IDENTITY {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "unsupported compressor %s of %s", r.Compressor, d.hash)
	}
	if int64(len(r.Data)) != d.size {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "upload of %s has %d bytes, expected %d", d.hash, len(r.Data), d.size)
	}
	if got := d.hashOf(r.Data); got != d.hash {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "upload has the hash %s, expected %s", got, d.hash)
	}
	return d, nil
}

// putUpdate charges each blob by itself, so that no upload waits for memory while it holds some.
func (s *Server) putUpdate(ctx context.Context, d blobDigest, data []byte) error {
	cost := uploadCost(d)
	if err := s.uploads.Acquire(ctx, cost); err != nil {
		return status.FromContextError(err).Err()
	}
	defer s.uploads.Release(cost)
	return s.putBytes(ctx, d, data)
}
