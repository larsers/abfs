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
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"

	"github.com/google/abfs/shared/remote"
)

const (
	testTrustDomain = "agents.global.org-123.system.id.goog"
	testAgentIssuer = "https://sts.googleapis.com/v1/organizations/123/locations/global/workloadIdentityPools/" + testTrustDomain
	testAgent       = "spiffe://" + testTrustDomain + "/resources/container/projects/9/locations/europe-west4/clusters/c/ns/n/sa/Fixer"

	testLogin     = "https://login.example.com/tenant"
	testLoginKeys = "https://keys.example.com/jwks"
	testDiscovery = testLogin + "/.well-known/openid-configuration"
	testClientID  = "abfs-client"
)

var testService = LoginService{Issuer: testLogin, ClientID: testClientID, Domains: []string{"example.com", "example.org"}}

// fakeWeb answers requests by their URL, and counts them.
type fakeWeb struct {
	answers map[string]func(*http.Request) (*http.Response, error)
	fetches map[string]int
}

func (w *fakeWeb) RoundTrip(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	w.fetches[url]++
	answer, ok := w.answers[url]
	if !ok {
		return nil, fmt.Errorf("unexpected request to %s", url)
	}
	return answer(req)
}

func answerWithKey(key crypto.PublicKey, id, alg string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) {
		s := oidctest.Server{PublicKeys: []oidctest.PublicKey{{PublicKey: key, KeyID: id, Algorithm: alg}}}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/keys", nil))
		return rec.Result(), nil
	}
}

func discoveryDocument(t *testing.T, changes claims) string {
	t.Helper()
	document := claims{"issuer": testLogin, "jwks_uri": testLoginKeys, "id_token_signing_alg_values_supported": []string{"RS256"}}
	for name, value := range changes {
		document[name] = value
	}
	body, err := json.Marshal(document)
	require.NoError(t, err)
	return string(body)
}

var agentKey, loginKey = newSigningKey("agent"), newSigningKey("login")

// newMultiIssuer returns an authenticator for Google accounts, agents and a login service, which have
// different keys.
func newMultiIssuer(t *testing.T, audiences ...string) (*authenticator, *fakeWeb) {
	t.Helper()
	web := &fakeWeb{fetches: make(map[string]int), answers: map[string]func(*http.Request) (*http.Response, error){
		googleKeysURL:                    answerWithKey(key1.priv.Public(), key1.id, "RS256"),
		testAgentIssuer + "/openid/jwks": answerWithKey(agentKey.priv.Public(), agentKey.id, "RS256"),
		testDiscovery:                    answerWith(http.StatusOK, discoveryDocument(t, nil)),
		testLoginKeys:                    answerWithKey(loginKey.priv.Public(), loginKey.id, "RS256"),
	}}
	a := newAuthenticator(audiences, web)
	require.NoError(t, a.addAgents(testTrustDomain, web))
	a.addLoginService(testService, web)
	return a, web
}

func with(base, changes claims) claims {
	all := claims{}
	for _, c := range []claims{base, changes} {
		for name, value := range c {
			all[name] = value
		}
	}
	return all
}

func agentClaims(changes claims) claims {
	return with(claims{"iss": testAgentIssuer, "sub": testAgent, "email": nil, "email_verified": nil}, changes)
}

func loginClaims(changes claims) claims {
	return with(claims{"iss": testLogin, "aud": testClientID, "email_verified": nil}, changes)
}

func requireUser(t *testing.T, a *authenticator, token string, want remote.User) {
	t.Helper()
	ctx, err := a.authenticate(withToken(token))
	require.NoError(t, err)
	user, ok := remote.UserFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, want, user)
}

