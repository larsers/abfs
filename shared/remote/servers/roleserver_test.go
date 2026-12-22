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

package servers_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

const metaProject = entities.ABFSMetaProject

var (
	evalRequest  = objects.HashBlobBytes([]byte("eval request"))
	buildRequest = objects.HashBlobBytes([]byte("build request"))
	treeRequest  = objects.HashBlobBytes([]byte("deeptree request"))
	lookupKey    = objects.HashBlobBytes([]byte("reapi lookup key"))
	actionKey    = objects.HashBlobBytes([]byte("reapi action key"))
	missing      = objects.HashBlobBytes([]byte("missing"))
	someHash     = objects.HashBlobBytes([]byte("something"))
)

// recordingStore answers every call, and records those that a check let through.
type recordingStore struct {
	calls      []string
	headersErr error
	found      []remote.ProjectRefHash
	refs       []string
}

func (s *recordingStore) Headers(_ context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	s.calls = append(s.calls, "Headers")
	types := map[remote.Hash]entities.ObjectType{
		evalRequest:  binding.ObjectTypeEvalRequest,
		buildRequest: binding.ObjectTypeBuildRequest,
		treeRequest:  objects.ObjectTypeDeepTreeRequest,
		lookupKey:    binding.ObjectTypeREAPILookupKey,
		actionKey:    binding.ObjectTypeREAPIActionKey,
	}
	headers := make([]entities.ObjectHeader, len(keys))
	for i, key := range keys {
		headers[i].Type = types[key]
	}
	return headers, s.headersErr
}

func (s *recordingStore) SHA256(context.Context, []remote.Hash) ([]entities.SHA256, error) {
	s.calls = append(s.calls, "SHA256")
	return nil, nil
}

func (s *recordingStore) GetObject(context.Context, remote.Hash) (remote.ContentReadCloser, error) {
	s.calls = append(s.calls, "GetObject")
	return nil, nil
}

func (s *recordingStore) PutObject(context.Context, remote.Hash, remote.ContentReadCloser) error {
	s.calls = append(s.calls, "PutObject")
	return nil
}

func (s *recordingStore) MapResults(context.Context, remote.Hash) ([]remote.Hash, error) {
	s.calls = append(s.calls, "MapResults")
	return nil, nil
}

func (s *recordingStore) AddMapResult(context.Context, remote.Hash, remote.Hash) error {
	s.calls = append(s.calls, "AddMapResult")
	return nil
}

// GetRefs returns a hash made from the name of each ref.
func (s *recordingStore) GetRefs(_ context.Context, _, _ string, refs []string) ([]remote.Hash, error) {
	s.calls = append(s.calls, "GetRefs")
	s.refs = refs
	hashes := make([]remote.Hash, len(refs))
	for i, ref := range refs {
		hashes[i] = objects.HashBlobBytes([]byte(ref))
	}
	return hashes, nil
}

func (s *recordingStore) SearchRefs(context.Context, string, string, string, int) ([]remote.ProjectRefHash, error) {
	s.calls = append(s.calls, "SearchRefs")
	return s.found, nil
}

func (s *recordingStore) PutRefs(context.Context, string, string, []remote.RefHash) error {
	s.calls = append(s.calls, "PutRefs")
	return nil
}

func (s *recordingStore) XchgRef(context.Context, string, string, string, remote.Hash, remote.Hash) error {
	s.calls = append(s.calls, "XchgRef")
	return nil
}

func (s *recordingStore) XchgRefs(context.Context, string, string, []remote.RefXchg) error {
	s.calls = append(s.calls, "XchgRefs")
	return nil
}

func (s *recordingStore) Mark(context.Context, remote.Hash, string, string) (int64, error) {
	s.calls = append(s.calls, "Mark")
	return 0, nil
}

func (s *recordingStore) Version(context.Context) (string, error) {
	s.calls = append(s.calls, "Version")
	return "", nil
}

func (s *recordingStore) WhoAmI(context.Context) (string, error) {
	s.calls = append(s.calls, "WhoAmI")
	return "", nil
}

func (s *recordingStore) Close() error { return nil }

var testRoles = map[string]authz.Roles{
	"nobody@example.com": 0,
	"reader@example.com": authz.Reader,
	"writer@example.com": authz.Writer,
	"ci@example.com":     authz.CI,
	"pusher@example.com": authz.Pusher,
	"admin@example.com":  authz.Admin,
}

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

func openRoles(t *testing.T, content string) *authz.RolesFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "roles.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	roles, err := authz.OpenRolesFile(path)
	require.NoError(t, err)
	return roles
}

