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

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
)

type mockWhoAmIClient struct {
	ABFSClient
	reply string
	err   error
	calls int
}

func (m *mockWhoAmIClient) WhoAmI(context.Context) (string, error) {
	m.calls++
	return m.reply, m.err
}

const kimReply = `{"email":"kim@example.com","email_verified":true,"ref_user":"kim=example.com"}`

func newRefUserCacheman(client ABFSClient) *CacheMan {
	c := &CacheMan{
		config:     &instance.Config{RemoteServers: []string{"server:50051"}},
		abfsClient: client,
		printer:    &bufferPrinter{},
	}
	c.serverReachable.Store(true)
	return c
}

// getRefUser calls the route and returns the name, or the error and status 500.
func getRefUser(t *testing.T, c *CacheMan, query string) (string, int) {
	t.Helper()
	w := httptest.NewRecorder()
	c.httpHandler().ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/ref-user"+query, nil))
	var answer string
	require.NoError(t, json.NewDecoder(w.Body).Decode(&answer))
	return answer, w.Code
}

func requireRefUser(t *testing.T, c *CacheMan, query, want string) {
	t.Helper()
	name, code := getRefUser(t, c, query)
	require.Equal(t, http.StatusOK, code, name)
	require.Equal(t, want, name)
}

func requireNoRefUser(t *testing.T, c *CacheMan, query, wantErr string) {
	t.Helper()
	msg, code := getRefUser(t, c, query)
	require.Equal(t, http.StatusInternalServerError, code)
	require.Contains(t, msg, wantErr)
}

func expireRefUser(c *CacheMan) {
	answer := *c.lastRefUser.Load()
	answer.time = answer.time.Add(-2 * refUserTTL)
	c.lastRefUser.Store(&answer)
}

func TestRefUser_Cache(t *testing.T) {
	client := &mockWhoAmIClient{reply: kimReply}
	c := newRefUserCacheman(client)
	requireRefUser(t, c, "", "kim=example.com")

	client.reply = `{"email":"kim@example.com","email_verified":true}`
	requireRefUser(t, c, "", "kim=example.com")
	requireRefUser(t, c, "?offline-ok=true", "kim=example.com")
	require.Equal(t, 1, client.calls)

	expireRefUser(c)
	requireRefUser(t, c, "", "")
	require.Equal(t, 2, client.calls)

	// The answer belongs to the server that gave it.
	c.abfsClient = &mockWhoAmIClient{reply: kimReply}
	requireRefUser(t, c, "", "kim=example.com")
}

type mockLoginSubjectClient struct {
	mockWhoAmIClient
	subject string
}

func (m *mockLoginSubjectClient) LoginSubject(context.Context) string {
	return m.subject
}

func TestRefUser_OtherLogin(t *testing.T) {
	for _, query := range []string{"", "?offline-ok=true"} {
		client := &mockLoginSubjectClient{mockWhoAmIClient{reply: "{}"}, "guest"}
		c := newRefUserCacheman(client)
		requireRefUser(t, c, query, "")

		client.reply, client.subject = kimReply, "kim"
		requireRefUser(t, c, query, "kim=example.com")
		requireRefUser(t, c, query, "kim=example.com")
		require.Equal(t, 2, client.calls)

		// Without a token, nothing says that the user is another one.
		client.subject = ""
		requireRefUser(t, c, query, "kim=example.com")
		require.Equal(t, 2, client.calls)

		// The name of another user is no answer, also if the server is away.
		client.subject, client.err = "robin", errors.New("server is down")
		requireRefUser(t, c, "?offline-ok=true", "")
	}
}

func TestRefUser_Error(t *testing.T) {
	client := &mockWhoAmIClient{err: errors.New("server is down")}
	c := newRefUserCacheman(client)
	requireNoRefUser(t, c, "", "server is down")
	requireRefUser(t, c, "?offline-ok=true", "")

	// An error is not kept.
	client.err, client.reply = nil, kimReply
	requireRefUser(t, c, "", "kim=example.com")

	// Only a caller that asks for it gets an old answer.
	client.err = errors.New("server is down")
	expireRefUser(c)
	requireNoRefUser(t, c, "", "server is down")
	requireRefUser(t, c, "?offline-ok=true", "kim=example.com")
}

