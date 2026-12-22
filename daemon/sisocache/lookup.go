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
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"syscall"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	pb "github.com/google/abfs/daemon/sisocache/proto"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
)

const (
	defaultPageSize = 10
	// maxInputDirs ends the walk through the inputs of a result, whose messages can name more directories than they have
	// bytes. A result above it is dropped.
	maxInputDirs = 1 << 20
)

// ListActions returns the actions stored under a lookup key whose results match the mount, as far as the client cannot
// check that itself.
func (s *Server) ListActions(ctx context.Context, req *pb.ListActionsRequest) (*pb.ListActionsResponse, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	if sess.env.IsZero() {
		return nil, status.Error(codes.NotFound, errNoEnvironment.Error())
	}
	if req.DigestFunction != re.DigestFunction_UNKNOWN && req.DigestFunction != re.DigestFunction_SHA256 {
		return nil, status.Errorf(codes.InvalidArgument, "unsupported digest function %s", req.DigestFunction)
	}
	key, err := newLookupKey(sess, req.InstanceName, req.LookupKey)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	l := &lookup{
		server:    s,
		sess:      sess,
		key:       key.Hash,
		lookupKey: req.LookupKey,
		pageSize:  int(req.PageSize),
		tried:     make(map[entities.Hash]struct{}),
	}
	if l.pageSize <= 0 {
		l.pageSize = defaultPageSize
	}
	found, err := l.run(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		// The code of err must not get through, see toStatus.
		return nil, status.Errorf(codes.Unavailable, "failed to look up %s: %v", req.LookupKey, err)
	}
	if len(found) == 0 {
		return nil, status.Errorf(codes.NotFound, "no result for lookup key %s", req.LookupKey)
	}

	step := requestMetadataOf(ctx).ActionId
	resp := &pb.ListActionsResponse{}
	for _, c := range found {
		for hash, message := range c.messages {
			sess.messages.Add(hash, message, int64(len(message)+sha256.Size))
		}
		sess.results.Add(resultKey{step: step, action: c.actionHash}, c.result, int64(proto.Size(c.result)))
		resp.Actions = append(resp.Actions, c.action)
	}
	return resp, nil
}

// GetActionResult implements ActionCacheServer.
func (s *Server) GetActionResult(ctx context.Context, req *re.GetActionResultRequest) (*re.ActionResult, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	action, err := reapi.ParseSHA256Digest(req.DigestFunction, req.ActionDigest)
	if err != nil {
		return nil, err
	}
	result, ok := sess.results.Get(resultKey{step: requestMetadataOf(ctx).ActionId, action: action.Hash})
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no result for action %s", action.Hash)
	}
	return result, nil
}

// candidate is a stored result with its messages parsed.
type candidate struct {
	hash       entities.Hash
	action     *re.Action
	actionHash entities.SHA256
	result     *re.ActionResult
	tree       *inputTree
	// messages are the command and the directories.
	messages   map[entities.SHA256][]byte
	extraReads entities.Patch
	attributes []binding.REAPIAttributes
	outputs    []binding.REAPIOutput
	// differentInput is the first input in the output directory that differs, if there is one.
	differentInput string
}

func newCandidate(stored *binding.REAPILookupResult) (*candidate, error) {
	c := &candidate{
		hash:       stored.Hash,
		action:     &re.Action{},
		actionHash: sha256.Sum256(stored.Action),
		result:     &re.ActionResult{},
		messages:   make(map[entities.SHA256][]byte, 1+len(stored.Directories)),
		extraReads: stored.ExtraReads,
		attributes: stored.Attributes,
		outputs:    stored.Outputs,
	}
	c.messages[sha256.Sum256(stored.Command)] = stored.Command
	for _, dir := range stored.Directories {
		c.messages[sha256.Sum256(dir)] = dir
	}
	if err := parseMessage(stored.Action, c.action); err != nil {
		return nil, fmt.Errorf("invalid action: %w", err)
	}
	if err := proto.Unmarshal(stored.ActionResult, c.result); err != nil {
		return nil, fmt.Errorf("invalid action result: %w", err)
	}
	command, err := parseDigest(c.action.CommandDigest)
	if err != nil {
		return nil, err
	}
	if _, err := c.message(command); err != nil {
		return nil, err
	}
	root, err := parseDigest(c.action.InputRootDigest)
	if err != nil {
		return nil, err
	}
	c.tree, err = readInputTree(root, c.message)
	return c, err
}

