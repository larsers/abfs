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

package cacheman

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/cmd"
)

func TestRemoteOk_LoginEnded(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ended bool
	}{
		{name: "ended", ended: true},
		{name: "not ready"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			c, cacheDir := setupTestCachemanCmd(t)
			// The path of a socket can't be long.
			t.Chdir(cacheDir)
			lis, err := net.Listen("unix", "http.socket")
			require.NoError(err)
			ctx, cancel := context.WithCancel(t.Context())
			s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.ended {
					w.Header().Set(protocol.LoginEndedHeader, "true")
				} else {
					cancel()
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`"Your login has ended."`))
			})}
			go func() { _ = s.Serve(lis) }()
			t.Cleanup(func() { _ = s.Close() })

			remoteOk := NewRemoteOkCmd(c)
			remoteOk.CachemanProvider = &cmd.CachemanProvider{Cacheman: cachemanclient.NewClient("", time.Second)}
			remoteOk.timeout = time.Minute
			err = remoteOk.remoteOk(ctx)
			if !tt.ended {
				require.ErrorIs(err, context.Canceled)
				return
			}
			require.ErrorIs(err, cachemanclient.ErrLogin)
			require.ErrorContains(err, "Your login has ended.")
		})
	}
}
