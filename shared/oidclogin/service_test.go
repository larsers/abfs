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

package oidclogin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/stretchr/testify/require"
)

const testIssuer = "https://login.example.com"

// loginService answers the requests of the package without a network.
type loginService struct {
	oidctest.Server
	key *ecdsa.PrivateKey
	// replies replace the answers for some paths.
	replies map[string]func(w http.ResponseWriter)
	// requests are the URLs that were asked for.
	requests []string
}

// RoundTrip implements http.RoundTripper.
func (s *loginService) RoundTrip(r *http.Request) (*http.Response, error) {
	s.requests = append(s.requests, r.URL.String())
	rec := httptest.NewRecorder()
	if reply, ok := s.replies[r.URL.Path]; ok {
		reply(rec)
	} else {
		s.ServeHTTP(rec, r)
	}
	return rec.Result(), nil
}

func newLoginService(t *testing.T) *loginService {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	s := &loginService{key: key, replies: make(map[string]func(w http.ResponseWriter))}
	s.PublicKeys = []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "key", Algorithm: "ES256"}}
	s.Algorithms = []string{"none", "HS256", "ES256"}
	s.SetIssuer(testIssuer)
	old := http.DefaultTransport
	http.DefaultTransport = s
	t.Cleanup(func() { http.DefaultTransport = old })
	return s
}

func (s *loginService) sign(t *testing.T, change map[string]any) string {
	claims := map[string]any{
		"iss": testIssuer, "aud": "abfs", "sub": "1", "email": "kim@example.com", "nonce": "n",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range change {
		claims[k] = v
	}
	b, err := json.Marshal(claims)
	require.NoError(t, err)
	return oidctest.SignIDToken(s.key, "key", "ES256", string(b))
}

func TestDiscover(t *testing.T) {
	const wellKnown = "/.well-known/openid-configuration"
	document := func(change map[string]string) func(http.ResponseWriter) {
		d := map[string]string{
			"issuer": testIssuer, "authorization_endpoint": testIssuer + "/auth",
			"token_endpoint": testIssuer + "/token", "jwks_uri": testIssuer + "/keys",
		}
		for k, v := range change {
			d[k] = v
		}
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(d)
		}
	}
	for _, tt := range []struct {
		name    string
		issuer  string
		reply   func(http.ResponseWriter)
		wantErr string
	}{
		{name: "good", issuer: testIssuer, reply: document(nil)},
		{name: "plain http", issuer: "http://login.example.com", wantErr: "not an https URL"},
		{name: "no URL", issuer: "login.example.com", wantErr: "not an https URL"},
		{name: "slash at the end", issuer: testIssuer + "/", reply: document(nil), wantErr: `calls itself "https://login.example.com"`},
		{name: "plain login page", issuer: testIssuer, reply: document(map[string]string{"authorization_endpoint": "http://login.example.com/auth"}), wantErr: `not an https URL: "http://login.example.com/auth"`},
		{name: "plain token address", issuer: testIssuer, reply: document(map[string]string{"token_endpoint": "http://login.example.com/token"}), wantErr: "not an https URL"},
		{name: "plain key address", issuer: testIssuer, reply: document(map[string]string{"jwks_uri": "http://login.example.com/keys"}), wantErr: "not an https URL"},
		{name: "no token address", issuer: testIssuer, reply: document(map[string]string{"token_endpoint": ""}), wantErr: "not an https URL"},
		{name: "not found", issuer: testIssuer, reply: func(w http.ResponseWriter) { http.Error(w, "<html>\n<body>", http.StatusNotFound) }, wantErr: "404 Not Found: <html>"},
		{name: "redirect", issuer: testIssuer, reply: func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://other.example.com/")
			w.WriteHeader(http.StatusFound)
		}, wantErr: "302 Found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			s := newLoginService(t)
			if tt.reply != nil {
				s.replies[wellKnown] = tt.reply
			}
			got, err := Discover(t.Context(), tt.issuer)
			if tt.reply == nil {
				require.Empty(s.requests)
			} else {
				require.Equal([]string{testIssuer + wellKnown}, s.requests)
			}
			if tt.wantErr != "" {
				require.ErrorContains(err, tt.wantErr)
				require.NotContains(err.Error(), "<body>")
				return
			}
			require.NoError(err)
			require.Equal(testIssuer, got.Issuer)
			require.Equal(testIssuer+"/auth", got.AuthURL)
			require.Equal(testIssuer+"/token", got.TokenURL)
		})
	}
}

func TestVerify(t *testing.T) {
	s := newLoginService(t)
	service, err := Discover(t.Context(), testIssuer)
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	for _, tt := range []struct {
		name    string
		token   string
		wantErr string
	}{
		{name: "good", token: s.sign(t, nil)},
		{name: "other issuer", token: s.sign(t, map[string]any{"iss": "https://other.example.com"}), wantErr: "different provider"},
		{name: "other client", token: s.sign(t, map[string]any{"aud": "other"}), wantErr: "audience"},
		{name: "expired", token: s.sign(t, map[string]any{"exp": 1}), wantErr: "check the clock"},
		{name: "other key", token: oidctest.SignIDToken(other, "key", "ES256", `{"iss":"https://login.example.com","aud":"abfs"}`), wantErr: "failed to verify"},
		{name: "no token", token: "secret", wantErr: "malformed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			claims, err := service.Verify(t.Context(), "abfs", tt.token)
			if tt.wantErr != "" {
				require.ErrorContains(err, tt.wantErr)
				require.NotContains(err.Error(), "secret")
				return
			}
			require.NoError(err)
			require.WithinDuration(time.Now().Add(time.Hour), claims.Expiry, time.Minute)
			claims.Expiry = time.Time{}
			require.Equal(&Claims{Subject: "1", Email: "kim@example.com", Nonce: "n"}, claims)
		})
	}
}
