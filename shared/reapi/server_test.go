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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/filebased"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

const (
	gitSHA1 = re.DigestFunction_GITSHA1
	sha2    = re.DigestFunction_SHA256
)

type memoryIndex struct {
	mu      sync.Mutex
	blobs   map[entities.SHA256]IndexedBlob
	lookups int
	err     error
}

func (x *memoryIndex) LookupSHA256(ctx context.Context, hashes []entities.SHA256) ([]IndexedBlob, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.lookups++
	blobs := make([]IndexedBlob, len(hashes))
	for i, h := range hashes {
		blobs[i] = x.blobs[h]
	}
	return blobs, x.err
}

func (x *memoryIndex) StoreSHA256(ctx context.Context, hash entities.SHA256, blob IndexedBlob) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.err != nil {
		return x.err
	}
	x.blobs[hash] = blob
	return nil
}

func (x *memoryIndex) lookupCount() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.lookups
}

func (x *memoryIndex) setErr(err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.err = err
}

func (x *memoryIndex) size() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.blobs)
}

type memoryChunks struct {
	mu      sync.Mutex
	entries map[string][]*re.Digest
}

func (x *memoryChunks) LookupChunks(ctx context.Context, function re.DigestFunction_Value, hash string) ([]*re.Digest, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.entries[function.String()+hash], nil
}

func (x *memoryChunks) StoreChunks(ctx context.Context, function re.DigestFunction_Value, hash string, chunks []*re.Digest) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.entries[function.String()+hash] = chunks
	return nil
}

type testEnv struct {
	// function is the digest function of the client.
	function re.DigestFunction_Value
	index    *memoryIndex
	chunks   *memoryChunks
	abfs     remote.RemoteProvider
	reapi    *Server
	cas      re.ContentAddressableStorageClient
	ac       re.ActionCacheClient
	bs       bytestream.ByteStreamClient
	caps     re.CapabilitiesClient
}

// newTestEnv serves server to a client that uses function. Only a SHA-256 client gets a server with an index. The test
// fails if it leaves a temporary file.
func newTestEnv(t *testing.T, function re.DigestFunction_Value, server remote.RemoteProvider, opts ...grpc.ServerOption) *testEnv {
	t.Helper()
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	t.Cleanup(func() {
		files, err := os.ReadDir(tempDir)
		require.NoError(t, err)
		require.Empty(t, files)
	})

	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer(opts...)
	var memory *memoryIndex
	var index SHA256Index
	if function == sha2 {
		memory = &memoryIndex{blobs: make(map[entities.SHA256]IndexedBlob)}
		index = memory
	}
	chunks := &memoryChunks{entries: make(map[string][]*re.Digest)}
	s := New(server, index, chunks)
	s.Register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &testEnv{
		function: function,
		index:    memory,
		chunks:   chunks,
		abfs:     server,
		reapi:    s,
		cas:      re.NewContentAddressableStorageClient(conn),
		ac:       re.NewActionCacheClient(conn),
		bs:       bytestream.NewByteStreamClient(conn),
		caps:     re.NewCapabilitiesClient(conn),
	}
}

func forEachFunction(t *testing.T, test func(t *testing.T, function re.DigestFunction_Value)) {
	for _, function := range []re.DigestFunction_Value{gitSHA1, sha2} {
		t.Run(function.String(), func(t *testing.T) { test(t, function) })
	}
}

// forEachServer runs test on every server implementation with every digest function.
func forEachServer(t *testing.T, test func(t *testing.T, e *testEnv)) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		t.Run("inmemory", func(t *testing.T) { test(t, newTestEnv(t, function, inmemory.New())) })
		t.Run("filebased", func(t *testing.T) {
			server, err := filebased.New(t.TempDir())
			require.NoError(t, err)
			test(t, newTestEnv(t, function, server))
		})
	})
}

func gitDigest(content []byte) *re.Digest {
	return &re.Digest{Hash: objects.HashBlobBytes(content).String(), SizeBytes: int64(len(content))}
}

func sha256Digest(content []byte) *re.Digest {
	return &re.Digest{Hash: entities.SHA256(sha256.Sum256(content)).String(), SizeBytes: int64(len(content))}
}

func (e *testEnv) digestOf(content []byte) *re.Digest {
	if e.function == sha2 {
		return sha256Digest(content)
	}
	return gitDigest(content)
}

func blobPath(d *re.Digest) string {
	if len(d.Hash) == entities.SHA256HexSize {
		return fmt.Sprintf("blobs/%s/%d", d.Hash, d.SizeBytes)
	}
	return fmt.Sprintf("blobs/gitsha1/%s/%d", d.Hash, d.SizeBytes)
}

func writeName(d *re.Digest) string {
	return "inst/uploads/8a8d7a5c/" + blobPath(d)
}

func readName(d *re.Digest) string {
	return "inst/" + blobPath(d)
}