func TestIssuers(t *testing.T) {
	const denied = codes.Unauthenticated
	agent := remote.User{SPIFFEID: testAgent, Subject: testAgent, Issuer: testAgentIssuer}
	login := remote.User{Email: testUser.Email, Subject: testUser.Subject, Issuer: testLogin, HostedDomain: "example.com"}
	loginAs := func(email, domain string) remote.User {
		user := login
		user.Email, user.HostedDomain = email, domain
		return user
	}
	google := func(email, hostedDomain string) remote.User {
		return remote.User{Email: email, Subject: testUser.Subject, Issuer: googleIssuer, HostedDomain: hostedDomain}
	}
	for _, tc := range []struct {
		name      string
		audiences []string
		key       signingKey
		claims    claims
		want      remote.User
		wantErr   string
	}{
		{name: "agent", key: agentKey, claims: agentClaims(nil), want: agent},
		{name: "agent with a certificate and an email", key: agentKey, claims: agentClaims(claims{
			"cnf": claims{"x5t#S256": "abc"}, "email": "kim@example.com", "email_verified": true, "hd": "example.com",
		}), want: agent},
		{name: "agent, any audience", audiences: []string{"*"}, key: agentKey, claims: agentClaims(claims{"aud": "other"}), want: agent},
		{name: "agent, other audience", key: agentKey, claims: agentClaims(claims{"aud": "other"}), wantErr: "does not accept the audience"},
		{name: "agent, client ID as audience", key: agentKey, claims: agentClaims(claims{"aud": testClientID}), wantErr: "does not accept the audience"},
		{name: "agent, expired", key: agentKey, claims: agentClaims(claims{"exp": 1}), wantErr: "expired"},
		{name: "agent, key of Google", key: key1, claims: agentClaims(nil), wantErr: "failed to verify"},
		{name: "agent, key of the login service", key: loginKey, claims: agentClaims(nil), wantErr: "failed to verify"},
		{name: "agent of another organization", key: agentKey, claims: agentClaims(claims{
			"iss": strings.ReplaceAll(testAgentIssuer, "123", "124"), "sub": strings.ReplaceAll(testAgent, "123", "124"),
		}), wantErr: "does not accept the issuer"},
		{name: "agent, subject of another organization", key: agentKey, claims: agentClaims(claims{"sub": strings.ReplaceAll(testAgent, "123", "124")}), wantErr: "is not an agent in the trust domain"},
		{name: "agent, subject with a longer trust domain", key: agentKey, claims: agentClaims(claims{"sub": "spiffe://" + testTrustDomain + ".example.com/x"}), wantErr: "is not an agent"},
		{name: "agent, subject without a path", key: agentKey, claims: agentClaims(claims{"sub": "spiffe://" + testTrustDomain}), wantErr: "is not an agent"},
		{name: "agent, subject with an empty path", key: agentKey, claims: agentClaims(claims{"sub": "spiffe://" + testTrustDomain + "/"}), wantErr: "is not an agent"},
		{name: "agent, subject with a parent part", key: agentKey, claims: agentClaims(claims{"sub": "spiffe://" + testTrustDomain + "/a/../b"}), wantErr: "is not an agent"},
		{name: "agent, subject with a line feed", key: agentKey, claims: agentClaims(claims{"sub": testAgent + "\nx"}), wantErr: "is not an agent"},
		{name: "agent, subject without scheme", key: agentKey, claims: agentClaims(claims{"sub": strings.TrimPrefix(testAgent, "spiffe://")}), wantErr: "is not an agent"},
		{name: "agent, no subject", key: agentKey, claims: agentClaims(claims{"sub": nil}), wantErr: "is not an agent"},

		{name: "login", key: loginKey, claims: loginClaims(nil), want: login},
		{name: "login, letter case and second domain", key: loginKey, claims: loginClaims(claims{"email": "Kim@Example.ORG"}), want: loginAs("Kim@Example.ORG", "example.org")},
		{name: "login, verified", key: loginKey, claims: loginClaims(claims{"email_verified": true}), want: login},
		{name: "login, verified as text", key: loginKey, claims: loginClaims(claims{"email_verified": "true"}), want: login},
		{name: "login, not verified", key: loginKey, claims: loginClaims(claims{"email_verified": false}), wantErr: "is not verified"},
		{name: "login, not verified as text", key: loginKey, claims: loginClaims(claims{"email_verified": "false"}), wantErr: "is not verified"},
		{name: "login, verified is a number", key: loginKey, claims: loginClaims(claims{"email_verified": 0}), wantErr: "is not verified"},
		{name: "login, own azp", key: loginKey, claims: loginClaims(claims{"azp": testClientID, "aud": []string{"other", testClientID}}), want: login},
		{name: "login, other azp", key: loginKey, claims: loginClaims(claims{"azp": "other", "aud": []string{"other", testClientID}}), wantErr: "another application"},
		{name: "login, several audiences without azp", key: loginKey, claims: loginClaims(claims{"aud": []string{testClientID, "other"}}), wantErr: "does not say which one"},
		{name: "login, azp is not a text", key: loginKey, claims: loginClaims(claims{"azp": []string{testClientID}}), wantErr: "another application"},
		{name: "login, other client", key: loginKey, claims: loginClaims(claims{"aud": "other"}), wantErr: "does not accept the audience"},
		{name: "login, audience of Google tokens", key: loginKey, claims: loginClaims(claims{"aud": testAudience}), wantErr: "does not accept the audience"},
		{name: "login, any audience is only for Google", audiences: []string{"*"}, key: loginKey, claims: loginClaims(claims{"aud": "other"}), wantErr: "does not accept the audience"},
		{name: "login, hosted domain of the token is ignored", key: loginKey, claims: loginClaims(claims{"hd": "example.net"}), want: login},
		{name: "login, no email", key: loginKey, claims: loginClaims(claims{"email": nil}), wantErr: "missing email claim"},
		{name: "login, other domain", key: loginKey, claims: loginClaims(claims{"email": "kim@example.net"}), wantErr: "does not accept the email"},
		{name: "login, subdomain", key: loginKey, claims: loginClaims(claims{"email": "kim@dev.example.com"}), wantErr: "does not accept the email"},
		{name: "login, longer domain", key: loginKey, claims: loginClaims(claims{"email": "kim@notexample.com"}), wantErr: "does not accept the email"},
		{name: "login, two at signs", key: loginKey, claims: loginClaims(claims{"email": "kim@example.net@example.com"}), wantErr: "does not accept the email"},
		{name: "login, only a domain", key: loginKey, claims: loginClaims(claims{"email": "@example.com"}), wantErr: "does not accept the email"},
		{name: "login, line feed", key: loginKey, claims: loginClaims(claims{"email": "a\nkim@example.com"}), wantErr: "does not accept the email"},
		{name: "login, letters outside ASCII", key: loginKey, claims: loginClaims(claims{"email": "\u212aim@example.com"}), wantErr: "does not accept the email"},
		{name: "login, service account", key: loginKey, claims: loginClaims(claims{"email": "build@ci.iam.gserviceaccount.com"}), wantErr: "does not accept the email"},
		{name: "login, expired", key: loginKey, claims: loginClaims(claims{"exp": 1}), wantErr: "expired"},
		{name: "login, key of Google", key: key1, claims: loginClaims(nil), wantErr: "failed to verify"},
		{name: "login, slash after the issuer", key: loginKey, claims: loginClaims(claims{"iss": testLogin + "/"}), wantErr: "does not accept the issuer"},

		{name: "Google, company domain", key: key1, claims: claims{"hd": "example.com"}, want: google(testUser.Email, "example.com")},
		{name: "Google, other primary domain", key: key1, claims: claims{"hd": "example.net"}, want: google(testUser.Email, "example.net")},
		{name: "Google, private account", key: key1, wantErr: "does not belong to an organization"},
		{name: "Google, private account in capitals", key: key1, claims: claims{"email": "user@EXAMPLE.org"}, wantErr: "does not belong to an organization"},
		{name: "Google, empty hosted domain", key: key1, claims: claims{"hd": ""}, wantErr: "does not belong to an organization"},
		{name: "Google, issuer without scheme", key: key1, claims: claims{"iss": "accounts.google.com"}, wantErr: "does not belong to an organization"},
		{name: "Google, private account in another domain", key: key1, claims: claims{"email": "kim@example.net"}, want: google("kim@example.net", "")},
		{name: "Google, service account", key: key1, claims: claims{"email": "build@ci.iam.gserviceaccount.com"}, want: google("build@ci.iam.gserviceaccount.com", "")},
		{name: "Google, key of the login service", key: loginKey, claims: claims{"hd": "example.com"}, wantErr: "failed to verify"},
		{name: "Google, key of the agents", key: agentKey, claims: claims{"hd": "example.com"}, wantErr: "failed to verify"},
		{name: "Google, client ID as audience", key: key1, claims: claims{"hd": "example.com", "aud": testClientID}, wantErr: "does not accept the audience"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLog(t)
			if tc.audiences == nil {
				tc.audiences = []string{testAudience}
			}
			a, _ := newMultiIssuer(t, tc.audiences...)
			token := newToken(t, tc.key, tc.claims)
			// The second result is from the cache.
			for range 2 {
				if tc.wantErr != "" {
					requireRefused(t, a, token, denied, tc.wantErr)
				} else {
					requireUser(t, a, token, tc.want)
				}
			}
		})
	}
}

