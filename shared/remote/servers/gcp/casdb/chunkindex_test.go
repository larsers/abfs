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
	"testing"

	"cloud.google.com/go/bigtable"
	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
)

func TestChunkIndex(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	c := newTestCASDBWithBigtable(t)
	const gitSHA1, sha256 = re.DigestFunction_GITSHA1, re.DigestFunction_SHA256
	requireChunks := func(function re.DigestFunction_Value, want []*re.Digest) {
		t.Helper()
		got, err := c.LookupChunks(ctx, function, "blob")
		require.NoError(err)
		require.Len(got, len(want))
		for i := range want {
			require.Equal(want[i].Hash, got[i].Hash)
			require.Equal(want[i].SizeBytes, got[i].SizeBytes)
		}
	}
	var chunks []*re.Digest
	for i := range 1000 {
		chunks = append(chunks, &re.Digest{Hash: fmt.Sprintf("chunk %d", 1000-i), SizeBytes: int64(i)})
	}

	requireChunks(gitSHA1, nil)
	require.NoError(c.StoreChunks(ctx, gitSHA1, "blob", chunks))
	requireChunks(gitSHA1, chunks)
	requireChunks(sha256, nil)
	require.NoError(c.StoreChunks(ctx, gitSHA1, "blob", chunks[:2]))
	requireChunks(gitSHA1, chunks[:2])

	// A row that cannot be read is replaced like a missing one.
	mut := bigtable.NewMutation()
	mut.Set(ChunkMappingFamily, chunkMappingColumn, bigtable.Now(), []byte{0xff})
	require.NoError(c.chunkMappingTable.Apply(ctx, chunkMappingRowKey(sha256, "blob"), mut))
	requireChunks(sha256, nil)
	require.NoError(c.StoreChunks(ctx, sha256, "blob", chunks))
	requireChunks(sha256, chunks)
}