func (e *testEnv) send(reqs ...*bytestream.WriteRequest) (*bytestream.WriteResponse, error) {
	stream, err := e.bs.Write(context.Background())
	if err != nil {
		return nil, err
	}
	for _, req := range reqs {
		if err := stream.Send(req); err != nil {
			break // CloseAndRecv returns the reason.
		}
	}
	return stream.CloseAndRecv()
}

func (e *testEnv) upload(t *testing.T, content []byte, chunk int) *re.Digest {
	t.Helper()
	d := e.digestOf(content)
	var reqs []*bytestream.WriteRequest
	for offset := 0; offset < len(content); offset += chunk {
		reqs = append(reqs, &bytestream.WriteRequest{WriteOffset: int64(offset), Data: content[offset:min(offset+chunk, len(content))]})
	}
	reqs = append(reqs, &bytestream.WriteRequest{WriteOffset: int64(len(content)), FinishWrite: true})
	reqs[0].ResourceName = writeName(d)
	resp, err := e.send(reqs...)
	require.NoError(t, err)
	require.Equal(t, int64(len(content)), resp.CommittedSize)
	return d
}

func (e *testEnv) read(name string, offset, limit int64) ([]byte, error) {
	stream, err := e.bs.Read(context.Background(), &bytestream.ReadRequest{ResourceName: name, ReadOffset: offset, ReadLimit: limit})
	if err != nil {
		return nil, err
	}
	var content []byte
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return content, nil
		}
		if err != nil {
			return nil, err
		}
		content = append(content, resp.Data...)
	}
}

func (e *testEnv) missing(t *testing.T, digests ...*re.Digest) []*re.Digest {
	t.Helper()
	resp, err := e.cas.FindMissingBlobs(context.Background(), &re.FindMissingBlobsRequest{BlobDigests: digests, DigestFunction: e.function})
	require.NoError(t, err)
	return resp.MissingBlobDigests
}

func (e *testEnv) update(action *re.Digest, result *re.ActionResult) error {
	_, err := e.ac.UpdateActionResult(context.Background(), &re.UpdateActionResultRequest{InstanceName: "inst", ActionDigest: action, ActionResult: result, DigestFunction: e.function})
	return err
}

func (e *testEnv) get(instance string, action *re.Digest) (*re.ActionResult, error) {
	return e.ac.GetActionResult(context.Background(), &re.GetActionResultRequest{InstanceName: instance, ActionDigest: action, DigestFunction: e.function})
}

// storeRaw adds an object to the results of action without the checks of an update.
func (e *testEnv) storeRaw(t *testing.T, action *re.Digest, hash entities.Hash, reader remote.ContentReadCloser) {
	t.Helper()
	ctx := context.Background()
	key, _, err := e.reapi.actionKey("inst", e.function, action)
	require.NoError(t, err)
	require.NoError(t, e.abfs.PutObject(ctx, key.Hash, remote.NewReaderFromBytes(key.Encoded)))
	require.NoError(t, e.abfs.PutObject(ctx, hash, reader))
	require.NoError(t, e.abfs.AddMapResult(ctx, key.Hash, hash))
}

func (e *testEnv) storeResult(t *testing.T, action *re.Digest, received time.Time, message []byte) entities.Hash {
	t.Helper()
	key, _, err := e.reapi.actionKey("inst", e.function, action)
	require.NoError(t, err)
	result := &binding.REAPIActionResult{ActionKey: key.Hash, Received: received, Result: message}
	require.NoError(t, result.Encode())
	e.storeRaw(t, action, result.Hash, remote.NewReaderFromBytes(result.Encoded))
	return result.Hash
}

func (e *testEnv) resultCount(t *testing.T, action *re.Digest) int {
	t.Helper()
	key, _, err := e.reapi.actionKey("inst", e.function, action)
	require.NoError(t, err)
	results, err := e.abfs.MapResults(context.Background(), key.Hash)
	require.NoError(t, err)
	return len(results)
}

// uploadsIdle tells whether weight of the upload budget is free and no upload waits for it.
func (e *testEnv) uploadsIdle(weight int64) bool {
	return isIdle(e.reapi.uploads, weight)
}

func isIdle(budget *semaphore.Weighted, weight int64) bool {
	if !budget.TryAcquire(weight) {
		return false
	}
	budget.Release(weight)
	return true
}

func requireEventually(t *testing.T, condition func() bool) {
	t.Helper()
	require.Eventually(t, condition, 10*time.Second, time.Millisecond)
}

func requireCode(t *testing.T, code codes.Code, err error) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, code, status.Code(err), "%v", err)
}

