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

package servers

import (
	"context"
	"fmt"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
)

// writers may store objects.
const writers = authz.Writer | authz.CI | authz.Pusher

// roleServer checks what the roles of a caller allow. It does not embed the server below it, so that
// a new method does not compile without a check.
type roleServer struct {
	server remote.RemoteCloser
}

var _ remote.RemoteCloser = (*roleServer)(nil)

// NewRoleServer refuses every call whose context has no caller from package authz.
func NewRoleServer(server remote.RemoteCloser) remote.RemoteCloser {
	return &roleServer{server: server}
}

// requireRole returns the caller, or an error if the caller has none of the roles.
func requireRole(ctx context.Context, call string, roles authz.Roles) (authz.Caller, error) {
	caller, ok := authz.FromContext(ctx)
	if !ok {
		return authz.Caller{}, &remote.ErrPermissionDenied{Action: call + ": the caller is unknown"}
	}
	return caller, caller.Require(call, roles)
}

// requireRefWrite returns an error if the caller may not write one of the refs. A zero hash removes
// a ref.
func requireRefWrite(ctx context.Context, call, project string, refs ...remote.RefHash) error {
	caller, err := requireRole(ctx, call, writers)
	if err != nil {
		return err
	}
	for _, rh := range refs {
		if needs := caller.NeedsToPutRef(project, rh.Ref, rh.Hash.IsZero()); needs != "" {
			if err := caller.Refuse(fmt.Sprintf("%s of %q in project %q", call, rh.Ref, project), needs); err != nil {
				return err
			}
		}
	}
	return nil
}

// mayReadRef logs a ref that the caller may not read.
func mayReadRef(caller authz.Caller, call, project, ref string) bool {
	needs := caller.NeedsToReadRef(project, ref)
	return needs == "" || caller.Refuse(fmt.Sprintf("%s of %q in project %q", call, ref, project), needs) == nil
}

// Headers implements remote.RemoteProvider.
func (s *roleServer) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	if _, err := requireRole(ctx, "Headers", authz.AnyRole); err != nil {
		return nil, err
	}
	return s.server.Headers(ctx, keys)
}

// SHA256 implements remote.RemoteProvider.
func (s *roleServer) SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error) {
	if _, err := requireRole(ctx, "SHA256", authz.AnyRole); err != nil {
		return nil, err
	}
	return s.server.SHA256(ctx, keys)
}

// GetObject implements remote.RemoteProvider.
func (s *roleServer) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	if _, err := requireRole(ctx, "GetObject", authz.AnyRole); err != nil {
		return nil, err
	}
	return s.server.GetObject(ctx, key)
}

// PutObject implements remote.RemoteProvider.
func (s *roleServer) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error {
	if _, err := requireRole(ctx, "PutObject", writers); err != nil {
		_ = reader.Close()
		return err
	}
	return s.server.PutObject(ctx, key, reader)
}

// MapResults implements remote.RemoteProvider.
func (s *roleServer) MapResults(ctx context.Context, from remote.Hash) ([]remote.Hash, error) {
	if _, err := requireRole(ctx, "MapResults", authz.AnyRole); err != nil {
		return nil, err
	}
	return s.server.MapResults(ctx, from)
}

// AddMapResult implements remote.RemoteProvider.
func (s *roleServer) AddMapResult(ctx context.Context, from, to remote.Hash) error {
	caller, err := requireRole(ctx, "AddMapResult", authz.CI|authz.Pusher)
	if err != nil {
		return err
	}
	if caller.Has(authz.CI) && !caller.Has(authz.Pusher) {
		if err := s.requireBuildRequest(ctx, caller, from, to); err != nil {
			return err
		}
	}
	return s.server.AddMapResult(ctx, from, to)
}

// requireBuildRequest returns an error if from is not a request to build something. The results of
// other requests decide which sources a client checks out. It looks at to only to name everything that
// a new entry misses in one answer, so that the client uploads both objects at once.
func (s *roleServer) requireBuildRequest(ctx context.Context, caller authz.Caller, from, to remote.Hash) error {
	headers, err := s.server.Headers(ctx, []remote.Hash{from, to})
	if caller.Audit && (err != nil || headers[0].IsEmpty()) {
		// The type is not known yet. If the store checks links, it refuses the entry too, and the client
		// sends it again after the object.
		return nil
	}
	if err != nil {
		return err
	}
	switch objType := headers[0].Type; objType {
	case binding.ObjectTypeEvalRequest, binding.ObjectTypeBuildRequest, binding.ObjectTypeREAPILookupKey:
		return nil
	case "":
		// Clients send the entry first, and the objects that are missing after this error. The server
		// below may not check links, and its answer would come too late here.
		missing := []remote.Hash{from}
		if headers[1].IsEmpty() && to != from {
			missing = append(missing, to)
		}
		return &remote.ErrObjectLinkValidation{MissingLinks: missing}
	default:
		return caller.Refuse(fmt.Sprintf("AddMapResult of type %q", objType), "the role pusher for results other than those of builds")
	}
}