// callerContext returns the context that a call of the user has below the gate.
func callerContext(roles *authz.RolesFile, email string) context.Context {
	user := remote.User{Email: email}
	return authz.NewContext(remote.NewContextWithUser(context.Background(), user), roles.Caller(user))
}

func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

type roleTestCase struct {
	name string
	// method is the call that reaches the store.
	method string
	// roles may make the call, besides admin.
	roles authz.Roles
	// open calls need no role.
	open bool
	call func(ctx context.Context, s remote.RemoteCloser, own string) error
}

func roleTestCases() []roleTestCase {
	const (
		anyRole = authz.AnyRole
		writers = authz.Writer | authz.CI | authz.Pusher
		users   = authz.Writer | authz.CI
		results = authz.CI | authz.Pusher
	)
	type server = remote.RemoteCloser
	addMapResult := func(from remote.Hash) func(context.Context, server, string) error {
		return func(ctx context.Context, s server, _ string) error { return s.AddMapResult(ctx, from, someHash) }
	}
	cases := []roleTestCase{
		{"Headers", "Headers", anyRole, false, func(ctx context.Context, s server, _ string) error { _, err := s.Headers(ctx, nil); return err }},
		{"SHA256", "SHA256", anyRole, false, func(ctx context.Context, s server, _ string) error { _, err := s.SHA256(ctx, nil); return err }},
		{"GetObject", "GetObject", anyRole, false, func(ctx context.Context, s server, _ string) error { _, err := s.GetObject(ctx, someHash); return err }},
		{"MapResults", "MapResults", anyRole, false, func(ctx context.Context, s server, _ string) error { _, err := s.MapResults(ctx, someHash); return err }},
		{"GetRefs", "GetRefs", anyRole, false, func(ctx context.Context, s server, _ string) error {
			_, err := s.GetRefs(ctx, "s", "p", []string{"HEAD"})
			return err
		}},
		{"SearchRefs", "SearchRefs", anyRole, false, func(ctx context.Context, s server, _ string) error {
			_, err := s.SearchRefs(ctx, "s", "p", "", 0)
			return err
		}},
		{"PutObject", "PutObject", writers, false, func(ctx context.Context, s server, _ string) error {
			return s.PutObject(ctx, someHash, remote.NewReaderFromBytes(nil))
		}},
		{"AddMapResult eval-request", "AddMapResult", results, false, addMapResult(evalRequest)},
		{"AddMapResult build-request", "AddMapResult", results, false, addMapResult(buildRequest)},
		{"AddMapResult deeptree-request", "AddMapResult", authz.Pusher, false, addMapResult(treeRequest)},
		{"AddMapResult reapi-lookup-key", "AddMapResult", results, false, addMapResult(lookupKey)},
		// Only the Remote Execution API service writes these for others, after its own checks.
		{"AddMapResult reapi-action-key", "AddMapResult", authz.Pusher, false, addMapResult(actionKey)},
		{"Mark", "Mark", 0, false, func(ctx context.Context, s server, _ string) error {
			_, err := s.Mark(ctx, someHash, "k", "v")
			return err
		}},
		{"Version", "Version", 0, true, func(ctx context.Context, s server, _ string) error { _, err := s.Version(ctx); return err }},
		{"WhoAmI", "WhoAmI", 0, true, func(ctx context.Context, s server, _ string) error { _, err := s.WhoAmI(ctx); return err }},
	}

	var removed remote.Hash
	for _, tc := range []struct {
		name  string
		roles authz.Roles
		// An "OWN" in the ref stands for the personal name of the caller.
		project, ref string
		hash         remote.Hash
	}{
		{"own workspace", users, metaProject, "refs/abfs/ws/user/OWN/x", someHash},
		{"remove own workspace", users, metaProject, "refs/abfs/ws/user/OWN/x", removed},
		{"other workspace", 0, metaProject, "refs/abfs/ws/user/kim=example.com/x", someHash},
		{"own snapshot", users, metaProject, "refs/abfs/snapshot/user/OWN/x", someHash},
		{"own mount", users, metaProject, "refs/abfs/mount/user/OWN/1", someHash},
		{"remove own mount", 0, metaProject, "refs/abfs/mount/user/OWN/1", removed},
		{"mount of CI", authz.CI, metaProject, "refs/abfs/mount/ci/nightly/1", someHash},
		{"remove a mount of CI", 0, metaProject, "refs/abfs/mount/ci/nightly/1", removed},
		{"build of another user", 0, metaProject, "refs/abfs/build/user/kim=example.com/1", someHash},
		{"configuration", 0, metaProject, "config", someHash},
		{"branch", authz.Pusher, "p", "refs/heads/main", someHash},
		{"remove a branch", authz.Pusher, "p", "refs/heads/main", removed},
		{"ACLs", 0, "p", "acl", someHash},
		{"ABFS ref in another project", 0, "p", "refs/abfs/ws/user/OWN/x", someHash},
	} {
		write := func(method string, call func(ctx context.Context, s server, ref string) error) {
			cases = append(cases, roleTestCase{method + " " + tc.name, method, tc.roles, false, func(ctx context.Context, s server, own string) error {
				return call(ctx, s, strings.ReplaceAll(tc.ref, "OWN", own))
			}})
		}
		write("PutRefs", func(ctx context.Context, s server, ref string) error {
			return s.PutRefs(ctx, "s", tc.project, []remote.RefHash{{Ref: ref, Hash: tc.hash}})
		})
		write("XchgRef", func(ctx context.Context, s server, ref string) error {
			return s.XchgRef(ctx, "s", tc.project, ref, tc.hash, evalRequest)
		})
		write("XchgRefs", func(ctx context.Context, s server, ref string) error {
			return s.XchgRefs(ctx, "s", tc.project, []remote.RefXchg{{Ref: ref, Current: evalRequest, Desired: tc.hash}})
		})
	}
	return cases
}

