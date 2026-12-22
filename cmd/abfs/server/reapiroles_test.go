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
	"path"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/objects"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

const reapiRoles = `
reader:
  - user:reader@example.com
writer:
  - user:writer@example.com
ci:
  - user:ci@example.com
pusher:
  - user:pusher@example.com
admin:
  - user:admin@example.com
`

func gitSHA1Digest(content string) *re.Digest {
	return &re.Digest{Hash: objects.HashBlobBytes([]byte(content)).String(), SizeBytes: int64(len(content))}
}

func (s *rolesServer) upload(email, content string) error {
	resp, err := re.NewContentAddressableStorageClient(s.conn).BatchUpdateBlobs(s.as(email), &re.BatchUpdateBlobsRequest{
		DigestFunction: re.DigestFunction_GITSHA1,
		Requests:       []*re.BatchUpdateBlobsRequest_Request{{Digest: gitSHA1Digest(content), Data: []byte(content)}},
	}, grpc.WaitForReady(true))
	if err != nil {
		return err
	}
	return status.ErrorProto(resp.Responses[0].Status)
}

func (s *rolesServer) storeResult(email, action, output string) error {
	_, err := re.NewActionCacheClient(s.conn).UpdateActionResult(s.as(email), &re.UpdateActionResultRequest{
		DigestFunction: re.DigestFunction_GITSHA1,
		ActionDigest:   gitSHA1Digest(action),
		ActionResult:   &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "out", Digest: gitSHA1Digest(output)}}},
	}, grpc.WaitForReady(true))
	return err
}

func (s *rolesServer) result(email, action string) (*re.ActionResult, error) {
	return re.NewActionCacheClient(s.conn).GetActionResult(s.as(email), &re.GetActionResultRequest{
		DigestFunction: re.DigestFunction_GITSHA1,
		ActionDigest:   gitSHA1Digest(action),
	}, grpc.WaitForReady(true))
}

func TestServeREAPIWithRoles_EveryMethod(t *testing.T) {
	s := startServerWithRoles(t, reapiRoles, "--reapi-enabled")
	writers := map[string]bool{"writer": true, "ci": true, "pusher": true, "admin": true}
	restricted := map[string]map[string]bool{
		"Write": writers, "BatchUpdateBlobs": writers, "RegisterChunkMapping": writers, "SpliceBlob": writers,
		"UpdateActionResult": {"ci": true, "pusher": true, "admin": true},
	}
	methods := []string{
		"google.bytestream.ByteStream/Read", "google.bytestream.ByteStream/Write", "google.bytestream.ByteStream/QueryWriteStatus",
	}
	for _, desc := range []grpc.ServiceDesc{re.Capabilities_ServiceDesc, re.ContentAddressableStorage_ServiceDesc, re.ActionCache_ServiceDesc} {
		for _, m := range desc.Methods {
			methods = append(methods, desc.ServiceName+"/"+m.MethodName)
		}
		for _, m := range desc.Streams {
			methods = append(methods, desc.ServiceName+"/"+m.StreamName)
		}
	}
	require.Len(t, methods, 14)
	for _, method := range methods {
		for _, user := range []string{"nobody", "reader", "writer", "ci", "pusher", "admin"} {
			// The message is wrong for most methods, so a call that the roles allow can fail with another code.
			err := s.conn.Invoke(s.as(user+"@example.com"), "/"+method, &pb.GetVersionRequest{}, &pb.GetVersionReply{}, grpc.WaitForReady(true))
			allowed := user != "nobody"
			if roles, ok := restricted[path.Base(method)]; ok {
				allowed = roles[user]
			}
			require.Equal(t, allowed, status.Code(err) != codes.PermissionDenied, "%s as %s: %v", method, user, err)
		}
	}
}

func TestServeREAPIWithRoles(t *testing.T) {
	require := require.New(t)
	s := startServerWithRoles(t, reapiRoles, "--reapi-enabled")

	for email, want := range map[string]bool{"reader@example.com": false, "writer@example.com": false, "ci@example.com": true} {
		caps, err := re.NewCapabilitiesClient(s.conn).GetCapabilities(s.as(email), &re.GetCapabilitiesRequest{}, grpc.WaitForReady(true))
		require.NoError(err)
		require.Equal(want, caps.CacheCapabilities.ActionCacheUpdateCapabilities.UpdateEnabled, email)
	}
	require.Equal(codes.PermissionDenied, status.Code(s.upload("reader@example.com", "output")))
	require.NoError(s.upload("writer@example.com", "output"))
	for _, email := range []string{"reader@example.com", "writer@example.com"} {
		err := s.storeResult(email, "action", "output")
		require.Equal(codes.PermissionDenied, status.Code(err), "%s: %v", email, err)
		require.ErrorContains(err, email+" needs the role ci or pusher")
	}
	_, err := s.result("reader@example.com", "action")
	require.Equal(codes.NotFound, status.Code(err), "error: %v", err)

	require.NoError(s.storeResult("ci@example.com", "action", "output"))
	got, err := s.result("reader@example.com", "action")
	require.NoError(err)
	require.Equal(gitSHA1Digest("output").Hash, got.OutputFiles[0].Digest.Hash)
	// The same result once more only records its use. That is a write too.
	require.Equal(codes.PermissionDenied, status.Code(s.storeResult("reader@example.com", "action", "output")))
}

func TestServeREAPIWithRoles_RefusedBeforeData(t *testing.T) {
	s := startServerWithRoles(t, reapiRoles, "--reapi-enabled")
	ctx, cancel := context.WithCancel(s.as("reader@example.com"))
	defer cancel()
	stream, err := bytestream.NewByteStreamClient(s.conn).Write(ctx, grpc.WaitForReady(true))
	require.NoError(t, err)
	// The client has sent no message.
	err = stream.RecvMsg(&bytestream.WriteResponse{})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "error: %v", err)
}

func TestServeREAPIWithRoles_Audit(t *testing.T) {
	s := startServerWithRoles(t, "audit: true\n"+reapiRoles, "--reapi-enabled")
	require.NoError(t, s.upload("reader@example.com", "output"))
	require.NoError(t, s.storeResult("reader@example.com", "action", "output"))
}
