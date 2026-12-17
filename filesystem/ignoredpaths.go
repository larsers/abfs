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

package filesystem

import (
	"path"
	"strings"
)

// IgnoredPaths tells which paths do not count when a cached result of a build step is compared with a mount.
type IgnoredPaths struct {
	soongTemp        string
	soongMetricsAggr string
	soongBuild       string
	soongEnvAvail    bool
}

// NewIgnoredPaths creates the rules for a build with the given output directory, relative to the workspace.
func NewIgnoredPaths(outDir string, ignoreSoongEnvAvail bool) *IgnoredPaths {
	return &IgnoredPaths{
		soongTemp:        path.Join(outDir, "soong/.temp") + "/",
		soongMetricsAggr: path.Join(outDir, "soong/metrics_aggregation"),
		soongBuild:       path.Join(outDir, "soong/build"),
		soongEnvAvail:    ignoreSoongEnvAvail,
	}
}

// Match reports whether p, relative to the workspace, is ignored.
func (i *IgnoredPaths) Match(p string) bool {
	// Launching build will clear out soong/.temp directory but this can be captured in a patch, ignore for now.
	// Some build steps also leave empty dirs around in it.
	if strings.HasPrefix(p, i.soongTemp) {
		return true
	}

	// soong_ui removes this directory after each before.
	if strings.HasPrefix(p, i.soongMetricsAggr) || strings.HasSuffix(p, "/soong_build_metrics.pb") {
		return true
	}

	// soong_ui rewrites this file on each build.
	if strings.HasPrefix(p, i.soongBuild) && strings.HasSuffix(p, ".ninja.globs_time") {
		return true
	}

	// handle out/.path_interposer_origpath
	if strings.HasSuffix(p, ".path_interposer_origpath") {
		return true
	}

	if i.soongEnvAvail && strings.HasSuffix(p, "/soong/soong.environment.available") {
		return true
	}

	return IsGitPath(p)
}

// Currently, some Android build rules change their input directories. Rust in addition uses library
// directories that might later be mutated by other targets.
// These behaviors can lead to unnecessary mismatches, so we temporarily allow-list them. However, we
// should eventually fix the rules to prevent such changes, as they can cause non-deterministic
// build outcomes (non-hermicity).
var excludeOutDirListingExacts = map[string]bool{
	"":            true,
	"soong":       true,
	"soong/.temp": true,
}

// IsUnstableListing reports whether only the existence of the directory p counts, not the names in it.
func IsUnstableListing(p, outDir string) bool {
	p = strings.TrimPrefix(p, outDir)
	p = strings.TrimPrefix(p, "/")
	if excludeOutDirListingExacts[p] {
		return true
	}

	if strings.HasPrefix(p, "soong/.intermediates/") {
		base := path.Base(p)
		if strings.Contains(base, "static") || strings.Contains(base, "shared") {
			return true
		}
	}

	return IsGitPath(p)
}

// HasUnstableListings reports whether only the existence of directories counts for a build step, not the names in them.
func HasUnstableListings(ruleName, output string) bool {
	return ruleName == "g.rust.rustc" || strings.HasSuffix(output, ".rlib") || strings.HasSuffix(output, ".clippy")
}