func TestIssuers_NotConfigured(t *testing.T) {
	captureLog(t)
	a := newAuthenticator([]string{testAudience}, &fakeProvider{keys: []signingKey{key1, agentKey, loginKey}})
	requireRefused(t, a, newToken(t, agentKey, agentClaims(nil)), codes.Unauthenticated, "does not accept the issuer")
	requireRefused(t, a, newToken(t, loginKey, loginClaims(nil)), codes.Unauthenticated, "does not accept the issuer")
	requireAccepted(t, a, newToken(t, key1, nil))
}

// signedBy returns the token with another signature.
func signedBy(t *testing.T, key crypto.PrivateKey, id, alg, token string) string {
	t.Helper()
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
	require.NoError(t, err)
	return oidctest.SignIDToken(key, id, alg, string(payload))
}

func TestSigningAlgorithms(t *testing.T) {
	captureLog(t)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	hmac := func(token string) string {
		payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
		require.NoError(t, err)
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: []byte(strings.Repeat("k", 32))}, nil)
		require.NoError(t, err)
		jws, err := signer.Sign(payload)
		require.NoError(t, err)
		signed, err := jws.CompactSerialize()
		require.NoError(t, err)
		return signed
	}
	unsigned := func(token string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + strings.Split(token, ".")[1] + "."
	}
	withAlgs := func(algs ...string) func(*http.Request) (*http.Response, error) {
		return answerWith(http.StatusOK, discoveryDocument(t, claims{"id_token_signing_alg_values_supported": algs}))
	}

	t.Run("agent with ES256", func(t *testing.T) {
		a, web := newMultiIssuer(t, testAudience)
		web.answers[testAgentIssuer+"/openid/jwks"] = answerWithKey(ec.Public(), "ec", "ES256")
		_, err := a.authenticate(withToken(signedBy(t, ec, "ec", "ES256", newToken(t, agentKey, agentClaims(nil)))))
		require.NoError(t, err)
	})
	t.Run("login with ES256", func(t *testing.T) {
		a, web := newMultiIssuer(t, testAudience)
		web.answers[testDiscovery] = withAlgs("HS256", "ES256", "none")
		web.answers[testLoginKeys] = answerWithKey(ec.Public(), "ec", "ES256")
		token := newToken(t, loginKey, loginClaims(nil))
		requireRefused(t, a, token, codes.Unauthenticated, "unexpected signature algorithm")
		requireRefused(t, a, hmac(token), codes.Unauthenticated, "unexpected signature algorithm")
		requireRefused(t, a, unsigned(token), codes.Unauthenticated, "unexpected signature algorithm")
		_, err := a.authenticate(withToken(signedBy(t, ec, "ec", "ES256", token)))
		require.NoError(t, err)
	})
	t.Run("login service without a list", func(t *testing.T) {
		a, web := newMultiIssuer(t, testAudience)
		web.answers[testDiscovery] = withAlgs()
		token := newToken(t, loginKey, loginClaims(nil))
		requireRefused(t, a, signedBy(t, ec, "ec", "ES256", token), codes.Unauthenticated, "unexpected signature algorithm")
		_, err := a.authenticate(withToken(token))
		require.NoError(t, err)
	})
	t.Run("agent", func(t *testing.T) {
		a, _ := newMultiIssuer(t, testAudience)
		token := newToken(t, agentKey, agentClaims(nil))
		requireRefused(t, a, hmac(token), codes.Unauthenticated, "unexpected signature algorithm")
		requireRefused(t, a, unsigned(token), codes.Unauthenticated, "unexpected signature algorithm")
	})
}

