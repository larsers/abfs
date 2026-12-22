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
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type batchBlob = re.BatchUpdateBlobsRequest_Request

func (e *testEnv) batchUpdate(blobs ...*batchBlob) ([]*re.BatchUpdateBlobsResponse_Response, error) {
	resp, err := e.cas.BatchUpdateBlobs(context.Background(), &re.BatchUpdateBlobsRequest{Requests: blobs, DigestFunction: e.function})
	return resp.GetResponses(), err
}

func (e *testEnv) batchRead(digests ...*re.Digest) ([]*re.BatchReadBlobsResponse_Response, error) {
	resp, err := e.cas.BatchReadBlobs(context.Background(), &re.BatchReadBlobsRequest{Digests: digests, DigestFunction: e.function})
	return resp.GetResponses(), err
}

// batchUpload stores each blob with its own request, as Buildbarn does.
func (e *testEnv) batchUpload(t *testing.T, blobs ...[]byte) []*re.Digest {
	t.Helper()
	digests := make([]*re.Digest, len(blobs))
	for i, content := range blobs {
		digests[i] = e.digestOf(content)
		responses, err := e.batchUpdate(&batchBlob{Digest: digests[i], Data: content})
		require.NoError(t, err)
		require.Len(t, responses, 1)
		require.NoError(t, status.ErrorProto(responses[0].Status))
	}
	return digests
}

// batchDownload reads each blob with its own request and returns them joined.
func (e *testEnv) batchDownload(t *testing.T, digests ...*re.Digest) []byte {
	t.Helper()
	var content []byte
	for _, d := range digests {
		responses, err := e.batchRead(d)
		require.NoError(t, err)
		require.Len(t, responses, 1)
		require.NoError(t, status.ErrorProto(responses[0].Status))
		content = append(content, responses[0].Data...)
	}
	return content
}

func TestBatchUpdateAndRead(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		a, b, empty, absent := []byte("blob a"), []byte("blob b"), e.digestOf(nil), e.digestOf([]byte("absent"))
		present := e.upload(t, []byte("present"), 100)
		updates := []struct {
			blob *batchBlob
			code codes.Code
		}{
			{&batchBlob{Digest: e.digestOf(a), Data: a}, codes.OK},
			{&batchBlob{Digest: absent, Data: []byte("ABSENT")}, codes.InvalidArgument},
			{&batchBlob{Digest: &re.Digest{Hash: absent.Hash, SizeBytes: 100}, Data: []byte("absent")}, codes.InvalidArgument},
			{&batchBlob{Digest: absent, Data: []byte("absent"), Compressor: re.Compressor_ZSTD}, codes.InvalidArgument},
			{&batchBlob{Data: a}, codes.InvalidArgument},
			{&batchBlob{Digest: empty}, codes.OK},
			{&batchBlob{Digest: present, Data: []byte("present")}, codes.OK},
			{&batchBlob{Digest: present, Data: []byte("PRESENT")}, codes.InvalidArgument},
			{&batchBlob{Digest: e.digestOf(b), Data: b}, codes.OK},
		}
		var blobs []*batchBlob
		for _, u := range updates {
			blobs = append(blobs, u.blob)
		}
		updated, err := e.batchUpdate(blobs...)
		require.NoError(t, err)
		require.Len(t, updated, len(updates))
		for i, u := range updates {
			require.Equal(t, u.code, codes.Code(updated[i].Status.GetCode()), "update %d: %v", i, updated[i].Status)
			require.True(t, proto.Equal(u.blob.Digest, updated[i].Digest), "update %d", i)
		}

		reads := []struct {
			digest *re.Digest
			want   []byte
			code   codes.Code
		}{
			{e.digestOf(b), b, codes.OK},
			{absent, nil, codes.NotFound},
			{&re.Digest{Hash: present.Hash, SizeBytes: 3}, nil, codes.NotFound},
			{&re.Digest{Hash: "xyz"}, nil, codes.InvalidArgument},
			{empty, nil, codes.OK},
			{e.digestOf(a), a, codes.OK},
		}
		var digests []*re.Digest
		for _, r := range reads {
			digests = append(digests, r.digest)
		}
		read, err := e.batchRead(digests...)
		require.NoError(t, err)
		require.Len(t, read, len(reads))
		for i, r := range reads {
			require.Equal(t, r.code, codes.Code(read[i].Status.GetCode()), "read %d: %v", i, read[i].Status)
			require.True(t, proto.Equal(r.digest, read[i].Digest), "read %d", i)
			require.True(t, bytes.Equal(r.want, read[i].Data), "read %d", i)
		}
	})
}

func TestBatch_OneLookup(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	var blobs []*batchBlob
	var digests []*re.Digest
	for i := range 50 {
		content := bytes.Repeat([]byte("x"), i+1)
		digests = append(digests, e.digestOf(content))
		blobs = append(blobs, &batchBlob{Digest: digests[i], Data: content})
	}
	_, err := e.batchUpdate(blobs...)
	require.NoError(t, err)
	require.Equal(t, 1, e.index.lookupCount())
	_, err = e.batchRead(digests...)
	require.NoError(t, err)
	require.Equal(t, 2, e.index.lookupCount())
}

