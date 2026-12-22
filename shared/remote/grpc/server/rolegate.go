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
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/grpc/authn"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

// roleGate refuses callers without a role. It sees the calls of every service. Only an admin can call
// a service that it does not know, so one that is registered later is not open by mistake.
type roleGate struct {
	roles *authz.RolesFile
	// aresServices are the services that the server forwards to ARES.
	aresServices map[string]abfsgrpc.ConnectionManager
	// methodRoles are the roles for the methods of other services, by full method name.
	methodRoles map[string]authz.Roles
}

// openServices need any role. The store checks the calls of the ABFS service once more, because their
// roles depend on the ref or the object.
var openServices = map[string]bool{
	pb.ABFS_ServiceDesc.ServiceName:                                  true,
	grpc_reflection_v1.ServerReflection_ServiceDesc.ServiceName:      true,
	grpc_reflection_v1alpha.ServerReflection_ServiceDesc.ServiceName: true,
}

func (g *roleGate) unaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	ctx, err := g.check(ctx, info.FullMethod)
	if err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (g *roleGate) streamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	ctx, err := g.check(ss.Context(), info.FullMethod)
	if err != nil {
		return err
	}
	return handler(srv, authn.ServerStreamWithContext(ctx, ss))
}

// check returns ctx with the caller and the roles that hold for the whole call.
func (g *roleGate) check(ctx context.Context, method string) (context.Context, error) {
	// The first part is what ProxyDirector takes for the service.
	service, _, _ := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	if service == "grpc.health.v1.Health" {
		return ctx, nil
	}
	user, ok := remote.UserFromContext(ctx)
	if !ok {
		return nil, status.Errorf(codes.PermissionDenied, "permission denied on %s: the caller is unknown", method)
	}
	caller := g.roles.Caller(user)
	ctx = authz.NewContext(ctx, caller)

	abfs := "/" + pb.ABFS_ServiceDesc.ServiceName
	if method == abfs+"/GetVersion" || method == abfs+"/WhoAmI" {
		return ctx, nil
	}
	if err := g.require(caller, service, method); err != nil {
		return nil, abfsgrpc.WrapErrorInStatus(err)
	}
	return ctx, nil
}

func (g *roleGate) require(caller authz.Caller, service, method string) error {
	if openServices[service] {
		return caller.Require(method, authz.AnyRole)
	}
	if _, ok := g.aresServices[service]; ok {
		// ARES writes the results of the actions it runs to the build cache.
		return caller.Require(method, authz.CI)
	}
	if roles, ok := g.methodRoles[method]; ok {
		return caller.Require(method, roles)
	}
	if caller.Has(authz.Admin) {
		return nil
	}
	return caller.Refuse(method, "the role admin, because no other role covers this call")
}
