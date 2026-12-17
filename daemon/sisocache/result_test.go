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
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
)

func TestAddActionLookup_Refuses(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, n *node, s *step)
		want   string
	}{
		{
			name:   "no tap record",
			change: func(t *testing.T, n *node, s *step) { s.tap = nil },
			want:   "it is not known what the step read",
		},
		{
			name:   "refused tap record",
			change: func(t *testing.T, n *node, s *step) { s.tap = &filesystem.TapRecord{Refused: "a file changed"} },
			want:   "a file changed",
		},
		{
			name: "action with another digest after parsing",
			change: func(t *testing.T, n *node, s *step) {
				s.messages(t)
				action := &re.Action{}
				require.NoError(t, parseMessage(s.action, action))
				// The fields are in the wrong order.
				s.action = append(marshal(t, &re.Action{InputRootDigest: action.InputRootDigest}), marshal(t, &re.Action{CommandDigest: action.CommandDigest})...)
			},
			want: "changes its digest",
		},
		{
			name: "missing directory message",
			change: func(t *testing.T, n *node, s *step) {
				command := marshal(t, &re.Command{Arguments: []string{"cc", s.key}})
				s.action = marshal(t, &re.Action{CommandDigest: digestOf(command), InputRootDigest: digestOf([]byte("not sent"))})
			},
			want: "failed to read directory message",
		},
		{
			name: "missing command",
			change: func(t *testing.T, n *node, s *step) {
				root, _ := directories(t, s.inputs)
				s.action = marshal(t, &re.Action{CommandDigest: digestOf([]byte("not sent")), InputRootDigest: root})
			},
			want: "failed to read message",
		},
		{
			name: "directory that is not sorted",
			change: func(t *testing.T, n *node, s *step) {
				dir := marshal(t, &re.Directory{Files: []*re.FileNode{{Name: "b", Digest: digestOf(nil)}, {Name: "a", Digest: digestOf(nil)}}})
				command := marshal(t, &re.Command{Arguments: []string{"cc", s.key}})
				s.uploads = append(s.uploads, dir)
				s.action = marshal(t, &re.Action{CommandDigest: digestOf(command), InputRootDigest: digestOf(dir)})
			},
			want: "is not sorted",
		},
		{
			name: "input that changed before Siso hashed it",
			change: func(t *testing.T, n *node, s *step) {
				s.inputs["src/a.c"] = fakeFile{content: "newer", mode: entities.FileModeRegular}
			},
			want: "src/a.c changed after the step read it",
		},
		{
			name: "input that got another mode",
			change: func(t *testing.T, n *node, s *step) {
				s.inputs["src/run.sh"] = fakeFile{content: "script", mode: entities.FileModeRegular}
			},
			want: "src/run.sh got another type or mode",
		},
		{
			name: "input that became a link",
			change: func(t *testing.T, n *node, s *step) {
				s.inputs["src/a.c"] = fakeFile{content: "b.c", mode: entities.FileModeSymlink}
			},
			want: "src/a.c got another type or mode",
		},
		{
			name: "link with another target",
			change: func(t *testing.T, n *node, s *step) {
				s.inputs["src/link"] = fakeFile{content: "b.c", mode: entities.FileModeSymlink}
			},
			want: "link src/link changed",
		},
		{
			name: "link that got another target after the step looked at it",
			change: func(t *testing.T, n *node, s *step) {
				n.mnt.writeMode("src/checked_link", "a.c", entities.FileModeSymlink)
				s.tap.Reads = append(s.tap.Reads, checkedLink(n, "src/checked_link"))
				s.inputs["src/checked_link"] = fakeFile{content: "b.c", mode: entities.FileModeSymlink}
			},
			want: "link src/checked_link changed",
		},
		{
			name: "input without a blob",
			change: func(t *testing.T, n *node, s *step) {
				s.read("src/a.c").Hash = entities.NewHash("1111111111111111111111111111111111111111")
			},
			want: "failed to hash src/a.c",
		},
		{
			name: "input that got another size after the step looked at it",
			change: func(t *testing.T, n *node, s *step) {
				s.inputs["src/config"] = fakeFile{content: "newer config", mode: entities.FileModeRegular}
			},
			want: "src/config got another type, mode or size",
		},
		{
			name: "output with an invalid digest",
			change: func(t *testing.T, n *node, s *step) {
				s.result.StdoutDigest = &re.Digest{Hash: "abc"}
			},
			want: "invalid digest of the console output: invalid SHA256 hash",
		},
		{
			name: "output that was not uploaded",
			change: func(t *testing.T, n *node, s *step) {
				s.result.StdoutDigest = digestOf([]byte("not sent"))
			},
			want: "was not uploaded",
		},
		{
			name: "output with another size",
			change: func(t *testing.T, n *node, s *step) {
				s.result.OutputFiles[0].Digest.SizeBytes++
			},
			want: "out/a.o has 6 bytes, not 7",
		},
		{
			name: "output that changed after the step",
			change: func(t *testing.T, n *node, s *step) {
				s.uploads = append(s.uploads, []byte("newer"))
				s.result.OutputFiles[0].Digest = digestOf([]byte("newer"))
			},
			want: "out/a.o changed after the step",
		},
		{
			name: "output that got another mode",
			change: func(t *testing.T, n *node, s *step) {
				s.result.OutputFiles[0].IsExecutable = true
			},
			want: "out/a.o is not the file that the step wrote",
		},
		{
			name: "output of an earlier build",
			change: func(t *testing.T, n *node, s *step) {
				s.uploads = append(s.uploads, []byte("old"))
				s.result.OutputFiles = append(s.result.OutputFiles, &re.OutputFile{Path: "out/old", Digest: digestOf([]byte("old"))})
			},
			want: "the step did not write out/old",
		},
		{
			name: "output link with another target",
			change: func(t *testing.T, n *node, s *step) {
				s.result.OutputFileSymlinks[0].Target = "b.o" //nolint:staticcheck // Siso uses version 2.0
			},
			want: "link out/latest changed after the step",
		},
		{
			name: "output link that the step did not make",
			change: func(t *testing.T, n *node, s *step) {
				s.removeWrite("out/latest")
			},
			want: "the step did not write out/latest",
		},
		{
			name: "output link that the step only looked at",
			change: func(t *testing.T, n *node, s *step) {
				s.removeWrite("out/latest")
				s.tap.Reads = append(s.tap.Reads, &entities.PatchEntry{Path: "out/latest", Mode: entities.FileModeSymlink | entities.PatchStatOperation})
			},
			want: "link out/latest changed after the step",
		},
		{
			name: "output link whose target is not known",
			change: func(t *testing.T, n *node, s *step) {
				s.written("out/latest").Hash = entities.ZeroHash
			},
			want: "link out/latest changed after the step",
		},
		{
			name: "old output with the content of a written file",
			change: func(t *testing.T, n *node, s *step) {
				n.mnt.write("out/new.stamp", "")
				s.tap.Writes = append(s.tap.Writes, n.mnt.stat("out/new.stamp"))
				s.result.OutputFiles = append(s.result.OutputFiles,
					&re.OutputFile{Path: "out/new.stamp", Digest: digestOf(nil)},
					&re.OutputFile{Path: "out/old.stamp", Digest: digestOf(nil)})
			},
			want: "the step did not write out/old.stamp",
		},
		{
			name: "output with the content of a file outside of a sandbox",
			change: func(t *testing.T, n *node, s *step) {
				s.written("out/a.o").Path = "out/other/src/out/a.o"
			},
			want: "the step did not write out/a.o",
		},
		{
			name: "moved output with another mode",
			change: func(t *testing.T, n *node, s *step) {
				w := s.written("out/a.o")
				w.Path, w.Mode = "out/jail/nsjail.12/src/out/a.o", entities.FileModeExecutable
			},
			want: "out/a.o is not the file that the step wrote",
		},
		{
			name: "written file that is not in the result",
			change: func(t *testing.T, n *node, s *step) {
				n.mnt.write("out/tmp/a.log", "log")
				s.tap.Writes = append(s.tap.Writes, n.mnt.stat("out/tmp/a.log"))
			},
			want: "the result does not have out/tmp/a.log",
		},
		{
			name: "written link that is not in the result",
			change: func(t *testing.T, n *node, s *step) {
				n.mnt.writeMode("out/tmp/link", "a", entities.FileModeSymlink)
				s.tap.Writes = append(s.tap.Writes, n.mnt.stat("out/tmp/link"))
			},
			want: "the result does not have out/tmp/link",
		},
		{
			name: "output directory without a tree",
			change: func(t *testing.T, n *node, s *step) {
				s.result.OutputDirectories[0].TreeDigest = nil
			},
			want: "output directory out/gen has no tree",
		},
		{
			name: "tree without a root",
			change: func(t *testing.T, n *node, s *step) {
				s.result.OutputDirectories[0].TreeDigest = digestOf(nil)
			},
			want: "the tree of output directory out/gen has no root",
		},
		{
			name: "tree with a file that was not uploaded",
			change: func(t *testing.T, n *node, s *step) {
				tree := marshal(t, &re.Tree{Root: &re.Directory{Files: []*re.FileNode{{Name: "c.h", Digest: digestOf([]byte("not sent"))}}}})
				s.uploads = append(s.uploads, tree)
				s.result.OutputDirectories[0].TreeDigest = digestOf(tree)
			},
			want: "out/gen/c.h was not uploaded",
		},
		{
			name: "file in a tree that changed after the step",
			change: func(t *testing.T, n *node, s *step) {
				tree := marshal(t, &re.Tree{Root: &re.Directory{Files: []*re.FileNode{{Name: "b.h", Digest: digestOf([]byte("newer"))}}}})
				s.uploads = append(s.uploads, tree, []byte("newer"))
				s.result.OutputDirectories[0].TreeDigest = digestOf(tree)
			},
			want: "out/gen/b.h changed after the step",
		},
		{
			name: "tree without one of its directories",
			change: func(t *testing.T, n *node, s *step) {
				tree := marshal(t, &re.Tree{Root: &re.Directory{Directories: []*re.DirectoryNode{{Name: "sub", Digest: digestOf([]byte("missing"))}}}})
				s.uploads = append(s.uploads, tree)
				s.result.OutputDirectories[0].TreeDigest = digestOf(tree)
			},
			want: "the tree does not have out/gen/sub",
		},
		{
			name:   "unknown environment",
			change: func(t *testing.T, n *node, s *step) { n.session(t).env = entities.ZeroHash },
			want:   "the environment of the client is not known",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, newFakeRemote())
			s := newStep(t, n)
			tt.change(t, n, s)
			err := n.run(t, s)
			requireCode(t, codes.FailedPrecondition, err)
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, status.Convert(err).Message(), "rpc error")
			require.Empty(t, n.store.remote.maps)
			require.Empty(t, n.store.remote.objects)
		})
	}
}

