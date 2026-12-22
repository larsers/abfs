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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/oidclogin"
)

const (
	// storedTokenWait is how long callers wait for a refresh to start while a stored token is still valid.
	storedTokenWait = 5 * time.Second
	maxRetryPause   = time.Minute
	// refreshScopes are the scopes of "abfs login". Some services give an ID token only if asked for openid.
	refreshScopes = "openid email offline_access"
	maxAnswerSize = 1 << 20

	// minLifetime and maxLifetime are for ID tokens without an issue time.
	minLifetime = 5 * time.Minute
	maxLifetime = time.Hour
)

// loginFetcher gets ID tokens for the login that "abfs login" stored. Several processes share the login
// file, and a refresh token often works only once, so only the process with the lock on the file uses it.
type loginFetcher struct {
	file     string
	issuer   string
	clientID string
	now      func() time.Time

	// failures counts the failed refreshes since the last good token.
	failures int
}

type loginRefresh struct {
	// login is the content of the file after the refresh. It is nil if there is none or it could not be read.
	login *oidclogin.Login
	// file is the version that the refresh wrote, if it did.
	file fileVersion
	err  error
}

func newLoginCache(authInfo instance.AuthInfo) *tokenCache {
	c := &tokenCache{file: func() string { return authInfo.LoginFile }, now: wallClock}
	f := &loginFetcher{
		file:     authInfo.LoginFile,
		issuer:   authInfo.OIDCIssuer,
		clientID: authInfo.OIDCClientID,
		now:      func() time.Time { return c.now() },
	}
	c.fetch = f.fetch
	return c
}

// fetch returns the stored token while that is fresh, and refreshes it otherwise. The cache runs one fetch
// at a time.
func (f *loginFetcher) fetch(context.Context) (fetchedToken, error) {
	login, err := oidclogin.Read(f.file)
	if err != nil {
		return fetchedToken{}, f.fileError(err)
	}
	if err := f.checkService(login); err != nil {
		return fetchedToken{}, err
	}
	now := f.now()
	got := storedToken(login, now)
	if now.Before(got.refreshAt) {
		f.failures = 0
		return got, nil
	}
	if login.RefreshToken == "" {
		return got, f.loginError("Your login has ended.")
	}

	wait := refreshTimeout
	if got.token != nil {
		wait = storedTokenWait
	}
	r := f.refresh(wait)
	err = r.err
	if r.login != nil {
		got = storedToken(r.login, f.now())
	} else if IsFinal(err) {
		got = fetchedToken{}
	}
	got.file = r.file
	if err == nil && got.token == nil {
		err = newTokenError(true, "the new ID token has ended already")
	}
	if err == nil {
		f.failures = 0
		return got, nil
	}
	got.pause = min(retryPause<<min(f.failures, 10), maxRetryPause)
	f.failures++
	return got, err
}

// refresh asks the login service for a new ID token, unless another process has just done it. It gives up
// after wait, but not once the refresh token is sent: if nobody saves the answer, the login can be lost.
func (f *loginFetcher) refresh(wait time.Duration) loginRefresh {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var r loginRefresh
	info, err := oidclogin.Update(ctx, f.file, func(login *oidclogin.Login) (*oidclogin.Login, error) {
		if r.err = f.checkService(login); r.err != nil {
			return nil, nil
		}
		r.login = login
		// With two readings of the clock, a login from the future would always look fresh.
		now := f.now()
		if now.Before(storedToken(login, now).refreshAt) {
			return nil, nil
		}
		if login.RefreshToken == "" {
			r.err = f.loginError("Your login has ended.")
			return nil, nil
		}
		service, err := oidclogin.Discover(ctx, f.issuer)
		if err != nil {
			r.err = newTokenError(true, fmt.Sprintf("failed to refresh the login: %v", err))
			return nil, nil
		}
		changed := *login
		var idToken, refreshToken string
		idToken, refreshToken, r.err = f.request(service, login)
		switch {
		case r.err == nil:
			changed.IDToken = idToken
			changed.Received = f.now()
			if refreshToken != "" {
				changed.RefreshToken = refreshToken
			}
		case IsFinal(r.err):
			// So no other process asks again. The ID token stays until it ends.
			changed.RefreshToken = ""
		default:
			return nil, nil
		}
		r.login = &changed
		return &changed, nil
	})
	if info != nil {
		r.file = versionOf(f.file, info)
	}
	if err != nil && r.err == nil {
		r.err = f.fileError(err)
	}
	return r
}

