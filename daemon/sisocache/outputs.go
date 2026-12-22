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
	"fmt"
	"path"
	"regexp"
	"strings"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
)

// maxTreeFiles ends the walk through the output directories of a step, whose messages can name more files than they have
// bytes. A result above it is not stored.
const maxTreeFiles = 1 << 20

// stepOutputs are the blobs that a result needs. uploads are those of them that are not in ABFS yet.
type stepOutputs struct {
	all     []binding.REAPIOutput
	uploads []binding.REAPIOutput
}

// collectOutputs checks the outputs of a step and names them in ABFS. It stores nothing.
func (s *Server) collectOutputs(ctx context.Context, sess *session, workDir string, result *re.ActionResult, tap *filesystem.TapRecord) (*stepOutputs, error) {
	c := &outputCollector{server: s, sess: sess, seen: make(map[entities.SHA256]struct{}), tap: newTappedFiles(s, tap)}
	for _, f := range result.OutputFiles {
		if err := c.addFile(ctx, path.Join(workDir, f.Path), f.Digest, f.IsExecutable); err != nil {
			return nil, err
		}
	}
	for _, l := range [][]*re.OutputSymlink{result.OutputSymlinks, result.OutputFileSymlinks, result.OutputDirectorySymlinks} { //nolint:staticcheck // the fields of version 2.0
		for _, link := range l {
			if err := c.tap.checkSymlink(path.Join(workDir, link.Path), link.Target); err != nil {
				return nil, err
			}
		}
	}
	for _, dir := range result.OutputDirectories {
		if err := c.addTree(ctx, path.Join(workDir, dir.Path), dir); err != nil {
			return nil, err
		}
	}
	for _, d := range []*re.Digest{result.StdoutDigest, result.StderrDigest} {
		if d == nil {
			continue
		}
		if _, err := c.add(ctx, "the console output", d); err != nil {
			return nil, err
		}
	}
	if err := c.tap.checkLeftOut(tap); err != nil {
		return nil, err
	}
	return &c.outputs, nil
}

type outputCollector struct {
	server  *Server
	sess    *session
	tap     *tappedFiles
	seen    map[entities.SHA256]struct{}
	files   int
	outputs stepOutputs
}

func (c *outputCollector) add(ctx context.Context, what string, reqDigest *re.Digest) (reapi.SHA256Digest, error) {
	d, err := parseDigest(reqDigest)
	if err != nil {
		return d, refuse(refusedOutput, "invalid digest of %s: %w", what, err)
	}
	if _, ok := c.seen[d.Hash]; ok || d.IsEmpty() {
		return d, nil
	}
	c.seen[d.Hash] = struct{}{}

	if pair, ok := c.server.pairs.BySHA256(d.Hash); ok {
		if pair.Size != d.Size {
			return d, refuse(refusedOutput, "%s has %d bytes, not %d", what, pair.Size, d.Size)
		}
		c.outputs.all = append(c.outputs.all, binding.REAPIOutput(pair))
		return d, nil
	}
	upload, ok := c.sess.scratch.open(d)
	if !ok {
		return d, refuse(refusedMissingBlob, "%s was not uploaded", what)
	}
	if err := ctx.Err(); err != nil {
		return d, err
	}
	hash, err := objects.HashBlobReader(d.Size, upload)
	if err != nil {
		return d, fmt.Errorf("failed to hash %s: %w", what, err)
	}
	out := binding.REAPIOutput{SHA256: d.Hash, Hash: hash, Size: d.Size}
	c.outputs.all = append(c.outputs.all, out)
	c.outputs.uploads = append(c.outputs.uploads, out)
	return d, nil
}

func (c *outputCollector) addFile(ctx context.Context, p string, reqDigest *re.Digest, executable bool) error {
	d, err := c.add(ctx, p, reqDigest)
	if err != nil {
		return err
	}
	return c.tap.checkFile(ctx, p, d.Hash, executable)
}

func (c *outputCollector) addTree(ctx context.Context, p string, dir *re.OutputDirectory) error {
	if dir.TreeDigest == nil {
		return refuse(refusedOutput, "output directory %s has no tree", p)
	}
	d, err := c.add(ctx, p, dir.TreeDigest)
	if err != nil {
		return err
	}
	raw, err := c.server.readBlob(ctx, c.sess, d)
	if err != nil {
		return asRefusal(fmt.Errorf("failed to read the tree of %s: %w", p, err))
	}
	tree := &re.Tree{}
	if err := proto.Unmarshal(raw, tree); err != nil {
		return refuse(refusedOutput, "failed to parse the tree of %s: %w", p, err)
	}
	if tree.Root == nil {
		// Siso sends this for a directory that the build declares like a file, and later rejects it as a result.
		return refuse(refusedNoTreeRoot, "the tree of output directory %s has no root", p)
	}
	children := make(map[entities.SHA256]*re.Directory, len(tree.Children))
	for _, child := range tree.Children {
		content, err := proto.MarshalOptions{Deterministic: true}.Marshal(child)
		if err != nil {
			return refuse(refusedOutput, "failed to serialize the tree of %s: %w", p, err)
		}
		children[sha256.Sum256(content)] = child
	}
	return c.addTreeDir(ctx, p, tree.Root, children)
}

