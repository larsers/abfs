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

package sisocache

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
)

// parseMessage fails if the parsed message would not be sent with the same bytes, which is another digest for a client.
func parseMessage(raw []byte, message proto.Message) error {
	if err := proto.Unmarshal(raw, message); err != nil {
		return fmt.Errorf("failed to parse: %w", err)
	}
	again, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		return fmt.Errorf("failed to serialize: %w", err)
	}
	if !bytes.Equal(raw, again) {
		return errors.New("the message changes its digest when it is parsed")
	}
	return nil
}

// inputTree has the directory messages below the input root of an action, each once.
type inputTree struct {
	root entities.SHA256
	dirs map[entities.SHA256]*re.Directory
	// order and messages have the same directories, parsed and as sent. Each one comes after a parent.
	order    []*re.Directory
	messages [][]byte
}

func readInputTree(root reapi.SHA256Digest, read func(reapi.SHA256Digest) ([]byte, error)) (*inputTree, error) {
	tree := &inputTree{root: root.Hash, dirs: make(map[entities.SHA256]*re.Directory)}
	pending := []reapi.SHA256Digest{root}
	for len(pending) > 0 {
		d := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := tree.dirs[d.Hash]; ok {
			continue
		}
		raw, err := read(d)
		if err != nil {
			return nil, fmt.Errorf("failed to read directory message %s: %w", d.Hash, err)
		}
		dir := &re.Directory{}
		if err := parseMessage(raw, dir); err != nil {
			return nil, invalidDirectory(d, err)
		}
		if err := checkDirectory(dir); err != nil {
			return nil, invalidDirectory(d, err)
		}
		tree.dirs[d.Hash] = dir
		tree.order = append(tree.order, dir)
		tree.messages = append(tree.messages, raw)
		for _, child := range dir.Directories {
			childDigest, err := parseDigest(child.Digest)
			if err != nil {
				return nil, invalidDirectory(d, err)
			}
			pending = append(pending, childDigest)
		}
	}
	return tree, nil
}

func invalidDirectory(d reapi.SHA256Digest, err error) error {
	return fmt.Errorf("%w: directory %s: %w", errInvalidMessage, d.Hash, err)
}

// parseDigest is for digests inside of messages. Its errors are no gRPC statuses, because they end up in the text of others.
func parseDigest(d *re.Digest) (reapi.SHA256Digest, error) {
	parsed, err := reapi.ParseSHA256Digest(re.DigestFunction_SHA256, d)
	if err != nil {
		return parsed, errors.New(status.Convert(err).Message())
	}
	return parsed, nil
}

// checkDirectory checks what find and the callers of it rely on.
func checkDirectory(dir *re.Directory) error {
	for _, f := range dir.Files {
		if _, err := parseDigest(f.Digest); err != nil {
			return err
		}
	}
	return cmp.Or(checkNames(dir.Files), checkNames(dir.Directories), checkNames(dir.Symlinks))
}

func checkNames[N interface{ GetName() string }](nodes []N) error {
	for i, n := range nodes {
		name := n.GetName()
		if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
			return fmt.Errorf("invalid name %q", name)
		}
		if i > 0 && name <= nodes[i-1].GetName() {
			return fmt.Errorf("name %q is not sorted", name)
		}
	}
	return nil
}

func findNode[N interface{ GetName() string }](nodes []N, name string) (N, bool) {
	i, ok := slices.BinarySearchFunc(nodes, name, func(n N, name string) int { return strings.Compare(n.GetName(), name) })
	if !ok {
		var none N
		return none, false
	}
	return nodes[i], true
}

// inputNode is what the messages say about a path. All fields are unset if they do not have it.
type inputNode struct {
	file    *re.FileNode
	symlink *re.SymlinkNode
	dir     bool
}

func (n inputNode) found() bool {
	return n.file != nil || n.symlink != nil || n.dir
}

func (t *inputTree) find(p string) inputNode {
	dir := t.dirs[t.root]
	for {
		name, rest, below := strings.Cut(p, "/")
		child, isDir := findNode(dir.Directories, name)
		if below {
			if !isDir {
				return inputNode{}
			}
			dir, p = t.dirs[entities.NewSHA256(child.Digest.Hash)], rest
			continue
		}
		node := inputNode{dir: isDir}
		if f, ok := findNode(dir.Files, name); ok {
			node.file = f
		}
		if l, ok := findNode(dir.Symlinks, name); ok {
			node.symlink = l
		}
		return node
	}
}

