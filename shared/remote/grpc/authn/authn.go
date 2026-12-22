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

// Package authn checks the ID tokens that clients send to an ABFS gRPC server.
package authn

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jellydator/ttlcache/v3"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/loglimit"
	"github.com/google/abfs/shared/remote"
)

const (
	// go-oidc also accepts the form without https://, which Google uses in some tokens.
	googleIssuer = "https://accounts.google.com"

	// anyAudience accepts a token whatever service it was made for.
	anyAudience = "*"

	// clockSkew is the difference to allow between the clocks of an identity provider and the server.
	clockSkew = time.Minute

	// checkTimeout leaves time for three fetches that run into their own timeout.
	checkTimeout = 3*fetchTimeout + 5*time.Second

	// maxTokenSize is several times the size of a usual ID token. gRPC accepts headers of 16 MiB,
	// and the error for an invalid token, which is cached, can contain parts of it.
	maxTokenSize    = 16 << 10
	maxCachedTokens = 10000
	// maxCacheTime limits how long a token is accepted without another check of its signature.
	maxCacheTime = time.Hour
	// invalidCacheTime is short, because a token can become valid when the server clock is fixed.
	invalidCacheTime = 5 * time.Second

	// maxLoggedAudiences bounds the memory and the log, because clients can choose the audience.
	maxLoggedAudiences = 100
	// maxLoggedRefusals and maxReasonSize do the same for refused logins. The reason can have parts of
	// the token, and the cache keeps it.
	maxLoggedRefusals = 100
	maxReasonSize     = 500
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

// Options say which tokens a server accepts. Google accounts are always among them.
type Options struct {
	// Audiences are the audiences to accept in the tokens of Google accounts and agents. "*" accepts
	// every audience.
	Audiences []string
	// AgentTrustDomain is the trust domain of the Google Cloud agents to accept. Empty accepts none.
	AgentTrustDomain string
	LoginServices    []LoginService
}

// Interceptors returns server interceptors that refuse calls without a valid ID token, and put its user
// in the context. Health checks need no token.
func Interceptors(o Options) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor, error) {
	if err := CheckAudiences(o.Audiences); err != nil {
		return nil, nil, err
	}
	a := newAuthenticator(o.Audiences, http.DefaultTransport)
	if o.AgentTrustDomain != "" {
		if err := a.addAgents(o.AgentTrustDomain, http.DefaultTransport); err != nil {
			return nil, nil, err
		}
	}
	for _, service := range o.LoginServices {
		a.addLoginService(service, http.DefaultTransport)
		// If users have tokens of another issuer, the log of refused logins has the other value.
		log.Printf("Accepting users of the login service %s with an email in %s", service.Issuer, strings.Join(service.Domains, ", "))
	}
	return a.unaryInterceptor, a.streamInterceptor, nil
}

type authenticator struct {
	audiences []string
	acceptAny bool
	// issuers has who can sign tokens, by their iss claim.
	issuers map[string]*issuer
	// companyDomains are the email domains of company login services.
	companyDomains map[string]bool

	cache    *ttlcache.Cache[string, checkResult]
	flights  singleflight.Group
	refusals *loglimit.Log

	mu              sync.Mutex
	loggedAudiences map[string]bool
}

// checkResult is the outcome of a token check. The error is a gRPC status.
type checkResult struct {
	user remote.User
	err  error
}

func newAuthenticator(audiences []string, transport http.RoundTripper) *authenticator {
	a := &authenticator{
		audiences:      slices.Clone(audiences),
		acceptAny:      slices.Contains(audiences, anyAudience),
		issuers:        make(map[string]*issuer),
		companyDomains: make(map[string]bool),
		refusals:       loglimit.New(maxLoggedRefusals, "refused for other reasons or from other addresses"),
		// Get ignores expired entries, and the capacity and maxTokenSize limit the memory, so there
		// is no need for the goroutine that removes them.
		cache: ttlcache.New(
			ttlcache.WithCapacity[string, checkResult](maxCachedTokens),
			ttlcache.WithDisableTouchOnHit[string, checkResult](),
		),
		loggedAudiences: make(map[string]bool),
	}
	google := &issuer{
		url:       googleIssuer,
		audiences: a.audiences,
		acceptAny: a.acceptAny,
		keys:      newKeySet(googleIssuer, fixedMetadata(googleKeysURL, oidc.RS256), transport, oidc.RS256),
		user:      a.googleUser,
	}
	a.issuers[googleIssuer] = google
	a.issuers[strings.TrimPrefix(googleIssuer, "https://")] = google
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
	var user remote.User
	if err == nil {
		user, err = a.user(ctx, token)
	}
	if status.Code(err) == codes.Unauthenticated {
		a.logRefusal(ctx, err)
	}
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
	if errors.As(err, &fetchErr) && isConfigError(fetchErr) {
		// Clients retry during an outage, and that would not help here.
		err = status.Error(codes.Unauthenticated, "the server can't use the login service that issued the token, its administrator finds the reason in the server log")
	} else if fetchErr != nil {
		// The reason is in the server log.
		return checkResult{err: status.Error(codes.Unavailable, "identity provider unavailable: the server can't fetch the keys to check the token")}
	}

	res, ttl := checkResult{err: shortenReason(err)}, invalidCacheTime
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
	i, err := a.issuerOf(token)
	if err != nil {
		return nil, remote.User{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}
	idToken, err := i.verify(ctx, token)
	var fetchErr *keyFetchError
	if errors.As(err, &fetchErr) {
		return nil, remote.User{}, fetchErr
	}
	if err != nil {
		return nil, remote.User{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}

	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, remote.User{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}
	user, err := i.user(idToken, claims)
	if err != nil {
		return nil, remote.User{}, status.Error(codes.Unauthenticated, err.Error())
	}
	user.Subject = idToken.Subject
	user.Issuer = i.url

	if i.acceptAny {
		a.logAudiences(idToken.Audience)
	}
	return idToken, user, nil
}

// shortenReason limits the message of a gRPC status, and keeps its code and details.
func shortenReason(err error) error {
	s := status.Convert(err)
	message := s.Message()
	if len(message) <= maxReasonSize {
		return err
	}
	end := maxReasonSize
	for end > 0 && !utf8.RuneStart(message[end]) {
		end--
	}
	p := s.Proto()
	p.Message = message[:end] + "..."
	return status.ErrorProto(p)
}

// logRefusal logs why a login was refused. The reason has parts of the token that anyone can make up,
// but never a signature.
func (a *authenticator) logRefusal(ctx context.Context, err error) {
	from := "an unknown address"
	if p, ok := peer.FromContext(ctx); ok {
		from = p.Addr.String()
		if host, _, err := net.SplitHostPort(from); err == nil {
			from = host
		}
	}
	reason := status.Convert(err).Message()
	reason = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, reason)
	a.refusals.Add(fmt.Sprintf("refused from %s: %s", from, reason), fmt.Sprintf("Refused a login from %s: %s", from, reason))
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
