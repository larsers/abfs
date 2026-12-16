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
	"bytes"
	"context"
	"path/filepath"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func TestDigestFunctions(t *testing.T) {
	const sha1, unknown, blake3 = re.DigestFunction_SHA1, re.DigestFunction_UNKNOWN, re.DigestFunction_BLAKE3
	content := []byte("content")
	git, sha := gitDigest(content), sha256Digest(content)
	forEachFunction(t, func(t *testing.T, client re.DigestFunction_Value) {
		e := newTestEnv(t, client, inmemory.New())
		shaCode := codes.InvalidArgument
		if client == sha2 {
			shaCode = codes.OK
		}
		_, err := e.send(&bytestream.WriteRequest{ResourceName: writeName(sha), Data: content, FinishWrite: true})
		require.Equal(t, shaCode, status.Code(err), "%v", err)
		_, err = e.read(readName(sha), 0, 0)
		require.Equal(t, shaCode, status.Code(err), "%v", err)

		for _, tt := range []struct {
			function re.DigestFunction_Value
			digest   *re.Digest
			code     codes.Code
		}{
			{gitSHA1, git, codes.OK},
			{sha2, sha, shaCode},
			{unknown, sha, shaCode},
			{unknown, git, codes.InvalidArgument},
			{sha1, git, codes.InvalidArgument},
			{blake3, sha, codes.InvalidArgument},
			{gitSHA1, sha, codes.InvalidArgument},
			{sha2, git, codes.InvalidArgument},
		} {
			ctx := context.Background()
			_, err := e.cas.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{BlobDigests: []*re.Digest{tt.digest}, DigestFunction: tt.function})
			require.Equal(t, tt.code, status.Code(err), "%s %s: %v", tt.function, tt.digest.Hash, err)
			_, err = e.ac.UpdateActionResult(ctx, &re.UpdateActionResultRequest{ActionDigest: tt.digest, ActionResult: &re.ActionResult{}, DigestFunction: tt.function})
			require.Equal(t, tt.code, status.Code(err), "%s %s: %v", tt.function, tt.digest.Hash, err)
			_, err = e.ac.GetActionResult(ctx, &re.GetActionResultRequest{ActionDigest: tt.digest, DigestFunction: tt.function})
			require.Equal(t, tt.code, status.Code(err), "%s %s: %v", tt.function, tt.digest.Hash, err)
		}
	})
}

func TestActionResult_FunctionLeftOut(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	out, action := e.upload(t, []byte("output"), 100), sha256Digest([]byte("action"))
	want := &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: out}}}
	_, err := e.ac.UpdateActionResult(context.Background(), &re.UpdateActionResultRequest{InstanceName: "inst", ActionDigest: action, ActionResult: want})
	require.NoError(t, err)
	got, err := e.get("inst", action)
	require.NoError(t, err)
	require.True(t, proto.Equal(want, got), "%v", got)

	// A result and its action use one digest function.
	mixed := &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: gitDigest([]byte("output"))}}}
	requireCode(t, codes.InvalidArgument, e.update(action, mixed))
}

func TestSHA256_SameBlobByGitHash(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	for _, size := range []int{10, smallUploadSize, smallUploadSize + 1} {
		content := bytes.Repeat([]byte("x"), size)
		e.upload(t, content, 64<<10)
		got, err := e.read(readName(gitDigest(content)), 0, 0)
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, got), "size %d", size)
	}
}

func TestWrite_SHA256OfOtherContent(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	for _, size := range []int{10, smallUploadSize + 1} {
		claimed := sha256Digest(bytes.Repeat([]byte("x"), size))
		other := bytes.Repeat([]byte("y"), size)
		_, err := e.send(&bytestream.WriteRequest{ResourceName: writeName(claimed), Data: other, FinishWrite: true})
		requireCode(t, codes.InvalidArgument, err)
		require.Zero(t, e.index.size())
		require.Len(t, e.missing(t, claimed, sha256Digest(other)), 2)

		// The blob exists under its Git hash, which does not help either.
		_, err = e.send(&bytestream.WriteRequest{ResourceName: writeName(gitDigest(other)), Data: other, FinishWrite: true})
		require.NoError(t, err)
		_, err = e.send(&bytestream.WriteRequest{ResourceName: writeName(claimed), Data: other, FinishWrite: true})
		requireCode(t, codes.InvalidArgument, err)
		require.Zero(t, e.index.size())
	}
}

func TestSHA256_EntryWithoutBlob(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	content := []byte("content")
	d := sha256Digest(content)
	e.index.blobs[entities.NewSHA256(d.Hash)] = IndexedBlob{Hash: objects.HashBlobBytes(content), Size: d.SizeBytes}
	result := &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: d}}}
	require.Len(t, e.missing(t, d), 1)
	_, err := e.read(readName(d), 0, 0)
	requireCode(t, codes.NotFound, err)
	requireCode(t, codes.FailedPrecondition, e.update(d, result))

	e.upload(t, content, 100)
	require.Empty(t, e.missing(t, d))
	got, err := e.read(readName(d), 0, 0)
	require.NoError(t, err)
	require.Equal(t, content, got)
	require.NoError(t, e.update(d, result))
}

func TestSHA256_IndexFails(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	content := []byte("content")
	d := e.upload(t, content, 100)
	e.index.setErr(status.Error(codes.Unavailable, "index is down"))

	_, err := e.cas.FindMissingBlobs(context.Background(), &re.FindMissingBlobsRequest{BlobDigests: []*re.Digest{d}, DigestFunction: sha2})
	requireCode(t, codes.Unavailable, err)
	_, err = e.read(readName(d), 0, 0)
	requireCode(t, codes.Unavailable, err)
	_, err = e.send(&bytestream.WriteRequest{ResourceName: writeName(d), Data: content, FinishWrite: true})
	requireCode(t, codes.Unavailable, err)
	requireCode(t, codes.Unavailable, e.update(d, &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: d}}}))

	// Git SHA-1 does not need the index.
	_, err = e.read(readName(gitDigest(content)), 0, 0)
	require.NoError(t, err)
}

func TestWrite_SHA256WithoutTempDir(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	e.upload(t, bytes.Repeat([]byte("x"), smallUploadSize), 64<<10)

	content := bytes.Repeat([]byte("x"), smallUploadSize+1)
	d := sha256Digest(content)
	_, err := e.send(&bytestream.WriteRequest{ResourceName: writeName(d), Data: content, FinishWrite: true})
	requireCode(t, codes.Internal, err)
	require.Len(t, e.missing(t, d), 1)
}