func TestGetCapabilities(t *testing.T) {
	for _, tt := range []struct {
		client re.DigestFunction_Value
		want   []re.DigestFunction_Value
	}{
		{gitSHA1, []re.DigestFunction_Value{gitSHA1}},
		{sha2, []re.DigestFunction_Value{sha2, gitSHA1}},
	} {
		e := newTestEnv(t, tt.client, inmemory.New())
		caps, err := e.caps.GetCapabilities(context.Background(), &re.GetCapabilitiesRequest{})
		require.NoError(t, err)
		require.Equal(t, tt.want, caps.CacheCapabilities.DigestFunctions)
		require.True(t, caps.CacheCapabilities.ActionCacheUpdateCapabilities.UpdateEnabled)
		require.False(t, caps.GetExecutionCapabilities().GetExecEnabled())
		require.True(t, caps.CacheCapabilities.SplitBlobSupport)
		require.True(t, caps.CacheCapabilities.SpliceBlobSupport)
		require.EqualValues(t, minChunkSize, caps.CacheCapabilities.RepMaxCdcParams.MinChunkSizeBytes)
		require.Zero(t, caps.CacheCapabilities.RepMaxCdcParams.HorizonSizeBytes)
		require.EqualValues(t, 13, caps.HighApiVersion.Minor)
	}
}

func TestFindMissingBlobs(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		ctx := context.Background()
		present := e.upload(t, []byte("present"), 100)
		absent := e.digestOf([]byte("absent"))
		wrongSize := &re.Digest{Hash: present.Hash, SizeBytes: present.SizeBytes + 1}

		missing := e.missing(t, present, absent, e.digestOf(nil), wrongSize)
		require.Len(t, missing, 2)
		for i, want := range []*re.Digest{absent, wrongSize} {
			require.True(t, proto.Equal(want, missing[i]), "%v", missing[i])
		}
		require.Empty(t, e.missing(t))

		_, err := e.cas.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{BlobDigests: []*re.Digest{{Hash: "xyz"}}, DigestFunction: e.function})
		requireCode(t, codes.InvalidArgument, err)
	})
}

func TestWriteAndRead(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		content := bytes.Repeat([]byte("0123456789abcdef"), 70_000)
		for _, size := range []int{0, 1, 1000, readChunkSize, readChunkSize + 1, len(content)} {
			d := e.upload(t, content[:size], 64<<10)
			require.Empty(t, e.missing(t, d))
			got, err := e.read(readName(d), 0, 0)
			require.NoError(t, err)
			require.True(t, bytes.Equal(content[:size], got), "size %d", size)
		}

		d := e.digestOf(content)
		for _, tt := range []struct{ offset, limit, want int64 }{
			{0, 10, 10}, {5, 10, 10}, {300_000, 0, d.SizeBytes - 300_000}, {d.SizeBytes - 3, 100, 3}, {d.SizeBytes, 0, 0},
		} {
			got, err := e.read(readName(d), tt.offset, tt.limit)
			require.NoError(t, err)
			require.True(t, bytes.Equal(content[tt.offset:tt.offset+tt.want], got), "offset %d limit %d", tt.offset, tt.limit)
		}

		// An ABFS client reads the same object.
		raw, err := remote.FetchBlob(context.Background(), remote.NewCompressingProvider(e.abfs), objects.HashBlobBytes(content))
		require.NoError(t, err)
		_, blob, err := entities.DecodeObject(raw)
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, blob))
	})
}

func TestRead_BlobOfABFSClient(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		content := []byte("source file")
		d := e.digestOf(content)
		require.NoError(t, e.abfs.PutObject(context.Background(), objects.HashBlobBytes(content), remote.NewBlobReaderFromBytes(content)))
		if e.function == sha2 {
			// The server learns the SHA-256 hash of a blob only from an upload.
			require.Len(t, e.missing(t, d), 1)
			e.upload(t, content, 100)
		}
		require.Empty(t, e.missing(t, d))
		got, err := e.read(readName(d), 0, 0)
		require.NoError(t, err)
		require.Equal(t, content, got)
	})
}

func TestRead_Rejects(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		d := e.upload(t, []byte("content"), 100)
		for _, tt := range []struct {
			name          string
			resource      string
			offset, limit int64
			code          codes.Code
		}{
			{"absent", readName(e.digestOf([]byte("absent"))), 0, 0, codes.NotFound},
			{"wrong size", readName(&re.Digest{Hash: d.Hash, SizeBytes: 3}), 0, 0, codes.NotFound},
			{"offset after the end", readName(d), 8, 0, codes.OutOfRange},
			{"negative offset", readName(d), -1, 0, codes.OutOfRange},
			{"negative limit", readName(d), 0, -1, codes.InvalidArgument},
			{"plain SHA-1", strings.Replace(readName(gitDigest([]byte("content"))), "gitsha1/", "", 1), 0, 0, codes.InvalidArgument},
			{"compressed", "inst/compressed-blobs/zstd/gitsha1/" + d.Hash + "/7", 0, 0, codes.Unimplemented},
			{"extra segment", readName(d) + "/x", 0, 0, codes.InvalidArgument},
			{"no blobs", "inst", 0, 0, codes.InvalidArgument},
		} {
			_, err := e.read(tt.resource, tt.offset, tt.limit)
			require.Equal(t, tt.code, status.Code(err), "%s: %v", tt.name, err)
		}
	})
}

