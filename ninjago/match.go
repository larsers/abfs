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

package ninjago

import (
	"path"
	"strings"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

type matchFiles struct {
	buildDate          string
	soongBuildDate     string
	soongBuildHostname string
	ignored            *filesystem.IgnoredPaths
}

func newMatchFiles(outDir string, ignoreSoongEnvAvail bool) *matchFiles {
	return &matchFiles{
		buildDate:          path.Join(outDir, "build_date.txt"),
		soongBuildDate:     path.Join(outDir, "soong/build_date.txt"),
		soongBuildHostname: path.Join(outDir, "soong/build_hostname.txt"),
		ignored:            filesystem.NewIgnoredPaths(outDir, ignoreSoongEnvAvail),
	}
}

// isBuildMetadata reports whether p is build metadata that soong_ui rewrites for every
// build, so its content must not decide whether a cached result applies.
func (c *ABFSBackend) isBuildMetadata(p string) bool {
	if strings.HasPrefix(p, c.matchFiles.buildDate) {
		return true
	}
	if strings.HasPrefix(p, c.matchFiles.soongBuildDate) {
		return true
	}
	if strings.HasPrefix(p, c.matchFiles.soongBuildHostname) {
		return true
	}
	return false
}

// isOrderOnlyForcedHonor indicates that if the specified order-only path should be honored as
// order-only, regardless of the OrderOnlyAsRegularInput config.
func (c *ABFSBackend) isOrderOnlyForcedHonor(p string) bool {
	return c.isBuildMetadata(p)
}

func (c *ABFSBackend) orderOnlyAsRegularInput(p string) bool {
	return c.config.OrderOnlyAsRegularInput && !c.isOrderOnlyForcedHonor(p)
}

// ignoreMatch is the proper place to ignore most problematic files. Some of this functionality previously
// existed in tap and would filter out files from the eval response. It was decided a better flow to
// have tap accurately report what happened. And the eval response stores what happened. Then when
// we are matching the read patch against the filesystem (here), we can decide whether to ignore any
// information.
func (c *ABFSBackend) ignoreMatch(ent *entities.PatchEntry) bool {
	// Build rules read the build metadata without declaring it, and stock ninja does not
	// rerun them when it changes.
	if c.isBuildMetadata(ent.Path) {
		return true
	}

	// Ignore the order-only entries
	if ent.State.IsOrderOnly() && !c.orderOnlyAsRegularInput(ent.Path) {
		return true
	}

	if c.matchFiles.ignored.Match(ent.Path) {
		return true
	}

	// Below a Soong top, the repo workspace's git state is at ../.repo and the like.
	return c.chroot != "" && filesystem.IsGitPath(path.Join(c.chroot, ent.Path))
}

func (c *ABFSBackend) cleanMatch(ent *entities.PatchEntry) error {
	if c.ignoreMatch(ent) {
		return nil
	}

	hs, err := c.lookup(ent.Path)
	if err != nil {
		return err
	}
	if hs == notExistsStat {
		return binding.NewMatchError("file %q does not exist", ent.Path)
	}

	if ent.Mode.IsStat() {
		return nil
	}

	if ent.Mode == entities.FileModeDir {
		// Check source directories.
		if !strings.HasPrefix(ent.Path, c.outDir) {
			p := ent.Path
			if ent.Path == "" {
				p = "."
			}

			// Read directory hash
			dh, err := bindcas.DirList(p)
			if err != nil {
				return err
			}
			if dh != ent.Hash {
				return binding.NewMatchError("dir %q list hash is %s, expected %s", p, dh, ent.Hash)
			}
		}
		return nil
	}

	// Ignore the potential stat flag and check modes
	mode := ent.Mode
	mode.UnsetStat()
	if mode != hs.Mode {
		return binding.NewMatchError("file %q mode is %s, expected %s", ent.Path, hs.Mode, ent.Mode)
	}

	// Check the hashes only if it is not a stat
	if !ent.Mode.IsStat() && ent.Hash != hs.Hash {
		return binding.NewMatchError("file %q hash is %s, expected %s", ent.Path, hs.Hash, ent.Hash)
	}
	return nil
}

func (c *ABFSBackend) cacheMatch(resp *binding.EvalResponse, eval *Eval) error {
	reduced, err := c.reduceMatches(resp, eval)
	if err != nil {
		return binding.NewMatchError("cache mismatch (from ninja) for %s req=%s resp=%s: %v", eval.step, eval.req.Hash, resp.Hash, err.Error())
	}

	err = c.abfs.ApplyPatch(reduced, resp.WritePatch, resp.Deletes, c.chroot)
	if !binding.IsMatchError(err) {
		return err
	}
	return binding.NewMatchError("cache mismatch (from fs) for %s req=%s resp=%s: %v", eval.step, eval.req.Hash, resp.Hash, err.Error())
}

func (c *ABFSBackend) reduceMatches(resp *binding.EvalResponse, eval *Eval) (entities.Patch, error) {
	ignoreDirList := filesystem.HasUnstableListings(eval.step.Node.Build.RuleName, eval.step.Node.Targets[0])

	patch := resp.ReadPatch
	reduced := make(entities.Patch, 0)
	add := func(ent *entities.PatchEntry) {
		reduced = append(reduced, ent)
	}
	for _, ent := range patch {
		if c.ignoreMatch(ent) {
			continue
		}

		if ent.State == entities.PatchEntryStateDirModified {
			ent.Hash = entities.ZeroHash
		}
		if ent.Mode == entities.FileModeDir && (ignoreDirList || filesystem.IsUnstableListing(ent.Path, entities.OutDir)) {
			ent.Hash = entities.ZeroHash
		}

		if ent.Mode == entities.FileModeDir {
			add(ent)
			continue
		}

		hs := c.hashes.Get(ent.Path)
		if hs == nil {
			add(ent)
			continue
		}

		if hs == notExistsStat {
			return nil, binding.NewMatchError("file %q does not exist", ent.Path)
		}

		if ent.Mode.IsStat() {
			continue
		}

		// Ignore the stat and check modes
		mode := ent.Mode
		mode.UnsetStat()
		if mode != hs.Mode {
			return nil, binding.NewMatchError("file %q mode is %s, expected %s", ent.Path, hs.Mode, ent.Mode)
		}

		// Check the hashes only if it is not a stat
		if !ent.Mode.IsStat() && ent.Hash != hs.Hash {
			return nil, binding.NewMatchError("file %q hash is %s, expected %s", ent.Path, hs.Hash, ent.Hash)
		}
	}
	return reduced, nil
}
