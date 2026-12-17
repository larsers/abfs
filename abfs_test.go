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

package abfs

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/google/abfs/casgit"
	"github.com/google/abfs/daemon"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/manifest"
	"github.com/google/abfs/shared/entities"
)

func TestSplitNestedProjects(t *testing.T) {
	paths := []string{
		"a/b/c",
		"a/b/d",
		"a/b/c/a",
		"a/b/c/a/b",
		"x/y/z",
		"x",
	}
	projects := make([]*manifest.Project, len(paths))
	for i, p := range paths {
		q := p
		projects[i] = &manifest.Project{Path: q}
	}
	todo, nested, _ := splitNestedProjects(projects)

	if assert.Len(t, todo, 3) {
		assert.Equal(t, "a/b/c", todo[0].Path)
		assert.Equal(t, "a/b/d", todo[1].Path)
		assert.Equal(t, "x", todo[2].Path)
	}
	if assert.Len(t, nested, 3) {
		assert.Equal(t, "a/b/c/a", nested[0].Path)
		assert.Equal(t, "a/b/c/a/b", nested[1].Path)
		assert.Equal(t, "x/y/z", nested[2].Path)
	}

	fullPath := "/im/a/full/path"
	projects = append(projects, &manifest.Project{Path: fullPath})
	_, _, err := splitNestedProjects(projects)
	assert.False(t, err == nil)
}

func TestShouldExcludeProject(t *testing.T) {
	projectA := manifest.Project{Groups: []string{"a", "b"}}
	projectB := manifest.Project{Groups: []string{"c", "d", "notdefault"}}
	assert.False(t, shouldExcludeProject(&projectA, []string{}))              // group filter is not specified
	assert.False(t, shouldExcludeProject(&projectA, []string{"a", "c", "d"})) // group filter matches
	assert.False(t, shouldExcludeProject(&projectA, []string{"all"}))         // 'all' should include all projects
	assert.False(t, shouldExcludeProject(&projectA, []string{"default"}))     // default should include non notdefault project
	assert.True(t, shouldExcludeProject(&projectA, []string{"-a", "c", "d"})) // group filter matches with -
	assert.False(t, shouldExcludeProject(&projectA, []string{"-a", "b"}))     // match in order
	assert.True(t, shouldExcludeProject(&projectA, []string{"c", "d"}))       // group filter does not match
	assert.False(t, shouldExcludeProject(&projectB, []string{"c", "d"}))      // group filter matches
	assert.False(t, shouldExcludeProject(&projectB, []string{"all"}))         // 'all' should include project with notdefault specified
	assert.True(t, shouldExcludeProject(&projectB, []string{"default"}))      // notdefault project should be excluded from default
}

type mockGitCloner struct {
	cloneCalled bool
	lastOpts    casgit.CloneOptions
}

func (m *mockGitCloner) Clone(ctx context.Context, opts casgit.CloneOptions) error {
	m.cloneCalled = true
	m.lastOpts = opts
	return nil
}

type mockShellGit struct {
	fetchCalled    bool
	checkoutCalled bool
	lastRef        string
}

func (m *mockShellGit) FetchRef(repoPath string, remote string, ref string) error {
	m.fetchCalled = true
	m.lastRef = ref
	return nil
}

func (m *mockShellGit) Checkout(repoPath string, ref string) error {
	m.checkoutCalled = true
	return nil
}

