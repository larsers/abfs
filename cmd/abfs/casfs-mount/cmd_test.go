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

package mount

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/user"
)

func TestNewMountDetails_RefPrefix(t *testing.T) {
	currUser, err := user.CurrentUser()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, refPrefix, refUser string
		status                   int
		wantPrefix               string
	}{
		{name: "roles", refUser: "kim=example.com", status: http.StatusOK, wantPrefix: "user/kim=example.com"},
		{name: "none", status: http.StatusOK, wantPrefix: "user/" + currUser.Username},
		{name: "down", status: http.StatusInternalServerError, wantPrefix: "user/" + currUser.Username},
		{name: "prefix", refPrefix: "ci/nightly", refUser: "kim=example.com", status: http.StatusOK, wantPrefix: "ci/nightly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lis, err := net.Listen("unix", filepath.Join(dir, "http.socket"))
			require.NoError(t, err)
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`"` + tc.refUser + `"`))
			})}
			go func() { _ = server.Serve(lis) }()
			t.Cleanup(func() { _ = server.Close() })

			c := NewCmd(nil)
			c.ConfigProvider = &cmd.ConfigProvider{Config: &instance.Config{}}
			c.CachemanProvider = &cmd.CachemanProvider{Cacheman: client.NewClient(dir, time.Second)}
			c.metaRefPrefix = tc.refPrefix
			details, err := c.newMountDetails()
			require.NoError(t, err)
			require.Equal(t, tc.wantPrefix, details.MetaRefPrefix)
			require.Equal(t, currUser.Username, details.UserName)
		})
	}
}
