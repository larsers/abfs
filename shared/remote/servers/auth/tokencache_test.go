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

package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func idToken(claims string) string {
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".c2ln"
}

func idTokenFor(issued time.Time, lifetime time.Duration) string {
	return idToken(fmt.Sprintf(`{"iat":%d,"exp":%d}`, issued.Unix(), issued.Add(lifetime).Unix()))
}

type fetchResult struct {
	token string
	err   error
}

type cacheTest struct {
	*tokenCache
	t       *testing.T
	path    string
	clock   time.Time
	results chan fetchResult
	fetches int
}

// newCacheTest returns a cache whose fetches wait for a result from the test.
func newCacheTest(t *testing.T) *cacheTest {
	c := &cacheTest{
		t:       t,
		path:    filepath.Join(t.TempDir(), "credentials.json"),
		clock:   time.Unix(1_800_000_000, 0),
		results: make(chan fetchResult, 1),
	}
	c.tokenCache = newTokenCache(func() string { return c.path }, func(ctx context.Context) (string, error) {
		c.fetches++
		r := <-c.results
		return r.token, r.err
	})
	c.now = func() time.Time { return c.clock }
	return c
}

// get returns the result of Token. It does not wait for a refresh that runs in the background.
func (c *cacheTest) get() (string, error) {
	c.t.Helper()
	token, err := c.Token(c.t.Context())
	if err != nil {
		return "", err
	}
	require.Equal(c.t, "Bearer", token.Type())
	return token.AccessToken, nil
}

// finish gives the refresh that runs in the background its result.
func (c *cacheTest) finish(r fetchResult) {
	c.t.Helper()
	c.mu.Lock()
	running := c.running
	c.mu.Unlock()
	require.NotNil(c.t, running)
	c.results <- r
	<-running.done
}

func (c *cacheTest) requireNoRefresh() {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Nil(c.t, c.running)
}

func TestTokenCache_RefreshesInBackground(t *testing.T) {
	require := require.New(t)
	c := newCacheTest(t)
	first := idTokenFor(c.clock, time.Hour)
	c.results <- fetchResult{token: first}
	got, err := c.get()
	require.NoError(err)
	require.Equal(first, got)

	c.clock = c.clock.Add(29 * time.Minute)
	_, err = c.get()
	require.NoError(err)
	c.requireNoRefresh()

	c.clock = c.clock.Add(time.Minute)
	for range 3 {
		got, err = c.get()
		require.NoError(err)
		require.Equal(first, got)
	}
	second := idTokenFor(c.clock, time.Hour)
	c.finish(fetchResult{token: second})
	require.Equal(2, c.fetches)
	got, err = c.get()
	require.NoError(err)
	require.Equal(second, got)
}

func TestTokenCache_KeepsTokenDuringOutage(t *testing.T) {
	require := require.New(t)
	c := newCacheTest(t)
	first := idTokenFor(c.clock, time.Hour)
	c.results <- fetchResult{token: first}
	_, err := c.get()
	require.NoError(err)

	outage := &tokenError{code: codes.Unavailable, msg: "no network"}
	c.clock = c.clock.Add(59 * time.Minute)
	_, err = c.get()
	require.NoError(err)
	c.finish(fetchResult{err: outage})
	got, err := c.get()
	require.NoError(err)
	require.Equal(first, got)
	c.requireNoRefresh()

	c.clock = c.clock.Add(time.Minute)
	c.results <- fetchResult{err: outage}
	_, err = c.get()
	require.Equal(codes.Unavailable, status.Code(err))

	// The next try waits for the pause.
	_, err = c.get()
	require.Equal(codes.Unavailable, status.Code(err))
	require.Equal(3, c.fetches)

	c.clock = c.clock.Add(retryPause)
	second := idTokenFor(c.clock, time.Hour)
	c.results <- fetchResult{token: second}
	got, err = c.get()
	require.NoError(err)
	require.Equal(second, got)
}

