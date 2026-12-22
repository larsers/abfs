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
	"errors"
	"io"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// randomContent returns the same bytes for each call. They do not shrink when compressed.
func randomContent(size int) []byte {
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{}).Read(content)
	return content
}

// repMaxCDCCuts holds the sizes of the chunks that RepMaxCDC makes with a minimum of 2031616 bytes and no horizon. They
// are written out, so that they do not depend on the code under test.
var repMaxCDCCuts = []struct {
	size   int
	chunks []int
}{
	{0, []int{0}},
	{10, []int{10}},
	{4063231, []int{4063231}},
	{4063232, []int{2031616, 2031616}},
	{4063233, []int{2031616, 2031617}},
	{6094847, []int{2031616, 4063231}},
	{6094848, []int{2031616, 2031616, 2031616}},
	{6094849, []int{2031616, 2031616, 2031617}},
	{10158080, []int{2031616, 2031616, 2031616, 2031616, 2031616}},
	{20316165, []int{2031616, 2031616, 2031616, 2031616, 2031616, 2031616, 2031616, 2031616, 2031616, 2031621}},
}

// cutAt cuts content as repMaxCDCCuts tells.
func cutAt(t *testing.T, content []byte) [][]byte {
	t.Helper()
	for _, cuts := range repMaxCDCCuts {
		if cuts.size != len(content) {
			continue
		}
		pieces := make([][]byte, len(cuts.chunks))
		for i, size := range cuts.chunks {
			pieces[i], content = content[:size], content[size:]
		}
		require.Empty(t, content)
		return pieces
	}
	require.Failf(t, "no cuts", "repMaxCDCCuts has no entry for %d bytes", len(content))
	return nil
}

// chunkStore is an in-memory server that can lose objects and fail in other ways. It reads an upload before it takes the lock of the in-memory
// server, because the upload of a joined blob reads other objects.
type chunkStore struct {
	remote.RemoteProvider
	mu      sync.Mutex
	lost    map[entities.Hash]bool
	sizes   map[entities.Hash]int64
	puts    map[entities.Hash]int
	lookups int
	// failing is the object whose uploads fail.
	failing entities.Hash
	// faster holds blobs that another upload stores just before the first one of the test arrives.
	faster map[entities.Hash][]byte
	// damaged is a chunk whose content is wrong from its read number damagedFrom on.
	damaged     entities.Hash
	damagedFrom int
	reads       int
	// contents replaces the content of blobs when they are read.
	contents map[entities.Hash][]byte
	// Uploads wait until gate is closed, if it is set, and waiting counts them.
	gate    chan struct{}
	waiting int
}

func newChunkStore() *chunkStore {
	return &chunkStore{
		RemoteProvider: inmemory.New(),
		lost:           make(map[entities.Hash]bool),
		sizes:          make(map[entities.Hash]int64),
		puts:           make(map[entities.Hash]int),
		faster:         make(map[entities.Hash][]byte),
		contents:       make(map[entities.Hash][]byte),
	}
}

func (s *chunkStore) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == s.damaged {
		s.reads++
		if s.reads >= s.damagedFrom {
			return remote.NewBlobReaderFromBytes(make([]byte, minChunkSize)), nil
		}
	}
	if content, ok := s.contents[key]; ok {
		return remote.NewBlobReaderFromBytes(content), nil
	}
	return s.RemoteProvider.GetObject(ctx, key)
}

func (s *chunkStore) Headers(ctx context.Context, keys []entities.Hash) ([]entities.ObjectHeader, error) {
	headers, err := s.RemoteProvider.Headers(ctx, keys)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	for i, key := range keys {
		if s.lost[key] {
			headers[i] = entities.ObjectHeader{}
		}
		if size, ok := s.sizes[key]; ok {
			headers[i] = entities.ObjectHeader{Type: entities.ObjectTypeBlob, Size: size}
		}
	}
	return headers, err
}

