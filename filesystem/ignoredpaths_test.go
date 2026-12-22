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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIgnoredPaths(t *testing.T) {
	ignored := NewIgnoredPaths("out", false)
	for p, want := range map[string]bool{
		"out/soong/.temp/sbox/1/a":                       true,
		"out/soong/.temp":                                false,
		"src/soong/.temp/a":                              false,
		"out/soong/metrics_aggregation/a":                true,
		"out/soong_build_metrics.pb":                     true,
		"out/soong/build.product.ninja.globs_time":       true,
		"out/soong/build.product.ninja":                  false,
		"out/.path_interposer_origpath":                  true,
		"build/soong/soong.environment.available":        false,
		"frameworks/base/.git":                           true,
		"frameworks/base/.git/HEAD":                      true,
		"frameworks/base/.gitignore":                     false,
		".repo/projects/build.git/HEAD":                  true,
		"out/build_date.txt":                             false,
		"out/soong/build_date.txt":                       false,
		"out/soong/.intermediates/a/static/gen/a.o":      false,
		"out/soong/.intermediates/a/.temp/notsoong.temp": false,
	} {
		require.Equal(t, want, ignored.Match(p), p)
	}

	ignored = NewIgnoredPaths("out/product", true)
	require.True(t, ignored.Match("build/soong/soong.environment.available"))
	require.True(t, ignored.Match("out/product/soong/.temp/a"))
	require.False(t, ignored.Match("out/soong/.temp/a"))
}

func TestIsUnstableListing(t *testing.T) {
	for p, want := range map[string]bool{
		"":                                    true,
		"out":                                 true,
		"out/soong":                           true,
		"out/soong/.temp":                     true,
		"out/soong/.intermediates/a/b_static": true,
		"out/soong/.intermediates/a/b_shared": true,
		"out/soong/.intermediates/a/gen":      false,
		"out/gen":                             false,
		"frameworks/base":                     false,
		"frameworks/base/.git":                true,
	} {
		require.Equal(t, want, IsUnstableListing(p, "out"), p)
	}
}

func TestHasUnstableListings(t *testing.T) {
	require.True(t, HasUnstableListings("g.rust.rustc", "out/a"))
	require.True(t, HasUnstableListings("rule", "out/liba.rlib"))
	require.True(t, HasUnstableListings("rule", "out/a.clippy"))
	require.False(t, HasUnstableListings("g.cc.cc", "out/a.o"))
}
