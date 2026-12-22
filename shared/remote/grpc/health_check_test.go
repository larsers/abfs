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

package grpc

import (
	"bytes"
	"context"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote/servers/auth"
)

type mockTokenSource struct{}

func (m mockTokenSource) Token(ctx context.Context) (*oauth2.Token, error) {
	return &oauth2.Token{
		AccessToken: "mock-token",
		TokenType:   "Bearer",
	}, nil
}

func TestGrpcDialHealthy_DisableTLS(t *testing.T) {
	// 1. Start a local non-TLS gRPC server with Health service
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	s := grpc.NewServer()
	hs := health.NewServer()
	serviceName := "test-service"
	hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)

	go func() {
		_ = s.Serve(lis)
	}()
	defer s.GracefulStop()

	// 2. Try to connect with TokenSource and DisableTLS: true (should succeed)
	opts := &GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		TokenSource:      mockTokenSource{},
		DisableTLS:       true,
	}

	conn, err := GrpcDialHealthy(opts)
	require.NoError(t, err)
	require.NotNil(t, conn)
	require.NoError(t, conn.Close())

	// 3. Try to connect with TokenSource and DisableTLS: false (should fail because server is non-TLS)
	optsFail := &GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		TokenSource:      mockTokenSource{},
		DisableTLS:       false,
	}

	_, err = GrpcDialHealthy(optsFail)
	require.Error(t, err)
}

type tokenSourceFunc func(ctx context.Context) (*oauth2.Token, error)

func (f tokenSourceFunc) Token(ctx context.Context) (*oauth2.Token, error) {
	return f(ctx)
}

func TestGrpcDialHealthy_TokenErrors(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(s, health.NewServer())
	go func() {
		_ = s.Serve(lis)
	}()
	defer s.Stop()

	for _, tt := range []struct {
		name string
		// errs are the results of the first calls for a token.
		errs  []error
		calls int
		code  codes.Code
	}{
		{name: "outage", errs: []error{status.Error(codes.Unavailable, "no network"), status.Error(codes.Unavailable, "no network")}, calls: 3},
		{name: "login ended", errs: []error{status.Error(codes.Unauthenticated, "login ended")}, calls: 1, code: codes.Unauthenticated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			conn, err := GrpcDialHealthy(&GrpcDialOpts{
				Address:          lis.Addr().String(),
				BytesStatHandler: mockBytesStatHandler{},
				TokenSource: tokenSourceFunc(func(ctx context.Context) (*oauth2.Token, error) {
					calls++
					if calls == 1 {
						// The first token can take longer than the health check.
						_, limited := ctx.Deadline()
						require.False(t, limited)
					}
					if calls <= len(tt.errs) {
						return nil, tt.errs[calls-1]
					}
					return &oauth2.Token{AccessToken: "mock-token"}, nil
				}),
				RetryPolicy: `{"methodConfig": [{"name": [{}], "retryPolicy": {"maxAttempts": 5, "initialBackoff": "0.001s",
					"maxBackoff": "0.001s", "backoffMultiplier": 1, "retryableStatusCodes": ["UNAVAILABLE"]}}]}`,
				DisableTLS: true,
			})
			require.Equal(t, tt.calls, calls)
			require.Equal(t, tt.code, status.Code(err))
			if tt.code != codes.OK {
				require.ErrorContains(t, err, "login ended")
				return
			}
			require.NoError(t, conn.Close())
		})
	}
}

func TestGrpcDialHealthy_TLSWithoutTokenSource(t *testing.T) {
	// 1. Start a local non-TLS gRPC server with Health service
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	s := grpc.NewServer()
	hs := health.NewServer()
	serviceName := "test-service"
	hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)

	go func() {
		_ = s.Serve(lis)
	}()
	defer s.GracefulStop()

	// 2. Try to connect with TokenSource: nil and DisableTLS: false
	// Since the server is non-TLS, the client SHOULD attempt TLS and fail.
	opts := &GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		TokenSource:      nil,
		DisableTLS:       false,
	}

	_, err = GrpcDialHealthy(opts)
	require.Error(t, err, "expected connection to fail because client uses TLS but server is non-TLS")
}

type mockBytesStatHandler struct{}

func (m mockBytesStatHandler) AddBytesSent(int64)     {}
func (m mockBytesStatHandler) AddBytesReceived(int64) {}

// flipHealthServer reports NOT_SERVING for its first notServing checks, then SERVING.
type flipHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer
	notServing int32
	checks     atomic.Int32
}

func (f *flipHealthServer) Check(ctx context.Context, req *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	if f.checks.Add(1) <= f.notServing {
		return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_NOT_SERVING}, nil
	}
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

func dialFlipHealthServer(t *testing.T, notServing int32) (*flipHealthServer, error) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	hs := &flipHealthServer{notServing: notServing}
	grpc_health_v1.RegisterHealthServer(s, hs)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)

	conn, err := GrpcDialHealthy(&GrpcDialOpts{
		ServiceName:      "test-service",
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		DisableTLS:       true,
	})
	if err == nil {
		require.NoError(t, conn.Close())
	}
	return hs, err
}

func TestGrpcDialHealthy_RetriesNotServing(t *testing.T) {
	_, err := dialFlipHealthServer(t, 2)
	require.NoError(t, err)
}

func TestGrpcDialHealthy_NotServingPastTimeout(t *testing.T) {
	defer func(d time.Duration) { connectHealthTimeout = d }(connectHealthTimeout)
	connectHealthTimeout = 3 * time.Second

	start := time.Now()
	hs, err := dialFlipHealthServer(t, 1000)
	require.ErrorContains(t, err, "not healthy, status was NOT_SERVING")
	require.Less(t, time.Since(start), connectHealthTimeout+time.Second)
	require.Greater(t, hs.checks.Load(), int32(1))
}

func TestGrpcDialHealthy_PlaintextTokenWarning(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	plaintextTokenWarning = sync.Once{}

	dial := func(address string, ts auth.TokenSource, disableTLS bool) {
		conn, err := GrpcDialHealthy(&GrpcDialOpts{
			Address:          address,
			BytesStatHandler: mockBytesStatHandler{},
			TokenSource:      ts,
			DisableTLS:       disableTLS,
			SkipHealthCheck:  true,
		})
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}

	dial("localhost:1", mockTokenSource{}, true)
	dial("127.0.0.1:1", mockTokenSource{}, true)
	dial("[::1]:1", mockTokenSource{}, true)
	dial(":1", mockTokenSource{}, true)
	dial("unix:///tmp/abfs.sock", mockTokenSource{}, true)
	dial("abfs.example:1", nil, true)
	dial("abfs.example:1", mockTokenSource{}, false)
	require.Empty(t, buf.String())

	dial("abfs.example:1", mockTokenSource{}, true)
	dial("dns:///abfs.example:1", mockTokenSource{}, true)
	require.Equal(t, 1, bytes.Count(buf.Bytes(), []byte("without TLS")), buf.String())
}