func TestRoleServer(t *testing.T) {
	captureLog(t)
	roles := openRoles(t, testRolesFile)
	for _, tc := range roleTestCases() {
		for email, role := range testRoles {
			t.Run(tc.name+" as "+email, func(t *testing.T) {
				store := &recordingStore{}
				err := tc.call(callerContext(roles, email), servers.NewRoleServer(store), authz.PersonalName(email))
				if tc.open || role&(tc.roles|authz.Admin) != 0 {
					require.NoError(t, err)
					require.Contains(t, store.calls, tc.method)
					return
				}
				var denied *remote.ErrPermissionDenied
				require.ErrorAs(t, err, &denied)
				require.ErrorContains(t, err, email+" needs ")
				require.NotContains(t, store.calls, tc.method)
			})
		}
	}
}

func TestRoleServer_NoCaller(t *testing.T) {
	// A user alone is not enough, the gate must have looked up the roles.
	ctx := remote.NewContextWithUser(context.Background(), remote.User{Email: "admin@example.com"})
	for _, tc := range roleTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			store := &recordingStore{}
			err := tc.call(ctx, servers.NewRoleServer(store), "admin=example.com")
			if tc.open {
				require.NoError(t, err)
				return
			}
			var denied *remote.ErrPermissionDenied
			require.ErrorAs(t, err, &denied)
			require.Empty(t, store.calls)
		})
	}
}

func TestRoleServer_Audit(t *testing.T) {
	logs := captureLog(t)
	for _, tc := range roleTestCases() {
		for email, role := range testRoles {
			t.Run(tc.name+" as "+email, func(t *testing.T) {
				// Each case has its own file, so that the log has the first refusal of each.
				roles := openRoles(t, "audit: true\n"+testRolesFile)
				logs.Reset()
				store := &recordingStore{}
				require.NoError(t, tc.call(callerContext(roles, email), servers.NewRoleServer(store), authz.PersonalName(email)))
				require.Contains(t, store.calls, tc.method)
				if tc.open || role&(tc.roles|authz.Admin) != 0 {
					require.NotContains(t, logs.String(), "Would refuse")
				} else {
					require.Contains(t, logs.String(), "Would refuse")
					require.Contains(t, logs.String(), email)
				}
			})
		}
	}
}

