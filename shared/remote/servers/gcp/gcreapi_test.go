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

package gcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/storage"
	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/casdb"
	"github.com/google/abfs/shared/remote/servers/gcp/depot"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

const gitSHA1 = re.DigestFunction_GITSHA1

func digestOf(content string) *re.Digest {
	return &re.Digest{Hash: objects.HashBlobBytes([]byte(content)).String(), SizeBytes: int64(len(content))}
}

// reapiKey returns the object that the REAPI services store for action.
func reapiKey(t *testing.T, action *re.Digest) *binding.REAPIActionKey {
	t.Helper()
	key := &binding.REAPIActionKey{DigestFunction: gitSHA1.String(), ActionHash: action.Hash, ActionSize: action.SizeBytes}
	require.NoError(t, key.Encode())
	return key
}

func getResult(t *testing.T, r *reapi.Server, action *re.Digest) *re.ActionResult {
	t.Helper()
	got, err := r.GetActionResult(context.Background(), &re.GetActionResultRequest{ActionDigest: action, DigestFunction: gitSHA1})
	require.NoError(t, err)
	return got
}

func updateResult(t *testing.T, r *reapi.Server, action *re.Digest, result *re.ActionResult) {
	t.Helper()
	_, err := r.UpdateActionResult(context.Background(), &re.UpdateActionResultRequest{ActionDigest: action, ActionResult: result, DigestFunction: gitSHA1})
	require.NoError(t, err)
}

// outputDirectory returns a result with a directory that holds one file and a
// nested directory with another, and the content of the tree that names them.
func outputDirectory(t *testing.T, file, nested string) (result *re.ActionResult, tree string) {
	t.Helper()
	child := &re.Directory{Files: []*re.FileNode{{Name: "n", Digest: digestOf(nested)}}}
	childBytes, err := proto.Marshal(child)
	require.NoError(t, err)
	treeBytes, err := proto.Marshal(&re.Tree{
		Root:     &re.Directory{Files: []*re.FileNode{{Name: "f", Digest: digestOf(file)}}, Directories: []*re.DirectoryNode{{Name: "d", Digest: digestOf(string(childBytes))}}},
		Children: []*re.Directory{child},
	})
	require.NoError(t, err)
	tree = string(treeBytes)
	return &re.ActionResult{OutputDirectories: []*re.OutputDirectory{{Path: "dir", TreeDigest: digestOf(tree)}}}, tree
}

// reapiResult stores a result of key that was received and last used at the
// given time.
func (f *gcFixture) reapiResult(key entities.Hash, result *re.ActionResult, at time.Time, blobs ...entities.Hash) entities.Hash {
	f.t.Helper()
	message, err := proto.Marshal(result)
	require.NoError(f.t, err)
	hash := f.object(&binding.REAPIActionResult{ActionKey: key, Received: at.UTC(), Result: message, Blobs: blobs}, f.old)
	f.mapRow(key, hash, at)
	return hash
}

func TestREAPI_StoresResultWithGC(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s := newGCHooksServer(t, &NewServerOpts{GCTouchInterval: time.Hour})
	r := reapi.New(s, nil, nil)
	action := digestOf("action")
	want, treeContent := outputDirectory(t, "file", "nested")
	tree, file, nested := putBlob(t, s, treeContent), putBlob(t, s, "file"), putBlob(t, s, "nested")
	updateResult(t, r, action, want)
	require.True(proto.Equal(want, getResult(t, r, action)))

	key := reapiKey(t, action).Hash
	row := readGCRow(t, s, key)
	require.NotNil(row)
	require.Equal(string(binding.ObjectTypeREAPIActionKey), row.Type)
	require.Empty(row.Edges)
	results, err := s.MapResults(ctx, key)
	require.NoError(err)
	require.Len(results, 1)
	row = readGCRow(t, s, results[0])
	require.NotNil(row)
	require.Equal(string(binding.ObjectTypeREAPIActionResult), row.Type)
	require.ElementsMatch([]entities.Hash{key, tree, file, nested}, row.Edges)
}

