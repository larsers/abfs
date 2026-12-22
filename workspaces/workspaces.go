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

package workspaces

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/user"
)

type Workspaces struct {
	// user is the name that owns the workspaces, or empty before the first call of User.
	user      string
	Store     entities.CASStore
	Cacheman  *client.Client
	LocalOnly bool
}

func NewWorkspaces(store entities.CASStore, cacheman *client.Client, localOnly bool) *Workspaces {
	return &Workspaces{
		Store:     store,
		Cacheman:  cacheman,
		LocalOnly: localOnly,
	}
}

// userName returns what ask returns, or the OS user if the server has no names of its own.
func userName(localOnly bool, ask func() (string, error)) (string, error) {
	if !localOnly {
		name, err := ask()
		if err != nil {
			return "", fmt.Errorf("failed to ask the server for the name of this user: %w", err)
		}
		if name != "" {
			return name, nil
		}
	}
	currUser, err := user.CurrentUser()
	if err != nil {
		return "", fmt.Errorf("failed to get the current user: %w", err)
	}
	return currUser.Username, nil
}

// RecordUserName returns the name for the records of a new mount and for the ref of a snapshot. Both
// have to work while the server is away, so it takes the OS user if there is no answer. That can't
// harm the refs of others: each mount and snapshot has a ref of its own, and a server with roles
// refuses it.
func RecordUserName(localOnly bool, cacheman *client.Client) (string, error) {
	return userName(localOnly, func() (string, error) {
		// Without cacheman there is no answer either.
		name, _ := cacheman.RefUser(true)
		return name, nil
	})
}

// User returns the name that owns the workspaces in refs/abfs/ws/user/. The first call asks for it,
// and later ones return the same name. After an error, the caller must not take the OS user, because
// that can be the workspace of someone else.
func (s *Workspaces) User() (string, error) {
	if s.user != "" {
		return s.user, nil
	}
	ask := func() (string, error) { return s.Cacheman.RefUser(false) }
	if store, ok := s.Store.(interface{ RefUser() (string, error) }); ok {
		// With --no-local-cache, there may be no cacheman.
		ask = store.RefUser
	}
	name, err := userName(s.LocalOnly, ask)
	if err != nil {
		return "", err
	}
	s.user = name
	return name, nil
}

// SetUserFromStatus takes the name from an attached workspace, whatever the server says now. An
// older client left it out, and used the OS user.
func (s *Workspaces) SetUserFromStatus(status binding.WorkspaceStatus) error {
	if status.User != "" {
		s.user = status.User
		return nil
	}
	name, err := userName(true, nil)
	if err != nil {
		return err
	}
	s.user = name
	return nil
}

func (s *Workspaces) StatusFromPath(path string) (binding.WorkspaceStatus, error) {
	root, err := binding.MountRootForSocket(path, entities.ABFSSocketFileName)
	if err != nil {
		return binding.WorkspaceStatus{}, err
	}

	return ReadStatus(root)
}

func (s *Workspaces) wsRef(wsName string) (string, error) {
	name, err := s.User()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("refs/abfs/ws/user/%s/%s", name, wsName), nil
}

func (s *Workspaces) List() (map[string]entities.Hash, error) {
	prefix, err := s.wsRef("")
	if err != nil {
		return nil, err
	}
	refs, err := s.Store.SearchRefs(entities.ABFSMetaServer, entities.ABFSMetaProject, prefix, 0)
	if err != nil {
		return nil, err
	}

	result := make(map[string]entities.Hash, len(refs))
	for _, r := range refs {
		wsName := strings.TrimPrefix(r.Ref, prefix)
		result[wsName] = r.Hash
	}
	return result, nil
}

