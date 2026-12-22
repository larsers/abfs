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
	"crypto/ed25519"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
)

const (
	googleKeysURL = "https://www.googleapis.com/oauth2/v3/certs"

	fetchTimeout = 10 * time.Second
	// fetchInterval is the minimum time between two fetches. Without it, every token with an
	// unknown key ID would cause one.
	fetchInterval = 30 * time.Second
	// retryInterval replaces fetchInterval while there are no keys to use, so that one failed
	// fetch does not keep all clients out for long.
	retryInterval = 2 * time.Second
	// maxKeyBytes is far more than the few kilobytes of a real response.
	maxKeyBytes = 1 << 20

	// keySetLifetime is how long keys are used before they are fetched again.
	keySetLifetime = time.Hour
	// maxKeyAge is the age up to which old keys replace a failed fetch. They are then used for
	// another keySetLifetime.
	maxKeyAge = 6 * time.Hour
)

// keyFetchError means that the signing keys of an identity provider are not available.
type keyFetchError struct {
	what string
	err  error
}

// Error implements error.
func (e *keyFetchError) Error() string {
	return fmt.Sprintf("failed to fetch the %s: %v", e.what, e.err)
}

// Unwrap returns the reason of the failure.
func (e *keyFetchError) Unwrap() error {
	return e.err
}

// providerMetadata says how to check the signatures of an identity provider.
type providerMetadata struct {
	keysURL string
	algs    []string
	// read is when the metadata was read. It is zero if the metadata is fixed.
	read time.Time
}

func (m providerMetadata) equal(other providerMetadata) bool {
	return m.keysURL == other.keysURL && slices.Equal(m.algs, other.algs)
}

// fixedMetadata is for a provider whose metadata is known without a request.
func fixedMetadata(keysURL string, algs ...string) func(context.Context) (providerMetadata, error) {
	return func(context.Context) (providerMetadata, error) {
		return providerMetadata{keysURL: keysURL, algs: algs}, nil
	}
}

// keySet holds the current signing keys of one identity provider. oidc.RemoteKeySet uses a key until it
// meets one that it does not know, so it is replaced regularly to forget the keys that were withdrawn.
type keySet struct {
	// metadata returns a *keyFetchError if it can't get the metadata now.
	metadata func(context.Context) (providerMetadata, error)

	mu        sync.Mutex
	transport *keyTransport
	remote    *oidc.RemoteKeySet
	// used is the metadata that remote was made for.
	used    providerMetadata
	created time.Time
}

func newKeySet(issuer string, metadata func(context.Context) (providerMetadata, error), base http.RoundTripper, algs ...string) *keySet {
	return &keySet{metadata: metadata, transport: &keyTransport{
		base:  base,
		what:  "signing keys of " + issuer,
		check: func(body []byte) error { return checkKeys(body, algs...) },
	}}
}

// current returns the keys to use, and the transport that fetches them. A call that still has older
// metadata than another one gets the keys of the newer metadata.
func (k *keySet) current(metadata providerMetadata) (*oidc.RemoteKeySet, *keyTransport) {
	k.mu.Lock()
	defer k.mu.Unlock()
	changed := k.remote != nil && !metadata.equal(k.used) && metadata.read.After(k.used.read)
	if changed {
		k.transport = k.transport.next()
	}
	if k.remote == nil || changed {
		k.used = metadata
	}
	if k.remote == nil || changed || time.Since(k.created) >= keySetLifetime {
		ctx := oidc.ClientContext(context.Background(), &http.Client{Transport: k.transport})
		k.remote = oidc.NewRemoteKeySet(ctx, k.used.keysURL)
		k.created = time.Now()
	}
	return k.remote, k.transport
}

// callKeySet is the key set of a single oidc.IDTokenVerifier.Verify call. Verify does not wrap
// the error of the key set, so the caller finds it here.
type callKeySet struct {
	keys     *keySet
	metadata providerMetadata
	// fetchErr is set if the signature could not be verified, and the reason may be that the
	// keys are missing or old.
	fetchErr *keyFetchError
}

var _ oidc.KeySet = (*callKeySet)(nil)

// VerifySignature implements oidc.KeySet.
func (c *callKeySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	keys, transport := c.keys.current(c.metadata)
	payload, err := keys.VerifySignature(ctx, jwt)
	if err == nil {
		return payload, nil
	}
	c.fetchErr = transport.lastError()
	// RemoteKeySet wraps the errors of getting the keys, such as a key that it can't decode. The
	// error for a wrong signature has nothing to unwrap.
	if c.fetchErr == nil && errors.Unwrap(err) != nil {
		c.fetchErr = &keyFetchError{transport.what, err}
	}
	return nil, err
}

