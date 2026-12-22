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
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

var errRefused = abfsgrpc.WrapErrorInStatus(&remote.ErrPermissionDenied{Action: "writing"})

// refusingUpdater answers a request with the error set for it: "map", "refs" or the hash of an object.
type refusingUpdater struct {
	*inmemory.InMemoryServer
	mu    sync.Mutex
	errs  map[string]error
	calls map[string]int
}

func newRefusingUpdater(errs map[string]error) *refusingUpdater {
	return &refusingUpdater{InMemoryServer: inmemory.New(), errs: errs, calls: make(map[string]int)}
}

func (u *refusingUpdater) call(request string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls[request]++
	return u.errs[request]
}

func (u *refusingUpdater) callCount(request string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[request]
}

func (u *refusingUpdater) allow(request string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.errs, request)
}

func (u *refusingUpdater) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	if err := u.call(key.String()); err != nil {
		_ = reader.Close()
		return err
	}
	return u.InMemoryServer.PutObject(ctx, key, reader)
}

func (u *refusingUpdater) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	if err := u.call("map"); err != nil {
		return err
	}
	return u.InMemoryServer.AddMapResult(ctx, from, to)
}

func (u *refusingUpdater) PutRefs(ctx context.Context, server, project string, refs []entities.RefHash) error {
	if err := u.call("refs"); err != nil {
		return err
	}
	return u.InMemoryServer.PutRefs(ctx, server, project, refs)
}

func (u *refusingUpdater) XchgRef(ctx context.Context, server, project, ref string, desired, current entities.Hash) error {
	if err := u.call("refs"); err != nil {
		return err
	}
	return u.InMemoryServer.XchgRef(ctx, server, project, ref, desired, current)
}

func (u *refusingUpdater) XchgRefs(ctx context.Context, server, project string, refs []entities.RefXchg) error {
	if err := u.call("refs"); err != nil {
		return err
	}
	return u.InMemoryServer.XchgRefs(ctx, server, project, refs)
}

func startSync(t *testing.T, updater dagsync.ABFSUpdater, accessor dagsync.ObjectAccessor, failCooldown time.Duration) *dagsync.DAGSync {
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 2})
	d.FailCooldown = failCooldown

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

func nodeCount(d *dagsync.DAGSync) int64 {
	var sum int64
	for _, counts := range d.Stats().States {
		for _, count := range counts {
			sum += count
		}
	}
	return sum
}

func waitForEmptyGraph(t *testing.T, d *dagsync.DAGSync) {
	require.Eventually(t, func() bool { return nodeCount(d) == 0 }, 5*time.Second, time.Millisecond)
	require.NoError(t, d.Wait(10*time.Second))
	assertSyncIsGood(t, d)
}

func TestRefusedMap(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "status", err: errRefused},
		{name: "wrapped status", err: fmt.Errorf("failed to add map: %w", errRefused)},
		{name: "typed", err: &remote.ErrPermissionDenied{Action: "writing map result"}},
		{name: "wrapped typed", err: fmt.Errorf("failed to add map: %w", &remote.ErrPermissionDenied{Action: "writing map result"})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updater := newRefusingUpdater(map[string]error{"map": tt.err})
			d := startSync(t, updater, newTestAccessor(), time.Microsecond)

			d.AddMapResult(hash1, hash2)

			require.Eventually(t, func() bool { return updater.callCount("map") > 0 }, 5*time.Second, time.Millisecond)
			waitForEmptyGraph(t, d)
			require.Equal(t, 1, updater.callCount("map"))
		})
	}
}

func TestRefusedMap_RefNeedsSameObject(t *testing.T) {
	updater := newRefusingUpdater(map[string]error{"map": errRefused})
	accessor := newTestAccessor()
	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2
	d := startSync(t, updater, accessor, time.Microsecond)

	d.AddMapResult(hash1, hash2)
	d.PutRefs("server", "project", []entities.RefHash{{Ref: "refs/heads/main", Hash: hash2}})

	require.Eventually(t, func() bool {
		refs, err := updater.GetRefs(t.Context(), "server", "project", []string{"refs/heads/main"})
		return err == nil && refs[0] == hash2
	}, 5*time.Second, time.Millisecond)
	waitForEmptyGraph(t, d)
	require.Equal(t, 1, updater.callCount("map"))
	require.Zero(t, updater.callCount(hash1.String()))
}

func TestRefusedMapOrDrop_PushedObjectArrives(t *testing.T) {
	updater := newRefusingUpdater(map[string]error{"map": errRefused})
	accessor := newTestAccessor()
	accessor.blobs[hash2] = content2
	d := startSync(t, updater, accessor, time.Microsecond)

	refusals := make(chan error, 1)
	d.AddMapResultOrDrop(hash1, hash2, time.Hour, func(err error) { refusals <- err })
	d.PutObjectOrDrop(hash2, entities.ObjectTypeBlob, time.Hour, func(error) {})

	require.ErrorIs(t, <-refusals, errRefused)
	require.Eventually(t, func() bool { return onServer(t, updater.InMemoryServer, hash2) }, 5*time.Second, time.Millisecond)
	waitForEmptyGraph(t, d)
	require.Equal(t, 1, updater.callCount("map"))
	require.Zero(t, updater.callCount(hash1.String()))
}

