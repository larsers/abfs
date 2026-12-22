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
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
)

func TestListActions_Drops(t *testing.T) {
	tests := []struct {
		name   string
		change func(n *node)
		want   codes.Code
	}{
		{name: "nothing changed", change: func(n *node) {}, want: codes.OK},
		{name: "listed directory has another file", change: func(n *node) { n.mnt.write("src/new", "") }, want: codes.NotFound},
		{name: "checked file is gone", change: func(n *node) {
			n.mnt.remove("src/config")
			n.mnt.write("src/config/as_dir", "") // The listing stays the same.
		}, want: codes.NotFound},
		{name: "checked file has other content", change: func(n *node) { n.mnt.write("src/config", "gifnoc") }, want: codes.OK},
		{name: "checked file has another size", change: func(n *node) { n.mnt.write("src/config", "other") }, want: codes.NotFound},
		{name: "checked file has another mode", change: func(n *node) {
			n.mnt.writeMode("src/config", "config", entities.FileModeExecutable)
		}, want: codes.NotFound},
		{name: "checked file is a link", change: func(n *node) {
			n.mnt.writeMode("src/config", "config", entities.FileModeSymlink)
		}, want: codes.NotFound},
		{name: "source file has other content", change: func(n *node) {
			n.mnt.write("src/a.c", "other")
			_, _ = n.mnt.pairs.Make(context.Background(), n.mnt.stat("src/a.c").Hash)
		}, want: codes.NotFound},
		{name: "source file with unknown SHA-256", change: func(n *node) { n.mnt.write("src/a.c", "other") }, want: codes.OK},
		{name: "source file has another mode", change: func(n *node) { n.mnt.write("src/run.sh", "script") }, want: codes.NotFound},
		{name: "damaged result", change: func(n *node) {
			for _, hashes := range n.store.remote.maps {
				n.store.remote.objects[hashes[0]] = []byte("damaged")
			}
		}, want: codes.NotFound},
		{name: "contradicting hash pair", change: func(n *node) {
			_ = n.mnt.pairs.Add(filesystem.HashPair{
				SHA256: entities.NewSHA256(digestOf([]byte("object")).Hash),
				Hash:   entities.NewHash("1111111111111111111111111111111111111111"),
				Size:   6,
			})
		}, want: codes.NotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := newFakeRemote()
			first := newNode(t, remote)
			s := newStep(t, first)
			require.NoError(t, first.run(t, s))

			n := newNode(t, remote)
			prepare(n)
			tt.change(n)
			_, err := n.list(s, 10)
			requireCode(t, tt.want, err)
		})
	}
}

// Siso does not show a file that the step read and then changed.
func TestListActions_ExtraContentRead(t *testing.T) {
	const name = "out/dir/run.sh"
	tests := []struct {
		name   string
		change func(n *node)
		want   codes.Code
	}{
		{name: "same", change: func(n *node) {}, want: codes.OK},
		{name: "other content", change: func(n *node) { n.mnt.writeMode(name, "other", entities.FileModeExecutable) }, want: codes.NotFound},
		{name: "other mode", change: func(n *node) { n.mnt.write(name, "run") }, want: codes.NotFound},
		{name: "link with the content as target", change: func(n *node) { n.mnt.writeMode(name, "run", entities.FileModeSymlink) }, want: codes.NotFound},
		{name: "gone", change: func(n *node) { n.mnt.remove(name) }, want: codes.NotFound},
		{name: "file is a directory", change: func(n *node) {
			n.mnt.remove(name)
			n.mnt.write(name+"/file", "run")
		}, want: codes.NotFound},
		{name: "directory is a file", change: func(n *node) {
			n.mnt.remove(name)
			n.mnt.write("out/dir", "file")
		}, want: codes.NotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, newFakeRemote())
			n.mnt.writeMode(name, "run", entities.FileModeExecutable)
			s := newStep(t, n)
			s.tap.Reads = append(s.tap.Reads, n.mnt.stat(name))
			require.NoError(t, n.run(t, s))
			tt.change(n)
			_, err := n.list(s, 10)
			requireCode(t, tt.want, err)
		})
	}
}

