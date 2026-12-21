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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/filebased"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func putRef(ctx context.Context, s *PBServer, server, project, ref string, hash entities.Hash) error {
	_, err := s.PutRefs(ctx, &pb.PutRefsRequest{Server: server, Project: project, Refs: []*pb.RefHash{{Ref: ref, Hash: HashToBytes(hash)}}})
	return err
}

// xchgRef exchanges a ref through both calls and requires that they agree.
func xchgRef(ctx context.Context, t *testing.T, s *PBServer, server, project, ref string, hash entities.Hash) error {
	t.Helper()
	_, one := s.XchgRef(ctx, &pb.XchgRefRequest{Server: server, Project: project, Ref: ref, Desired: HashToBytes(hash)})
	_, list := s.XchgRefs(ctx, &pb.XchgRefsRequest{Server: server, Project: project, Refs: []*pb.RefXchg{{Ref: ref, Desired: HashToBytes(hash)}}})
	require.Equal(t, status.Code(one), status.Code(list), "XchgRef: %v, XchgRefs: %v", one, list)
	return one
}

func TestPutRefs_RefusedNames(t *testing.T) {
	s := NewPBServer(inmemory.New())
	for _, tc := range []struct {
		name, server, project, ref, wantErr string
	}{
		{"parent in the ref", "s", "p", "refs/abfs/ws/user/alice/../../../../../acl", `the part ".."`},
		{"dot in the ref", "s", "p", "./acl", `the part "."`},
		{"parent as project", "s", "..", "refs/heads/main", `the part ".."`},
		{"dot in the project", "s", "a/./b", "refs/heads/main", `the part "."`},
		{"parent as server", "..", "p", "refs/heads/main", `the part ".."`},
		{"empty ref", "s", "p", "", "is empty"},
		{"newline in the ref", "s", "p", "refs/heads/x\np " + entities.EmptyFileHash.String() + " acl", "control character"},
		{"carriage return in the ref", "s", "p", "acl\r", "control character"},
		{"newline in the project", "s", "p\nq", "refs/heads/main", "control character"},
		{"delete character in the server", "s\x7f", "p", "refs/heads/main", "control character"},
		{"long ref", "s", "p", "refs/heads/" + strings.Repeat("x", maxNameLength), "4107 bytes"},
		{"long project", "s", strings.Repeat("p", maxNameLength+1), "refs/heads/main", "4097 bytes"},
		{"long server", strings.Repeat("s", maxNameLength+1), "p", "refs/heads/main", "4097 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := putRef(context.Background(), s, tc.server, tc.project, tc.ref, entities.EmptyDirHash)
			require.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
			require.ErrorContains(t, err, tc.wantErr)

			err = xchgRef(context.Background(), t, s, tc.server, tc.project, tc.ref, entities.EmptyDirHash)
			require.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	// One bad ref refuses the call before anything is stored.
	_, err := s.PutRefs(context.Background(), &pb.PutRefsRequest{Server: "s", Project: "p", Refs: []*pb.RefHash{
		{Ref: "refs/heads/good", Hash: HashToBytes(entities.EmptyDirHash)},
		{Ref: "../bad", Hash: HashToBytes(entities.EmptyDirHash)},
	}})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
	reply, err := s.GetRefs(context.Background(), &pb.GetRefsRequest{Server: "s", Project: "p", Refs: []string{"refs/heads/good"}})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{entities.ZeroHash}, HashesFromInputBytes(reply.Hashes))

	// A call without refs reaches the log too.
	_, err = s.PutRefs(context.Background(), &pb.PutRefsRequest{Server: "s\nx", Project: "p"})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
	_, err = s.XchgRefs(context.Background(), &pb.XchgRefsRequest{Server: "s\nx", Project: "p"})
	require.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
}

// The names that abfs and the git-pusher write today, or tell users to write.
func TestPutRefs_NamesInUse(t *testing.T) {
	names := []struct{ server, project, ref string }{
		{"git.example.com:8080", "platform/build", "HEAD"},
		{"git.example.com:8080", "platform/build", "refs/heads/release@1.0"},
		{"git.example.com:8080", "platform/build", "refs/heads/sm\u00f6rg\u00e5s\u0085"},
		{"git.example.com:8080", "platform/build", "abfs/project-status"},
		{"/", "platform/manifest", "abfs/project-status"},
		{"gerrit.googlesource.com", "tools/hooks/", "refs/gerrit-commit-hooks/stable-abfs"},
		{"default-server", "abfs-meta", "refs/abfs/ws/user/alice/my workspace"},
		{"default-server", "abfs-meta", "config"},
		{"git.example.com:8080", strings.Repeat("p", maxNameLength), "refs/heads/" + strings.Repeat("x", maxNameLength-len("refs/heads/"))},
	}
	require := require.New(t)
	ctx := context.Background()
	dir := t.TempDir()
	backend, err := filebased.New(dir)
	require.NoError(err)
	for _, n := range names {
		require.NoError(putRef(ctx, NewPBServer(backend), n.server, n.project, n.ref, entities.EmptyDirHash), "%q", n)
	}
	require.NoError(backend.Close())

	backend, err = filebased.New(dir)
	require.NoError(err)
	t.Cleanup(func() { _ = backend.Close() })
	for _, n := range names {
		reply, err := NewPBServer(backend).GetRefs(ctx, &pb.GetRefsRequest{Server: n.server, Project: n.project, Refs: []string{n.ref}})
		require.NoError(err, "%q", n)
		require.Equal([]entities.Hash{entities.EmptyDirHash}, HashesFromInputBytes(reply.Hashes), "%q after a restart", n)
	}

	// abfs acl update without --project, and a project with a space. The file-based backend can't store them.
	for _, project := range []string{"", "a b"} {
		require.Error(putRef(ctx, NewPBServer(backend), "s", project, "acl", entities.EmptyDirHash))
		require.NoError(putRef(ctx, NewPBServer(inmemory.New()), "s", project, "acl", entities.EmptyDirHash))
	}
}

func TestReadRefs_RefusedNames(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s := NewPBServer(inmemory.New())
	for _, n := range [][2]string{{"p", "refs/heads/public/../secret"}, {"p", "."}, {"..", "acl"}, {"p", "acl\nx"}, {"p\r", "acl"}} {
		_, err := s.GetRefs(ctx, &pb.GetRefsRequest{Server: "s", Project: n[0], Refs: []string{"HEAD", n[1]}})
		require.Equal(codes.InvalidArgument, status.Code(err), "%q: %v", n, err)
		_, err = s.SearchRefs(ctx, &pb.SearchRefsRequest{Server: "s", Project: n[0], RefPrefix: n[1]})
		require.Equal(codes.InvalidArgument, status.Code(err), "%q: %v", n, err)
	}
	_, err := s.GetRefs(ctx, &pb.GetRefsRequest{Server: "s\nx", Project: "p"})
	require.Equal(codes.InvalidArgument, status.Code(err), "error: %v", err)
	// Clients search with a slash at the end, or for everything.
	for _, prefix := range []string{"", "refs/abfs/ws/user/alice/"} {
		_, err := s.SearchRefs(ctx, &pb.SearchRefsRequest{Server: "s", RefPrefix: prefix})
		require.NoError(err)
	}
}

// A user who may only write their own refs does not reach the ACLs of the project.
func TestPutRefs_ParentPartWithACLs(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	backend, err := filebased.New(t.TempDir())
	require.NoError(err)
	t.Cleanup(func() { _ = backend.Close() })
	aclFile := filepath.Join(t.TempDir(), "acls.json")
	content, err := json.Marshal([]map[string]any{{"server": "s", "project": "p", "acls": []map[string]any{
		{"path": "refs/heads/main.json", "Writers": []string{"user:admin@example.com"}},
	}}})
	require.NoError(err)
	require.NoError(os.WriteFile(aclFile, content, 0600))
	require.NoError(servers.LoadAndSetACLs(ctx, backend, aclFile))
	before, err := backend.GetRefs(ctx, "s", "p", []string{remote.ACLRef})
	require.NoError(err)

	store := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: backend}))
	s := NewPBServer(servers.NewACLServer(backend, remote.NewACLEvaluator(store)))
	alice := remote.NewContextWithUser(ctx, remote.User{Email: "alice@example.com"})
	require.NoError(putRef(alice, s, "s", "p", "refs/abfs/ws/user/alice/x", entities.EmptyDirHash))
	err = putRef(alice, s, "s", "p", "refs/abfs/ws/user/alice/../../../../../acl", entities.EmptyDirHash)
	require.Equal(codes.InvalidArgument, status.Code(err), "error: %v", err)
	// The backend stores these as "acl" too.
	for _, ref := range []string{"acl/", "/acl", "//acl//"} {
		err = putRef(alice, s, "s", "p", ref, entities.EmptyDirHash)
		require.Equal(codes.PermissionDenied, status.Code(err), "%q: %v", ref, err)
		err = xchgRef(alice, t, s, "s", "p", ref, entities.EmptyDirHash)
		require.Equal(codes.PermissionDenied, status.Code(err), "%q: %v", ref, err)
		require.NotContains(err.Error(), before[0].String())
	}
	after, err := backend.GetRefs(ctx, "s", "p", []string{remote.ACLRef})
	require.NoError(err)
	require.Equal(before, after)
}
