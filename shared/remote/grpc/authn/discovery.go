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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/sync/singleflight"
)

// configError is a mistake in the settings of the server or of a login service, which does not go away
// like an outage.
type configError struct {
	text string
}

// Error implements error.
func (e *configError) Error() string {
	return e.text
}

func isConfigError(err *keyFetchError) bool {
	var configErr *configError
	return err != nil && errors.As(err, &configErr)
}

// discovery reads where the keys of a company login service are, when the first token needs them. The
// server must start while the service is away.
type discovery struct {
	issuer    string
	transport *keyTransport
	flights   singleflight.Group

	mu       sync.Mutex
	metadata providerMetadata
	created  time.Time
}

func newDiscovery(issuer string, base http.RoundTripper) *discovery {
	return &discovery{issuer: issuer, transport: &keyTransport{
		base: base,
		what: "configuration of " + issuer,
		check: func(body []byte) error {
			_, err := parseDiscovery(issuer, body)
			return err
		},
	}}
}

func (d *discovery) get(ctx context.Context) (providerMetadata, error) {
	d.mu.Lock()
	metadata, recent := d.metadata, !d.created.IsZero() && time.Since(d.created) < keySetLifetime
	d.mu.Unlock()
	if recent {
		return metadata, nil
	}
	return d.read(ctx)
}

// readAgain is for a token that does not fit the current document. The limit on fetches holds here too.
func (d *discovery) readAgain(ctx context.Context) (providerMetadata, error) {
	metadata, err := d.read(ctx)
	if err != nil {
		return providerMetadata{}, err
	}
	if err := d.transport.lastError(); err != nil {
		// This is the previous document, which stays in use for other tokens.
		return providerMetadata{}, err
	}
	return metadata, nil
}

func (d *discovery) read(ctx context.Context) (providerMetadata, error) {
	done := d.flights.DoChan("", func() (any, error) { return d.fetch() })
	select {
	case <-ctx.Done():
		return providerMetadata{}, &keyFetchError{d.transport.what, ctx.Err()}
	case r := <-done:
		if r.Err != nil {
			return providerMetadata{}, r.Err
		}
		return r.Val.(providerMetadata), nil
	}
}

func (d *discovery) fetch() (providerMetadata, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimSuffix(d.issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return providerMetadata{}, &keyFetchError{d.transport.what, err}
	}
	body, err := d.transport.get(req)
	if err != nil {
		return providerMetadata{}, err
	}
	metadata, err := parseDiscovery(d.issuer, body)
	if err != nil {
		return providerMetadata{}, &keyFetchError{d.transport.what, err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.created = time.Now()
	metadata.read = d.created
	d.metadata = metadata
	return metadata, nil
}

func parseDiscovery(issuer string, body []byte) (providerMetadata, error) {
	var document struct {
		Issuer  string   `json:"issuer"`
		KeysURL string   `json:"jwks_uri"`
		Algs    []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return providerMetadata{}, fmt.Errorf("invalid response: %w", err)
	}
	if document.Issuer != issuer {
		return providerMetadata{}, &configError{fmt.Sprintf("--auth-oidc has the issuer %q, but the login service calls itself %q", issuer, document.Issuer)}
	}
	if u, err := url.Parse(document.KeysURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return providerMetadata{}, &configError{fmt.Sprintf("the address of its keys is not an https URL: %q", document.KeysURL)}
	}
	if len(document.Algs) == 0 {
		// Every provider must support this one.
		document.Algs = []string{oidc.RS256}
	}
	// goOIDCAlgs has no "none" and no algorithm with a shared secret.
	algs := slices.DeleteFunc(document.Algs, func(alg string) bool { return !slices.Contains(goOIDCAlgs, alg) })
	if len(algs) == 0 {
		return providerMetadata{}, &configError{"it signs with none of the supported algorithms " + strings.Join(goOIDCAlgs, ", ")}
	}
	return providerMetadata{keysURL: document.KeysURL, algs: algs}, nil
}
