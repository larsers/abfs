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

package servers_test

import (
	"bytes"
	"context"
	"log"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func TestLoggingServer_FullEmail(t *testing.T) {
	var logs bytes.Buffer
	s := servers.NewLoggingServer(inmemory.New(), log.New(&logs, "", 0), 3, 1)
	ctx := remote.NewContextWithUser(context.Background(), remote.User{Email: "kim@example.com"})
	_, err := s.Version(ctx)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "(kim@example.com)")

	const id = "spiffe://agents.global.org-123.system.id.goog/resources/x"
	_, err = s.Version(remote.NewContextWithUser(context.Background(), remote.User{SPIFFEID: id}))
	require.NoError(t, err)
	require.Contains(t, logs.String(), "("+id+")")
}