func (c *candidate) message(d reapi.SHA256Digest) ([]byte, error) {
	message, ok := c.messages[d.Hash]
	if d.IsEmpty() || ok && int64(len(message)) == d.Size {
		return message, nil
	}
	return nil, fmt.Errorf("message %s is not in the result", d.Hash)
}

// lookup is one call of ListActions.
type lookup struct {
	server *Server
	sess   *session
	// key is the hash of the key object, which has lookupKey in it.
	key       entities.Hash
	lookupKey string
	pageSize  int
	tried     map[entities.Hash]struct{}
	found     candidates
	// complete is a result that the client can use for sure, as far as its inputs go. The client gets it alone.
	complete *candidate
	// incomplete are results that match, except that the output directory does not have all their inputs now. The client
	// would not use them, so they must not take the place of others.
	incomplete candidates
}

// candidates has each action once.
type candidates []*candidate

func (c candidates) has(action entities.SHA256) bool {
	for _, other := range c {
		if other.actionHash == action {
			return true
		}
	}
	return false
}

func (l *lookup) run(ctx context.Context) (candidates, error) {
	for i := range 2 {
		if i > 0 {
			l.server.metrics.refreshes.Add(ctx, 1)
			if err := l.server.store.RefreshMapResults(ctx, l.key); entities.IgnoreNotExistErr(err) != nil {
				return nil, fmt.Errorf("failed to refresh the results: %w", err)
			}
		}
		hashes, err := l.server.store.MapResults(ctx, l.key)
		if entities.IgnoreNotExistErr(err) != nil {
			return nil, fmt.Errorf("failed to read the results: %w", err)
		}
		for _, hash := range hashes {
			if err := l.try(ctx, hash); err != nil {
				return nil, err
			}
			if l.complete != nil {
				if len(l.withPairs(ctx, candidates{l.complete})) > 0 {
					break
				}
				// The lookup goes on as if the result were not stored.
				l.complete = nil
			}
			if len(l.found) == l.pageSize {
				break
			}
		}
		if l.complete != nil || len(l.found) > 0 {
			for _, c := range l.incomplete {
				l.drop(ctx, c.hash, droppedOutput, filesystem.NewMatchError("file %s differs", c.differentInput))
			}
		}
		if l.complete != nil {
			return candidates{l.complete}, nil
		}
		if len(l.found) > 0 {
			return l.withPairs(ctx, l.found), nil
		}
	}
	return l.withPairs(ctx, l.incomplete), nil
}

// withPairs adds the pairs of the outputs of the results that the client gets, which asks for their content by SHA-256.
// It drops a result whose pairs contradict known ones.
func (l *lookup) withPairs(ctx context.Context, found candidates) candidates {
	var kept candidates
	for _, c := range found {
		pairs := make([]filesystem.HashPair, len(c.outputs))
		for i, out := range c.outputs {
			pairs[i] = filesystem.HashPair(out)
		}
		if err := l.server.pairs.Add(pairs...); err != nil {
			l.drop(ctx, c.hash, droppedHashPair, err)
			continue
		}
		kept = append(kept, c)
	}
	return kept
}

// drop logs a result that does not match only with the debug setting, because that is normal.
func (l *lookup) drop(ctx context.Context, hash entities.Hash, reason string, err error) {
	l.server.metrics.drop(ctx, reason)
	if l.server.debug || !filesystem.IsMatchError(err) {
		log.Printf("Dropped result %s of lookup key %s (%s): %v", hash, l.lookupKey, reason, err)
	}
}

