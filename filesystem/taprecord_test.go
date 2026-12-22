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
	"context"
	"encoding/json"
	"fmt"
	iofs "io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/shared/entities"
)

func changeTime(t *testing.T, name string) time.Time {
	fi, err := os.Lstat(name)
	require.NoError(t, err)
	return time.Unix(fi.Sys().(*syscall.Stat_t).Ctim.Unix())
}

func TestAddTapRecord_Reads(t *testing.T) {
	hash := pairOf([]byte("content")).Hash
	content := TapRecordRead{Path: "/out/a", Mode: 0644, Hash: hash, Size: 7}
	listing := TapRecordRead{Path: "/out/gen", Kind: fs.TapReadListing, Mode: iofs.ModeDir | 0755, Hash: hash}
	with := func(r TapRecordRead, change func(r *TapRecordRead)) TapRecordRead {
		change(&r)
		return r
	}

	tests := []struct {
		name    string
		read    TapRecordRead
		writes  []TapRecordWrite
		deletes []string
		want    *entities.PatchEntry
		refused string
		hidden  bool
	}{
		{
			name: "content",
			read: content,
			want: &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeRegular, Hash: hash, Size: 7},
		},
		{
			name:   "content that the step wrote later",
			read:   content,
			writes: []TapRecordWrite{{Path: "/out/a", Mode: 0644}},
			want:   &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeRegular, Hash: hash, Size: 7},
		},
		{
			name: "symlink",
			read: with(content, func(r *TapRecordRead) { r.Mode = iofs.ModeSymlink | 0777 }),
			want: &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeSymlink, Hash: hash, Size: 7},
		},
		{
			name: "date file",
			read: with(content, func(r *TapRecordRead) { r.Path = "/out/build_date.txt" }),
			want: &entities.PatchEntry{Path: "out/build_date.txt", Mode: entities.FileModeRegular, Hash: hash, Size: 7},
		},
		{
			name:   "attributes",
			read:   with(content, func(r *TapRecordRead) { r.Kind = fs.TapReadAttributes }),
			want:   &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeRegular | entities.PatchStatOperation, Size: 7},
			hidden: true,
		},
		{
			name: "attributes of an executable file that the step wrote later",
			read: with(content, func(r *TapRecordRead) {
				r.Kind, r.Mode = fs.TapReadAttributes, 0755
			}),
			writes: []TapRecordWrite{{Path: "/out/a", Mode: 0644}},
			want:   &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeExecutable | entities.PatchStatOperation, Size: 7},
			hidden: true,
		},
		{
			name: "attributes of a symlink",
			read: with(content, func(r *TapRecordRead) {
				r.Kind, r.Mode = fs.TapReadAttributes, iofs.ModeSymlink|0777
			}),
			want:   &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeSymlink | entities.PatchStatOperation, Hash: hash},
			hidden: true,
		},
		{
			name: "attributes of a symlink without a hash",
			read: with(content, func(r *TapRecordRead) {
				r.Kind, r.Mode, r.Hash = fs.TapReadAttributes, iofs.ModeSymlink|0777, entities.ZeroHash
			}),
			refused: "link out/a has no known target",
			hidden:  true,
		},
		{
			name: "attributes of a named pipe",
			read: with(content, func(r *TapRecordRead) {
				r.Kind, r.Mode = fs.TapReadAttributes, iofs.ModeNamedPipe|0644
			}),
			want:   &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeDevNode | entities.PatchStatOperation},
			hidden: true,
		},
		{
			name: "attributes that someone changed",
			read: with(content, func(r *TapRecordRead) {
				r.Kind, r.Changed = fs.TapReadAttributes, true
			}),
			refused: "attributes of out/a changed while the step ran",
			hidden:  true,
		},
		{
			name:   "ignored",
			read:   with(content, func(r *TapRecordRead) { r.Path, r.IsARI = "/out/soong/.temp/a", true }),
			hidden: true,
		},
		{
			name: "pointer file",
			read: with(content, func(r *TapRecordRead) {
				r.Hash, r.IsARI = entities.ZeroHash, true
			}),
			refused: "out/a is a pointer to a file outside of ABFS",
		},
		{
			name:    "content that someone changed",
			read:    with(content, func(r *TapRecordRead) { r.Changed = true }),
			refused: "out/a changed while the step ran",
		},
		{
			name:    "no hash",
			read:    with(content, func(r *TapRecordRead) { r.Hash = entities.ZeroHash }),
			refused: "out/a has no known content",
		},
		{
			name:    "content with an unknown mode",
			read:    with(content, func(r *TapRecordRead) { r.ModeUnknown = true }),
			writes:  []TapRecordWrite{{Path: "/out/a", Mode: 0755}},
			refused: "the mode of out/a before the step changed it is not known",
		},
		{
			name:    "unknown kind",
			read:    with(content, func(r *TapRecordRead) { r.Kind = 7 }),
			refused: "unknown kind 7 of read of out/a",
		},
		{
			name: "listing",
			read: listing,
			want: &entities.PatchEntry{Path: "out/gen", Mode: entities.FileModeDir, Hash: hash, State: entities.PatchEntryStateDir},
		},
		{
			name:   "listing that the step changed",
			read:   with(listing, func(r *TapRecordRead) { r.Changed = true }),
			writes: []TapRecordWrite{{Path: "/out/gen/b", Mode: 0644}},
			want:   &entities.PatchEntry{Path: "out/gen", Mode: entities.FileModeDir, State: entities.PatchEntryStateDirModified},
		},
		{
			name:    "listing that the step deleted from",
			read:    listing,
			deletes: []string{"/out/gen/b"},
			want:    &entities.PatchEntry{Path: "out/gen", Mode: entities.FileModeDir, State: entities.PatchEntryStateDirModified},
		},
		{
			name:   "listing above a change of the step",
			read:   listing,
			writes: []TapRecordWrite{{Path: "/out/gen/sub/b", Mode: 0644}},
			want:   &entities.PatchEntry{Path: "out/gen", Mode: entities.FileModeDir, Hash: hash, State: entities.PatchEntryStateDir},
		},
		{
			name:    "listing that someone else changed",
			read:    with(listing, func(r *TapRecordRead) { r.Changed = true }),
			refused: "directory out/gen changed while the step ran",
		},
		{
			name: "listing of the output directory",
			read: with(listing, func(r *TapRecordRead) { r.Path, r.Changed = "/out", true }),
			want: &entities.PatchEntry{Path: "out", Mode: entities.FileModeDir, State: entities.PatchEntryStateDir},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, casfs := newREAPIMount(t)
			if tt.read.Kind == fs.TapReadContent {
				casfs.write(t, tt.read.Path, "content", 0644)
			}
			resp, err := m.AddTapRecord(context.Background(), &TapRecordInput{
				ID: "step", OutDir: "out", Reads: []TapRecordRead{tt.read}, Writes: tt.writes, Deletes: tt.deletes,
			})
			require.NoError(t, err)
			if tt.hidden {
				require.Empty(t, resp.Reads)
			} else {
				require.Equal(t, []string{tt.read.Path}, resp.Reads)
			}

			record, ok := m.TapRecords().Take("step")
			require.True(t, ok)
			require.Equal(t, tt.refused, record.Refused)
			require.Equal(t, "out", record.OutDir)
			if tt.want != nil {
				require.Equal(t, entities.Patch{tt.want}, record.Reads)
			} else {
				require.Empty(t, record.Reads)
			}
		})
	}
}