func (s *chunkStore) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	s.mu.Lock()
	faster, ok := s.faster[key]
	s.mu.Unlock()
	if ok {
		// Like the real store, it reads nothing of a blob that it has.
		return s.RemoteProvider.PutObject(ctx, key, remote.NewBlobReaderFromBytes(faster))
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if key == s.failing {
		s.mu.Unlock()
		return status.Error(codes.Unavailable, "backend is down")
	}
	s.waiting++
	gate := s.gate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	s.puts[key]++
	delete(s.lost, key)
	s.mu.Unlock()
	return s.RemoteProvider.PutObject(ctx, key, remote.NewContentReader(io.NopCloser(bytes.NewReader(content)), reader.Encoding()))
}

func (s *chunkStore) lose(content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lost[objects.HashBlobBytes(content)] = true
}

func (s *chunkStore) setFailing(key entities.Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = key
}

// damage makes the content of key wrong from its read number from on. With the zero hash, no content is wrong.
func (s *chunkStore) damage(key entities.Hash, from int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.damaged, s.damagedFrom, s.reads = key, from, 0
}

func (s *chunkStore) putCount(content []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts[objects.HashBlobBytes(content)]
}

func (s *chunkStore) setGate(gate chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate, s.waiting = gate, 0
}

func (s *chunkStore) counts() (lookups, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups, s.waiting
}

func (x *memoryChunks) get(d *re.Digest, function re.DigestFunction_Value) []*re.Digest {
	chunks, _ := x.LookupChunks(context.Background(), function, d.Hash)
	return chunks
}

func (e *testEnv) chunkResponses(ctx context.Context, d *re.Digest) ([]*re.GetChunkMappingResponse, error) {
	stream, err := e.cas.GetChunkMapping(ctx, &re.GetChunkMappingRequest{BlobDigest: d, DigestFunction: e.function, ChunkingFunction: re.ChunkingFunction_REP_MAX_CDC})
	if err != nil {
		return nil, err
	}
	var responses []*re.GetChunkMappingResponse
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return responses, nil
		}
		if err != nil {
			return nil, err
		}
		responses = append(responses, resp)
	}
}

func (e *testEnv) chunksOf(d *re.Digest) ([]*re.Digest, error) {
	responses, err := e.chunkResponses(context.Background(), d)
	var chunks []*re.Digest
	for _, r := range responses {
		chunks = append(chunks, r.ChunkDigests...)
	}
	return chunks, err
}

// requireChunks checks that chunks are the ones of content.
func (e *testEnv) requireChunks(t *testing.T, content []byte, chunks []*re.Digest) {
	t.Helper()
	pieces := cutAt(t, content)
	require.Len(t, chunks, len(pieces))
	for i, piece := range pieces {
		require.True(t, proto.Equal(e.digestOf(piece), chunks[i]), "chunk %d: %v", i, chunks[i])
	}
}

func (e *testEnv) register(d *re.Digest, lists ...[]*re.Digest) error {
	stream, err := e.cas.RegisterChunkMapping(context.Background())
	if err != nil {
		return err
	}
	for i, list := range lists {
		req := &re.RegisterChunkMappingRequest{ChunkDigests: list}
		if i == 0 {
			req.BlobDigest, req.DigestFunction, req.ChunkingFunction = d, e.function, re.ChunkingFunction_REP_MAX_CDC
		}
		if err := stream.Send(req); err != nil {
			break // CloseAndRecv returns the reason.
		}
	}
	resp, err := stream.CloseAndRecv()
	if err == nil && !proto.Equal(d, resp.BlobDigest) {
		return errors.New("the answer has another digest")
	}
	return err
}

func TestGetChunkMapping(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		store := newChunkStore()
		e := newTestEnv(t, function, store)
		for i, cuts := range repMaxCDCCuts {
			size := cuts.size
			// Another offset for each size, so that the blobs share no chunk.
			content := randomContent(size + i)[i:]
			if size > 0 {
				_, err := e.chunksOf(e.digestOf(content))
				requireCode(t, codes.NotFound, err)
				e.upload(t, content, 1<<20)
			}
			d := e.digestOf(content)
			chunks, err := e.chunksOf(d)
			require.NoError(t, err)
			e.requireChunks(t, content, chunks)
			require.Empty(t, e.missing(t, chunks...))
			require.True(t, bytes.Equal(content, e.batchDownload(t, chunks...)), "size %d", size)

			again, err := e.chunksOf(d)
			require.NoError(t, err)
			e.requireChunks(t, content, again)
			if size >= cutSize {
				require.Len(t, e.chunks.get(d, function), len(chunks))
				for _, piece := range cutAt(t, content) {
					require.Equal(t, 1, store.putCount(piece), "size %d", size)
				}
			} else {
				require.Empty(t, e.chunks.get(d, function))
			}
		}
		require.True(t, e.uploadsIdle(maxUploadMemory))
		require.True(t, isIdle(e.reapi.cutBudget, maxCutMemory))
		require.True(t, isIdle(e.reapi.readBudget, maxReadMemory))
	})
}