func TestAddActionLookup_OtherActionOrStep(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	n.mnt.taps.Add(s.id, s.tap)
	n.upload(t, s, append(s.messages(t), s.uploads...))
	require.NoError(t, n.update(s))

	requireCode(t, codes.FailedPrecondition, n.addLookup(&step{id: "other", key: s.key, action: s.action}))
	requireCode(t, codes.FailedPrecondition, n.addLookup(&step{id: s.id, key: s.key, action: []byte("other")}))
	require.Empty(t, n.store.remote.maps)
}

func TestUpdateActionResult_Failed(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	s.result.ExitCode = 1
	requireCode(t, codes.InvalidArgument, n.run(t, s))
}

// The client repeats calls after an UNAVAILABLE.
func TestAddActionLookup_RetryAfterStoreError(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	n.store.putErr = errors.New("cacheman is down")
	requireCode(t, codes.Unavailable, n.run(t, s))
	require.Empty(t, n.store.remote.maps)

	n.store.putErr = nil
	require.NoError(t, n.update(s))
	require.NoError(t, n.addLookup(s))
	require.Len(t, n.store.remote.results(t), 1)
}

// Only what is wrong with the messages of the client is a reason to give up.
func TestAsRefusal(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{err: entities.NotExistErrf("no blob"), want: refusedMissingBlob},
		{err: fmt.Errorf("%w: too large", errInvalidMessage), want: refusedMessage},
		{err: refuse(refusedOutput, "changed"), want: refusedOutput},
		{err: status.Error(codes.InvalidArgument, "answer of the store")},
		{err: errors.New("cacheman is down")},
	} {
		var refused *ErrRefused
		if !errors.As(asRefusal(tt.err), &refused) {
			require.Empty(t, tt.want, "%v", tt.err)
			continue
		}
		require.Equal(t, tt.want, refused.reason)
	}
}