func (s *Workspaces) SnapshotHash(wsName string) (entities.Hash, error) {
	ref, err := s.wsRef(wsName)
	if err != nil {
		return entities.Hash{}, err
	}
	refs, err := s.Store.GetRefs(entities.ABFSMetaServer, entities.ABFSMetaProject, []string{ref})
	if err != nil {
		return entities.Hash{}, fmt.Errorf("failed to get workspace %s: %w", wsName, err)
	}
	if len(refs) == 0 || refs[0].IsZero() {
		return entities.Hash{}, entities.NotExistErrf("workspace %s does not exist", wsName)
	}
	return refs[0], nil
}

// waitForUpload waits without a limit, because a large upload over a slow line can take long.
func (s *Workspaces) waitForUpload(hash entities.Hash) error {
	return s.Cacheman.WaitFor(0, 1.0, []entities.Hash{hash})
}

func (s *Workspaces) PutSnapshotHash(wsName string, hash, prevHash entities.Hash) error {
	return s.putSnapshotHash(wsName, hash, prevHash, s.waitForUpload)
}

func (s *Workspaces) putSnapshotHash(wsName string, hash, prevHash entities.Hash, waitForUpload func(entities.Hash) error) error {
	ref, err := s.wsRef(wsName)
	if err != nil {
		return err
	}
	if !hash.IsZero() {
		if err := waitForUpload(hash); err != nil {
			return err
		}
	}

	if !prevHash.IsZero() {
		refs, err := s.Cacheman.GetRefs(entities.ABFSMetaServer, entities.ABFSMetaProject, []string{ref})
		if err != nil {
			return err
		}
		if refs[0] != prevHash {
			return fmt.Errorf("cannot update workspace %s to %s, because it has been updated to %s while processing", wsName, hash, refs[0])
		}
	}
	return s.Cacheman.PutRefs(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefHash{
		{
			Ref:  ref,
			Hash: hash,
		},
	}, true)
}

func (s *Workspaces) PutWSSnapshot(ctx context.Context, wsName string, wsSnap *binding.WSSnapshot, prevHash entities.Hash) error {
	return s.putWSSnapshot(ctx, wsName, wsSnap, prevHash, s.waitForUpload)
}

func (s *Workspaces) putWSSnapshot(ctx context.Context, wsName string, wsSnap *binding.WSSnapshot, prevHash entities.Hash, waitForUpload func(entities.Hash) error) error {
	if err := wsSnap.Encode(); err != nil {
		return err
	}

	if err := s.Store.PutObject(ctx, wsSnap.Hash, wsSnap.Encoded); err != nil {
		return err
	}

	if err := s.putSnapshotHash(wsName, wsSnap.Hash, prevHash, waitForUpload); err != nil {
		return err
	}

	return nil
}

func (s *Workspaces) FetchWSSnapshot(ctx context.Context, wsName string) (*binding.WSSnapshot, error) {
	hash, err := s.SnapshotHash(wsName)
	if err != nil {
		return nil, err
	}
	return s.FetchSnapshotByHash(ctx, hash)
}

func (s *Workspaces) FetchSnapshotByHash(ctx context.Context, hash entities.Hash) (*binding.WSSnapshot, error) {
	return binding.FetchObject[binding.WSSnapshot](ctx, s.Store, hash)
}

func (s *Workspaces) Remove(wsName string, prevHash entities.Hash) error {
	return s.PutSnapshotHash(wsName, entities.ZeroHash, prevHash)
}

func (s *Workspaces) Resolve(paths []string) error {
	panic("unimplemented")
}

func (s *Workspaces) Clone(name string, newWS string) error {
	hash, err := s.SnapshotHash(name)
	if err != nil {
		if entities.IsNotExist(err) {
			return clierr.CLIErr("Workspace %s does not exist.", name)
		}
		return err
	}

	if _, err := s.SnapshotHash(newWS); err != nil {
		if !entities.IsNotExist(err) {
			return err
		}
	} else {
		return clierr.CLIErr("Workspace %s already exists.", newWS)
	}

	return s.PutSnapshotHash(newWS, hash, entities.ZeroHash)
}
