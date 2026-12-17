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

package xattr

import (
	"encoding/json"
	iofs "io/fs"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/hash/hashers"
)

func TestResolveHandler_Link(t *testing.T) {
	hash := hashers.CreateHasher(hashers.HasherTypeSHA1).EmptyFileHash()
	link := &fs.TapFSEntry{Type: fs.TapFSLink, Path: "/out/link", AuxPath: "/out/src", Hash: hash, Mode: 0755, Size: 3}
	ariLink := &fs.TapFSEntry{Type: fs.TapFSLink, Path: "/out/link", AuxPath: "/out/src", IsARI: true, ARI: "ari", Mode: 0755, Size: 3}

	tests := []struct {
		name    string
		events  []*fs.TapFSEntry
		reads   map[string]fs.BackendStat
		writes  map[string]iofs.FileMode
		deletes map[string]struct{}
	}{
		{
			name:    "existing source",
			events:  []*fs.TapFSEntry{link},
			reads:   map[string]fs.BackendStat{"/out/src": {Hash: hash, Mode: 0755, Size: 3}},
			writes:  map[string]iofs.FileMode{"/out/link": 0755},
			deletes: map[string]struct{}{},
		},
		{
			name:    "existing ARI source",
			events:  []*fs.TapFSEntry{ariLink},
			reads:   map[string]fs.BackendStat{"/out/src": {IsARI: true, ARI: "ari", Mode: 0755, Size: 3}},
			writes:  map[string]iofs.FileMode{"/out/link": 0755},
			deletes: map[string]struct{}{},
		},
		{
			name: "written source",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSOpenWrite, Path: "/out/src", Mode: 0755},
				link,
			},
			reads:   map[string]fs.BackendStat{},
			writes:  map[string]iofs.FileMode{"/out/src": 0755, "/out/link": 0755},
			deletes: map[string]struct{}{},
		},
		{
			name: "source replaced by rename",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSRename, Path: "/out/src", AuxPath: "/out/tmp", Mode: 0755},
				link,
			},
			reads:   map[string]fs.BackendStat{},
			writes:  map[string]iofs.FileMode{"/out/src": 0755, "/out/link": 0755},
			deletes: map[string]struct{}{"/out/tmp": {}},
		},
		{
			name: "link read back",
			events: []*fs.TapFSEntry{
				link,
				{Type: fs.TapFSOpenRead, Path: "/out/link", Hash: hash, Mode: 0755, Size: 3},
			},
			reads:   map[string]fs.BackendStat{"/out/src": {Hash: hash, Mode: 0755, Size: 3}},
			writes:  map[string]iofs.FileMode{"/out/link": 0755},
			deletes: map[string]struct{}{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := fs.NewTapCmdResolvedResult()
			tracker := fs.NewTapTrack()
			handler := resolveHandler(out, tracker)
			for _, e := range tt.events {
				handler(e)
			}

			writes := make(map[string]iofs.FileMode)
			require.NoError(t, tracker.Walk(func(path string, mode iofs.FileMode) error {
				writes[path] = mode
				return nil
			}))
			require.Equal(t, tt.reads, out.Reads)
			require.Equal(t, tt.writes, writes)
			require.Equal(t, tt.deletes, out.Deletes)
		})
	}
}

