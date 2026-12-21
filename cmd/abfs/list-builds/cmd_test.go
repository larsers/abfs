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

package listbuilds

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/instance"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/grpc/client"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

// prefixServer keeps the last prefix that was searched for.
type prefixServer struct {
	pb.UnimplementedABFSServer
	refUser string
	prefix  string
}

func (s *prefixServer) WhoAmI(context.Context, *pb.WhoAmIRequest) (*pb.WhoAmIReply, error) {
	return &pb.WhoAmIReply{RefUser: s.refUser}, nil
}

func (s *prefixServer) SearchRefs(_ context.Context, req *pb.SearchRefsRequest) (*pb.SearchRefsReply, error) {
	s.prefix = req.RefPrefix
	return &pb.SearchRefsReply{}, nil
}

func TestRun_RefPrefix(t *testing.T) {
	require := require.New(t)
	handler := &prefixServer{}
	server := grpc.NewServer(grpc.UnaryInterceptor(abfsgrpc.ServerVersionMetadataInterceptor(pb.ABFS_ServiceDesc.ServiceName, "0.0.0", "1.0.0")))
	pb.RegisterABFSServer(server, handler)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(err)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	abfs, err := client.NewABFSClient(&client.ABFSClientOpts{
		Servers:         []string{lis.Addr().String()},
		AuthInfo:        instance.CreateAuthInfo(instance.AuthTypeNone, "", "", true),
		SkipHealthCheck: true,
	})
	require.NoError(err)
	t.Cleanup(func() { _ = abfs.Close() })
	// It can differ from the OS user, for example in a container.
	t.Setenv("USER", "env-user")

	for _, tc := range []struct {
		refUser, want string
		localOnly     bool
		c             listBuildsCmd
	}{
		{refUser: "kim=example.com", want: "refs/abfs/build/user/kim=example.com"},
		{refUser: "kim=example.com", c: listBuildsCmd{buildStart: true}, want: "refs/abfs/build-start/user/kim=example.com"},
		{want: "refs/abfs/build/user/env-user"},
		{refUser: "kim=example.com", localOnly: true, want: "refs/abfs/build/user/env-user"},
		{refUser: "kim=example.com", c: listBuildsCmd{allUsers: true}, want: "refs/abfs/build/user/"},
		{refUser: "kim=example.com", c: listBuildsCmd{refPrefix: "ci/nightly"}, want: "refs/abfs/build/ci/nightly"},
	} {
		handler.refUser = tc.refUser
		tc.c.ConfigProvider = &cmd.ConfigProvider{Config: &instance.Config{LocalOnly: tc.localOnly}}
		tc.c.ABFSClientProvider = &cmd.ABFSClientProvider{ABFSClient: abfs}
		require.NoError(tc.c.run(context.Background()))
		require.Equal(tc.want, handler.prefix)
	}
}

func TestExtractUser(t *testing.T) {
	c := &listBuildsCmd{}
	for ref, want := range map[string]string{
		"refs/abfs/build/user/kim/123":                    "kim",
		"refs/abfs/build/user/kim.li=example.com/123":     "kim.li=example.com",
		"refs/abfs/build-start/user/kim=example.com/1.23": "kim=example.com",
		"refs/abfs/build/ci/nightly/123":                  "ci/nightly",
	} {
		require.Equal(t, want, c.extractUser(ref))
	}
}
