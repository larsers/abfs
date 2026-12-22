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
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/oidclogin"
)

const (
	testLoginService = "https://login.example.com"
	testClientID     = "abfs-client"
)

// loginService is a login service whose refresh tokens work only once.
type loginService struct {
	t *testing.T

	mu sync.Mutex
	// ahead is how far its clock is ahead of the local one.
	ahead       time.Duration
	noIssueTime bool
	subject     string
	// delay is the time that a refresh takes.
	delay time.Duration
	down  bool
	// reply replaces the answer to a refresh.
	reply func(w http.ResponseWriter)
	// change changes the answer to a refresh.
	change func(answer map[string]string)

	refreshToken string
	tokens       int
	tries        int
	refreshes    int
}

// RoundTrip implements http.RoundTripper.
func (s *loginService) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	switch r.URL.String() {
	case testLoginService + "/.well-known/openid-configuration":
		s.tries++
		if s.down {
			return nil, errors.New("no route to host")
		}
		_ = json.NewEncoder(rec).Encode(map[string]string{
			"issuer": testLoginService, "authorization_endpoint": testLoginService + "/auth",
			"token_endpoint": testLoginService + "/token", "jwks_uri": testLoginService + "/keys",
		})
	case testLoginService + "/token":
		s.refreshes++
		if s.delay != 0 {
			select {
			case <-time.After(s.delay):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if s.reply != nil {
			s.reply(rec)
			break
		}
		s.refresh(rec, r)
	default:
		s.t.Errorf("unexpected request for %s", r.URL)
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

func (s *loginService) refresh(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.t.Errorf("bad request: %v", err)
	}
	for key, want := range map[string]string{
		"grant_type": "refresh_token", "client_id": testClientID, "scope": "openid email offline_access", "refresh_token": s.refreshToken,
	} {
		if got := r.PostForm.Get(key); got != want {
			s.t.Errorf("%s is %q, not %q", key, got, want)
		}
	}
	idToken, refreshToken := s.issue(time.Now())
	answer := map[string]string{"access_token": "secret", "token_type": "Bearer", "id_token": idToken, "refresh_token": refreshToken}
	if s.change != nil {
		s.change(answer)
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// issue returns new tokens for an hour from issued on, which is a time of the local clock.
func (s *loginService) issue(issued time.Time) (idTokenText, refreshToken string) {
	s.tokens++
	s.refreshToken = fmt.Sprintf("secret-%d", s.tokens)
	claims := map[string]any{
		"iss": testLoginService, "aud": testClientID, "sub": s.subject, "exp": issued.Add(s.ahead + time.Hour).Unix(),
		// Two files of the same size within a tick of the clock would be the same version.
		"jti": strings.Repeat("x", s.tokens),
	}
	if !s.noIssueTime {
		claims["iat"] = issued.Add(s.ahead).Unix()
	}
	b, err := json.Marshal(claims)
	if err != nil {
		s.t.Errorf("failed to encode claims: %v", err)
	}
	return idToken(string(b)), s.refreshToken
}

// login returns a new login that was made some time ago.
func (s *loginService) login(age time.Duration) *oidclogin.Login {
	s.mu.Lock()
	defer s.mu.Unlock()
	received := wallClock().UTC().Add(-age)
	idToken, refreshToken := s.issue(received)
	return &oidclogin.Login{Issuer: testLoginService, ClientID: testClientID, IDToken: idToken, RefreshToken: refreshToken, Received: received}
}

func (s *loginService) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *loginService) requireRefreshes(want int) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Equal(s.t, want, s.refreshes)
}

type loginTest struct {
	*loginService
	path string
}

// testLogins runs a test with a login file and a clock that moves only while the test sleeps.
func testLogins(t *testing.T, test func(t *testing.T, s *loginTest)) {
	synctest.Test(t, func(t *testing.T) {
		service := &loginService{t: t, subject: "kim"}
		old := http.DefaultTransport
		http.DefaultTransport = service
		defer func() { http.DefaultTransport = old }()
		test(t, &loginTest{loginService: service, path: filepath.Join(t.TempDir(), "default", "login.json")})
	})
}

func (s *loginTest) save(l *oidclogin.Login) *oidclogin.Login {
	s.t.Helper()
	require.NoError(s.t, os.MkdirAll(filepath.Dir(s.path), 0700))
	require.NoError(s.t, oidclogin.Save(s.t.Context(), s.path, l))
	return l
}

func (s *loginTest) read() *oidclogin.Login {
	s.t.Helper()
	l, err := oidclogin.Read(s.path)
	require.NoError(s.t, err)
	return l
}

// process returns the token source of a new process.
func (s *loginTest) process() TokenSource {
	s.t.Helper()
	source, err := GenerateTokenSource(instance.AuthInfo{
		Type: instance.AuthTypeOIDC, OIDCIssuer: testLoginService, OIDCClientID: testClientID, LoginFile: s.path,
	})
	require.NoError(s.t, err)
	return source
}

func (s *loginTest) requireToken(source TokenSource, want string) {
	s.t.Helper()
	token, err := source.Token(s.t.Context())
	require.NoError(s.t, err)
	require.Equal(s.t, want, token.AccessToken)
	require.True(s.t, time.Now().Before(token.Expiry))
}

func TestLogin_Refresh(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		require := require.New(t)
		first := s.save(s.login(0))
		source := s.process()
		time.Sleep(29 * time.Minute)
		s.requireToken(source, first.IDToken)
		s.requireRefreshes(0)

		time.Sleep(time.Minute)
		s.requireToken(source, first.IDToken)
		synctest.Wait()
		s.requireRefreshes(1)
		second := s.read()
		require.NotEqual(first.IDToken, second.IDToken)
		require.NotEqual(first.RefreshToken, second.RefreshToken)
		require.WithinDuration(time.Now(), second.Received, 0)
		s.requireToken(source, second.IDToken)

		// A new process needs no network.
		other := s.process()
		s.requireToken(other, second.IDToken)
		token, err := other.Token(t.Context())
		require.NoError(err)
		require.Equal("kim", Subject(token))
		s.requireRefreshes(1)

		// The first call of a process waits for the refresh of an old login.
		time.Sleep(10 * time.Hour)
		token, err = s.process().Token(t.Context())
		require.NoError(err)
		require.Equal(s.read().IDToken, token.AccessToken)
		s.requireRefreshes(2)
	})
}

