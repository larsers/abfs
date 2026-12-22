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
	"fmt"
	"slices"
	"strings"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

const (
	// configRef holds the central configuration of clients, git-pushers and ARES.
	configRef = "config"

	needsAdmin = "the role admin"
	needsPlain = "a ref name without a slash at the start or the end and without two slashes in a row"
	// An agent that is deployed again can have another ID, and named workspaces never expire.
	needsTemporary = "a temporary workspace (abfs mount --tmp-ws), because agents can't save named ones"
)

var (
	// buildRecords are the kinds of refs/abfs/<kind>/ that every role can read.
	buildRecords = []string{"mount", "unmount", "build-start", "build"}
	// privateRefs are the kinds that only their owner can read.
	privateRefs = []string{"ws", "snapshot"}
)

// splitRef returns the parts of a ref without empty ones, which the file-based backend drops too.
// It returns false if a part is "." or "..". The Spanner backend keeps the empty parts, and a ref from
// the time without roles can have some, so who may read it depends on the name without them.
func splitRef(ref string) ([]string, bool) {
	parts := strings.FieldsFunc(ref, func(r rune) bool { return r == '/' })
	return parts, !slices.Contains(parts, ".") && !slices.Contains(parts, "..")
}

// isABFSRef reports whether a ref is below refs/abfs.
func isABFSRef(parts []string) bool {
	return len(parts) >= 2 && parts[0] == "refs" && parts[1] == "abfs"
}

// owns reports whether the ref is below refs/abfs/<kind>/user/<name of the caller>.
func (c Caller) owns(parts []string) bool {
	name := c.PersonalName()
	return name != "" && isABFSRef(parts) && len(parts) >= 6 && parts[3] == "user" && parts[4] == name
}

// OwnsRef reports whether the ref is a personal one of the caller.
func (c Caller) OwnsRef(project, ref string) bool {
	parts, ok := splitRef(ref)
	return ok && project == entities.ABFSMetaProject && c.owns(parts)
}

// NeedsToPutRef returns what the caller lacks to write a ref, or to remove it. It returns an empty
// string if the caller may do that. Nobody may write a ref with an empty part: the collector and the
// searches of clients would not see "refs/abfs//ws/x" as a workspace.
func (c Caller) NeedsToPutRef(project, ref string, remove bool) string {
	if ref != "" && slices.Contains(strings.Split(ref, "/"), "") {
		return needsPlain
	}
	if c.Has(Admin) {
		return ""
	}
	parts, ok := splitRef(ref)
	if !ok || len(parts) == 0 || project == "" {
		return needsAdmin
	}
	if project != entities.ABFSMetaProject {
		if isABFSRef(parts) || parts[0] == remote.ACLRef || parts[0] == configRef {
			return needsAdmin
		}
		if !c.Has(Pusher) {
			return "the role pusher"
		}
		return ""
	}

	if !isABFSRef(parts) || len(parts) < 4 {
		return needsAdmin
	}
	kind := parts[2]
	isRecord := slices.Contains(buildRecords, kind)
	switch {
	case !isRecord && !slices.Contains(privateRefs, kind), isRecord && remove:
		return needsAdmin
	case isRecord && parts[3] != "user":
		if !c.Has(CI) {
			return "the role ci"
		}
		return ""
	case !c.Has(Writer | CI):
		return "the role writer or ci"
	case kind == "ws" && c.SPIFFEID != "":
		return needsTemporary
	case c.owns(parts):
		return ""
	}
	name := c.PersonalName()
	if name == "" {
		return needsAdmin
	}
	// In a trial, every client writes under the OS user name. The answer to that is not to make the
	// caller an admin, so this says what the caller may write.
	allowed := fmt.Sprintf("a ref below refs/abfs/%s/user/%s/", kind, name)
	if isRecord && c.Has(CI) {
		allowed += fmt.Sprintf(" or outside refs/abfs/%s/user/", kind)
	}
	return allowed + ", because other names belong to other users"
}

// NeedsToReadRef returns what the caller lacks to read a ref, or an empty string.
func (c Caller) NeedsToReadRef(project, ref string) string {
	if c.Has(Admin) {
		return ""
	}
	parts, ok := splitRef(ref)
	// The file-based backend finds "<ref>/abfs-meta" in the empty project.
	inMeta := project == entities.ABFSMetaProject || project == ""
	private := inMeta && isABFSRef(parts) && len(parts) > 2 && slices.Contains(privateRefs, parts[2])
	if !ok || private && !c.OwnsRef(project, ref) {
		return "the role admin to read the workspaces and snapshots of others"
	}
	return ""
}
