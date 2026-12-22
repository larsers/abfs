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
	"slices"
	"sync"

	"cloud.google.com/go/bigtable"
	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
)

// The SHA-256 index has one row per hash, with the Git hash and the size of the blob.
const (
	SHA256Table  = "sha256"
	SHA256Family = "blob"
)

// StoreSHA256 writes the index row of hash.
func (c *CASDB) StoreSHA256(ctx context.Context, hash entities.SHA256, blob reapi.IndexedBlob) error {
	now := bigtable.Now()
	mut := bigtable.NewMutation()
	mut.Set(SHA256Family, "hash", now, []byte(blob.Hash.String()))
	mut.Set(SHA256Family, "size", now, int64ToBytes(blob.Size))
	if err := c.sha256Table.Apply(ctx, hash.String(), mut); err != nil {
		return fmt.Errorf("failed to add SHA-256 hash %s to Bigtable: %w", hash, err)
	}
	return nil
}

// LookupSHA256 returns one blob per hash, in the same order. The blob of a hash without a row is zero.
func (c *CASDB) LookupSHA256(ctx context.Context, hashes []entities.SHA256) ([]reapi.IndexedBlob, error) {
	rowKeys := make(bigtable.RowList, len(hashes))
	for i, h := range hashes {
		rowKeys[i] = h.String()
	}
	slices.Sort(rowKeys)
	rowKeys = slices.Compact(rowKeys)

	var mu sync.Mutex
	found := make(map[entities.SHA256]reapi.IndexedBlob, len(rowKeys))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxLocalHeadersConcurrency)
	for rowList := range slices.Chunk(rowKeys, maxRowSetBatch) {
		g.Go(func() error {
			// Both kinds of lookups share the limit, because they share the connections.
			if c.headersSem != nil {
				select {
				case c.headersSem <- struct{}{}:
					defer func() { <-c.headersSem }()
				case <-gctx.Done():
					return gctx.Err()
				}
			}
			return c.sha256Table.ReadRows(gctx, rowList, func(row bigtable.Row) bool {
				var blob reapi.IndexedBlob
				for _, item := range row[SHA256Family] {
					switch item.Column {
					case SHA256Family + ":hash":
						blob.Hash = entities.NewHash(string(item.Value))
					case SHA256Family + ":size":
						blob.Size = bytesToInt64(item.Value)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				found[entities.NewSHA256(row.Key())] = blob
				return true
			}, bigtable.RowFilter(bigtable.LatestNFilter(1)))
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("failed to read SHA-256 hashes from Bigtable: %w", err)
	}

	blobs := make([]reapi.IndexedBlob, len(hashes))
	for i, h := range hashes {
		blobs[i] = found[h]
	}
	return blobs, nil
}
