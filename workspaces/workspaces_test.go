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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
	"github.com/google/abfs/shared/user"
)

func osUser(t *testing.T) string {
	t.Helper()
	u, err := user.CurrentUser()
	require.NoError(t, err)
	return u.Username
}

func newCacheman(t *testing.T, handler http.Handler) *client.Client {
	t.Helper()
	dir := t.TempDir()
	lis, err := net.Listen("unix", filepath.Join(dir, "http.socket"))
	require.NoError(t, err)
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(func() { _ = server.Close() })
	return client.NewClient(dir, time.Second)
}

// refUserHandler answers with *name, or with an error if name is nil.
func refUserHandler(name *string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if name == nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode("server is down")
			return
		}
		_ = json.NewEncoder(w).Encode(*name)
	}
}

func TestUserName(t *testing.T) {
	kim, empty := "kim=example.com", ""
	oldCacheman := http.NewServeMux()
	for _, tc := range []struct {
		name      string
		handler   http.Handler
		localOnly bool
		want      string
		wantErr   bool
	}{
		{name: "name", handler: refUserHandler(&kim), want: kim},
		{name: "empty", handler: refUserHandler(&empty), want: osUser(t)},
		{name: "404", handler: oldCacheman, want: osUser(t)},
		{name: "error", handler: refUserHandler(nil), wantErr: true},
		{name: "local", handler: refUserHandler(nil), localOnly: true, want: osUser(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheman := newCacheman(t, tc.handler)
			ws := NewWorkspaces(nil, cacheman, tc.localOnly)
			ref, err := ws.wsRef("x")
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			record, recordErr := RecordUserName(tc.localOnly, cacheman)
			require.NoError(t, recordErr)
			require.Empty(t, logs.String())
			if tc.wantErr {
				require.ErrorContains(t, err, "server is down")
				require.Equal(t, osUser(t), record)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "refs/abfs/ws/user/"+tc.want+"/x", ref)
			require.Equal(t, tc.want, record)
		})
	}

	t.Run("none", func(t *testing.T) {
		ws := NewWorkspaces(nil, client.NewClient(t.TempDir(), time.Second), false)
		_, err := ws.wsRef("x")
		require.Error(t, err)
	})
}

func TestSetUserFromStatus(t *testing.T) {
	// There is no cacheman, so asking for the name would fail.
	ws := NewWorkspaces(nil, client.NewClient(t.TempDir(), time.Second), false)
	require.NoError(t, ws.SetUserFromStatus(binding.WorkspaceStatus{Name: "x", User: "kim=example.com"}))
	name, err := ws.User()
	require.NoError(t, err)
	require.Equal(t, "kim=example.com", name)

	require.NoError(t, ws.SetUserFromStatus(binding.WorkspaceStatus{Name: "x"}))
	name, err = ws.User()
	require.NoError(t, err)
	require.Equal(t, osUser(t), name)
}

type whoAmIServer struct {
	remote.RemoteCloser
	reply string
	err   error
}

func (s *whoAmIServer) WhoAmI(context.Context) (string, error) {
	return s.reply, s.err
}

func TestWorkspaces_NoLocalCache(t *testing.T) {
	server := &whoAmIServer{reply: `{"ref_user":"kim=example.com"}`}
	// Nothing listens on the socket of this cacheman.
	cacheman := client.NewClient(t.TempDir(), time.Second)
	ref, err := NewWorkspaces(remote.NewRemoteStore(server), cacheman, false).wsRef("x")
	require.NoError(t, err)
	require.Equal(t, "refs/abfs/ws/user/kim=example.com/x", ref)

	server.err = errors.New("server is down")
	_, err = NewWorkspaces(remote.NewRemoteStore(server), cacheman, false).wsRef("x")
	require.ErrorContains(t, err, "server is down")
}

// cachedStore is a store that uses cacheman, so it can't ask the server for the name.
type cachedStore struct {
	entities.CASStore
}

// putRefsHandler writes the refs to server.
func putRefsHandler(server remote.RemoteProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req protocol.PutRefsReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		refs := make([]entities.RefHash, len(req.Refs))
		for i, ref := range req.Refs {
			refs[i] = entities.RefHash{Ref: ref.Ref, Hash: entities.NewHash(ref.Hash)}
		}
		if err := server.PutRefs(r.Context(), req.Server, req.Project, refs); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("true"))
	}
}

func TestWorkspaces_KeepName(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	server := inmemory.New()
	name := "kim=example.com"

	mux := http.NewServeMux()
	mux.HandleFunc("/ref-user", func(w http.ResponseWriter, r *http.Request) { refUserHandler(&name)(w, r) })
	mux.HandleFunc("/put-refs", putRefsHandler(server))
	mux.HandleFunc("/wait-for", func(http.ResponseWriter, *http.Request) {})
	cacheman := newCacheman(t, mux)

	// Another user has a workspace with the same name.
	const other = "refs/abfs/ws/user/sam=example.com/x"
	require.NoError(server.PutRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefHash{{Ref: other, Hash: entities.EmptyFileHash}}))

	ws := NewWorkspaces(cachedStore{remote.NewRemoteStore(server)}, cacheman, false)
	_, err := ws.SnapshotHash("x")
	require.True(entities.IsNotExist(err), "error: %v", err)

	name = "sam=example.com"
	require.NoError(ws.PutSnapshotHash("x", entities.EmptyDirHash, entities.ZeroHash))
	list, err := ws.List()
	require.NoError(err)
	require.Equal(map[string]entities.Hash{"x": entities.EmptyDirHash}, list)
	hashes, err := server.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{"refs/abfs/ws/user/kim=example.com/x", other})
	require.NoError(err)
	require.Equal([]entities.Hash{entities.EmptyDirHash, entities.EmptyFileHash}, hashes)

	// Unmount reads the name from the status.
	active := NewActive("x", t.TempDir(), &binding.WSSnapshot{}, ws, nil, nil)
	require.Equal("kim=example.com", active.GetStatus().User)
}
