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

package authn

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/google/abfs/shared/remote"
)

// The tests that depend on time run in a synctest bubble, where time.Sleep returns at once.

const testAudience = "https://abfs.example"

var testUser = remote.User{Email: "user@example.com", Subject: "1234", Issuer: googleIssuer}

type signingKey struct {
	id   string
	priv *rsa.PrivateKey
}

var key1, key2 = newSigningKey("key1"), newSigningKey("key2")

func newSigningKey(id string) signingKey {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return signingKey{id: id, priv: priv}
}

type claims map[string]any

var tokenCount atomic.Int64

// newToken returns a valid token with some claims changed, or removed if the new value is nil. No
// two tokens are the same, so the cache has no result for a new one.
func newToken(t *testing.T, key signingKey, changes claims) string {
	t.Helper()
	all := claims{
		"iss":            googleIssuer,
		"aud":            testAudience,
		"sub":            testUser.Subject,
		"email":          testUser.Email,
		"email_verified": true,
		"iat":            time.Now().Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
		"jti":            tokenCount.Add(1),
	}
	for name, value := range changes {
		if value == nil {
			delete(all, name)
		} else {
			all[name] = value
		}
	}
	payload, err := json.Marshal(all)
	require.NoError(t, err)
	return oidctest.SignIDToken(key.priv, key.id, "RS256", string(payload))
}

// fakeProvider answers requests for the signing keys of Google.
type fakeProvider struct {
	keys    []signingKey
	fetches int
	// answer replaces the answer with the keys.
	answer func(*http.Request) (*http.Response, error)
}

func (p *fakeProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.fetches++
	if req.URL.String() != "https://www.googleapis.com/oauth2/v3/certs" {
		return nil, fmt.Errorf("unexpected request to %s", req.URL)
	}
	if p.answer != nil {
		return p.answer(req)
	}
	return p.serveKeys(), nil
}

func (p *fakeProvider) serveKeys() *http.Response {
	var s oidctest.Server
	for _, key := range p.keys {
		s.PublicKeys = append(s.PublicKeys, oidctest.PublicKey{PublicKey: key.priv.Public(), KeyID: key.id, Algorithm: "RS256"})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/keys", nil))
	return rec.Result()
}

func answerWith(code int, body string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func outage(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func withToken(token string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token))
}

func requireAccepted(t *testing.T, a *authenticator, token string) {
	t.Helper()
	ctx, err := a.authenticate(withToken(token))
	require.NoError(t, err)
	user, ok := remote.UserFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, testUser, user)
}

func requireRefused(t *testing.T, a *authenticator, token string, code codes.Code, message string) {
	t.Helper()
	_, err := a.authenticate(withToken(token))
	require.Equal(t, code, status.Code(err), "error: %v", err)
	require.ErrorContains(t, err, message)
}

