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

package workspaces

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type fakeMountDaemon struct {
	binding.MountDaemon
	snap binding.Snapshot
}

func (d *fakeMountDaemon) Snapshot(context.Context) (binding.Snapshot, error) {
	return d.snap, nil
}

func (d *fakeMountDaemon) GetMountDetails() *binding.MountDetails {
	return &binding.MountDetails{}
}

type fakeCASFS struct {
	bindcas.CASFS
}

func (fakeCASFS) SetExcluded(string, bool) error { return nil }

// uploadTest has an attached workspace. The test answers each wait for an upload.
type uploadTest struct {
	*testing.T
	server  remote.RemoteProvider
	daemon  *fakeMountDaemon
	active  *ActiveWS
	waits   chan protocol.WaitForRequest
	replies chan int
}

func newUploadTest(t *testing.T) *uploadTest {
	t.Helper()
	server := inmemory.New()
	u := &uploadTest{
		T:       t,
		server:  server,
		daemon:  &fakeMountDaemon{snap: binding.Snapshot{Root: entities.EmptyDirHash}},
		waits:   make(chan protocol.WaitForRequest),
		replies: make(chan int),
	}
	name := "kim=example.com"
	mux := http.NewServeMux()
	mux.HandleFunc("/ref-user", refUserHandler(&name))
	mux.HandleFunc("/put-refs", putRefsHandler(server))
	mux.HandleFunc("/get-refs", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.GetRefsReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		hashes, err := server.GetRefs(r.Context(), req.Server, req.Project, req.Refs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		result := make([]string, len(hashes))
		for i, h := range hashes {
			result[i] = h.String()
		}
		_ = json.NewEncoder(w).Encode(result)
	})
	mux.HandleFunc("/wait-for", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.WaitForRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		select {
		case u.waits <- req:
		case <-t.Context().Done():
			return
		}
		select {
		case code := <-u.replies:
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode("reply of the test")
		case <-t.Context().Done():
		}
	})

	ws := NewWorkspaces(cachedStore{remote.NewRemoteStore(server)}, newCacheman(t, mux), false)
	first := &binding.WSSnapshot{Snapshot: binding.Snapshot{Root: entities.EmptyDirHash}}
	u.active = NewActive("x", t.TempDir(), first, ws, u.daemon, fakeCASFS{})
	attached := u.run(func() error { return u.active.PutWSSnapshot(t.Context(), first, entities.ZeroHash) })
	require.Zero(t, u.nextWait().TimeoutSecs, "attach waits for a slow upload")
	u.replies <- http.StatusOK
	require.NoError(t, u.result(attached))
	return u
}

func (u *uploadTest) run(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

func (u *uploadTest) result(done <-chan error) error {
	u.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		u.Fatal("the save did not return")
		return nil
	}
}

func (u *uploadTest) nextWait() protocol.WaitForRequest {
	u.Helper()
	select {
	case req := <-u.waits:
		return req
	case <-time.After(10 * time.Second):
		u.Fatal("no wait for the upload")
		return protocol.WaitForRequest{}
	}
}

func (u *uploadTest) statusError() string {
	u.Helper()
	status, err := ReadStatus(u.active.Path)
	require.NoError(u, err)
	require.Equal(u, u.active.GetStatus().LastSyncError, status.LastSyncError)
	return status.LastSyncError
}

func (u *uploadTest) savedHash() entities.Hash {
	u.Helper()
	hash, err := u.active.workspaces.SnapshotHash("x")
	require.NoError(u, err)
	return hash
}

func TestActiveWS_SlowUpload(t *testing.T) {
	require := require.New(t)
	u := newUploadTest(t)
	attached := u.savedHash()
	require.NoError(u.active.doSync(t.Context()))
	require.Empty(u.statusError())

	u.daemon.snap.Root = entities.EmptyFileHash
	done := u.run(func() error { return u.active.doSync(t.Context()) })
	wait := u.nextWait()
	require.Equal(60.0, wait.TimeoutSecs)
	require.Empty(u.statusError())
	u.replies <- http.StatusRequestTimeout

	// The save goes on with the same snapshot, and the status shows the error.
	require.Equal(wait, u.nextWait())
	require.Contains(u.statusError(), "abfs cacheman remote-ok")
	require.Equal(attached, u.savedHash())
	u.replies <- http.StatusForbidden
	require.ErrorContains(u.result(done), "403")
	require.Contains(u.statusError(), "403")

	// The next round takes the newest state, and shows the last error until it is saved.
	u.daemon.snap.GitRepos = []binding.GitRepoSnapshot{{WorkDir: "new"}}
	done = u.run(func() error { return u.active.doSync(t.Context()) })
	next := u.nextWait()
	require.NotEqual(wait.Objects, next.Objects)
	require.Contains(u.statusError(), "403")
	u.replies <- http.StatusRequestTimeout
	require.Equal(next, u.nextWait())
	u.replies <- http.StatusOK
	require.NoError(u.result(done))
	require.Empty(u.statusError())
	require.Equal([]entities.Hash{u.savedHash()}, next.Objects)
	saved, err := u.active.workspaces.FetchWSSnapshot(t.Context(), "x")
	require.NoError(err)
	require.Equal(u.daemon.snap, saved.Snapshot)
}

// An unmount that starts during a slow upload still saves the workspace.
func TestActiveWS_StopDuringSlowUpload(t *testing.T) {
	require := require.New(t)
	u := newUploadTest(t)
	require.NoError(u.active.doSync(t.Context()))

	u.daemon.snap.Root = entities.EmptyFileHash
	ctx, cancel := context.WithCancel(t.Context())
	done := u.run(func() error { return u.active.doSync(ctx) })
	wait := u.nextWait()
	cancel()
	u.replies <- http.StatusRequestTimeout
	require.Equal(wait, u.nextWait())
	require.Empty(u.statusError(), "the path may no longer be the mount")
	u.replies <- http.StatusOK
	require.NoError(u.result(done))
	require.Equal([]entities.Hash{u.savedHash()}, wait.Objects)
}