func TestRead_Tree(t *testing.T) {
	e := newTestEnv(t, gitSHA1, inmemory.New())
	// A server has the empty tree from the start.
	require.Len(t, e.missing(t, &re.Digest{Hash: entities.EmptyDirHash.String()}), 1)
	_, err := e.read(readName(&re.Digest{Hash: entities.EmptyDirHash.String()}), 0, 0)
	requireCode(t, codes.NotFound, err)
}

func TestWrite_Rejects(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		content := []byte("some content")
		d := e.digestOf(content)
		name := writeName(d)
		for _, tt := range []struct {
			name string
			code codes.Code
			reqs []*bytestream.WriteRequest
		}{
			{"other content", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, Data: []byte("SOME content"), FinishWrite: true}}},
			{"too short", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, Data: content[:5], FinishWrite: true}}},
			{"too long", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, Data: content}, {WriteOffset: 12, Data: []byte("x"), FinishWrite: true}}},
			{"no finish", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, Data: content}}},
			{"gap", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, Data: content[:5]}, {WriteOffset: 6, Data: content[6:], FinishWrite: true}}},
			{"resumed", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, WriteOffset: 5, Data: content[5:], FinishWrite: true}}},
			{"other name", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: name, Data: content[:5]}, {ResourceName: name + "/x", WriteOffset: 5, Data: content[5:], FinishWrite: true}}},
			{"plain SHA-1", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: strings.Replace(writeName(gitDigest(content)), "gitsha1/", "", 1), Data: content, FinishWrite: true}}},
			{"compressed", codes.Unimplemented, []*bytestream.WriteRequest{{ResourceName: strings.Replace(name, "/blobs/", "/compressed-blobs/zstd/", 1), Data: content, FinishWrite: true}}},
			{"read name", codes.InvalidArgument, []*bytestream.WriteRequest{{ResourceName: readName(d), Data: content, FinishWrite: true}}},
			{"no request", codes.InvalidArgument, nil},
		} {
			_, err := e.send(tt.reqs...)
			require.Equal(t, tt.code, status.Code(err), "%s: %v", tt.name, err)
			require.Len(t, e.missing(t, d), 1, tt.name)
		}
		// None of the failures is in the way of a correct upload. The optional metadata is ignored.
		resp, err := e.send(&bytestream.WriteRequest{ResourceName: name + "/some/path", Data: content, FinishWrite: true})
		require.NoError(t, err)
		require.Equal(t, d.SizeBytes, resp.CommittedSize)
		require.Empty(t, e.missing(t, d))
	})
}

func TestWrite_ExistingBlob(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		content := bytes.Repeat([]byte("x"), 3<<20)
		d := e.upload(t, content, 64<<10)
		// The server reads the whole upload, so every Send succeeds.
		stream, err := e.bs.Write(context.Background())
		require.NoError(t, err)
		for offset := 0; offset < len(content); offset += 64 << 10 {
			require.NoError(t, stream.Send(&bytestream.WriteRequest{ResourceName: writeName(d), WriteOffset: int64(offset), Data: content[offset : offset+64<<10]}))
		}
		require.NoError(t, stream.Send(&bytestream.WriteRequest{WriteOffset: d.SizeBytes, FinishWrite: true}))
		_, err = stream.CloseAndRecv()
		require.NoError(t, err)

		bad := bytes.Repeat([]byte("y"), 3<<20)
		_, err = e.send(&bytestream.WriteRequest{ResourceName: writeName(d), Data: bad, FinishWrite: true})
		requireCode(t, codes.InvalidArgument, err)
	})
}

func TestWrite_Canceled(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		e := newTestEnv(t, function, inmemory.New())
		content := bytes.Repeat([]byte("canceled"), 400_000)
		d := e.digestOf(content)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream, err := e.bs.Write(ctx)
		require.NoError(t, err)
		require.NoError(t, stream.Send(&bytestream.WriteRequest{ResourceName: writeName(d), Data: content[:1_000_000]}))
		requireEventually(t, func() bool { return !e.uploadsIdle(maxUploadMemory) })

		cancel()
		_, err = stream.CloseAndRecv()
		requireCode(t, codes.Canceled, err)
		requireEventually(t, func() bool { return e.uploadsIdle(maxUploadMemory) })
		require.Len(t, e.missing(t, d), 1)

		e.upload(t, content, 1_000_000)
		require.Empty(t, e.missing(t, d))
	})
}

func TestWrite_CanceledInQueue(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int
		cost int64
	}{
		{"small", smallUploadSize, smallUploadCost},
		{"large", smallUploadSize + 1, largeUploadCost},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, gitSHA1, inmemory.New())
			e.reapi.uploads = semaphore.NewWeighted(tt.cost + 1)
			// One byte is left over, which is free unless an upload waits.
			require.True(t, e.reapi.uploads.TryAcquire(tt.cost))

			content := bytes.Repeat([]byte("x"), tt.size)
			d := e.digestOf(content)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream, err := e.bs.Write(ctx)
			require.NoError(t, err)
			require.NoError(t, stream.Send(&bytestream.WriteRequest{ResourceName: writeName(d), Data: content[:10]}))
			requireEventually(t, func() bool { return !e.uploadsIdle(1) })

			cancel()
			_, err = stream.CloseAndRecv()
			requireCode(t, codes.Canceled, err)
			requireEventually(t, func() bool { return e.uploadsIdle(1) })
			require.Len(t, e.missing(t, d), 1)

			// The upload fits exactly once the budget is free again.
			e.reapi.uploads.Release(tt.cost)
			e.upload(t, content, 1_000_000)
			require.Empty(t, e.missing(t, d))
			requireEventually(t, func() bool { return e.uploadsIdle(tt.cost + 1) })
		})
	}
}

