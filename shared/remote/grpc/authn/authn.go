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

// Package authn checks the Google ID tokens that clients send to an ABFS gRPC server.
package authn

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jellydator/ttlcache/v3"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote"
)

const (
	// go-oidc also accepts the form without https://, which Google uses in some tokens.
	googleIssuer = "https://accounts.google.com"

	// anyAudience accepts a token whatever service it was made for.
	anyAudience = "*"

	// clockSkew is the difference to allow between the clocks of Google and the server.
	clockSkew = time.Minute

	// checkTimeout leaves time for a key fetch that runs into its own timeout.
	checkTimeout = fetchTimeout + 5*time.Second

	// maxTokenSize is several times the size of a Google ID token. gRPC accepts headers of 16 MiB,
	// and the error for an invalid token, which is cached, can contain parts of it.
	maxTokenSize    = 16 << 10
	maxCachedTokens = 10000
	// maxCacheTime limits how long a token is accepted without another check of its signature.
	maxCacheTime = time.Hour
	// invalidCacheTime is short, because a token can become valid when the server clock is fixed.
	invalidCacheTime = 5 * time.Second

	// maxLoggedAudiences bounds the memory and the log, because clients can choose the audience.
	maxLoggedAudiences = 100
)

// CheckAudiences returns an error if a server can't be started with this list of audiences.
func CheckAudiences(audiences []string) error {
	if len(audiences) == 0 {
		return errors.New("no audience is set")
	}
	for _, audience := range audiences {
		if audience == "" || audience != strings.TrimSpace(audience) {
			return fmt.Errorf("audience %q is empty or has spaces around it", audience)
		}
		if audience == anyAudience && len(audiences) > 1 {
			return fmt.Errorf("%q can't be combined with other audiences", anyAudience)
		}
	}
	return nil
}

// Interceptors returns server interceptors that refuse calls without a valid Google ID token for
// one of the audiences, and put its user in the context. The audience "*" accepts every audience.
// Health checks need no token.
func Interceptors(audiences []string) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor, error) {
	if err := CheckAudiences(audiences); err != nil {
		return nil, nil, err
	}
	a := newAuthenticator(audiences, http.DefaultTransport)
	return a.unaryInterceptor, a.streamInterceptor, nil
}

type authenticator struct {
	audiences      []string
	acceptAny      bool
	keys           *keySet
	config         *oidc.Config
	unsignedConfig *oidc.Config

	cache   *ttlcache.Cache[string, checkResult]
	flights singleflight.Group

	mu              sync.Mutex
	loggedAudiences map[string]bool
}

// checkResult is the outcome of a token check. The error is a gRPC status.
type checkResult struct {
	user remote.User
	err  error
}

func newAuthenticator(audiences []string, transport http.RoundTripper) *authenticator {
	config := oidc.Config{
		SupportedSigningAlgs: []string{oidc.RS256},
		// go-oidc can only check for a single audience.
		SkipClientIDCheck: true,
		Now:               func() time.Time { return time.Now().Add(-clockSkew) },
	}
	unsignedConfig := config
	unsignedConfig.InsecureSkipSignatureCheck = true

	a := &authenticator{
		audiences:      slices.Clone(audiences),
		acceptAny:      slices.Contains(audiences, anyAudience),
		keys:           &keySet{transport: &keyTransport{base: transport}},
		config:         &config,
		unsignedConfig: &unsignedConfig,
		// Get ignores expired entries, and the capacity and maxTokenSize limit the memory, so there
		// is no need for the goroutine that removes them.
		cache: ttlcache.New(
			ttlcache.WithCapacity[string, checkResult](maxCachedTokens),
			ttlcache.WithDisableTouchOnHit[string, checkResult](),
		),
		loggedAudiences: make(map[string]bool),
	}
	if a.acceptAny {
		log.Printf("WARNING: accepting tokens that were made for any other service. List the audiences of your clients instead, each accepted one is logged once")
	}
	return a
}

func (a *authenticator) unaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if isHealthCheck(info.FullMethod) {
		return handler(ctx, req)
	}
	ctx, err := a.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (a *authenticator) streamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if isHealthCheck(info.FullMethod) {
		return handler(srv, ss)
	}
	ctx, err := a.authenticate(ss.Context())
	if err != nil {
		return err
	}
	return handler(srv, ServerStreamWithContext(ctx, ss))
}

func isHealthCheck(method string) bool {
	return strings.HasPrefix(method, "/grpc.health.v1.Health/")
}

type contextServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

// ServerStreamWithContext returns the stream with another context, for an interceptor that adds to it.
func ServerStreamWithContext(ctx context.Context, ss grpc.ServerStream) grpc.ServerStream {
	return &contextServerStream{ServerStream: ss, ctx: ctx}
}

// Context implements grpc.ServerStream.
func (s *contextServerStream) Context() context.Context {
	return s.ctx
}