func TestClaims(t *testing.T) {
	const other = "https://other.example"
	listed := []string{"client-id.example", testAudience}
	for _, tc := range []struct {
		name      string
		audiences []string
		key       signingKey
		// changes is a function because the time is different in a synctest bubble.
		changes func(now int64) claims
		wantErr string
	}{
		{name: "valid"},
		{name: "other audience", changes: func(int64) claims { return claims{"aud": other} }, wantErr: other},
		{name: "part of an audience", changes: func(int64) claims { return claims{"aud": testAudience + ".other"} }, wantErr: "audience"},
		{name: "no audience", changes: func(int64) claims { return claims{"aud": nil} }, wantErr: "audience"},
		{name: "list with the audience", changes: func(int64) claims { return claims{"aud": []string{other, testAudience}} }},
		{name: "list without the audience", changes: func(int64) claims { return claims{"aud": []string{other}} }, wantErr: other},
		{name: "any audience", audiences: []string{"*"}, changes: func(int64) claims { return claims{"aud": other} }},
		{name: "asterisk in the token", changes: func(int64) claims { return claims{"aud": "*"} }, wantErr: "audience"},
		{name: "issuer without scheme", changes: func(int64) claims { return claims{"iss": "accounts.google.com"} }},
		{name: "other issuer", changes: func(int64) claims { return claims{"iss": other} }, wantErr: "does not accept the issuer"},
		{name: "expired within the skew", changes: func(now int64) claims { return claims{"exp": now - 60} }},
		{name: "expired", changes: func(now int64) claims { return claims{"exp": now - 61} }, wantErr: "expired"},
		{name: "no expiry", changes: func(int64) claims { return claims{"exp": nil} }, wantErr: "expired"},
		{name: "issued ahead within the skew", changes: func(now int64) claims { return claims{"iat": now + 60} }},
		{name: "issued ahead", changes: func(now int64) claims { return claims{"iat": now + 61} }, wantErr: "check the server clock"},
		{name: "no issue time", changes: func(int64) claims { return claims{"iat": nil} }, wantErr: "missing iat claim"},
		{name: "no email", changes: func(int64) claims { return claims{"email": nil} }, wantErr: "missing email claim in token"},
		{name: "email is not verified", changes: func(int64) claims { return claims{"email_verified": false} }, wantErr: `email "user@example.com" is not verified`},
		{name: "verified is missing", changes: func(int64) claims { return claims{"email_verified": nil} }, wantErr: "is not verified"},
		{name: "verified is a string", changes: func(int64) claims { return claims{"email_verified": "true"} }, wantErr: "is not verified"},
		{name: "signed with another key", key: signingKey{id: key1.id, priv: key2.priv}, wantErr: "failed to verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				captureLog(t)
				audiences, key := listed, key1
				if tc.audiences != nil {
					audiences = tc.audiences
				}
				if tc.key.priv != nil {
					key = tc.key
				}
				var changes claims
				if tc.changes != nil {
					changes = tc.changes(time.Now().Unix())
				}
				a := newAuthenticator(audiences, &fakeProvider{keys: []signingKey{key1}})
				token := newToken(t, key, changes)
				if tc.wantErr == "" {
					requireAccepted(t, a, token)
				} else {
					requireRefused(t, a, token, codes.Unauthenticated, tc.wantErr)
				}
			})
		})
	}
}

func TestHostedDomain(t *testing.T) {
	a := newAuthenticator([]string{testAudience}, &fakeProvider{keys: []signingKey{key1}})
	for _, tc := range []struct {
		name string
		hd   any
		want string
	}{
		{"none", nil, ""},
		{"set", "example.com", "example.com"},
		{"not a string", []string{"example.com"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := newToken(t, key1, claims{"hd": tc.hd})
			// The second result is from the cache.
			for range 2 {
				ctx, err := a.authenticate(withToken(token))
				require.NoError(t, err)
				user, _ := remote.UserFromContext(ctx)
				require.Equal(t, tc.want, user.HostedDomain)
			}
		})
	}
}

func TestMalformedTokens(t *testing.T) {
	encode := base64.RawURLEncoding.EncodeToString
	provider := &fakeProvider{keys: []signingKey{key1}}
	a := newAuthenticator([]string{testAudience}, provider)
	valid := strings.Split(newToken(t, key1, nil), ".")
	for name, token := range map[string]string{
		"garbage":               "garbage",
		"two parts":             valid[0] + "." + valid[1],
		"four parts":            strings.Join(valid, ".") + ".",
		"not base64":            "?.?.?",
		"null payload":          "e30.bnVsbA.",
		"null header":           encode([]byte("null")) + "." + valid[1] + "." + valid[2],
		"no signature":          valid[0] + "." + valid[1] + ".",
		"algorithm none":        encode([]byte(`{"alg":"none"}`)) + "." + valid[1] + ".",
		"short ES256 signature": encode([]byte(`{"alg":"ES256","kid":"key1"}`)) + "." + valid[1] + "." + encode([]byte("short")),
		// These have a valid signature.
		"signed null":  oidctest.SignIDToken(key1.priv, key1.id, "RS256", "null"),
		"signed list":  oidctest.SignIDToken(key1.priv, key1.id, "RS256", "[]"),
		"signed empty": oidctest.SignIDToken(key1.priv, key1.id, "RS256", ""),
	} {
		t.Run(name, func(t *testing.T) {
			requireRefused(t, a, token, codes.Unauthenticated, "invalid token: ")
		})
	}
	requireAccepted(t, a, strings.Join(valid, "."))
}