func TestWrongLoginServiceSettings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes claims
		wantLog []string
	}{
		{"issuer", claims{"issuer": testLogin + "/"}, []string{`"` + testLogin + `"`, `"` + testLogin + `/"`}},
		{"no issuer", claims{"issuer": nil}, []string{`"` + testLogin + `"`}},
		{"keys without TLS", claims{"jwks_uri": "http://keys.example.com/jwks"}, []string{"not an https URL"}},
		{"no keys", claims{"jwks_uri": nil}, []string{"not an https URL"}},
		{"only shared secrets", claims{"id_token_signing_alg_values_supported": []string{"HS256", "none"}}, []string{"none of the supported algorithms"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLog(t)
				a, web := newMultiIssuer(t, testAudience)
				web.answers[testDiscovery] = answerWith(http.StatusOK, discoveryDocument(t, tc.changes))
				for range 10 {
					requireRefused(t, a, newToken(t, loginKey, loginClaims(nil)), codes.Unauthenticated, "the server can't use the login service")
					time.Sleep(retryInterval)
				}
				for _, want := range tc.wantLog {
					require.Contains(t, logs.String(), want)
				}
				require.Equal(t, 1, web.fetches[testDiscovery])
				require.Equal(t, 1, strings.Count(logs.String(), "WARNING"), logs.String())
				require.Zero(t, web.fetches[testLoginKeys])
				requireRefused(t, a, newToken(t, loginKey, loginClaims(claims{"aud": "other"})), codes.Unauthenticated, "audience")

				web.answers[testDiscovery] = answerWith(http.StatusOK, discoveryDocument(t, nil))
				time.Sleep(fetchInterval)
				_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
				require.NoError(t, err)
			})
		})
	}
}