// A blob that FindMissingBlobs reports as present is touched, and rescued when
// it was condemned.
func TestREAPI_FindMissingBlobsTouches(t *testing.T) {
	require := require.New(t)
	now := uint32(1)
	setCacheNow(t, &now)
	s := newGCHooksServer(t, &NewServerOpts{GCTouchInterval: time.Hour})
	present := putBlob(t, s, "present")
	condemned := putBlob(t, s, "condemned")
	condemnObject(t, s, condemned, 3)
	s.gcHooks.toucher.Close()
	fake := &fakeToucher{}
	s.gcHooks.toucher = fake
	// A new touch period, so that every object is touched again.
	now += 3600

	resp, err := reapi.New(s, nil, nil).FindMissingBlobs(context.Background(), &re.FindMissingBlobsRequest{
		BlobDigests:    []*re.Digest{digestOf("present"), digestOf("absent"), digestOf("condemned")},
		DigestFunction: gitSHA1,
	})
	require.NoError(err)
	require.Len(resp.MissingBlobDigests, 1)
	require.Equal(digestOf("absent").Hash, resp.MissingBlobDigests[0].Hash)
	require.Equal([]entities.Hash{present}, fake.waited)
	require.False(isCondemned(t, s, condemned))
	require.True(objectTouched(t, s, condemned), "the rescue wrote no touch")
}

// A lookup reads all results of an action, and records a use of the map row
// only for the one it returns. So does an update that finds its result stored.
// The objects of all results are touched, and the returned one is rescued.
func TestREAPI_TouchesOnlyTheReturnedMapRow(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	now := uint32(1)
	setCacheNow(t, &now)
	s := newGCHooksServer(t, &NewServerOpts{GCTouchInterval: time.Hour})
	s.gcHooks.toucher.Close()
	fake := &fakeToucher{}
	s.gcHooks.toucher = fake
	r := reapi.New(s, nil, nil)
	action := digestOf("action")
	key := reapiKey(t, action).Hash
	stored := func() []entities.Hash {
		results, err := s.casdb.MapResults(ctx, key)
		require.NoError(err)
		return results
	}
	updateResult(t, r, action, &re.ActionResult{StdoutRaw: []byte("replaced")})
	require.Len(stored(), 1)
	replaced := stored()[0]
	want := &re.ActionResult{StdoutRaw: []byte("newest")}
	updateResult(t, r, action, want)
	require.Len(stored(), 2)
	newest := stored()[0]
	if newest == replaced {
		newest = stored()[1]
	}
	require.Empty(fake.mapRows)

	now += 3600
	condemnObject(t, s, newest, 3)
	require.True(proto.Equal(want, getResult(t, r, action)))
	require.Equal([]string{casdb.MapRowKey(key, newest)}, fake.mapRows)
	require.ElementsMatch([]entities.Hash{key, replaced}, fake.waited)
	require.False(isCondemned(t, s, newest))
	require.True(objectTouched(t, s, newest), "the rescue wrote no touch")

	now += 3600
	fake.mapRows = nil
	updateResult(t, r, action, want)
	require.Equal([]string{casdb.MapRowKey(key, newest)}, fake.mapRows)

	now += 3600
	fake.mapRows = nil
	_, err := s.MapResults(ctx, key)
	require.NoError(err)
	require.ElementsMatch([]string{casdb.MapRowKey(key, newest), casdb.MapRowKey(key, replaced)}, fake.mapRows)
}

// A result with an output directory that was not used for the map retention is
// deleted with its key and every file of the directory, and an undo brings all
// of them back.
func TestDeleteGC_REAPIResult(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	// The undo restores only chunks of the depots of the server.
	require.NoError(f.s.setMasterDepot(ctx, f.bucket, false))
	t.Cleanup(func() { _ = f.s.storage.Close() })
	action := digestOf("action")
	want, treeContent := outputDirectory(t, "file", "nested")
	tree, file, nested := f.blob(treeContent, f.old), f.blob("file", f.old), f.blob("nested", f.old)
	key := f.object(reapiKey(t, action), f.old)
	result := f.reapiResult(key, want, f.old, tree, file, nested)
	all := []entities.Hash{key, result, tree, file, nested}

	res, err := f.condemn(nil)
	require.NoError(err)
	require.Equal(&collector.MapCounts{Rows: 1, Expired: 1}, res.Report.Maps[collector.MapREAPI])
	requireReachable(t, res, false, all...)
	f.age()
	res = f.deletes(nil)
	require.Equal(int64(1), res.Report.Delete.Step.MapRowsDeleted)
	require.Equal(int64(5), res.Report.Delete.Step.Deleted)
	f.requireGone(all...)

	rep, rows := f.undo(2, 2)
	require.Equal(int64(5), rep.Restored)
	require.Equal(int64(1), rep.MapRowsRestored)
	require.Zero(rep.NotRestored())
	require.Len(rows, 5)
	require.Equal(result.String(), rows[4], "the result came back before what it links")
	f.requirePresent(all...)
	require.True(proto.Equal(want, getResult(t, reapi.New(f.s, nil, nil), action)))
	res = f.run(nil)
	require.Equal(&collector.MapCounts{Rows: 1, Live: 1}, res.Report.Maps[collector.MapREAPI])
	requireReachable(t, res, true, all...)
}