// Each write of one process is a change of the file for the other.
func TestLogin_TwoProcesses(t *testing.T) {
	for _, tt := range []struct {
		name        string
		ahead       time.Duration
		noIssueTime bool
	}{
		{name: "right clock"},
		{name: "no issue time", noIssueTime: true},
		{name: "slow local clock", ahead: 5 * time.Hour},
		{name: "fast local clock", ahead: -5 * time.Hour},
		{name: "local clock ahead by almost a lifetime", ahead: -59 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testLogins(t, func(t *testing.T, s *loginTest) {
				s.set(func() { s.ahead, s.noIssueTime = tt.ahead, tt.noIssueTime })
				s.save(s.login(0))
				processes := []TokenSource{s.process(), s.process()}
				for range 100 {
					for _, p := range processes {
						_, err := p.Token(t.Context())
						require.NoError(t, err)
					}
					time.Sleep(time.Minute)
				}
				// After 30, 60 and 90 minutes.
				s.requireRefreshes(3)
				for _, p := range processes {
					s.requireToken(p, s.read().IDToken)
				}
			})
		})
	}
}

func TestLogin_Outage(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		require := require.New(t)
		s.set(func() { s.down = true })
		login := s.save(s.login(30 * time.Minute))
		source := s.process()
		for range 29 * 60 {
			s.requireToken(source, login.IDToken)
			time.Sleep(time.Second)
		}
		s.requireToken(s.process(), login.IDToken)
		s.set(func() {
			// 2, 4, 8, 16 and 32 seconds, then each minute.
			require.InDelta(34, s.tries, 3)
		})
		require.Equal(login.RefreshToken, s.read().RefreshToken)

		time.Sleep(time.Minute)
		for _, p := range []TokenSource{source, s.process()} {
			_, err := p.Token(t.Context())
			requireTokenError(t, err, codes.Unavailable, false, "no route to host")
		}

		s.set(func() { s.down = false })
		time.Sleep(maxRetryPause)
		token, err := source.Token(t.Context())
		require.NoError(err)
		require.Equal(s.read().IDToken, token.AccessToken)
	})
}

