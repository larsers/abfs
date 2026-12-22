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
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/mwitkow/grpc-proxy/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"

	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/grpc/authn"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/remote/grpc/tlsconf"
	"github.com/google/abfs/shared/remote/servers"
)

// GRPCServerOpts contains the options for creating a new gRPC server.
type GRPCServerOpts struct {
	Server                   remote.RemoteCloser
	ProxyPrefixToConnManager map[string]abfsgrpc.ConnectionManager
	MaxConnectionAge         time.Duration
	// Health is the health service to register. A new one is created if it is nil.
	Health *health.Server

	// The server will setup TLS credentials
	// and authentication interceptors if these
	// values are set.
	// This requires *a* TLS termination to occur at the server,
	// but not necessarily the one from the client.
	// Either of these approaches:
	// 1. client <-TLS-> server
	// 2. client <-TLS-> load balancer <-TLS-> server
	// While unencrypted traffic from LB to the server is possible, this
	// is discouraged for security purposes, even inside internal VPCs.
	CertFile string
	KeyFile  string

	// AuthEnabled allows enabling authentication interceptors.
	AuthEnabled bool
	// AuthAudiences are the audiences of the ID tokens to accept, needed with AuthEnabled. "*"
	// accepts a token made for any service.
	AuthAudiences []string
	// AuthAgentTrustDomain and AuthLoginServices accept more tokens, see authn.Options.
	AuthAgentTrustDomain string
	AuthLoginServices    []authn.LoginService
	// Roles limits what callers can do. It needs AuthEnabled. Without it they can do everything.
	Roles *authz.RolesFile
	// MethodRoles are the roles that can call the methods of services that the caller of NewGRPCServer
	// registers, by full method name. With Roles, only an admin can call a method that is not listed.
	MethodRoles map[string]authz.Roles

	ExtraServerOpts []grpc.ServerOption
}

// NewGRPCServer creates a new gRPC server with the given options.
func NewGRPCServer(o *GRPCServerOpts) (*grpc.Server, error) {
	var serverOpts []grpc.ServerOption
	var unaryInterceptors []grpc.UnaryServerInterceptor
	var streamInterceptors []grpc.StreamServerInterceptor

	// Always add version metadata interceptor
	unaryInterceptors = append(unaryInterceptors, abfsgrpc.ServerVersionMetadataInterceptor(pb.ABFS_ServiceDesc.ServiceName, servers.ClientMinVersion, servers.ServerVersion))
	streamInterceptors = append(streamInterceptors, abfsgrpc.ServerVersionMetadataStreamInterceptor(pb.ABFS_ServiceDesc.ServiceName, servers.ClientMinVersion, servers.ServerVersion))

	// Before ExtraServerOpts, so that a caller's own keepalive policy wins.
	serverOpts = append(serverOpts, abfsgrpc.ServerKeepalivePolicy())
	serverOpts = append(serverOpts, o.ExtraServerOpts...)

	needTLS := o.CertFile != "" && o.KeyFile != ""
	if needTLS {
		creds, err := tlsconf.ServerCredentials(o.CertFile, o.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load TLS credentials: %v", err)
		}
		serverOpts = append(serverOpts, grpc.Creds(creds))
		fmt.Println("TLS enabled.")
	} else if o.CertFile != "" || o.KeyFile != "" {
		log.Printf("WARNING: running without TLS because only one of the certificate and key files is set")
	}

	needAuth := o.AuthEnabled
	if needAuth {
		unaryAuth, streamAuth, err := authn.Interceptors(authn.Options{
			Audiences:        o.AuthAudiences,
			AgentTrustDomain: o.AuthAgentTrustDomain,
			LoginServices:    o.AuthLoginServices,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to enable authentication: %w", err)
		}
		unaryInterceptors = append(unaryInterceptors, unaryAuth)
		streamInterceptors = append(streamInterceptors, streamAuth)
		fmt.Println("Auth interceptors enabled.")
	}
	abfsServer := o.Server
	if o.Roles != nil {
		if !needAuth {
			return nil, errors.New("roles need authentication")
		}
		gate := &roleGate{roles: o.Roles, aresServices: o.ProxyPrefixToConnManager, methodRoles: o.MethodRoles}
		unaryInterceptors = append(unaryInterceptors, gate.unaryInterceptor)
		streamInterceptors = append(streamInterceptors, gate.streamInterceptor)
		abfsServer = servers.NewRoleServer(abfsServer)
	}

	// Add the chained interceptors to server options
	if len(unaryInterceptors) > 0 {
		serverOpts = append(serverOpts, grpc.ChainUnaryInterceptor(unaryInterceptors...))
	}
	if len(streamInterceptors) > 0 {
		serverOpts = append(serverOpts, grpc.ChainStreamInterceptor(streamInterceptors...))
	}

	if o.MaxConnectionAge > 0 {
		serverOpts = append(serverOpts, grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionAge:      o.MaxConnectionAge,
			MaxConnectionAgeGrace: 60 * time.Minute,
		}))
	}

	hs := o.Health
	if hs == nil {
		hs = health.NewServer()
	}
	if len(o.ProxyPrefixToConnManager) > 0 {
		serverOpts = append(serverOpts, grpc.UnknownServiceHandler(proxy.TransparentHandler(abfsgrpc.ProxyDirector(pb.ABFS_ServiceDesc.ServiceName, o.ProxyPrefixToConnManager))))
		for serv := range o.ProxyPrefixToConnManager {
			// TODO: this should adapt to to the current state because there could be 0 healthy connections
			hs.SetServingStatus(serv, grpc_health_v1.HealthCheckResponse_SERVING)
		}
	}
	s := grpc.NewServer(serverOpts...)
	pbServer := abfsgrpc.NewPBServer(abfsServer)
	pb.RegisterABFSServer(s, pbServer)
	hs.SetServingStatus(pb.ABFS_ServiceDesc.ServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)
	// helps with debugging, so calls like `grpc_cli ls` can work
	reflection.Register(s)
	return s, nil
}