func TestTokenSize(t *testing.T) {
	a := newAuthenticator([]string{testAudience}, &fakeProvider{keys: []signingKey{key1}})
	requireAccepted(t, a, newToken(t, key1, claims{"x": strings.Repeat("x", maxTokenSize/2)}))
	requireRefused(t, a, newToken(t, key1, claims{"x": strings.Repeat("x", maxTokenSize)}), codes.Unauthenticated, "larger than")
	require.Equal(t, 1, a.cache.Len(), "cached the result for a token that is too large")
}

func TestLongReasonIsCut(t *testing.T) {
	captureLog(t)
	a := newAuthenticator([]string{testAudience}, &fakeProvider{keys: []signingKey{key1}})
	// Quoting makes four bytes of each of these.
	token := newToken(t, key1, claims{"iss": strings.Repeat("\x7f", maxTokenSize/2)})
	// The second result is from the cache.
	for range 2 {
		_, err := a.authenticate(withToken(token))
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.ErrorContains(t, err, "the server does not accept the issuer")
		require.Len(t, status.Convert(err).Message(), maxReasonSize+len("..."))
	}
	require.Len(t, status.Convert(a.cache.Get(cacheKey(token)).Value().err).Message(), maxReasonSize+len("..."))
}

func TestShortenReason(t *testing.T) {
	require := require.New(t)
	require.NoError(shortenReason(nil))
	short := status.Error(codes.Unauthenticated, strings.Repeat("x", maxReasonSize))
	require.Equal(short, shortenReason(short))

	long, err := status.New(codes.Unauthenticated, "x"+strings.Repeat("\u00e9", maxReasonSize)).WithDetails(&emptypb.Empty{})
	require.NoError(err)
	got := status.Convert(shortenReason(long.Err()))
	require.Equal(codes.Unauthenticated, got.Code())
	require.Equal("x"+strings.Repeat("\u00e9", (maxReasonSize-1)/2)+"...", got.Message())
	require.Len(got.Details(), 1)
}

func TestOnlyRS256(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	provider := &fakeProvider{answer: func(*http.Request) (*http.Response, error) {
		s := oidctest.Server{PublicKeys: []oidctest.PublicKey{{PublicKey: priv.Public(), KeyID: "ec", Algorithm: "ES256"}}}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/keys", nil))
		return rec.Result(), nil
	}}
	a := newAuthenticator([]string{testAudience}, provider)
	_, payload, _ := strings.Cut(newToken(t, key1, nil), ".")
	payload, _, _ = strings.Cut(payload, ".")
	claims, err := base64.RawURLEncoding.DecodeString(payload)
	require.NoError(t, err)
	requireRefused(t, a, oidctest.SignIDToken(priv, "ec", "ES256", string(claims)), codes.Unauthenticated, "unexpected signature algorithm")
}

func TestInterceptors(t *testing.T) {
	a := newAuthenticator([]string{testAudience}, &fakeProvider{keys: []signingKey{key1}})
	token := newToken(t, key1, nil)
	for _, tc := range []struct {
		name, method string
		ctx          context.Context
		wantUser     bool
		wantErr      string
	}{
		{name: "health check", method: "/grpc.health.v1.Health/Watch", ctx: context.Background()},
		{name: "valid token", method: "/abfs.ABFS/WhoAmI", ctx: withToken(token), wantUser: true},
		{name: "similar method", method: "/abfs.ABFS/grpc.health.v1.Health/", ctx: context.Background(), wantErr: "missing metadata"},
		{name: "no metadata", method: "/abfs.ABFS/WhoAmI", ctx: context.Background(), wantErr: "missing metadata"},
		{name: "no header", method: "/abfs.ABFS/WhoAmI", ctx: metadata.NewIncomingContext(context.Background(), metadata.MD{}), wantErr: "missing authorization header"},
		{name: "other scheme", method: "/abfs.ABFS/WhoAmI", ctx: metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Basic "+token)), wantErr: "invalid authorization header format"},
		{name: "empty token", method: "/abfs.ABFS/WhoAmI", ctx: withToken(""), wantErr: "empty token"},
	} {
		check := func(t *testing.T, handlerCtx context.Context, err error) {
			if tc.wantErr != "" {
				require.Equal(t, codes.Unauthenticated, status.Code(err))
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, handlerCtx, "the handler was called")
				return
			}
			require.NoError(t, err)
			user, ok := remote.UserFromContext(handlerCtx)
			require.Equal(t, tc.wantUser, ok)
			if ok {
				require.Equal(t, testUser, user)
			}
		}
		t.Run("unary "+tc.name, func(t *testing.T) {
			var handlerCtx context.Context
			_, err := a.unaryInterceptor(tc.ctx, nil, &grpc.UnaryServerInfo{FullMethod: tc.method}, func(ctx context.Context, _ any) (any, error) {
				handlerCtx = ctx
				return nil, nil
			})
			check(t, handlerCtx, err)
		})
		t.Run("stream "+tc.name, func(t *testing.T) {
			var handlerCtx context.Context
			ss := ServerStreamWithContext(tc.ctx, nil)
			err := a.streamInterceptor(nil, ss, &grpc.StreamServerInfo{FullMethod: tc.method}, func(_ any, ss grpc.ServerStream) error {
				handlerCtx = ss.Context()
				return nil
			})
			check(t, handlerCtx, err)
		})
	}
}

func TestCacheTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		a := newAuthenticator([]string{testAudience}, &fakeProvider{keys: []signingKey{key1}})
		now := time.Now()

		short := newToken(t, key1, claims{"exp": now.Add(10 * time.Minute).Unix()})
		requireAccepted(t, a, short)
		require.Equal(10*time.Minute, a.cache.Get(cacheKey(short)).TTL())

		long := newToken(t, key1, claims{"exp": now.Add(2 * time.Hour).Unix()})
		requireAccepted(t, a, long)
		require.Equal(time.Hour, a.cache.Get(cacheKey(long)).TTL())

		invalid := newToken(t, key1, claims{"aud": "other"})
		requireRefused(t, a, invalid, codes.Unauthenticated, "audience")
		require.Equal(5*time.Second, a.cache.Get(cacheKey(invalid)).TTL())

		// Valid only because of the skew, so there is no time left to cache it.
		old := newToken(t, key1, claims{"exp": now.Add(-time.Second).Unix()})
		requireAccepted(t, a, old)
		require.Nil(a.cache.Get(cacheKey(old)))

		for _, key := range a.cache.Keys() {
			require.Len(key, 32, "not a hash")
		}

		time.Sleep(10*time.Minute + clockSkew + time.Second)
		requireRefused(t, a, short, codes.Unauthenticated, "expired")
	})
}

func TestCancelledCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		provider := &fakeProvider{keys: []signingKey{key1}}
		release := make(chan struct{})
		provider.answer = func(*http.Request) (*http.Response, error) {
			<-release
			return provider.serveKeys(), nil
		}
		a := newAuthenticator([]string{testAudience}, provider)
		token := newToken(t, key1, nil)
		call := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := a.user(ctx, token)
				done <- err
			}()
			synctest.Wait()
			return done
		}

		ctx, cancel := context.WithCancel(context.Background())
		first := call(ctx)
		waiter := call(context.Background())
		cancel()
		require.Equal(codes.Canceled, status.Code(<-first))

		// This caller only waits, and must not wait longer than its deadline.
		ctx, cancel = context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		require.Equal(codes.DeadlineExceeded, status.Code(<-call(ctx)))
		require.Equal(time.Second, time.Since(start))

		require.Empty(waiter)
		require.Nil(a.cache.Get(cacheKey(token)), "cached the error of a caller")
		close(release)
		require.NoError(<-waiter)
		require.Equal(1, provider.fetches)
	})
}

func TestOutageBeforeFirstKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captureLog(t)
		provider := &fakeProvider{keys: []signingKey{key1}, answer: outage}
		a := newAuthenticator([]string{testAudience}, provider)
		token := newToken(t, key1, nil)
		requireRefused(t, a, token, codes.Unavailable, "identity provider unavailable")
		require.Nil(t, a.cache.Get(cacheKey(token)))

		// These are invalid whatever their signature is.
		requireRefused(t, a, newToken(t, key1, claims{"iss": "https://other.example"}), codes.Unauthenticated, "does not accept the issuer")
		requireRefused(t, a, newToken(t, key1, claims{"exp": time.Now().Add(-time.Hour).Unix()}), codes.Unauthenticated, "expired")
		requireRefused(t, a, newToken(t, key1, claims{"aud": "other"}), codes.Unauthenticated, "audience")
		requireRefused(t, a, "garbage", codes.Unauthenticated, "invalid token")

		provider.answer = nil
		requireRefused(t, a, token, codes.Unavailable, "identity provider unavailable")
		require.Equal(t, 1, provider.fetches)
		time.Sleep(retryInterval)
		requireAccepted(t, a, token)
	})
}

func TestBrokenResponseKeepsOldKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLog(t)
		provider := &fakeProvider{keys: []signingKey{key1}}
		a := newAuthenticator([]string{testAudience}, provider)
		requireAccepted(t, a, newToken(t, key1, nil))

		provider.answer = answerWith(http.StatusOK, `{"keys":[{"kty":"RSA"}]}`)
		time.Sleep(keySetLifetime)
		requireAccepted(t, a, newToken(t, key1, nil))
		require.Contains(t, logs.String(), "still using the keys from")
	})
}

func TestOutageWithOldKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLog(t)
		provider := &fakeProvider{keys: []signingKey{key1}}
		a := newAuthenticator([]string{testAudience}, provider)
		requireAccepted(t, a, newToken(t, key1, nil))
		require.Empty(t, logs.String())

		provider.answer = outage
		time.Sleep(maxKeyAge - keySetLifetime)
		requireAccepted(t, a, newToken(t, key1, nil))
		requireAccepted(t, a, newToken(t, key1, nil))
		// This can be a new key of the provider.
		requireRefused(t, a, newToken(t, key2, nil), codes.Unavailable, "identity provider unavailable")
		require.Equal(t, 2, provider.fetches)
		require.Equal(t, 1, strings.Count(logs.String(), "still using the keys from"), logs.String())

		time.Sleep(keySetLifetime)
		requireRefused(t, a, newToken(t, key1, nil), codes.Unavailable, "identity provider unavailable")
	})
}

func TestKeyRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &fakeProvider{keys: []signingKey{key1}}
		a := newAuthenticator([]string{testAudience}, provider)
		requireAccepted(t, a, newToken(t, key1, nil))

		provider.keys = []signingKey{key1, key2}
		time.Sleep(fetchInterval)
		requireAccepted(t, a, newToken(t, key2, nil))
		requireAccepted(t, a, newToken(t, key1, nil))
		require.Equal(t, 2, provider.fetches)

		provider.keys = []signingKey{key2}
		time.Sleep(keySetLifetime)
		requireRefused(t, a, newToken(t, key1, nil), codes.Unauthenticated, "failed to verify")
		requireAccepted(t, a, newToken(t, key2, nil))
	})
}

func TestFetchInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &fakeProvider{keys: []signingKey{key1}}
		a := newAuthenticator([]string{testAudience}, provider)
		for want := 1; want <= 3; want++ {
			for i := range 10 {
				key := signingKey{id: fmt.Sprintf("made-up-%d", i), priv: key2.priv}
				requireRefused(t, a, newToken(t, key, nil), codes.Unauthenticated, "failed to verify")
			}
			require.Equal(t, want, provider.fetches)
			time.Sleep(fetchInterval)
		}
	})
}

func TestBadKeyResponse(t *testing.T) {
	good, err := io.ReadAll((&fakeProvider{keys: []signingKey{key1}}).serveKeys().Body)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		answer  func(*http.Request) (*http.Response, error)
		wantLog string
	}{
		{"status", answerWith(http.StatusInternalServerError, string(good)), "HTTP status 500"},
		{"not JSON", answerWith(http.StatusOK, "<html>"), "invalid response"},
		{"no keys", answerWith(http.StatusOK, "{}"), "response has no RS256 key"},
		{"empty key list", answerWith(http.StatusOK, `{"keys":[]}`), "response has no RS256 key"},
		{"oversized", answerWith(http.StatusOK, string(good)+strings.Repeat(" ", maxKeyBytes)), "larger than"},
		{"broken key", answerWith(http.StatusOK, `{"keys":[{"kty":"RSA"}]}`), "invalid response"},
		{"no answer", func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}, "deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLog(t)
				provider := &fakeProvider{keys: []signingKey{key1}, answer: tc.answer}
				a := newAuthenticator([]string{testAudience}, provider)
				token := newToken(t, key1, nil)
				start := time.Now()
				requireRefused(t, a, token, codes.Unavailable, "identity provider unavailable")
				require.LessOrEqual(t, time.Since(start), fetchTimeout)
				require.Contains(t, logs.String(), tc.wantLog)

				provider.answer = nil
				time.Sleep(fetchInterval)
				requireAccepted(t, a, token)
			})
		})
	}
}