// A step sees the size of the target when it looks at a link.
func TestListActions_LinkAttributes(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	n.mnt.writeMode("src/checked_link", "a.c", entities.FileModeSymlink)
	s.tap.Reads = append(s.tap.Reads, checkedLink(n, "src/checked_link"))
	s.read("src").Hash = n.mnt.list("src")
	require.NoError(t, n.run(t, s))
	require.Contains(t, n.store.remote.onlyResult(t).Attributes,
		binding.REAPIAttributes{Path: "src/checked_link", Mode: entities.FileModeSymlink, Hash: s.read("src/checked_link").Hash})
	_, err := n.list(s, 10)
	require.NoError(t, err)

	n.mnt.writeMode("src/checked_link", "other.c", entities.FileModeSymlink)
	_, err = n.list(s, 10)
	requireCode(t, codes.NotFound, err)

	n.mnt.write("src/checked_link", "a.c")
	_, err = n.list(s, 10)
	requireCode(t, codes.NotFound, err)
}

func TestListActions_DebugLog(t *testing.T) {
	tests := []struct {
		name   string
		change func(n *node)
		want   string
	}{
		{name: "listing", change: func(n *node) { n.mnt.write("src/new", "") }, want: "(extra_read): match failed: directory src"},
		{
			name:   "attributes",
			change: func(n *node) { n.mnt.write("src/config", "other") },
			want:   "(extra_read): match failed: size is 5 but expected 6 for src/config",
		},
		{
			name:   "source file",
			change: func(n *node) { n.mnt.writeMode("src/a.c", "source", entities.FileModeExecutable) },
			want:   "(source): match failed: file src/a.c differs",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, newFakeRemote())
			s := newStep(t, n)
			require.NoError(t, n.run(t, s))
			tt.change(n)

			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			_, err := n.list(s, 10)
			requireCode(t, codes.NotFound, err)
			require.Empty(t, logged.String())

			n.server.debug = true
			_, err = n.list(s, 10)
			requireCode(t, codes.NotFound, err)
			require.Equal(t, 1, strings.Count(logged.String(), "\n"), logged.String())
			require.Contains(t, logged.String(), "of lookup key key "+tt.want)
		})
	}
}

// A result that only misses an input in the output directory is dropped if there is a better one.
func TestListActions_DebugLogOutput(t *testing.T) {
	n := newNode(t, newFakeRemote())
	addVariant(t, n, 0, "out/in", "a")
	last := addVariant(t, n, 1, "out/in", "b")
	n.server.debug = true
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	_, err := n.list(last, 10)
	require.NoError(t, err)
	require.Contains(t, logged.String(), "of lookup key key (output): match failed: file out/in differs")
}

func TestListActions_UnstableListing(t *testing.T) {
	for name, change := range map[string]func(s *step){
		"rule":   func(s *step) { s.mnemonic = "g.rust.rustc" },
		"target": func(s *step) { s.target = "out/liba.rlib" },
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, newFakeRemote())
			s := newStep(t, n)
			change(s)
			require.NoError(t, n.run(t, s))
			n.mnt.write("src/new", "")
			_, err := n.list(s, 10)
			require.NoError(t, err)
		})
	}
}

// Results whose inputs in the output directory differ do not take the places of the others.
func TestListActions_OutputDirectory(t *testing.T) {
	n := newNode(t, newFakeRemote())
	var last *step
	for i := range 12 {
		last = addVariant(t, n, i, "out/in", fmt.Sprint(i))
	}

	resp, err := n.list(last, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	require.Equal(t, last.action, marshal(t, resp.Actions[0]))
	require.Zero(t, n.store.refreshes)

	// Without a better one, the client decides. The server could have had one.
	n.mnt.remove("out/in")
	resp, err = n.list(last, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 10)
	require.Equal(t, 1, n.store.refreshes)
}

func TestListActions_FullPage(t *testing.T) {
	n := newNode(t, newFakeRemote())
	var last *step
	for i := range 12 {
		// Nobody knows the SHA-256 of the file that is there now, so all results are left to the client.
		last = addVariant(t, n, i, "src/in", fmt.Sprint(i))
	}
	n.mnt.write("src/in", "unknown")
	resp, err := n.list(last, 3)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 3)
	require.Len(t, n.store.fetched, 3)
}