func TestTryOptimizedGitFallback(t *testing.T) {
	mockGit := &mockGitCloner{}
	mockShGit := &mockShellGit{}

	// Case 1: Revision is a hash, should fallback to HEAD
	project := &manifest.Project{
		Name:     "test-project",
		Revision: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
	}
	opts := casgit.CloneOptions{
		Directory: "/tmp/test",
		Origin:    "origin",
	}

	err := tryOptimizedGitFallbackImpl(mockGit, mockShGit, context.Background(), project, opts, nil, nil, "main")
	assert.NoError(t, err)
	assert.True(t, mockGit.cloneCalled)
	assert.Equal(t, "main", mockGit.lastOpts.Branch)
	assert.True(t, mockGit.lastOpts.SingleBranch)
	assert.True(t, mockGit.lastOpts.NoTags)
	assert.True(t, mockShGit.fetchCalled)
	assert.True(t, mockShGit.checkoutCalled)
	assert.Equal(t, project.Revision, mockShGit.lastRef)

	// Case 2: Upstream is provided, should fallback to Upstream (ignoring fallbackBranch)
	mockGit.cloneCalled = false
	mockShGit.fetchCalled = false
	project.Upstream = "dev"
	err = tryOptimizedGitFallbackImpl(mockGit, mockShGit, context.Background(), project, opts, nil, nil, "main")
	assert.NoError(t, err)
	assert.Equal(t, "dev", mockGit.lastOpts.Branch)

	// Case 3: No upstream and no fallbackBranch, should fallback to empty string (default remote HEAD symref)
	mockGit.cloneCalled = false
	mockShGit.fetchCalled = false
	project.Upstream = ""
	err = tryOptimizedGitFallbackImpl(mockGit, mockShGit, context.Background(), project, opts, nil, nil, "")
	assert.NoError(t, err)
	assert.True(t, mockGit.cloneCalled)
	assert.Equal(t, "", mockGit.lastOpts.Branch)

	// Case 4: fallbackBranch is "HEAD", should sanitize to empty string
	mockGit.cloneCalled = false
	mockShGit.fetchCalled = false
	err = tryOptimizedGitFallbackImpl(mockGit, mockShGit, context.Background(), project, opts, nil, nil, "HEAD")
	assert.NoError(t, err)
	assert.True(t, mockGit.cloneCalled)
	assert.Equal(t, "", mockGit.lastOpts.Branch)
}

// anyMount gives the embedded field another name than the method Mount.
type anyMount = filesystem.Mount

// tapMount keeps one set of tap records and answers each record that it gets with no reads. Other calls fail.
type tapMount struct {
	anyMount
	taps *filesystem.TapRecords
}

func (tapMount) Config() *entities.FSConfig           { return &entities.FSConfig{} }
func (m tapMount) TapRecords() *filesystem.TapRecords { return m.taps }
func (tapMount) HashPairs() *filesystem.HashPairs     { return &filesystem.HashPairs{} }

func (tapMount) AddTapRecord(ctx context.Context, input *filesystem.TapRecordInput) (*filesystem.TapRecordResponse, error) {
	return &filesystem.TapRecordResponse{}, nil
}

type fakeStore struct{ entities.CASStore }

// tapRoutes gives each test run its own path in http.DefaultServeMux, which the socket of the mount serves.
var tapRoutes atomic.Int32

// A step of a client of the REAPI socket gets fewer reads through the socket of the mount. That needs the process of
// each connection of the socket. Without it, every step gets all reads and the mount stores no result.
func TestListenUnixSocket_TapRecordOfClient(t *testing.T) {
	dir := t.TempDir()
	mnt := tapMount{taps: filesystem.NewTapRecords()}
	stop, err := daemon.StartREAPI(context.Background(), filesystem.MountInfo{CacheDir: t.TempDir()}, dir, mnt, fakeStore{})
	require.NoError(t, err)
	defer stop()
	// The test process is the client, and it also sends the record.
	conn, err := grpc.NewClient("unix:"+filepath.Join(dir, entities.REAPISocketFileName), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = re.NewCapabilitiesClient(conn).GetCapabilities(ctx, &re.GetCapabilitiesRequest{}, grpc.WaitForReady(true))
	require.NoError(t, err)

	prefix := fmt.Sprintf("/tap-test-%d", tapRoutes.Add(1))
	http.Handle(prefix+"/", filesystem.CreateHTTP(mnt, fakeStore{}).CreateRouter(prefix))
	socket := filepath.Join(dir, entities.ABFSSocketFileName)
	go func() { _ = (&ABFS{}).listenUnixSocket(socket) }()
	// The server stops when its socket is removed.
	defer func() { _ = os.Remove(socket) }()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	var resp *http.Response
	require.Eventually(t, func() bool {
		resp, err = client.Post("http://unix"+prefix+"/tap-record", "application/json", strings.NewReader(`{"id":"step","outDir":"out"}`))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got filesystem.TapRecordResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.False(t, got.All)
}