// authenticate returns ctx with the user of the token in its metadata.
func (a *authenticator) authenticate(ctx context.Context) (context.Context, error) {
	token, err := bearerToken(ctx)
	if err != nil {
		return nil, err
	}
	user, err := a.user(ctx, token)
	if err != nil {
		return nil, err
	}
	return remote.NewContextWithUser(ctx, user), nil
}

func bearerToken(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "missing metadata")
	}
	headers := md.Get("authorization")
	if len(headers) == 0 {
		return "", status.Error(codes.Unauthenticated, "missing authorization header")
	}
	token, ok := strings.CutPrefix(headers[0], "Bearer ")
	if !ok {
		return "", status.Error(codes.Unauthenticated, "invalid authorization header format")
	}
	if token == "" {
		return "", status.Error(codes.Unauthenticated, "empty token")
	}
	if len(token) > maxTokenSize {
		return "", status.Errorf(codes.Unauthenticated, "invalid token: larger than %d bytes", maxTokenSize)
	}
	return token, nil
}

// cacheKey is a hash, so that the cache does not hold tokens that someone could use.
func cacheKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return string(sum[:])
}

func (a *authenticator) user(ctx context.Context, token string) (remote.User, error) {
	key := cacheKey(token)
	if item := a.cache.Get(key); item != nil {
		return item.Value().user, item.Value().err
	}

	done := a.flights.DoChan(key, func() (any, error) {
		// Other callers can wait for this check too, so it must not end with the first one.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
		defer cancel()
		return a.check(ctx, token), nil
	})
	select {
	case <-ctx.Done():
		return remote.User{}, status.FromContextError(ctx.Err()).Err()
	case r := <-done:
		res := r.Val.(checkResult)
		return res.user, res.err
	}
}

// check verifies the token and caches the result.
func (a *authenticator) check(ctx context.Context, token string) checkResult {
	idToken, user, err := a.verify(ctx, token)
	var fetchErr *keyFetchError
	if errors.As(err, &fetchErr) {
		// The reason is in the server log.
		return checkResult{err: status.Error(codes.Unavailable, "identity provider unavailable: the server can't fetch the keys to check the token")}
	}

	res, ttl := checkResult{err: err}, invalidCacheTime
	if err == nil {
		res.user = user
		ttl = min(time.Until(idToken.Expiry), maxCacheTime)
	}
	// An entry with a TTL of zero or less would never expire.
	if ttl > 0 {
		a.cache.Set(cacheKey(token), res, ttl)
	}
	return res
}

// verify returns a valid token and its user. The error is a *keyFetchError if the signature can't be
// checked now, otherwise a gRPC status.
func (a *authenticator) verify(ctx context.Context, token string) (*oidc.IDToken, remote.User, error) {
	keys := &callKeySet{keys: a.keys}
	idToken, err := a.verifyClaims(ctx, token, keys, a.config)
	if keys.fetchErr != nil {
		// The token can't be accepted now, but it can still be invalid for another reason.
		if _, err = a.verifyClaims(ctx, token, nil, a.unsignedConfig); err == nil {
			return nil, remote.User{}, keys.fetchErr
		}
	}
	if err != nil {
		return nil, remote.User{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}

	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, remote.User{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}
	email, _ := claims["email"].(string)
	if email == "" {
		return nil, remote.User{}, status.Error(codes.Unauthenticated, "missing email claim in token")
	}
	if verified, _ := claims["email_verified"].(bool); !verified {
		return nil, remote.User{}, status.Errorf(codes.Unauthenticated, "email %q is not verified", email)
	}
	hostedDomain, _ := claims["hd"].(string)

	if a.acceptAny {
		a.logAudiences(idToken.Audience)
	}
	return idToken, remote.User{Email: email, Subject: idToken.Subject, HostedDomain: hostedDomain}, nil
}

func (a *authenticator) verifyClaims(ctx context.Context, token string, keys oidc.KeySet, config *oidc.Config) (*oidc.IDToken, error) {
	idToken, err := oidc.NewVerifier(googleIssuer, keys, config).Verify(ctx, token)
	if err != nil {
		return nil, err
	}
	if idToken.IssuedAt.IsZero() {
		return nil, errors.New("missing iat claim")
	}
	if ahead := time.Until(idToken.IssuedAt); ahead > clockSkew {
		return nil, fmt.Errorf("token was issued %s in the future, check the server clock", ahead.Round(time.Second))
	}
	if !a.acceptAny && !slices.ContainsFunc(idToken.Audience, func(audience string) bool {
		return slices.Contains(a.audiences, audience)
	}) {
		return nil, fmt.Errorf("the server does not accept the audience %q", idToken.Audience)
	}
	return idToken, nil
}

func (a *authenticator) logAudiences(audiences []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, audience := range audiences {
		if a.loggedAudiences[audience] || len(a.loggedAudiences) >= maxLoggedAudiences {
			continue
		}
		a.loggedAudiences[audience] = true
		log.Printf("Accepted a token with the audience %q", audience)
		if len(a.loggedAudiences) == maxLoggedAudiences {
			log.Printf("WARNING: not logging any more audiences after %d different ones", maxLoggedAudiences)
		}
	}
}
