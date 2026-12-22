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

package binding

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
)

func testLookupResult() *REAPILookupResult {
	return &REAPILookupResult{
		Key:          Hash{1},
		Action:       []byte("action"),
		Command:      []byte("command"),
		Directories:  [][]byte{[]byte("b"), []byte("a"), {}, []byte("b")},
		ActionResult: []byte("result"),
		ExtraReads: entities.Patch{
			{Path: "src/dir", Mode: entities.FileModeDir, Hash: Hash{2}},
			{Path: "out/changed", Mode: entities.FileModeRegular, Hash: Hash{3}},
		},
		Attributes: []REAPIAttributes{
			{Path: "src/link", Mode: entities.FileModeSymlink, Hash: Hash{6}},
			{Path: "src/checked", Mode: entities.FileModeExecutable, Size: 7},
		},
		Outputs: []REAPIOutput{
			{SHA256: entities.SHA256{2}, Hash: Hash{4}, Size: 5},
			{SHA256: entities.SHA256{1}, Hash: Hash{5}, Size: 6},
			{SHA256: entities.SHA256{2}, Hash: Hash{4}, Size: 5},
		},
	}
}

func TestREAPILookupKey(t *testing.T) {
	require := require.New(t)
	key := &REAPILookupKey{InstanceName: "instance", DigestFunction: "SHA256", LookupKey: "step", Environment: Hash{1}}
	require.NoError(key.Encode())

	typ, obj, err := objects.Factory.Decode(key.Hash, key.Encoded)
	require.NoError(err)
	require.Equal(ObjectTypeREAPILookupKey, typ)
	require.Equal(key, obj)
	require.Empty(obj.Links())

	other := &REAPILookupKey{InstanceName: "instance", DigestFunction: "SHA256", LookupKey: "step", Environment: Hash{2}}
	require.NoError(other.Encode())
	require.NotEqual(key.Hash, other.Hash)

	// Clients of another version do not share results.
	newer := &REAPILookupKey{Version: 1, InstanceName: "instance", DigestFunction: "SHA256", LookupKey: "step", Environment: Hash{1}}
	require.NoError(newer.Encode())
	require.NotEqual(key.Hash, newer.Hash)
}

func TestREAPILookupResult(t *testing.T) {
	require := require.New(t)
	result := testLookupResult()
	require.NoError(result.Encode())
	require.Equal([][]byte{[]byte("a"), []byte("b")}, result.Directories)

	typ, obj, err := objects.Factory.Decode(result.Hash, result.Encoded)
	require.NoError(err)
	require.Equal(ObjectTypeREAPILookupResult, typ)
	require.Equal(result, obj)
	require.Equal([]REAPIAttributes{
		{Path: "src/checked", Mode: entities.FileModeExecutable, Size: 7},
		{Path: "src/link", Mode: entities.FileModeSymlink, Hash: Hash{6}},
	}, obj.(*REAPILookupResult).Attributes)
	require.Equal([]Hash{{1}, {5}, {4}}, obj.Links())
}

// The order in which a machine collects the lists, and the size and state of a
// read, do not change the object.
func TestREAPILookupResult_SameHash(t *testing.T) {
	require := require.New(t)
	want := testLookupResult()
	require.NoError(want.Encode())

	got := testLookupResult()
	slices.Reverse(got.Directories)
	slices.Reverse(got.ExtraReads)
	slices.Reverse(got.Attributes)
	slices.Reverse(got.Outputs)
	read := got.ExtraReads[0]
	read.Size, read.State = 7, entities.PatchEntryStateExtraRead
	require.NoError(got.Encode())
	require.Equal(want.Hash, got.Hash)
	require.Equal(int64(7), read.Size, "Encode changed the entry of the caller")

	got.ExtraReads[0].Hash = Hash{9}
	require.NoError(got.Encode())
	require.NotEqual(want.Hash, got.Hash)

	got = testLookupResult()
	got.Attributes[1].Size++
	require.NoError(got.Encode())
	require.NotEqual(want.Hash, got.Hash)

	got = testLookupResult()
	got.Attributes[0].Hash = Hash{9}
	require.NoError(got.Encode())
	require.NotEqual(want.Hash, got.Hash)
}
