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

package daemon

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
)

// unmountingMount serves like the kmod mount: Serve returns once Unmount has started, and
// Unmount returns only when release is closed.
type unmountingMount struct {
	filesystem.HTTPMount
	unmounting chan struct{}
	release    chan struct{}
	unmounted  chan struct{}
}

func (m *unmountingMount) SetInitConfig(*entities.FSConfig) {}

func (m *unmountingMount) Config() *entities.FSConfig {
	return nil
}

func (m *unmountingMount) Mount(context.Context, string, filesystem.MountInfo, entities.CASStore) error {
	return nil
}

func (m *unmountingMount) Chroot(context.Context, string) (bindcas.Dir, error) {
	return nil, errors.New("not implemented")
}

func (m *unmountingMount) Ready() {}

func (m *unmountingMount) CASFS() bindcas.CASFS {
	return nil
}

func (m *unmountingMount) CreateDir(string) bindcas.Dir {
	return nil
}

func (m *unmountingMount) Serve() error {
	<-m.unmounting
	return nil
}

func (m *unmountingMount) Unmount() {
	close(m.unmounting)
	<-m.release
	close(m.unmounted)
}

type failingStore struct {
	entities.CASStore
}

func (s *failingStore) PutObject(context.Context, entities.Hash, []byte) error {
	return errors.New("not implemented")
}

func TestCASFSServe_ReturnsAfterUnmount(t *testing.T) {
	// Serve registers its handlers on the default mux.
	origMux := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	defer func() { http.DefaultServeMux = origMux }()

	mnt := &unmountingMount{
		unmounting: make(chan struct{}),
		release:    make(chan struct{}),
		unmounted:  make(chan struct{}),
	}
	mounted := make(chan struct{})
	c := &casfs{
		mountPoint:      t.TempDir(),
		mnt:             mnt,
		store:           &failingStore{},
		mountDetails:    &binding.MountDetails{},
		mountedCallback: func() { close(mounted) },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- c.Serve(ctx) }()

	<-mounted
	cancel()
	<-mnt.unmounting
	select {
	case <-served:
		t.Fatal("Serve returned before the unmount finished")
	case <-time.After(100 * time.Millisecond):
	}

	close(mnt.release)
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after the unmount finished")
	}
	select {
	case <-mnt.unmounted:
	default:
		t.Fatal("Serve returned before the unmount finished")
	}
}

// anyMount gives the embedded field another name than the method Mount.
type anyMount = filesystem.Mount

type fakeREAPIMount struct{ anyMount }

func (fakeREAPIMount) Config() *entities.FSConfig         { return &entities.FSConfig{} }
func (fakeREAPIMount) TapRecords() *filesystem.TapRecords { return filesystem.NewTapRecords() }
func (fakeREAPIMount) HashPairs() *filesystem.HashPairs   { return &filesystem.HashPairs{} }

type fakeREAPIStore struct{ entities.CASStore }

func TestStartREAPI(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, entities.REAPISocketFileName)
	stop, err := StartREAPI(context.Background(), filesystem.MountInfo{CacheDir: t.TempDir()}, dir, fakeREAPIMount{}, fakeREAPIStore{})
	require.NoError(t, err)
	// Clients can connect as soon as the mount is there.
	require.FileExists(t, socket)

	conn, err := grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = re.NewCapabilitiesClient(conn).GetCapabilities(ctx, &re.GetCapabilitiesRequest{}, grpc.WaitForReady(true))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	stop()
	require.NoFileExists(t, socket)
}

// tapMount keeps one set of tap records and answers each record that it gets with no reads.
type tapMount struct {
	fakeREAPIMount
	taps *filesystem.TapRecords
}

func (m tapMount) TapRecords() *filesystem.TapRecords { return m.taps }

func (tapMount) AddTapRecord(ctx context.Context, input *filesystem.TapRecordInput) (*filesystem.TapRecordResponse, error) {
	return &filesystem.TapRecordResponse{}, nil
}

// tapRoutes gives each test run its own path in http.DefaultServeMux, which the socket of the mount serves.
var tapRoutes atomic.Int32

// A step of a client of the REAPI socket gets fewer reads through the socket of the mount. That needs the process of
// each connection of the socket and the clients of the REAPI server. Without either one, every step gets all reads and
// the mount stores no result.
func TestListenUnixSocket_TapRecordOfClient(t *testing.T) {
	dir := t.TempDir()
	mnt := tapMount{taps: filesystem.NewTapRecords()}
	stop, err := StartREAPI(context.Background(), filesystem.MountInfo{CacheDir: t.TempDir()}, dir, mnt, fakeREAPIStore{})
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
	http.Handle(prefix+"/", filesystem.CreateHTTP(mnt, fakeREAPIStore{}).CreateRouter(prefix))
	socket := filepath.Join(dir, entities.ABFSSocketFileName)
	go func() { _ = (&casfs{}).listenUnixSocket(socket) }()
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

func TestStartREAPI_NoSocket(t *testing.T) {
	_, err := StartREAPI(context.Background(), filesystem.MountInfo{CacheDir: t.TempDir()}, filepath.Join(t.TempDir(), "missing"), fakeREAPIMount{}, fakeREAPIStore{})
	require.ErrorContains(t, err, "failed to open the REAPI socket")
}

func TestREAPILookupCheck(t *testing.T) {
	lookups := []string{protocol.FeatureREAPILookupObjects}
	tests := []struct {
		name       string
		mountREAPI bool
		cacheman   *fakeFeatures
		wantErr    string
		wantCalls  int
	}{
		{"setting off", false, &fakeFeatures{}, "", 0},
		{"cacheman knows the objects", true, &fakeFeatures{features: lookups}, "", 1},
		// A cacheman of an older version lists no such feature.
		{"older cacheman", true, &fakeFeatures{features: []string{protocol.FeatureGCLocalWriteCheck}}, "restart cacheman", 1},
		{"cacheman unreachable", true, &fakeFeatures{err: errors.New("no cacheman")}, "no cacheman", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := REAPILookupCheck(&instance.Config{MountREAPI: tt.mountREAPI}, tt.cacheman)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			require.Equal(t, tt.wantCalls, tt.cacheman.calls)
		})
	}
}