// keyTransport fetches the signing keys for oidc.RemoteKeySet, or the document that says where they are.
// It limits the fetches, and answers with the last good response if one fails.
type keyTransport struct {
	base http.RoundTripper
	// what is the name of the response in the log.
	what string
	// check returns an error if the response can't be used.
	check func(body []byte) error

	// mu is held during a fetch, so that there is only one at a time.
	mu        sync.Mutex
	attempted time.Time
	err       *keyFetchError
	body      []byte
	fetched   time.Time
}

// next returns a transport for changed metadata. It can fetch at once, and until that succeeds, it has
// the last good response of t.
func (t *keyTransport) next() *keyTransport {
	t.mu.Lock()
	defer t.mu.Unlock()
	return &keyTransport{base: t.base, what: t.what, check: t.check, body: t.body, fetched: t.fetched}
}

// RoundTrip implements http.RoundTripper.
func (t *keyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := t.get(req)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

func (t *keyTransport) get(req *http.Request) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	interval := fetchInterval
	if !t.hasRecentKeys() && !isConfigError(t.err) {
		interval = retryInterval
	}
	if t.attempted.IsZero() || time.Since(t.attempted) >= interval {
		t.attempted = time.Now()
		t.refresh(req)
	}
	if t.err != nil && !t.hasRecentKeys() {
		return nil, t.err
	}
	return t.body, nil
}

func (t *keyTransport) refresh(req *http.Request) {
	body, err := t.fetch(req)
	if err != nil {
		t.err = &keyFetchError{t.what, err}
		if t.hasRecentKeys() {
			log.Printf("WARNING: %v, still using the keys from %s", t.err, t.fetched.Format(time.RFC3339))
		} else {
			log.Printf("WARNING: %v, refusing tokens that are not cached", t.err)
		}
		return
	}
	t.err = nil
	t.body = body
	t.fetched = time.Now()
}

func (t *keyTransport) hasRecentKeys() bool {
	return t.body != nil && time.Since(t.fetched) < maxKeyAge
}

func (t *keyTransport) fetch(req *http.Request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(req.Context(), fetchTimeout)
	defer cancel()
	resp, err := t.base.RoundTrip(req.Clone(ctx))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read the response: %w", err)
	}
	if len(body) > maxKeyBytes {
		return nil, fmt.Errorf("response is larger than %d bytes", maxKeyBytes)
	}
	if err := t.check(body); err != nil {
		return nil, err
	}
	return body, nil
}

// goOIDCAlgs are the algorithms of the keys that go-oidc decodes.
var goOIDCAlgs = []string{
	oidc.RS256, oidc.RS384, oidc.RS512, oidc.ES256, oidc.ES384, oidc.ES512, oidc.PS256, oidc.PS384, oidc.PS512, oidc.EdDSA,
}

// checkKeys returns an error if go-oidc can't decode the response, or finds no key in it for one of the
// algorithms. It decodes the keys as go-oidc does: a key with an algorithm or a type that go-jose does
// not support is skipped, so that a provider can add one, and any other key that is wrong is an error.
func checkKeys(body []byte, algs ...string) error {
	var response struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("invalid response: %w", err)
	}
	usable := false
	for _, raw := range response.Keys {
		var header struct {
			Alg string `json:"alg"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return fmt.Errorf("invalid response: %w", err)
		}
		if header.Alg != "" && !slices.Contains(goOIDCAlgs, header.Alg) {
			continue
		}
		var key jose.JSONWebKey
		if err := json.Unmarshal(raw, &key); errors.Is(err, jose.ErrUnsupportedKeyType) {
			continue
		} else if err != nil {
			return fmt.Errorf("invalid response: %w", err)
		}
		usable = usable || slices.ContainsFunc(algs, func(alg string) bool {
			return (header.Alg == "" || header.Alg == alg) && isKeyFor(alg, key.Key)
		})
	}
	if !usable {
		return fmt.Errorf("response has no %s key", strings.Join(algs, " or "))
	}
	return nil
}

func isKeyFor(alg string, key any) bool {
	switch key.(type) {
	case *rsa.PublicKey:
		return strings.HasPrefix(alg, "RS") || strings.HasPrefix(alg, "PS")
	case *ecdsa.PublicKey:
		return strings.HasPrefix(alg, "ES")
	case ed25519.PublicKey:
		return alg == oidc.EdDSA
	}
	return false
}

// lastError returns the error of the last fetch, or nil if it succeeded.
func (t *keyTransport) lastError() *keyFetchError {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}