func TestRoleServer_MapResultTypeUnknown(t *testing.T) {
	require := require.New(t)
	captureLog(t)
	roles := openRoles(t, testRolesFile)
	store := &recordingStore{}
	s := servers.NewRoleServer(store)

	// The store of this test does not check links, as with --no-link-validation.
	err := s.AddMapResult(callerContext(roles, "ci@example.com"), missing, someHash)
	var linkErr *remote.ErrObjectLinkValidation
	require.ErrorAs(err, &linkErr)
	require.Equal([]remote.Hash{missing, someHash}, linkErr.MissingLinks)
	require.Equal([]string{"Headers"}, store.calls)
	require.ErrorAs(s.AddMapResult(callerContext(roles, "ci@example.com"), missing, treeRequest), &linkErr)
	require.Equal([]remote.Hash{missing}, linkErr.MissingLinks)
	require.NotContains(store.calls, "AddMapResult")
	// The type of the result says nothing about the request.
	var denied *remote.ErrPermissionDenied
	require.ErrorAs(s.AddMapResult(callerContext(roles, "ci@example.com"), treeRequest, evalRequest), &denied)
	// Whether a missing result is an error is up to the store.
	require.NoError(s.AddMapResult(callerContext(roles, "ci@example.com"), evalRequest, missing))
	store.calls = nil
	// The role comes first, or a client would upload the object for nothing.
	require.ErrorAs(s.AddMapResult(callerContext(roles, "writer@example.com"), missing, someHash), &denied)
	require.Empty(store.calls)
	require.NoError(s.AddMapResult(callerContext(roles, "pusher@example.com"), missing, someHash))

	store = &recordingStore{headersErr: errors.New("backend unavailable")}
	s = servers.NewRoleServer(store)
	require.ErrorContains(s.AddMapResult(callerContext(roles, "ci@example.com"), evalRequest, someHash), "backend unavailable")
	require.NotContains(store.calls, "AddMapResult")

	audit := callerContext(openRoles(t, "audit: true\n"+testRolesFile), "ci@example.com")
	require.NoError(s.AddMapResult(audit, evalRequest, someHash))
	require.NoError(servers.NewRoleServer(&recordingStore{}).AddMapResult(audit, missing, someHash))
}

func TestRoleServer_OneRefusedRef(t *testing.T) {
	captureLog(t)
	store := &recordingStore{}
	ctx := callerContext(openRoles(t, testRolesFile), "pusher@example.com")
	err := servers.NewRoleServer(store).PutRefs(ctx, "s", "p", []remote.RefHash{{Ref: "refs/heads/main", Hash: someHash}, {Ref: "acl", Hash: someHash}})
	require.ErrorContains(t, err, `PutRefs of "acl" in project "p": pusher@example.com needs the role admin`)
	err = servers.NewRoleServer(store).XchgRefs(ctx, "s", "p", []remote.RefXchg{{Ref: "refs/heads/main", Desired: someHash}, {Ref: "acl", Desired: someHash}})
	require.ErrorContains(t, err, `XchgRefs of "acl" in project "p": pusher@example.com needs the role admin`)
	require.Empty(t, store.calls)
}

func TestRoleServer_NoRefs(t *testing.T) {
	captureLog(t)
	for _, audit := range []string{"", "audit: true\n"} {
		roles := openRoles(t, audit+testRolesFile)
		for email, role := range testRoles {
			store := &recordingStore{}
			s, ctx := servers.NewRoleServer(store), callerContext(roles, email)
			for _, err := range []error{s.PutRefs(ctx, "s", "p", nil), s.XchgRefs(ctx, "s", "p", nil)} {
				if audit != "" || role&(authz.Writer|authz.CI|authz.Pusher|authz.Admin) != 0 {
					require.NoError(t, err, email)
				} else {
					require.ErrorContains(t, err, email+" needs the role writer, ci or pusher")
				}
			}
			require.Empty(t, store.calls)
		}
	}
}

func TestRoleServer_GetRefsOfOthers(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	const (
		own    = "refs/abfs/ws/user/writer=example.com/x"
		other  = "refs/abfs/ws/user/kim=example.com/x"
		record = "refs/abfs/mount/user/kim=example.com/1"
	)
	hashOf := func(ref string) remote.Hash { return objects.HashBlobBytes([]byte(ref)) }
	get := func(roles, email string, refs ...string) ([]remote.Hash, []string) {
		store := &recordingStore{}
		hashes, err := servers.NewRoleServer(store).GetRefs(callerContext(openRoles(t, roles), email), "s", metaProject, refs)
		require.NoError(err)
		return hashes, store.refs
	}

	hashes, asked := get(testRolesFile, "writer@example.com", other, own, other, record)
	require.Equal([]remote.Hash{{}, hashOf(own), {}, hashOf(record)}, hashes)
	require.Equal([]string{own, record}, asked)
	require.Contains(logs.String(), "Refused: permission denied on GetRefs of \""+other+"\"")
	hashes, asked = get(testRolesFile, "ci@example.com", other)
	require.Equal([]remote.Hash{{}}, hashes)
	require.Empty(asked)
	hashes, _ = get(testRolesFile, "admin@example.com", other, own)
	require.Equal([]remote.Hash{hashOf(other), hashOf(own)}, hashes)
	hashes, _ = get("audit: true\n"+testRolesFile, "ci@example.com", other, own)
	require.Equal([]remote.Hash{hashOf(other), hashOf(own)}, hashes)
}

