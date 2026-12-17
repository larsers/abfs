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
	iofs "io/fs"
	"testing"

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
