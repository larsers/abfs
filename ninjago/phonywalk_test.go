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
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/ninja-go/build"
	"github.com/google/ninja-go/graph"
	"github.com/google/ninja-go/ninja"
	ninjaruntime "github.com/google/ninja-go/runtime"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
)

type phonyWalkGraphBackend struct{}

func (phonyWalkGraphBackend) GraphLoading() error                   { return nil }
func (phonyWalkGraphBackend) GraphLoaded(*graph.Graph) error        { return nil }
func (phonyWalkGraphBackend) GetDeps(*graph.Node) ([]string, error) { return nil, nil }

// phonyWalkRequest loads builds without the ninja-go parser and returns the eval request
// of out/result, with srcs as existing files.
func phonyWalkRequest(t *testing.T, builds []*ninja.Build, srcs ...string) *binding.EvalRequest {
	t.Helper()
	ctx := context.WithValue(context.Background(), ninjaruntime.RunParamsKey, &ninjaruntime.RunParameters{
		CliFlags: &ninjaruntime.CliFlags{ConcurrencyLevel: 2},
	})
	ctx = context.WithValue(ctx, ninjaruntime.BackendKey, graph.GraphBackend(phonyWalkGraphBackend{}))

	n := &ninja.NinjaFile{
		FileName: "build.ninja",
		Rules:    []*ninja.Rule{{Name: "touch", Command: "touch $out"}},
		Builds:   builds,
	}
	for _, b := range n.Builds {
		b.NinjaFile = n.FileName
	}
	require.NoError(t, ninja.ExpandNinja(ctx, n))
	files := ninja.NewFiles(n.FileName)
	files.AddFile(n.FileName, n)
	g := graph.NewGraph()
	require.NoError(t, g.Load(ctx, files, []string{"out/result"}, false))

	t.Chdir(t.TempDir())
	c := NewABFSBackend()
	c.config = &Configuration{}
	c.graph = g
	c.matchFiles = newMatchFiles("out", false)
	c.startHashFetchers()
	t.Cleanup(func() {
		close(c.hashFetchC)
		c.pendingJobs.Wait()
	})
	require.NoError(t, c.collectInitialHashes())
	for _, p := range srcs {
		c.hashes.Put(p, &HashStat{Hash: entities.EmptyFileHash, Mode: entities.FileModeRegular})
	}

	step := build.NewStep(g.Targets.Get("out/result"))
	step.LoadCommand()
	done := make(chan struct{})
	var req *binding.EvalRequest
	var err error
	go func() {
		defer close(done)
		req, err = c.toEvalRequest(step)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("toEvalRequest did not return within 10s")
	}
	require.NoError(t, err)
	return req
}

// phonyBuild returns "build out: phony ins || orderOnlys". It copies the lists, since
// ninja.ExpandNinja rewrites them in place from several goroutines.
func phonyBuild(out string, ins, orderOnlys []string) *ninja.Build {
	return &ninja.Build{
		Outputs:         []string{out},
		RuleName:        "phony",
		Inputs:          slices.Clone(ins),
		OrderOnlyInputs: slices.Clone(orderOnlys),
	}
}

func TestToEvalRequest_PhonyWalk(t *testing.T) {
	// a_i and b_i both depend on a_{i+1} and b_{i+1}, so a_i is reached by 2^i paths.
	var ladder []*ninja.Build
	for i := 0; i < 64; i++ {
		next := []string{fmt.Sprintf("a%d", i+1), fmt.Sprintf("b%d", i+1)}
		if i == 63 {
			next = []string{"src/f"}
		}
		ladder = append(ladder,
			phonyBuild(fmt.Sprintf("a%d", i), next, nil),
			phonyBuild(fmt.Sprintf("b%d", i), next, nil))
	}

	type entry struct {
		path      string
		orderOnly bool
	}
	tests := []struct {
		name   string
		builds []*ninja.Build
		srcs   []string
		want   []entry
	}{
		{
			name: "many paths to one phony target",
			builds: append(ladder, &ninja.Build{
				Outputs: []string{"out/result"}, RuleName: "touch", Inputs: []string{"a0", "b0"},
			}),
			srcs: []string{"src/f"},
			want: []entry{{"src/f", false}},
		},
		{
			// The first path that reaches an input decides its state, as before.
			name: "phony target reached order-only first, then as a regular input",
			builds: []*ninja.Build{
				phonyBuild("shared", []string{"src/f"}, nil),
				phonyBuild("first", nil, []string{"shared"}),
				phonyBuild("second", []string{"shared", "src/g"}, nil),
				{Outputs: []string{"out/result"}, RuleName: "touch", Inputs: []string{"first", "second"}},
			},
			srcs: []string{"src/f", "src/g"},
			want: []entry{{"src/f", true}, {"src/g", false}},
		},
		{
			name: "phony target listed directly after a walk through it",
			builds: []*ninja.Build{
				phonyBuild("shared", []string{"src/f"}, nil),
				phonyBuild("outer", []string{"shared", "src/g"}, nil),
				{Outputs: []string{"out/result"}, RuleName: "touch", Inputs: []string{"outer", "shared"}},
			},
			srcs: []string{"src/f", "src/g"},
			want: []entry{{"src/f", false}, {"src/g", false}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := phonyWalkRequest(t, tt.builds, tt.srcs...)
			var got []entry
			for _, e := range req.InputPatch {
				got = append(got, entry{e.Path, e.State.IsOrderOnly()})
			}
			require.Equal(t, tt.want, got)
		})
	}
}
