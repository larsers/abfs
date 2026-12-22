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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/google/ninja-go/xxmap"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/google/abfs/binding"
	pb "github.com/google/abfs/daemon/sisocache/proto"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
)

// fakeRemote is the ABFS server that all nodes share.
type fakeRemote struct {
	mu      sync.Mutex
	blobs   map[entities.Hash][]byte
	objects map[entities.Hash][]byte
	maps    map[entities.Hash][]entities.Hash
}

func newFakeRemote() *fakeRemote {
	return &fakeRemote{
		blobs:   make(map[entities.Hash][]byte),
		objects: make(map[entities.Hash][]byte),
		maps:    make(map[entities.Hash][]entities.Hash),
	}
}

func (r *fakeRemote) putBlob(content string) entities.Hash {
	r.mu.Lock()
	defer r.mu.Unlock()
	hash := objects.HashBlobBytes([]byte(content))
	r.blobs[hash] = []byte(content)
	return hash
}

// results returns the stored results by hash.
func (r *fakeRemote) results(t *testing.T) map[entities.Hash]*binding.REAPILookupResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	results := make(map[entities.Hash]*binding.REAPILookupResult)
	for _, hashes := range r.maps {
		for _, hash := range hashes {
			result := &binding.REAPILookupResult{}
			require.NoError(t, result.Decode(hash, r.objects[hash]))
			results[hash] = result
		}
	}
	return results
}

func (r *fakeRemote) onlyResult(t *testing.T) *binding.REAPILookupResult {
	t.Helper()
	results := r.results(t)
	require.Len(t, results, 1)
	for _, result := range results {
		return result
	}
	return nil
}

// fakeStore is the store of one node, which has its own copy of the map rows and of the objects that it wrote.
type fakeStore struct {
	remote *fakeRemote

	mu        sync.Mutex
	objects   map[entities.Hash][]byte
	rows      map[entities.Hash][]entities.Hash
	refreshes int
	fetched   map[entities.Hash]int
	// getErr and putErr, if set, are the answers to all reads and writes of objects.
	getErr error
	putErr error
	// closeErr, if set, is the answer when a blob is closed.
	closeErr error
}

type fakeBlob struct {
	io.Reader
	closeErr error
}

func (b *fakeBlob) Close() error { return b.closeErr }

func (f *fakeStore) OpenBlob(ctx context.Context, key entities.Hash) (io.ReadCloser, error) {
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	content, ok := f.remote.blobs[key]
	if !ok {
		return nil, entities.NotExistErrf("no blob %s", key)
	}
	return &fakeBlob{Reader: bytes.NewReader(content), closeErr: f.closeErr}, nil
}

func (f *fakeStore) WriteBlob(ctx context.Context, key entities.Hash, size int64, reader io.Reader) error {
	content, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	f.remote.blobs[key] = content
	return nil
}

func (f *fakeStore) GetObject(ctx context.Context, key entities.Hash) ([]byte, error) {
	f.mu.Lock()
	err := f.getErr
	f.fetched[key]++
	local, ok := f.objects[key]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ok {
		return local, nil
	}
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	content, ok := f.remote.objects[key]
	if !ok {
		return nil, entities.NotExistErrf("no object %s", key)
	}
	return content, nil
}

// PutObject pushes an object as cacheman does: only if it does not have it yet, because its index marks the objects that
// it has as pushed.
func (f *fakeStore) PutObject(ctx context.Context, key entities.Hash, content []byte) error {
	f.mu.Lock()
	err := f.putErr
	_, local := f.objects[key]
	if err == nil {
		f.objects[key] = content
	}
	f.mu.Unlock()
	if err != nil || local {
		return err
	}
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	f.remote.objects[key] = content
	return nil
}

// IsObjectRemote answers as cacheman does: from its own index for an object that it has, else from the server.
func (f *fakeStore) IsObjectRemote(ctx context.Context, key entities.Hash) (bool, error) {
	f.mu.Lock()
	_, local := f.objects[key]
	f.mu.Unlock()
	// The node pushed each object when it wrote it.
	if local {
		return true, nil
	}
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	_, ok := f.remote.objects[key]
	return ok, nil
}

func (f *fakeStore) MapResults(ctx context.Context, id entities.Hash) ([]entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rows[id]), nil
}

func (f *fakeStore) RefreshMapResults(ctx context.Context, id entities.Hash) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	f.refreshes++
	f.rows[id] = slices.Clone(f.remote.maps[id])
	return nil
}