// The log names a step by its first output. A build without tap records gets one line for all of its steps.
func TestRefusals_Log(t *testing.T) {
	var logged bytes.Buffer
	n := newNode(t, newFakeRemote())
	n.session(t) // Logs the environment.
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for _, target := range []string{"out/a", "out/b"} {
		s := newStep(t, n)
		s.target, s.tap = target, nil
		requireCode(t, codes.FailedPrecondition, n.run(t, s))
	}
	require.Equal(t, 1, strings.Count(logged.String(), "\n"), logged.String())
	require.Contains(t, logged.String(), "Did not store the result of out/a: it is not known what the step read")

	logged.Reset()
	for _, target := range []string{"out/c", "out/d", ""} {
		s := newStep(t, n)
		s.target = target
		s.tap = &filesystem.TapRecord{Refused: "a file changed"}
		requireCode(t, codes.FailedPrecondition, n.run(t, s))
	}
	require.Equal(t, 3, strings.Count(logged.String(), "\n"), logged.String())
	for _, name := range []string{"out/c", "out/d", "step"} {
		require.Contains(t, logged.String(), "Did not store the result of "+name+": a file changed")
	}
}

// Attributes that the messages show are not stored again.
func TestAddActionLookup_ShownAttributes(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	s.inputs["src/config"] = fakeFile{content: "config", mode: entities.FileModeRegular}
	n.mnt.writeMode("src/checked_link", "a.c", entities.FileModeSymlink)
	s.tap.Reads = append(s.tap.Reads, checkedLink(n, "src/checked_link"))
	s.inputs["src/checked_link"] = fakeFile{content: "a.c", mode: entities.FileModeSymlink}
	require.NoError(t, n.run(t, s))
	require.Empty(t, n.store.remote.onlyResult(t).Attributes)
}

