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
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/instance"
)

func TestNewMountDetails_HidesPassword(t *testing.T) {
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })
	os.Args = []string{"abfs", "mount", "--tmp-ws", "--manifest-server-password", "secret", "mnt"}

	c := &casfsMountCmd{ConfigProvider: &cmd.ConfigProvider{Config: &instance.Config{}}, metaRefPrefix: "ci/nightly"}
	details, err := c.newMountDetails()
	require.NoError(t, err)
	require.NoError(t, details.Encode())
	require.NotContains(t, string(details.Encoded), "secret")
	require.Equal(t, []string{"abfs", "mount", "--tmp-ws", "--manifest-server-password", "***", "mnt"}, details.CmdArgs)
}