// Google can add a key that go-jose does not support yet. The other keys must still work.
func TestUnsupportedKeyIsSkipped(t *testing.T) {
	good, err := io.ReadAll((&fakeProvider{keys: []signingKey{key1}}).serveKeys().Body)
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ec, err := json.Marshal(jose.JSONWebKey{Key: other.Public(), KeyID: "ec", Algorithm: "ES256"})
	require.NoError(t, err)
	for _, tc := range []struct{ name, key string }{
		{"unknown type", `{"kty":"PQC","kid":"new"}`},
		{"unknown type and algorithm", `{"kty":"PQC","alg":"PQC-1","kid":"new"}`},
		{"unknown algorithm of a known type", `{"kty":"EC","alg":"ES256K","crv":"secp256k1","kid":"new"}`},
		{"unknown curve", `{"kty":"OKP","crv":"Ed448","x":"AA","kid":"new"}`},
		{"another algorithm", string(ec)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLog(t)
				provider := &fakeProvider{answer: answerWith(http.StatusOK, strings.Replace(string(good), `"keys":[`, `"keys":[`+tc.key+",", 1))}
				a := newAuthenticator([]string{testAudience}, provider)
				requireAccepted(t, a, newToken(t, key1, nil))
				require.Empty(t, logs.String())

				// Without a key for the tokens of Google, the old ones stay in use.
				provider.answer = answerWith(http.StatusOK, `{"keys":[`+tc.key+"]}")
				time.Sleep(keySetLifetime)
				requireAccepted(t, a, newToken(t, key1, nil))
				require.Contains(t, logs.String(), "response has no RS256 key, still using the keys from")
			})
		})
	}
}

func TestLogAudiences(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	provider := &fakeProvider{keys: []signingKey{key1}}
	a := newAuthenticator([]string{testAudience}, provider)
	requireAccepted(t, a, newToken(t, key1, nil))
	require.Empty(logs.String())

	a = newAuthenticator([]string{"*"}, provider)
	require.Contains(logs.String(), "WARNING: accepting tokens that were made for any other service")
	requireAccepted(t, a, newToken(t, key1, claims{"aud": "first"}))
	requireAccepted(t, a, newToken(t, key1, claims{"aud": "first"}))
	requireAccepted(t, a, newToken(t, key1, claims{"aud": "second"}))
	requireRefused(t, a, newToken(t, key1, claims{"aud": "refused", "email_verified": false}), codes.Unauthenticated, "is not verified")
	require.Equal(1, strings.Count(logs.String(), `"first"`))
	require.Equal(1, strings.Count(logs.String(), `"second"`))
	require.NotContains(logs.String(), "refused")

	for i := range 2 * maxLoggedAudiences {
		a.logAudiences([]string{fmt.Sprintf("audience-%d", i)})
	}
	require.Len(a.loggedAudiences, maxLoggedAudiences)
	require.Equal(maxLoggedAudiences, strings.Count(logs.String(), "Accepted a token"))
	require.Equal(1, strings.Count(logs.String(), "not logging any more audiences"))
}

func TestCheckAudiences(t *testing.T) {
	for _, tc := range []struct {
		name      string
		audiences []string
		wantErr   string
	}{
		{"one", []string{"a"}, ""},
		{"several", []string{"a", "b"}, ""},
		{"any", []string{"*"}, ""},
		{"none", nil, "no audience"},
		{"empty entry", []string{"a", ""}, "is empty"},
		{"space", []string{"a", " b"}, "spaces around it"},
		{"any and another", []string{"a", "*"}, "can't be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckAudiences(tc.audiences)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