// The chunks can come from a client that names them by Git SHA-1. The server then has to learn their SHA-256 hashes.
func TestGetChunkMapping_ChunksWithoutSHA256(t *testing.T) {
	e := newTestEnv(t, sha2, newChunkStore())
	content := randomContent(3 * minChunkSize)
	for _, piece := range cutAt(t, content) {
		require.NoError(t, e.abfs.PutObject(context.Background(), objects.HashBlobBytes(piece), remote.NewBlobReaderFromBytes(piece)))
		require.Len(t, e.missing(t, e.digestOf(piece)), 1)
	}
	chunks, err := e.chunksOf(e.upload(t, content, 1<<20))
	require.NoError(t, err)
	e.requireChunks(t, content, chunks)
	require.True(t, bytes.Equal(content, e.batchDownload(t, chunks...)))
}

func TestGetChunkMapping_StoreFails(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, sha2, store)
	content := randomContent(5 * minChunkSize)
	d := e.upload(t, content, 1<<20)
	store.setFailing(objects.HashBlobBytes(cutAt(t, content)[2]))
	_, err := e.chunksOf(d)
	requireCode(t, codes.Unavailable, err)
	require.Empty(t, e.chunks.get(d, sha2))
	require.True(t, isIdle(e.reapi.cutBudget, maxCutMemory))

	store.setFailing(entities.Hash{})
	chunks, err := e.chunksOf(d)
	require.NoError(t, err)
	e.requireChunks(t, content, chunks)
	require.True(t, bytes.Equal(content, e.batchDownload(t, chunks...)))
}

// Uploads must not wait for cuts, neither for running ones nor for those in the queue.
func TestGetChunkMapping_UploadsDuringCuts(t *testing.T) {
	e := newTestEnv(t, gitSHA1, newChunkStore())
	content := randomContent(3 * minChunkSize)
	d := e.upload(t, content, 1<<20)
	// One byte is left over, which is free unless a cut waits.
	require.True(t, e.reapi.cutBudget.TryAcquire(maxCutMemory-1))
	cut := make(chan error, 1)
	go func() {
		_, err := e.chunksOf(d)
		cut <- err
	}()
	requireEventually(t, func() bool { return !isIdle(e.reapi.cutBudget, 1) })

	require.True(t, e.uploadsIdle(maxUploadMemory), "a cut takes memory of the uploads")
	e.upload(t, content[1:], 1<<20)
	e.batchUpload(t, content[2:minChunkSize])

	e.reapi.cutBudget.Release(maxCutMemory - 1)
	require.NoError(t, <-cut)
	require.True(t, isIdle(e.reapi.cutBudget, maxCutMemory))
}

func TestGetChunkMapping_BlobOfABFSClient(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		e := newTestEnv(t, function, newChunkStore())
		content := randomContent(cutSize + 1)
		require.NoError(t, e.abfs.PutObject(context.Background(), objects.HashBlobBytes(content), remote.NewBlobReaderFromBytes(content)))
		chunks, err := e.chunksOf(e.digestOf(content))
		if function == sha2 {
			// The server learns the SHA-256 hash of a blob only from an upload.
			requireCode(t, codes.NotFound, err)
			return
		}
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, e.batchDownload(t, chunks...)))
	})
}

func TestGetChunkMapping_RepeatedChunk(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, sha2, store)
	content := make([]byte, 5*minChunkSize)
	chunks, err := e.chunksOf(e.upload(t, content, 1<<20))
	require.NoError(t, err)
	e.requireChunks(t, content, chunks)
	require.Equal(t, 1, store.putCount(content[:minChunkSize]))
}