// The step opened a file without local changes before change runs.
func TestAddTapRecord_CleanRead(t *testing.T) {
	const refused = "out/a changed while the step ran"
	overwrite := func(content string) func(t *testing.T, l *lazyCasfs, name string) {
		return func(t *testing.T, l *lazyCasfs, name string) {
			require.NoError(t, os.WriteFile(name, []byte(content), 0644))
			require.NoError(t, os.Chtimes(name, time.Time{}, time.Now().Add(time.Hour)))
		}
	}
	tests := []struct {
		name    string
		change  func(t *testing.T, l *lazyCasfs, name string)
		writes  []TapRecordWrite
		deletes []string
		// wantHashes is how often casfs is asked for the hash.
		wantHashes int
		laterDirty bool
		refused    string
	}{
		{name: "not changed"},
		{
			name:   "read through a shared mapping",
			change: func(t *testing.T, l *lazyCasfs, name string) { l.dirtyMap["out/a"] = true },
		},
		{name: "mapped by two processes of the step", laterDirty: true},
		{name: "overwritten between two reads", laterDirty: true, change: overwrite("changed"), wantHashes: 1, refused: refused},
		{
			name:       "local changes before the step overwrote it",
			laterDirty: true,
			change:     overwrite("changed"),
			writes:     []TapRecordWrite{{Path: "/out/a", Mode: 0644}},
			refused:    "out/a got local changes while the step ran",
		},
		{name: "overwritten", change: overwrite("changed"), wantHashes: 1, refused: refused},
		{name: "other times", change: overwrite("content"), wantHashes: 1},
		{
			name: "replaced by a pointer",
			change: func(t *testing.T, l *lazyCasfs, name string) {
				overwrite("content")(t, l, name)
				l.aris["out/a"] = "rbe:abc:1"
			},
			refused: refused,
		},
		{
			name:    "deleted by someone else",
			change:  func(t *testing.T, l *lazyCasfs, name string) { require.NoError(t, os.Remove(name)) },
			refused: "failed to read hash of out/a",
		},
		{name: "overwritten by the step", change: overwrite("changed"), writes: []TapRecordWrite{{Path: "/out/a", Mode: 0644}}},
		{
			name:    "in a directory that the step moved away",
			change:  func(t *testing.T, l *lazyCasfs, name string) { require.NoError(t, os.Remove(name)) },
			deletes: []string{"/out"},
		},
		{
			name:       "overwritten in a directory whose attributes the step changed",
			change:     overwrite("changed"),
			writes:     []TapRecordWrite{{Path: "/out", Mode: iofs.ModeDir | 0755}},
			wantHashes: 1,
			refused:    refused,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, casfs := newREAPIMount(t)
			casfs.write(t, "out/a", "content", 0644)
			name := filepath.Join(casfs.mountPoint, "out/a")
			start := changeTime(t, name).Add(1)
			if tt.change != nil {
				tt.change(t, casfs, name)
			}
			hashes := 0
			casfs.onSnapshot = func(p string) { hashes++ }

			want := pairOf([]byte("content"))
			_, err := m.AddTapRecord(context.Background(), &TapRecordInput{
				ID:        "step",
				OutDir:    "out",
				StartTime: start,
				Reads:     []TapRecordRead{{Path: "/out/a", Mode: 0644, Hash: want.Hash, Size: want.Size, LaterDirty: tt.laterDirty}},
				Writes:    tt.writes,
				Deletes:   tt.deletes,
			})
			require.NoError(t, err)
			require.Equal(t, tt.wantHashes, hashes)
			record, ok := m.TapRecords().Take("step")
			require.True(t, ok)
			if tt.refused != "" {
				require.Contains(t, record.Refused, tt.refused)
				return
			}
			require.Empty(t, record.Refused)
			require.Equal(t, entities.Patch{{Path: "out/a", Mode: entities.FileModeRegular, Hash: want.Hash, Size: want.Size}}, record.Reads)
		})
	}
}