type failingPutServer struct {
	remote.RemoteProvider
	failing atomic.Bool
}

func (s *failingPutServer) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	if s.failing.Load() {
		return status.Error(codes.Unavailable, "backend is down")
	}
	return s.RemoteProvider.PutObject(ctx, key, reader)
}

func TestWrite_BackendFails(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		server := &failingPutServer{RemoteProvider: inmemory.New()}
		e := newTestEnv(t, function, server)
		content := bytes.Repeat([]byte("backend"), 1_000_000)
		d := e.digestOf(content)

		server.failing.Store(true)
		var reqs []*bytestream.WriteRequest
		for offset := 0; offset < len(content); offset += 100_000 {
			reqs = append(reqs, &bytestream.WriteRequest{ResourceName: writeName(d), WriteOffset: int64(offset), Data: content[offset : offset+100_000]})
		}
		reqs[len(reqs)-1].FinishWrite = true
		for range 20 {
			_, err := e.send(reqs...)
			requireCode(t, codes.Unavailable, err)
		}
		requireEventually(t, func() bool { return e.uploadsIdle(maxUploadMemory) })
		require.Len(t, e.missing(t, d), 1)

		server.failing.Store(false)
		e.upload(t, content, 100_000)
		require.Empty(t, e.missing(t, d))
	})
}

// recvStream is a Write stream with one message, or two if second is set: the Recv of the second closes waiting and
// returns it when release is closed. Each later Recv waits for the end of the stream. late counts the Recv calls that
// start after returned is set.
type recvStream struct {
	bytestream.ByteStream_WriteServer
	ctx      context.Context
	first    *bytestream.WriteRequest
	second   *bytestream.WriteRequest
	waiting  chan struct{}
	release  chan struct{}
	calls    atomic.Int32
	returned atomic.Bool
	late     atomic.Int32
}

func (s *recvStream) Context() context.Context {
	return s.ctx
}

func (s *recvStream) Recv() (*bytestream.WriteRequest, error) {
	if s.returned.Load() {
		s.late.Add(1)
	}
	switch s.calls.Add(1) {
	case 1:
		return s.first, nil
	case 2:
		if s.second != nil {
			close(s.waiting)
			select {
			case <-s.release:
				return s.second, nil
			case <-s.ctx.Done():
			}
		}
	}
	<-s.ctx.Done()
	return nil, status.FromContextError(s.ctx.Err()).Err()
}

// partialStore reads uploads until fail is closed and then fails. The read of the object held waits for the end of its
// context and closes holding when it starts. late counts the reads that start or end after returned is set.
type partialStore struct {
	remote.RemoteProvider
	fail     <-chan struct{}
	held     entities.Hash
	holding  chan struct{}
	returned atomic.Bool
	late     atomic.Int32
}

func (s *partialStore) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	if s.returned.Load() {
		s.late.Add(1)
	}
	if key != s.held {
		return s.RemoteProvider.GetObject(ctx, key)
	}
	close(s.holding)
	<-ctx.Done()
	if s.returned.Load() {
		s.late.Add(1)
	}
	return nil, ctx.Err()
}

func (s *partialStore) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, reader)
	}()
	<-s.fail
	// Closing the reader ends a read in progress.
	_ = reader.Close()
	<-done
	return status.Error(codes.Unavailable, "backend is down")
}

// The store reads the first message of an upload and fails while the compressor waits for the next one. That message
// arrives as Write returns. The compressor may take it, but must not start another Recv on the stream.
func TestWrite_NoRecvAfterReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	content := bytes.Repeat([]byte("a"), 200<<10)
	d := gitDigest(content)
	stream := &recvStream{
		ctx:     ctx,
		first:   &bytestream.WriteRequest{ResourceName: writeName(d), Data: content[:1024]},
		second:  &bytestream.WriteRequest{WriteOffset: 1024},
		waiting: make(chan struct{}),
		release: make(chan struct{}),
	}
	s := New(&partialStore{RemoteProvider: inmemory.New(), fail: stream.waiting}, nil, nil)
	requireCode(t, codes.Unavailable, s.Write(stream))
	stream.returned.Store(true)
	require.True(t, isIdle(s.uploads, maxUploadMemory))
	close(stream.release)
	require.Never(t, func() bool { return stream.late.Load() > 0 }, 100*time.Millisecond, time.Millisecond)
}