func TestRefUser_BeforeHealthCheck(t *testing.T) {
	client := &mockWhoAmIClient{reply: kimReply}
	c := newRefUserCacheman(client)
	c.serverReachable.Store(false)
	requireRefUser(t, c, "?offline-ok=true", "kim=example.com")

	// An old answer is good enough while the server is away.
	expireRefUser(c)
	requireRefUser(t, c, "?offline-ok=true", "kim=example.com")
	require.Equal(t, 1, client.calls)
}

// hangingClient is connected to a server that does not answer.
type hangingClient struct {
	ABFSClient
	calls atomic.Int32
}

func (m *hangingClient) WhoAmI(ctx context.Context) (string, error) {
	m.calls.Add(1)
	<-ctx.Done()
	return "", ctx.Err()
}

func TestRefUser_MountsShareTheFirstQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &hangingClient{}
		c := newRefUserCacheman(client)
		c.serverReachable.Store(false)

		start := time.Now()
		names := make(chan string, 10)
		for range cap(names) {
			go func() {
				name, _ := c.refUser(t.Context(), true)
				names <- name
			}()
		}
		for range cap(names) {
			require.Empty(t, <-names)
		}
		require.Equal(t, refUserTimeout, time.Since(start))
		requireRefUser(t, c, "?offline-ok=true", "")
		require.Equal(t, refUserTimeout, time.Since(start), "a later mount waits again")
		require.EqualValues(t, 1, client.calls.Load())

		c.serverReachable.Store(true)
		c.setABFSClient(&mockWhoAmIClient{reply: kimReply})
		requireRefUser(t, c, "?offline-ok=true", "kim=example.com")
	})
}

func TestRefUser_WaitsForTheClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newRefUserCacheman(&localOnlyClient{})
		c.serverReachable.Store(false)
		time.AfterFunc(refUserTimeout/2, func() { c.setABFSClient(&mockWhoAmIClient{reply: kimReply}) })
		requireRefUser(t, c, "?offline-ok=true", "kim=example.com")
	})
}

func TestRefUser_Timeout(t *testing.T) {
	var deadline time.Time
	c := newRefUserCacheman(&mockDeadlineClient{deadline: &deadline})
	requireRefUser(t, c, "?offline-ok=true", "")
	require.WithinDuration(t, time.Now().Add(refUserTimeout), deadline, refUserTimeout)
}

type mockDeadlineClient struct {
	ABFSClient
	deadline *time.Time
}

func (m *mockDeadlineClient) WhoAmI(ctx context.Context) (string, error) {
	*m.deadline, _ = ctx.Deadline()
	return "{}", nil
}

func TestRefUser_NoServer(t *testing.T) {
	c := newRefUserCacheman(&localOnlyClient{})
	requireNoRefUser(t, c, "", "has not connected to the server yet")
	requireRefUser(t, c, "?offline-ok=true", "")

	c.config = &instance.Config{RemoteServers: []string{"server:50051"}, LocalOnly: true}
	requireRefUser(t, c, "", "")
	c.config = &instance.Config{RemoteServers: []string{"server:50051"}, RBEAsCAS: true}
	requireRefUser(t, c, "", "")
	c.config = &instance.Config{}
	requireRefUser(t, c, "", "")
}

// Only a server that has given a name before is known to refuse the OS user.
func TestRefUser_LogNoAnswer(t *testing.T) {
	const message = "no answer about the name of this user"
	down := func() ABFSClient { return &mockWhoAmIClient{err: errors.New("server is down")} }
	for _, tc := range []struct {
		name, reply string
		servers     []string // after the first answer
		wantLog     bool
	}{
		{name: "no roles", reply: "{}", servers: []string{"server:50051"}},
		{name: "roles", reply: kimReply, servers: []string{"server:50051"}, wantLog: true},
		{name: "another server", reply: kimReply, servers: []string{"other:50051"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			c := newRefUserCacheman(down())
			printer := &bufferPrinter{}
			c.printer = printer
			// Cacheman has just started.
			requireRefUser(t, c, "?offline-ok=true", "")
			require.Empty(printer.buf.String())

			c.abfsClient = &mockWhoAmIClient{reply: tc.reply}
			_, code := getRefUser(t, c, "")
			require.Equal(http.StatusOK, code)
			c.config = &instance.Config{RemoteServers: tc.servers}
			c.abfsClient = down()
			requireRefUser(t, c, "?offline-ok=true", "")
			if tc.wantLog {
				require.Contains(printer.buf.String(), message)
			} else {
				require.Empty(printer.buf.String())
			}
		})
	}
}

