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

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
)

var _ reapi.SHA256Index = (*GCPServer)(nil)

// LookupSHA256 implements reapi.SHA256Index.
func (s *GCPServer) LookupSHA256(ctx context.Context, hashes []entities.SHA256) ([]reapi.IndexedBlob, error) {
	return s.casdb.LookupSHA256(ctx, hashes)
}

// StoreSHA256 implements reapi.SHA256Index.
func (s *GCPServer) StoreSHA256(ctx context.Context, hash entities.SHA256, blob reapi.IndexedBlob) error {
	return s.casdb.StoreSHA256(ctx, hash, blob)
}
