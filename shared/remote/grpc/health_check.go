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
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote/grpc/tlsconf"
	"github.com/google/abfs/shared/remote/servers/auth"
)

func validateServerVersion(header metadata.MD, serverMinVersion string) error {
	serverVersion := "0.0.0"
	if len(header["server-version"]) > 0 {
		serverVersion = header["server-version"][0]
	}
	if semver.Compare("v"+serverVersion, "v"+serverMinVersion) < 0 {
		return fmt.Errorf("server version (%s) is less than minimum supported version (%s)", serverVersion, serverMinVersion)
	}
	return nil
}

func clientMetaInterceptor(serviceName, clientVersion, serverMinVersion string) grpc.UnaryClientInterceptor {
	servicePrefix := "/" + serviceName
	return func(
		ctx context.Context,
		method string,
		req interface{},
		reply interface{},
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		clientMeta := metadata.Pairs("client-version", clientVersion)
		ctx = metadata.NewOutgoingContext(ctx, clientMeta)

		var serverMeta metadata.MD
		opts = append(opts, grpc.Header(&serverMeta))
		err := invoker(ctx, method, req, reply, cc, opts...)
		if err != nil {
			return err
		}
		// Skip version checking the server on health check.
		// Once new server versions are deployed that don't check client version, we can stop sending the client-version (above) on health-checks also.
		if !strings.HasPrefix(method, servicePrefix) {
			return nil
		}
		if err := validateServerVersion(serverMeta, serverMinVersion); err != nil {
			return err
		}
		return nil
	}
}

func clientMetaStreamInterceptor(serviceName, clientVersion, serverMinVersion string) grpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		clientMeta := metadata.Pairs("client-version", clientVersion)
		ctx = metadata.NewOutgoingContext(ctx, clientMeta)

		cs, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}

		// TODO: after all servers are upgraded and sending their version with stream responses, we can enable this version check.
		//
		// // Skip version checking the server on health check.
		// // Once new server versions are deployed that don't check client version, we can stop sending the client-version (above) on health-checks also.
		// servicePrefix := "/" + serviceName
		// if !strings.HasPrefix(method, servicePrefix) {
		// 	return cs, nil
		// }

		// // Wait for header to get server version
		// header, err := cs.Header()
		// if err != nil {
		// 	// If we can't get header, it might be an error or just closed.
		// 	// Usually Header() returns error if the stream fails before headers are received.
		// 	return nil, err
		// }

		// if err := validateServerVersion(header, serverMinVersion); err != nil {
		// 	return nil, err
		// }

		return cs, nil
	}
}

// GrpcDialOpts contains the options for GrpcDialHealthy.
type GrpcDialOpts struct {
	ServiceName      string
	Address          string
	BytesStatHandler BytesStatHandler
	ClientVersion    string
	ServerMinVersion string
	TokenSource      auth.TokenSource
	RootCAFile       string
	// TLSServerName is the name to expect in the server certificate, by default the host in Address.
	TLSServerName   string
	RetryPolicy     string
	DisableTLS      bool
	SkipHealthCheck bool
	// OutageClock, if set, makes calls to the ABFS service wait for an unreachable server.
	OutageClock  *OutageClock
	StatsHandler stats.Handler
}

type tokenSourceCreds struct {
	ts         auth.TokenSource
	requireTLS bool
}

func (t tokenSourceCreds) GetRequestMetadata(ctx context.Context, uri ...string) (map[string]string, error) {
	token, err := t.ts.Token(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"authorization": token.Type() + " " + token.AccessToken,
	}, nil
}

func (t tokenSourceCreds) RequireTransportSecurity() bool {
	return t.requireTLS
}

var plaintextTokenWarning sync.Once

// isLoopback reports whether address is on this host, as with an ssh tunnel.
func isLoopback(address string) bool {
	if strings.HasPrefix(address, "unix:") {
		return true
	}
	host, _, err := net.SplitHostPort(address[strings.LastIndex(address, "/")+1:])
	if err != nil {
		return false
	}
	// gRPC dials localhost if the host is empty.
	return host == "" || host == "localhost" || net.ParseIP(host).IsLoopback()
}