// AddMapResult pushes the row as cacheman does: the server refuses a row whose objects it does not have, and cacheman
// then pushes them from its own copy first.
func (f *fakeStore) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remote.mu.Lock()
	defer f.remote.mu.Unlock()
	all := []map[entities.Hash][]entities.Hash{f.rows, f.remote.maps}
	for _, hash := range []entities.Hash{from, to} {
		if _, ok := f.remote.objects[hash]; ok {
			continue
		}
		local, ok := f.objects[hash]
		if !ok {
			// The push cannot end, and cacheman drops it.
			all = all[:1]
			break
		}
		f.remote.objects[hash] = local
	}
	for _, rows := range all {
		if !slices.Contains(rows[from], to) {
			rows[from] = append(rows[from], to)
		}
	}
	return nil
}

type fakeFile struct {
	content string
	mode    entities.FileMode
}

// fakeMount has files in memory. A directory is there if something is in it.
type fakeMount struct {
	remote *fakeRemote
	pairs  *filesystem.HashPairs
	taps   *filesystem.TapRecords

	mu    sync.Mutex
	files map[string]fakeFile
	// hashed counts the files that were compared.
	hashed int
	// err, if set, is the answer to all comparisons.
	err error
}

func (m *fakeMount) TapRecords() *filesystem.TapRecords { return m.taps }
func (m *fakeMount) HashPairs() *filesystem.HashPairs   { return m.pairs }

func (m *fakeMount) write(p, content string) {
	m.writeMode(p, content, entities.FileModeRegular)
}

func (m *fakeMount) writeMode(p, content string, mode entities.FileMode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[p] = fakeFile{content: content, mode: mode}
}

func (m *fakeMount) remove(p string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, p)
}

// stat stores the content, as casfs does when it is asked for a hash.
func (m *fakeMount) stat(p string) *entities.PatchEntry {
	m.mu.Lock()
	f, ok := m.files[p]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return &entities.PatchEntry{Path: p, Mode: f.mode, Hash: m.remote.putBlob(f.content), Size: int64(len(f.content))}
}

// list returns the hash of the names in a directory, or zero if it is not there.
func (m *fakeMount) list(dir string) entities.Hash {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make(map[string]struct{})
	for p := range m.files {
		if rest, ok := strings.CutPrefix(p, dir+"/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			names[name] = struct{}{}
		}
	}
	if len(names) == 0 {
		return entities.ZeroHash
	}
	return objects.HashBlobBytes([]byte(strings.Join(slices.Sorted(maps.Keys(names)), "\n")))
}

// find is stat that also finds directories and has the errors of a file system.
func (m *fakeMount) find(p string) (*entities.PatchEntry, error) {
	if m.err != nil {
		return nil, m.err
	}
	if stat := m.stat(p); stat != nil {
		return stat, nil
	}
	if hash := m.list(p); !hash.IsZero() {
		return &entities.PatchEntry{Path: p, Mode: entities.FileModeDir, Hash: hash}, nil
	}
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if stat := m.stat(dir); stat != nil && stat.Mode.IsFile() {
			return nil, fmt.Errorf("find %s: %w", p, syscall.ENOTDIR)
		}
	}
	return nil, entities.NotExistErrf("no file %s", p)
}

// Matches compares and fails as CasfsMount.Matches does: it does not look at the modes of files and links, and a file
// in place of a parent is not a match error.
func (m *fakeMount) Matches(ctx context.Context, goCnt int64, chroot string, patch entities.Patch) error {
	for _, p := range patch {
		if p.Path == "" || p.Path == "." {
			continue
		}
		stat, err := m.find(p.Path)
		isDir := p.Mode&entities.FileModeDir == entities.FileModeDir
		switch {
		case entities.IsNotExist(err) || isDir && errors.Is(err, syscall.ENOTDIR):
			return filesystem.NewMatchError("cannot find %s", p.Path)
		case err != nil:
			return fmt.Errorf("failed to read xattr for %s: %w", p.Path, err)
		case isDir:
			if stat.Mode != entities.FileModeDir || !p.Hash.IsZero() && stat.Hash != p.Hash {
				return filesystem.NewMatchError("directory %s", p.Path)
			}
		case !p.Mode.IsStat() && stat.Hash != p.Hash:
			return filesystem.NewMatchError("file %s", p.Path)
		}
	}
	return nil
}