// Lookups keep the result they return and let the one it replaced expire,
// although they read both.
func TestDeleteGC_ReplacedREAPIResultExpires(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	action := digestOf("action")
	key := f.object(reapiKey(t, action), f.old)
	store := func(content string, at time.Time) (*re.ActionResult, entities.Hash, entities.Hash) {
		out := f.blob(content, f.old)
		result := &re.ActionResult{OutputFiles: []*re.OutputFile{{Path: "out", Digest: digestOf(content)}}}
		return result, f.reapiResult(key, result, at, out), out
	}
	_, replaced, replacedOut := store("replaced", f.old)
	want, newest, newestOut := store("newest", f.old.Add(time.Hour))

	require.NoError(f.s.enableGCHooks(ctx, &NewServerOpts{GCTouchInterval: time.Hour}))
	t.Cleanup(f.s.stopGCHooks)
	require.True(proto.Equal(want, getResult(t, reapi.New(f.s, nil, nil), action)))
	// Closing it writes the touches.
	f.s.gcHooks.toucher.Close()

	// The lookup touched the replaced object, so only its map row goes at first.
	res := f.deletes(nil)
	require.Equal(&collector.MapCounts{Rows: 2, Live: 1, Expired: 1}, res.Report.Maps[collector.MapREAPI])
	require.Equal(int64(1), res.Report.Delete.Plan.ExpiredMapRows)
	require.Equal(int64(1), res.Report.Delete.Step.MapRowsDeleted)
	results, err := f.s.casdb.MapResults(ctx, key)
	require.NoError(err)
	require.Equal([]entities.Hash{newest}, results)

	// Age the touches past the grace.
	mut := bigtable.NewMutation()
	mut.DeleteCellsInFamily(gc.TouchFamily)
	for _, k := range []entities.Hash{key, replaced, newest} {
		require.NoError(f.s.casdb.BTClient().Open(gc.TableName).Apply(ctx, k.String(), mut))
	}
	f.deletes(nil)
	f.age()
	res = f.deletes(nil)
	require.Equal(int64(2), res.Report.Delete.Step.Deleted)
	f.requireGone(replaced, replacedOut)
	f.requirePresent(key, newest, newestOut)
}

// lookupResult returns a result of key with one output. It read another file
// that its messages do not name.
func lookupResult(key entities.Hash, output, read string) *binding.REAPILookupResult {
	return &binding.REAPILookupResult{
		Key:          key,
		Action:       []byte("action of " + output),
		ActionResult: []byte("result of " + output),
		ExtraReads:   entities.Patch{{Path: "in/file", Mode: entities.FileModeRegular, Hash: objects.HashBlobBytes([]byte(read))}},
		Outputs:      []binding.REAPIOutput{{SHA256: sha256.Sum256([]byte(output)), Hash: objects.HashBlobBytes([]byte(output)), Size: int64(len(output))}},
	}
}