func TestRefUser_HealthBypass(t *testing.T) {
	require := require.New(t)
	c := newRefUserCacheman(&mockWhoAmIClient{reply: kimReply})
	c.serverReachable.Store(false)
	c.config.CacheDir = t.TempDir()
	statusDir := filepath.Join(c.config.CacheDir, StatusDirName)
	require.NoError(os.MkdirAll(statusDir, 0755))
	require.NoError(os.WriteFile(filepath.Join(statusDir, HealthBypassFileName), nil, 0644))
	require.NoError(c.doCheckRemoteHealth())
	requireRefUser(t, c, "?offline-ok=true", "kim=example.com")
}

// refusingRefsClient is connected to a server with roles that refuses every update of a ref.
type refusingRefsClient struct {
	ABFSClient
	calls atomic.Int32
}

func (m *refusingRefsClient) WhoAmI(context.Context) (string, error) {
	return kimReply, nil
}

func (m *refusingRefsClient) PutRefs(context.Context, string, string, []entities.RefHash) error {
	m.calls.Add(1)
	return abfsgrpc.WrapErrorInStatus(&remote.ErrPermissionDenied{Action: "PutRefs"})
}

func TestLogMisnamedMount(t *testing.T) {
	c, server := newEvidenceCacheman(t)
	client := &refusingRefsClient{ABFSClient: server}
	c.abfsClient = client
	c.config.RemoteServers = []string{"server:50051"}
	printer := &bufferPrinter{}
	c.printer = printer
	c.setupDAGSync(context.Background(), c.config, true)
	c.getSync().FailCooldown = time.Millisecond
	logged := func(ref string) int {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return strings.Count(printer.buf.String(), "The server refused the record "+ref+" of a mount, because the name of this user is kim=example.com.")
	}
	put := func(ref string) {
		body, err := json.Marshal(protocol.PutRefsReq{Server: "s", Project: entities.ABFSMetaProject, Refs: []protocol.RefHash{{Ref: ref, Hash: entities.EmptyDirHash.String()}}})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		c.httpHandler().ServeHTTP(w, httptest.NewRequest("POST", "http://localhost/put-refs", bytes.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code)
	}

	const own, other, osUser = "refs/abfs/mount/user/kim=example.com/1", "refs/abfs/build/user/kim/1", "refs/abfs/mount/user/kim/1"
	put(own)
	put(other)
	put(osUser)
	require.Eventually(t, func() bool { return logged(osUser) > 0 }, 10*time.Second, time.Millisecond)
	calls := client.calls.Load()
	require.Eventually(t, func() bool { return client.calls.Load() > calls+10 }, 10*time.Second, time.Millisecond)
	require.Equal(t, 1, logged(osUser))
	require.Zero(t, logged(own))
	require.Zero(t, logged(other))
}

type mockLoginClient struct {
	mockLoginSubjectClient
	loginErr error
}

func (m *mockLoginClient) CheckLogin(context.Context) error {
	return m.loginErr
}

// The client is wrapped for the metrics, which must not hide its login.
func TestLoginOfTrackedClient(t *testing.T) {
	c := newRefUserCacheman(nil)
	client := &mockLoginClient{mockLoginSubjectClient{subject: "kim"}, errors.New("the login has ended")}
	c.setABFSClient(c.trackServerRPCs(client))
	require.ErrorIs(t, c.checkLogin(t.Context()), client.loginErr)
	require.Equal(t, "kim", loginSubject(t.Context(), c.remoteClient()))
}