// The clients and the server of the tests have the message limits that gRPC sets by default.
func TestBatch_SizeLimit(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		e := newTestEnv(t, function, inmemory.New())
		content := randomContent(cutSize)
		largest := content[:cutSize-1]
		require.True(t, bytes.Equal(largest, e.batchDownload(t, e.batchUpload(t, largest)...)))

		half, rest := content[:cutSize/2], content[cutSize/2:]
		one := []byte("x")
		full := []*batchBlob{{Digest: e.digestOf(half), Data: half}, {Digest: e.digestOf(rest), Data: rest}}
		_, err := e.batchUpdate(append(full, &batchBlob{Digest: e.digestOf(one), Data: one})...)
		requireCode(t, codes.InvalidArgument, err)
		require.Len(t, e.missing(t, full[0].Digest, full[1].Digest), 2)
		_, err = e.batchUpdate(full...)
		require.NoError(t, err)
		responses, err := e.batchRead(full[0].Digest, full[1].Digest)
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, append(responses[0].Data, responses[1].Data...)))

		e.upload(t, one, 1)
		_, err = e.batchRead(full[0].Digest, full[1].Digest, e.digestOf(one))
		requireCode(t, codes.InvalidArgument, err)
		const huge = 1<<63 - 1
		_, err = e.batchRead(&re.Digest{Hash: full[0].Digest.Hash, SizeBytes: huge}, &re.Digest{Hash: full[1].Digest.Hash, SizeBytes: huge})
		requireCode(t, codes.InvalidArgument, err)
	})
}

// Batches that each need more than the whole upload budget must not block each other.
func TestBatchUpdate_SmallBudget(t *testing.T) {
	e := newTestEnv(t, sha2, inmemory.New())
	e.reapi.uploads = semaphore.NewWeighted(largeUploadCost)
	// A blob in memory needs no temporary file.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	content := randomContent(16 * smallUploadSize)
	var wg sync.WaitGroup
	results := make([][]*re.BatchUpdateBlobsResponse_Response, 4)
	errs := make([]error, len(results))
	for i := range results {
		var blobs []*batchBlob
		for j := range 3 {
			blob := content[(4*i+j)*smallUploadSize:][:smallUploadSize+1]
			blobs = append(blobs, &batchBlob{Digest: e.digestOf(blob), Data: blob})
		}
		wg.Go(func() { results[i], errs[i] = e.batchUpdate(blobs...) })
	}
	wg.Wait()
	for i, responses := range results {
		require.NoError(t, errs[i])
		for _, r := range responses {
			require.NoError(t, status.ErrorProto(r.Status))
			require.Empty(t, e.missing(t, r.Digest))
		}
	}
	require.True(t, e.uploadsIdle(largeUploadCost))
}

func TestBatchRead_SmallBudget(t *testing.T) {
	e := newTestEnv(t, gitSHA1, inmemory.New())
	// The largest batch fits exactly once.
	const budget = 2 * maxBatchSize
	e.reapi.readBudget = semaphore.NewWeighted(budget)
	content := randomContent(maxBatchSize)
	digests := e.batchUpload(t, content[:maxBatchSize/2], content[maxBatchSize/2:])

	require.True(t, e.reapi.readBudget.TryAcquire(1))
	var wg sync.WaitGroup
	results := make([][]*re.BatchReadBlobsResponse_Response, 8)
	errs := make([]error, len(results))
	for i := range results {
		wg.Go(func() { results[i], errs[i] = e.batchRead(digests...) })
	}
	requireEventually(t, func() bool { return !isIdle(e.reapi.readBudget, 1) })
	e.reapi.readBudget.Release(1)
	wg.Wait()
	for i, responses := range results {
		require.NoError(t, errs[i])
		require.True(t, bytes.Equal(content, append(responses[0].Data, responses[1].Data...)), "batch %d", i)
	}
	require.True(t, isIdle(e.reapi.readBudget, budget))
}

// lostContentServer returns only the start of each object.
type lostContentServer struct {
	remote.RemoteProvider
	start string
}

type lostContent struct{}

func (lostContent) Read([]byte) (int, error) {
	return 0, status.Error(codes.NotFound, "no such bucket object")
}

func (s lostContentServer) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	return remote.NewContentReader(io.NopCloser(io.MultiReader(strings.NewReader(s.start), lostContent{})), remote.EncodingRaw), nil
}

