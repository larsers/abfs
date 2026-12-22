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
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type closeCountingServer struct {
	remote.RemoteCloser
	closes atomic.Int32
}

func (s *closeCountingServer) Close() error {
	s.closes.Add(1)
	return nil
}

func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := lis.Addr().(*net.TCPAddr).Port
	require.NoError(t, lis.Close())
	return port
}

func nonLoopbackIP(t *testing.T) net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
			return ipNet.IP
		}
	}
	t.Skip("no non-loopback IPv4 address")
	return nil
}

// serveInMemory runs Serve with flags until the test ends and returns the
// backend it serves.
func serveInMemory(t *testing.T, args ...string) *closeCountingServer {
	t.Helper()
	backend := &closeCountingServer{RemoteCloser: inmemory.New()}
	serve(t, backend, args...)
	return backend
}

func serve(t *testing.T, backend remote.RemoteCloser, args ...string) {
	t.Helper()
	c := NewCmd(root.NewRootCommand())
	fl := pflag.NewFlagSet("server", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	require.NoError(t, fl.Parse(append([]string{"--port", "0", "--no-logging"}, args...)))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Serve(ctx, backend) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return")
		}
	})
}

func TestServe_HTTPListensOnLocalhostByDefault(t *testing.T) {
	ip := nonLoopbackIP(t)
	port := freePort(t)
	serveInMemory(t, "--http-port", strconv.Itoa(port))

	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)

	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)), time.Second)
	if err == nil {
		_ = conn.Close()
	}
	require.Error(t, err, "the http server answers on %s", ip)
}

func TestServe_LeavesBackendOpen(t *testing.T) {
	var backend *closeCountingServer
	t.Run("serve", func(t *testing.T) {
		backend = serveInMemory(t)
		time.Sleep(100 * time.Millisecond)
	})
	// The creator of the backend closes it after Serve returns.
	require.Zero(t, backend.closes.Load())
}

type indexServer struct {
	remote.RemoteCloser
	reapi.SHA256Index
}

// The wrappers for access checks and logging do not hide the index of the
// backend.
func TestServe_REAPIDigestFunctions(t *testing.T) {
	const gitSHA1, sha256 = re.DigestFunction_GITSHA1, re.DigestFunction_SHA256
	for _, tt := range []struct {
		name    string
		backend remote.RemoteCloser
		want    []re.DigestFunction_Value
	}{
		{"without index", inmemory.New(), []re.DigestFunction_Value{gitSHA1}},
		{"with index", indexServer{RemoteCloser: inmemory.New()}, []re.DigestFunction_Value{sha256, gitSHA1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
			_, port, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			serve(t, tt.backend, "--reapi-enabled", "--acl-enabled", "--no-logging=false", "--port", port)
			conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			defer conn.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			caps, err := re.NewCapabilitiesClient(conn).GetCapabilities(ctx, &re.GetCapabilitiesRequest{}, grpc.WaitForReady(true))
			require.NoError(t, err)
			require.Equal(t, tt.want, caps.CacheCapabilities.DigestFunctions)
		})
	}
}

// A build step with tens of thousands of output files has a result above the 4 MiB that gRPC accepts by default.
func TestServe_REAPILargeResult(t *testing.T) {
	require := require.New(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
	_, port, err := net.SplitHostPort(addr)
	require.NoError(err)
	serve(t, inmemory.New(), "--reapi-enabled", "--port", port)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(err)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	empty := &re.Digest{Hash: entities.EmptyFileHash.String()}
	result := &re.ActionResult{OutputFiles: make([]*re.OutputFile, 40_000)}
	for i := range result.OutputFiles {
		result.OutputFiles[i] = &re.OutputFile{Path: fmt.Sprintf("bazel-out/k8-fastbuild/bin/%s/%d", strings.Repeat("directory/", 5), i), Digest: empty}
	}
	require.Greater(proto.Size(result), 4<<20)
	cache := re.NewActionCacheClient(conn)
	action := gitSHA1Digest("action")
	// This client accepts answers of up to 4 MiB, as the worker of Buildbarn.
	_, err = cache.UpdateActionResult(ctx, &re.UpdateActionResultRequest{ActionDigest: action, ActionResult: result, DigestFunction: re.DigestFunction_GITSHA1}, grpc.WaitForReady(true))
	require.NoError(err)
	stored, err := cache.GetActionResult(ctx, &re.GetActionResultRequest{ActionDigest: action, DigestFunction: re.DigestFunction_GITSHA1}, grpc.MaxCallRecvMsgSize(64<<20))
	require.NoError(err)
	require.Len(stored.OutputFiles, len(result.OutputFiles))
}