func TestUploadReader_Stop(t *testing.T) {
	content := []byte("content")
	d := blobDigest{function: gitSHA1, hash: gitDigest(content).Hash, size: int64(len(content))}
	buf := make([]byte, 100)

	// Data that the reader has is still returned, but no new Recv starts.
	stream := &recvStream{ctx: context.Background()}
	stream.calls.Store(1)
	r := newUploadReader(stream, &bytestream.WriteRequest{ResourceName: "name", Data: content[:3]}, d)
	r.stop()
	n, err := r.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	_, err = r.Read(buf)
	requireCode(t, codes.Aborted, err)
	require.Equal(t, int32(1), stream.calls.Load())

	// A Recv in progress does not hold up stop and ends with the stream.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream = &recvStream{ctx: ctx}
	stream.calls.Store(1)
	r = newUploadReader(stream, &bytestream.WriteRequest{ResourceName: "name"}, d)
	done := make(chan error, 1)
	go func() {
		_, err := r.Read(buf)
		done <- err
	}()
	requireEventually(t, func() bool { return stream.calls.Load() == 2 })
	r.stop()
	cancel()
	requireCode(t, codes.Canceled, <-done)
	_, err = r.Read(buf)
	requireCode(t, codes.Canceled, err)
	require.Equal(t, int32(2), stream.calls.Load())
}

func TestWrite_Concurrent(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		content := bytes.Repeat([]byte("concurrent"), 200_000)
		d := e.digestOf(content)
		var wg sync.WaitGroup
		errs := make([]error, 16)
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = e.send(
					&bytestream.WriteRequest{ResourceName: writeName(d), Data: content[:1_000_000]},
					&bytestream.WriteRequest{WriteOffset: 1_000_000, Data: content[1_000_000:], FinishWrite: true})
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		got, err := e.read(readName(d), 0, 0)
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, got))
	})
}

func TestActionResult(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		action := e.digestOf([]byte("action"))
		_, err := e.get("inst", action)
		requireCode(t, codes.NotFound, err)

		out := e.upload(t, []byte("output"), 100)
		want := &re.ActionResult{
			OutputFiles:  []*re.OutputFile{{Path: "a", Digest: out, IsExecutable: true}, {Path: "empty", Digest: e.digestOf(nil)}},
			StdoutDigest: out,
		}
		require.NoError(t, e.update(action, want))
		got, err := e.get("inst", action)
		require.NoError(t, err)
		require.True(t, proto.Equal(want, got), "%v", got)

		_, err = e.get("other", action)
		requireCode(t, codes.NotFound, err)
	})
}

func TestActionResult_NewestWins(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		ctx := context.Background()
		action := e.digestOf([]byte("action"))
		key, _, err := e.reapi.actionKey("inst", e.function, action)
		require.NoError(t, err)
		for i := range 8 {
			want := &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: e.upload(t, fmt.Appendf(nil, "output %d", i), 100)}}}
			require.NoError(t, e.update(action, want))
			require.NoError(t, e.update(action, want)) // Stores nothing.
			got, err := e.get("inst", action)
			require.NoError(t, err)
			require.True(t, proto.Equal(want, got), "round %d: %v", i, got)
			results, err := e.abfs.MapResults(ctx, key.Hash)
			require.NoError(t, err)
			require.Len(t, results, i+1)
		}

		// A result from a server whose clock is ahead does not hide a later one.
		e.upload(t, []byte("ahead"), 100)
		out := objects.HashBlobBytes([]byte("ahead"))
		ahead := &binding.REAPIActionResult{ActionKey: key.Hash, Received: time.Now().Add(time.Hour), Blobs: []entities.Hash{out}}
		require.NoError(t, ahead.Encode())
		require.NoError(t, e.abfs.PutObject(ctx, ahead.Hash, remote.NewReaderFromBytes(ahead.Encoded)))
		require.NoError(t, e.abfs.AddMapResult(ctx, key.Hash, ahead.Hash))
		want := &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: e.upload(t, []byte("repaired"), 100)}}}
		require.NoError(t, e.update(action, want))
		got, err := e.get("inst", action)
		require.NoError(t, err)
		require.True(t, proto.Equal(want, got), "%v", got)
	})
}

func TestActionResult_Tie(t *testing.T) {
	e := newTestEnv(t, gitSHA1, inmemory.New())
	received := time.Now().UTC()
	// With one action the right result could win by its place in the map.
	for i := range 8 {
		action := e.digestOf(fmt.Appendf(nil, "action %d", i))
		var want *re.ActionResult
		var highest string
		for j := range 3 {
			result := &re.ActionResult{StdoutRaw: fmt.Appendf(nil, "output %d", j)}
			message, err := proto.Marshal(result)
			require.NoError(t, err)
			if hash := e.storeResult(t, action, received, message).String(); hash > highest {
				want, highest = result, hash
			}
		}
		got, err := e.get("inst", action)
		require.NoError(t, err)
		require.True(t, proto.Equal(want, got), "action %d: %v", i, got)
	}
}

