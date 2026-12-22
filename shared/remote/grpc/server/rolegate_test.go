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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// noWorkers is the connection manager of a server without a running ARES worker.
type noWorkers struct{}

func (noWorkers) Select() (*grpc.ClientConn, error) {
	return nil, errors.New("no worker")
}

func openRoles(t *testing.T, content string) *authz.RolesFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "roles.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	roles, err := authz.OpenRolesFile(path)
	require.NoError(t, err)
	return roles
}

const testRoles = `
reader:
  - user:dashboard@tools.iam.gserviceaccount.com
writer:
  - domain:example.com
admin:
  - user:admin@example.org
ci:
  - user:build@ci.iam.gserviceaccount.com
`

func TestRoleGate(t *testing.T) {
	const (
		reader = "dashboard@tools.iam.gserviceaccount.com"
		ci     = "build@ci.iam.gserviceaccount.com"
	)
	s := newAuthServer(t, &GRPCServerOpts{
		Server:                   inmemory.New(),
		Roles:                    openRoles(t, testRoles),
		ProxyPrefixToConnManager: map[string]abfsgrpc.ConnectionManager{"ares.ARES": noWorkers{}},
		MethodRoles:              map[string]authz.Roles{"/abfs.Later/Listed": authz.Writer},
	})
	client := pb.NewABFSClient(s.conn)
	// The server does not decode a request for a method that it does not have.
	invoke := func(method string) func(context.Context) error {
		return func(ctx context.Context) error {
			return s.conn.Invoke(ctx, method, &pb.GetVersionRequest{}, &pb.GetVersionReply{})
		}
	}
	calls := map[string]func(context.Context) error{
		"WhoAmI": func(ctx context.Context) error {
			_, err := client.WhoAmI(ctx, &pb.WhoAmIRequest{})
			return err
		},
		"GetVersion": invoke("/abfs.ABFS/GetVersion"),
		"health": func(ctx context.Context) error {
			_, err := grpc_health_v1.NewHealthClient(s.conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
			return err
		},
		"Headers": func(ctx context.Context) error {
			_, err := client.Headers(ctx, &pb.HeadersRequest{Keys: [][]byte{abfsgrpc.HashToBytes(entities.EmptyFileHash)}})
			return err
		},
		"GetObject": func(ctx context.Context) error {
			stream, err := client.GetObject(ctx, &pb.GetObjectRequest{Key: abfsgrpc.HashToBytes(entities.EmptyFileHash)})
			if err != nil {
				return err
			}
			_, err = stream.Recv()
			return err
		},
		"PutObject": func(ctx context.Context) error {
			return abfsgrpc.NewPBClient(client).PutObject(ctx, entities.EmptyFileHash, remote.NewZStdContentReader(entities.EmptyFileContent))
		},
		"reflection": func(ctx context.Context) error {
			stream, err := grpc_reflection_v1.NewServerReflectionClient(s.conn).ServerReflectionInfo(ctx)
			if err != nil {
				return err
			}
			// The error of a refused stream comes from Recv.
			err = stream.Send(&grpc_reflection_v1.ServerReflectionRequest{MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{}})
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			_, err = stream.Recv()
			return err
		},
		"listed method":   invoke("/abfs.Later/Listed"),
		"unlisted method": invoke("/abfs.Later/Call"),
		"unknown method":  invoke("/abfs.ABFS/Later"),
		"ARES":            invoke("/ares.ARES/Execute"),
	}

	for _, tc := range []struct {
		name, email, hostedDomain string
		// other is the code of the calls that are not in codes.
		other codes.Code
		codes map[string]codes.Code
	}{
		{
			// The email is in the domain, but the domain does not manage the account.
			name: "no role", email: "kim@example.com", other: codes.PermissionDenied,
			codes: map[string]codes.Code{"WhoAmI": codes.OK, "GetVersion": codes.OK, "health": codes.OK},
		},
		{
			name: "reader", email: reader, other: codes.OK,
			codes: map[string]codes.Code{
				"PutObject": codes.PermissionDenied, "ARES": codes.PermissionDenied,
				"listed method": codes.PermissionDenied, "unlisted method": codes.PermissionDenied,
				"unknown method": codes.Unimplemented,
			},
		},
		{
			name: "writer", email: "kim@example.com", hostedDomain: "example.com", other: codes.OK,
			codes: map[string]codes.Code{
				"ARES":          codes.PermissionDenied,
				"listed method": codes.Unimplemented, "unlisted method": codes.PermissionDenied,
				"unknown method": codes.Unimplemented,
			},
		},
		{
			name: "ci", email: ci, other: codes.OK,
			codes: map[string]codes.Code{
				"ARES":          codes.Unavailable,
				"listed method": codes.PermissionDenied, "unlisted method": codes.PermissionDenied,
				"unknown method": codes.Unimplemented,
			},
		},
		{
			name: "admin", email: "admin@example.org", other: codes.OK,
			codes: map[string]codes.Code{
				"ARES":          codes.Unavailable,
				"listed method": codes.Unimplemented, "unlisted method": codes.Unimplemented,
				"unknown method": codes.Unimplemented,
			},
		},
	} {
		token := s.token(testAudience, tc.email, tc.hostedDomain)
		for name, call := range calls {
			t.Run(tc.name+" "+name, func(t *testing.T) {
				want, ok := tc.codes[name]
				if !ok {
					want = tc.other
				}
				err := call(withToken(clientContext(t), token))
				require.Equal(t, want, status.Code(err), "error: %v", err)
				if want == codes.PermissionDenied {
					require.ErrorContains(t, err, tc.email+" needs the role ")
					require.NotContains(t, err.Error(), token)
				}
			})
		}
	}

	t.Run("without a token", func(t *testing.T) {
		require.NoError(t, calls["health"](clientContext(t)))
		require.Equal(t, codes.Unauthenticated, status.Code(calls["WhoAmI"](clientContext(t))))
	})
}

func TestRoleGate_Audit(t *testing.T) {
	s := newAuthServer(t, &GRPCServerOpts{Server: inmemory.New(), Roles: openRoles(t, "audit: true\n"+testRoles)})
	ctx := withToken(clientContext(t), s.token(testAudience, "sam@example.org", ""))
	_, err := pb.NewABFSClient(s.conn).Headers(ctx, &pb.HeadersRequest{Keys: [][]byte{abfsgrpc.HashToBytes(entities.EmptyFileHash)}})
	require.NoError(t, err)
}

func TestRefUser(t *testing.T) {
	const domain = "example.com"
	for _, tc := range []struct {
		name, roles, email, hostedDomain string
		want, wantErr                    string
	}{
		{name: "no roles file", email: "kim@example.com", hostedDomain: domain},
		{name: "audit", roles: "audit: true\n" + testRoles, email: "kim@example.com", hostedDomain: domain},
		{name: "writer", roles: testRoles, email: "Kim@example.com", hostedDomain: domain, want: "kim=example.com"},
		{name: "ci", roles: testRoles, email: "build@ci.iam.gserviceaccount.com", want: "build=ci.iam.gserviceaccount.com"},
		{name: "reader", roles: testRoles, email: "dashboard@tools.iam.gserviceaccount.com"},
		{name: "no role", roles: testRoles, email: "kim@example.com"},
		{name: "email without a name", roles: testRoles, email: "kim&sam@example.com", hostedDomain: domain, wantErr: `the email "kim&sam@example.com" has characters`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &GRPCServerOpts{Server: inmemory.New()}
			if tc.roles != "" {
				o.Roles = openRoles(t, tc.roles)
			}
			s := newAuthServer(t, o)
			ctx := withToken(clientContext(t), s.token(testAudience, tc.email, tc.hostedDomain))
			got, err := remote.RefUser(ctx, abfsgrpc.NewPBClient(pb.NewABFSClient(s.conn)))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestAgent(t *testing.T) {
	const (
		trustDomain = "agents.global.org-123.system.id.goog"
		builder     = "spiffe://" + trustDomain + "/resources/container/builder"
		other       = "spiffe://" + trustDomain + "/resources/aiplatform/other"
	)
	s := newAuthServer(t, &GRPCServerOpts{
		Server:               inmemory.New(),
		Roles:                openRoles(t, testRoles+"  - agent:spiffe://"+trustDomain+"/resources/container/*\n"),
		AuthAgentTrustDomain: trustDomain,
	})
	client := abfsgrpc.NewPBClient(pb.NewABFSClient(s.conn))
	as := func(id string) context.Context {
		return withToken(clientContext(t), oidctest.SignIDToken(s.key, "key", "RS256", fmt.Sprintf(
			`{"iss":"https://sts.googleapis.com/v1/organizations/123/locations/global/workloadIdentityPools/%s","aud":%q,"sub":%q,"iat":%d,"exp":%d}`,
			trustDomain, testAudience, id, time.Now().Unix(), time.Now().Add(time.Hour).Unix())))
	}
	require := require.New(t)

	name, err := remote.RefUser(as(builder), client)
	require.NoError(err)
	require.Regexp("^agent\\.[0-9a-f]{16}$", name)
	putRef := func(kind string) error {
		return client.PutRefs(as(builder), entities.ABFSMetaServer, entities.ABFSMetaProject,
			[]remote.RefHash{{Ref: "refs/abfs/" + kind + "/user/" + name + "/1", Hash: entities.EmptyFileHash}})
	}
	require.NoError(putRef("build"))
	err = putRef("ws")
	require.Equal(codes.PermissionDenied, status.Code(err), "error: %v", err)
	require.ErrorContains(err, "--tmp-ws")

	who, err := client.WhoAmI(as(other))
	require.NoError(err)
	require.NotContains(who, "roles")
	_, err = client.Headers(as(other), []remote.Hash{entities.EmptyFileHash})
	require.Equal(codes.PermissionDenied, status.Code(err), "error: %v", err)
	require.ErrorContains(err, other+" needs the role ")
}

func TestNewGRPCServer_RolesWithoutAuth(t *testing.T) {
	_, err := NewGRPCServer(&GRPCServerOpts{Server: mockRemoteCloser{}, Roles: openRoles(t, testRoles)})
	require.ErrorContains(t, err, "roles need authentication")
}