// The server wants the key and the outputs of a lookup result before the
// result, but not the files that the step only read.
func TestREAPILookup_StoresResultWithGC(t *testing.T) {
	require := require.New(t)
	s := newGCHooksServer(t, &NewServerOpts{GCTouchInterval: time.Hour})
	key := putObject(t, s, &binding.REAPILookupKey{DigestFunction: "SHA256", LookupKey: "step"})
	result := lookupResult(key, "output", "read")
	require.NoError(result.Encode())
	output := result.Outputs[0].Hash
	var linkErr *remote.ErrObjectLinkValidation
	require.ErrorAs(putRaw(s, result.Hash, result.Encoded), &linkErr)
	require.Equal([]entities.Hash{output}, linkErr.MissingLinks)
	putBlob(t, s, "output")
	require.NoError(putRaw(s, result.Hash, result.Encoded))

	row := readGCRow(t, s, key)
	require.NotNil(row)
	require.Equal(string(binding.ObjectTypeREAPILookupKey), row.Type)
	require.Empty(row.Edges)
	row = readGCRow(t, s, result.Hash)
	require.NotNil(row)
	require.Equal(string(binding.ObjectTypeREAPILookupResult), row.Type)
	require.ElementsMatch([]entities.Hash{key, output}, row.Edges)
}

// Of two results of one lookup key, only the one whose map row was not used for
// the map retention is deleted, with its output. An undo brings both back. A
// file that a step only read is not kept by its result.
func TestDeleteGC_REAPILookupResults(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	// The undo restores only chunks of the depots of the server.
	require.NoError(f.s.setMasterDepot(ctx, f.bucket, false))
	t.Cleanup(func() { _ = f.s.storage.Close() })
	key := f.object(&binding.REAPILookupKey{DigestFunction: "SHA256", LookupKey: "step"}, f.old)
	store := func(output, read string, used time.Time) (result, out, in entities.Hash) {
		out, in = f.blob(output, f.old), f.blob(read, f.old)
		result = f.object(lookupResult(key, output, read), f.old)
		f.mapRow(key, result, used)
		return result, out, in
	}
	unused, unusedOut, unusedIn := store("unused", "read by unused", f.old)
	used, usedOut, usedIn := store("used", "read by used", f.now)

	res, err := f.condemn(nil)
	require.NoError(err)
	require.Equal(&collector.MapCounts{Rows: 2, Live: 1, Expired: 1}, res.Report.Maps[collector.MapREAPI])
	requireReachable(t, res, true, key, used, usedOut)
	requireReachable(t, res, false, unused, unusedOut, unusedIn, usedIn)
	f.age()
	res = f.deletes(nil)
	require.Equal(int64(1), res.Report.Delete.Step.MapRowsDeleted)
	require.Equal(int64(4), res.Report.Delete.Step.Deleted)
	f.requireGone(unused, unusedOut, unusedIn, usedIn)
	f.requirePresent(key, used, usedOut)
	results, err := f.s.casdb.MapResults(ctx, key)
	require.NoError(err)
	require.Equal([]entities.Hash{used}, results)

	rep, _ := f.undo(2, 2)
	require.Equal(int64(4), rep.Restored)
	require.Equal(int64(1), rep.MapRowsRestored)
	require.Zero(rep.NotRestored())
	f.requirePresent(unused, unusedOut)
	results, err = f.s.casdb.MapResults(ctx, key)
	require.NoError(err)
	require.ElementsMatch([]entities.Hash{used, unused}, results)
	want := lookupResult(key, "unused", "read by unused")
	require.NoError(want.Encode())
	got, err := remote.FetchObject[binding.REAPILookupResult](ctx, remote.NewCompressingProvider(f.s), unused)
	require.NoError(err)
	require.Equal(want, got)
}

// uploadStream is the server side of a ByteStream upload with one message.
type uploadStream struct {
	bytestream.ByteStream_WriteServer
	req  *bytestream.WriteRequest
	resp *bytestream.WriteResponse
}

func (s *uploadStream) Context() context.Context { return context.Background() }

func (s *uploadStream) Recv() (*bytestream.WriteRequest, error) {
	if s.req == nil {
		return nil, io.EOF
	}
	req := s.req
	s.req = nil
	return req, nil
}

func (s *uploadStream) SendAndClose(resp *bytestream.WriteResponse) error {
	s.resp = resp
	return nil
}