func TestGetChunkMapping_LostChunk(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		store := newChunkStore()
		e := newTestEnv(t, function, store)
		content := randomContent(3 * minChunkSize)
		d := e.upload(t, content, 1<<20)
		_, err := e.chunksOf(d)
		require.NoError(t, err)
		lost := cutAt(t, content)[1]
		store.lose(lost)
		require.Len(t, e.missing(t, e.digestOf(lost)), 1)

		chunks, err := e.chunksOf(d)
		require.NoError(t, err)
		e.requireChunks(t, content, chunks)
		require.Empty(t, e.missing(t, chunks...))
		require.Equal(t, 2, store.putCount(lost))
	})
}

func TestGetChunkMapping_BadEntry(t *testing.T) {
	e := newTestEnv(t, sha2, newChunkStore())
	content := randomContent(3 * minChunkSize)
	d := e.upload(t, content, 1<<20)
	good, err := e.chunksOf(d)
	require.NoError(t, err)
	larger := &re.Digest{Hash: good[1].Hash, SizeBytes: minChunkSize + 1}
	smaller := &re.Digest{Hash: good[2].Hash, SizeBytes: minChunkSize - 1}
	for _, tt := range []struct {
		name  string
		entry []*re.Digest
	}{
		{"too short", good[:2]},
		{"too long", append(slices.Clone(good), good[0])},
		{"other cuts", []*re.Digest{good[0], larger, smaller}},
		{"invalid hash", []*re.Digest{good[0], {Hash: "xyz", SizeBytes: minChunkSize}, good[2]}},
		{"other function", []*re.Digest{good[0], gitDigest(content[minChunkSize : 2*minChunkSize]), good[2]}},
		{"absent chunk", []*re.Digest{good[0], {Hash: d.Hash, SizeBytes: minChunkSize}, good[2]}},
	} {
		require.NoError(t, e.chunks.StoreChunks(context.Background(), sha2, d.Hash, tt.entry))
		chunks, err := e.chunksOf(d)
		require.NoError(t, err, tt.name)
		e.requireChunks(t, content, chunks)
		require.Len(t, e.chunks.get(d, sha2), 3, tt.name)
	}
}

// The in-memory server does not check hashes, so it can hold a blob with the content of another one.
func TestGetChunkMapping_DamagedBlob(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		store := newChunkStore()
		e := newTestEnv(t, function, store)
		content := randomContent(cutSize)
		d, name := e.digestOf(content), objects.HashBlobBytes(content)
		require.NoError(t, e.abfs.PutObject(context.Background(), name, remote.NewBlobReaderFromBytes(content)))
		damaged := bytes.Clone(content)
		damaged[cutSize-1]++
		store.contents[name] = damaged
		if function == sha2 {
			require.NoError(t, e.index.StoreSHA256(context.Background(), entities.NewSHA256(d.Hash), IndexedBlob{Hash: name, Size: d.SizeBytes}))
		}
		_, err := e.chunksOf(d)
		requireCode(t, codes.DataLoss, err)
		require.Empty(t, e.chunks.get(d, function))
	})
}

func TestGetChunkMapping_Concurrent(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, sha2, store)
	content := randomContent(3 * minChunkSize)
	d := e.upload(t, content, 1<<20)
	var wg sync.WaitGroup
	results := make([][]*re.Digest, 16)
	errs := make([]error, len(results))
	for i := range results {
		wg.Go(func() { results[i], errs[i] = e.chunksOf(d) })
	}
	wg.Wait()
	for i, chunks := range results {
		require.NoError(t, errs[i])
		e.requireChunks(t, content, chunks)
	}
	for _, piece := range cutAt(t, content) {
		require.Equal(t, 1, store.putCount(piece))
	}
}

func TestGetChunkMapping_FirstCallerLeaves(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, gitSHA1, store)
	content := randomContent(3 * minChunkSize)
	d := e.upload(t, content, 1<<20)
	gate := make(chan struct{})
	store.setGate(gate)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := e.chunkResponses(ctx, d)
		first <- err
	}()
	requireEventually(t, func() bool { _, waiting := store.counts(); return waiting == 3 })

	before, _ := store.counts()
	type answer struct {
		chunks []*re.Digest
		err    error
	}
	second := make(chan answer, 1)
	go func() {
		chunks, err := e.chunksOf(d)
		second <- answer{chunks, err}
	}()
	requireEventually(t, func() bool { lookups, _ := store.counts(); return lookups > before })
	cancel()
	requireCode(t, codes.Canceled, <-first)
	close(gate)
	got := <-second
	require.NoError(t, got.err)
	e.requireChunks(t, content, got.chunks)
	for _, piece := range cutAt(t, content) {
		require.Equal(t, 1, store.putCount(piece))
	}
	requireEventually(t, func() bool { return isIdle(e.reapi.cutBudget, maxCutMemory) })
}