func (m *fakeMount) HashStats(ctx context.Context, goCnt int64, prefix string, paths []string) ([]entities.HashStat, map[string]string) {
	stats := make([]entities.HashStat, len(paths))
	errs := make(map[string]string)
	for i, p := range paths {
		p = path.Join(prefix, p)
		stat, err := m.find(p)
		switch {
		case err == nil:
			stats[i] = entities.HashStat{Hash: stat.Hash, Mode: stat.Mode, Size: stat.Size}
		case entities.IsNotExist(err):
			stats[i] = entities.HashStat{Hash: entities.EmptyFileHash}
		default:
			errs[p] = err.Error()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hashed += len(paths)
	return stats, errs
}

// node is a machine with a mount, the server under test and a client.
type node struct {
	store  *fakeStore
	mnt    *fakeMount
	server *Server
	socket string
	conn   *grpc.ClientConn
}

func newNode(t *testing.T, remote *fakeRemote) *node {
	store := &fakeStore{
		remote:  remote,
		objects: make(map[entities.Hash][]byte),
		rows:    make(map[entities.Hash][]entities.Hash),
		fetched: make(map[entities.Hash]int),
	}
	mnt := &fakeMount{
		remote: remote,
		pairs:  filesystem.NewHashPairs(store, xxmap.NewStringMap[entities.SHA256]()),
		taps:   filesystem.NewTapRecords(),
		files:  make(map[string]fakeFile),
	}
	dir := t.TempDir()
	server, err := New(Options{MountPoint: dir, CacheDir: dir, Mount: mnt, Store: store})
	require.NoError(t, err)
	n := &node{store: store, mnt: mnt, server: server, socket: filepath.Join(dir, "s")}
	l, err := net.Listen("unix", n.socket)
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-served)
	})
	n.conn = n.connect(t)
	return n
}

