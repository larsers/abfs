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
	"errors"
	"fmt"
	"slices"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
)

func TestCapabilities(t *testing.T) {
	n := newNode(t, newFakeRemote())
	caps, err := re.NewCapabilitiesClient(n.conn).GetCapabilities(context.Background(), &re.GetCapabilitiesRequest{})
	require.NoError(t, err)
	require.Equal(t, int32(0), caps.HighApiVersion.Minor)
	require.Equal(t, int32(2), caps.HighApiVersion.Major)
	require.Equal(t, []re.DigestFunction_Value{re.DigestFunction_SHA256}, caps.CacheCapabilities.DigestFunctions)
	require.True(t, caps.CacheCapabilities.ActionCacheUpdateCapabilities.UpdateEnabled)
	require.False(t, caps.CacheCapabilities.SplitBlobSupport)
	require.Nil(t, caps.ExecutionCapabilities)
}

func TestRoundTrip(t *testing.T) {
	remote := newFakeRemote()
	first := newNode(t, remote)
	s := newStep(t, first)

	_, err := first.list(s, 10)
	requireCode(t, codes.NotFound, err)
	require.NoError(t, first.run(t, s))
	require.Len(t, remote.results(t), 1)

	second := newNode(t, remote)
	prepare(second)
	resp, err := second.list(s, 10)
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	require.Equal(t, s.action, marshal(t, resp.Actions[0]))

	dirs, err := readTree(second, s, resp.Actions[0].InputRootDigest)
	require.NoError(t, err)
	_, want := directories(t, s.inputs)
	got := make([][]byte, len(dirs))
	for i, dir := range dirs {
		got[i] = marshal(t, dir)
	}
	require.ElementsMatch(t, want, got)

	command, err := re.NewContentAddressableStorageClient(second.conn).BatchReadBlobs(s.context(), &re.BatchReadBlobsRequest{Digests: []*re.Digest{resp.Actions[0].CommandDigest}})
	require.NoError(t, err)
	require.Equal(t, resp.Actions[0].CommandDigest.Hash, digestOf(command.Responses[0].Data).Hash)

	ac := re.NewActionCacheClient(second.conn)
	get := &re.GetActionResultRequest{InstanceName: "main", ActionDigest: digestOf(s.action)}
	result, err := ac.GetActionResult(s.context(), get)
	require.NoError(t, err)
	wantResult := proto.CloneOf(s.result)
	wantResult.ExecutionMetadata = nil
	require.True(t, proto.Equal(wantResult, result), "%v", result)

	// The checks of the lookup were for this step only.
	_, err = ac.GetActionResult((&step{id: "other"}).context(), get)
	requireCode(t, codes.NotFound, err)

	for _, content := range s.uploads {
		got, err := readBlob(second, s, digestOf(content))
		require.NoError(t, err)
		require.Equal(t, content, got)
		// The mount can register a file with this digest.
		_, ok := second.mnt.pairs.BySHA256(entities.NewSHA256(digestOf(content).Hash))
		require.True(t, ok)
	}
	require.Zero(t, second.upload(t, s, s.uploads))
}

func TestReads_NotFound(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := &step{id: "step"}
	_, err := readTree(n, s, digestOf([]byte("unknown")))
	requireCode(t, codes.NotFound, err)
	_, err = readBlob(n, s, digestOf([]byte("unknown")))
	requireCode(t, codes.NotFound, err)
	resp, err := re.NewContentAddressableStorageClient(n.conn).BatchReadBlobs(s.context(), &re.BatchReadBlobsRequest{
		Digests: []*re.Digest{digestOf([]byte("unknown")), digestOf(nil)},
	})
	require.NoError(t, err)
	require.Equal(t, int32(codes.NotFound), resp.Responses[0].Status.GetCode())
	require.Equal(t, int32(codes.OK), resp.Responses[1].Status.GetCode())
}

func TestRead_CloseError(t *testing.T) {
	n := newNode(t, newFakeRemote())
	_, err := n.mnt.pairs.Make(context.Background(), n.store.remote.putBlob("content"))
	require.NoError(t, err)
	n.store.closeErr = errors.New("cacheman is down")
	_, err = readBlob(n, &step{id: "step"}, digestOf([]byte("content")))
	requireCode(t, codes.Unavailable, err)
}