// GrpcDialHealthy is like grpc.Dial but returns error on an unhealthy connection
func GrpcDialHealthy(o *GrpcDialOpts) (*grpc.ClientConn, error) {
	byteCounter := &ByteCounter{o.BytesStatHandler}

	opts := []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(
			clientMetaInterceptor(o.ServiceName, o.ClientVersion, o.ServerMinVersion),
		),
		grpc.WithStreamInterceptor(clientMetaStreamInterceptor(o.ServiceName, o.ClientVersion, o.ServerMinVersion)),
		grpc.WithStatsHandler(byteCounter),
		grpc.WithKeepaliveParams(clientKeepalive),
	}
	if o.StatsHandler != nil {
		opts = append(opts, grpc.WithStatsHandler(o.StatsHandler))
	}

	if o.RetryPolicy != "" {
		opts = append(opts, grpc.WithDefaultServiceConfig(o.RetryPolicy))
	}
	// gRPC's default reconnect backoff grows to 120 s, so after a long outage a client could
	// keep failing calls for minutes after the server is back.
	opts = append(opts, grpc.WithConnectParams(grpc.ConnectParams{
		Backoff: backoff.Config{
			BaseDelay:  time.Second,
			Multiplier: 1.6,
			Jitter:     0.2,
			MaxDelay:   5 * time.Second,
		},
		MinConnectTimeout: 20 * time.Second,
	}))
	if o.OutageClock != nil {
		opts = append(opts, grpc.WithChainUnaryInterceptor(serverWaitInterceptor(o.ServiceName, o.OutageClock)))
	}

	var creds credentials.TransportCredentials
	if o.DisableTLS {
		creds = insecure.NewCredentials()
	} else {
		var err error
		creds, err = tlsconf.ClientCredentials(o.Address, o.RootCAFile, o.TLSServerName)
		if err != nil {
			return nil, err
		}
	}
	opts = append(opts, grpc.WithTransportCredentials(creds))

	if o.TokenSource != nil {
		if o.DisableTLS && !isLoopback(o.Address) {
			plaintextTokenWarning.Do(func() {
				log.Printf("WARNING: sending the auth token to %s without TLS, anyone on the network path can read it", o.Address)
			})
		}
		perRPCAuth := tokenSourceCreds{
			ts:         o.TokenSource,
			requireTLS: !o.DisableTLS,
		}
		opts = append(opts, grpc.WithPerRPCCredentials(perRPCAuth))
	}

	conn, err := grpc.NewClient(o.Address, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to dial address %s: %v", o.Address, err)
	}
	if o.OutageClock != nil {
		o.OutageClock.conn = conn
	}

	if !o.SkipHealthCheck {
		err := waitForLogin(o.TokenSource)
		if err == nil {
			err = connectHealthCheck(conn, o.ServiceName)
		}
		if err != nil {
			if err := conn.Close(); err != nil {
				log.Printf("Failed to close connection manager: %v", err)
			}
			return nil, fmt.Errorf("error during health check: %w", err)
		}
	}

	return conn, nil
}

// waitForLogin gets the first token before the health check, because a login with a credentials program can
// take longer than that. After an outage it returns nil, and the health check tries again.
func waitForLogin(ts auth.TokenSource) error {
	if ts == nil {
		return nil
	}
	_, err := ts.Token(context.Background())
	if status.Code(err) == codes.Unavailable {
		return nil
	}
	return err
}

// connectHealthTimeout bounds the health check at connect, including its repeats.
var connectHealthTimeout = 10 * time.Second

// connectHealthPause is the pause between two health checks at connect.
const connectHealthPause = time.Second

// connectHealthCheck repeats the health check while the server reports NOT_SERVING, up to
// connectHealthTimeout. A server reports it while it drains or while its backend fails. Behind a
// load balancer the next check can reach another replica before the balancer stops routing to
// that one, and a single server may serve again.
func connectHealthCheck(conn *grpc.ClientConn, service string) error {
	ctx, cancel := context.WithTimeout(context.Background(), connectHealthTimeout)
	defer cancel()
	notServing := false
	for {
		status, err := checkHealth(ctx, conn, service)
		if err != nil {
			// A repeat that runs out of time reports the status the server gave before.
			if notServing && ctx.Err() != nil {
				return fmt.Errorf("not healthy, status was %s", grpc_health_v1.HealthCheckResponse_NOT_SERVING)
			}
			return err
		}
		if status == grpc_health_v1.HealthCheckResponse_SERVING {
			return nil
		}
		deadline, _ := ctx.Deadline()
		if status != grpc_health_v1.HealthCheckResponse_NOT_SERVING || time.Until(deadline) <= connectHealthPause {
			return fmt.Errorf("not healthy, status was %s", status)
		}
		notServing = true
		time.Sleep(connectHealthPause)
	}
}

func HealthCheck(conn *grpc.ClientConn, service string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := checkHealth(ctx, conn, service)
	if err != nil {
		return err
	}
	if status != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("not healthy, status was %s", status)
	}
	return nil
}

func checkHealth(ctx context.Context, conn *grpc.ClientConn, service string) (grpc_health_v1.HealthCheckResponse_ServingStatus, error) {
	cli := grpc_health_v1.NewHealthClient(conn)
	req := &grpc_health_v1.HealthCheckRequest{Service: service}
	result, err := cli.Check(ctx, req)
	if err != nil {
		return grpc_health_v1.HealthCheckResponse_UNKNOWN, err
	}
	return result.Status, nil
}

type BytesStatHandler interface {
	AddBytesSent(int64)
	AddBytesReceived(int64)
}

type ByteCounter struct {
	bs BytesStatHandler
}

func (b *ByteCounter) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	return ctx
}

func (b *ByteCounter) HandleRPC(ctx context.Context, s stats.RPCStats) {
	switch st := s.(type) {
	case *stats.OutPayload:
		b.bs.AddBytesSent(int64(st.Length))
	case *stats.InPayload:
		b.bs.AddBytesReceived(int64(st.Length))
	}
}

func (b *ByteCounter) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	return ctx
}

func (b *ByteCounter) HandleConn(ctx context.Context, s stats.ConnStats) {}