// The answer to a slow refresh must not get lost, because the old refresh token does not work any more.
func TestLogin_SlowRefresh(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		require := require.New(t)
		s.set(func() { s.delay = 8 * time.Second })
		first := s.save(s.login(40 * time.Minute))
		source := s.process()
		start := time.Now()
		// A command can end after it has its token, so the answer must be saved before that.
		token, err := source.Token(t.Context())
		require.NoError(err)
		second := s.read()
		require.NotEqual(first.IDToken, second.IDToken)
		require.Equal(second.IDToken, token.AccessToken)
		require.Equal(8*time.Second, time.Since(start))
		s.requireRefreshes(1)

		time.Sleep(30 * time.Minute)
		s.requireToken(source, second.IDToken)
		time.Sleep(9 * time.Second)
		s.requireToken(source, s.read().IDToken)
		s.requireRefreshes(2)

		// The service does not answer at all.
		s.set(func() { s.delay = time.Hour })
		third := s.read()
		time.Sleep(40 * time.Minute)
		start = time.Now()
		s.requireToken(s.process(), third.IDToken)
		require.Equal(refreshTimeout, time.Since(start))
		require.Equal(third, s.read())
	})
}

// The clock goes on between two readings.
func TestLogin_ClockSetBack(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		login := s.login(-time.Minute)
		s.save(login)
		c := newLoginCache(instance.AuthInfo{OIDCIssuer: testLoginService, OIDCClientID: testClientID, LoginFile: s.path})
		readings := 0
		c.now = func() time.Time {
			readings++
			return wallClock().Add(time.Duration(readings) * time.Nanosecond)
		}
		_, err := c.fetch(t.Context())
		require.NoError(t, err)
		s.requireRefreshes(1)
		require.NotEqual(t, login.IDToken, s.read().IDToken)
	})
}

// holdLock keeps the lock on the login file like a process that does not get on.
func (s *loginTest) holdLock(d time.Duration) {
	go func() {
		_, err := oidclogin.Update(context.Background(), s.path, func(*oidclogin.Login) (*oidclogin.Login, error) {
			time.Sleep(d)
			return nil, nil
		})
		if err != nil {
			s.t.Errorf("failed to hold the lock: %v", err)
		}
	}()
	synctest.Wait()
}

func TestLogin_LockIsTaken(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		login := s.save(s.login(40 * time.Minute))
		s.holdLock(8 * time.Second)
		start := time.Now()
		source := s.process()
		s.requireToken(source, login.IDToken)
		require.Equal(t, storedTokenWait, time.Since(start))
		s.requireRefreshes(0)

		// The next call refreshes in the background.
		time.Sleep(5 * time.Second)
		s.requireToken(source, login.IDToken)
		synctest.Wait()
		s.requireRefreshes(1)
		require.NotEqual(t, login.IDToken, s.read().IDToken)
		s.requireToken(source, s.read().IDToken)
	})
	testLogins(t, func(t *testing.T, s *loginTest) {
		s.save(s.login(2 * time.Hour))
		s.holdLock(30 * time.Second)
		start := time.Now()
		_, err := s.process().Token(t.Context())
		requireTokenError(t, err, codes.Unavailable, false, "another process")
		require.Equal(t, refreshTimeout, time.Since(start))
		time.Sleep(30 * time.Second)
		s.requireRefreshes(0)
	})
}

func oauthError(httpStatus int, code string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(httpStatus)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": "secret"})
	}
}

func TestLogin_Ends(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reply  func(http.ResponseWriter)
		change func(map[string]string)
		msg    string
	}{
		{name: "ended", reply: oauthError(400, "invalid_grant"), msg: `Your login has ended. Run "abfs login".`},
		{name: "needs the user", reply: oauthError(400, "interaction_required"), msg: "interaction_required"},
		{name: "client was removed", reply: oauthError(401, "invalid_client"), msg: "invalid_client"},
		{name: "no ID token", change: func(a map[string]string) { delete(a, "id_token") }, msg: "no new ID token"},
		{name: "bad ID token", change: func(a map[string]string) { a["id_token"] = "secret" }, msg: "no valid ID token"},
		{name: "other user", change: func(a map[string]string) { a["id_token"] = idToken(`{"sub":"sam","iat":1,"exp":2}`) }, msg: "another user"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testLogins(t, func(t *testing.T, s *loginTest) {
				require := require.New(t)
				s.set(func() { s.reply, s.change = tt.reply, tt.change })
				login := s.save(s.login(40 * time.Minute))
				source, other := s.process(), s.process()
				s.requireToken(source, login.IDToken)
				s.requireToken(other, login.IDToken)
				got := s.read()
				require.Empty(got.RefreshToken)
				require.Equal(login.IDToken, got.IDToken)

				time.Sleep(19 * time.Minute)
				s.requireToken(source, login.IDToken)
				s.requireToken(s.process(), login.IDToken)
				time.Sleep(time.Minute)
				_, err := source.Token(t.Context())
				requireTokenError(t, err, codes.Unauthenticated, true, tt.msg, `Run "abfs login".`)
				for _, p := range []TokenSource{other, s.process()} {
					_, err := p.Token(t.Context())
					requireTokenError(t, err, codes.Unauthenticated, true, `Your login has ended. Run "abfs login".`)
				}
				s.requireRefreshes(1)

				// A new login works at once.
				login = s.save(s.login(0))
				s.requireToken(source, login.IDToken)
				s.requireToken(other, login.IDToken)
				s.requireRefreshes(1)
			})
		})
	}
}

