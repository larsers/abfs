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
	"slices"
	"strconv"
	"strings"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
)

// blobDigest is the digest of a blob. Its Git SHA-1 hash is also the name of the blob in ABFS.
type blobDigest struct {
	hash entities.Hash
	size int64
}

func (d blobDigest) isEmpty() bool {
	return d.size == 0 && d.hash == entities.EmptyFileHash
}

func newBlobDigest(hash string, size int64) (blobDigest, error) {
	if !entities.IsHash(hash) || hash != strings.ToLower(hash) {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid Git SHA-1 hash %q", hash)
	}
	if size < 0 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid size %d of blob %s", size, hash)
	}
	return blobDigest{hash: entities.NewHash(hash), size: size}, nil
}

func parseDigest(d *re.Digest) (blobDigest, error) {
	if d == nil {
		return blobDigest{}, status.Error(codes.InvalidArgument, "missing digest")
	}
	return newBlobDigest(d.Hash, d.SizeBytes)
}

// checkDigestFunction refuses requests without a digest function, because a hash of 40 digits then means plain SHA-1.
func checkDigestFunction(f re.DigestFunction_Value) error {
	if f != re.DigestFunction_GITSHA1 {
		return status.Errorf(codes.InvalidArgument, "unsupported digest function %s, use %s", f, re.DigestFunction_GITSHA1)
	}
	return nil
}

// parseReadResource parses {instance_name}/blobs/{digest_function}/{hash}/{size}.
func parseReadResource(name string) (blobDigest, error) {
	segments := strings.Split(name, "/")
	if slices.Contains(segments, "compressed-blobs") {
		return blobDigest{}, status.Errorf(codes.Unimplemented, "compressed blobs are not supported: %q", name)
	}
	i := slices.Index(segments, "blobs")
	if i < 0 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	d, rest, err := parseBlobPath(name, segments[i+1:])
	if err != nil {
		return blobDigest{}, err
	}
	if len(rest) > 0 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	return d, nil
}

// parseWriteResource parses {instance_name}/uploads/{uuid}/blobs/{digest_function}/{hash}/{size}{/optional_metadata}.
func parseWriteResource(name string) (blobDigest, error) {
	segments := strings.Split(name, "/")
	i := slices.Index(segments, "uploads")
	if i < 0 || len(segments) < i+3 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	switch segments[i+2] {
	case "blobs":
	case "compressed-blobs":
		return blobDigest{}, status.Errorf(codes.Unimplemented, "compressed blobs are not supported: %q", name)
	default:
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	d, _, err := parseBlobPath(name, segments[i+3:])
	return d, err
}

// parseBlobPath parses the segments {digest_function}/{hash}/{size} and returns the ones after them.
func parseBlobPath(name string, segments []string) (blobDigest, []string, error) {
	// The function is left out for SHA-256 and SHA-1, which this server does not support.
	if len(segments) < 3 || segments[0] != "gitsha1" {
		return blobDigest{}, nil, status.Errorf(codes.InvalidArgument, "unsupported digest function in resource name %q, use gitsha1", name)
	}
	size, err := strconv.ParseInt(segments[2], 10, 64)
	if err != nil {
		return blobDigest{}, nil, status.Errorf(codes.InvalidArgument, "invalid size in resource name %q", name)
	}
	d, err := newBlobDigest(segments[1], size)
	return d, segments[3:], err
}
