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
	"path/filepath"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func TestServeAuthFlags(t *testing.T) {
	// The port is in use, so a server that accepts its flags fails when it tries to listen.
	lis, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	port := fmt.Sprintf("--port=%d", lis.Addr().(*net.TCPAddr).Port)
	const (
		flagsAccepted = "failed to listen"
		loginService  = "issuer=https://a.example,client-id=c,domain=example.com,domain=example.org"
	)

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
		wantLog string
	}{
		{name: "no authentication", wantErr: flagsAccepted},
		{name: "one audience", args: []string{"--auth-enabled", "--auth-audience=a"}, wantErr: flagsAccepted},
		{name: "two audiences", args: []string{"--auth-enabled", "--auth-audience=a,b"}, wantErr: flagsAccepted},
		{name: "any audience", args: []string{"--auth-enabled", "--auth-audience=*"}, wantErr: flagsAccepted},
		{name: "audience without authentication", args: []string{"--auth-audience=a"}, wantErr: flagsAccepted, wantLog: "--auth-audience has no effect"},
		{name: "no audience", args: []string{"--auth-enabled"}, wantErr: "abfs server --auth-enabled --auth-audience"},
		{name: "empty value", args: []string{"--auth-enabled", "--auth-audience="}, wantErr: "no audience is set"},
		{name: "empty entry", args: []string{"--auth-enabled", "--auth-audience=a,,b"}, wantErr: "is empty"},
		{name: "roles", args: []string{"--auth-enabled", "--auth-audience=a", "--roles-file=roles.yaml"}, wantErr: flagsAccepted},
		{name: "roles without authentication", args: []string{"--roles-file=roles.yaml"}, wantErr: "--roles-file needs --auth-enabled"},
		{name: "roles without hash validation", args: []string{"--auth-enabled", "--auth-audience=a", "--roles-file=roles.yaml", "--no-hash-validation"}, wantErr: "--roles-file can't be combined with --no-hash-validation"},
		{name: "no hash validation", args: []string{"--auth-enabled", "--auth-audience=a", "--no-hash-validation"}, wantErr: flagsAccepted},
		{name: "ACLs", args: []string{"--auth-enabled", "--auth-audience=a", "--acl-enabled"}, wantErr: flagsAccepted, wantLog: "Use --roles-file"},
		{name: "ACLs and roles", args: []string{"--auth-enabled", "--auth-audience=a", "--acl-enabled", "--roles-file=roles.yaml"}, wantErr: flagsAccepted},
		{name: "agents", args: []string{"--auth-enabled", "--auth-audience=a", "--auth-agent-trust-domain=agents.global.org-1.system.id.goog"}, wantErr: flagsAccepted},
		{name: "agents without authentication", args: []string{"--auth-agent-trust-domain=agents.global.org-1.system.id.goog"}, wantErr: "--auth-agent-trust-domain needs --auth-enabled"},
		{name: "wrong trust domain", args: []string{"--auth-enabled", "--auth-audience=a", "--auth-agent-trust-domain=org-1"}, wantErr: `invalid trust domain "org-1"`},
		{name: "login services", args: []string{"--auth-enabled", "--auth-audience=a", "--auth-oidc=" + loginService, "--auth-oidc=issuer=https://b.example,client-id=c,domain=example.com"}, wantErr: flagsAccepted},
		{name: "login service without authentication", args: []string{"--auth-oidc=" + loginService}, wantErr: "--auth-oidc needs --auth-enabled"},
		{name: "login service twice", args: []string{"--auth-enabled", "--auth-audience=a", "--auth-oidc=" + loginService, "--auth-oidc=" + loginService}, wantErr: "is set twice"},
		{name: "half a login service", args: []string{"--auth-enabled", "--auth-audience=a", "--auth-oidc=issuer=https://a.example"}, wantErr: "client-id is missing"},
		{name: "empty login service", args: []string{"--auth-enabled", "--auth-audience=a", "--auth-oidc="}, wantErr: "--auth-oidc: invalid value"},
		{name: "any audience and another", args: []string{"--auth-enabled", "--auth-audience=a,*"}, wantErr: "can't be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			c := NewCmd(nil)
			fl := pflag.NewFlagSet("server", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			require.NoError(fl.Parse(append(tc.args, port)))
			require.ErrorContains(c.Serve(context.Background(), nil), tc.wantErr)
			if tc.wantLog == "" {
				require.Empty(logs.String())
			} else {
				require.Contains(logs.String(), tc.wantLog)
			}
		})
	}
}

