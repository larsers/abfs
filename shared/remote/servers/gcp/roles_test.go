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

package gcp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	grpcserver "github.com/google/abfs/shared/remote/grpc/server"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

const testRolesFile = `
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

var testRoles = map[string]authz.Roles{
	"nobody@example.com": 0,
	"reader@example.com": authz.Reader,
	"writer@example.com": authz.Writer,
	"ci@example.com":     authz.CI,
	"pusher@example.com": authz.Pusher,
	"admin@example.com":  authz.Admin,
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

// roleClient calls a GCP server with a roles file over gRPC.
type roleClient struct {
	*abfsgrpc.PBClient
	conn *grpc.ClientConn
	t    *testing.T
	key  *rsa.PrivateKey
}

func newRoleClient(t *testing.T, s *GCPServer) *roleClient {
	t.Helper()
	require := require.New(t)
	rolesFile := filepath.Join(t.TempDir(), "roles.yaml")
	require.NoError(os.WriteFile(rolesFile, []byte(testRolesFile), 0600))
	roles, err := authz.OpenRolesFile(rolesFile)
	require.NoError(err)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(err)

	oldTransport := http.DefaultTransport
	http.DefaultTransport = &keyServer{oidctest.Server{
		PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "key", Algorithm: "RS256"}},
	}}
	srv, err := grpcserver.NewGRPCServer(&grpcserver.GRPCServerOpts{
		Server:        NewFilterServer(s, nil),
		AuthEnabled:   true,
		AuthAudiences: []string{"a"},
		Roles:         roles,
		MethodRoles:   reapi.MethodRoles,
	})
	http.DefaultTransport = oldTransport
	require.NoError(err)
	reapi.New(s, s, s).Register(srv)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	return &roleClient{PBClient: abfsgrpc.NewPBClient(pb.NewABFSClient(conn)), conn: conn, t: t, key: key}
}

// as returns the context for a call of the user.
func (c *roleClient) as(email string) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	c.t.Cleanup(cancel)
	token := oidctest.SignIDToken(c.key, "key", "RS256", fmt.Sprintf(
		`{"iss":"https://accounts.google.com","aud":"a","sub":"1","email":%q,"email_verified":true,"iat":%d,"exp":%d}`,
		email, time.Now().Unix(), time.Now().Add(time.Hour).Unix()))
	return metadata.AppendToOutgoingContext(ctx, "client-version", servers.ClientMinVersion, "authorization", "Bearer "+token)
}

func putTestObject(t *testing.T, s *GCPServer, obj objects.Object) entities.Hash {
	t.Helper()
	require.NoError(t, obj.Encode())
	require.NoError(t, putRaw(s, obj.GetHash(), obj.GetEncoded()))
	return obj.GetHash()
}

func TestRoles_EveryCall(t *testing.T) {
	const (
		meta    = entities.ABFSMetaProject
		writers = authz.Writer | authz.CI | authz.Pusher
		users   = authz.Writer | authz.CI
	)
	s := newEmulatorCASDBServer(t)
	client := newRoleClient(t, s)
	background := context.Background()
	blob := putTestBlob(t, s, "content")
	treeHash, tree := treeOf(blob)
	require.NoError(t, putRaw(s, treeHash, tree))
	evalRequest := putTestObject(t, s, &binding.EvalRequest{Version: binding.CurrentEvalRequestVersion, Command: "true", EnvVars: blob})
	treeRequest := putTestObject(t, s, &objects.DeepTreeRequest{Version: objects.CurrentDeepTreeRequestVersion, Tree: treeHash})
	require.NoError(t, s.PutRefs(background, "srv", "p", []remote.RefHash{{Ref: "HEAD", Hash: blob}}))

	type testCase struct {
		name  string
		roles authz.Roles
		call  func(ctx context.Context, own string) error
	}
	cases := []testCase{
		{"Headers", authz.AnyRole, func(ctx context.Context, _ string) error {
			_, err := client.Headers(ctx, []remote.Hash{blob})
			return err
		}},
		{"GetObject", authz.AnyRole, func(ctx context.Context, _ string) error {
			reader, err := client.GetObject(ctx, blob)
			if err != nil {
				return err
			}
			_, err = io.Copy(io.Discard, reader)
			return errors.Join(err, reader.Close())
		}},
		{"MapResults", authz.AnyRole, func(ctx context.Context, _ string) error {
			_, err := client.MapResults(ctx, evalRequest)
			return err
		}},
		{"GetRefs", authz.AnyRole, func(ctx context.Context, _ string) error {
			_, err := client.GetRefs(ctx, "srv", "p", []string{"HEAD"})
			return err
		}},
		{"SearchRefs", authz.AnyRole, func(ctx context.Context, _ string) error {
			_, err := client.SearchRefs(ctx, "srv", "", "refs/", 0)
			return err
		}},
		{"PutObject", writers, func(ctx context.Context, _ string) error {
			return client.PutObject(ctx, entities.EmptyFileHash, remote.NewZStdContentReader(entities.EmptyFileContent))
		}},
		{"AddMapResult eval-request", authz.CI | authz.Pusher, func(ctx context.Context, _ string) error {
			return client.AddMapResult(ctx, evalRequest, blob)
		}},
		{"AddMapResult deeptree-request", authz.Pusher, func(ctx context.Context, _ string) error {
			return client.AddMapResult(ctx, treeRequest, treeHash)
		}},
	}
	var removed remote.Hash
	for _, tc := range []struct {
		name  string
		roles authz.Roles
		// An "OWN" in the ref stands for the personal name of the caller.
		project, ref string
		hash         remote.Hash
	}{
		{"own workspace", users, meta, "refs/abfs/ws/user/OWN/x", blob},
		{"remove own workspace", users, meta, "refs/abfs/ws/user/OWN/x", removed},
		{"other workspace", 0, meta, "refs/abfs/ws/user/kim=example.com/x", blob},
		{"own snapshot", users, meta, "refs/abfs/snapshot/user/OWN/x", blob},
		{"own mount", users, meta, "refs/abfs/mount/user/OWN/1", blob},
		{"remove own mount", 0, meta, "refs/abfs/mount/user/OWN/1", removed},
		{"build of CI", authz.CI, meta, "refs/abfs/build/ci/nightly/1", blob},
		{"configuration", 0, meta, "config", blob},
		{"branch", authz.Pusher, "p", "refs/heads/main", blob},
		{"remove a branch", authz.Pusher, "p", "refs/heads/main", removed},
		{"ACLs", 0, "p", "acl", blob},
	} {
		// current returns the value that the exchange must name to succeed.
		current := func(ref string) remote.Hash {
			hashes, err := s.GetRefs(background, "srv", tc.project, []string{ref})
			require.NoError(t, err)
			return hashes[0]
		}
		write := func(method string, call func(ctx context.Context, ref string) error) {
			cases = append(cases, testCase{method + " " + tc.name, tc.roles, func(ctx context.Context, own string) error {
				return call(ctx, strings.ReplaceAll(tc.ref, "OWN", own))
			}})
		}
		write("PutRefs", func(ctx context.Context, ref string) error {
			return client.PutRefs(ctx, "srv", tc.project, []remote.RefHash{{Ref: ref, Hash: tc.hash}})
		})
		write("XchgRef", func(ctx context.Context, ref string) error {
			return client.XchgRef(ctx, "srv", tc.project, ref, tc.hash, current(ref))
		})
		write("XchgRefs", func(ctx context.Context, ref string) error {
			return client.XchgRefs(ctx, "srv", tc.project, []remote.RefXchg{{Ref: ref, Current: current(ref), Desired: tc.hash}})
		})
	}

	for _, tc := range cases {
		for email, role := range testRoles {
			t.Run(tc.name+" as "+email, func(t *testing.T) {
				err := tc.call(client.as(email), authz.PersonalName(email))
				if role&(tc.roles|authz.Admin) != 0 {
					require.NoError(t, err)
				} else {
					require.True(t, abfsgrpc.IsAccessRefusal(err), "error: %v", err)
				}
			})
		}
	}

	name, err := remote.RefUser(client.as("writer@example.com"), client)
	require.NoError(t, err)
	require.Equal(t, "writer=example.com", name)
	_, err = client.Version(client.as("nobody@example.com"))
	require.NoError(t, err)
}

func TestRoles_FailedExchangeHidesValue(t *testing.T) {
	require := require.New(t)
	const workspace = "refs/abfs/ws/user/kim=example.com/x"
	s := newEmulatorCASDBServer(t)
	client := newRoleClient(t, s)
	secret, blob := putTestBlob(t, s, "workspace of kim"), putTestBlob(t, s, "content")
	require.NoError(s.PutRefs(context.Background(), "srv", entities.ABFSMetaProject, []remote.RefHash{{Ref: workspace, Hash: secret}}))
	require.NoError(s.PutRefs(context.Background(), "srv", "p", []remote.RefHash{{Ref: "refs/heads/main", Hash: secret}}))

	exchange := func(email, project, ref string) []error {
		return []error{
			client.XchgRef(client.as(email), "srv", project, ref, blob, blob),
			client.XchgRefs(client.as(email), "srv", project, []remote.RefXchg{{Ref: ref, Current: blob, Desired: blob}}),
		}
	}
	var mismatch *remote.ErrRefMismatch
	for email, role := range testRoles {
		for _, err := range exchange(email, entities.ABFSMetaProject, workspace) {
			if role == authz.Admin {
				require.ErrorAs(err, &mismatch)
				continue
			}
			require.True(abfsgrpc.IsAccessRefusal(err), "%s: %v", email, err)
			require.NotContains(err.Error(), secret.String())
		}
		hashes, err := client.GetRefs(client.as(email), "srv", entities.ABFSMetaProject, []string{workspace})
		switch role {
		case 0:
			require.True(abfsgrpc.IsAccessRefusal(err), "error: %v", err)
		case authz.Admin:
			require.NoError(err)
			require.Equal([]remote.Hash{secret}, hashes)
		default:
			require.NoError(err)
			require.Equal([]remote.Hash{{}}, hashes)
		}
	}
	for _, err := range exchange("pusher@example.com", "p", "refs/heads/main") {
		require.ErrorAs(err, &mismatch)
		require.Equal(secret, mismatch.Actual)
	}
}

// Spanner keeps the slashes of a name, so "refs/abfs//ws/x" is not a workspace for the collector.
func TestRoles_RefsWithEmptyParts(t *testing.T) {
	require := require.New(t)
	const meta = entities.ABFSMetaProject
	s := newEmulatorCASDBServer(t)
	client := newRoleClient(t, s)
	blob := putTestBlob(t, s, "content")
	// These are from the time without roles.
	own := []string{"/refs/abfs/ws/user/writer=example.com/x", "refs/abfs/ws/user/writer=example.com/x"}
	others := []string{
		"/refs/abfs/ws/user/kim=example.com/x",
		"refs/abfs//ws/user/kim=example.com/x",
		"refs/abfs/ws/user/kim=example.com/x/",
		"refs/abfs/ws/user/kim=example.com/x",
	}
	for _, ref := range append(slices.Clone(own), others...) {
		require.NoError(s.PutRefs(context.Background(), "srv", meta, []remote.RefHash{{Ref: ref, Hash: blob}}))
	}

	for _, email := range []string{"writer@example.com", "admin@example.com"} {
		for _, ref := range []string{"/refs/abfs/build/user/writer=example.com/1", "refs/abfs/ws/user/writer=example.com/x/", "refs/abfs//ws/user/writer=example.com/x"} {
			for _, err := range []error{
				client.PutRefs(client.as(email), "srv", meta, []remote.RefHash{{Ref: ref, Hash: blob}}),
				client.XchgRef(client.as(email), "srv", meta, ref, blob, entities.ZeroHash),
				client.XchgRefs(client.as(email), "srv", meta, []remote.RefXchg{{Ref: ref, Desired: blob}}),
			} {
				require.True(abfsgrpc.IsAccessRefusal(err), "%q as %s: %v", ref, email, err)
				require.ErrorContains(err, "without two slashes in a row")
			}
		}
	}

	read := func(email string) (got []string) {
		all := append(slices.Clone(own), others...)
		hashes, err := client.GetRefs(client.as(email), "srv", meta, all)
		require.NoError(err)
		for i, hash := range hashes {
			if hash == blob {
				got = append(got, all[i])
			}
		}
		return got
	}
	search := func(email, project string) (got []string) {
		found, err := client.SearchRefs(client.as(email), "srv", project, "", 0)
		require.NoError(err)
		for _, rh := range found {
			got = append(got, rh.Ref)
		}
		return got
	}
	require.Equal(own, read("writer@example.com"))
	require.Equal(append(slices.Clone(own), others...), read("admin@example.com"))
	for _, project := range []string{meta, ""} {
		require.ElementsMatch(own, search("writer@example.com", project))
		require.ElementsMatch(append(slices.Clone(own), others...), search("admin@example.com", project))
	}
}

// The role check of AddMapResult reads the type of the request. A replica learns the names of most
// types from the objects that it reads, and the first read must have the name already.
func TestRoles_MapResultTypeNewToReplica(t *testing.T) {
	require := require.New(t)
	first := newEmulatorCASDBServer(t)
	blob := putTestBlob(t, first, "content")
	evalRequest := putTestObject(t, first, &binding.EvalRequest{Version: binding.CurrentEvalRequestVersion, Command: "true", EnvVars: blob})
	buildRequest := putTestObject(t, first, &binding.BuildRequest{Version: binding.CurrentBuildRequestVersion, BuildCommand: "true"})
	details := putTestObject(t, first, &binding.MountDetails{Version: binding.CurrentMountDetailsVersion, UserName: "u"})

	customObjTypesMu.Lock()
	customObjTypes, customObjTypeIDs = nil, make(map[string]uint16)
	customObjTypesMu.Unlock()
	replica := createTestServer(t, first.depot)
	replica.casdb, replica.addObject = first.casdb, first.addObject
	replica.projectsByName, replica.projectsByID = make(map[[2]string]int64), make(map[int64][2]string)
	client := newRoleClient(t, replica)

	ci := client.as("ci@example.com")
	require.NoError(client.AddMapResult(ci, evalRequest, blob))
	require.NoError(client.AddMapResult(ci, buildRequest, blob))
	err := client.AddMapResult(ci, details, blob)
	require.True(abfsgrpc.IsAccessRefusal(err), "error: %v", err)
	require.ErrorContains(err, string(binding.ObjectTypeMountDetails))

	var linkErr *remote.ErrObjectLinkValidation
	missing := objects.HashBlobBytes([]byte("never stored"))
	require.ErrorAs(client.AddMapResult(ci, missing, blob), &linkErr)
	require.Equal([]remote.Hash{missing}, linkErr.MissingLinks)
}

// Without link validation, only the role check notices that the type of a request is not known yet.
func TestRoles_MapResultWithoutLinkValidation(t *testing.T) {
	for _, validate := range []bool{true, false} {
		t.Run(fmt.Sprintf("validation=%t", validate), func(t *testing.T) {
			require := require.New(t)
			s := newEmulatorCASDBServer(t)
			s.validateLinks = validate
			client := newRoleClient(t, s)
			ci := client.as("ci@example.com")
			blob := putTestBlob(t, s, "content")
			evalRequest := putTestObject(t, s, &binding.EvalRequest{Version: binding.CurrentEvalRequestVersion, Command: "true", EnvVars: blob})
			from, to := objects.HashBlobBytes([]byte("new request")), objects.HashBlobBytes([]byte("new result"))

			var linkErr *remote.ErrObjectLinkValidation
			require.ErrorAs(client.AddMapResult(ci, from, to), &linkErr)
			require.Equal([]remote.Hash{from, to}, linkErr.MissingLinks)
			require.True(abfsgrpc.IsAccessRefusal(client.AddMapResult(ci, blob, to)))

			err := client.AddMapResult(ci, evalRequest, to)
			if !validate {
				require.NoError(err)
				return
			}
			require.ErrorAs(err, &linkErr)
			require.Equal([]remote.Hash{to}, linkErr.MissingLinks)
		})
	}
}

// A client that is too old for the names of a server with roles writes its records under the OS user
// name. The server refuses them, so the collector knows neither the mount nor the snapshot.
func TestRoles_CollectorMissesRefusedRecords(t *testing.T) {
	require := require.New(t)
	f := newGCFixture(t)
	client := newRoleClient(t, f.s)
	writer := client.as("writer@example.com")
	base := f.commit(f.tree(f.old, f.blob("base file", f.old)), "base", f.old)
	details, pinned := f.mountDetails([]string{base.String()})
	root := f.tree(f.old, f.blob("edited file", f.old))
	snapshot := f.object(&binding.WSSnapshot{Version: binding.CurrentWSSnapshotVersion, MountDetails: details, Snapshot: binding.Snapshot{Root: root}}, f.old)
	records := func(user string) []error {
		var errs []error
		for ref, hash := range map[string]entities.Hash{
			"refs/abfs/mount/user/" + user + "/1":                       details,
			"refs/abfs/snapshot/user/" + user + "/" + snapshot.String(): snapshot,
		} {
			errs = append(errs, client.PutRefs(writer, gcTestHost, entities.ABFSMetaProject, []remote.RefHash{{Ref: ref, Hash: hash}}))
		}
		return errs
	}

	for _, err := range records("writer") {
		require.True(abfsgrpc.IsAccessRefusal(err), "error: %v", err)
	}
	res := f.run(nil)
	require.Zero(res.Report.LiveMounts.Live)
	require.Zero(res.Report.Snapshots.Live)
	requireReachable(t, res, false, base, details, pinned, snapshot, root)

	for _, err := range records("writer=example.com") {
		require.NoError(err)
	}
	res = f.run(nil)
	require.Equal(int64(1), res.Report.LiveMounts.Live)
	require.Equal(int64(1), res.Report.Snapshots.Live)
	require.Equal(&collector.RefCounts{Refs: 1, Roots: 1}, res.Report.Refs[collector.RefMount])
	requireReachable(t, res, true, base, details, pinned, snapshot, root)
}
