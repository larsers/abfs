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
	"crypto/sha256"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
)

func startProcess(t *testing.T, env ...string) *exec.Cmd {
	cmd := exec.Command("sleep", "60")
	cmd.Env = env
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	// The environment is empty for a moment while the program starts.
	require.Eventually(t, func() bool {
		content, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", cmd.Process.Pid))
		return err == nil && len(content) > 0
	}, 10*time.Second, time.Millisecond)
	return cmd
}

func openSession(t *testing.T, m *sessions, cmd *exec.Cmd) *session {
	p, err := openProcess(cmd.Process.Pid)
	require.NoError(t, err)
	s, err := m.open(p)
	require.NoError(t, err)
	return s
}

func TestSessions_Environment(t *testing.T) {
	m := newSessions("/mnt/ws", t.TempDir(), filesystem.NewTapRecords())
	defer m.close()
	a := openSession(t, m, startProcess(t, "HOME=/home/a", "VAR=/mnt/ws/x", "OUT_DIR=/mnt/ws/out2"))
	same := openSession(t, m, startProcess(t, "HOME=/home/b", "VAR=/mnt/ws/x", "OUT_DIR=/mnt/ws/out2"))
	other := openSession(t, m, startProcess(t, "HOME=/home/a", "VAR=/mnt/ws/y", "OUT_DIR=/mnt/ws/out2"))
	require.False(t, a.env.IsZero())
	require.Equal(t, a.env, same.env)
	require.NotEqual(t, a.env, other.env)
	require.Equal(t, "out2", a.outDir)
	require.True(t, a.isOutput("out2/a"))
	require.False(t, a.isOutput("out22/a"))
}

func TestSessions_End(t *testing.T) {
	taps := filesystem.NewTapRecords()
	m := newSessions("/mnt/ws", t.TempDir(), taps)
	defer m.close()
	first, second := startProcess(t, "A=1"), startProcess(t, "A=1")
	a, b := openSession(t, m, first), openSession(t, m, second)
	require.NotSame(t, a, b)
	require.Same(t, a, openSession(t, m, first))

	content := []byte("content")
	d := mustDigest(t, content)
	require.NoError(t, a.scratch.put(d, bytes.NewReader(content)))
	_, ok := b.scratch.open(d)
	require.False(t, ok)

	ended := func(s *session) func() bool {
		return func() bool {
			s.scratch.mu.Lock()
			defer s.scratch.mu.Unlock()
			return s.scratch.closed
		}
	}
	taps.Add("step", &filesystem.TapRecord{})
	require.NoError(t, first.Process.Kill())
	require.Eventually(t, ended(a), 10*time.Second, time.Millisecond)
	_, ok = a.scratch.open(d)
	require.False(t, ok)
	require.ErrorIs(t, a.scratch.put(d, bytes.NewReader(content)), os.ErrClosed)

	// The record could belong to the process that still runs.
	record, ok := taps.Take("step")
	require.True(t, ok)
	taps.Add("step", record)
	require.False(t, ended(b)())
	require.NoError(t, second.Process.Kill())
	require.Eventually(t, ended(b), 10*time.Second, time.Millisecond)
	_, ok = taps.Take("step")
	require.False(t, ok)
}

func TestSessions_HasClient(t *testing.T) {
	m := newSessions("/mnt/ws", t.TempDir(), filesystem.NewTapRecords())
	defer m.close()
	client := startProcess(t, "A=1")
	// A child of the test, not of the client.
	step := startProcess(t, "A=1")
	openSession(t, m, client)
	require.True(t, m.hasClient(client.Process.Pid))
	require.False(t, m.hasClient(step.Process.Pid))
	require.False(t, m.hasClient(0))

	// The parent of the ended client is the test, which is no client yet.
	require.NoError(t, client.Process.Kill())
	require.Eventually(t, func() bool { return !m.hasClient(client.Process.Pid) }, 10*time.Second, time.Millisecond)

	self, err := openProcess(os.Getpid())
	require.NoError(t, err)
	_, err = m.open(self)
	require.NoError(t, err)
	require.True(t, m.hasClient(step.Process.Pid))
}

