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

package gcp

import (
	"context"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/google/abfs/shared/reapi"
)

var _ reapi.ChunkIndex = (*GCPServer)(nil)

// LookupChunks implements reapi.ChunkIndex.
func (s *GCPServer) LookupChunks(ctx context.Context, function re.DigestFunction_Value, hash string) ([]*re.Digest, error) {
	return s.casdb.LookupChunks(ctx, function, hash)
}

// StoreChunks implements reapi.ChunkIndex.
func (s *GCPServer) StoreChunks(ctx context.Context, function re.DigestFunction_Value, hash string, chunks []*re.Digest) error {
	return s.casdb.StoreChunks(ctx, function, hash, chunks)
}
