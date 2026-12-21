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
func startMapWithMissingLink(g graphDriver, from entities.Hash) *node {
	to := testHash("2")
	r := &AddMapRequest{from: from, to: to}
	g.handle(&newRequest{request: r})
	g.run(r, missing(from, to))
	g.link(to)
	g.run(NewObjectRequest(to), nil)
	return g.start(r)
}

func TestRefusedMap_DropsQueuedLinks(t *testing.T) {
	g := newGraphDriver(nil)
	from, child, shared := testHash("1"), testHash("3"), testHash("4")
	refs := &PutRefsRequest{refs: []entities.RefHash{{Ref: "refs/heads/main", Hash: shared}}}

	m := startMapWithMissingLink(g, from)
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

			m := startMapWithMissingLink(g, from)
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
