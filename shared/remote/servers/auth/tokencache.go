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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// refreshTimeout is for the requests of a refresh.
	refreshTimeout = 10 * time.Second
	// retryPause is the wait after a failed refresh.
	retryPause = 2 * time.Second
)

// tokenError says why there is no token. gRPC gives its code to the caller of an RPC.
type tokenError struct {
	code codes.Code
	msg  string
	// final is set if only a change of the credentials file can help.
	final bool
}

func (e *tokenError) Error() string {
	return e.msg
}

func (e *tokenError) GRPCStatus() *status.Status {
	return status.New(e.code, e.msg)
}

// fileVersion tells one version of a credentials file from the next. It is zero if there is no file.
type fileVersion struct {
	path    string
	modTime int64
	size    int64
}

func statFile(path string) fileVersion {
	fi, err := os.Stat(path)
	if err != nil {
		return fileVersion{}
	}
	return fileVersion{path: path, modTime: fi.ModTime().UnixNano(), size: fi.Size()}
}

// tokenCache keeps the last ID token of a login. It refreshes the token in the background from half of
// its lifetime on, and when the credentials file changed, and uses the old token until that ends.
type tokenCache struct {
	// fetch gets a new ID token and limits its own time. Its errors are of type *tokenError.
	fetch func(ctx context.Context) (string, error)
	// file returns the path of the credentials file.
	file func() string
	now  func() time.Time

	mu        sync.Mutex
	token     *oauth2.Token
	refreshAt time.Time
	// err is the error of the last refresh.
	err     error
	retryAt time.Time
	// refreshed is the end of the last refresh. If it is in the future, the clock was set back.
	refreshed time.Time
	// fetched is the version of the credentials file at the start of the last refresh.
	fetched fileVersion
	// running is the refresh that runs now, if any.
	running *refresh
}

type refresh struct {
	// done is closed when token and err are set.
	done  chan struct{}
	token *oauth2.Token
	err   error
}

func newTokenCache(file func() string, fetch func(ctx context.Context) (string, error)) *tokenCache {
	return &tokenCache{
		fetch: fetch,
		file:  file,
		// Without the monotonic clock, which stands still while a laptop sleeps.
		now: func() time.Time { return time.Now().Round(0) },
	}
}

// Token implements TokenSource.
func (c *tokenCache) Token(ctx context.Context) (*oauth2.Token, error) {
	file := statFile(c.file())

	c.mu.Lock()
	now := c.now()
	c.checkClock(now)
	if c.running == nil && c.due(file, now) {
		c.fetched = file
		c.running = &refresh{done: make(chan struct{})}
		go c.refresh(c.running)
	}
	token, err, running := c.token, c.err, c.running
	c.mu.Unlock()

	if token != nil && now.Before(token.Expiry) {
		return token, nil
	}
	if running == nil {
		return nil, err
	}
	select {
	case <-running.done:
		return running.token, running.err
	case <-ctx.Done():
		return nil, c.waitError(ctx)
	}
}

// waitError returns the error for a caller whose ctx ended before there was a token.
func (c *tokenCache) waitError(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	msg := fmt.Sprintf("%v while waiting for a login token", ctx.Err())
	if c.err != nil {
		msg += fmt.Sprintf(". The last try failed: %v", c.err)
	}
	return &tokenError{code: status.FromContextError(ctx.Err()).Code(), msg: msg}
}

// checkClock drops the token if the clock was set back, because its expiry is then wrong.
func (c *tokenCache) checkClock(now time.Time) {
	if now.Before(c.refreshed) {
		c.token = nil
	}
}

func (c *tokenCache) due(file fileVersion, now time.Time) bool {
	if file != c.fetched || now.Before(c.refreshed) {
		return true
	}
	if c.err == nil {
		return !now.Before(c.refreshAt)
	}
	if tokenErr, ok := c.err.(*tokenError); ok && tokenErr.final {
		return false
	}
	return !now.Before(c.retryAt)
}

func (c *tokenCache) refresh(r *refresh) {
	idToken, err := c.fetch(context.Background())

	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(r.done)
	c.running = nil
	now := c.now()
	c.checkClock(now)
	c.refreshed = now
	var lifetime time.Duration
	if err == nil {
		lifetime, err = tokenLifetime(idToken, now)
	}
	c.err = err
	if err != nil {
		c.retryAt = now.Add(retryPause)
		r.err = err
		return
	}
	c.token = &oauth2.Token{AccessToken: idToken, TokenType: "Bearer", Expiry: now.Add(lifetime)}
	c.refreshAt = now.Add(lifetime / 2)
	r.token = c.token
}

// tokenLifetime returns for how long a new ID token can be used. The access token that can come with it
// has a lifetime of its own.
func tokenLifetime(idToken string, now time.Time) (time.Duration, error) {
	var claims struct {
		IssuedAt float64 `json:"iat"`
		Expiry   float64 `json:"exp"`
	}
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return 0, &tokenError{code: codes.Unauthenticated, msg: "the login gave no valid ID token"}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err == nil {
		err = json.Unmarshal(payload, &claims)
	}
	if err != nil || claims.Expiry == 0 {
		return 0, &tokenError{code: codes.Unauthenticated, msg: "the login gave no valid ID token"}
	}
	// If the local clock is slow, the token would seem to live longer than it does.
	start := time.Unix(int64(claims.IssuedAt), 0)
	if start.Before(now) {
		start = now
	}
	lifetime := time.Unix(int64(claims.Expiry), 0).Sub(start)
	if lifetime <= 0 {
		// The local clock is fast. The server has its own clock and can still accept the token.
		return retryPause, nil
	}
	return lifetime, nil
}
