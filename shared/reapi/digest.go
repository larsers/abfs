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
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"slices"
	"strconv"
	"strings"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
)

var emptySHA256 = entities.SHA256(sha256.Sum256(nil)).String()

// blobDigest is the digest by which a client names a blob. Its hash is a string, so that it is not taken for the name of
// the blob in ABFS, which resolve returns.
type blobDigest struct {
	// function is GITSHA1 or SHA256.
	function re.DigestFunction_Value
	hash     string
	size     int64
}

func (d blobDigest) isSHA256() bool {
	return d.function == re.DigestFunction_SHA256
}

func (d blobDigest) isEmpty() bool {
	if d.isSHA256() {
		return d.size == 0 && d.hash == emptySHA256
	}
	return d.size == 0 && d.hash == entities.EmptyFileHash.String()
}

func (d blobDigest) newHasher() hash.Hash {
	if d.isSHA256() {
		return sha256.New()
	}
	return newGitBlobHasher(d.size)
}

// hashOf returns the hash of data, which must have the size of d.
func (d blobDigest) hashOf(data []byte) string {
	hasher := d.newHasher()
	hasher.Write(data)
	return hex.EncodeToString(hasher.Sum(nil))
}

func (d blobDigest) proto() *re.Digest {
	return &re.Digest{Hash: d.hash, SizeBytes: d.size}
}

func newGitBlobHasher(size int64) hash.Hash {
	hasher := objects.NewHasher()
	// Writes to a hash never fail.
	_ = objects.WriteHeader(hasher, string(entities.ObjectTypeBlob), size)
	return hasher
}

// digestFunctions are the functions that a server supports.
type digestFunctions []re.DigestFunction_Value

func (s *Server) digestFunctions() digestFunctions {
	if s.index == nil {
		return digestFunctions{re.DigestFunction_GITSHA1}
	}
	return digestFunctions{re.DigestFunction_SHA256, re.DigestFunction_GITSHA1}
}

// newBlobDigest checks a digest. Without a function, the length of the hash tells that it is SHA-256. A hash of 40 digits
// then means plain SHA-1, which the server does not support.
func (f digestFunctions) newBlobDigest(function re.DigestFunction_Value, hash string, size int64) (blobDigest, error) {
	if function == re.DigestFunction_UNKNOWN && len(hash) == entities.SHA256HexSize {
		function = re.DigestFunction_SHA256
	}
	if !slices.Contains(f, function) {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "unsupported digest function %s of hash %q, use one of %v", function, hash, f)
	}
	isHash := entities.IsHash
	if function == re.DigestFunction_SHA256 {
		isHash = entities.IsSHA256
	}
	if !isHash(hash) || hash != strings.ToLower(hash) {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid %s hash %q", function, hash)
	}
	if size < 0 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid size %d of blob %s", size, hash)
	}
	return blobDigest{function: function, hash: hash, size: size}, nil
}

func (s *Server) parseDigest(function re.DigestFunction_Value, d *re.Digest) (blobDigest, error) {
	return s.digestFunctions().parseDigest(function, d)
}

func (f digestFunctions) parseDigest(function re.DigestFunction_Value, d *re.Digest) (blobDigest, error) {
	if d == nil {
		return blobDigest{}, status.Error(codes.InvalidArgument, "missing digest")
	}
	return f.newBlobDigest(function, d.Hash, d.SizeBytes)
}

// parseReadResource parses {instance_name}/blobs/{digest_function/}{hash}/{size}.
func (f digestFunctions) parseReadResource(name string) (blobDigest, error) {
	segments := strings.Split(name, "/")
	if slices.Contains(segments, "compressed-blobs") {
		return blobDigest{}, status.Errorf(codes.Unimplemented, "compressed blobs are not supported: %q", name)
	}
	i := slices.Index(segments, "blobs")
	if i < 0 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	d, rest, err := f.parseBlobPath(name, segments[i+1:])
	if err != nil {
		return blobDigest{}, err
	}
	if len(rest) > 0 {
		return blobDigest{}, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	return d, nil
}

// parseWriteResource parses {instance_name}/uploads/{uuid}/blobs/{digest_function/}{hash}/{size}{/optional_metadata}.
func (f digestFunctions) parseWriteResource(name string) (blobDigest, error) {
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
	d, _, err := f.parseBlobPath(name, segments[i+3:])
	return d, err
}

// parseBlobPath parses the segments {digest_function/}{hash}/{size} and returns the ones after them. Names with a SHA-256
// hash have no function.
func (f digestFunctions) parseBlobPath(name string, segments []string) (blobDigest, []string, error) {
	function := re.DigestFunction_UNKNOWN
	if len(segments) > 0 && segments[0] == "gitsha1" {
		function = re.DigestFunction_GITSHA1
		segments = segments[1:]
	}
	if len(segments) < 2 {
		return blobDigest{}, nil, status.Errorf(codes.InvalidArgument, "invalid resource name %q", name)
	}
	size, err := strconv.ParseInt(segments[1], 10, 64)
	if err != nil {
		return blobDigest{}, nil, status.Errorf(codes.InvalidArgument, "invalid digest in resource name %q", name)
	}
	d, err := f.newBlobDigest(function, segments[0], size)
	return d, segments[2:], err
}
