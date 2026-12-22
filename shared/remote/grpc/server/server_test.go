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

package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

type mockRemoteCloser struct {
	remote.RemoteProvider
}

func (m mockRemoteCloser) Close() error {
	return nil
}

// keyServer answers the requests of the server for the signing keys of Google.
type keyServer struct {
	oidctest.Server
}

func (s *keyServer) RoundTrip(*http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/keys", nil))
	return rec.Result(), nil
}

const testAudience = "https://abfs.example"

// authServer is a running server that checks tokens.
type authServer struct {
	conn *grpc.ClientConn
	key  *rsa.PrivateKey
}

func newAuthServer(t *testing.T, o *GRPCServerOpts) *authServer {
	t.Helper()
	require := require.New(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(err)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = &keyServer{oidctest.Server{
		PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "key", Algorithm: "RS256"}},
	}}

	o.AuthEnabled = true
	o.AuthAudiences = []string{testAudience}
	s, err := NewGRPCServer(o)
	require.NoError(err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(err)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	return &authServer{conn: conn, key: key}
}

func (s *authServer) token(audience, email, hostedDomain string) string {
	return oidctest.SignIDToken(s.key, "key", "RS256", fmt.Sprintf(
		`{"iss":"https://accounts.google.com","aud":%q,"sub":"test-sub","email":%q,"email_verified":true,"hd":%q,"iat":%d,"exp":%d}`,
		audience, email, hostedDomain, time.Now().Unix(), time.Now().Add(time.Hour).Unix()))
}

func clientContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return metadata.AppendToOutgoingContext(ctx, "client-version", "0.1.2")
}

func withToken(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func TestNewGRPCServer_Auth(t *testing.T) {
	require := require.New(t)
	s := newAuthServer(t, &GRPCServerOpts{Server: mockRemoteCloser{}})
	ctx := clientContext(t)
	withAudience := func(audience string) context.Context {
		return withToken(ctx, s.token(audience, "test@example.com", ""))
	}
	client := pb.NewABFSClient(s.conn)

	_, err := client.WhoAmI(ctx, &pb.WhoAmIRequest{})
	require.Equal(codes.Unauthenticated, status.Code(err), "without a token: %v", err)
	_, err = client.WhoAmI(withAudience("https://other.example"), &pb.WhoAmIRequest{})
	require.Equal(codes.Unauthenticated, status.Code(err), "token for another service: %v", err)
	resp, err := client.WhoAmI(withAudience(testAudience), &pb.WhoAmIRequest{})
	require.NoError(err)
	require.Equal("test@example.com", resp.Email)
	require.Equal("test-sub", resp.Sub)
	_, err = grpc_health_v1.NewHealthClient(s.conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(err)
}

func TestNewGRPCServer_AuthWithoutAudience(t *testing.T) {
	_, err := NewGRPCServer(&GRPCServerOpts{Server: mockRemoteCloser{}, AuthEnabled: true})
	require.ErrorContains(t, err, "no audience is set")
}

func TestNewGRPCServer_OnlyOneTLSFile(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// The files are not read, the server runs without TLS as documented.
	s, err := NewGRPCServer(&GRPCServerOpts{Server: mockRemoteCloser{}, CertFile: "missing.crt"})
	require.NoError(t, err)
	s.Stop()
	require.Contains(t, buf.String(), "running without TLS")

	buf.Reset()
	s, err = NewGRPCServer(&GRPCServerOpts{Server: mockRemoteCloser{}})
	require.NoError(t, err)
	s.Stop()
	require.Empty(t, buf.String())
}

// idleWatch opens a health Watch on addr with a client that pings every 10 s, the most often a
// grpc-go client can, and waits up to wait for the call to end while the server writes nothing.
// It returns the error that ended the call, or nil if the call was still open.
func idleWatch(t *testing.T, addr, service string, wait time.Duration) error {
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 5 * time.Second}),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Watch sends the current status, then nothing until it changes.
	stream, err := grpc_health_v1.NewHealthClient(conn).Watch(ctx, &grpc_health_v1.HealthCheckRequest{Service: service})
	require.NoError(t, err)
	resp, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, resp.Status)

	errc := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		errc <- err
	}()
	select {
	case err := <-errc:
		return err
	case <-time.After(wait):
		return nil
	}
}

func TestNewGRPCServer_KeepalivePings(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s, err := NewGRPCServer(&GRPCServerOpts{Server: &mockRemoteCloser{}})
	require.NoError(t, err)
	go func() {
		_ = s.Serve(lis)
	}()
	defer s.Stop()

	err = idleWatch(t, lis.Addr().String(), pb.ABFS_ServiceDesc.ServiceName, 45*time.Second)
	require.NoError(t, err, "call ended while the server was idle")
}

// TestDefaultKeepalivePolicy shows what a client that pings every 10 s gets from a server
// with grpc-go's default policy, as servers built before NewGRPCServer set one: after
// about 30 to 40 s of server silence on an open call, too_many_pings closes the connection.
func TestDefaultKeepalivePolicy(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus(pb.ABFS_ServiceDesc.ServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)
	go func() {
		_ = s.Serve(lis)
	}()
	defer s.Stop()

	start := time.Now()
	err = idleWatch(t, lis.Addr().String(), pb.ABFS_ServiceDesc.ServiceName, 45*time.Second)
	require.Error(t, err)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Contains(t, err.Error(), "too_many_pings")
	require.Greater(t, time.Since(start), 25*time.Second)
}
