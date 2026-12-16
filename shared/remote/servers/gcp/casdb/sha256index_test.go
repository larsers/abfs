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
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
)

func TestSHA256Index(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	c := newTestCASDBWithBigtable(t)

	blobs, err := c.LookupSHA256(ctx, nil)
	require.NoError(err)
	require.Empty(blobs)

	// More hashes than one read takes. Every third one is unknown.
	var hashes []entities.SHA256
	var want []reapi.IndexedBlob
	for i := range 2*maxRowSetBatch + 50 {
		content := fmt.Appendf(nil, "content %d", i)
		hash := entities.SHA256(sha256.Sum256(content))
		var blob reapi.IndexedBlob
		if i%3 != 0 {
			blob = reapi.IndexedBlob{Hash: objects.HashBlobBytes(content), Size: int64(len(content))}
			require.NoError(c.StoreSHA256(ctx, hash, blob))
		}
		hashes = append(hashes, hash)
		want = append(want, blob)
	}
	hashes = append(hashes, hashes[1], hashes[0])
	want = append(want, want[1], want[0])
	blobs, err = c.LookupSHA256(ctx, hashes)
	require.NoError(err)
	require.Equal(want, blobs)

	require.NoError(c.StoreSHA256(ctx, hashes[1], want[1]))
	blobs, err = c.LookupSHA256(ctx, hashes[1:2])
	require.NoError(err)
	require.Equal(want[1:2], blobs)
}
