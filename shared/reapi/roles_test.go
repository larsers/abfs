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
	"context"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// A method without roles would be closed to everybody but admins, and one that is misspelled too.
func TestMethodRoles_AllMethods(t *testing.T) {
	g := grpc.NewServer()
	New(inmemory.New(), nil, nil).Register(g)
	var methods, listed []string
	for service, info := range g.GetServiceInfo() {
		for _, m := range info.Methods {
			methods = append(methods, "/"+service+"/"+m.Name)
		}
	}
	for method, roles := range MethodRoles {
		require.NotZero(t, roles, method)
		listed = append(listed, method)
	}
	require.ElementsMatch(t, methods, listed)
}

func TestGetCapabilities_Roles(t *testing.T) {
	s := New(inmemory.New(), nil, nil)
	for _, tt := range []struct {
		name  string
		roles authz.Roles
		audit bool
		want  bool
	}{
		{name: "reader", roles: authz.Reader},
		{name: "writer", roles: authz.Writer},
		{name: "writer in a trial", roles: authz.Writer, audit: true, want: true},
		{name: "ci", roles: authz.CI, want: true},
		{name: "writer and ci", roles: authz.Writer | authz.CI, want: true},
		{name: "pusher", roles: authz.Pusher, want: true},
		{name: "admin", roles: authz.Admin, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := authz.NewContext(context.Background(), authz.Caller{User: remote.User{Email: "kim@example.com"}, Roles: tt.roles, Audit: tt.audit})
			caps, err := s.GetCapabilities(ctx, &re.GetCapabilitiesRequest{})
			require.NoError(t, err)
			require.Equal(t, tt.want, caps.CacheCapabilities.ActionCacheUpdateCapabilities.UpdateEnabled)
		})
	}
}