// try adds a result to found or incomplete, or drops it. It fails only if the store or the mount does.
func (l *lookup) try(ctx context.Context, hash entities.Hash) error {
	if _, ok := l.tried[hash]; ok {
		return nil
	}
	l.tried[hash] = struct{}{}
	if err := ctx.Err(); err != nil {
		return err
	}
	content, err := l.server.store.GetObject(ctx, hash)
	if err != nil {
		if entities.IsNotExist(err) {
			l.drop(ctx, hash, droppedMissing, filesystem.NewMatchError("%v", err))
			return nil
		}
		return fmt.Errorf("failed to fetch result %s: %w", hash, err)
	}
	c, err := l.decode(hash, content)
	if err != nil {
		l.drop(ctx, hash, droppedUnreadable, err)
		return nil
	}
	if l.found.has(c.actionHash) {
		return nil
	}

	if err := l.matchExtraReads(ctx, c); err != nil {
		if !filesystem.IsMatchError(err) {
			return fmt.Errorf("failed to compare the reads of result %s: %w", hash, err)
		}
		l.drop(ctx, hash, droppedExtraRead, err)
		return nil
	}
	m := &inputMatcher{server: l.server, sess: l.sess, tree: c.tree, complete: true}
	matched, err := m.matchDir(ctx, "", c.tree.root)
	if err != nil {
		return fmt.Errorf("failed to compare the inputs of result %s: %w", hash, err)
	}
	if !matched {
		l.drop(ctx, hash, droppedSource, filesystem.NewMatchError("file %s differs", m.source))
		return nil
	}
	c.differentInput = m.output
	switch {
	case c.differentInput == "" && m.complete:
		l.complete = c
	case c.differentInput == "":
		l.found = append(l.found, c)
	case len(l.incomplete) < l.pageSize && !l.incomplete.has(c.actionHash):
		l.incomplete = append(l.incomplete, c)
	}
	return nil
}

func (l *lookup) decode(hash entities.Hash, content []byte) (*candidate, error) {
	stored := &binding.REAPILookupResult{}
	if err := stored.Decode(hash, content); err != nil {
		return nil, err
	}
	if stored.Key != l.key {
		return nil, errors.New("it belongs to another lookup key")
	}
	return newCandidate(stored)
}

// matchExtraReads compares what the step saw and the messages do not show.
func (l *lookup) matchExtraReads(ctx context.Context, c *candidate) error {
	// Matches does not compare modes, so it gets only the directories.
	var dirs entities.Patch
	want := slices.Clone(c.attributes)
	for _, read := range c.extraReads {
		if read.Mode.IsFileOrSymlink() {
			want = append(want, binding.REAPIAttributes{Path: read.Path, Mode: read.Mode, Hash: read.Hash})
		} else {
			dirs = append(dirs, read)
		}
	}
	if err := l.server.matches(ctx, dirs); err != nil {
		return err
	}
	paths := make([]string, len(want))
	for i, w := range want {
		paths[i] = w.Path
	}
	stats, err := l.server.hashStats(ctx, "", paths)
	if err != nil {
		return err
	}
	for i, w := range want {
		got := stats[i]
		if got.Mode != w.Mode {
			return filesystem.NewMatchError("mode is %s but expected %s for %s", got.Mode, w.Mode, w.Path)
		}
		if i >= len(c.attributes) {
			if got.Hash != w.Hash {
				return filesystem.NewMatchError("file hash is %s but expected %s for %s", got.Hash, w.Hash, w.Path)
			}
			continue
		}
		if w.Mode.IsFile() && got.Size != w.Size {
			return filesystem.NewMatchError("size is %d but expected %d for %s", got.Size, w.Size, w.Path)
		}
		if w.Mode == entities.FileModeSymlink && got.Hash != w.Hash {
			return filesystem.NewMatchError("link hash is %s but expected %s for %s", got.Hash, w.Hash, w.Path)
		}
	}
	return nil
}

// matches is Matches, except that a path below something that is now a file does not match.
func (s *Server) matches(ctx context.Context, patch entities.Patch) error {
	err := s.mnt.Matches(ctx, 1, "", patch)
	if errors.Is(err, syscall.ENOTDIR) {
		return filesystem.NewMatchError("%v", err)
	}
	return err
}