func TestLogin_TemporaryAnswers(t *testing.T) {
	page := func(httpStatus int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.WriteHeader(httpStatus)
			_, _ = w.Write([]byte("<html>secret</html>"))
		}
	}
	for _, tt := range []struct {
		name  string
		reply func(http.ResponseWriter)
		code  codes.Code
	}{
		{name: "server error", reply: page(503), code: codes.Unavailable},
		{name: "OAuth error with a server status", reply: oauthError(503, "invalid_grant"), code: codes.Unavailable},
		{name: "OAuth server error", reply: oauthError(400, "server_error"), code: codes.Unavailable},
		{name: "OAuth temporary error", reply: oauthError(400, "temporarily_unavailable"), code: codes.Unavailable},
		{name: "too many requests", reply: oauthError(429, "slow_down"), code: codes.Unavailable},
		{name: "login page of a network", reply: page(200), code: codes.Unavailable},
		{name: "empty answer", reply: func(w http.ResponseWriter) { _, _ = w.Write([]byte("{}")) }, code: codes.Unavailable},
		{name: "redirect", reply: func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://other.example.com/")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}, code: codes.Unavailable},
		{name: "refused by a proxy", reply: page(403), code: codes.Unauthenticated},
		{name: "refused by a firewall that answers with JSON", reply: oauthError(403, "Forbidden"), code: codes.Unauthenticated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testLogins(t, func(t *testing.T, s *loginTest) {
				s.set(func() { s.reply = tt.reply })
				login := s.save(s.login(2 * time.Hour))
				source := s.process()
				_, err := source.Token(t.Context())
				requireTokenError(t, err, tt.code, false)
				require.Equal(t, login, s.read())

				s.set(func() { s.reply = nil })
				time.Sleep(retryPause)
				_, err = source.Token(t.Context())
				require.NoError(t, err)
			})
		})
	}
}

func TestLogin_KeepsRefreshToken(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		s.set(func() { s.change = func(a map[string]string) { delete(a, "refresh_token") } })
		login := s.save(s.login(2 * time.Hour))
		_, err := s.process().Token(t.Context())
		require.NoError(t, err)
		require.Equal(t, login.RefreshToken, s.read().RefreshToken)
	})
}

func TestLogin_WithoutRefreshToken(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		login := s.login(0)
		login.RefreshToken = ""
		s.save(login)
		source := s.process()
		for range 6 {
			s.requireToken(source, login.IDToken)
			time.Sleep(10 * time.Minute)
		}
		_, err := source.Token(t.Context())
		requireTokenError(t, err, codes.Unauthenticated, true, "Your login has ended.")
		s.requireRefreshes(0)
	})
}

func TestLogin_LogoutDuringRefresh(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		require := require.New(t)
		s.set(func() { s.delay = 3 * time.Second })
		login := s.save(s.login(0))
		source := s.process()
		s.requireToken(source, login.IDToken)
		time.Sleep(30 * time.Minute)
		s.requireToken(source, login.IDToken)
		synctest.Wait()
		require.NoError(oidclogin.Remove(t.Context(), s.path))
		s.requireRefreshes(1)

		_, err := source.Token(t.Context())
		requireTokenError(t, err, codes.Unauthenticated, true, `You are not logged in. Run "abfs login".`)
		_, err = oidclogin.Read(s.path)
		require.ErrorIs(err, fs.ErrNotExist)
	})
}