func TestTokenCache_EndedLoginWaitsForNewFile(t *testing.T) {
	require := require.New(t)
	c := newCacheTest(t)
	ended := &tokenError{code: codes.Unauthenticated, msg: "ended", final: true}
	c.results <- fetchResult{err: ended}
	_, err := c.get()
	require.ErrorIs(err, ended)

	c.clock = c.clock.Add(24 * time.Hour)
	_, err = c.get()
	require.ErrorIs(err, ended)
	require.Equal(1, c.fetches)

	// The file appears, and later it is replaced while the token is still good.
	require.NoError(os.WriteFile(c.path, []byte("1"), 0600))
	first := idTokenFor(c.clock, time.Hour)
	c.results <- fetchResult{token: first}
	got, err := c.get()
	require.NoError(err)
	require.Equal(first, got)

	require.NoError(os.WriteFile(c.path, []byte("22"), 0600))
	second := idToken(fmt.Sprintf(`{"exp":%d,"sub":"kim"}`, c.clock.Add(time.Hour).Unix()))
	c.results <- fetchResult{token: second}
	token, err := c.Token(t.Context())
	require.NoError(err)
	require.Equal(second, token.AccessToken)
	require.Equal("kim", Subject(token))
	require.Equal(3, c.fetches)
}

// newCacheTestWithToken returns a cache that has a token for an hour from the file at c.path.
func newCacheTestWithToken(t *testing.T) (*cacheTest, string) {
	c := newCacheTest(t)
	require.NoError(t, os.WriteFile(c.path, []byte("1"), 0600))
	token := idTokenFor(c.clock, time.Hour)
	c.results <- fetchResult{token: token}
	got, err := c.get()
	require.NoError(t, err)
	require.Equal(t, token, got)
	return c, token
}

func TestTokenCache_NewFileFails(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  *tokenError
	}{
		{name: "outage", err: &tokenError{code: codes.Unavailable, msg: "no network"}},
		{name: "half written", err: &tokenError{code: codes.Unauthenticated, msg: "not valid"}},
		{name: "ended", err: &tokenError{code: codes.Unauthenticated, msg: "ended", final: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			c, first := newCacheTestWithToken(t)
			require.NoError(os.WriteFile(c.path, []byte("22"), 0600))
			c.results <- fetchResult{err: tt.err}
			for range 2 {
				got, err := c.get()
				if tt.err.final {
					require.ErrorIs(err, tt.err)
					continue
				}
				require.NoError(err)
				require.Equal(first, got)
			}
			require.Equal(2, c.fetches)
			if tt.err.final {
				return
			}

			// Only the first try is worth a wait.
			c.clock = c.clock.Add(retryPause)
			got, err := c.get()
			require.NoError(err)
			require.Equal(first, got)
			second := idTokenFor(c.clock, time.Hour)
			c.finish(fetchResult{token: second})
			got, err = c.get()
			require.NoError(err)
			require.Equal(second, got)
		})
	}
}

func TestTokenCache_NewFileDuringRefresh(t *testing.T) {
	require := require.New(t)
	c, _ := newCacheTestWithToken(t)
	c.clock = c.clock.Add(30 * time.Minute)
	_, err := c.get()
	require.NoError(err)

	require.NoError(os.WriteFile(c.path, []byte("22"), 0600))
	oldLogin, newLogin := idTokenFor(c.clock, time.Hour), idTokenFor(c.clock, 2*time.Hour)
	go func() {
		c.results <- fetchResult{token: oldLogin}
		c.results <- fetchResult{token: newLogin}
	}()
	got, err := c.get()
	require.NoError(err)
	require.Equal(newLogin, got)
	require.Equal(3, c.fetches)
}

func TestTokenCache_NewFileSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		c, first := newCacheTestWithToken(t)
		require.NoError(os.WriteFile(c.path, []byte("22"), 0600))
		start := time.Now()
		for range 2 {
			got, err := c.get()
			require.NoError(err)
			require.Equal(first, got)
			require.Equal(refreshTimeout, time.Since(start))
		}
		second := idTokenFor(c.clock, 2*time.Hour)
		c.finish(fetchResult{token: second})
		got, err := c.get()
		require.NoError(err)
		require.Equal(second, got)
	})
}