func TestGetChunkMapping_LongList(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, gitSHA1, store)
	// Nobody reads the blob, so only its header has to exist.
	const count = digestsPerMessage + 1
	d := &re.Digest{Hash: objects.HashBlobBytes([]byte("large")).String(), SizeBytes: count * minChunkSize}
	store.sizes[entities.NewHash(d.Hash)] = d.SizeBytes
	chunk := e.batchUpload(t, randomContent(minChunkSize))[0]
	require.NoError(t, e.chunks.StoreChunks(context.Background(), gitSHA1, d.Hash, slices.Repeat([]*re.Digest{chunk}, count)))

	responses, err := e.chunkResponses(context.Background(), d)
	require.NoError(t, err)
	require.Len(t, responses, 2)
	require.Len(t, responses[0].ChunkDigests, digestsPerMessage)
	require.Equal(t, re.ChunkingFunction_REP_MAX_CDC, responses[0].ChunkingFunction)
	require.Len(t, responses[1].ChunkDigests, 1)
}

func TestRegisterChunkMapping(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		store := newChunkStore()
		e := newTestEnv(t, function, store)
		// More chunks than the server reads ahead.
		content := randomContent((joinWindow+2)*minChunkSize + 5)
		d, pieces := e.digestOf(content), cutAt(t, content)
		chunks := e.batchUpload(t, pieces...)
		require.NoError(t, e.register(d, chunks[:3], nil, chunks[3:]))

		require.Empty(t, e.missing(t, d))
		got, err := e.read(readName(d), 0, 0)
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, got))
		require.Len(t, e.chunks.get(d, function), len(chunks))
		mapped, err := e.chunksOf(d)
		require.NoError(t, err)
		e.requireChunks(t, content, mapped)
		require.Equal(t, 1, store.putCount(pieces[0]), "the server cut the blob again")
		requireEventually(t, func() bool { return e.uploadsIdle(maxUploadMemory) })
	})
}

func TestRegisterChunkMapping_OtherCuts(t *testing.T) {
	content := randomContent(cutSize)
	for _, tt := range []struct {
		name   string
		pieces [][]byte
	}{
		{"two chunks", [][]byte{content[:minChunkSize+1], content[minChunkSize+1:]}},
		{"many small chunks", slices.Collect(slices.Chunk(content, 64<<10))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, gitSHA1, newChunkStore())
			d := e.digestOf(content)
			require.NoError(t, e.register(d, e.batchUpload(t, tt.pieces...)))
			got, err := e.read(readName(d), 0, 0)
			require.NoError(t, err)
			require.True(t, bytes.Equal(content, got))

			// The answer names RepMaxCDC, so it must have the cuts of that function.
			require.Empty(t, e.chunks.get(d, gitSHA1))
			mapped, err := e.chunksOf(d)
			require.NoError(t, err)
			e.requireChunks(t, content, mapped)
		})
	}
}

func TestRegisterChunkMapping_FasterUpload(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		store := newChunkStore()
		e := newTestEnv(t, function, store)
		content := randomContent(3 * minChunkSize)
		d := e.digestOf(content)
		chunks := e.batchUpload(t, cutAt(t, content)...)
		store.faster[objects.HashBlobBytes(content)] = content
		require.NoError(t, e.register(d, chunks))

		require.Empty(t, e.missing(t, d))
		got, err := e.read(readName(d), 0, 0)
		require.NoError(t, err)
		require.True(t, bytes.Equal(content, got))
		if function == sha2 {
			require.Len(t, e.chunks.get(d, function), len(chunks), "the first pass verified the list")
		}
		mapped, err := e.chunksOf(d)
		require.NoError(t, err)
		e.requireChunks(t, content, mapped)
	})
}