func TestLoginServiceOutage(t *testing.T) {
	for _, url := range []string{testDiscovery, testLoginKeys} {
		t.Run(url, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				captureLog(t)
				a, web := newMultiIssuer(t, testAudience)
				require.Empty(t, web.fetches, "a request without a token")
				google := claims{"hd": "example.com"}
				good := web.answers[url]
				for name, bad := range map[string]func(*http.Request) (*http.Response, error){
					"outage":   outage,
					"status":   answerWith(http.StatusBadGateway, ""),
					"redirect": answerWith(http.StatusFound, ""),
					"not JSON": answerWith(http.StatusOK, "<html>"),
				} {
					web.answers[url] = bad
					requireRefused(t, a, newToken(t, loginKey, loginClaims(nil)), codes.Unavailable, "identity provider unavailable")
					requireRefused(t, a, newToken(t, loginKey, loginClaims(claims{"aud": "other"})), codes.Unauthenticated, "audience")
					_, err := a.authenticate(withToken(newToken(t, key1, google)))
					require.NoError(t, err, "Google during %s of the login service", name)
					_, err = a.authenticate(withToken(newToken(t, agentKey, agentClaims(nil))))
					require.NoError(t, err, "agent during %s of the login service", name)
					time.Sleep(retryInterval)
				}

				web.answers[url] = good
				token := newToken(t, loginKey, loginClaims(nil))
				_, err := a.authenticate(withToken(token))
				require.NoError(t, err)

				web.answers[url] = outage
				time.Sleep(maxKeyAge - keySetLifetime)
				_, err = a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
				require.NoError(t, err, "with the previous answer")
				time.Sleep(2 * keySetLifetime)
				requireRefused(t, a, newToken(t, loginKey, loginClaims(nil)), codes.Unavailable, "identity provider unavailable")
			})
		})
	}
}

func TestLoginServiceMovesKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captureLog(t)
		a, web := newMultiIssuer(t, testAudience)
		_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
		require.NoError(t, err)
		require.Equal(t, 1, web.fetches[testDiscovery])

		const moved = "https://keys.example.com/v2"
		web.answers[testDiscovery] = answerWith(http.StatusOK, discoveryDocument(t, claims{"jwks_uri": moved}))
		web.answers[moved] = answerWithKey(key2.priv.Public(), key2.id, "RS256")
		time.Sleep(keySetLifetime)
		_, err = a.authenticate(withToken(newToken(t, key2, loginClaims(nil))))
		require.NoError(t, err)
		requireRefused(t, a, newToken(t, loginKey, loginClaims(nil)), codes.Unauthenticated, "failed to verify")
		require.Equal(t, 2, web.fetches[testDiscovery])
		require.Equal(t, 1, web.fetches[testLoginKeys])
	})
}