func TestResolveHandler_TapReads(t *testing.T) {
	hasher := hashers.CreateHasher(hashers.HasherTypeSHA1)
	h1, h2 := hasher.EmptyFileHash(), hasher.EmptyDirHash()
	event := func(typ fs.TapType, hash fs.Hash) *fs.TapFSEntry {
		return &fs.TapFSEntry{Type: typ, Path: "/a", Hash: hash, Mode: 0644, Size: 3}
	}
	dirty := func(typ fs.TapType) *fs.TapFSEntry {
		e := event(typ, hasher.ZeroHash())
		e.Dirty = true
		return e
	}
	sized := func(e *fs.TapFSEntry, size int64) *fs.TapFSEntry {
		e.Size = size
		return e
	}
	withMode := func(e *fs.TapFSEntry, mode iofs.FileMode) *fs.TapFSEntry {
		e.Mode = mode
		return e
	}
	listing := func(hash fs.Hash) *fs.TapFSEntry {
		return &fs.TapFSEntry{Type: fs.TapFSReadDir, Path: "/d", Hash: hash, Mode: iofs.ModeDir | 0755}
	}
	rename := func(from, to string, mode iofs.FileMode) *fs.TapFSEntry {
		return &fs.TapFSEntry{Type: fs.TapFSRename, Path: to, AuxPath: from, Hash: h1, Mode: mode, Size: 3}
	}
	read := func(kind fs.TapReadKind, hash fs.Hash) *fs.TapRead {
		return &fs.TapRead{BackendStat: fs.BackendStat{Hash: hash, Mode: 0644, Size: 3}, Kind: kind}
	}
	laterDirty := func(read *fs.TapRead) *fs.TapRead {
		read.LaterDirty = true
		return read
	}
	readMode := func(mode iofs.FileMode, hash fs.Hash) *fs.TapRead {
		r := read(fs.TapReadContent, hash)
		r.Mode = mode
		return r
	}
	changed := func(r *fs.TapRead) *fs.TapRead {
		r.Changed = true
		return r
	}
	dirtyRead := func(mode iofs.FileMode, hash fs.Hash) *fs.TapRead {
		r := read(fs.TapReadContent, hash)
		r.Mode, r.Dirty = mode, true
		return r
	}
	dirRead := func(kind fs.TapReadKind, hash fs.Hash) *fs.TapRead {
		return &fs.TapRead{BackendStat: fs.BackendStat{Hash: hash, Mode: iofs.ModeDir | 0755}, Kind: kind}
	}

	tests := []struct {
		name   string
		events []*fs.TapFSEntry
		want   map[string]*fs.TapRead
	}{
		{
			name:   "attributes only",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), event(fs.TapFSStat, h2)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadAttributes, h1)},
		},
		{
			name:   "attributes that someone else changed",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), sized(event(fs.TapFSStat, h2), 4)},
			want:   map[string]*fs.TapRead{"/a": changed(read(fs.TapReadAttributes, h1))},
		},
		{
			name: "attributes of a symlink that was not loaded at first",
			events: []*fs.TapFSEntry{
				sized(withMode(event(fs.TapFSStat, h1), iofs.ModeSymlink|0777), 0),
				withMode(event(fs.TapFSStat, h1), iofs.ModeSymlink|0777),
			},
			want: map[string]*fs.TapRead{"/a": {
				BackendStat: fs.BackendStat{Hash: h1, Mode: iofs.ModeSymlink | 0777}, Kind: fs.TapReadAttributes,
			}},
		},
		{
			name: "attributes of a symlink that someone else changed",
			events: []*fs.TapFSEntry{
				withMode(event(fs.TapFSStat, h1), iofs.ModeSymlink|0777),
				withMode(event(fs.TapFSStat, h2), iofs.ModeSymlink|0777),
			},
			want: map[string]*fs.TapRead{"/a": {
				BackendStat: fs.BackendStat{Hash: h1, Mode: iofs.ModeSymlink | 0777, Size: 3}, Kind: fs.TapReadAttributes, Changed: true,
			}},
		},
		{
			name:   "attributes then local changes by someone else",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), dirty(fs.TapFSStat)},
			want:   map[string]*fs.TapRead{"/a": laterDirty(read(fs.TapReadAttributes, h1))},
		},
		{
			name:   "attributes of a dirty file that was then hashed",
			events: []*fs.TapFSEntry{sized(dirty(fs.TapFSStat), 0), event(fs.TapFSStat, h1)},
			want: map[string]*fs.TapRead{"/a": {
				BackendStat: fs.BackendStat{Hash: hasher.ZeroHash(), Mode: 0644}, Kind: fs.TapReadAttributes, Dirty: true,
			}},
		},
		{
			name:   "attributes before and after a change of the command",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), event(fs.TapFSOpenWrite, h1), sized(event(fs.TapFSStat, h2), 4)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadAttributes, h1)},
		},
		{
			name:   "attributes then content",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "attributes then other content",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), event(fs.TapFSOpenRead, h2)},
			want:   map[string]*fs.TapRead{"/a": changed(read(fs.TapReadContent, h2))},
		},
		{
			name:   "attributes then content with another mode",
			events: []*fs.TapFSEntry{withMode(event(fs.TapFSStat, h1), 0755), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": changed(readMode(0755, h1))},
		},
		{
			name:   "attributes that changed and then content",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), sized(event(fs.TapFSStat, h2), 4), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": changed(read(fs.TapReadContent, h1))},
		},
		{
			name:   "attributes then dirty content",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), dirty(fs.TapFSOpenRead)},
			want:   map[string]*fs.TapRead{"/a": dirtyRead(0644, hasher.ZeroHash())},
		},
		{
			name:   "attributes then local changes by someone else then content",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), dirty(fs.TapFSStat), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": laterDirty(read(fs.TapReadContent, h1))},
		},
		{
			name:   "attributes of a dirty file then content",
			events: []*fs.TapFSEntry{dirty(fs.TapFSStat), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": dirtyRead(0644, h1)},
		},
		{
			name:   "content then attributes",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), event(fs.TapFSStat, h1)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "content then attributes of other content",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), event(fs.TapFSStat, h2)},
			want:   map[string]*fs.TapRead{"/a": changed(read(fs.TapReadContent, h1))},
		},
		{
			name:   "content then another mode",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), withMode(event(fs.TapFSStat, h1), 0755)},
			want:   map[string]*fs.TapRead{"/a": changed(read(fs.TapReadContent, h1))},
		},
		{
			name:   "content then attributes after a read through a shared mapping",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), dirty(fs.TapFSStat)},
			want:   map[string]*fs.TapRead{"/a": laterDirty(read(fs.TapReadContent, h1))},
		},
		{
			name:   "same content twice",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "content changed by someone else",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), event(fs.TapFSOpenRead, h2)},
			want:   map[string]*fs.TapRead{"/a": changed(read(fs.TapReadContent, h1))},
		},
		{
			name:   "content with local changes by someone else",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), dirty(fs.TapFSOpenRead)},
			want:   map[string]*fs.TapRead{"/a": laterDirty(read(fs.TapReadContent, h1))},
		},
		{
			name:   "dirty then hashed",
			events: []*fs.TapFSEntry{dirty(fs.TapFSOpenRead), event(fs.TapFSOpenRead, h1)},
			want:   map[string]*fs.TapRead{"/a": dirtyRead(0644, hasher.ZeroHash())},
		},
		{
			name:   "read then write then read",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), event(fs.TapFSOpenWrite, h1), event(fs.TapFSOpenRead, h2)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "write then read",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenWrite, h1), event(fs.TapFSStat, h1), event(fs.TapFSOpenRead, h2)},
			want:   map[string]*fs.TapRead{},
		},
		{
			name:   "attributes then write then read",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), event(fs.TapFSOpenWrite, h1), event(fs.TapFSOpenRead, h2)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadAttributes, h1)},
		},
		{
			name:   "delete then read",
			events: []*fs.TapFSEntry{event(fs.TapFSUnlink, h1), event(fs.TapFSOpenRead, h2)},
			want:   map[string]*fs.TapRead{},
		},
		{
			name:   "symlink",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), event(fs.TapFSSymlinkRead, h1)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "attribute change",
			events: []*fs.TapFSEntry{event(fs.TapFSAttrChange, h1), event(fs.TapFSOpenRead, h2)},
			want: map[string]*fs.TapRead{"/a": {
				BackendStat: fs.BackendStat{Hash: h1, Mode: 0644, Size: 3}, Kind: fs.TapReadContent, ModeUnknown: true,
			}},
		},
		{
			name:   "attributes then attribute change",
			events: []*fs.TapFSEntry{event(fs.TapFSStat, h1), withMode(event(fs.TapFSAttrChange, h1), 0755), withMode(event(fs.TapFSStat, h1), 0755)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "content then attribute change",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenRead, h1), withMode(event(fs.TapFSAttrChange, h1), 0755)},
			want:   map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "listing",
			events: []*fs.TapFSEntry{listing(h1), listing(h1)},
			want:   map[string]*fs.TapRead{"/d": dirRead(fs.TapReadListing, h1)},
		},
		{
			name:   "changed listing",
			events: []*fs.TapFSEntry{listing(h1), listing(h2)},
			want:   map[string]*fs.TapRead{"/d": changed(dirRead(fs.TapReadListing, h1))},
		},
		{
			name:   "attributes then listing",
			events: []*fs.TapFSEntry{{Type: fs.TapFSStat, Path: "/d", Mode: iofs.ModeDir | 0755}, listing(h1)},
			want:   map[string]*fs.TapRead{"/d": {BackendStat: fs.BackendStat{Hash: h1, Mode: iofs.ModeDir | 0755}, Kind: fs.TapReadListing}},
		},
		{
			name:   "file replaced by a directory",
			events: []*fs.TapFSEntry{{Type: fs.TapFSStat, Path: "/d", Hash: h1, Mode: 0644}, listing(h1)},
			want: map[string]*fs.TapRead{"/d": {
				BackendStat: fs.BackendStat{Hash: h1, Mode: iofs.ModeDir | 0755}, Kind: fs.TapReadListing, Changed: true,
			}},
		},
		{
			name:   "directory replaced by a file",
			events: []*fs.TapFSEntry{listing(h1), {Type: fs.TapFSStat, Path: "/d", Hash: h1, Mode: 0644}},
			want: map[string]*fs.TapRead{"/d": {
				BackendStat: fs.BackendStat{Hash: h1, Mode: iofs.ModeDir | 0755}, Kind: fs.TapReadListing, Changed: true,
			}},
		},
		{
			name:   "listing of an own directory",
			events: []*fs.TapFSEntry{{Type: fs.TapFSMkdir, Path: "/d", Mode: iofs.ModeDir | 0755}, listing(h1)},
			want:   map[string]*fs.TapRead{},
		},
		{
			name: "listing after a change of the directory times",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSAttrChange, Path: "/d", Hash: h2, Mode: iofs.ModeDir | 0755},
				listing(h1),
			},
			want: map[string]*fs.TapRead{"/d": dirRead(fs.TapReadListing, h1)},
		},
		{
			name:   "file of someone else in an own directory",
			events: []*fs.TapFSEntry{{Type: fs.TapFSMkdir, Path: "/d", Mode: iofs.ModeDir | 0755}, {Type: fs.TapFSOpenRead, Path: "/d/a", Hash: h1, Mode: 0644, Size: 3}},
			want:   map[string]*fs.TapRead{"/d/a": read(fs.TapReadContent, h1)},
		},
		{
			name: "link",
			events: []*fs.TapFSEntry{
				event(fs.TapFSStat, h1),
				{Type: fs.TapFSLink, Path: "/b", AuxPath: "/a", Hash: h1, Mode: 0644, Size: 3},
				{Type: fs.TapFSOpenRead, Path: "/b", Hash: h1, Mode: 0644, Size: 3},
			},
			want: map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name: "rename of an existing file",
			events: []*fs.TapFSEntry{
				rename("/a", "/b", 0644),
				{Type: fs.TapFSOpenRead, Path: "/b", Hash: h1, Mode: 0644, Size: 3},
			},
			want: map[string]*fs.TapRead{"/a": read(fs.TapReadContent, h1)},
		},
		{
			name:   "rename of an own file",
			events: []*fs.TapFSEntry{event(fs.TapFSOpenWrite, h1), rename("/a", "/b", 0644)},
			want:   map[string]*fs.TapRead{},
		},
		{
			name:   "rename of an existing directory",
			events: []*fs.TapFSEntry{rename("/d", "/e", iofs.ModeDir|0755)},
			want:   map[string]*fs.TapRead{"/d": dirtyRead(iofs.ModeDir|0755, h1)},
		},
		{
			name: "rename of an own directory",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSMkdir, Path: "/d", Mode: iofs.ModeDir | 0755},
				{Type: fs.TapFSOpenWrite, Path: "/d/a", Hash: h1, Mode: 0644},
				rename("/d", "/e", iofs.ModeDir|0755),
				{Type: fs.TapFSOpenRead, Path: "/e/a", Hash: h2, Mode: 0644, Size: 3},
			},
			want: map[string]*fs.TapRead{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := fs.NewTapCmdResolvedResult()
			handler := resolveHandler(out, fs.NewTapTrack())
			for _, e := range tt.events {
				handler(e)
			}
			require.Equal(t, tt.want, out.TapReads)
		})
	}
}

func TestTapCmdResolvedResult_JSON(t *testing.T) {
	result := fs.NewTapCmdResolvedResult()
	before, err := json.Marshal(result)
	require.NoError(t, err)
	result.TapReads["/a"] = &fs.TapRead{}
	result.StartTime = time.Unix(1, 0)
	after, err := json.Marshal(result)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}