// The attributes of a file that gets local changes later are kept only if the content is still the same.
func TestAddTapRecord_LaterDirtyAttributes(t *testing.T) {
	m, casfs := newREAPIMount(t)
	casfs.write(t, "out/a", "content", 0644)
	want := pairOf([]byte("content"))
	start := changeTime(t, filepath.Join(casfs.mountPoint, "out/a")).Add(1)
	input := &TapRecordInput{ID: "step", OutDir: "out", StartTime: start, Reads: []TapRecordRead{
		{Path: "/out/a", Kind: fs.TapReadAttributes, Mode: 0644, Hash: want.Hash, Size: want.Size, LaterDirty: true},
	}}
	_, err := m.AddTapRecord(context.Background(), input)
	require.NoError(t, err)
	record, ok := m.TapRecords().Take("step")
	require.True(t, ok)
	require.Empty(t, record.Refused)
	require.Equal(t, want.Size, record.Reads[0].Size)

	name := filepath.Join(casfs.mountPoint, "out/a")
	require.NoError(t, os.WriteFile(name, []byte("changed"), 0644))
	require.NoError(t, os.Chtimes(name, time.Time{}, time.Now().Add(time.Hour)))
	_, err = m.AddTapRecord(context.Background(), input)
	require.NoError(t, err)
	record, ok = m.TapRecords().Take("step")
	require.True(t, ok)
	require.Equal(t, "out/a changed while the step ran", record.Refused)
}

