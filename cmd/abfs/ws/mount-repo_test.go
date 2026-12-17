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

package ws

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCasfsMountArgs(t *testing.T) {
	c := &mountRepoCmd{MountRepoOpts: MountRepoOpts{MountPoint: "/mnt/ws"}}
	require.Equal(t, []string{"/mnt/ws"}, c.casfsMountArgs())

	c.Force, c.RefPrefix, c.Debug = true, "user/a", true
	require.Equal(t, []string{"--check-mount=force", "--ref-prefix", "user/a", "--debug", "/mnt/ws"}, c.casfsMountArgs())
}
