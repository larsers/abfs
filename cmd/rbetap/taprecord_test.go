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

package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

func TestStepID(t *testing.T) {
	for tapOutput, want := range map[string]string{
		"/tmp/tap-0b7c5f0e-3a52-4c6c-9a6e-2f1f3c1f8a11-123456.json": "0b7c5f0e-3a52-4c6c-9a6e-2f1f3c1f8a11",
		"/tmp/tap-step-1.json": "step",
		"/tmp/tap-.json":       "",
		"/tmp/out.json":        "",
	} {
		require.Equal(t, want, stepID(tapOutput), tapOutput)
	}
}

func TestOutDirInMount(t *testing.T) {
	for outDir, want := range map[string]string{
		"out":          "out",
		"/src/out":     "out",
		"/mnt/ws/out2": "out2",
		"/elsewhere":   "/elsewhere",
		"/src-old/out": "/src-old/out",
	} {
		require.Equal(t, want, outDirInMount(outDir, "/src", "/mnt/ws"), outDir)
	}
}

func TestHasREAPISocket(t *testing.T) {
	dir := t.TempDir()
	require.False(t, hasREAPISocket(dir))
	listener, err := net.Listen("unix", filepath.Join(dir, entities.REAPISocketFileName))
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	require.True(t, hasREAPISocket(dir))
}

func TestSisoReads(t *testing.T) {
	hash := entities.EmptyFileHash
	stat := bindcas.CASBackendStat{Hash: bindcas.CASHash(&hash), Mode: 0644}
	newResult := func() *fs.TapCmdResolvedResult {
		result := fs.NewTapCmdResolvedResult()
		result.StartTime = time.Unix(1700000000, 1)
		result.Reads["/a"] = stat
		result.Reads["/hidden"] = stat
		result.TapReads["/a"] = &fs.TapRead{BackendStat: stat, Dirty: true, ModeUnknown: true}
		result.TapReads["/hidden"] = &fs.TapRead{BackendStat: stat, Kind: fs.TapReadAttributes}
		result.Writes["/b"] = stat
		result.Writes["/pointer"] = bindcas.CASBackendStat{IsARI: true, ARI: "rbe:abc:1", Mode: 0644, Size: 1}
		result.Deletes["/c"] = struct{}{}
		return result
	}
	failed := newResult()
	failed.ExitCode = 1
	hang := make(chan struct{})

	tests := []struct {
		name      string
		id        string
		result    *fs.TapCmdResolvedResult
		handler   http.HandlerFunc
		wantCalls int
		want      []string
	}{
		{
			name:   "answer",
			id:     "step",
			result: newResult(),
			handler: func(w http.ResponseWriter, r *http.Request) {
				// The second path is not a read that Siso would have seen before.
				filesystem.WriteJson(w, filesystem.TapRecordResponse{Reads: []string{"/a", "/renamed"}})
			},
			wantCalls: 1,
			want:      []string{"/a"},
		},
		{
			// Siso of the step uses another cache than the mount.
			name:   "all reads",
			id:     "step",
			result: newResult(),
			handler: func(w http.ResponseWriter, r *http.Request) {
				filesystem.WriteJson(w, filesystem.TapRecordResponse{All: true})
			},
			wantCalls: 1,
			want:      []string{"/a", "/hidden"},
		},
		{
			name:      "mount without the call",
			id:        "step",
			result:    newResult(),
			handler:   http.NotFound,
			wantCalls: 1,
			want:      []string{"/a", "/hidden"},
		},
		{
			name:      "timeout",
			id:        "step",
			result:    newResult(),
			handler:   func(w http.ResponseWriter, r *http.Request) { <-hang },
			wantCalls: 1,
			want:      []string{"/a", "/hidden"},
		},
		{name: "failed step", id: "step", result: failed, want: []string{"/a", "/hidden"}},
		{name: "no step ID", result: newResult(), want: []string{"/a", "/hidden"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			socketPath := filepath.Join(t.TempDir(), "s")
			listener, err := net.Listen("unix", socketPath)
			require.NoError(t, err)
			inputs := make(chan filesystem.TapRecordInput, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input filesystem.TapRecordInput
				_ = json.NewDecoder(r.Body).Decode(&input)
				inputs <- input
				tt.handler(w, r)
			}))
			require.NoError(t, server.Listener.Close())
			server.Listener = listener
			server.Start()
			defer server.Close()
			if tt.name == "timeout" {
				defer close(hang)
			}

			client := newMountClient(socketPath)
			client.Timeout = time.Minute
			if tt.name == "timeout" {
				client.Timeout = 200 * time.Millisecond
			}
			reads := sisoReads(client, tt.id, "out", tt.result)
			got := make([]string, 0, len(reads))
			for p := range reads {
				got = append(got, p)
			}
			require.ElementsMatch(t, tt.want, got)
			require.Len(t, inputs, tt.wantCalls)
			if tt.wantCalls == 0 {
				return
			}

			input := <-inputs
			require.True(t, tt.result.StartTime.Equal(input.StartTime))
			require.Equal(t, "step", input.ID)
			require.Equal(t, "out", input.OutDir)
			require.ElementsMatch(t, []filesystem.TapRecordRead{
				{Path: "/a", Mode: 0644, Hash: hash, Dirty: true, ModeUnknown: true},
				{Path: "/hidden", Kind: fs.TapReadAttributes, Mode: 0644, Hash: hash},
			}, input.Reads)
			require.ElementsMatch(t, []filesystem.TapRecordWrite{
				{Path: "/b", Mode: 0644, Hash: hash},
				{Path: "/pointer", Mode: 0644, Size: 1},
			}, input.Writes)
			require.Equal(t, []string{"/c"}, input.Deletes)
		})
	}
}