func TestActionResult_Unreadable(t *testing.T) {
	e := newTestEnv(t, gitSHA1, inmemory.New())
	action := e.digestOf([]byte("action"))
	blob := []byte("not a result")
	e.storeRaw(t, action, objects.HashBlobBytes(blob), remote.NewBlobReaderFromBytes(blob))
	e.storeResult(t, action, time.Now().Add(time.Hour), []byte{0xff})
	_, err := e.get("inst", action)
	requireCode(t, codes.NotFound, err)

	for i := range 2 {
		want := &re.ActionResult{StdoutRaw: fmt.Appendf(nil, "output %d", i)}
		require.NoError(t, e.update(action, want))
		got, err := e.get("inst", action)
		require.NoError(t, err)
		require.True(t, proto.Equal(want, got), "%v", got)
	}
	require.Equal(t, 4, e.resultCount(t, action))
}

// damagedServer returns content in place of the object damaged.
type damagedServer struct {
	remote.RemoteProvider
	damaged entities.Hash
	content []byte
}

func (s *damagedServer) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	if key == s.damaged {
		return remote.NewReaderFromBytes(s.content), nil
	}
	return s.RemoteProvider.GetObject(ctx, key)
}

func TestActionResult_DamagedHeader(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
	}{
		{"empty", ""},
		{"bad size", "result x\x00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := &damagedServer{RemoteProvider: inmemory.New(), content: []byte(tt.content)}
			e := newTestEnv(t, gitSHA1, server)
			action := e.digestOf([]byte("action"))
			server.damaged = e.storeResult(t, action, time.Now().Add(time.Hour), nil)
			_, err := e.get("inst", action)
			requireCode(t, codes.NotFound, err)

			want := &re.ActionResult{StdoutRaw: []byte("output")}
			require.NoError(t, e.update(action, want))
			got, err := e.get("inst", action)
			require.NoError(t, err)
			require.True(t, proto.Equal(want, got), "%v", got)
		})
	}
}

type failingGetServer struct {
	remote.RemoteProvider
}

func (s failingGetServer) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	return nil, status.Error(codes.Unavailable, "backend is down")
}

func TestActionResult_FetchFails(t *testing.T) {
	e := newTestEnv(t, gitSHA1, failingGetServer{inmemory.New()})
	action := e.digestOf([]byte("action"))
	require.NoError(t, e.update(action, &re.ActionResult{StdoutRaw: []byte("x")}))
	_, err := e.get("inst", action)
	requireCode(t, codes.Unavailable, err)
	requireCode(t, codes.Unavailable, e.update(action, &re.ActionResult{StdoutRaw: []byte("y")}))
	require.Equal(t, 1, e.resultCount(t, action))
}

func TestUpdateActionResult_OnlyMetadataDiffers(t *testing.T) {
	e := newTestEnv(t, gitSHA1, inmemory.New())
	action := e.digestOf([]byte("action"))
	newResult := func(stdout, worker string) *re.ActionResult {
		return &re.ActionResult{StdoutRaw: []byte(stdout), ExecutionMetadata: &re.ExecutedActionMetadata{Worker: worker}}
	}
	first := newResult("output", "worker 1")
	require.NoError(t, e.update(action, first))
	require.NoError(t, e.update(action, newResult("output", "worker 2")))
	require.NoError(t, e.update(action, &re.ActionResult{StdoutRaw: []byte("output")}))
	require.Equal(t, 1, e.resultCount(t, action))
	got, err := e.get("inst", action)
	require.NoError(t, err)
	require.True(t, proto.Equal(first, got), "%v", got)

	second := newResult("other output", "worker 1")
	require.NoError(t, e.update(action, second))
	require.Equal(t, 2, e.resultCount(t, action))
	got, err = e.get("inst", action)
	require.NoError(t, err)
	require.True(t, proto.Equal(second, got), "%v", got)
}