func TestTokenCache_LogsEndedLoginOnce(t *testing.T) {
	require := require.New(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	c, first := newCacheTestWithToken(t)

	c.clock = c.clock.Add(30 * time.Minute)
	_, err := c.get()
	require.NoError(err)
	c.finish(fetchResult{err: userLoginError("Your Google login has ended.")})
	for range 3 {
		c.clock = c.clock.Add(time.Minute)
		got, err := c.get()
		require.NoError(err)
		require.Equal(first, got)
		c.requireNoRefresh()
	}
	require.Equal(1, bytes.Count(buf.Bytes(), []byte("\n")), buf.String())
	require.Contains(buf.String(), `Your Google login has ended. Run "gcloud auth application-default login".`)
	require.NotContains(buf.String(), first)
}

func TestTokenCache_ClockSetBack(t *testing.T) {
	require := require.New(t)
	c, _ := newCacheTestWithToken(t)

	// The old token would seem to live for three more hours.
	c.clock = c.clock.Add(-2 * time.Hour)
	outage := &tokenError{code: codes.Unavailable, msg: "no network"}
	c.results <- fetchResult{err: outage}
	_, err := c.get()
	require.ErrorIs(err, outage)

	// The next try does not wait until the clock is there again.
	c.clock = c.clock.Add(-time.Hour)
	second := idTokenFor(c.clock, time.Hour)
	c.results <- fetchResult{token: second}
	got, err := c.get()
	require.NoError(err)
	require.Equal(second, got)
	require.Equal(3, c.fetches)
}

func TestTokenCache_ClockSetBackDuringRefresh(t *testing.T) {
	require := require.New(t)
	c, _ := newCacheTestWithToken(t)
	c.clock = c.clock.Add(30 * time.Minute)
	_, err := c.get()
	require.NoError(err)

	c.clock = c.clock.Add(-2 * time.Hour)
	outage := &tokenError{code: codes.Unavailable, msg: "no network"}
	c.finish(fetchResult{err: outage})
	_, err = c.get()
	require.ErrorIs(err, outage)
}

func TestTokenCache_CallerKeepsItsDeadline(t *testing.T) {
	require := require.New(t)
	c := newCacheTest(t)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := c.Token(ctx)
	require.Equal(codes.DeadlineExceeded, status.Code(err))

	// The refresh goes on, and the next caller gets its result.
	token := idTokenFor(c.clock, time.Hour)
	c.finish(fetchResult{token: token})
	got, err := c.get()
	require.NoError(err)
	require.Equal(token, got)
	require.Equal(1, c.fetches)
}

// The refresh starts after the call, so its error always comes too late for a caller with the same limit.
func TestTokenCache_CallerWithRefreshTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		c := newTokenCache(func() string { return "" }, func(ctx context.Context) (string, error) {
			time.Sleep(refreshTimeout)
			return "", &tokenError{code: codes.Unavailable, msg: "the login service does not answer"}
		})
		call := func() error {
			ctx, cancel := context.WithTimeout(t.Context(), refreshTimeout)
			defer cancel()
			time.Sleep(time.Millisecond)
			_, err := c.Token(ctx)
			return err
		}
		err := call()
		require.Equal(codes.DeadlineExceeded, status.Code(err))
		require.EqualError(err, "context deadline exceeded while waiting for a login token")

		time.Sleep(2 * retryPause)
		err = call()
		require.Equal(codes.DeadlineExceeded, status.Code(err))
		require.EqualError(err, "context deadline exceeded while waiting for a login token. The last try failed: the login service does not answer")
		time.Sleep(refreshTimeout)
	})
}

func TestTokenCache_OneRefreshForAllCallers(t *testing.T) {
	c := newCacheTest(t)
	errs := make(chan error)
	for range 10 {
		go func() {
			_, err := c.Token(t.Context())
			errs <- err
		}()
	}
	c.results <- fetchResult{token: idTokenFor(c.clock, time.Hour)}
	for range 10 {
		require.NoError(t, <-errs)
	}
	require.Equal(t, 1, c.fetches)
}

func TestReadIDToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tt := range []struct {
		name  string
		token string
		want  time.Duration
		sub   string
		err   bool
	}{
		{name: "new", token: idTokenFor(now, time.Hour), want: time.Hour},
		{name: "from a cache", token: idTokenFor(now.Add(-50*time.Minute), time.Hour), want: 10 * time.Minute},
		{name: "no issue time", token: idToken(fmt.Sprintf(`{"exp":%d}`, now.Unix()+60)), want: time.Minute},
		{name: "subject", token: idToken(fmt.Sprintf(`{"exp":%d,"sub":"kim"}`, now.Unix()+60)), want: time.Minute, sub: "kim"},
		{name: "slow local clock", token: idTokenFor(now.Add(3*time.Hour), time.Hour), want: time.Hour},
		{name: "fast local clock", token: idTokenFor(now.Add(-3*time.Hour), time.Hour), want: retryPause},
		{name: "no expiry", token: idToken(`{}`), err: true},
		{name: "not a token", token: "secret", err: true},
		{name: "bad payload", token: "secret.secret.secret", err: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, subject, err := readIDToken(tt.token, now)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.sub, subject)
			if tt.err {
				var tokenErr *tokenError
				require.ErrorAs(t, err, &tokenErr)
				require.Equal(t, codes.Unauthenticated, tokenErr.code)
				require.NotContains(t, err.Error(), "secret")
				return
			}
			require.NoError(t, err)
		})
	}
}