// chunkMappingStream is a RegisterChunkMapping stream with one request.
type chunkMappingStream struct {
	re.ContentAddressableStorage_RegisterChunkMappingServer
	ctx  context.Context
	req  *re.RegisterChunkMappingRequest
	sent bool
}

func (s *chunkMappingStream) Context() context.Context {
	return s.ctx
}

func (s *chunkMappingStream) Recv() (*re.RegisterChunkMappingRequest, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return s.req, nil
}

// The store reads the first chunks of a join and fails while a chunk after the first window is read. The join must end
// that read before it returns, and start no other.
func TestRegisterChunkMapping_NoReadsAfterReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := inmemory.New()
	content := randomContent((joinWindow+2)*minChunkSize + 5)
	pieces := cutAt(t, content)
	chunks := make([]*re.Digest, len(pieces))
	for i, piece := range pieces {
		require.NoError(t, inner.PutObject(ctx, objects.HashBlobBytes(piece), remote.NewBlobReaderFromBytes(piece)))
		chunks[i] = gitDigest(piece)
	}
	store := &partialStore{RemoteProvider: inner, held: objects.HashBlobBytes(pieces[joinWindow]), holding: make(chan struct{})}
	store.fail = store.holding
	s := New(store, nil, &memoryChunks{entries: make(map[string][]*re.Digest)})
	stream := &chunkMappingStream{ctx: ctx, req: &re.RegisterChunkMappingRequest{
		BlobDigest:       gitDigest(content),
		DigestFunction:   gitSHA1,
		ChunkingFunction: re.ChunkingFunction_REP_MAX_CDC,
		ChunkDigests:     chunks,
	}}
	requireCode(t, codes.Unavailable, s.RegisterChunkMapping(stream))
	store.returned.Store(true)
	require.True(t, isIdle(s.uploads, maxUploadMemory))
	// gRPC cancels the stream once the handler returned.
	cancel()
	require.Never(t, func() bool { return store.late.Load() > 0 }, 100*time.Millisecond, time.Millisecond)
}

func TestRegisterChunkMapping_SHA256WithoutTempDir(t *testing.T) {
	e := newTestEnv(t, sha2, newChunkStore())
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	content := randomContent(3 * minChunkSize)
	d := e.digestOf(content)
	require.NoError(t, e.register(d, e.batchUpload(t, cutAt(t, content)...)))
	got, err := e.read(readName(d), 0, 0)
	require.NoError(t, err)
	require.True(t, bytes.Equal(content, got))
}

// A join by SHA-256 reads the chunks twice and must check the content each time.
func TestRegisterChunkMapping_DamagedChunk(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, sha2, store)
	content := randomContent(3 * minChunkSize)
	d, name, pieces := e.digestOf(content), objects.HashBlobBytes(content), cutAt(t, content)
	chunks := e.batchUpload(t, pieces...)
	for _, pass := range []int{1, 2} {
		store.damage(objects.HashBlobBytes(pieces[1]), pass)
		requireCode(t, codes.InvalidArgument, e.register(d, chunks))
		headers, err := e.abfs.Headers(context.Background(), []entities.Hash{name})
		require.NoError(t, err)
		require.False(t, headers[0].IsBlob(), "pass %d", pass)
		require.Equal(t, len(chunks), e.index.size(), "pass %d", pass)
		require.Empty(t, e.chunks.get(d, sha2), "pass %d", pass)
	}
	store.damage(entities.Hash{}, 0)
	require.NoError(t, e.register(d, chunks))
	require.Empty(t, e.missing(t, d))
}