func TestActionResult_OutputDirectory(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		ctx := context.Background()
		action := e.digestOf([]byte("action"))
		file, nested := e.digestOf([]byte("file")), e.digestOf([]byte("nested"))
		child := &re.Directory{Files: []*re.FileNode{{Name: "n", Digest: nested}}}
		childBytes, err := proto.Marshal(child)
		require.NoError(t, err)
		treeBytes, err := proto.Marshal(&re.Tree{
			Root:     &re.Directory{Files: []*re.FileNode{{Name: "f", Digest: file}}, Directories: []*re.DirectoryNode{{Name: "d", Digest: e.digestOf(childBytes)}}},
			Children: []*re.Directory{child},
		})
		require.NoError(t, err)
		result := &re.ActionResult{OutputDirectories: []*re.OutputDirectory{{Path: "dir", TreeDigest: e.digestOf(treeBytes)}}}

		requireCode(t, codes.FailedPrecondition, e.update(action, result))
		e.upload(t, treeBytes, 100)
		e.upload(t, []byte("file"), 100)
		requireCode(t, codes.FailedPrecondition, e.update(action, result))
		_, err = e.get("inst", action)
		requireCode(t, codes.NotFound, err)
		e.upload(t, []byte("nested"), 100)
		if e.function == sha2 {
			before := e.index.lookupCount()
			require.NoError(t, e.update(action, result))
			require.Equal(t, 2, e.index.lookupCount()-before, "one lookup for the trees and one for all blobs")
		} else {
			require.NoError(t, e.update(action, result))
		}

		key, _, err := e.reapi.actionKey("inst", e.function, action)
		require.NoError(t, err)
		results, err := e.abfs.MapResults(ctx, key.Hash)
		require.NoError(t, err)
		require.Len(t, results, 1)
		stored, err := remote.FetchObject[binding.REAPIActionResult](ctx, remote.NewCompressingProvider(e.abfs), results[0])
		require.NoError(t, err)
		require.ElementsMatch(t, []entities.Hash{key.Hash, objects.HashBlobBytes(treeBytes), objects.HashBlobBytes([]byte("file")), objects.HashBlobBytes([]byte("nested"))}, stored.Links())

		// The server keeps the tree of a directory that also comes as a Directory message, and stores no new result for it.
		withRoot := proto.CloneOf(result)
		withRoot.OutputDirectories[0].RootDirectoryDigest = e.digestOf([]byte("root directory"))
		for range 2 {
			require.NoError(t, e.update(action, withRoot))
		}
		require.Equal(t, 1, e.resultCount(t, action))
		got, err := e.get("inst", action)
		require.NoError(t, err)
		require.True(t, proto.Equal(result, got), "%v", got)
	})
}

func TestUpdateActionResult_Rejects(t *testing.T) {
	forEachServer(t, func(t *testing.T, e *testEnv) {
		action := e.digestOf([]byte("action"))
		out := e.upload(t, []byte("output"), 100)
		for _, tt := range []struct {
			name   string
			code   codes.Code
			result *re.ActionResult
		}{
			{"no result", codes.InvalidArgument, nil},
			{"failed action", codes.InvalidArgument, &re.ActionResult{ExitCode: 1}},
			{"missing output", codes.FailedPrecondition, &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: e.digestOf([]byte("absent"))}}}},
			{"wrong size", codes.FailedPrecondition, &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a", Digest: &re.Digest{Hash: out.Hash, SizeBytes: 1}}}}},
			{"missing stderr", codes.FailedPrecondition, &re.ActionResult{StderrDigest: e.digestOf([]byte("absent"))}},
			{"no digest", codes.InvalidArgument, &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "a"}}}},
			{"root directory", codes.InvalidArgument, &re.ActionResult{OutputDirectories: []*re.OutputDirectory{{Path: "d", RootDirectoryDigest: out}}}},
			{"no tree", codes.InvalidArgument, &re.ActionResult{OutputDirectories: []*re.OutputDirectory{{Path: "d", TreeDigest: out}}}},
		} {
			err := e.update(action, tt.result)
			require.Equal(t, tt.code, status.Code(err), "%s: %v", tt.name, err)
		}
		_, err := e.get("inst", action)
		requireCode(t, codes.NotFound, err)
	})
}

type readOnlyServer struct {
	remote.RemoteProvider
}

func (s readOnlyServer) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	return &remote.ErrPermissionDenied{Action: "writing map result"}
}

func TestUpdateActionResult_PermissionDenied(t *testing.T) {
	e := newTestEnv(t, gitSHA1, readOnlyServer{inmemory.New()})
	action := e.digestOf([]byte("action"))
	requireCode(t, codes.PermissionDenied, e.update(action, &re.ActionResult{StdoutRaw: []byte("x")}))
	_, err := e.get("inst", action)
	requireCode(t, codes.NotFound, err)
}

func TestUpdateActionResult_ACLs(t *testing.T) {
	backend := inmemory.New()
	aclFile := filepath.Join(t.TempDir(), "acls.json")
	acls := fmt.Sprintf(`[{"server": %q, "project": %q, "acls": [{"path": %q, "Writers": ["user:writer@example.com"]}]}]`,
		entities.ABFSMetaServer, entities.ABFSMetaProject, remote.MapsACLFile)
	require.NoError(t, os.WriteFile(aclFile, []byte(acls), 0o600))
	require.NoError(t, servers.LoadAndSetACLs(context.Background(), backend, aclFile))
	store := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: backend}))
	server := servers.NewACLServer(backend, remote.NewACLEvaluator(store))

	newUserEnv := func(email string) *testEnv {
		return newTestEnv(t, gitSHA1, server, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			return handler(remote.NewContextWithUser(ctx, remote.User{Email: email}), req)
		}))
	}
	reader, writer := newUserEnv("reader@example.com"), newUserEnv("writer@example.com")
	action := gitDigest([]byte("action"))
	want := &re.ActionResult{StdoutRaw: []byte("x")}

	requireCode(t, codes.PermissionDenied, reader.update(action, want))
	_, err := reader.get("inst", action)
	requireCode(t, codes.NotFound, err)

	require.NoError(t, writer.update(action, want))
	got, err := reader.get("inst", action)
	require.NoError(t, err)
	require.True(t, proto.Equal(want, got), "%v", got)
}
