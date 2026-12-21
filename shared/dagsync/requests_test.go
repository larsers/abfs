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

package dagsync_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type sizedAccessor struct {
	*TestAccessor
}

func (a *sizedAccessor) ObjectSize(ctx context.Context, key entities.Hash) (int64, error) {
	return int64(len(a.objects[key])), nil
}

func (a *sizedAccessor) BlobSize(ctx context.Context, key entities.Hash) (int64, error) {
	return int64(len(a.blobs[key])), nil
}

func startRequestSync(t *testing.T, opts *dagsync.DagSyncOpts) *dagsync.DAGSync {
	d := dagsync.New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()
	return d
}

func onServer(t *testing.T, s *inmemory.InMemoryServer, hash entities.Hash) bool {
	headers, err := s.Headers(t.Context(), []entities.Hash{hash})
	require.NoError(t, err)
	return !headers[0].IsEmpty()
}

func refOnServer(t *testing.T, s *inmemory.InMemoryServer, ref string) entities.Hash {
	hashes, err := s.GetRefs(t.Context(), "server", "project", []string{ref})
	require.NoError(t, err)
	return hashes[0]
}

// A skipped request must not have a key that other requests have too.
func TestSkippedRequestKeepsLaterRefs(t *testing.T) {
	big := bytes.Repeat([]byte("big blob "), 64)
	bigHash := objects.HashBlobBytes(big)
	tests := []struct {
		name string
		send func(d *dagsync.DAGSync, callback dagsync.Callback)
	}{
		{name: "phony", send: func(d *dagsync.DAGSync, callback dagsync.Callback) {
			d.Phony(0, []entities.Hash{bigHash}, callback)
		}},
		{name: "refs", send: func(d *dagsync.DAGSync, callback dagsync.Callback) {
			d.PutRefs("server", "project", []entities.RefHash{{Ref: "big", Hash: bigHash}}, callback)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updater := inmemory.New()
			accessor := &sizedAccessor{newTestAccessor()}
			accessor.blobs[bigHash] = big
			accessor.blobs[hash1] = content1
			d := startRequestSync(t, &dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1, OfflineThreshold: 256})

			done := make(chan struct{})
			tt.send(d, func(err error) {
				// The first answer names the missing object, the last one comes when the request leaves the graph.
				var linkErr *remote.ErrObjectLinkValidation
				if !errors.As(err, &linkErr) {
					close(done)
				}
			})
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				require.Fail(t, "the request did not finish")
			}
			require.False(t, onServer(t, updater, bigHash))

			d.PutRefs("server", "project", []entities.RefHash{{Ref: "build", Hash: hash1}})
			require.Eventually(t, func() bool { return refOnServer(t, updater, "build") == hash1 }, 5*time.Second, time.Millisecond)
		})
	}
}