func TestAddTapRecord_DirtyRead(t *testing.T) {
	const refused = "out/a changed after the step started"
	tests := []struct {
		name    string
		prepare func(t *testing.T, l *lazyCasfs, name string)
		// startAfter is the start of the step after the last change of the file.
		startAfter time.Duration
		writes     []TapRecordWrite
		deletes    []string
		refused    string
	}{
		{name: "changed just before the start", startAfter: 1},
		{name: "changed at the start", refused: refused},
		{name: "changed just after the start", startAfter: -1, refused: refused},
		{
			name: "renamed after the start with an old modification time",
			prepare: func(t *testing.T, l *lazyCasfs, name string) {
				require.NoError(t, os.Chtimes(name, time.Time{}, time.Now().Add(-time.Hour)))
			},
			startAfter: -1,
			refused:    refused,
		},
		{
			name: "changed after the hash was taken",
			prepare: func(t *testing.T, l *lazyCasfs, name string) {
				l.onSnapshot = func(p string) {
					require.NoError(t, os.WriteFile(name, []byte("new"), 0644))
					require.NoError(t, os.Chtimes(name, time.Time{}, time.Now().Add(time.Hour)))
				}
			},
			startAfter: 1,
			refused:    refused,
		},
		{
			name:       "replaced by a pointer",
			prepare:    func(t *testing.T, l *lazyCasfs, name string) { l.aris["out/a"] = "rbe:abc:1" },
			startAfter: 1,
			refused:    "out/a was replaced after the step started",
		},
		{
			name:       "written by the step",
			startAfter: 1,
			writes:     []TapRecordWrite{{Path: "/out/a", Mode: 0644}},
			refused:    "out/a had local changes and the step changed it",
		},
		{
			name:       "deleted by the step",
			startAfter: 1,
			deletes:    []string{"/out/a"},
			refused:    "out/a had local changes and the step changed it",
		},
		{
			name:       "in a directory that the step moved away",
			startAfter: 1,
			deletes:    []string{"/out"},
			refused:    "out/a had local changes and the step changed it",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, casfs := newREAPIMount(t)
			casfs.write(t, "out/a", "content", 0644)
			name := filepath.Join(casfs.mountPoint, "out/a")
			if tt.prepare != nil {
				tt.prepare(t, casfs, name)
			}

			resp, err := m.AddTapRecord(context.Background(), &TapRecordInput{
				ID:        "step",
				OutDir:    "out",
				StartTime: changeTime(t, name).Add(tt.startAfter),
				Reads:     []TapRecordRead{{Path: "/out/a", Mode: 0644, Dirty: true}},
				Writes:    tt.writes,
				Deletes:   tt.deletes,
			})
			require.NoError(t, err)
			require.Equal(t, []string{"/out/a"}, resp.Reads)

			record, ok := m.TapRecords().Take("step")
			require.True(t, ok)
			require.Equal(t, tt.refused, record.Refused)
			if tt.refused == "" {
				want := pairOf([]byte("content"))
				require.Equal(t, entities.Patch{{Path: "out/a", Mode: entities.FileModeRegular, Hash: want.Hash, Size: want.Size}}, record.Reads)
			}
		})
	}
}

