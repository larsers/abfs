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

package filesystem

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/ninja-go/xxmap"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	rbemodel "github.com/google/abfs/shared/rbe/model"
)

// fakeBlobStore counts how often each blob is read.
type fakeBlobStore struct {
	entities.CASStore
	mu    sync.Mutex
	blobs map[entities.Hash][]byte
	opens map[entities.Hash]int
	// gate, if set, holds back every read.
	gate chan struct{}
}

func newFakeBlobStore() *fakeBlobStore {
	return &fakeBlobStore{blobs: make(map[entities.Hash][]byte), opens: make(map[entities.Hash]int)}
}

func (f *fakeBlobStore) put(content []byte) entities.Hash {
	f.mu.Lock()
	defer f.mu.Unlock()
	hash := objects.HashBlobBytes(content)
	f.blobs[hash] = bytes.Clone(content)
	return hash
}

func (f *fakeBlobStore) OpenBlob(ctx context.Context, hash entities.Hash) (io.ReadCloser, error) {
	f.mu.Lock()
	f.opens[hash]++
	content, ok := f.blobs[hash]
	f.mu.Unlock()
	if f.gate != nil {
		<-f.gate
	}
	if !ok {
		return nil, entities.NotExistErrf("blob %s not found", hash)
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

// lazyCasfs is a mockCasfs whose hashes are those of the files, which it stores when asked for one, as casfs does.
type lazyCasfs struct {
	mockCasfs
	store *fakeBlobStore
	lazy  map[string]entities.HashStat
	aris  map[string]string
	// onSnapshot, if set, runs after a hash was taken.
	onSnapshot func(p string)
	setHashErr error
}

func (l *lazyCasfs) MkdirAll(p string, mode entities.FileMode) error {
	return os.MkdirAll(filepath.Join(l.mountPoint, p), os.FileMode(mode))
}

func (l *lazyCasfs) ARISize(p string) (string, int64, error) {
	ari, ok := l.aris[p]
	if !ok {
		return "", 0, syscall.EOPNOTSUPP
	}
	return ari, 0, nil
}

func (l *lazyCasfs) BackendStat(p string) (*bindcas.CASBackendStat, error) {
	fi, err := l.Lstat(p)
	if err != nil {
		return nil, err
	}
	if ari, ok := l.aris[p]; ok {
		return &bindcas.CASBackendStat{IsARI: true, ARI: ari, Mode: fi.Mode()}, nil
	}
	stat := &bindcas.CASBackendStat{Mode: fi.Mode()}
	if hs, ok := l.lazy[p]; ok {
		stat.Hash, stat.Size = bindcas.CASHash(&hs.Hash), hs.Size
		return stat, nil
	}
	if fi.Mode().IsRegular() {
		content, err := os.ReadFile(filepath.Join(l.mountPoint, p))
		if err != nil {
			return nil, err
		}
		hash := l.store.put(content)
		stat.Hash, stat.Size = bindcas.CASHash(&hash), int64(len(content))
	}
	if l.onSnapshot != nil {
		l.onSnapshot(p)
	}
	return stat, nil
}

func (l *lazyCasfs) Remove(p string) error {
	delete(l.lazy, p)
	delete(l.aris, p)
	delete(l.dirtyMap, p)
	return os.Remove(filepath.Join(l.mountPoint, p))
}

func (l *lazyCasfs) SetHashSize(p string, hash entities.Hash, size int64) error {
	if l.setHashErr != nil {
		return l.setHashErr
	}
	if l.dirtyMap[p] {
		return syscall.EINVAL
	}
	l.lazy[p] = entities.HashStat{Hash: hash, Size: size}
	return nil
}

func newREAPIMount(t *testing.T) (*CasfsMount, *lazyCasfs) {
	store := newFakeBlobStore()
	casfs := &lazyCasfs{
		mockCasfs: mockCasfs{mountPoint: t.TempDir(), dirtyMap: make(map[string]bool)},
		store:     store,
		lazy:      make(map[string]entities.HashStat),
		aris:      make(map[string]string),
	}
	m := NewCasfsMount(nil)
	m.casfs = casfs
	m.mountPoint = casfs.mountPoint
	m.store = store
	m.pairs = NewHashPairs(store, m.digestMap)
	m.tapRecords = NewTapRecords()
	return m, casfs
}

func (l *lazyCasfs) write(t *testing.T, p, content string, perm os.FileMode) {
	full := filepath.Join(l.mountPoint, p)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
	require.NoError(t, os.WriteFile(full, []byte(content), perm))
	require.NoError(t, os.Chmod(full, perm))
}

func pairOf(content []byte) HashPair {
	return HashPair{SHA256: sha256.Sum256(content), Hash: objects.HashBlobBytes(content), Size: int64(len(content))}
}

func TestHashPairs_Make(t *testing.T) {
	ctx := context.Background()
	store := newFakeBlobStore()
	pairs := NewHashPairs(store, xxmap.NewStringMap[entities.SHA256]())
	want := pairOf([]byte("content"))

	_, ok := pairs.ByHash(want.Hash)
	require.False(t, ok)
	_, err := pairs.Make(ctx, want.Hash)
	require.True(t, entities.IsNotExist(err))

	// A failure is not remembered.
	store.put([]byte("content"))
	got, err := pairs.Make(ctx, want.Hash)
	require.NoError(t, err)
	require.Equal(t, want, got)

	got, ok = pairs.BySHA256(want.SHA256)
	require.True(t, ok)
	require.Equal(t, want, got)
	require.Equal(t, want.SHA256, pairs.KnownSHA256(want.Hash))

	_, err = pairs.Make(ctx, want.Hash)
	require.NoError(t, err)
	require.Equal(t, 2, store.opens[want.Hash])
}

func TestHashPairs_MakeConcurrently(t *testing.T) {
	store := newFakeBlobStore()
	store.gate = make(chan struct{})
	pairs := NewHashPairs(store, xxmap.NewStringMap[entities.SHA256]())
	want := pairOf([]byte("content"))
	store.put([]byte("content"))

	// The first caller gives up, which must not fail the second one.
	ctx, cancel := context.WithCancel(context.Background())
	got := make([]HashPair, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = pairs.Make(ctx, want.Hash)
		}()
	}
	cancel()
	close(store.gate)
	wg.Wait()

	require.Equal(t, []error{nil, nil}, errs)
	require.Equal(t, []HashPair{want, want}, got)
	require.Equal(t, 1, store.opens[want.Hash])
}

func TestHashPairs_Empty(t *testing.T) {
	store := newFakeBlobStore()
	pairs := NewHashPairs(store, xxmap.NewStringMap[entities.SHA256]())
	want := pairOf(nil)

	got, err := pairs.Make(context.Background(), entities.EmptyFileHash)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, ok := pairs.BySHA256(want.SHA256)
	require.True(t, ok)
	require.Equal(t, want, got)
	require.Empty(t, store.opens)
}

func TestHashPairs_Add(t *testing.T) {
	a, b := pairOf([]byte("a")), pairOf([]byte("b"))
	pairs := NewHashPairs(newFakeBlobStore(), xxmap.NewStringMap[entities.SHA256]())
	require.NoError(t, pairs.Add(a))
	require.NoError(t, pairs.Add(a))

	require.ErrorContains(t, pairs.Add(HashPair{SHA256: b.SHA256, Hash: a.Hash, Size: a.Size}), "belongs to")
	require.ErrorContains(t, pairs.Add(HashPair{SHA256: a.SHA256, Hash: b.Hash, Size: a.Size}), "belongs to")
	require.ErrorContains(t, pairs.Add(HashPair{SHA256: a.SHA256, Hash: a.Hash, Size: 2}), "belongs to")
	require.ErrorContains(t, pairs.Add(HashPair{SHA256: pairOf(nil).SHA256, Hash: b.Hash}), "belongs to")
	require.ErrorContains(t, pairs.Add(HashPair{SHA256: b.SHA256}), "invalid")

	// None of them left a trace.
	require.NoError(t, pairs.Add(b))
	got, ok := pairs.ByHash(a.Hash)
	require.True(t, ok)
	require.Equal(t, a, got)
}

// Of pairs that belong together, all or none are added.
func TestHashPairs_AddTogether(t *testing.T) {
	a, b, c := pairOf([]byte("a")), pairOf([]byte("b")), pairOf([]byte("c"))
	pairs := NewHashPairs(newFakeBlobStore(), xxmap.NewStringMap[entities.SHA256]())
	require.NoError(t, pairs.Add(a))

	wrong := HashPair{SHA256: c.SHA256, Hash: a.Hash, Size: a.Size}
	require.ErrorContains(t, pairs.Add(a, b, wrong), "belongs to")
	wrong.Hash = b.Hash
	require.ErrorContains(t, pairs.Add(b, wrong), "belongs to")
	_, ok := pairs.ByHash(b.Hash)
	require.False(t, ok)
	_, ok = pairs.BySHA256(b.SHA256)
	require.False(t, ok)
	_, ok = pairs.ByHash(a.Hash)
	require.True(t, ok)

	require.NoError(t, pairs.Add(a, b, b, c))
	got, ok := pairs.ByHash(c.Hash)
	require.True(t, ok)
	require.Equal(t, c, got)
}

func TestHashPairs_DigestMap(t *testing.T) {
	store := newFakeBlobStore()
	digestMap := xxmap.NewStringMap[entities.SHA256]()
	pairs := NewHashPairs(store, digestMap)
	want := pairOf([]byte("source"))
	digestMap.Put(want.Hash.String(), want.SHA256)

	require.Equal(t, want.SHA256, pairs.KnownSHA256(want.Hash))
	_, ok := pairs.BySHA256(want.SHA256)
	require.False(t, ok)

	got, err := pairs.makeSized(context.Background(), want.Hash, want.Size)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, ok = pairs.BySHA256(want.SHA256)
	require.True(t, ok)
	require.Equal(t, want, got)
	require.Empty(t, store.opens)
}

// A pair from a stored result stands for a blob on the server only for a while, one that the mount made stays.
func TestHashPairs_Expiry(t *testing.T) {
	store := newFakeBlobStore()
	pairs := NewHashPairs(store, xxmap.NewStringMap[entities.SHA256]())
	now := time.Unix(1700000000, 0)
	pairs.now = func() time.Time { return now }
	learned, made := pairOf([]byte("learned")), pairOf([]byte("made"))
	store.put([]byte("made"))

	require.NoError(t, pairs.Add(learned))
	_, err := pairs.Make(context.Background(), made.Hash)
	require.NoError(t, err)
	// A learned pair does not replace one that the mount made.
	require.NoError(t, pairs.Add(made))

	now = now.Add(learnedPairTTL - time.Second)
	_, ok := pairs.BySHA256(learned.SHA256)
	require.True(t, ok)
	// Another lookup that returns the pair keeps it longer.
	require.NoError(t, pairs.Add(learned))

	now = now.Add(learnedPairTTL)
	_, ok = pairs.BySHA256(learned.SHA256)
	require.False(t, ok)
	_, ok = pairs.ByHash(learned.Hash)
	require.False(t, ok)
	got, ok := pairs.BySHA256(made.SHA256)
	require.True(t, ok)
	require.Equal(t, made, got)

	require.NoError(t, pairs.Add(learned))
	_, ok = pairs.ByHash(learned.Hash)
	require.True(t, ok)
}

// The mount does not keep a blob that a client uploaded, so its pair expires.
func TestHashPairs_MakeUploaded(t *testing.T) {
	ctx := context.Background()
	store := newFakeBlobStore()
	pairs := NewHashPairs(store, xxmap.NewStringMap[entities.SHA256]())
	now := time.Unix(1700000000, 0)
	pairs.now = func() time.Time { return now }
	uploaded, made := pairOf([]byte("uploaded")), pairOf([]byte("made"))
	store.put([]byte("uploaded"))
	store.put([]byte("made"))

	got, err := pairs.MakeUploaded(ctx, uploaded.Hash)
	require.NoError(t, err)
	require.Equal(t, uploaded, got)
	_, err = pairs.Make(ctx, made.Hash)
	require.NoError(t, err)
	// It does not replace a pair that the mount made.
	_, err = pairs.MakeUploaded(ctx, made.Hash)
	require.NoError(t, err)
	require.Equal(t, 1, store.opens[made.Hash])

	now = now.Add(learnedPairTTL)
	_, ok := pairs.BySHA256(uploaded.SHA256)
	require.False(t, ok)
	_, ok = pairs.BySHA256(made.SHA256)
	require.True(t, ok)
}

func TestHashPairs_Limit(t *testing.T) {
	store := newFakeBlobStore()
	pairs := newHashPairs(store, xxmap.NewStringMap[entities.SHA256](), 2*pairCost)
	a, b, c := pairOf([]byte("a")), pairOf([]byte("b")), pairOf([]byte("c"))
	store.put([]byte("a"))
	require.NoError(t, pairs.Add(a, b))
	require.NoError(t, pairs.Add(c))

	// The pair used longest ago goes first, in both directions.
	_, ok := pairs.ByHash(a.Hash)
	require.False(t, ok)
	_, ok = pairs.BySHA256(a.SHA256)
	require.False(t, ok)
	require.Len(t, pairs.bySHA256, 2)
	// A dropped pair is made again from the blob.
	got, err := pairs.Make(context.Background(), a.Hash)
	require.NoError(t, err)
	require.Equal(t, a, got)
	_, ok = pairs.BySHA256(b.SHA256)
	require.False(t, ok)
	require.Len(t, pairs.bySHA256, 2)
}

func TestSetRBEDigest_Paired(t *testing.T) {
	want := pairOf([]byte("output"))
	digest := rbemodel.Digest{SHA256: want.SHA256.String(), Size: want.Size}
	tests := []struct {
		name    string
		prepare func(t *testing.T, l *lazyCasfs)
		path    string
		digest  rbemodel.Digest
		mode    uint32
		wantErr string
		// wantKept means that the existing file is not touched.
		wantKept bool
	}{
		{name: "new file"},
		{name: "new file in new directories", path: "out/b/c/d"},
		{name: "executable", mode: syscall.S_IFREG | 0755},
		{name: "empty file", digest: rbemodel.Digest{SHA256: pairOf(nil).SHA256.String()}},
		{
			name:     "existing file with the same content",
			prepare:  func(t *testing.T, l *lazyCasfs) { l.write(t, "out/a", "output", 0644) },
			wantKept: true,
		},
		{
			name:    "existing file with another executable bit",
			prepare: func(t *testing.T, l *lazyCasfs) { l.write(t, "out/a", "output", 0755) },
		},
		{
			name:    "existing file with other content",
			prepare: func(t *testing.T, l *lazyCasfs) { l.write(t, "out/a", "other", 0644) },
		},
		{
			name: "existing file with local changes",
			prepare: func(t *testing.T, l *lazyCasfs) {
				l.write(t, "out/a", "other", 0644)
				l.dirtyMap["out/a"] = true
			},
		},
		{
			name: "existing pointer",
			prepare: func(t *testing.T, l *lazyCasfs) {
				l.write(t, "out/a", "", 0644)
				l.aris["out/a"] = digestToARI(digest)
			},
		},
		{
			name: "existing symlink",
			prepare: func(t *testing.T, l *lazyCasfs) {
				l.write(t, "out/other", "other", 0644)
				require.NoError(t, os.Symlink("other", filepath.Join(l.mountPoint, "out/a")))
			},
		},
		{
			name: "existing hard link",
			prepare: func(t *testing.T, l *lazyCasfs) {
				l.write(t, "out/other", "other", 0644)
				require.NoError(t, os.Link(filepath.Join(l.mountPoint, "out/other"), filepath.Join(l.mountPoint, "out/a")))
			},
		},
		{
			name: "existing directory",
			prepare: func(t *testing.T, l *lazyCasfs) {
				require.NoError(t, os.MkdirAll(filepath.Join(l.mountPoint, "out/a"), 0755))
			},
			wantErr: "cannot overwrite existing directory out/a",
		},
		{
			name:     "unknown content",
			prepare:  func(t *testing.T, l *lazyCasfs) { l.write(t, "out/a", "other", 0644) },
			digest:   rbemodel.Digest{SHA256: pairOf([]byte("unknown")).SHA256.String(), Size: 7},
			wantErr:  "is not known",
			wantKept: true,
		},
		{name: "wrong size", digest: rbemodel.Digest{SHA256: digest.SHA256, Size: 1}, wantErr: "has size 6, not 1"},
		{name: "invalid hash", digest: rbemodel.Digest{SHA256: "abc", Size: 6}, wantErr: "invalid sha256"},
		{name: "symlink mode", path: "new/a", mode: syscall.S_IFLNK | 0777, wantErr: "not that of a regular file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, casfs := newREAPIMount(t)
			require.NoError(t, m.HashPairs().Add(want))
			if tt.prepare != nil {
				tt.prepare(t, casfs)
			}
			item := RBEPathStat{Path: "out/a", Digest: digest, Mode: syscall.S_IFREG | 0644}
			if tt.path != "" {
				item.Path = tt.path
			}
			if tt.digest.SHA256 != "" {
				item.Digest = tt.digest
			}
			if tt.mode != 0 {
				item.Mode = tt.mode
			}

			errs := m.SetRBEDigests(context.Background(), 1, []RBEPathStat{item})
			if tt.wantErr != "" {
				require.Len(t, errs, 1)
				require.Contains(t, errs[item.Path], tt.wantErr)
			} else {
				require.Empty(t, errs)
			}
			require.NoDirExists(t, filepath.Join(casfs.mountPoint, "new"))
			if tt.wantErr != "" || tt.wantKept {
				require.Empty(t, casfs.lazy)
				require.Empty(t, casfs.mknodModes)
				return
			}
			pair, ok := m.HashPairs().BySHA256(entities.NewSHA256(item.SHA256))
			require.True(t, ok)
			require.Equal(t, map[string]entities.HashStat{item.Path: {Hash: pair.Hash, Size: item.Size}}, casfs.lazy)
			fi, err := casfs.Lstat(item.Path)
			require.NoError(t, err)
			require.Equal(t, item.Mode, osFileInfoToMode(fi))
			if other, err := os.ReadFile(filepath.Join(casfs.mountPoint, "out/other")); err == nil {
				require.Equal(t, "other", string(other))
			}
		})
	}
}