func TestRoleServer_SearchAcrossProjects(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	visible := []remote.ProjectRefHash{
		{Project: "platform/build", Ref: "refs/heads/main", Hash: someHash},
		{Project: metaProject, Ref: "refs/abfs/ws/user/writer=example.com/x", Hash: someHash},
		{Project: metaProject, Ref: "refs/abfs/build/user/kim=example.com/1", Hash: someHash},
		{Project: "platform/build", Ref: "refs/abfs/ws/user/kim=example.com/x", Hash: someHash},
	}
	hidden := []remote.ProjectRefHash{
		{Project: metaProject, Ref: "refs/abfs/ws/user/kim=example.com/x", Hash: someHash},
		{Project: metaProject, Ref: "refs/abfs/ws//user/kim=example.com/x", Hash: someHash},
		{Project: metaProject, Ref: "refs/abfs/snapshot/user/kim=example.com/x", Hash: someHash},
	}
	store := &recordingStore{found: append(append([]remote.ProjectRefHash{}, hidden...), visible...)}
	s := servers.NewRoleServer(store)
	search := func(roles, email string) []remote.ProjectRefHash {
		result, err := s.SearchRefs(callerContext(openRoles(t, roles), email), "s", "", "refs/abfs/ws", 0)
		require.NoError(err)
		return result
	}
	require.Equal(visible, search(testRolesFile, "writer@example.com"))
	require.Equal(store.found, search(testRolesFile, "admin@example.com"))
	require.Empty(logs.String())
	require.Equal(store.found, search("audit: true\n"+testRolesFile, "writer@example.com"))
	require.Contains(logs.String(), "Would refuse without audit: true: permission denied on SearchRefs")
}

func TestACLServerWithRoles(t *testing.T) {
	captureLog(t)
	const (
		newName = "refs/abfs/ws/user/writer=example.com/x"
		oldName = "refs/abfs/ws/user/writer/x"
	)
	roles := openRoles(t, testRolesFile)
	trial := openRoles(t, "audit: true\n"+testRolesFile)
	alone := func(email string) context.Context {
		return remote.NewContextWithUser(context.Background(), remote.User{Email: email})
	}
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		project, ref string
		allowed      bool
	}{
		{"new name", callerContext(roles, "writer@example.com"), metaProject, newName, true},
		{"old name", callerContext(roles, "writer@example.com"), metaProject, oldName, false},
		{"no ACL for the branch", callerContext(roles, "pusher@example.com"), "p", "refs/heads/main", false},
		// Not even an admin passes without an ACL.
		{"admin", callerContext(roles, "admin@example.com"), metaProject, newName, false},
		{"old name in a trial", callerContext(trial, "writer@example.com"), metaProject, oldName, true},
		{"new name in a trial", callerContext(trial, "writer@example.com"), metaProject, newName, false},
		{"old name without roles", alone("writer@example.com"), metaProject, oldName, true},
		{"old name in another project without roles", alone("writer@example.com"), "p", oldName, true},
		{"new name without roles", alone("writer@example.com"), metaProject, newName, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			backend := inmemory.New()
			store := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: backend}))
			s := servers.NewACLServer(backend, remote.NewACLEvaluator(store))
			if _, ok := authz.FromContext(tc.ctx); ok {
				s = servers.NewRoleServer(s)
			}
			err := s.PutRefs(tc.ctx, "s", tc.project, []remote.RefHash{{Ref: tc.ref, Hash: entities.EmptyDirHash}})
			xchgErr := s.XchgRef(tc.ctx, "s", tc.project, tc.ref, entities.EmptyDirHash, entities.EmptyDirHash)
			listErr := s.XchgRefs(tc.ctx, "s", tc.project, []remote.RefXchg{{Ref: tc.ref, Current: entities.EmptyDirHash, Desired: entities.EmptyDirHash}})
			if !tc.allowed {
				var denied *remote.ErrPermissionDenied
				require.ErrorAs(err, &denied)
				require.ErrorAs(xchgErr, &denied)
				require.ErrorAs(listErr, &denied)
				return
			}
			require.NoError(err)
			require.NoError(xchgErr)
			require.NoError(listErr)
			hashes, err := s.GetRefs(tc.ctx, "s", tc.project, []string{tc.ref})
			require.NoError(err)
			require.Equal([]remote.Hash{entities.EmptyDirHash}, hashes)
		})
	}
}