// A blob whose content is lost is still present, so a client must not take it for a missing one.
func TestRead_LostContent(t *testing.T) {
	for _, start := range []string{"", "blob 7\x00con"} {
		e := newTestEnv(t, gitSHA1, lostContentServer{inmemory.New(), start})
		d := e.upload(t, []byte("content"), 100)
		require.Empty(t, e.missing(t, d))
		for _, offset := range []int64{0, 5} {
			_, err := e.read(readName(d), offset, 0)
			requireCode(t, codes.DataLoss, err)
		}
		result := &re.ActionResult{OutputDirectories: []*re.OutputDirectory{{Path: "dir", TreeDigest: d}}}
		requireCode(t, codes.DataLoss, e.update(e.digestOf([]byte("action")), result))
		responses, err := e.batchRead(d)
		require.NoError(t, err)
		require.Equal(t, codes.DataLoss, codes.Code(responses[0].Status.Code))
	}
}

// closeCountingServer counts the readers that its callers did not close.
type closeCountingServer struct {
	remote.RemoteProvider
	opened atomic.Int64
	open   atomic.Int64
}

func (s *closeCountingServer) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	reader, err := s.RemoteProvider.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	s.opened.Add(1)
	s.open.Add(1)
	return remote.NewContentReaderWithCustomClose(reader, func() error {
		s.open.Add(-1)
		return reader.Close()
	}), nil
}

func TestReads_CloseStoreReader(t *testing.T) {
	server := &closeCountingServer{RemoteProvider: inmemory.New()}
	e := newTestEnv(t, gitSHA1, server)
	d := e.upload(t, randomContent(cutSize), 1<<20)
	action := e.digestOf([]byte("action"))
	require.NoError(t, e.update(action, &re.ActionResult{StdoutRaw: []byte("x")}))
	for _, tt := range []struct {
		name string
		read func() error
	}{
		{"whole blob", func() error { _, err := e.read(readName(d), 0, 0); return err }},
		{"part", func() error { _, err := e.read(readName(d), 10, 10); return err }},
		{"wrong size", func() error {
			_, err := e.read(readName(&re.Digest{Hash: d.Hash, SizeBytes: 1}), 0, 0)
			require.Equal(t, codes.NotFound, status.Code(err))
			return nil
		}},
		{"cut", func() error { _, err := e.chunksOf(d); return err }},
		{"batch", func() error { _, err := e.batchRead(e.digestOf([]byte("action")), d); return err }},
		{"action result", func() error { _, err := e.get("inst", action); return err }},
	} {
		if tt.name == "batch" {
			d = e.upload(t, []byte("small"), 100)
		}
		before := server.opened.Load()
		require.NoError(t, tt.read(), tt.name)
		require.Greater(t, server.opened.Load(), before, tt.name)
		requireEventually(t, func() bool { return server.open.Load() == 0 })
	}
}

// Each read that holds a whole object in memory waits for its share of the read budget and returns it.
func TestReads_Budget(t *testing.T) {
	e := newTestEnv(t, gitSHA1, inmemory.New())
	ctx := context.Background()
	out := e.upload(t, []byte("output"), 100)
	treeBytes, err := proto.Marshal(&re.Tree{Root: &re.Directory{Files: []*re.FileNode{{Name: "f", Digest: out}}}})
	require.NoError(t, err)
	tree := e.upload(t, treeBytes, 100)
	action := e.digestOf([]byte("action"))
	require.NoError(t, e.update(action, &re.ActionResult{StdoutDigest: out}))
	key, _, err := e.reapi.actionKey("inst", e.function, action)
	require.NoError(t, err)
	results, err := e.abfs.MapResults(ctx, key.Hash)
	require.NoError(t, err)
	require.Len(t, results, 1)
	raw, err := remote.FetchBlob(ctx, remote.NewCompressingProvider(e.abfs), results[0])
	require.NoError(t, err)
	_, stored, err := entities.DecodeObject(raw)
	require.NoError(t, err)

	for _, tt := range []struct {
		name string
		cost int64
		read func() error
	}{
		{"tree", tree.SizeBytes, func() error {
			result := &re.ActionResult{OutputDirectories: []*re.OutputDirectory{{Path: "dir", TreeDigest: tree}}}
			return e.update(e.digestOf([]byte("other action")), result)
		}},
		{"action result", int64(len(stored)), func() error { _, err := e.get("inst", action); return err }},
	} {
		// The read fits exactly once the one byte that the test holds is free.
		e.reapi.readBudget = semaphore.NewWeighted(tt.cost)
		require.True(t, e.reapi.readBudget.TryAcquire(1))
		done := make(chan error, 1)
		go func() { done <- tt.read() }()
		requireEventually(t, func() bool { return !isIdle(e.reapi.readBudget, 1) })
		e.reapi.readBudget.Release(1)
		require.NoError(t, <-done, tt.name)
		require.True(t, isIdle(e.reapi.readBudget, tt.cost), tt.name)
	}

	// A ByteStream read streams and does not wait for the budget.
	e.reapi.readBudget = semaphore.NewWeighted(1)
	require.True(t, e.reapi.readBudget.TryAcquire(1))
	_, err = e.read(readName(out), 0, 0)
	require.NoError(t, err)
}