// The users get tokens with the new key as soon as the service has changed.
func TestLoginServiceChangesBeforeNextRead(t *testing.T) {
	const moved = "https://keys.example.com/v2"
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	es256 := []string{"ES256"}
	for _, tc := range []struct {
		name    string
		changes claims
		keysURL string
		ec      bool
		oldGone bool
		wait    time.Duration
	}{
		{name: "key address", changes: claims{"jwks_uri": moved}, keysURL: moved, wait: fetchInterval},
		{name: "key address, nothing at the old one", changes: claims{"jwks_uri": moved}, keysURL: moved, oldGone: true, wait: fetchInterval},
		{name: "algorithm", changes: claims{"id_token_signing_alg_values_supported": es256}, keysURL: testLoginKeys, ec: true, wait: fetchInterval},
		{name: "both", changes: claims{"jwks_uri": moved, "id_token_signing_alg_values_supported": es256}, keysURL: moved, ec: true, wait: fetchInterval},
		// The keys are 10 seconds old then, and the document 30.
		{name: "key address, soon after a fetch of the keys", changes: claims{"jwks_uri": moved}, keysURL: moved, wait: 10 * time.Second},
		{name: "algorithm, soon after a fetch of the keys", changes: claims{"id_token_signing_alg_values_supported": es256}, keysURL: testLoginKeys, ec: true, wait: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				captureLog(t)
				a, web := newMultiIssuer(t, testAudience)
				goodKeys := web.answers[testLoginKeys]
				web.answers[testLoginKeys] = outage
				requireRefused(t, a, newToken(t, loginKey, loginClaims(nil)), codes.Unavailable, "identity provider unavailable")
				web.answers[testLoginKeys] = goodKeys
				time.Sleep(fetchInterval - 10*time.Second)
				_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
				require.NoError(t, err)
				require.Equal(t, 1, web.fetches[testDiscovery])

				time.Sleep(tc.wait)
				if tc.oldGone {
					web.answers[testLoginKeys] = outage
				}
				web.answers[testDiscovery] = answerWith(http.StatusOK, discoveryDocument(t, tc.changes))
				web.answers[tc.keysURL] = answerWithKey(key2.priv.Public(), key2.id, "RS256")
				token := newToken(t, key2, loginClaims(nil))
				if tc.ec {
					web.answers[tc.keysURL] = answerWithKey(ec.Public(), "ec", "ES256")
					token = signedBy(t, ec, "ec", "ES256", token)
				}
				// The second result is from the cache.
				for range 2 {
					_, err = a.authenticate(withToken(token))
					require.NoError(t, err)
				}
				require.Equal(t, 2, web.fetches[testDiscovery])
			})
		})
	}
}

func TestLoginServiceBadTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captureLog(t)
		a, web := newMultiIssuer(t, testAudience)
		ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		requireGood := func() {
			t.Helper()
			_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
			require.NoError(t, err)
		}
		for want := 1; want <= 3; want++ {
			for range 10 {
				requireRefused(t, a, newToken(t, key2, loginClaims(nil)), codes.Unauthenticated, "failed to verify")
				requireRefused(t, a, signedBy(t, ec, "ec", "ES256", newToken(t, key2, loginClaims(nil))), codes.Unauthenticated, "unexpected signature algorithm")
			}
			requireGood()
			require.Equal(t, want, web.fetches[testDiscovery])
			require.Equal(t, want, web.fetches[testLoginKeys])
			time.Sleep(fetchInterval)
		}

		// A new document can't help these.
		requireRefused(t, a, signedBy(t, ec, "ec", "ES256", newToken(t, key2, loginClaims(claims{"exp": 1}))), codes.Unauthenticated, "unexpected signature algorithm")
		require.Equal(t, 3, web.fetches[testDiscovery])

		// The token can be from a changed service, and the server can't find out now.
		good := web.answers[testDiscovery]
		web.answers[testDiscovery] = outage
		token := newToken(t, key2, loginClaims(nil))
		for range 10 {
			requireRefused(t, a, token, codes.Unavailable, "identity provider unavailable")
		}
		require.Nil(t, a.cache.Get(cacheKey(token)))
		require.Equal(t, 4, web.fetches[testDiscovery])
		requireGood()
		web.answers[testDiscovery] = good
		time.Sleep(fetchInterval)
		requireRefused(t, a, token, codes.Unauthenticated, "failed to verify")
		requireGood()

		requireRefused(t, a, newToken(t, key2, agentClaims(nil)), codes.Unauthenticated, "failed to verify")
		require.Equal(t, 1, web.fetches[testAgentIssuer+"/openid/jwks"])
	})
}

func TestLoginServiceMovesToBrokenAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captureLog(t)
		a, web := newMultiIssuer(t, testAudience)
		_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
		require.NoError(t, err)

		const moved = "https://keys.example.com/v2"
		time.Sleep(fetchInterval)
		web.answers[testDiscovery] = answerWith(http.StatusOK, discoveryDocument(t, claims{"jwks_uri": moved}))
		web.answers[moved] = outage
		token := newToken(t, key2, loginClaims(nil))
		requireRefused(t, a, token, codes.Unavailable, "identity provider unavailable")
		_, err = a.authenticate(withToken(newToken(t, loginKey, loginClaims(nil))))
		require.NoError(t, err, "with the previous keys")
		require.Equal(t, 1, web.fetches[moved])

		web.answers[moved] = answerWithKey(key2.priv.Public(), key2.id, "RS256")
		time.Sleep(fetchInterval)
		_, err = a.authenticate(withToken(token))
		require.NoError(t, err)
	})
}

func TestIssuerURLWithSlash(t *testing.T) {
	captureLog(t)
	a, web := newMultiIssuer(t, testAudience)
	service := testService
	service.Issuer = testLogin + "/"
	a.addLoginService(service, web)
	web.answers[testDiscovery] = answerWith(http.StatusOK, discoveryDocument(t, claims{"issuer": service.Issuer}))
	_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(claims{"iss": service.Issuer}))))
	require.NoError(t, err)
}

func TestLogRefusals(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	a, _ := newMultiIssuer(t, testAudience)
	from := func(address, token string) context.Context {
		addr, err := net.ResolveTCPAddr("tcp", address)
		require.NoError(err)
		return peer.NewContext(withToken(token), &peer.Peer{Addr: addr})
	}
	other := newToken(t, loginKey, loginClaims(claims{"iss": "https://login.example.net"}))
	for port := range 100 {
		_, err := a.authenticate(from(fmt.Sprintf("192.0.2.1:%d", port+1), other))
		require.Error(err)
	}
	require.Equal(1, strings.Count(logs.String(), "\n"), logs.String())
	require.Contains(logs.String(), `Refused a login from 192.0.2.1: invalid token: the server does not accept the issuer "https://login.example.net"`)
	_, err := a.authenticate(from("192.0.2.2:1", other))
	require.Error(err)
	require.Contains(logs.String(), "Refused a login from 192.0.2.2: ")
	_, err = a.authenticate(context.Background())
	require.Error(err)
	require.Contains(logs.String(), "Refused a login from an unknown address: missing metadata")
	for _, part := range strings.Split(other, ".") {
		require.NotContains(logs.String(), part)
	}

	logs.Reset()
	_, err = a.authenticate(withToken(newToken(t, loginKey, loginClaims(claims{"iss": strings.Repeat("x", maxTokenSize/2)}))))
	require.Error(err)
	require.Less(logs.Len(), 2*maxReasonSize)

	// A stranger can make up as many reasons as they like.
	logs.Reset()
	for i := range 10 * maxLoggedRefusals {
		_, err := a.authenticate(withToken(newToken(t, loginKey, loginClaims(claims{"iss": fmt.Sprintf("https://%d.example", i)}))))
		require.Error(err)
	}
	require.LessOrEqual(strings.Count(logs.String(), "\n"), maxLoggedRefusals+1)

	logs.Reset()
	_, err = a.authenticate(withToken(newToken(t, key1, claims{"hd": "example.com"})))
	require.NoError(err)
	require.Empty(logs.String())
}