func TestAddTapRecord_DirtyAttributes(t *testing.T) {
	tests := []struct {
		name       string
		startAfter time.Duration
		writes     []TapRecordWrite
		deletes    []string
		wantSize   int64
		refused    string
	}{
		// This is the same read as that of a file without local changes on another machine.
		{name: "not changed", startAfter: 1, wantSize: 7},
		{name: "changed by someone else", startAfter: -1, refused: "out/a changed after the step started"},
		{name: "changed by the step", startAfter: -1, writes: []TapRecordWrite{{Path: "/out/a", Mode: 0644}}, refused: "out/a had local changes and the step changed it"},
		{name: "directory moved by the step", startAfter: 1, deletes: []string{"/out"}, refused: "out/a had local changes and the step changed it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, casfs := newREAPIMount(t)
			casfs.write(t, "out/a", "content", 0644)
			_, err := m.AddTapRecord(context.Background(), &TapRecordInput{
				ID:        "step",
				OutDir:    "out",
				StartTime: changeTime(t, filepath.Join(casfs.mountPoint, "out/a")).Add(tt.startAfter),
				Reads:     []TapRecordRead{{Path: "/out/a", Kind: fs.TapReadAttributes, Mode: 0755, Dirty: true}},
				Writes:    tt.writes,
				Deletes:   tt.deletes,
			})
			require.NoError(t, err)
			record, ok := m.TapRecords().Take("step")
			require.True(t, ok)
			require.Equal(t, tt.refused, record.Refused)
			if tt.refused == "" {
				// The mode is the one of the event, not the one of the file now.
				require.Equal(t, entities.Patch{{Path: "out/a", Mode: entities.FileModeExecutable | entities.PatchStatOperation, Size: tt.wantSize}}, record.Reads)
			}
		})
	}
}

func TestAddTapRecord_Writes(t *testing.T) {
	m, casfs := newREAPIMount(t)
	want := pairOf([]byte("output"))
	casfs.store.put([]byte("output"))
	target := pairOf([]byte("target"))
	casfs.store.put([]byte("target"))

	_, err := m.AddTapRecord(context.Background(), &TapRecordInput{ID: "step", OutDir: "out", Writes: []TapRecordWrite{
		{Path: "/out/a", Mode: 0755, Hash: want.Hash, Size: want.Size},
		{Path: "/out/link", Mode: iofs.ModeSymlink | 0777, Hash: target.Hash, Size: target.Size},
		{Path: "/out/dir", Mode: iofs.ModeDir | 0755, Hash: entities.EmptyDirHash},
		// The blob is missing. This only costs an upload.
		{Path: "/out/lost", Mode: 0644, Hash: pairOf([]byte("lost")).Hash, Size: 4},
	}})
	require.NoError(t, err)

	got, ok := m.HashPairs().BySHA256(want.SHA256)
	require.True(t, ok)
	require.Equal(t, want, got)
	_, ok = m.HashPairs().BySHA256(target.SHA256)
	require.False(t, ok)

	record, ok := m.TapRecords().Take("step")
	require.True(t, ok)
	require.Empty(t, record.Refused)
	require.Len(t, record.Writes, 4)
	require.Equal(t, &entities.PatchEntry{Path: "out/a", Mode: entities.FileModeExecutable, Hash: want.Hash, Size: want.Size}, record.Writes[0])

	_, ok = m.TapRecords().Take("step")
	require.False(t, ok)
}