func TestLogin_NewLoginDuringRefresh(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		s.set(func() { s.delay = 3 * time.Second })
		login := s.save(s.login(0))
		source := s.process()
		s.requireToken(source, login.IDToken)
		time.Sleep(30 * time.Minute)
		s.requireToken(source, login.IDToken)
		synctest.Wait()

		// This waits for the refresh, and replaces its result.
		now := wallClock().UTC()
		login = s.save(&oidclogin.Login{
			Issuer: testLoginService, ClientID: testClientID, RefreshToken: "secret of sam", Received: now,
			IDToken: idToken(fmt.Sprintf(`{"sub":"sam","iat":%d,"exp":%d}`, now.Unix(), now.Unix()+3600)),
		})
		s.requireRefreshes(1)
		token, err := source.Token(t.Context())
		require.NoError(t, err)
		require.Equal(t, login.IDToken, token.AccessToken)
		require.Equal(t, "sam", Subject(token))
		require.Equal(t, login.RefreshToken, s.read().RefreshToken)
	})
}

func TestLogin_NoLogin(t *testing.T) {
	testLogins(t, func(t *testing.T, s *loginTest) {
		source := s.process()
		_, err := source.Token(t.Context())
		requireTokenError(t, err, codes.Unauthenticated, true, `You are not logged in. Run "abfs login".`)

		for _, change := range []func(l *oidclogin.Login){
			func(l *oidclogin.Login) { l.Issuer = "https://other.example.com" },
			func(l *oidclogin.Login) { l.ClientID = "other" },
		} {
			login := s.login(0)
			change(login)
			s.save(login)
			_, err = source.Token(t.Context())
			requireTokenError(t, err, codes.Unauthenticated, true, "another login service")
		}

		s.path = filepath.Join(filepath.Dir(filepath.Dir(s.path)), "ci", "login.json")
		_, err = s.process().Token(t.Context())
		requireTokenError(t, err, codes.Unauthenticated, true, `Run "abfs --instance ci login".`)
		s.requireRefreshes(0)
	})
}

func TestLogin_MissingSetting(t *testing.T) {
	_, err := GenerateTokenSource(instance.AuthInfo{Type: instance.AuthTypeOIDC, OIDCClientID: testClientID})
	require.ErrorContains(t, err, "--oidc-issuer")
	_, err = GenerateTokenSource(instance.AuthInfo{Type: instance.AuthTypeOIDC, OIDCIssuer: testLoginService})
	require.ErrorContains(t, err, "--oidc-client-id")
}

func TestStoredToken(t *testing.T) {
	received := time.Unix(1_800_000_000, 0)
	hour := idTokenFor(received, time.Hour)
	for _, tt := range []struct {
		name  string
		token string
		now   time.Duration
		// expiry and refresh are from received on.
		expiry  time.Duration
		refresh time.Duration
	}{
		{name: "new", token: hour, expiry: time.Hour, refresh: 30 * time.Minute},
		{name: "old", token: hour, now: 59 * time.Minute, expiry: time.Hour, refresh: 30 * time.Minute},
		{name: "ended", token: hour, now: time.Hour},
		{name: "clock corrected by a second", token: hour, now: -time.Second, expiry: time.Hour, refresh: -time.Second},
		{name: "clock set back", token: hour, now: -2 * time.Hour},
		{name: "fast clock was corrected", token: idTokenFor(received.Add(-3*time.Hour), time.Hour), now: -3*time.Hour + 10*time.Minute,
			expiry: -2 * time.Hour, refresh: -3*time.Hour + 10*time.Minute},
		{name: "slow clock", token: idTokenFor(received.Add(3*time.Hour), time.Hour), expiry: time.Hour, refresh: 30 * time.Minute},
		{name: "fast clock", token: idTokenFor(received.Add(-3*time.Hour), time.Hour), expiry: time.Hour, refresh: 30 * time.Minute},
		{name: "issue time some minutes ago", token: idTokenFor(received.Add(-5*time.Minute), 65*time.Minute), expiry: time.Hour, refresh: 30 * time.Minute},
		{name: "no issue time, fast clock", token: idToken(`{"exp":1}`), expiry: minLifetime, refresh: minLifetime / 2},
		{name: "no issue time, slow clock", token: idToken(`{"exp":1900000000}`), expiry: maxLifetime, refresh: maxLifetime / 2},
		{name: "not a token", token: "secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := storedToken(&oidclogin.Login{IDToken: tt.token, Received: received}, received.Add(tt.now))
			if tt.expiry == 0 {
				require.Nil(t, got.token)
				require.Zero(t, got.refreshAt)
				return
			}
			require.NotNil(t, got.token)
			require.Equal(t, tt.token, got.token.AccessToken)
			require.Equal(t, tt.expiry, got.token.Expiry.Sub(received))
			require.Equal(t, tt.refresh, got.refreshAt.Sub(received))
		})
	}
}