// startServer runs a server with the flags and returns a context and a connection for calls to it.
func startServer(t *testing.T, args ...string) (context.Context, *grpc.ClientConn) {
	t.Helper()
	require := require.New(t)
	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(err)
	addr := lis.Addr().(*net.TCPAddr)
	require.NoError(lis.Close())

	c := NewCmd(nil)
	fl := pflag.NewFlagSet("server", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	require.NoError(fl.Parse(append(args, fmt.Sprintf("--port=%d", addr.Port))))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	go func() {
		// Serve has no way to stop, so it only returns if the server can't start.
		log.Printf("Serve returned: %v", c.Serve(context.Background(), inmemory.New()))
		cancel()
	}()

	conn, err := grpc.NewClient(addr.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	return metadata.AppendToOutgoingContext(ctx, "client-version", servers.ClientMinVersion), conn
}

func TestServeWithAuth(t *testing.T) {
	ctx, conn := startServer(t, "--auth-enabled", "--auth-audience=a,b")
	_, err := pb.NewABFSClient(conn).WhoAmI(ctx, &pb.WhoAmIRequest{}, grpc.WaitForReady(true))
	require.Equal(t, codes.Unauthenticated, status.Code(err), "error: %v", err)
}

func TestServeRolesFileErrors(t *testing.T) {
	for _, tc := range []struct{ name, content, wantErr string }{
		{"missing", "", "no such file"},
		{"empty", "# nothing yet\n", "no user, domain or agent has a role"},
		{"unknown key", "admin:\n  - user:kim@example.com\nwriters:\n  - domain:example.com\n", "line 3: field writers not found"},
		{"wrong entry", "admin:\n  - kim@example.com\n", `line 2: invalid entry "kim@example.com"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			path := filepath.Join(t.TempDir(), "roles.yaml")
			if tc.content != "" {
				require.NoError(os.WriteFile(path, []byte(tc.content), 0600))
			}
			c := NewCmd(nil)
			fl := pflag.NewFlagSet("server", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			require.NoError(fl.Parse([]string{"--auth-enabled", "--auth-audience=a", "--roles-file", path, "--port=0"}))
			err := c.Serve(context.Background(), inmemory.New())
			require.ErrorContains(err, "--roles-file "+path)
			require.ErrorContains(err, tc.wantErr)
		})
	}

	fl := pflag.NewFlagSet("server", pflag.ContinueOnError)
	NewCmd(nil).RegisterFlags(fl)
	require.ErrorContains(t, fl.Parse([]string{"--roles-file="}), "the path is empty")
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

// rolesServer is a running server with a roles file.
type rolesServer struct {
	ctx  context.Context
	conn *grpc.ClientConn
	key  *rsa.PrivateKey
}

func startServerWithRoles(t *testing.T, roles string, args ...string) *rolesServer {
	t.Helper()
	require := require.New(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(err)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = &keyServer{oidctest.Server{
		PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "key", Algorithm: "RS256"}},
	}}
	rolesFile := filepath.Join(t.TempDir(), "roles.yaml")
	require.NoError(os.WriteFile(rolesFile, []byte(roles), 0600))
	ctx, conn := startServer(t, append([]string{"--auth-enabled", "--auth-audience=a", "--roles-file", rolesFile}, args...)...)
	return &rolesServer{ctx: ctx, conn: conn, key: key}
}

// as returns the context for a call of the user.
func (s *rolesServer) as(email string) context.Context {
	token := oidctest.SignIDToken(s.key, "key", "RS256", fmt.Sprintf(
		`{"iss":"https://accounts.google.com","aud":"a","sub":"1","email":%q,"email_verified":true,"iat":%d,"exp":%d}`,
		email, time.Now().Unix(), time.Now().Add(time.Hour).Unix()))
	return metadata.AppendToOutgoingContext(s.ctx, "authorization", "Bearer "+token)
}

func TestServeWithRoles(t *testing.T) {
	s := startServerWithRoles(t, "reader:\n  - user:kim@example.com\n")
	headers := func(email string) error {
		_, err := pb.NewABFSClient(s.conn).Headers(s.as(email), &pb.HeadersRequest{}, grpc.WaitForReady(true))
		return err
	}
	require.NoError(t, headers("kim@example.com"))
	err := headers("sam@example.com")
	require.Equal(t, codes.PermissionDenied, status.Code(err), "error: %v", err)

	_, err = pb.NewABFSClient(s.conn).AddMapResult(s.as("kim@example.com"), &pb.AddMapResultRequest{})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "error: %v", err)
}