// The index row of a blob outlives the blob. It must not make the blob look
// present, and a new upload must work.
func TestDeleteGC_SHA256Blob(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	r := reapi.New(f.s, f.s, f.s)
	content := "indexed blob"
	sum := sha256.Sum256([]byte(content))
	digest := &re.Digest{Hash: hex.EncodeToString(sum[:]), SizeBytes: int64(len(content))}
	upload := func() {
		stream := &uploadStream{req: &bytestream.WriteRequest{
			ResourceName: fmt.Sprintf("uploads/u/blobs/%s/%d", digest.Hash, digest.SizeBytes), Data: []byte(content), FinishWrite: true,
		}}
		require.NoError(r.Write(stream))
		require.Equal(digest.SizeBytes, stream.resp.CommittedSize)
	}
	missing := func() int {
		resp, err := r.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{BlobDigests: []*re.Digest{digest}})
		require.NoError(err)
		return len(resp.MissingBlobDigests)
	}

	blob := f.blob(content, f.old)
	require.Equal(1, missing(), "a blob without an index row")
	require.NoError(f.s.StoreSHA256(ctx, sum, reapi.IndexedBlob{Hash: blob, Size: digest.SizeBytes}))
	_, err := f.condemn(nil)
	require.NoError(err)
	f.age()
	f.deletes(nil)
	f.requireGone(blob)

	rows, err := f.s.LookupSHA256(ctx, []entities.SHA256{sum})
	require.NoError(err)
	require.Equal(blob, rows[0].Hash, "the index row stays")
	require.Equal(1, missing())
	upload()
	f.requirePresent(blob)
	require.Zero(missing())
}

// mappingStream is the server side of a GetChunkMapping call.
type mappingStream struct {
	re.ContentAddressableStorage_GetChunkMappingServer
	chunks []*re.Digest
}

func (s *mappingStream) Context() context.Context { return context.Background() }

func (s *mappingStream) Send(resp *re.GetChunkMappingResponse) error {
	s.chunks = append(s.chunks, resp.ChunkDigests...)
	return nil
}

// A file does not keep its chunks. When the collector has deleted them, the
// server cuts the file again.
func TestDeleteGC_ChunksOfLiveFile(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	r := reapi.New(f.s, f.s, f.s)
	caps, err := r.GetCapabilities(ctx, &re.GetCapabilitiesRequest{})
	require.NoError(err)
	size := int(caps.CacheCapabilities.RepMaxCdcParams.MinChunkSizeBytes)
	content := make([]byte, 2*size)
	_, err = rand.Read(content)
	require.NoError(err)
	digest := digestOf(string(content))
	mapping := func() []*re.Digest {
		stream := &mappingStream{}
		require.NoError(r.GetChunkMapping(&re.GetChunkMappingRequest{BlobDigest: digest, DigestFunction: gitSHA1}, stream))
		return stream.chunks
	}

	file := f.blob(string(content), f.old)
	f.ref("platform/a", "refs/heads/main", f.tree(f.old, file), f.old)
	// The cut finds these chunks and stores only their list.
	chunks := []entities.Hash{f.blob(string(content[:size]), f.old), f.blob(string(content[size:]), f.old)}
	require.Len(mapping(), 2)
	_, err = f.condemn(nil)
	require.NoError(err)
	f.age()
	f.deletes(nil)
	f.requireGone(chunks...)
	f.requirePresent(file)
	listed, err := f.s.LookupChunks(ctx, gitSHA1, digest.Hash)
	require.NoError(err)
	require.Len(listed, 2, "the list stays")

	require.NoError(f.s.enableGCHooks(ctx, &NewServerOpts{GCTouchInterval: time.Hour}))
	t.Cleanup(f.s.stopGCHooks)
	var joined []byte
	for i, d := range mapping() {
		require.Equal(chunks[i].String(), d.Hash)
		read, err := r.BatchReadBlobs(ctx, &re.BatchReadBlobsRequest{Digests: []*re.Digest{d}, DigestFunction: gitSHA1})
		require.NoError(err)
		require.Zero(read.Responses[0].Status.Code, read.Responses[0].Status.Message)
		joined = append(joined, read.Responses[0].Data...)
	}
	require.True(bytes.Equal(content, joined))
	f.requirePresent(chunks...)
}