func (c *outputCollector) addTreeDir(ctx context.Context, p string, dir *re.Directory, children map[entities.SHA256]*re.Directory) error {
	// A tree can have the same directory in many places.
	if c.files += 1 + len(dir.GetFiles()); c.files > maxTreeFiles {
		return refuse(refusedOutput, "the output directories have more than %d files", maxTreeFiles)
	}
	for _, f := range dir.GetFiles() {
		if err := c.addFile(ctx, path.Join(p, f.Name), f.Digest, f.IsExecutable); err != nil {
			return err
		}
	}
	for _, l := range dir.GetSymlinks() {
		if err := c.tap.checkSymlink(path.Join(p, l.Name), l.Target); err != nil {
			return err
		}
	}
	for _, sub := range dir.GetDirectories() {
		d, err := parseDigest(sub.Digest)
		if err != nil {
			return refuse(refusedOutput, "invalid digest of %s: %w", path.Join(p, sub.Name), err)
		}
		child, ok := children[d.Hash]
		if !ok {
			if !d.IsEmpty() {
				return refuse(refusedOutput, "the tree does not have %s", path.Join(p, sub.Name))
			}
			child = &re.Directory{}
		}
		if err := c.addTreeDir(ctx, path.Join(p, sub.Name), child, children); err != nil {
			return err
		}
	}
	return nil
}

// tappedFiles tells whether an output is what the step left behind. The client hashes the outputs after the step, so
// something else can have changed them, and an output that the step did not touch is from an earlier build.
type tappedFiles struct {
	server *Server
	writes map[string]*entities.PatchEntry
	reads  map[string]*entities.PatchEntry
	// moved are the writes in the sandbox of Siso, by the path that Siso moves outputs to after the step.
	moved map[string]*entities.PatchEntry
	// checked are the paths of the outputs.
	checked map[string]struct{}
}

// sandboxPath matches a path below the directory that Siso makes for a step with nsjail and removes after it. The
// workspace is in src there.
var sandboxPath = regexp.MustCompile(`^(?:.*?/)?nsjail\.[0-9]+/(.+)$`)

func newTappedFiles(s *Server, tap *filesystem.TapRecord) *tappedFiles {
	t := &tappedFiles{
		server:  s,
		writes:  make(map[string]*entities.PatchEntry, len(tap.Writes)),
		reads:   make(map[string]*entities.PatchEntry, len(tap.Reads)),
		moved:   make(map[string]*entities.PatchEntry),
		checked: make(map[string]struct{}),
	}
	for _, w := range tap.Writes {
		t.writes[w.Path] = w
		if m := sandboxPath.FindStringSubmatch(w.Path); m != nil {
			if p, ok := strings.CutPrefix(m[1], "src/"); ok {
				t.moved[p] = w
			}
		}
	}
	for _, r := range tap.Reads {
		t.reads[r.Path] = r
	}
	return t
}

// find returns what the step left at the path of an output.
func (t *tappedFiles) find(p string) (*entities.PatchEntry, error) {
	t.checked[p] = struct{}{}
	// A step can read its output and leave it alone if nothing changes. The old output is then an input too.
	for _, entries := range []map[string]*entities.PatchEntry{t.moved, t.writes, t.reads} {
		if entry, ok := entries[p]; ok {
			return entry, nil
		}
	}
	return nil, refuse(refusedOutput, "the step did not write %s", p)
}

func (t *tappedFiles) checkFile(ctx context.Context, p string, sha entities.SHA256, executable bool) error {
	entry, err := t.find(p)
	if err != nil {
		return err
	}
	if !entry.Mode.IsFile() || entry.Hash.IsZero() || executable != (entry.Mode == entities.FileModeExecutable) {
		return refuse(refusedOutput, "%s is not the file that the step wrote", p)
	}
	known, err := t.server.sha256Of(ctx, entry.Hash)
	if err != nil {
		return asRefusal(fmt.Errorf("failed to hash %s: %w", p, err))
	}
	if known != sha {
		return refuse(refusedOutput, "%s changed after the step", p)
	}
	return nil
}

func (t *tappedFiles) checkSymlink(p, target string) error {
	entry, err := t.find(p)
	if err != nil {
		return err
	}
	if entry.Mode != entities.FileModeSymlink || entry.Hash != objects.HashBlobBytes([]byte(target)) {
		return refuse(refusedOutput, "link %s changed after the step", p)
	}
	return nil
}

// checkLeftOut fails if the step wrote a file that is not an output, because it would be missing after a hit. Siso leaves
// out files in its directory for temporary files and in those that its configuration names for logs.
func (t *tappedFiles) checkLeftOut(tap *filesystem.TapRecord) error {
	ignored := filesystem.NewIgnoredPaths(tap.OutDir, false)
	for _, w := range tap.Writes {
		if _, ok := t.checked[w.Path]; ok || !w.Mode.IsFileOrSymlink() || ignored.Match(w.Path) || sandboxPath.MatchString(w.Path) {
			continue
		}
		return refuse(refusedOutput, "the result does not have %s, which the step wrote", w.Path)
	}
	return nil
}