// GetRefs implements remote.RemoteProvider. A ref that the caller may not read has a zero hash, like
// one that does not exist.
func (s *roleServer) GetRefs(ctx context.Context, server, project string, refs []string) ([]remote.Hash, error) {
	caller, err := requireRole(ctx, "GetRefs", authz.AnyRole)
	if err != nil {
		return nil, err
	}
	readable := make([]string, 0, len(refs))
	positions := make([]int, 0, len(refs))
	for i, ref := range refs {
		if mayReadRef(caller, "GetRefs", project, ref) {
			readable = append(readable, ref)
			positions = append(positions, i)
		}
	}
	result := make([]remote.Hash, len(refs))
	if len(readable) == 0 && len(refs) > 0 {
		return result, nil
	}
	hashes, err := s.server.GetRefs(ctx, server, project, readable)
	if err != nil {
		return nil, err
	}
	for i, hash := range hashes {
		result[positions[i]] = hash
	}
	return result, nil
}

// SearchRefs implements remote.RemoteProvider.
func (s *roleServer) SearchRefs(ctx context.Context, server, project, refPrefix string, limit int) ([]remote.ProjectRefHash, error) {
	caller, err := requireRole(ctx, "SearchRefs", authz.AnyRole)
	if err != nil {
		return nil, err
	}
	found, err := s.server.SearchRefs(ctx, server, project, refPrefix, limit)
	if err != nil {
		return nil, err
	}
	result := make([]remote.ProjectRefHash, 0, len(found))
	for _, rh := range found {
		// It is normal that a search finds refs of others, so only a trial logs them.
		if !caller.Audit && caller.NeedsToReadRef(rh.Project, rh.Ref) != "" {
			continue
		}
		if mayReadRef(caller, "SearchRefs", rh.Project, rh.Ref) {
			result = append(result, rh)
		}
	}
	return result, nil
}

// PutRefs implements remote.RemoteProvider.
func (s *roleServer) PutRefs(ctx context.Context, server, project string, refs []remote.RefHash) error {
	if err := requireRefWrite(ctx, "PutRefs", project, refs...); err != nil {
		return err
	}
	if len(refs) == 0 {
		// The file-based store would create a file for the server name.
		return nil
	}
	return s.server.PutRefs(ctx, server, project, refs)
}

// XchgRef implements remote.RemoteProvider. The error for a ref with another value names that value.
// Everybody who may write a ref may read it too.
func (s *roleServer) XchgRef(ctx context.Context, server, project, ref string, desired, current remote.Hash) error {
	if err := requireRefWrite(ctx, "XchgRef", project, remote.RefHash{Ref: ref, Hash: desired}); err != nil {
		return err
	}
	return s.server.XchgRef(ctx, server, project, ref, desired, current)
}

// XchgRefs implements remote.RemoteProvider.
func (s *roleServer) XchgRefs(ctx context.Context, server, project string, refs []remote.RefXchg) error {
	writes := make([]remote.RefHash, len(refs))
	for i, rx := range refs {
		writes[i] = remote.RefHash{Ref: rx.Ref, Hash: rx.Desired}
	}
	if err := requireRefWrite(ctx, "XchgRefs", project, writes...); err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	return s.server.XchgRefs(ctx, server, project, refs)
}

// Mark implements remote.RemoteProvider.
func (s *roleServer) Mark(ctx context.Context, hash remote.Hash, key, value string) (int64, error) {
	if _, err := requireRole(ctx, "Mark", authz.Admin); err != nil {
		return 0, err
	}
	return s.server.Mark(ctx, hash, key, value)
}

// Version implements remote.RemoteProvider. It needs no role.
func (s *roleServer) Version(ctx context.Context) (string, error) {
	return s.server.Version(ctx)
}

// WhoAmI implements remote.RemoteProvider. It needs no role.
func (s *roleServer) WhoAmI(ctx context.Context) (string, error) {
	return s.server.WhoAmI(ctx)
}

// Close implements remote.RemoteCloser.
func (s *roleServer) Close() error {
	return s.server.Close()
}