// A large file and its chunks have no part in Bigtable, but the same content
// from an ABFS client has one. Both can be read and removed in the same way.
func TestREAPI_LargeBlobsSkipBigtable(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s := newEmulatorServer(t, nil)
	r := reapi.New(s, s, s)
	caps, err := r.GetCapabilities(ctx, &re.GetCapabilitiesRequest{})
	require.NoError(err)
	size := int(caps.CacheCapabilities.RepMaxCdcParams.MinChunkSizeBytes)
	depots := func(name entities.Hash) []string {
		content, err := s.casdb.GetContent(ctx, name)
		require.NoError(err)
		var parts []depot.Chunk
		require.NoError(json.Unmarshal([]byte(content.Content), &parts))
		names := make([]string, len(parts))
		for i, p := range parts {
			names[i] = p.Depot
		}
		return names
	}
	upload := func(content []byte) entities.Hash {
		d := digestOf(string(content))
		resp, err := r.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
			Requests:       []*re.BatchUpdateBlobsRequest_Request{{Digest: d, Data: content}},
			DigestFunction: gitSHA1,
		})
		require.NoError(err)
		require.Zero(resp.Responses[0].Status.Code, resp.Responses[0].Status.Message)
		read, err := r.BatchReadBlobs(ctx, &re.BatchReadBlobsRequest{Digests: []*re.Digest{d}, DigestFunction: gitSHA1})
		require.NoError(err)
		require.True(bytes.Equal(content, read.Responses[0].Data))
		return entities.NewHash(d.Hash)
	}
	// Random content does not shrink.
	content := make([]byte, 4*size)
	_, err = rand.Read(content)
	require.NoError(err)

	chunk := upload(content[:size])
	require.Equal([]string{"bucket"}, depots(chunk))
	require.Equal([]string{"bigtable", "bucket"}, depots(upload(content[size:2*size-1])), "smaller than a chunk")
	require.Equal([]string{"inline"}, depots(upload(make([]byte, size))), "shrinks to a few bytes")
	fromClient := objects.HashBlobBytes(content[2*size : 3*size])
	require.NoError(s.PutObject(ctx, fromClient, remote.NewBlobReaderFromBytes(content[2*size:3*size])))
	require.Equal([]string{"bigtable", "bucket"}, depots(fromClient))
	file := digestOf(string(content))
	require.NoError(r.Write(&uploadStream{req: &bytestream.WriteRequest{
		ResourceName: fmt.Sprintf("uploads/u/blobs/gitsha1/%s/%d", file.Hash, file.SizeBytes), Data: content, FinishWrite: true,
	}}))
	require.Equal([]string{"bucket"}, depots(entities.NewHash(file.Hash)))

	stored, err := s.casdb.GetContent(ctx, chunk)
	require.NoError(err)
	require.NoError(s.depot.Remove(ctx, stored.Content))
	reader, err := s.depot.Load(ctx, stored.Content)
	require.NoError(err)
	defer reader.Close()
	_, err = io.ReadAll(reader)
	require.ErrorIs(err, storage.ErrObjectNotExist)
}

// The server stores the chunks of a large file for itself, so a reader can read it in chunks too.
func TestRoles_ReaderReadsChunks(t *testing.T) {
	require := require.New(t)
	s := newEmulatorServer(t, nil)
	client := newRoleClient(t, s)
	content := make([]byte, 5<<20)
	_, err := rand.Read(content)
	require.NoError(err)
	file := digestOf(string(content))
	require.NoError(s.PutObject(context.Background(), objects.HashBlobBytes(content), remote.NewBlobReaderFromBytes(content)))

	cas := re.NewContentAddressableStorageClient(client.conn)
	stream, err := cas.GetChunkMapping(client.as("reader@example.com"), &re.GetChunkMappingRequest{BlobDigest: file, DigestFunction: gitSHA1})
	require.NoError(err)
	mapping, err := stream.Recv()
	require.NoError(err)
	require.Len(mapping.ChunkDigests, 2)
	var joined []byte
	for _, d := range mapping.ChunkDigests {
		resp, err := cas.BatchReadBlobs(client.as("reader@example.com"), &re.BatchReadBlobsRequest{Digests: []*re.Digest{d}, DigestFunction: gitSHA1})
		require.NoError(err)
		require.Zero(resp.Responses[0].Status.Code, resp.Responses[0].Status.Message)
		joined = append(joined, resp.Responses[0].Data...)
	}
	require.True(bytes.Equal(content, joined))
}
