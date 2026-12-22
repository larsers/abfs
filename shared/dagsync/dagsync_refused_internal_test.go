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

package dagsync

import (
	"log"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

func testHash(digit string) entities.Hash {
	return entities.NewHash(strings.Repeat(digit, 40))
}

// graphDriver feeds messages to a dagsync that is not started, so that a test controls their order.
type graphDriver struct {
	*DAGSync
}

func newGraphDriver(logger *log.Logger) graphDriver {
	d := New(&DagSyncOpts{Logger: logger})
	// Keeps the scheduled jobs from running, since the test sends their results.
	d.stopped.Store(true)
	return graphDriver{d}
}

func (g graphDriver) start(r Request) *node {
	n := g.nodes[r.String()]
	g.transit(n, RunningState)
	return n
}

func (g graphDriver) run(r Request, err error) {
	g.handle(&executed{node: g.start(r), err: err})
}

func (g graphDriver) requestLink(h entities.Hash) *node {
	r := NewObjectRequest(h)
	g.handle(&newRequest{request: r, link: true})
	return g.nodes[r.String()]
}

func (g graphDriver) link(h entities.Hash, links ...entities.Hash) *node {
	n := g.requestLink(h)
	g.handle(&requestLinked{node: n, links: links, oldType: n.request.Type()})
	return n
}

func missing(links ...entities.Hash) error {
	return &remote.ErrObjectLinkValidation{MissingLinks: links}
}

// startMapWithMissingLink returns a map that runs again while the upload of its link from has not started.
func startMapWithMissingLink(g graphDriver, from entities.Hash, dropAfter time.Duration, callbacks ...Callback) *node {
	to := testHash("2")
	r := &AddMapRequest{from: from, to: to}
	g.handle(&newRequest{request: r, dropAfter: dropAfter, callbacks: callbacks})
	g.run(r, missing(from, to))
	g.link(to)
	g.run(NewObjectRequest(to), nil)
	return g.start(r)
}

func TestRefusedMap_DropsQueuedLinks(t *testing.T) {
	g := newGraphDriver(nil)
	from, child, shared := testHash("1"), testHash("3"), testHash("4")
	refs := &PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/heads/main", Hash: shared}}}

	m := startMapWithMissingLink(g, from, 0)
	g.link(from, child, shared)
	g.run(NewObjectRequest(from), missing(child, shared))
	childNode := g.link(child)
	g.run(NewObjectRequest(child), status.Error(codes.Unavailable, "unavailable"))
	g.link(shared)
	g.handle(&newRequest{request: refs})

	g.handle(&executed{node: m, err: &remote.ErrPermissionDenied{Action: "writing map result"}})

	// Messages that were on their way do not bring the dropped nodes back.
	g.handle(&retryFailedNode{childNode})
	require.Nil(t, g.requestLink(child))

	require.Len(t, g.nodes, 2)
	require.Equal(t, QueuedState, g.nodes[shared.String()].state)
	require.Equal(t, BlockedState, g.nodes[refs.String()].state)
	require.Equal(t, 1, g.queue.Len())
	require.Zero(t, g.runningCount)

	buf := new(strings.Builder)
	g.Validate(t.Context(), buf, time.Minute)
	require.Equal(t, "all good!\n", buf.String())
}

func TestRefusedMapOrDrop(t *testing.T) {
	require := require.New(t)
	g := newGraphDriver(nil)
	from, only, pushed, needed := testHash("1"), testHash("3"), testHash("4"), testHash("5")
	refs := &PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/heads/main", Hash: needed}}}
	mapErrs, pushErrs := make(chan error, 4), make(chan error, 4)

	m := startMapWithMissingLink(g, from, time.Hour, func(err error) { mapErrs <- err })
	var linkErr *remote.ErrObjectLinkValidation
	require.ErrorAs(<-mapErrs, &linkErr)
	g.link(from, only, pushed, needed)
	g.run(NewObjectRequest(from), missing(only, pushed, needed))
	for _, h := range []entities.Hash{only, pushed, needed} {
		g.link(h)
	}
	g.handle(&newRequest{request: NewObjectRequest(pushed), dropAfter: time.Hour, callbacks: []Callback{func(err error) { pushErrs <- err }}})
	g.handle(&newRequest{request: refs})
	require.Equal(int64(2), g.droppable)
	require.Equal(2, g.waiters)

	refusal := &remote.ErrPermissionDenied{Action: "writing map result"}
	g.handle(&executed{node: m, err: refusal})
	require.Equal(refusal, <-mapErrs)
	require.Len(g.nodes, 3)
	require.Equal(QueuedState, g.nodes[pushed.String()].state)
	require.Equal(QueuedState, g.nodes[needed.String()].state)
	require.Equal(BlockedState, g.nodes[refs.String()].state)
	require.Equal(int64(1), g.droppable)
	require.Equal(1, g.waiters)
	buf := new(strings.Builder)
	g.Validate(t.Context(), buf, time.Minute)
	require.Equal("all good!\n", buf.String())

	// An object that is in no local store anymore stays for the ref, but not for a push that may be dropped.
	for _, h := range []entities.Hash{needed, pushed} {
		g.nodes[h.String()].missingSince = time.Now().Add(-2 * time.Hour)
		g.run(NewObjectRequest(h), entities.ErrNotExist)
	}
	require.ErrorIs(<-pushErrs, ErrDropped)
	require.Len(g.nodes, 2)
	require.Equal(FailedState, g.nodes[needed.String()].state)
	require.Zero(g.droppable)
	require.Zero(g.waiters)
	require.Zero(g.queue.Len())
}

func TestRefusedMap_DropsLinkInFlight(t *testing.T) {
	tests := []struct {
		name   string
		result requestLinked
	}{
		{name: "linked", result: requestLinked{links: []entities.Hash{testHash("3")}, oldType: "object"}},
		{name: "link error", result: requestLinked{err: entities.ErrNotExist, oldType: "object"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGraphDriver(nil)
			from := testHash("1")

			m := startMapWithMissingLink(g, from, 0)
			n := g.requestLink(from)
			g.handle(&executed{node: m, err: &remote.ErrPermissionDenied{Action: "writing map result"}})
			require.Len(t, g.nodes, 1)

			tt.result.node = n
			g.handle(&tt.result)
			require.Empty(t, g.nodes)
			for state, counts := range g.stateCounts {
				for reqType, count := range counts {
					require.Zerof(t, count, "%s nodes in state %s", reqType, NodeState(state))
				}
			}
		})
	}
}

func TestRefusedPhony_KeepsRequestedLink(t *testing.T) {
	g := newGraphDriver(nil)
	tree, file, refused := testHash("1"), testHash("2"), testHash("3")
	phony := &PhonyRequest{links: []entities.Hash{tree}}
	g.handle(&newRequest{request: phony, callbacks: []Callback{func(error) {}}})
	g.run(phony, missing(tree))
	g.link(tree)
	g.run(NewObjectRequest(tree), missing(file, refused))
	g.link(file)
	g.link(refused)
	g.handle(&newRequest{request: NewObjectRequest(file)})

	g.run(NewObjectRequest(refused), &remote.ErrPermissionDenied{Action: "writing objects"})

	require.Len(t, g.nodes, 1)
	require.Equal(t, QueuedState, g.nodes[file.String()].state)
	require.Zero(t, g.waiters)
	g.run(NewObjectRequest(file), nil)
	require.Empty(t, g.nodes)
}

func TestRefusedPhonyRequest_Dropped(t *testing.T) {
	g := newGraphDriver(nil)
	results := make(chan error, 2)
	phony := &PhonyRequest{links: []entities.Hash{testHash("1")}}
	g.handle(&newRequest{request: phony, callbacks: []Callback{func(err error) { results <- err }}})

	refusal := &remote.ErrPermissionDenied{Action: "reading headers"}
	g.run(phony, refusal)
	require.Equal(t, refusal, <-results)
	require.Empty(t, g.nodes)
	require.Zero(t, g.runningCount)
}

func TestLateRetryOfRunningNode(t *testing.T) {
	g := newGraphDriver(nil)
	r := NewObjectRequest(testHash("1"))
	g.handle(&newRequest{request: r})
	n := g.link(testHash("1"))
	g.run(r, status.Error(codes.Unavailable, "unavailable"))
	require.Equal(t, FailedState, n.state)

	// A new request starts the node again before the message of the scheduled retry is handled.
	g.handle(&newRequest{request: r})
	g.start(r)
	g.handle(&retryFailedNode{n})
	require.Equal(t, RunningState, n.state)
	require.Zero(t, g.queue.Len())

	g.handle(&executed{node: n})
	require.Empty(t, g.nodes)
	require.Zero(t, g.runningCount)
}

func TestRefusedMap_Log(t *testing.T) {
	buf := new(strings.Builder)
	g := newGraphDriver(log.New(buf, "", 0))

	for _, digit := range []string{"1", "2", "3"} {
		r := &AddMapRequest{from: testHash(digit), to: testHash("4")}
		g.handle(&newRequest{request: r})
		g.run(r, &remote.ErrPermissionDenied{Action: "writing map result"})
	}
	g.handle(&runMaintenance{})
	require.Equal(t, 1, strings.Count(buf.String(), "\n"))
	require.Contains(t, buf.String(), "Dropped 1 cache entries")

	g.refusedMapsLoggedAt = g.refusedMapsLoggedAt.Add(-refusedLogInterval)
	g.handle(&runMaintenance{})
	require.Equal(t, 2, strings.Count(buf.String(), "\n"))
	require.Contains(t, buf.String(), "Dropped 2 cache entries")
}

func TestRefusedRef_NewUpdateRetriesIt(t *testing.T) {
	require := require.New(t)
	g := newGraphDriver(nil)
	update := func(hash entities.Hash) (*PutRefsRequest, chan error) {
		r := &PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/abfs/ws/user/kim=example.com/x", Hash: hash}}}
		errs := make(chan error, 4)
		g.handle(&newRequest{request: r, callbacks: []Callback{func(err error) { errs <- err }}})
		return r, errs
	}
	refusal := &remote.ErrPermissionDenied{Action: "writing refs"}
	first, firstErrs := update(testHash("1"))
	g.run(first, refusal)
	require.Equal(refusal, <-firstErrs)
	require.Equal(FailedState, g.nodes[first.String()].state)

	// The first update runs again at once, and its refusal is the answer for the second one too.
	second, secondErrs := update(testHash("2"))
	require.Equal(QueuedState, g.nodes[first.String()].state)
	require.Equal(BlockedState, g.nodes[second.String()].state)
	g.run(first, refusal)
	require.Equal(refusal, <-secondErrs)

	// The same holds for an update that waits for another one, and the updates keep their order.
	third, thirdErrs := update(testHash("3"))
	require.Equal(QueuedState, g.nodes[first.String()].state)
	require.Equal(BlockedState, g.nodes[second.String()].state)
	require.Equal(BlockedState, g.nodes[third.String()].state)
	g.run(first, nil)
	g.run(second, nil)
	g.run(third, nil)
	require.NoError(<-secondErrs)
	require.NoError(<-thirdErrs)
}

func TestFailedRef_NewUpdateKeepsItsWait(t *testing.T) {
	g := newGraphDriver(nil)
	first := &PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/heads/main", Hash: testHash("1")}}}
	second := &PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/heads/main", Hash: testHash("2")}}}
	g.handle(&newRequest{request: first})
	n := g.nodes[first.String()]
	g.run(first, &remote.ErrPermissionDenied{Action: "writing refs"})
	g.handle(&retryFailedNode{n})
	g.run(first, status.Error(codes.Unavailable, "unavailable"))

	g.handle(&newRequest{request: second, callbacks: []Callback{func(error) {}}})
	require.Equal(t, FailedState, n.state)
	require.Equal(t, 2, n.retries)
	require.Equal(t, BlockedState, g.nodes[second.String()].state)
}

func TestRefusedObject_NewWaitRetriesIt(t *testing.T) {
	refusal := &remote.ErrPermissionDenied{Action: "writing objects"}
	tree, refused, away := testHash("1"), testHash("2"), testHash("3")
	for _, tc := range []struct {
		name string
		// wait sends a request that needs the tree, and then what follows from it.
		wait func(g graphDriver, r Request)
		// queued is true if the tree is in the queue before that.
		queued bool
	}{
		{name: "new tree", wait: func(g graphDriver, r Request) {
			g.handle(&newRequest{request: r, callbacks: []Callback{func(error) {}}})
			g.run(r, missing(tree))
			g.link(tree, refused, away)
		}},
		{name: "server names the objects", wait: func(g graphDriver, r Request) {
			g.handle(&newRequest{request: r, callbacks: []Callback{func(error) {}}})
			g.run(r, missing(tree))
			g.link(tree)
			g.run(NewObjectRequest(tree), missing(refused, away))
		}},
		{name: "queued tree", queued: true, wait: func(g graphDriver, r Request) {
			g.handle(&newRequest{request: r, callbacks: []Callback{func(error) {}}})
		}},
	} {
		for _, r := range []Request{
			&PhonyRequest{links: []entities.Hash{tree}},
			&PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/abfs/ws/user/kim=example.com/x", Hash: tree}}},
		} {
			t.Run(tc.name+" "+r.Type(), func(t *testing.T) {
				require := require.New(t)
				g := newGraphDriver(nil)
				push := func(h entities.Hash) *node {
					g.handle(&newRequest{request: NewObjectRequest(h), dropAfter: time.Hour, callbacks: []Callback{func(error) {}}})
					return g.nodes[h.String()]
				}
				refusedNode, awayNode := push(refused), push(away)
				g.handle(&requestLinked{node: refusedNode, oldType: "object"})
				g.handle(&requestLinked{node: awayNode, oldType: "object"})
				g.run(NewObjectRequest(refused), refusal)
				g.run(NewObjectRequest(away), status.Error(codes.Unavailable, "unavailable"))

				// Nobody waits for a push that may be dropped, or for a cache entry.
				if tc.queued {
					g.handle(&requestLinked{node: push(tree), links: []entities.Hash{refused, away}, oldType: "object"})
				}
				g.handle(&newRequest{request: &AddMapRequest{from: refused, to: away}, dropAfter: time.Hour, callbacks: []Callback{func(error) {}}})
				require.Equal(FailedState, refusedNode.state)

				tc.wait(g, r)
				require.Equal(QueuedState, refusedNode.state)
				require.Equal(FailedState, awayNode.state)
				require.Equal(1, awayNode.retries)

				// One request causes one try.
				g.run(NewObjectRequest(refused), refusal)
				require.Equal(FailedState, refusedNode.state)
				require.Equal(1, refusedNode.retries)
				require.Zero(g.queue.Len())
				buf := new(strings.Builder)
				g.Validate(t.Context(), buf, time.Minute)
				require.Equal("all good!\n", buf.String())

				g.handle(&retryFailedNode{refusedNode})
				g.run(NewObjectRequest(refused), nil)
				g.handle(&retryFailedNode{awayNode})
				g.run(NewObjectRequest(away), nil)
				require.Empty(g.refused)
			})
		}
	}
}

func TestRetryFailed(t *testing.T) {
	require := require.New(t)
	g := newGraphDriver(nil)
	push := func(digit string) *node {
		h := testHash(digit)
		g.handle(&newRequest{request: NewObjectRequest(h)})
		n := g.nodes[h.String()]
		g.handle(&requestLinked{node: n, oldType: "object"})
		return n
	}
	away, refused, missing, running := push("1"), push("2"), push("3"), push("4")
	unavailable := status.Error(codes.Unavailable, "unavailable")
	for range 3 {
		g.run(away.request, unavailable)
		g.run(running.request, unavailable)
		g.handle(&retryFailedNode{away})
		g.handle(&retryFailedNode{running})
	}
	g.run(away.request, unavailable)
	g.start(running.request)
	g.run(refused.request, &remote.ErrPermissionDenied{Action: "writing objects"})
	g.run(missing.request, entities.ErrNotExist)
	require.Equal(4, away.retries)

	g.handle(&retryFailed{})
	require.Equal(QueuedState, away.state)
	require.Zero(away.retries)
	require.Equal(RunningState, running.state)
	require.Equal(FailedState, refused.state)
	require.Equal(FailedState, missing.state)

	// A try that began before the server was back starts with the shortest wait again.
	g.handle(&executed{node: running, err: unavailable})
	require.Equal(1, running.retries)
	buf := new(strings.Builder)
	g.Validate(t.Context(), buf, time.Minute)
	require.Equal("all good!\n", buf.String())
}