func TestRegisterChunkMapping_Rejects(t *testing.T) {
	forEachFunction(t, func(t *testing.T, function re.DigestFunction_Value) {
		e := newTestEnv(t, function, newChunkStore())
		content := randomContent(3 * minChunkSize)
		d, pieces := e.digestOf(content), cutAt(t, content)
		chunks := e.batchUpload(t, pieces...)
		tiny := e.batchUpload(t, []byte("x"))[0]
		other := e.digestOf(append([]byte("y"), content[1:]...))
		absent := &re.Digest{Hash: d.Hash, SizeBytes: minChunkSize}
		oversized := &re.Digest{Hash: tiny.Hash, SizeBytes: cutSize}
		huge := &re.Digest{Hash: d.Hash, SizeBytes: 1 << 60}
		endless := slices.Repeat([][]*re.Digest{slices.Repeat([]*re.Digest{tiny}, digestsPerMessage)}, maxJoinChunks/digestsPerMessage+1)
		for _, tt := range []struct {
			name   string
			digest *re.Digest
			lists  [][]*re.Digest
			code   codes.Code
		}{
			{"no request", d, nil, codes.InvalidArgument},
			{"no digest", nil, [][]*re.Digest{chunks}, codes.InvalidArgument},
			{"no chunks", d, [][]*re.Digest{nil, nil}, codes.InvalidArgument},
			{"too short", d, [][]*re.Digest{chunks[:2]}, codes.InvalidArgument},
			{"too long", d, [][]*re.Digest{{chunks[0], chunks[1], {Hash: chunks[2].Hash, SizeBytes: minChunkSize + 1}}}, codes.InvalidArgument},
			{"endless list", huge, endless, codes.InvalidArgument},
			{"chunk too large", d, [][]*re.Digest{{oversized, chunks[2]}}, codes.InvalidArgument},
			{"invalid chunk", d, [][]*re.Digest{{chunks[0], {Hash: "xyz", SizeBytes: minChunkSize}, chunks[2]}}, codes.InvalidArgument},
			{"wrong order", d, [][]*re.Digest{{chunks[1], chunks[0], chunks[2]}}, codes.InvalidArgument},
			{"wrong hash", other, [][]*re.Digest{chunks}, codes.InvalidArgument},
			{"missing chunk", d, [][]*re.Digest{{chunks[0], absent, chunks[2]}}, codes.NotFound},
		} {
			requireCode(t, tt.code, e.register(tt.digest, tt.lists...))
			require.Len(t, e.missing(t, d, other), 2, tt.name)
			require.Empty(t, e.chunks.get(d, function), tt.name)
			require.Empty(t, e.chunks.get(other, function), tt.name)
			requireEventually(t, func() bool { return e.uploadsIdle(maxUploadMemory) })
		}
		require.NoError(t, e.register(d, chunks))
	})
}

func TestRegisterChunkMapping_ExistingBlob(t *testing.T) {
	store := newChunkStore()
	e := newTestEnv(t, gitSHA1, store)
	content := randomContent(cutSize)
	d := e.upload(t, content, 1<<20)
	absent := &re.Digest{Hash: gitDigest([]byte("absent")).Hash, SizeBytes: 1}
	// Every message is read before the answer, so every Send succeeds.
	stream, err := e.cas.RegisterChunkMapping(context.Background())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&re.RegisterChunkMappingRequest{BlobDigest: d, DigestFunction: gitSHA1, ChunkDigests: []*re.Digest{absent}}))
	for range 20 {
		require.NoError(t, stream.Send(&re.RegisterChunkMappingRequest{ChunkDigests: slices.Repeat([]*re.Digest{absent}, digestsPerMessage)}))
	}
	_, err = stream.CloseAndRecv()
	require.NoError(t, err)
	require.Empty(t, e.chunks.get(d, gitSHA1))
	require.Equal(t, 1, store.putCount(content))
}

func TestServerWithoutChunkIndex(t *testing.T) {
	e := newTestEnv(t, gitSHA1, newChunkStore())
	e.reapi.chunks = nil
	caps, err := e.caps.GetCapabilities(context.Background(), &re.GetCapabilitiesRequest{})
	require.NoError(t, err)
	require.False(t, caps.CacheCapabilities.SplitBlobSupport)
	require.False(t, caps.CacheCapabilities.SpliceBlobSupport)
	require.Nil(t, caps.CacheCapabilities.RepMaxCdcParams)
	require.Less(t, caps.HighApiVersion.Minor, int32(13))
	require.EqualValues(t, maxBatchSize, caps.CacheCapabilities.MaxBatchTotalSizeBytes)

	content := []byte("content")
	d := e.batchUpload(t, content)[0]
	require.Equal(t, content, e.batchDownload(t, d))
	_, err = e.chunksOf(d)
	requireCode(t, codes.Unimplemented, err)
	requireCode(t, codes.Unimplemented, e.register(d, []*re.Digest{d}))
}