func TestAddTapRecord_ClientGone(t *testing.T) {
	m, _ := newREAPIMount(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := m.AddTapRecord(ctx, &TapRecordInput{ID: "step", OutDir: "out"})
	require.ErrorIs(t, err, context.Canceled)
	_, ok := m.TapRecords().Take("step")
	require.False(t, ok)
}

func TestTapRecords_Limits(t *testing.T) {
	records := NewTapRecords()
	for i := range maxTapRecords + 1 {
		records.Add(fmt.Sprint(i), &TapRecord{})
	}
	_, ok := records.Take("0")
	require.False(t, ok)
	_, ok = records.Take("1")
	require.True(t, ok)
	require.Equal(t, int64(1), records.Dropped())

	records.DropAll()
	_, ok = records.Take("2")
	require.False(t, ok)

	half := &TapRecord{Reads: make(entities.Patch, maxTapRecordPaths/2-1), Writes: make(entities.Patch, 1)}
	records.Add("a", half)
	// The same step again replaces its record.
	records.Add("a", half)
	records.Add("b", half)
	require.Equal(t, int64(1), records.Dropped())
	records.Add("c", &TapRecord{Writes: make(entities.Patch, 1)})
	_, ok = records.Take("a")
	require.False(t, ok)
	_, ok = records.Take("b")
	require.True(t, ok)
	require.Equal(t, int64(2), records.Dropped())

	// A record of more than half the paths is refused, and the others stay.
	records.Add("d", half)
	records.Add("large", &TapRecord{Reads: make(entities.Patch, maxTapRecordPaths/2+1)})
	require.Equal(t, int64(2), records.Dropped())
	large, ok := records.Take("large")
	require.True(t, ok)
	require.Contains(t, large.Refused, "more than")
	require.Empty(t, large.Reads)
	_, ok = records.Take("d")
	require.True(t, ok)
}

func TestHTTP_TapRecord(t *testing.T) {
	start := time.Unix(1700000000, 123456789)
	body, err := json.Marshal(&TapRecordInput{
		ID:        "step",
		OutDir:    "out",
		StartTime: start,
		Reads: []TapRecordRead{
			{Path: "/src/a.c", Mode: 0644, Hash: pairOf([]byte("a")).Hash, Size: 1},
			{Path: "/src/b.c", Mode: 0644, Kind: fs.TapReadAttributes},
		},
	})
	require.NoError(t, err)
	var decoded TapRecordInput
	require.NoError(t, json.Unmarshal(body, &decoded))
	require.True(t, start.Equal(decoded.StartTime))

	const client = 42
	postFrom := func(m *CasfsMount, pid int, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mnt/tap-record", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), peerKey{}, pid))
		w := httptest.NewRecorder()
		CreateHTTP(m, m.store).CreateRouter("/mnt").ServeHTTP(w, r)
		return w
	}
	post := func(m *CasfsMount, body string) *httptest.ResponseRecorder {
		return postFrom(m, client, body)
	}

	m, _ := newREAPIMount(t)
	// Without a client of the REAPI endpoint, a step gets all reads and its record is not kept.
	w := post(m, string(body))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"all":true,"reads":null}`, w.Body.String())
	_, ok := m.TapRecords().Take("step")
	require.False(t, ok)

	m.TapRecords().SetClients(func(pid int) bool { return pid == client })
	w = post(m, string(body))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"reads":["/src/a.c"]}`, w.Body.String())
	_, ok = m.TapRecords().Take("step")
	require.True(t, ok)

	// A step of another build, or of a process that the mount cannot see.
	for _, pid := range []int{client + 1, 0} {
		w = postFrom(m, pid, string(body))
		require.JSONEq(t, `{"all":true,"reads":null}`, w.Body.String())
		_, ok = m.TapRecords().Take("step")
		require.False(t, ok)
	}

	require.Equal(t, http.StatusBadRequest, post(m, `{"id":`).Code)
	for _, invalid := range []string{
		`{}`,
		`{"id":"a","reads":[{"path":"../a"}]}`,
		`{"id":"a","writes":[{"path":"../a"}]}`,
		`{"id":"a","deletes":["../a"]}`,
	} {
		require.Equal(t, http.StatusBadRequest, post(m, invalid).Code, invalid)
	}
	require.Equal(t, http.StatusNotFound, post(NewCasfsMount(nil), string(body)).Code)
}

func TestConnContext(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	client, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	server, err := listener.Accept()
	require.NoError(t, err)
	defer func() { _ = server.Close() }()

	require.Equal(t, os.Getpid(), peerPID(ConnContext(context.Background(), server)))

	pipe, other := net.Pipe()
	defer func() { _, _ = pipe.Close(), other.Close() }()
	require.Zero(t, peerPID(ConnContext(context.Background(), pipe)))
}