// request uses the refresh token. The oauth2 package can't do it, because it sends no scopes.
func (f *loginFetcher) request(service *oidclogin.Service, login *oidclogin.Login) (idToken, refreshToken string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {login.RefreshToken},
		"client_id":     {f.clientID},
		"scope":         {refreshScopes},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, service.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", newTokenError(true, fmt.Sprintf("failed to refresh the login: %v", err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := oidclogin.HTTPClient().Do(req)
	if err != nil {
		return "", "", newTokenError(true, fmt.Sprintf("failed to refresh the login: %v", err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerSize))
	if err != nil {
		return "", "", newTokenError(true, fmt.Sprintf("failed to refresh the login: %v", err))
	}

	var answer struct {
		Error        string `json:"error"`
		AccessToken  string `json:"access_token"`
		IDToken      string `json:"id_token"`
		RefreshToken string `json:"refresh_token"`
	}
	isJSON := json.Unmarshal(body, &answer) == nil
	// Only these two are the status of an OAuth error. Another one can come from a proxy or a firewall.
	isRefusal := resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized
	if isJSON && answer.Error != "" && (isRefusal || isTemporary(resp.StatusCode)) {
		if isTemporary(resp.StatusCode) || answer.Error == "temporarily_unavailable" || answer.Error == "server_error" {
			return "", "", newTokenError(true, fmt.Sprintf("the login service can't refresh the login now: %s", answer.Error))
		}
		if answer.Error == "invalid_grant" {
			return "", "", f.loginError("Your login has ended.")
		}
		return "", "", f.loginError(fmt.Sprintf("Your login has ended, because the login service answered %q.", answer.Error))
	}
	if resp.StatusCode != http.StatusOK || !isJSON || answer.AccessToken == "" && answer.IDToken == "" {
		// This is not from the login service itself, for example the login page of a network.
		temporary := isTemporary(resp.StatusCode) || resp.StatusCode < http.StatusBadRequest
		return "", "", newTokenError(temporary, fmt.Sprintf("the login service gave no valid answer: %s", resp.Status))
	}
	if answer.IDToken == "" {
		return "", "", f.loginError("The login service gives no new ID token, so your login ends.")
	}
	// The answer comes straight from the service, so its signature says nothing more. The server checks it.
	claims, err := parseIDToken(answer.IDToken)
	if err != nil {
		return "", "", f.loginError("The login service gave no valid ID token, so your login ends.")
	}
	if old, err := parseIDToken(login.IDToken); err != nil || old.Subject != claims.Subject {
		return "", "", f.loginError("The login service gave a token for another user, so your login ends.")
	}
	return answer.IDToken, answer.RefreshToken, nil
}

func (f *loginFetcher) checkService(login *oidclogin.Login) error {
	if login.Issuer != f.issuer || login.ClientID != f.clientID {
		return f.loginError("Your login is for another login service than the one in the config.")
	}
	return nil
}

// loginError returns an error that a new login fixes.
func (f *loginFetcher) loginError(problem string) error {
	command := "abfs login"
	if name := filepath.Base(filepath.Dir(f.file)); name != instance.DefaultInstanceName {
		command = fmt.Sprintf("abfs --instance %s login", name)
	}
	return &tokenError{code: codes.Unauthenticated, msg: fmt.Sprintf("%s Run %q.", problem, command), final: true}
}

func (f *loginFetcher) fileError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return f.loginError("You are not logged in.")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newTokenError(true, "another process is refreshing the login")
	}
	return newTokenError(false, fmt.Sprintf("failed to read or refresh the login: %v", err))
}

// storedToken returns the ID token of the login, or none if it has ended. The local clock can be wrong by
// hours, so the age of the token counts and not its expiry.
func storedToken(login *oidclogin.Login, now time.Time) fetchedToken {
	claims, err := parseIDToken(login.IDToken)
	if err != nil {
		return fetchedToken{}
	}
	lifetime := localLifetime(claims, login.Received)
	expiry, refreshAt := login.Received.Add(lifetime), login.Received.Add(lifetime/2)
	if now.Before(login.Received) {
		// The clock was set back, so the age is not known. The expiry is right if the clock is right now.
		expiry, refreshAt = time.Unix(int64(claims.Expiry), 0), now
		if expiry.Sub(now) > lifetime+time.Minute {
			return fetchedToken{}
		}
	}
	if !now.Before(expiry) {
		return fetchedToken{}
	}
	return fetchedToken{token: newToken(login.IDToken, claims.Subject, expiry), refreshAt: refreshAt}
}

// localLifetime returns how long the token lives from received on, which is a time of the local clock.
func localLifetime(claims idTokenClaims, received time.Time) time.Duration {
	expiry := time.Unix(int64(claims.Expiry), 0)
	left := expiry.Sub(received)
	full := expiry.Sub(time.Unix(int64(claims.IssuedAt), 0))
	if claims.IssuedAt == 0 || full <= 0 {
		return min(max(left, minLifetime), maxLifetime)
	}
	if left < full/2 || left > full {
		// The token was new, so the clock is wrong.
		return full
	}
	return left
}