func (n *node) connect(t *testing.T) *grpc.ClientConn {
	conn, err := grpc.NewClient("unix:"+n.socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// session returns the session of the test process, which has to be connected.
func (n *node) session(t *testing.T) *session {
	_, err := re.NewCapabilitiesClient(n.conn).GetCapabilities(context.Background(), &re.GetCapabilitiesRequest{})
	require.NoError(t, err)
	n.server.sessions.mu.Lock()
	defer n.server.sessions.mu.Unlock()
	require.Len(t, n.server.sessions.byPID, 1)
	for _, s := range n.server.sessions.byPID {
		return s
	}
	return nil
}

func digestOf(content []byte) *re.Digest {
	return &re.Digest{Hash: entities.SHA256(sha256.Sum256(content)).String(), SizeBytes: int64(len(content))}
}

func marshal(t *testing.T, m proto.Message) []byte {
	raw, err := proto.Marshal(m)
	require.NoError(t, err)
	return raw
}

// step is a build step as Siso sends it.
type step struct {
	id       string
	key      string
	mnemonic string
	target   string
	workDir  string
	// inputs are the files that the messages show.
	inputs map[string]fakeFile
	tap    *filesystem.TapRecord
	result *re.ActionResult
	// uploads are blobs that Siso has besides the messages.
	uploads [][]byte
	// action is set by messages.
	action []byte
}

// directories returns the digest of the root and all messages.
func directories(t *testing.T, files map[string]fakeFile) (*re.Digest, [][]byte) {
	dir := &re.Directory{}
	subs := make(map[string]map[string]fakeFile)
	var all [][]byte
	for _, p := range slices.Sorted(maps.Keys(files)) {
		f := files[p]
		name, rest, below := strings.Cut(p, "/")
		switch {
		case below:
			if subs[name] == nil {
				subs[name] = make(map[string]fakeFile)
			}
			if rest != "" { // "dir/" is an empty directory.
				subs[name][rest] = f
			}
		case f.mode == entities.FileModeSymlink:
			dir.Symlinks = append(dir.Symlinks, &re.SymlinkNode{Name: name, Target: f.content})
		default:
			dir.Files = append(dir.Files, &re.FileNode{Name: name, Digest: digestOf([]byte(f.content)), IsExecutable: f.mode == entities.FileModeExecutable})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(subs)) {
		d, messages := directories(t, subs[name])
		dir.Directories = append(dir.Directories, &re.DirectoryNode{Name: name, Digest: d})
		all = append(all, messages...)
	}
	raw := marshal(t, dir)
	return digestOf(raw), append(all, raw)
}

func (s *step) messages(t *testing.T) [][]byte {
	root, messages := directories(t, s.inputs)
	command := marshal(t, &re.Command{Arguments: []string{"cc", s.key}, WorkingDirectory: s.workDir})
	if s.action == nil {
		s.action = marshal(t, &re.Action{CommandDigest: digestOf(command), InputRootDigest: root})
	}
	return append(messages, command, s.action)
}

func (s *step) context() context.Context {
	md, err := proto.Marshal(&re.RequestMetadata{ActionId: s.id, ActionMnemonic: s.mnemonic, TargetId: s.target})
	if err != nil {
		panic(err)
	}
	return metadata.AppendToOutgoingContext(context.Background(), requestMetadataKey, string(md))
}

func (n *node) list(s *step, pageSize int32) (*pb.ListActionsResponse, error) {
	resp := &pb.ListActionsResponse{}
	err := n.conn.Invoke(s.context(), "/build.bazel.remote.execution.v2.ActionCache/ListActions",
		&pb.ListActionsRequest{InstanceName: "main", LookupKey: s.key, PageSize: pageSize, DigestFunction: re.DigestFunction_SHA256}, resp)
	return resp, err
}

// upload sends the blobs that the server does not have and returns how many these are.
func (n *node) upload(t *testing.T, s *step, blobs [][]byte) int {
	cas := re.NewContentAddressableStorageClient(n.conn)
	find := &re.FindMissingBlobsRequest{DigestFunction: re.DigestFunction_SHA256}
	byHash := make(map[string][]byte)
	for _, b := range blobs {
		// Siso does not send the empty blob.
		if len(b) > 0 {
			d := digestOf(b)
			byHash[d.Hash] = b
			find.BlobDigests = append(find.BlobDigests, d)
		}
	}
	missing, err := cas.FindMissingBlobs(s.context(), find)
	require.NoError(t, err)
	update := &re.BatchUpdateBlobsRequest{DigestFunction: re.DigestFunction_SHA256}
	for _, d := range missing.MissingBlobDigests {
		update.Requests = append(update.Requests, &re.BatchUpdateBlobsRequest_Request{Digest: d, Data: byHash[d.Hash]})
	}
	resp, err := cas.BatchUpdateBlobs(s.context(), update)
	require.NoError(t, err)
	for _, r := range resp.Responses {
		require.Equal(t, int32(codes.OK), r.Status.GetCode(), r.Status.GetMessage())
	}
	return len(missing.MissingBlobDigests)
}

func (n *node) update(s *step) error {
	_, err := re.NewActionCacheClient(n.conn).UpdateActionResult(s.context(), &re.UpdateActionResultRequest{
		InstanceName: "main", ActionDigest: digestOf(s.action), ActionResult: s.result, DigestFunction: re.DigestFunction_SHA256,
	})
	return err
}

func (n *node) addLookup(s *step) error {
	return n.conn.Invoke(s.context(), "/build.bazel.remote.execution.v2.ActionCache/AddActionLookup",
		&pb.AddActionLookupRequest{InstanceName: "main", LookupKey: s.key, ActionDigest: digestOf(s.action), DigestFunction: re.DigestFunction_SHA256}, &pb.AddActionLookupResponse{})
}

// run does what follows after the step ran.
func (n *node) run(t *testing.T, s *step) error {
	if s.tap != nil {
		n.mnt.taps.Add(s.id, s.tap)
	}
	n.upload(t, s, append(s.messages(t), s.uploads...))
	if err := n.update(s); err != nil {
		return err
	}
	return n.addLookup(s)
}

func (s *step) read(p string) *entities.PatchEntry {
	return s.tap.Reads[slices.IndexFunc(s.tap.Reads, func(e *entities.PatchEntry) bool { return e.Path == p })]
}

func (s *step) written(p string) *entities.PatchEntry {
	return s.tap.Writes[slices.IndexFunc(s.tap.Writes, func(e *entities.PatchEntry) bool { return e.Path == p })]
}

// checkedLink is the read of a step that looked at a link without following it.
func checkedLink(n *node, p string) *entities.PatchEntry {
	read := n.mnt.stat(p)
	read.Mode.SetStat()
	read.Size = 0
	return read
}

func (s *step) removeWrite(p string) {
	w := s.written(p)
	s.tap.Writes = slices.DeleteFunc(s.tap.Writes, func(e *entities.PatchEntry) bool { return e == w })
}

// prepare puts the files that the step of newStep needs into the mount.
func prepare(n *node) {
	n.mnt.write("src/a.c", "source")
	n.mnt.writeMode("src/run.sh", "script", entities.FileModeExecutable)
	n.mnt.writeMode("src/link", "a.c", entities.FileModeSymlink)
	n.mnt.write("src/config", "config")
}

// newStep returns a step that read src/a.c, src/run.sh and src/link, listed src, checked src/config, and wrote
// out/a.o, which is linked as out/latest, and out/gen/b.h.
func newStep(t *testing.T, n *node) *step {
	prepare(n)
	s := &step{
		id:  "step",
		key: "key",
		inputs: map[string]fakeFile{
			"src/a.c":    {content: "source", mode: entities.FileModeRegular},
			"src/run.sh": {content: "script", mode: entities.FileModeExecutable},
			"src/link":   {content: "a.c", mode: entities.FileModeSymlink},
			"src/empty/": {},
		},
		tap: &filesystem.TapRecord{OutDir: "out"},
	}
	for _, p := range []string{"src/a.c", "src/run.sh", "src/link"} {
		s.tap.Reads = append(s.tap.Reads, n.mnt.stat(p))
	}
	checked := n.mnt.stat("src/config")
	checked.Mode.SetStat()
	checked.Hash = entities.ZeroHash
	s.tap.Reads = append(s.tap.Reads, checked,
		&entities.PatchEntry{Path: "src", Mode: entities.FileModeDir, Hash: n.mnt.list("src")},
		&entities.PatchEntry{Path: "", Mode: entities.FileModeDir, Hash: n.mnt.list("src")})

	n.mnt.write("out/a.o", "object")
	n.mnt.writeMode("out/latest", "a.o", entities.FileModeSymlink)
	n.mnt.write("out/gen/b.h", "header")
	for _, p := range []string{"out/a.o", "out/latest", "out/gen/b.h"} {
		w := n.mnt.stat(p)
		s.tap.Writes = append(s.tap.Writes, w)
		if w.Mode.IsFile() {
			_, err := n.mnt.pairs.Make(context.Background(), w.Hash)
			require.NoError(t, err)
		}
	}
	_, messages := directories(t, map[string]fakeFile{"b.h": {content: "header", mode: entities.FileModeRegular}})
	gen := &re.Directory{}
	require.NoError(t, proto.Unmarshal(messages[0], gen))
	tree := marshal(t, &re.Tree{Root: gen})
	s.uploads = [][]byte{[]byte("object"), []byte("header"), []byte("warning"), tree}
	s.result = &re.ActionResult{
		OutputFiles:        []*re.OutputFile{{Path: "out/a.o", Digest: digestOf([]byte("object"))}},
		OutputFileSymlinks: []*re.OutputSymlink{{Path: "out/latest", Target: "a.o"}}, //nolint:staticcheck // Siso uses version 2.0
		OutputDirectories:  []*re.OutputDirectory{{Path: "out/gen", TreeDigest: digestOf(tree)}},
		StderrDigest:       digestOf([]byte("warning")),
		ExecutionMetadata:  &re.ExecutedActionMetadata{Worker: "machine", WorkerStartTimestamp: timestamppb.Now()},
	}
	return s
}

func readTree(n *node, s *step, root *re.Digest) ([]*re.Directory, error) {
	stream, err := re.NewContentAddressableStorageClient(n.conn).GetTree(s.context(), &re.GetTreeRequest{RootDigest: root})
	if err != nil {
		return nil, err
	}
	var dirs []*re.Directory
	for {
		resp, err := stream.Recv()
		if err == io.EOF { //nolint:errorlint // gRPC returns it as is
			return dirs, nil
		}
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, resp.Directories...)
	}
}

func readBlob(n *node, s *step, d *re.Digest) ([]byte, error) {
	stream, err := bytestream.NewByteStreamClient(n.conn).Read(s.context(), &bytestream.ReadRequest{ResourceName: fmt.Sprintf("main/blobs/%s/%d", d.Hash, d.SizeBytes)})
	if err != nil {
		return nil, err
	}
	var content []byte
	for {
		resp, err := stream.Recv()
		if err == io.EOF { //nolint:errorlint // gRPC returns it as is
			return content, nil
		}
		if err != nil {
			return nil, err
		}
		content = append(content, resp.Data...)
	}
}

// addVariant stores a result for the same key with another content of one input.
func addVariant(t *testing.T, n *node, i int, input, content string) *step {
	n.mnt.write(input, content)
	s := newStep(t, n)
	s.id = fmt.Sprintf("variant-%d", i)
	s.inputs[input] = fakeFile{content: content, mode: entities.FileModeRegular}
	s.tap.Reads = append(s.tap.Reads, n.mnt.stat(input))
	require.NoError(t, n.run(t, s))
	return s
}

func mustDigest(t *testing.T, content []byte) reapi.SHA256Digest {
	d, err := parseDigest(digestOf(content))
	require.NoError(t, err)
	return d
}

func requireCode(t *testing.T, want codes.Code, err error) {
	t.Helper()
	require.Equal(t, want, status.Code(err), "%v", err)
}