func TestSetRBEDigest_PairedFailure(t *testing.T) {
	m, casfs := newREAPIMount(t)
	casfs.setHashErr = syscall.EINVAL
	want := pairOf([]byte("output"))
	require.NoError(t, m.HashPairs().Add(want))

	err := m.SetRBEDigest(context.Background(), "out/a", rbemodel.Digest{SHA256: want.SHA256.String(), Size: want.Size}, syscall.S_IFREG|0644)
	require.ErrorIs(t, err, syscall.EINVAL)
	_, err = casfs.Lstat("out/a")
	require.True(t, entities.IsNotExist(err))
}

func TestGetRBEDigest_Paired(t *testing.T) {
	ctx := context.Background()
	m, casfs := newREAPIMount(t)
	casfs.write(t, "out/a", "old", 0755)
	casfs.dirtyMap["out/a"] = true
	// The file changes right after casfs stored its content.
	casfs.onSnapshot = func(p string) {
		require.NoError(t, os.WriteFile(filepath.Join(casfs.mountPoint, p), []byte("changed"), 0755))
	}
	want := pairOf([]byte("old"))

	stat, err := m.GetRBEDigest(ctx, "out/a")
	require.NoError(t, err)
	require.Equal(t, &RBEPathStat{
		Path:   "out/a",
		Digest: rbemodel.Digest{SHA256: want.SHA256.String(), Size: want.Size},
		Mode:   syscall.S_IFREG | 0755,
	}, stat)
	pair, ok := m.HashPairs().BySHA256(want.SHA256)
	require.True(t, ok)
	require.Equal(t, want, pair)
	_, ok = m.HashPairs().BySHA256(pairOf([]byte("changed")).SHA256)
	require.False(t, ok)

	// A symlink has a digest, but no pair.
	casfs.onSnapshot = nil
	require.NoError(t, os.Symlink("target", filepath.Join(casfs.mountPoint, "out/link")))
	stat, err = m.GetRBEDigest(ctx, "out/link")
	require.NoError(t, err)
	target := pairOf([]byte("target"))
	require.Equal(t, target.SHA256.String(), stat.SHA256)
	_, ok = m.HashPairs().BySHA256(target.SHA256)
	require.False(t, ok)

	_, err = m.GetRBEDigest(ctx, "out/missing")
	require.True(t, entities.IsNotExist(err))
	_, err = m.GetRBEDigest(ctx, "out")
	require.ErrorContains(t, err, "cannot get digest of a directory")
}