func TestNew_Options(t *testing.T) {
	n := newNode(t, newFakeRemote())
	for want, change := range map[string]func(o *Options){
		"mount point":                func(o *Options) { o.MountPoint = "" },
		"cache directory":            func(o *Options) { o.CacheDir = "" },
		"mount and the store":        func(o *Options) { o.Store = nil },
		"tap records and hash pairs": func(o *Options) { o.Mount = &fakeMount{} },
	} {
		opts := Options{MountPoint: "/mnt/ws", CacheDir: t.TempDir(), Mount: n.mnt, Store: n.store}
		change(&opts)
		_, err := New(opts)
		require.ErrorContains(t, err, want)
	}
}

func TestObservedMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(old) })
	n := newNode(t, newFakeRemote())
	n.session(t)
	require.Equal(t, 1, n.upload(t, &step{id: "step"}, [][]byte{[]byte("content")}))
	// Each record has half of the paths that fit, so the third one makes the first one go.
	for _, id := range []string{"a", "b", "c"} {
		n.mnt.taps.Add(id, &filesystem.TapRecord{Reads: make(entities.Patch, 1<<18)})
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				got[m.Name] = data.DataPoints[0].Value
			case metricdata.Sum[int64]:
				got[m.Name] = data.DataPoints[0].Value
			}
		}
	}
	require.Equal(t, map[string]int64{"abfs.mount.reapi.scratch_size": 7, "abfs.mount.reapi.tap_records_dropped": 1}, got)
}

func TestWrite(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := &step{id: "step"}
	content := bytes.Repeat([]byte("0123456789"), 300_000)
	d := digestOf(content)
	send := func(d *re.Digest, content []byte) error {
		stream, err := bytestream.NewByteStreamClient(n.conn).Write(s.context())
		require.NoError(t, err)
		name := fmt.Sprintf("main/uploads/id/blobs/%s/%d", d.Hash, d.SizeBytes)
		offset := 0
		for chunk := range slices.Chunk(content, 1<<20) {
			if err := stream.Send(&bytestream.WriteRequest{ResourceName: name, WriteOffset: int64(offset), Data: chunk}); err != nil {
				break
			}
			offset += len(chunk)
		}
		_ = stream.Send(&bytestream.WriteRequest{ResourceName: name, WriteOffset: int64(offset), FinishWrite: true})
		resp, err := stream.CloseAndRecv()
		if err == nil {
			require.Equal(t, d.SizeBytes, resp.CommittedSize)
		}
		return err
	}

	empty, err := bytestream.NewByteStreamClient(n.conn).Write(s.context())
	require.NoError(t, err)
	_, err = empty.CloseAndRecv()
	requireCode(t, codes.InvalidArgument, err)

	requireCode(t, codes.InvalidArgument, send(d, bytes.Repeat([]byte("9876543210"), 300_000)))
	_, err = readBlob(n, s, d)
	requireCode(t, codes.NotFound, err)

	require.NoError(t, send(d, content))
	got, err := readBlob(n, s, d)
	require.NoError(t, err)
	require.True(t, bytes.Equal(content, got))
	require.NoError(t, send(d, content))
	require.Empty(t, n.store.remote.blobs)
}

func TestBatchUpdateBlobs_WrongHash(t *testing.T) {
	n := newNode(t, newFakeRemote())
	s := &step{id: "step"}
	resp, err := re.NewContentAddressableStorageClient(n.conn).BatchUpdateBlobs(s.context(), &re.BatchUpdateBlobsRequest{
		Requests: []*re.BatchUpdateBlobsRequest_Request{{Digest: digestOf([]byte("right")), Data: []byte("wrong")}},
	})
	require.NoError(t, err)
	require.Equal(t, int32(codes.InvalidArgument), resp.Responses[0].Status.GetCode())
	_, err = readBlob(n, s, digestOf([]byte("right")))
	requireCode(t, codes.NotFound, err)
}
