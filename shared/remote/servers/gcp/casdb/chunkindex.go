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

package casdb

import (
	"context"
	"fmt"
	"log"

	"cloud.google.com/go/bigtable"
	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"
)

// The chunk index has one row per blob and digest function, with the digests of its chunks in a GetChunkMappingResponse.
const (
	ChunkMappingTable  = "chunkmappings"
	ChunkMappingFamily = "mapping"
	chunkMappingColumn = "chunks"
)

func chunkMappingRowKey(function re.DigestFunction_Value, hash string) string {
	return hash + "/" + function.String()
}

// StoreChunks writes the index row of a blob.
func (c *CASDB) StoreChunks(ctx context.Context, function re.DigestFunction_Value, hash string, chunks []*re.Digest) error {
	value, err := proto.Marshal(&re.GetChunkMappingResponse{ChunkDigests: chunks})
	if err != nil {
		return fmt.Errorf("failed to serialize the chunks of %s: %w", hash, err)
	}
	mut := bigtable.NewMutation()
	mut.Set(ChunkMappingFamily, chunkMappingColumn, bigtable.Now(), value)
	if err := c.chunkMappingTable.Apply(ctx, chunkMappingRowKey(function, hash), mut); err != nil {
		return fmt.Errorf("failed to add the chunks of %s to Bigtable: %w", hash, err)
	}
	return nil
}

// LookupChunks returns the chunks of a blob in order, or nil if it has no row or one that cannot be read.
func (c *CASDB) LookupChunks(ctx context.Context, function re.DigestFunction_Value, hash string) ([]*re.Digest, error) {
	row, err := c.chunkMappingTable.ReadRow(ctx, chunkMappingRowKey(function, hash), bigtable.RowFilter(bigtable.LatestNFilter(1)))
	if err != nil {
		return nil, fmt.Errorf("failed to read the chunks of %s from Bigtable: %w", hash, err)
	}
	for _, item := range row[ChunkMappingFamily] {
		if item.Column != ChunkMappingFamily+":"+chunkMappingColumn {
			continue
		}
		mapping := &re.GetChunkMappingResponse{}
		if err := proto.Unmarshal(item.Value, mapping); err != nil {
			log.Printf("Skipping the chunks of %s: %v", hash, err)
			return nil, nil
		}
		return mapping.ChunkDigests, nil
	}
	return nil, nil
}