// checkReads compares what the step read with the messages, and returns the reads of content and the reads of
// attributes that the messages do not show. The client hashed the files after the step, so they can have changed since the
// step read them.
func (s *Server) checkReads(ctx context.Context, tree *inputTree, tap *filesystem.TapRecord, unstableListings bool) (entities.Patch, []binding.REAPIAttributes, error) {
	var extra entities.Patch
	var attributes []binding.REAPIAttributes
	for _, read := range tap.Reads {
		// Every build has the root.
		if read.Path == "" || read.Path == "." {
			continue
		}
		if read.Mode == entities.FileModeDir {
			entry := &entities.PatchEntry{Path: read.Path, Mode: read.Mode}
			if !unstableListings {
				entry.Hash = read.Hash
			}
			extra = append(extra, entry)
			continue
		}
		node := tree.find(read.Path)
		if read.Mode.IsStat() {
			seen := binding.REAPIAttributes{Path: read.Path, Mode: read.Mode, Size: read.Size, Hash: read.Hash}
			seen.Mode.UnsetStat()
			shown, err := matchesAttributes(node, seen)
			if err != nil {
				return nil, nil, err
			}
			if !shown {
				attributes = append(attributes, seen)
			}
			continue
		}
		shown, err := s.matchesRead(ctx, node, read)
		if err != nil {
			return nil, nil, err
		}
		if !shown {
			extra = append(extra, &entities.PatchEntry{Path: read.Path, Mode: read.Mode, Hash: read.Hash})
		}
	}
	return extra, attributes, nil
}

// matchesAttributes returns false if node does not show all that the step saw, and an error if it contradicts it.
func matchesAttributes(node inputNode, seen binding.REAPIAttributes) (bool, error) {
	switch {
	case !node.found():
		return false, nil
	case seen.Mode == entities.FileModeSymlink:
		return matchesSymlink(node, seen.Path, seen.Hash)
	case !seen.Mode.IsFile():
		return node.dir && seen.Mode.IsDir(), nil
	}
	if node.file == nil || node.file.IsExecutable != (seen.Mode == entities.FileModeExecutable) ||
		seen.Size != node.file.Digest.GetSizeBytes() {
		return false, refuse(refusedInputChanged, "%s got another type, mode or size after the step looked at it", seen.Path)
	}
	return true, nil
}

func matchesSymlink(node inputNode, p string, target entities.Hash) (bool, error) {
	// Siso replaces a link that leaves the workspace by its target, which says nothing about the link.
	if node.symlink == nil {
		return false, nil
	}
	if objects.HashBlobBytes([]byte(node.symlink.Target)) != target {
		return false, refuse(refusedInputChanged, "link %s changed after the step read it", p)
	}
	return true, nil
}

// matchesRead returns false if node does not show all of read, and an error if it contradicts it.
func (s *Server) matchesRead(ctx context.Context, node inputNode, read *entities.PatchEntry) (bool, error) {
	switch {
	case read.Mode == entities.FileModeSymlink:
		return matchesSymlink(node, read.Path, read.Hash)
	case !node.found():
		return false, nil
	case node.file == nil || node.file.IsExecutable != (read.Mode == entities.FileModeExecutable):
		return false, refuse(refusedInputChanged, "%s got another type or mode after the step read it", read.Path)
	}
	sha, err := s.sha256Of(ctx, read.Hash)
	if err != nil {
		return false, asRefusal(fmt.Errorf("failed to hash %s: %w", read.Path, err))
	}
	if sha != entities.NewSHA256(node.file.Digest.Hash) {
		return false, refuse(refusedInputChanged, "%s changed after the step read it", read.Path)
	}
	return true, nil
}

func (s *Server) sha256Of(ctx context.Context, hash entities.Hash) (entities.SHA256, error) {
	if sha := s.pairs.KnownSHA256(hash); !sha.IsZero() {
		return sha, nil
	}
	pair, err := s.pairs.Make(ctx, hash)
	return pair.SHA256, err
}
