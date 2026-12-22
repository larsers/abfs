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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/google/abfs/shared/remote"
)

// issuer checks the tokens of one identity provider.
type issuer struct {
	url       string
	audiences []string
	acceptAny bool
	keys      *keySet
	// readAgain reads the metadata again before it is an hour old. It is nil if the metadata is fixed.
	readAgain func(context.Context) (providerMetadata, error)
	// user returns the user of a token whose signature, issuer, time and audience are right.
	user func(token *oidc.IDToken, claims map[string]any) (remote.User, error)
}

// verify returns a valid token. The error is a *keyFetchError if the signature can't be checked now.
func (i *issuer) verify(ctx context.Context, token string) (*oidc.IDToken, error) {
	var idToken *oidc.IDToken
	metadata, err := i.keys.metadata(ctx)
	hasMetadata := err == nil
	if hasMetadata {
		idToken, err = i.verifyWith(ctx, token, metadata)
	}
	if err == nil {
		return idToken, nil
	}

	var fetchErr *keyFetchError
	isFetchErr := errors.As(err, &fetchErr)
	if !isFetchErr && i.readAgain == nil {
		return nil, err
	}
	unsigned := newConfig(goOIDCAlgs)
	unsigned.InsecureSkipSignatureCheck = true
	if _, claimsErr := i.verifyClaims(ctx, token, nil, unsigned); claimsErr != nil {
		if isFetchErr {
			// The token can't be accepted now, but it is invalid for another reason.
			return nil, claimsErr
		}
		return nil, err
	}
	if !hasMetadata || i.readAgain == nil {
		return nil, err
	}

	// Only the signature or its algorithm is wrong. The provider can have changed its metadata.
	changed, readErr := i.readAgain(ctx)
	if readErr != nil {
		if isFetchErr {
			return nil, err
		}
		return nil, readErr
	}
	if changed.equal(metadata) {
		return nil, err
	}
	return i.verifyWith(ctx, token, changed)
}

func (i *issuer) verifyWith(ctx context.Context, token string, metadata providerMetadata) (*oidc.IDToken, error) {
	keys := &callKeySet{keys: i.keys, metadata: metadata}
	idToken, err := i.verifyClaims(ctx, token, keys, newConfig(metadata.algs))
	if keys.fetchErr != nil {
		return nil, keys.fetchErr
	}
	return idToken, err
}

func newConfig(algs []string) *oidc.Config {
	return &oidc.Config{
		SupportedSigningAlgs: algs,
		// go-oidc can only check for a single audience.
		SkipClientIDCheck: true,
		Now:               func() time.Time { return time.Now().Add(-clockSkew) },
	}
}

func (i *issuer) verifyClaims(ctx context.Context, token string, keys oidc.KeySet, config *oidc.Config) (*oidc.IDToken, error) {
	idToken, err := oidc.NewVerifier(i.url, keys, config).Verify(ctx, token)
	if err != nil {
		return nil, err
	}
	if idToken.IssuedAt.IsZero() {
		return nil, errors.New("missing iat claim")
	}
	if ahead := time.Until(idToken.IssuedAt); ahead > clockSkew {
		return nil, fmt.Errorf("token was issued %s in the future, check the server clock", ahead.Round(time.Second))
	}
	if !i.acceptAny && !slices.ContainsFunc(idToken.Audience, func(audience string) bool {
		return slices.Contains(i.audiences, audience)
	}) {
		return nil, fmt.Errorf("the server does not accept the audience %q", idToken.Audience)
	}
	return idToken, nil
}

// issuerOf returns who has to check the token. The claim is not verified yet, so the issuer checks it
// again. A token without a readable claim goes to Google, for an error that says what is wrong with it.
func (a *authenticator) issuerOf(token string) (*issuer, error) {
	var claims struct {
		Issuer string `json:"iss"`
	}
	if parts := strings.Split(token, "."); len(parts) == 3 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			_ = json.Unmarshal(payload, &claims)
		}
	}
	if claims.Issuer == "" {
		claims.Issuer = googleIssuer
	}
	i, ok := a.issuers[claims.Issuer]
	if !ok {
		return nil, fmt.Errorf("the server does not accept the issuer %q", claims.Issuer)
	}
	return i, nil
}

// googleUser returns the user of a Google ID token.
func (a *authenticator) googleUser(_ *oidc.IDToken, claims map[string]any) (remote.User, error) {
	email, _ := claims["email"].(string)
	if email == "" {
		return remote.User{}, errors.New("missing email claim in token")
	}
	if verified, _ := claims["email_verified"].(bool); !verified {
		return remote.User{}, fmt.Errorf("email %q is not verified", email)
	}
	hostedDomain, _ := claims["hd"].(string)
	domain := strings.ToLower(email[strings.LastIndex(email, "@")+1:])
	if hostedDomain == "" && a.companyDomains[domain] {
		// Someone who left the company can still have a private Google account with the old address. The
		// hosted domain can be another one than that of the email, because it is the primary domain.
		return remote.User{}, fmt.Errorf("the Google account %q does not belong to an organization, use the login service of the company", email)
	}
	return remote.User{Email: email, HostedDomain: hostedDomain}, nil
}

// agentTrustDomain has the forms for an organization and for a project without one. The documentation
// of Google has both forms for a project.
var agentTrustDomain = regexp.MustCompile(`^agents\.global\.(org|proj|project)-([0-9]+)\.system\.id\.goog$`)

// agentIssuer returns the issuer of the agents in a trust domain.
func agentIssuer(trustDomain string) (string, error) {
	m := agentTrustDomain.FindStringSubmatch(trustDomain)
	if m == nil {
		return "", fmt.Errorf("invalid trust domain %q, write agents.global.org-<organization ID>.system.id.goog, or agents.global.proj-<project number>.system.id.goog for a project without an organization", trustDomain)
	}
	parent := "projects"
	if m[1] == "org" {
		parent = "organizations"
	}
	return fmt.Sprintf("https://sts.googleapis.com/v1/%s/%s/locations/global/workloadIdentityPools/%s", parent, m[2], trustDomain), nil
}

// CheckAgentTrustDomain returns an error if the name is not a trust domain of Google Cloud agents.
func CheckAgentTrustDomain(trustDomain string) error {
	_, err := agentIssuer(trustDomain)
	return err
}

// addAgents accepts the agents of a trust domain. A cnf claim in their tokens is ignored, as Google
// allows for a service that does not see the certificate of the agent.
func (a *authenticator) addAgents(trustDomain string, transport http.RoundTripper) error {
	url, err := agentIssuer(trustDomain)
	if err != nil {
		return err
	}
	a.issuers[url] = &issuer{
		url:       url,
		audiences: a.audiences,
		acceptAny: a.acceptAny,
		// Google asks not to rely on RS256 here.
		keys: newKeySet(url, fixedMetadata(url+"/openid/jwks", goOIDCAlgs...), transport, goOIDCAlgs...),
		user: func(token *oidc.IDToken, _ map[string]any) (remote.User, error) {
			if !strings.HasPrefix(token.Subject, "spiffe://"+trustDomain+"/") || !remote.IsSPIFFEID(token.Subject) {
				return remote.User{}, fmt.Errorf("the subject %q is not an agent in the trust domain %q", token.Subject, trustDomain)
			}
			return remote.User{SPIFFEID: token.Subject}, nil
		},
	}
	return nil
}
