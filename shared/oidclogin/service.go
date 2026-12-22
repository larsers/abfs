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
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	requestTimeout = 10 * time.Second
	maxErrorLength = 200
)

// Service is a login service whose discovery document was read and checked.
type Service struct {
	Issuer   string
	AuthURL  string
	TokenURL string

	provider *oidc.Provider
}

// Claims has what ABFS uses of an ID token.
type Claims struct {
	Subject string
	Email   string
	Nonce   string
	Expiry  time.Time
}

// HTTPClient returns the client for all requests to a login service. It follows no redirect.
func HTTPClient() *http.Client {
	return &http.Client{
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Discover reads the discovery document of an issuer.
func Discover(ctx context.Context, issuer string) (*Service, error) {
	if !isHTTPS(issuer) {
		return nil, fmt.Errorf("the issuer %q is not an https URL", issuer)
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, HTTPClient()), issuer)
	var mismatch *oidc.IssuerMismatchError
	if errors.As(err, &mismatch) {
		return nil, fmt.Errorf("oidc-issuer is %q, but the login service calls itself %q", issuer, mismatch.Discovered)
	}
	if err != nil {
		// The error can have a whole web page.
		msg, _, _ := strings.Cut(err.Error(), "\n")
		if len(msg) > maxErrorLength {
			msg = msg[:maxErrorLength]
		}
		return nil, fmt.Errorf("failed to read the configuration of the login service: %s", msg)
	}
	var document struct {
		KeysURL string `json:"jwks_uri"`
	}
	if err := provider.Claims(&document); err != nil {
		return nil, fmt.Errorf("failed to read the configuration of the login service: %w", err)
	}
	endpoint := provider.Endpoint()
	for _, address := range []string{endpoint.AuthURL, endpoint.TokenURL, document.KeysURL} {
		if !isHTTPS(address) {
			return nil, fmt.Errorf("the login service names an address that is not an https URL: %q", address)
		}
	}
	return &Service{Issuer: issuer, AuthURL: endpoint.AuthURL, TokenURL: endpoint.TokenURL, provider: provider}, nil
}

func isHTTPS(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// Verify checks signature, issuer, client ID and expiry of an ID token and returns its claims.
func (s *Service) Verify(ctx context.Context, clientID, idToken string) (*Claims, error) {
	token, err := s.provider.Verifier(&oidc.Config{ClientID: clientID}).Verify(ctx, idToken)
	var expired *oidc.TokenExpiredError
	if errors.As(err, &expired) {
		return nil, fmt.Errorf("the new ID token has expired already, check the clock of this machine: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to verify the ID token: %w", err)
	}
	var claims struct {
		Email string `json:"email"`
	}
	if err := token.Claims(&claims); err != nil {
		return nil, fmt.Errorf("failed to read the ID token: %w", err)
	}
	return &Claims{Subject: token.Subject, Email: claims.Email, Nonce: token.Nonce, Expiry: token.Expiry}, nil
}
