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

package login

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

const (
	testClientID     = "abfs-client"
	testCode         = "secret-code"
	testRefreshToken = "secret-refresh-token"
)

// TestMain makes the process trust the certificate of httptest, because the client accepts only https.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	server.Close()
	dir, err := os.MkdirTemp("", "login-test")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	certFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(certFile, cert, 0600); err != nil {
		log.Fatal(err)
	}
	for name, value := range map[string]string{"SSL_CERT_FILE": certFile, "SSL_CERT_DIR": dir, "HOME": dir} {
		if err := os.Setenv(name, value); err != nil {
			log.Fatal(err)
		}
	}
	return m.Run()
}

// loginService is a login service that accepts everybody.
type loginService struct {
	*httptest.Server
	t   *testing.T
	key *rsa.PrivateKey

	// authorizeError and tokenError are OAuth errors to answer with.
	authorizeError string
	tokenError     string
	// noRefreshToken and noIDToken leave a token out of the answer.
	noRefreshToken bool
	noIDToken      bool
	// changeClaims can change the ID token.
	changeClaims func(claims map[string]any)

	// authorize and token have the parameters of the last requests.
	authorize   url.Values
	token       url.Values
	tokenHeader http.Header
	idToken     string
}

func newLoginService(t *testing.T) *loginService {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	s := &loginService{t: t, key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                s.URL,
			"authorization_endpoint":                s.URL + "/authorize",
			"token_endpoint":                        s.URL + "/token",
			"jwks_uri":                              s.URL + "/keys",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "key", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/authorize", s.serveAuthorize)
	mux.HandleFunc("/token", s.serveToken)
	s.Server = httptest.NewTLSServer(mux)
	t.Cleanup(s.Close)
	return s
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *loginService) serveAuthorize(w http.ResponseWriter, r *http.Request) {
	s.authorize = r.URL.Query()
	answer := url.Values{"state": {s.authorize.Get("state")}}
	if s.authorizeError != "" {
		answer.Set("error", s.authorizeError)
		answer.Set("error_description", "The user said\x1b[31m no")
	} else {
		answer.Set("code", testCode)
	}
	http.Redirect(w, r, s.authorize.Get("redirect_uri")+"?"+answer.Encode(), http.StatusFound)
}

func (s *loginService) serveToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.token, s.tokenHeader = r.PostForm, r.Header
	if s.tokenError != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": s.tokenError, "error_description": "Bad code " + r.PostForm.Get("code")})
		return
	}
	if oauth2.S256ChallengeFromVerifier(r.PostForm.Get("code_verifier")) != s.authorize.Get("code_challenge") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "wrong verifier"})
		return
	}
	now := time.Now()
	claims := map[string]any{
		"iss":   s.URL,
		"aud":   testClientID,
		"sub":   "kim-id",
		"email": "kim@example.com",
		"nonce": s.authorize.Get("nonce"),
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	}
	if s.changeClaims != nil {
		s.changeClaims(claims)
	}
	s.idToken = s.sign(claims)
	answer := map[string]any{"access_token": "secret-access-token", "token_type": "Bearer", "expires_in": 3600}
	if !s.noIDToken {
		answer["id_token"] = s.idToken
	}
	if !s.noRefreshToken {
		answer["refresh_token"] = testRefreshToken
	}
	writeJSON(w, http.StatusOK, answer)
}

func (s *loginService) sign(claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: s.key, KeyID: "key"}}, nil)
	if err != nil {
		s.t.Error(err)
		return ""
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		s.t.Error(err)
		return ""
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		s.t.Error(err)
		return ""
	}
	token, err := jws.CompactSerialize()
	if err != nil {
		s.t.Error(err)
	}
	return token
}

// logIn does what the browser of a user does. It returns the address and the text of the last page. If
// follow is false, it stops at the redirect, like a browser that can't open the page.
func (s *loginService) logIn(loginURL string, follow bool) (address, page string) {
	client := s.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(loginURL)
	if err != nil {
		s.t.Error(err)
		return "", ""
	}
	resp.Body.Close()
	address = resp.Header.Get("Location")
	if !follow {
		return address, ""
	}
	_, page = get(s.t, address)
	return address, page
}

func get(t *testing.T, address string) (code int, page string) {
	resp, err := http.Get(address)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
	}
	return resp.StatusCode, string(b)
}