func TestAddActionLookup_ExtraReads(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	// The step read a file and then changed it, so Siso does not show it, and changed a directory that it listed.
	before := n.store.remote.putBlob("before")
	s.tap.Reads = append(s.tap.Reads,
		&entities.PatchEntry{Path: "out/list.txt", Mode: entities.FileModeRegular, Hash: before},
		&entities.PatchEntry{Path: "out/gen", Mode: entities.FileModeDir, State: entities.PatchEntryStateDirModified})
	require.NoError(t, n.run(t, s))

	result := n.store.remote.onlyResult(t)
	require.Equal(t, entities.Patch{
		{Path: "out/gen", Mode: entities.FileModeDir},
		{Path: "out/list.txt", Mode: entities.FileModeRegular, Hash: before},
		{Path: "src", Mode: entities.FileModeDir, Hash: s.read("src").Hash},
	}, result.ExtraReads)
	require.Equal(t, []binding.REAPIAttributes{{Path: "src/config", Mode: entities.FileModeRegular, Size: 6}}, result.Attributes)
	// Siso did not send the empty message, and the record does not need it.
	require.NotContains(t, result.Directories, []byte{})
	require.Len(t, result.Outputs, 4)
}

// A step that finds its output unchanged leaves it alone.
func TestAddActionLookup_OutputOnlyRead(t *testing.T) {
	for _, p := range []string{"out/a.o", "out/latest"} {
		n := newNode(t, newFakeRemote())
		s := newStep(t, n)
		old := s.written(p)
		s.removeWrite(p)
		s.tap.Reads = append(s.tap.Reads, old)
		require.NoError(t, n.run(t, s))
		require.Equal(t, old.Hash, n.store.remote.onlyResult(t).ExtraReads[0].Hash)
	}
}