func TestParentPID(t *testing.T) {
	cmd := startProcess(t)
	parent, err := parentPID(cmd.Process.Pid)
	require.NoError(t, err)
	require.Equal(t, os.Getpid(), parent)
	_, err = parentPID(math.MaxInt32)
	require.Error(t, err)
}

func TestSessions_UnknownProcess(t *testing.T) {
	m := newSessions("/mnt/ws", t.TempDir(), filesystem.NewTapRecords())
	defer m.close()
	client, server := net.Pipe()
	defer func() { _, _ = client.Close(), server.Close() }()
	s, err := m.connect(server)
	require.NoError(t, err)
	require.True(t, s.env.IsZero())
	require.Empty(t, m.byPID)
}

// Without an environment nothing can be stored, so the client does not have to upload.
func TestFindMissingBlobs_UnknownEnvironment(t *testing.T) {
	n := newNode(t, newFakeRemote())
	sess := n.session(t)
	s := newStep(t, n)
	env := sess.env
	sess.env = entities.ZeroHash
	require.Zero(t, n.upload(t, s, s.messages(t)))
	sess.env = env
	require.NotZero(t, n.upload(t, s, s.messages(t)))
}

func TestConnectionsShareSession(t *testing.T) {
	n := newNode(t, newFakeRemote())
	n.session(t)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		conn := n.connect(t)
		wg.Go(func() {
			content := fmt.Appendf(nil, "content %d", i)
			s := &step{id: "step"}
			_, errs[i] = re.NewContentAddressableStorageClient(conn).BatchUpdateBlobs(s.context(), &re.BatchUpdateBlobsRequest{
				Requests: []*re.BatchUpdateBlobsRequest_Request{{Digest: digestOf(content), Data: content}},
			})
		})
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err)
		content := fmt.Appendf(nil, "content %d", i)
		got, err := readBlob(n, &step{id: "step"}, digestOf(content))
		require.NoError(t, err)
		require.Equal(t, content, got)
	}
	n.session(t) // Fails if there is more than one.
}

func TestScratch_LeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	s := &scratch{dir: dir}
	defer s.close()
	content := []byte("content")
	require.NoError(t, s.put(mustDigest(t, content), bytes.NewReader(content)))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	require.Error(t, s.put(mustDigest(t, []byte("longer content")), bytes.NewReader(content)))
}

func TestScratch_SameBlobAgain(t *testing.T) {
	s := &scratch{dir: t.TempDir()}
	defer s.close()
	content := []byte("content")
	for range 2 {
		require.NoError(t, s.put(mustDigest(t, content), bytes.NewReader(content)))
	}
	require.Equal(t, int64(len(content)), s.size())
}

func TestScratch_Limit(t *testing.T) {
	n := newNode(t, newFakeRemote())
	sess := n.session(t)
	s := newStep(t, n)
	content := []byte("content")
	sess.scratch.end = maxScratchSize - int64(len(content)) + 1
	for _, size := range []int64{int64(len(content)), math.MaxInt64} {
		err := sess.scratch.put(reapi.SHA256Digest{Hash: sha256.Sum256(content), Size: size}, bytes.NewReader(content))
		require.ErrorIs(t, err, errScratchFull)
	}

	resp, err := re.NewContentAddressableStorageClient(n.conn).BatchUpdateBlobs(s.context(), &re.BatchUpdateBlobsRequest{
		Requests: []*re.BatchUpdateBlobsRequest_Request{{Digest: digestOf(content), Data: content}},
	})
	require.NoError(t, err)
	require.Equal(t, int32(codes.FailedPrecondition), resp.Responses[0].Status.GetCode())

	// Siso goes on without the upload.
	s.messages(t)
	n.mnt.taps.Add(s.id, s.tap)
	require.NoError(t, n.update(s))
	requireCode(t, codes.FailedPrecondition, n.addLookup(s))
	require.Empty(t, n.store.remote.maps)
}
