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

package acl

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// show and update must use the same ref as the server.
func TestACLRef(t *testing.T) {
	const content = `{"Readers":["user:kim@example.com"]}`
	ctx := context.Background()
	for ref, found := range map[string]bool{remote.ACLRef: true, "refs/heads/acl": false} {
		t.Run(ref, func(t *testing.T) {
			require := require.New(t)
			store := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmemory.New()}))
			require.NoError(store.WriteBlob(ctx, objects.HashBlobBytes([]byte(content)), int64(len(content)), strings.NewReader(content)))
			tree, err := gitobjects.EncodeTree([]entities.FileEntry{{Name: "kim", Mode: entities.FileModeRegular, Hash: objects.HashBlobBytes([]byte(content))}})
			require.NoError(err)
			require.NoError(store.PutObject(ctx, objects.HashBytes(tree), tree))
			require.NoError(store.PutRefs("s", "p", []entities.RefHash{{Ref: ref, Hash: objects.HashBytes(tree)}}))

			parent := &aclCmd{server: "s", project: "p", path: "new"}
			update := NewUpdateCmd(parent)
			update.StoreProvider = &cmd.StoreProvider{Store: store}
			fs, _, err := update.memfsAndFileForPath(ctx)
			require.NoError(err)
			require.Equal(found, fs.FileExists("kim"))

			show := NewShowCmd(parent)
			show.StoreProvider = update.StoreProvider
			shown := captureStdout(t, func() { show.fetchAndPrint(ctx, store, "p", "kim") })
			if found {
				require.Contains(shown, "user:kim@example.com")
			} else {
				require.Contains(shown, "Not Found")
			}
		})
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	f()
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(out)
}