func TestAgentIssuer(t *testing.T) {
	const pools = "/locations/global/workloadIdentityPools/"
	for trustDomain, want := range map[string]string{
		testTrustDomain:                              testAgentIssuer,
		"agents.global.proj-9.system.id.goog":        "https://sts.googleapis.com/v1/projects/9" + pools + "agents.global.proj-9.system.id.goog",
		"agents.global.project-9.system.id.goog":     "https://sts.googleapis.com/v1/projects/9" + pools + "agents.global.project-9.system.id.goog",
		"":                                           "",
		"123":                                        "",
		"agents.global.org-.system.id.goog":          "",
		"agents.global.org-1/x.system.id.goog":       "",
		"agents.global.folder-1.system.id.goog":      "",
		"agents.global.org-1.system.id.goog\n":       "",
		"agents.global.org-1.system.id.goog.example": "",
		"spiffe://" + testTrustDomain:                "",
	} {
		got, err := agentIssuer(trustDomain)
		require.Equal(t, want, got, "%q", trustDomain)
		require.Equal(t, want == "", err != nil, "%q", trustDomain)
		require.Equal(t, err, CheckAgentTrustDomain(trustDomain))
	}
}

func TestParseLoginServices(t *testing.T) {
	const valid = "issuer=https://login.example.com/t,client-id=abfs,domain=Example.com"
	got, err := ParseLoginServices([]string{valid + ",domain=example.org", "domain=example.com,client-id=a=b,issuer=https://new.example.com/"})
	require.NoError(t, err)
	require.Equal(t, []LoginService{
		{Issuer: "https://login.example.com/t", ClientID: "abfs", Domains: []string{"example.com", "example.org"}},
		{Issuer: "https://new.example.com/", ClientID: "a=b", Domains: []string{"example.com"}},
	}, got)

	for _, tc := range []struct {
		name, wantErr string
		values        []string
	}{
		{"empty", "unknown setting", []string{""}},
		{"no issuer", "issuer is missing", []string{"client-id=abfs,domain=example.com"}},
		{"no client ID", "client-id is missing", []string{"issuer=https://a.example,domain=example.com"}},
		{"no domain", "domain is missing", []string{"issuer=https://a.example,client-id=abfs"}},
		{"empty client ID", "client-id is empty", []string{"issuer=https://a.example,client-id=,domain=example.com"}},
		{"misspelled", `unknown setting "clientid=abfs"`, []string{"issuer=https://a.example,clientid=abfs,domain=example.com"}},
		{"space", `unknown setting " domain=example.com"`, []string{"issuer=https://a.example,client-id=abfs, domain=example.com"}},
		{"two client IDs", "client-id is set twice", []string{valid + ",client-id=other"}},
		{"empty domain", "is not a domain", []string{valid + ",domain="}},
		{"pattern", "is not a domain", []string{valid + ",domain=*.example.com"}},
		{"email", "is not a domain", []string{valid + ",domain=kim@example.com"}},
		{"issuer twice", "is set twice", []string{valid, valid}},
		{"no TLS", "is not an https URL", []string{"issuer=http://a.example,client-id=abfs,domain=example.com"}},
		{"no scheme", "is not an https URL", []string{"issuer=a.example,client-id=abfs,domain=example.com"}},
		{"query", "more than a host and a path", []string{"issuer=https://a.example?x=y,client-id=abfs,domain=example.com"}},
		{"user", "more than a host and a path", []string{"issuer=https://u@a.example,client-id=abfs,domain=example.com"}},
		{"Google", "--auth-audience", []string{"issuer=https://accounts.google.com,client-id=abfs,domain=example.com"}},
		{"Google without scheme", "--auth-audience", []string{"issuer=accounts.google.com,client-id=abfs,domain=example.com"}},
		{"Google in capitals", "--auth-audience", []string{"issuer=https://Accounts.Google.com/,client-id=abfs,domain=example.com"}},
		{"agents", "--auth-agent-trust-domain", []string{"issuer=" + testAgentIssuer + ",client-id=abfs,domain=example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseLoginServices(tc.values)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
