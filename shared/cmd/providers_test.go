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

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/servers/inmemory"
	"github.com/google/abfs/workspaces"
)

type mapErrorServer struct {
	*inmemory.InMemoryServer
	err error
}

func (s *mapErrorServer) AddMapResult(ctx context.Context, from, to remote.Hash) error {
	return s.err
}

func TestDirectStore_AddMapResult(t *testing.T) {
	backendErr := status.Error(codes.PermissionDenied, "bucket")
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "stored"},
		{name: "refused", err: abfsgrpc.WrapErrorInStatus(&remote.ErrPermissionDenied{Action: "writing map result"})},
		{name: "denied by a backend", err: backendErr, want: backendErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := &mapErrorServer{InMemoryServer: inmemory.New(), err: tt.err}
			store := &directStore{remote.NewRemoteStore(remote.NopCloser{RemoteProvider: server})}
			require.Equal(t, tt.want, store.AddMapResult(t.Context(), entities.Hash{1}, entities.Hash{2}))
		})
	}
}

type whoAmIServer struct {
	*inmemory.InMemoryServer
}

func (s *whoAmIServer) WhoAmI(context.Context) (string, error) {
	return `{"ref_user":"kim=example.com"}`, nil
}

func TestDirectStore_WorkspaceUser(t *testing.T) {
	store := &directStore{remote.NewRemoteStore(remote.NopCloser{RemoteProvider: &whoAmIServer{inmemory.New()}})}
	// Nothing listens on the socket of this cacheman.
	cacheman := cachemanclient.NewClient(t.TempDir(), time.Second)
	name, err := workspaces.NewWorkspaces(store, cacheman, false).User()
	require.NoError(t, err)
	require.Equal(t, "kim=example.com", name)
}
