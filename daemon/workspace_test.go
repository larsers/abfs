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

package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// baseMount lets emptyMount embed an interface that has a method Mount.
type baseMount interface{ filesystem.Mount }

// emptyMount is a mount without files.
type emptyMount struct {
	baseMount
	casfs *emptyCASFS
}

func (m *emptyMount) CASFS() bindcas.CASFS { return m.casfs }

type emptyCASFS struct {
	bindcas.CASFS
	hashed chan struct{}
}

func (f *emptyCASFS) Hash(string) (entities.Hash, error) {
	select {
	case f.hashed <- struct{}{}:
	default:
	}
	return entities.EmptyDirHash, nil
}

func (f *emptyCASFS) SetExcluded(string, bool) error { return nil }

// cachedStore is a store that uses cacheman, so it can't ask the server for the name.
type cachedStore struct {
	entities.CASStore
}

func newWorkspaceCacheman(t *testing.T, server remote.RemoteProvider, refUser *string) *client.Client {
	t.Helper()
	router := http.NewServeMux()
	router.HandleFunc("/ref-user", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(*refUser) })
	router.HandleFunc("/wait-for", func(http.ResponseWriter, *http.Request) {})
	router.HandleFunc("/put-refs", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.PutRefsReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, ref := range req.Refs {
			if err := server.PutRefs(r.Context(), req.Server, req.Project, []entities.RefHash{{Ref: ref.Ref, Hash: entities.NewHash(ref.Hash)}}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		_, _ = w.Write([]byte("true"))
	})
	dir := t.TempDir()
	lis, err := net.Listen("unix", filepath.Join(dir, "http.socket"))
	require.NoError(t, err)
	httpServer := &http.Server{Handler: router}
	go func() { _ = httpServer.Serve(lis) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	return client.NewClient(dir, time.Second)
}

// Roles can be turned on, or a login can change, while a mount is there.
func TestPutWorkspace_AsksAtEachAttach(t *testing.T) {
	require := require.New(t)
	server := inmemory.New()
	refUser := "" // no roles when the mount starts
	mnt := &emptyMount{casfs: &emptyCASFS{hashed: make(chan struct{}, 1)}}
	c := &casfs{
		mountPoint:   t.TempDir(),
		mountDetails: &binding.MountDetails{},
		mnt:          mnt,
		store:        cachedStore{remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: server}))},
		cacheman:     newWorkspaceCacheman(t, server, &refUser),
	}
	c.snapshotService = NewSnapshotService(c)

	for _, name := range []string{"kim=example.com", "sam=example.com"} {
		refUser = name
		require.NoError(c.putWorkspace("x", true, binding.PutStrategyExactMatch))
		ref := "refs/abfs/ws/user/" + name + "/x"
		hashes, err := server.GetRefs(context.Background(), entities.ABFSMetaServer, entities.ABFSMetaProject, []string{ref})
		require.NoError(err)
		require.NotEqual(entities.ZeroHash, hashes[0], ref)

		// The name stays while the workspace is attached.
		refUser = "other=example.com"
		status, err := c.getWorkspaceStatus()
		require.NoError(err)
		require.Equal(name, status.User)

		// The first sync takes a second. It must have started before the detach can stop it.
		select {
		case <-mnt.casfs.hashed:
		default:
		}
		<-mnt.casfs.hashed
		require.NoError(c.removeWorkspace())
	}
	found, err := server.SearchRefs(context.Background(), entities.ABFSMetaServer, entities.ABFSMetaProject, "refs/abfs/ws/user/other=example.com", 0)
	require.NoError(err)
	require.Empty(found)
}