func TestRefusedObjectOrRefIsRetried(t *testing.T) {
	tests := []struct {
		name    string
		refused string
		send    func(d *dagsync.DAGSync)
	}{
		{name: "object", refused: hash1.String(), send: func(d *dagsync.DAGSync) {
			d.PutBlob(hash1)
		}},
		{name: "ref", refused: "refs", send: func(d *dagsync.DAGSync) {
			d.PutRefs("server", "project", []entities.RefHash{{Ref: "refs/heads/main", Hash: hash1}})
		}},
		{name: "exchange of a ref", refused: "refs", send: func(d *dagsync.DAGSync) {
			d.XchgRef("server", "project", "refs/heads/main", hash1, entities.ZeroHash)
		}},
		{name: "exchange of refs", refused: "refs", send: func(d *dagsync.DAGSync) {
			d.XchgRefs("server", "project", []entities.RefXchg{{Ref: "refs/heads/main", Desired: hash1}, {Ref: "refs/heads/dev", Desired: hash1}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updater := newRefusingUpdater(map[string]error{tt.refused: errRefused})
			accessor := newTestAccessor()
			accessor.blobs[hash1] = content1
			d := startSync(t, updater, accessor, time.Millisecond)

			tt.send(d)

			require.Eventually(t, func() bool { return updater.callCount(tt.refused) >= 3 }, 5*time.Second, time.Millisecond)
			require.ErrorContains(t, d.Wait(10*time.Second), "1 failed")

			updater.allow(tt.refused)
			waitForEmptyGraph(t, d)
		})
	}
}

func TestFailedMapIsRetried(t *testing.T) {
	// A server without access rules can answer PermissionDenied too, for example for its storage backend.
	for _, code := range []codes.Code{codes.Unavailable, codes.PermissionDenied} {
		t.Run(code.String(), func(t *testing.T) {
			updater := newRefusingUpdater(map[string]error{"map": status.Error(code, "failed")})
			accessor := newTestAccessor()
			accessor.blobs[hash1] = content1
			accessor.blobs[hash2] = content2
			d := startSync(t, updater, accessor, time.Millisecond)

			d.AddMapResult(hash1, hash2)
			require.Eventually(t, func() bool { return updater.callCount("map") >= 2 }, 5*time.Second, time.Millisecond)
			updater.allow("map")

			// 2 objects + 1 map
			waitForObjects(t, updater.InMemoryServer, 3, 5*time.Second)
			waitForEmptyGraph(t, d)
		})
	}
}

func TestRefusedPhonyLeavesTheQueue(t *testing.T) {
	updater := newRefusingUpdater(map[string]error{hash1.String(): errRefused})
	accessor := newTestAccessor()
	accessor.blobs[hash1] = content1
	first, second := newObject(hash1), newObject(hash1, hash1)
	accessor.objects[first.Hash] = first.Encoded
	accessor.objects[second.Hash] = second.Encoded
	// A retry is too late for the test, so the answer has to come from a new request.
	d := startSync(t, updater, accessor, time.Hour)

	wait := func(snapshot entities.Hash) error {
		results := make(chan error, 10)
		d.Phony(1, []entities.Hash{snapshot}, func(err error) {
			if err == nil || abfsgrpc.IsAccessRefusal(err) {
				results <- err
			}
		})
		select {
		case err := <-results:
			return err
		case <-time.After(10 * time.Second):
			return context.DeadlineExceeded
		}
	}

	for i, snapshot := range []entities.Hash{first.Hash, second.Hash, second.Hash} {
		require.ErrorIs(t, wait(snapshot), errRefused)
		require.Equal(t, i+1, updater.callCount(hash1.String()))
		waitForEmptyGraph(t, d)
	}

	updater.allow(hash1.String())
	require.NoError(t, wait(second.Hash))
	waitForEmptyGraph(t, d)
}

// A user gets a role after the server refused a file that cacheman pushes by itself. The next save
// of a workspace with that file must not wait for the next retry of the file.
func TestSaveNeedsRefusedObject(t *testing.T) {
	updater := newRefusingUpdater(map[string]error{hash1.String(): errRefused})
	accessor := newTestAccessor()
	accessor.blobs[hash1] = content1
	snapshot := newObject(hash1)
	accessor.objects[snapshot.Hash] = snapshot.Encoded
	d := startSync(t, updater, accessor, time.Hour)

	refusals := make(chan error, 10)
	d.PutObjectOrDrop(hash1, entities.ObjectTypeBlob, time.Hour, func(err error) { refusals <- err })
	require.ErrorIs(t, <-refusals, errRefused)
	updater.allow(hash1.String())

	saved := make(chan error, 10)
	d.Phony(1, []entities.Hash{snapshot.Hash}, func(err error) {
		if err == nil || abfsgrpc.IsAccessRefusal(err) {
			saved <- err
		}
	})
	select {
	case err := <-saved:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the save waits for the next retry of the file")
	}
	waitForEmptyGraph(t, d)
}
