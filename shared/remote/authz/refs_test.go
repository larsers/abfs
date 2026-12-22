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

package authz

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

const testAgentID = "spiffe://agents.global.org-123.system.id.goog/resources/aiplatform/projects/9/locations/us-central1/reasoningEngines/Fixer"

func TestNeedsToPutRef(t *testing.T) {
	const (
		meta    = entities.ABFSMetaProject
		ownName = "a ref below refs/abfs/ws/user/kim=example.com/, because other names belong to other users"
	)
	kim := Caller{User: remote.User{Email: "kim@example.com"}, Roles: Writer}
	ci := Caller{User: remote.User{Email: "build@acme-ci.iam.gserviceaccount.com"}, Roles: CI}
	agent := Caller{User: remote.User{SPIFFEID: testAgentID}, Roles: Writer}
	agentName := agent.PersonalName()
	pusher := Caller{User: remote.User{Email: "push@example.com"}, Roles: Pusher}
	for _, tc := range []struct {
		name         string
		caller       Caller
		project, ref string
		remove       bool
		want         string
	}{
		{name: "own workspace", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.com/my ws"},
		{name: "remove own workspace", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x", remove: true},
		{name: "own snapshot", caller: kim, project: meta, ref: "refs/abfs/snapshot/user/kim=example.com/x"},
		{name: "service account", caller: ci, project: meta, ref: "refs/abfs/ws/user/build=acme-ci.iam.gserviceaccount.com/x"},
		{name: "letter case of the email", caller: Caller{User: remote.User{Email: "Kim@Example.com"}, Roles: Writer}, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x"},
		{name: "letter case of the ref", caller: kim, project: meta, ref: "refs/abfs/ws/user/Kim=example.com/x", want: ownName},
		{name: "same name in another domain", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.org/x", want: ownName},
		{name: "name without the domain", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim/x", want: ownName},
		{name: "longer name", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.com.au/x", want: ownName},
		{name: "only the name", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.com", want: ownName},
		{name: "not below user", caller: kim, project: meta, ref: "refs/abfs/ws/kim=example.com/x/y", want: ownName},
		{name: "workspace of another user as CI", caller: ci, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x", want: "a ref below refs/abfs/ws/user/build=acme-ci.iam.gserviceaccount.com/, because other names belong to other users"},
		{name: "parent part", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.com/../sam=example.com/x", want: needsAdmin},
		{name: "own name in another project", caller: kim, project: "platform/build", ref: "refs/abfs/ws/user/kim=example.com/x", want: needsAdmin},
		{name: "email without a name", caller: Caller{User: remote.User{Email: "kim/x@example.com"}, Roles: Writer}, project: meta, ref: "refs/abfs/ws/user/kim/x=example.com/x", want: needsAdmin},
		{name: "no email", caller: Caller{Roles: Writer}, project: meta, ref: "refs/abfs/ws/user//x/y", want: needsPlain},
		{name: "reader", caller: Caller{User: remote.User{Email: "kim@example.com"}, Roles: Reader}, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x", want: "the role writer or ci"},
		{name: "old name of a user who is not listed yet", caller: Caller{User: remote.User{Email: "kim@example.com"}}, project: meta, ref: "refs/abfs/ws/user/kim/x", want: "the role writer or ci"},

		{name: "workspace of an agent", caller: agent, project: meta, ref: "refs/abfs/ws/user/" + agentName + "/x", want: needsTemporary},
		{name: "remove a workspace as an agent", caller: agent, project: meta, ref: "refs/abfs/ws/user/" + agentName + "/x", remove: true, want: needsTemporary},
		{name: "workspace of a user as an agent", caller: agent, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x", want: needsTemporary},
		{name: "workspace as an agent without a role", caller: Caller{User: agent.User}, project: meta, ref: "refs/abfs/ws/user/" + agentName + "/x", want: "the role writer or ci"},
		{name: "snapshot of an agent", caller: agent, project: meta, ref: "refs/abfs/snapshot/user/" + agentName + "/x"},
		{name: "record of an agent", caller: agent, project: meta, ref: "refs/abfs/build/user/" + agentName + "/1"},
		{name: "record of an agent as CI", caller: Caller{User: agent.User, Roles: CI}, project: meta, ref: "refs/abfs/build/user/" + agentName + "/1"},
		{name: "record of another agent", caller: agent, project: meta, ref: "refs/abfs/build/user/agent.0123456789abcdef/1", want: "a ref below refs/abfs/build/user/" + agentName + "/, because other names belong to other users"},

		{name: "own record", caller: kim, project: meta, ref: "refs/abfs/build/user/kim=example.com/1"},
		{name: "remove own record", caller: kim, project: meta, ref: "refs/abfs/build/user/kim=example.com/1", remove: true, want: needsAdmin},
		{name: "record of CI as writer", caller: kim, project: meta, ref: "refs/abfs/mount/ci/nightly/1", want: "the role ci"},
		{name: "record of CI", caller: ci, project: meta, ref: "refs/abfs/unmount/ci/nightly/1"},
		{name: "remove a record of CI", caller: ci, project: meta, ref: "refs/abfs/mount/ci/nightly/1", remove: true, want: needsAdmin},
		{name: "record of another user as CI", caller: ci, project: meta, ref: "refs/abfs/build-start/user/kim=example.com/1", want: "a ref below refs/abfs/build-start/user/build=acme-ci.iam.gserviceaccount.com/ or outside refs/abfs/build-start/user/, because other names belong to other users"},
		{name: "unknown kind", caller: ci, project: meta, ref: "refs/abfs/other/user/build=acme-ci.iam.gserviceaccount.com/1", want: needsAdmin},

		{name: "branch", caller: pusher, project: "platform/build", ref: "refs/heads/main"},
		{name: "remove a branch", caller: pusher, project: "platform/build", ref: "refs/heads/main", remove: true},
		{name: "status", caller: pusher, project: "platform/build", ref: "abfs/project-status"},
		{name: "HEAD", caller: pusher, project: "platform/build", ref: "HEAD"},
		{name: "branch with the name of a protected ref", caller: pusher, project: "platform/build", ref: "refs/heads/acl"},
		{name: "branch as CI", caller: ci, project: "platform/build", ref: "refs/heads/main", want: "the role pusher"},
		{name: "ACLs", caller: pusher, project: "platform/build", ref: "acl", want: needsAdmin},
		{name: "ACLs with a slash", caller: pusher, project: "platform/build", ref: "/acl/", want: needsPlain},
		{name: "configuration", caller: pusher, project: "platform/build", ref: "config", want: needsAdmin},
		{name: "ABFS ref", caller: pusher, project: "platform/build", ref: "refs/abfs/x", want: needsAdmin},
		{name: "configuration of clients", caller: pusher, project: meta, ref: "config", want: needsAdmin},
		{name: "branch of the ABFS project", caller: pusher, project: meta, ref: "refs/heads/main", want: needsAdmin},
		{name: "workspace as pusher", caller: pusher, project: meta, ref: "refs/abfs/ws/user/push=example.com/x", want: "the role writer or ci"},
		{name: "empty project", caller: pusher, project: "", ref: "refs/heads/main", want: needsAdmin},
		{name: "empty ref", caller: pusher, project: "platform/build", ref: "", want: needsAdmin},

		{name: "admin", caller: Caller{User: remote.User{Email: "sam@example.com"}, Roles: Admin}, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x", remove: true},
		{name: "slash at the start as admin", caller: Caller{User: remote.User{Email: "sam@example.com"}, Roles: Admin}, project: meta, ref: "/config", want: needsPlain},
		{name: "slash at the start", caller: kim, project: meta, ref: "/refs/abfs/build/user/kim=example.com/1", want: needsPlain},
		{name: "slash at the end", caller: kim, project: meta, ref: "refs/abfs/ws/user/kim=example.com/x/", want: needsPlain},
		{name: "two slashes", caller: ci, project: meta, ref: "refs/abfs/mount//ci/1", want: needsPlain},
		{name: "branch with two slashes", caller: pusher, project: "platform/build", ref: "refs/heads//main", want: needsPlain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.caller.NeedsToPutRef(tc.project, tc.ref, tc.remove))
		})
	}
}

func TestNeedsToReadRef(t *testing.T) {
	const meta = entities.ABFSMetaProject
	kim := Caller{User: remote.User{Email: "kim@example.com"}, Roles: Reader}
	for _, tc := range []struct {
		project, ref string
		want         bool
	}{
		{meta, "refs/abfs/ws/user/kim=example.com/x", true},
		{meta, "refs/abfs/ws/user/sam=example.com/x", false},
		{meta, "refs/abfs/ws/user/kim=example.org/x", false},
		{meta, "refs/abfs//ws/user/sam=example.com/x", false},
		{meta, "/refs/abfs/ws/user/sam=example.com/x", false},
		{meta, "refs/abfs/ws/user//sam=example.com/x/", false},
		{meta, "/refs/abfs/ws/user/kim=example.com/x", true},
		{meta, "refs/abfs/ws/user/kim=example.com/../sam=example.com/x", false},
		{meta, "refs/abfs/ws/user/sam", false},
		{meta, "refs/abfs/snapshot/user/sam=example.com/x", false},
		{"", "refs/abfs/ws/user/sam=example.com/x/abfs-meta", false},
		{meta, "refs/abfs/mount/user/sam=example.com/1", true},
		{meta, "refs/abfs/build/ci/nightly/1", true},
		{meta, "config", true},
		{"platform/build", "refs/heads/main", true},
		{"platform/build", "acl", true},
	} {
		require.Equal(t, tc.want, kim.NeedsToReadRef(tc.project, tc.ref) == "", "%q in %q", tc.ref, tc.project)
		admin := Caller{User: remote.User{Email: "admin@example.com"}, Roles: Admin}
		require.Empty(t, admin.NeedsToReadRef(tc.project, tc.ref))
	}
}

// The error of a refused exchange tells the caller the value of the ref.
func TestWriteImpliesRead(t *testing.T) {
	const meta = entities.ABFSMetaProject
	refs := []struct{ project, ref string }{
		{"platform/build", "refs/heads/main"},
		{"platform/build", "acl"},
		{"platform/build", "refs/abfs/ws/user/sam=example.com/x"},
		{"", "refs/abfs/ws/user/sam=example.com/x/abfs-meta"},
		{meta, "config"},
		{meta, "refs/abfs/other/x/y/z"},
	}
	for _, kind := range append(append([]string{}, buildRecords...), privateRefs...) {
		for _, name := range []string{"user/kim=example.com/x", "user/sam=example.com/x", "user/kim/x", "ci/nightly/x", "user//kim=example.com/x"} {
			refs = append(refs, struct{ project, ref string }{meta, "refs/abfs/" + kind + "/" + name})
		}
	}
	writable := 0
	for roles := range AnyRole + 1 {
		caller := Caller{User: remote.User{Email: "kim@example.com"}, Roles: roles}
		for _, r := range refs {
			for _, remove := range []bool{false, true} {
				if caller.NeedsToPutRef(r.project, r.ref, remove) == "" {
					writable++
					require.Empty(t, caller.NeedsToReadRef(r.project, r.ref), "%q in %q as %s", r.ref, r.project, roles)
				}
			}
		}
	}
	require.NotZero(t, writable)
}
