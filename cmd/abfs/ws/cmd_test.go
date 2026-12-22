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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
)

func TestPrintStatus_LastSaveError(t *testing.T) {
	status := binding.WorkspaceStatus{Name: "dev"}
	printed := func(show func(binding.WorkspaceStatus)) string {
		out, err := os.Create(filepath.Join(t.TempDir(), "out"))
		require.NoError(t, err)
		defer func() { _ = out.Close() }()
		stdout := os.Stdout
		os.Stdout = out
		defer func() { os.Stdout = stdout }()
		show(status)
		b, err := os.ReadFile(out.Name())
		require.NoError(t, err)
		return string(b)
	}

	c := &wsCmd{}
	require.Equal(t, "Workspace: dev\n", printed(c.printShort))
	require.NotContains(t, printed(c.printLong), "Failed")
	status.LastSyncError = "login ended"
	require.Equal(t, "Workspace: dev\nLast save failed: login ended\n", printed(c.printShort))
	require.Regexp(t, `Last Save Failed:\s+login ended\n`, printed(c.printLong))
}