// The client needs only one result whose inputs are all known to fit.
func TestListActions_StopsAtCompleteResult(t *testing.T) {
	tests := []struct {
		name   string
		change func(n *node)
		// want is the number of results that are returned, the last of which is that of step last.
		want int
		last int
	}{
		{name: "complete", change: func(n *node) {}, want: 1, last: 0},
		{
			name:   "link in place of a file",
			change: func(n *node) { n.mnt.writeMode("lib/in0", "x", entities.FileModeSymlink) },
			want:   1,
			last:   1,
		},
		{
			name:   "link with another target",
			change: func(n *node) { n.mnt.writeMode("src/link", "other", entities.FileModeSymlink) },
			want:   10,
			last:   9,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, newFakeRemote())
			steps := make([]*step, 12)
			for i := range steps {
				steps[i] = addVariant(t, n, i, fmt.Sprintf("lib/in%d", i), "x")
			}
			tt.change(n)
			resp, err := n.list(steps[0], 10)
			require.NoError(t, err)
			require.Len(t, resp.Actions, tt.want)
			require.Equal(t, steps[tt.last].action, marshal(t, resp.Actions[tt.want-1]))
			require.Len(t, n.store.fetched, tt.last+1)
		})
	}
}

func TestListActions_OnlyNewestMatches(t *testing.T) {
	n := newNode(t, newFakeRemote())
	var last *step
	for i := range 30 {
		last = addVariant(t, n, i, "lib/in", fmt.Sprint(i))
	}
	resp, err := n.list(last, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	require.Equal(t, last.action, marshal(t, resp.Actions[0]))
}

func TestListActions_EachActionOnce(t *testing.T) {
	n := newNode(t, newFakeRemote())
	var last *step
	for i := range 2 {
		last = newStep(t, n)
		last.id = fmt.Sprint(i)
		// Siso does not show these files, so the action is the same.
		p := fmt.Sprintf("out/hidden%d", i)
		n.mnt.write(p, "hidden")
		last.tap.Reads = append(last.tap.Reads, n.mnt.stat(p))
		require.NoError(t, n.run(t, last))
	}
	require.Len(t, n.store.remote.results(t), 2)
	resp, err := n.list(last, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
}

// A node asks the server if the result that it has needs another input.
func TestListActions_Refresh(t *testing.T) {
	remote := newFakeRemote()
	a, b := newNode(t, remote), newNode(t, remote)
	addVariant(t, a, 0, "out/in", "a")
	s := addVariant(t, b, 1, "out/in", "b")
	a.mnt.write("out/in", "b")
	_, err := a.mnt.pairs.Make(context.Background(), a.mnt.stat("out/in").Hash)
	require.NoError(t, err)

	resp, err := a.list(s, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	require.Equal(t, s.action, marshal(t, resp.Actions[0]))
	require.Equal(t, 1, a.store.refreshes)
}

// A lookup learns the output pairs of the results that it returns, not those of others that it read.
func TestListActions_PairsOfReturnedResults(t *testing.T) {
	remote := newFakeRemote()
	first := newNode(t, remote)
	first.mnt.write("out/in", "a")
	older := newStep(t, first)
	older.id = "older"
	older.inputs["out/in"] = fakeFile{content: "a", mode: entities.FileModeRegular}
	older.tap.Reads = append(older.tap.Reads, first.mnt.stat("out/in"))
	warning := []byte("older warning")
	older.result.StderrDigest = digestOf(warning)
	older.uploads = append(older.uploads, warning)
	require.NoError(t, first.run(t, older))
	s := addVariant(t, first, 1, "out/in", "b")

	// The older result needs another file under out, so it is only kept in case nothing else fits.
	n := newNode(t, remote)
	prepare(n)
	n.mnt.write("out/in", "b")
	_, err := n.mnt.pairs.Make(context.Background(), n.mnt.stat("out/in").Hash)
	require.NoError(t, err)
	resp, err := n.list(s, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	require.Equal(t, s.action, marshal(t, resp.Actions[0]))
	_, ok := n.mnt.pairs.BySHA256(mustDigest(t, []byte("warning")).Hash)
	require.True(t, ok)
	_, ok = n.mnt.pairs.BySHA256(mustDigest(t, warning).Hash)
	require.False(t, ok)
}

// A complete result whose outputs contradict known pairs is left out, and the lookup goes on with the other results.
func TestListActions_ContradictingPairs(t *testing.T) {
	remote := newFakeRemote()
	first := newNode(t, remote)
	first.mnt.write("lib/in0", "x")
	contradicting := newStep(t, first)
	contradicting.id = "contradicting"
	contradicting.inputs["lib/in0"] = fakeFile{content: "x", mode: entities.FileModeRegular}
	contradicting.tap.Reads = append(contradicting.tap.Reads, first.mnt.stat("lib/in0"))
	warning := []byte("other warning")
	contradicting.result.StderrDigest = digestOf(warning)
	contradicting.uploads = append(contradicting.uploads, warning)
	require.NoError(t, first.run(t, contradicting))
	s := addVariant(t, first, 1, "lib/in1", "x")

	n := newNode(t, remote)
	prepare(n)
	n.mnt.write("lib/in0", "x")
	n.mnt.write("lib/in1", "x")
	require.NoError(t, n.mnt.pairs.Add(filesystem.HashPair{
		SHA256: mustDigest(t, warning).Hash, Hash: objects.HashBlobBytes([]byte("other")), Size: int64(len(warning)),
	}))
	resp, err := n.list(s, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	require.Equal(t, s.action, marshal(t, resp.Actions[0]))
	require.Len(t, n.store.fetched, 2)
}

func TestListActions_MissingResult(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	require.NoError(t, n.run(t, s))
	for key := range n.store.rows {
		n.store.rows[key] = append([]entities.Hash{entities.NewHash("1111111111111111111111111111111111111111")}, n.store.rows[key]...)
	}
	resp, err := n.list(s, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
}

// Siso fails the step for the codes that the store returns here.
func TestListActions_StoreError(t *testing.T) {
	for _, code := range []codes.Code{codes.Unimplemented, codes.PermissionDenied} {
		n := newNode(t, newFakeRemote())
		s := newStep(t, n)
		require.NoError(t, n.run(t, s))
		n.store.getErr = status.Error(code, "no")
		_, err := n.list(s, 10)
		requireCode(t, codes.Unavailable, err)
	}
}

func TestListActions_MountError(t *testing.T) {
	for name, kept := range map[string][]string{
		"extra read": {"src"},
		"attributes": {"src/config"},
		"input":      {"src/a.c"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, newFakeRemote())
			s := newStep(t, n)
			s.tap.Reads = slices.DeleteFunc(s.tap.Reads, func(e *entities.PatchEntry) bool { return !slices.Contains(kept, e.Path) })
			require.NoError(t, n.run(t, s))
			n.mnt.err = syscall.EIO
			_, err := n.list(s, 10)
			requireCode(t, codes.Unavailable, err)

			n.mnt.err = nil
			_, err = n.list(s, 10)
			require.NoError(t, err)
		})
	}
}

func TestListActions_UnknownEnvironment(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	require.NoError(t, n.run(t, s))
	sess := n.session(t)
	env := sess.env
	require.False(t, env.IsZero())

	sess.env = entities.ZeroHash
	_, err := n.list(s, 10)
	requireCode(t, codes.NotFound, err)

	sess.env = entities.NewHash("1111111111111111111111111111111111111111")
	_, err = n.list(s, 10)
	requireCode(t, codes.NotFound, err)

	sess.env = env
	_, err = n.list(s, 10)
	require.NoError(t, err)
}

// A directory is not remembered as long as the client has to compare something in it.
func TestListActions_MatchedDirectoryWithUnknownFile(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	require.NoError(t, n.run(t, s))
	n.mnt.write("src/a.c", "other")
	_, err := n.list(s, 10)
	require.NoError(t, err)

	_, err = n.mnt.pairs.Make(context.Background(), n.mnt.stat("src/a.c").Hash)
	require.NoError(t, err)
	_, err = n.list(s, 10)
	requireCode(t, codes.NotFound, err)
}

func TestListActions_MatchedDirectories(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	require.NoError(t, n.run(t, s))
	_, err := n.list(s, 10)
	require.NoError(t, err)
	hashed := n.mnt.hashed
	require.Positive(t, hashed)

	// Attributes are always checked, here those of src/config.
	_, err = n.list(s, 10)
	require.NoError(t, err)
	require.Equal(t, hashed+1, n.mnt.hashed)

	// Listings are always checked.
	n.mnt.write("src/new", "")
	_, err = n.list(s, 10)
	requireCode(t, codes.NotFound, err)
}
