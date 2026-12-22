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
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// refreshTimeout is for the requests of a refresh, and for callers that can go on with the old token.
	refreshTimeout = 10 * time.Second
	// retryPause is the wait after a failed refresh.
	retryPause = 2 * time.Second

	subjectClaim = "sub"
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

// IsFinal reports whether an error of a TokenSource says that only a new login, or another credentials file,
// can help.
func IsFinal(err error) bool {
	var tokenErr *tokenError
	return errors.As(err, &tokenErr) && tokenErr.final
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
	return versionOf(path, fi)
}

func versionOf(path string, fi fs.FileInfo) fileVersion {
	return fileVersion{path: path, modTime: fi.ModTime().UnixNano(), size: fi.Size()}
}

// fetchedToken is the result of a fetch.
type fetchedToken struct {
	// token is nil if there is none that can be used now. With an error, it is an older one.
	token     *oauth2.Token
	refreshAt time.Time
	// file is the credentials file that the fetch wrote, if it did. That is no new login for the cache.
	file fileVersion
	// pause is the wait after an error, if that is longer than retryPause.
	pause time.Duration
}

// tokenCache keeps the last ID token of a login. It refreshes the token in the background from half of
// its lifetime on, and uses the old token until that ends. When the credentials file changed, callers wait
// for the new token, because it can be for another user.
type tokenCache struct {
	// fetch gets a new ID token and limits its own time. Its errors are of type *tokenError.
	fetch func(ctx context.Context) (fetchedToken, error)
	// file returns the path of the credentials file.
	file func() string
	now  func() time.Time

	mu    sync.Mutex
	token *oauth2.Token
	// tokenFile is the version of the credentials file that gave the token.
	tokenFile fileVersion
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
	file fileVersion
	// newFile is set if the credentials file changed since the refresh before this one.
	newFile bool
	// patience ends with the refresh, or earlier if the refresh is slow.
	patience context.Context
	cancel   context.CancelFunc
	// done is closed when token and err are set.
	done  chan struct{}
	token *oauth2.Token
	err   error
}

func newTokenCache(file func() string, fetch func(ctx context.Context) (string, error)) *tokenCache {
	c := &tokenCache{file: file, now: wallClock}
	c.fetch = func(ctx context.Context) (fetchedToken, error) {
		idToken, err := fetch(ctx)
		if err != nil {
			return fetchedToken{}, err
		}
		now := c.now()
		lifetime, subject, err := readIDToken(idToken, now)
		if err != nil {
			return fetchedToken{}, err
		}
		return fetchedToken{token: newToken(idToken, subject, now.Add(lifetime)), refreshAt: now.Add(lifetime / 2)}, nil
	}
	return c
}

// wallClock has no monotonic clock, because that stands still while a laptop sleeps.
func wallClock() time.Time {
	return time.Now().Round(0)
}

func newToken(idToken, subject string, expiry time.Time) *oauth2.Token {
	token := &oauth2.Token{AccessToken: idToken, TokenType: "Bearer", Expiry: expiry}
	return token.WithExtra(map[string]any{subjectClaim: subject})
}

// Token implements TokenSource.
func (c *tokenCache) Token(ctx context.Context) (*oauth2.Token, error) {
	for second := false; ; second = true {
		file := statFile(c.file())

		c.mu.Lock()
		now := c.now()
		c.checkClock(now)
		if c.running == nil && c.due(file, now) {
			c.start(file)
		}
		token, err, running := c.token, c.err, c.running
		c.mu.Unlock()

		if token != nil && !now.Before(token.Expiry) {
			token = nil
		}
		if running == nil {
			if token != nil {
				return token, nil
			}
			return nil, err
		}
		if token != nil && !running.newFile && running.file == file {
			return token, nil
		}

		var finished <-chan struct{} = running.done
		if token != nil {
			finished = running.patience.Done()
		}
		select {
		case <-finished:
		case <-ctx.Done():
			return nil, c.waitError(ctx)
		}
		// A refresh that was running before this call can have read an older file. The second one has not.
		if running.file == file || second {
			return running.result(token)
		}
	}
}

// result returns the new token, or old if there is none and a new try can help.
func (r *refresh) result(old *oauth2.Token) (*oauth2.Token, error) {
	select {
	case <-r.done:
		if r.token != nil {
			return r.token, nil
		}
		if old == nil || IsFinal(r.err) {
			return nil, r.err
		}
	default:
	}
	return old, nil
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
	return !IsFinal(c.err) && !now.Before(c.retryAt)
}

func (c *tokenCache) start(file fileVersion) {
	r := &refresh{file: file, newFile: file != c.fetched, done: make(chan struct{})}
	r.patience, r.cancel = context.WithTimeout(context.Background(), refreshTimeout)
	if r.newFile {
		// It is about the old file.
		c.err = nil
	}
	c.fetched = file
	c.running = r
	go c.refresh(r)
}

func (c *tokenCache) refresh(r *refresh) {
	defer r.cancel()
	got, err := c.fetch(context.Background())

	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(r.done)
	c.running = nil
	now := c.now()
	c.checkClock(now)
	c.refreshed = now
	file := r.file
	if got.file != (fileVersion{}) {
		file = got.file
		c.fetched = file
	}
	if got.token != nil {
		c.token = got.token
		c.tokenFile = file
		c.refreshAt = got.refreshAt
		r.token = got.token
	}
	c.err = err
	if err != nil {
		c.retryAt = now.Add(max(retryPause, got.pause))
		r.err = err
		if IsFinal(err) {
			c.loginEnded(file, now)
		}
	}
}

// loginEnded is called once for each login that has ended, because only a new file starts another refresh.
func (c *tokenCache) loginEnded(file fileVersion, now time.Time) {
	if c.token == nil || !now.Before(c.token.Expiry) {
		return
	}
	if c.tokenFile != file {
		// The token is from a login that was replaced or removed.
		c.token = nil
		return
	}
	log.Printf("WARNING: the login for the ABFS server works only until %s: %v", c.token.Expiry.Format(time.TimeOnly), c.err)
}

// Subject returns the sub claim of a token from a TokenSource, which tells one user from another.
func Subject(token *oauth2.Token) string {
	subject, _ := token.Extra(subjectClaim).(string)
	return subject
}

type idTokenClaims struct {
	Subject  string  `json:"sub"`
	IssuedAt float64 `json:"iat"`
	Expiry   float64 `json:"exp"`
}

func parseIDToken(idToken string) (idTokenClaims, error) {
	var claims idTokenClaims
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return claims, &tokenError{code: codes.Unauthenticated, msg: "the login gave no valid ID token"}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err == nil {
		err = json.Unmarshal(payload, &claims)
	}
	if err != nil || claims.Expiry == 0 {
		return claims, &tokenError{code: codes.Unauthenticated, msg: "the login gave no valid ID token"}
	}
	return claims, nil
}

// readIDToken returns for how long a new ID token can be used, and its subject. The access token that can
// come with it has a lifetime of its own.
func readIDToken(idToken string, now time.Time) (lifetime time.Duration, subject string, err error) {
	claims, err := parseIDToken(idToken)
	if err != nil {
		return 0, "", err
	}
	// If the local clock is slow, the token would seem to live longer than it does.
	start := time.Unix(int64(claims.IssuedAt), 0)
	if start.Before(now) {
		start = now
	}
	lifetime = time.Unix(int64(claims.Expiry), 0).Sub(start)
	if lifetime <= 0 {
		// The local clock is fast. The server has its own clock and can still accept the token.
		return retryPause, claims.Subject, nil
	}
	return lifetime, claims.Subject, nil
}