// hashStats returns no mode for a path that does not exist.
func (s *Server) hashStats(ctx context.Context, dir string, names []string) ([]entities.HashStat, error) {
	if len(names) == 0 {
		return nil, nil
	}
	stats, errs := s.mnt.HashStats(ctx, 1, dir, names)
	for p, msg := range errs {
		// Only the text of the error is left, so Matches has to tell if the path is there.
		err := s.matches(ctx, entities.Patch{{Path: p, Mode: entities.FileModeRegular | entities.PatchStatOperation}})
		if !filesystem.IsMatchError(err) {
			return nil, fmt.Errorf("failed to stat %s: %s", p, msg)
		}
	}
	return stats, nil
}

// inputMatcher compares the files and links in the messages with the mount. The client does the same with everything, so
// this only decides which results it gets.
type inputMatcher struct {
	server *Server
	sess   *session
	tree   *inputTree
	dirs   int
	// source and output are the first files that differ. An earlier step can still make the one in the output directory.
	source string
	output string
	// complete means that every file and link was compared and is the same.
	complete bool
}

// matchDir returns false if a source file differs.
func (m *inputMatcher) matchDir(ctx context.Context, p string, digest entities.SHA256) (bool, error) {
	// Messages can have the same directory in many places.
	if m.dirs++; m.dirs > maxInputDirs {
		m.source = p
		return false, nil
	}
	dir := m.tree.dirs[digest]
	key := matchedDir{path: p, digest: digest}
	isOutput := m.sess.isOutput(p)
	if len(dir.Files)+len(dir.Symlinks) > 0 && (isOutput && m.output == "" || !isOutput && !m.sess.matched.has(key)) {
		different, complete, err := m.compare(ctx, p, dir)
		if err != nil {
			return false, err
		}
		m.complete = m.complete && complete
		switch {
		case isOutput:
			m.output = different
		case different != "":
			m.source = different
			return false, nil
		case complete:
			m.sess.matched.add(key)
		}
	}
	for _, child := range dir.Directories {
		matched, err := m.matchDir(ctx, path.Join(p, child.Name), entities.NewSHA256(child.Digest.Hash))
		if err != nil || !matched {
			return false, err
		}
	}
	return true, nil
}

// compare returns the path of the first file in dir that differs, or nothing. If it leaves something to the client, the
// comparison is not complete.
func (m *inputMatcher) compare(ctx context.Context, p string, dir *re.Directory) (differentInput string, complete bool, err error) {
	names := make([]string, 0, len(dir.Files)+len(dir.Symlinks))
	for _, f := range dir.Files {
		names = append(names, f.Name)
	}
	for _, link := range dir.Symlinks {
		names = append(names, link.Name)
	}
	stats, err := m.server.hashStats(ctx, p, names)
	if err != nil {
		return "", false, err
	}
	complete = true
	for i, f := range dir.Files {
		stat := stats[i]
		if stat.Mode == entities.FileModeSymlink {
			// Siso replaces a link that leaves the workspace by its target.
			complete = false
			continue
		}
		if !stat.Mode.IsFile() || f.IsExecutable != (stat.Mode == entities.FileModeExecutable) {
			return path.Join(p, f.Name), false, nil
		}
		// The client finds out about a file whose SHA-256 is not known without reading it.
		sha := m.server.pairs.KnownSHA256(stat.Hash)
		if sha.IsZero() {
			complete = false
		} else if sha != entities.NewSHA256(f.Digest.Hash) {
			return path.Join(p, f.Name), false, nil
		}
	}
	for i, link := range dir.Symlinks {
		// A link from the cache reaches the mount later than files, so another one is not a difference yet.
		stat := stats[len(dir.Files)+i]
		if stat.Mode != entities.FileModeSymlink || stat.Hash != objects.HashBlobBytes([]byte(link.Target)) {
			complete = false
		}
	}
	return "", complete, nil
}