// Siso moves the outputs of its own sandbox to their place after the step.
func TestAddActionLookup_MovedOutput(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	for _, w := range s.tap.Writes {
		w.Path = "out/jail/nsjail.12/src/" + w.Path
	}
	// Siso deletes the rest of the sandbox.
	n.mnt.write("out/jail/nsjail.12/tmp/a", "a")
	s.tap.Writes = append(s.tap.Writes, n.mnt.stat("out/jail/nsjail.12/tmp/a"))
	require.NoError(t, n.run(t, s))
	require.Len(t, n.store.remote.results(t), 1)
}

func TestAddActionLookup_LeftOutWrites(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	n.mnt.write("out/soong/.temp/a", "a")
	s.tap.Writes = append(s.tap.Writes, n.mnt.stat("out/soong/.temp/a"), &entities.PatchEntry{Path: "out/dir", Mode: entities.FileModeDir})
	require.NoError(t, n.run(t, s))
	require.Len(t, n.store.remote.results(t), 1)
}

// The paths in a result start at the working directory.
func TestAddActionLookup_WorkingDirectory(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := newStep(t, n)
	s.workDir = "out"
	s.result.OutputFiles[0].Path = "a.o"
	s.result.OutputFileSymlinks[0].Path = "latest" //nolint:staticcheck // Siso uses version 2.0
	s.result.OutputDirectories[0].Path = "gen"
	n.mnt.write("lib/z", "more")
	s.tap.Writes = append(s.tap.Writes, n.mnt.stat("lib/z"))
	s.uploads = append(s.uploads, []byte("more"))
	s.result.OutputFiles = append(s.result.OutputFiles, &re.OutputFile{Path: "../lib/z", Digest: digestOf([]byte("more"))})
	require.NoError(t, n.run(t, s))
	_, err := n.list(s, 10)
	require.NoError(t, err)
}

func TestAddActionLookup_SameObjectOnTwoNodes(t *testing.T) {
	remote := newFakeRemote()
	for i, machine := range []string{"a", "b"} {
		n := newNode(t, remote)
		s := newStep(t, n)
		s.id = machine
		s.result.ExecutionMetadata.Worker = machine
		n.mnt.write("out/z", "more")
		z := n.mnt.stat("out/z")
		s.tap.Writes = append(s.tap.Writes, z)
		s.uploads = append(s.uploads, []byte("more"))
		s.result.OutputFiles = append(s.result.OutputFiles, &re.OutputFile{Path: "out/z", Digest: digestOf([]byte("more"))})
		if i == 1 {
			slices.Reverse(s.tap.Reads)
			slices.Reverse(s.tap.Writes)
			slices.Reverse(s.result.OutputFiles)
		}
		require.NoError(t, n.run(t, s))
	}
	require.Len(t, remote.results(t), 1)
}

// cacheman can drop the push of a map row, which the node still has.
func TestAddActionLookup_StoresMapRowAgain(t *testing.T) {
	remote := newFakeRemote()
	n := newNode(t, remote)
	s := newStep(t, n)
	require.NoError(t, n.run(t, s))
	remote.mu.Lock()
	clear(remote.maps)
	remote.mu.Unlock()
	require.NoError(t, n.run(t, s))
	require.Len(t, remote.maps, 1)
	require.Len(t, remote.results(t), 1)
}

// The garbage collector of the server can delete a result while the node still has its map row. cacheman does not push
// the result again, which it has, but the push of the map row does.
func TestAddActionLookup_StoresDeletedResultAgain(t *testing.T) {
	remote := newFakeRemote()
	n := newNode(t, remote)
	s := newStep(t, n)
	require.NoError(t, n.run(t, s))
	for hash := range remote.results(t) {
		delete(remote.objects, hash)
		require.Contains(t, n.store.objects, hash)
	}
	require.NoError(t, n.run(t, s))
	require.Len(t, remote.results(t), 1)
}

func TestNewLookupKey_Version(t *testing.T) {
	key, err := newLookupKey(&session{env: entities.Hash{1}}, "", "step")
	require.NoError(t, err)
	require.Equal(t, binding.CurrentREAPILookupVersion, key.Version)
}
