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
	"fmt"
	"log"
	"net"
	"os"
	"testing"
	"time"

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
	const flagsAccepted = "failed to listen"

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

func TestServeWithAuth(t *testing.T) {
	require := require.New(t)
	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(err)
	addr := lis.Addr().(*net.TCPAddr)
	require.NoError(lis.Close())

	c := NewCmd(nil)
	fl := pflag.NewFlagSet("server", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	require.NoError(fl.Parse([]string{"--auth-enabled", "--auth-audience=a,b", fmt.Sprintf("--port=%d", addr.Port)}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		// Serve has no way to stop, so it only returns if the server can't start.
		log.Printf("Serve returned: %v", c.Serve(context.Background(), inmemory.New()))
		cancel()
	}()

	conn, err := grpc.NewClient(addr.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx = metadata.AppendToOutgoingContext(ctx, "client-version", servers.ClientMinVersion)
	_, err = pb.NewABFSClient(conn).WhoAmI(ctx, &pb.WhoAmIRequest{}, grpc.WaitForReady(true))
	require.Equal(codes.Unauthenticated, status.Code(err), "error: %v", err)
}
