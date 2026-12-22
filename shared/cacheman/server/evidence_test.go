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

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// evidenceClient calls onPut before every upload.
type evidenceClient struct {
	ABFSClient
	onPut func(key entities.Hash) error
}

func (m *evidenceClient) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	if m.onPut != nil {
		if err := m.onPut(key); err != nil {
			_ = reader.Close()
			return err
		}
	}
	return m.ABFSClient.PutObject(ctx, key, reader)
}

func newEvidenceCacheman(t *testing.T) (*CacheMan, *evidenceClient) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}, instance.DefaultFlavor)
	t.Cleanup(func() { require.NoError(t, inst.Close()) })

	c, err := New(inst, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Stop()) })

	client := &evidenceClient{ABFSClient: inmemory.New()}
	c.config.LocalOnly = false
	c.abfsClient = client
	c.setupDAGSync(context.Background(), c.config, true)
	return c, client
}

func putEvidenceBlob(t *testing.T, c *CacheMan, content []byte) entities.Hash {
	hash := objects.HashBlobBytes(content)
	require.NoError(t, c.store.WriteBlob(t.Context(), hash, bytes.NewReader(content)))
	return hash
}

func putEvidenceObject(t *testing.T, c *CacheMan, obj objects.Object) entities.Hash {
	require.NoError(t, obj.Encode())
	require.NoError(t, c.store.PutObject(t.Context(), obj.GetHash(), obj.GetEncoded()))
	return obj.GetHash()
}

// putFailedStep stores a step that reads input and writes output, and returns its request and response.
func putFailedStep(t *testing.T, c *CacheMan, target string, input, output entities.Hash) (req, resp entities.Hash) {
	req = putEvidenceObject(t, c, &binding.EvalRequest{
		Targets:    []string{target},
		InputPatch: entities.Patch{{Path: "input", Hash: input}},
	})
	resp = putEvidenceObject(t, c, &binding.EvalResponse{
		EvalRequest: req,
		Stderr:      "error in " + target,
		ExitCode:    1,
		ReadPatch:   entities.Patch{{Path: "input", Hash: input}},
		WritePatch:  entities.Patch{{Path: target, Hash: output}},
	})
	return req, resp
}

func postEvidence(t *testing.T, c *CacheMan, hashes ...entities.Hash) {
	body, err := json.Marshal(protocol.PushBuildEvidenceReq{Objects: hashes})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c.httpHandler().ServeHTTP(w, httptest.NewRequest("POST", "http://localhost/push-build-evidence", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, w.Code)
}

func requireSyncWait(t *testing.T, c *CacheMan) {
	w := httptest.NewRecorder()
	c.httpHandler().ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/sync/wait?timeout=30", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func evidenceOnServer(t *testing.T, client ABFSClient, hashes ...entities.Hash) []bool {
	headers, err := client.Headers(t.Context(), hashes)
	require.NoError(t, err)
	found := make([]bool, len(hashes))
	for i, h := range headers {
		found[i] = !h.IsEmpty()
	}
	return found
}

func TestPushBuildEvidence(t *testing.T) {
	lost := entities.NewHash("00000000000000000000000000000000000000ff")
	tests := []struct {
		name string
		// output returns the output of the step that is left out.
		output func(t *testing.T, c *CacheMan) entities.Hash
	}{
		{name: "lost output", output: func(t *testing.T, c *CacheMan) entities.Hash {
			return lost
		}},
		{name: "lost file in an output directory", output: func(t *testing.T, c *CacheMan) entities.Hash {
			return putEvidenceObject(t, c, gitobjects.NewTree(&object.Tree{Entries: []object.TreeEntry{
				{Name: "file", Mode: filemode.Regular, Hash: plumbing.Hash(lost)},
			}}))
		}},
		{name: "above the limit", output: func(t *testing.T, c *CacheMan) entities.Hash {
			return putEvidenceBlob(t, c, make([]byte, maxEvidenceSize))
		}},
		{name: "above the offline threshold", output: func(t *testing.T, c *CacheMan) entities.Hash {
			c.config.OfflineThreshold = 10_000
			return putEvidenceBlob(t, c, make([]byte, 10_001))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, client := newEvidenceCacheman(t)
			input := putEvidenceBlob(t, c, []byte("input"))
			ninjaLog := putEvidenceBlob(t, c, []byte("# ninjago log v1"))
			file := putEvidenceBlob(t, c, []byte("file"))
			dir := putEvidenceObject(t, c, gitobjects.NewTree(&object.Tree{Entries: []object.TreeEntry{
				{Name: "file", Mode: filemode.Regular, Hash: plumbing.Hash(file)},
				{Name: "input", Mode: filemode.Regular, Hash: plumbing.Hash(input)},
			}}))
			output := tt.output(t, c)
			badReq, badResp := putFailedStep(t, c, "bad", input, output)
			goodReq, goodResp := putFailedStep(t, c, "good", input, dir)

			postEvidence(t, c, badResp, ninjaLog, goodResp)
			requireSyncWait(t, c)

			require.Equal(t, []bool{true, true, true, true, true, true}, evidenceOnServer(t, client, ninjaLog, goodReq, goodResp, input, dir, file))
			require.Equal(t, []bool{false, false, false}, evidenceOnServer(t, client, badReq, badResp, output))
		})
	}
}

func TestPushBuildEvidence_LostDuringUpload(t *testing.T) {
	c, client := newEvidenceCacheman(t)
	input := putEvidenceBlob(t, c, []byte("input"))
	output := putEvidenceBlob(t, c, []byte("output"))
	req, resp := putFailedStep(t, c, "a.o", input, output)
	ninjaLog := putEvidenceBlob(t, c, []byte("# ninjago log v1"))
	client.onPut = func(key entities.Hash) error {
		if key == input {
			return c.store.RemoveObject(context.Background(), req)
		}
		return nil
	}

	postEvidence(t, c, resp, ninjaLog)
	requireSyncWait(t, c)
	require.Equal(t, []bool{false, false, true}, evidenceOnServer(t, client, req, resp, ninjaLog))
}

func TestPushBuildEvidence_ServerError(t *testing.T) {
	c, client := newEvidenceCacheman(t)
	first := putEvidenceBlob(t, c, []byte("first log"))
	second := putEvidenceBlob(t, c, []byte("second log"))
	var calls atomic.Int32
	client.onPut = func(key entities.Hash) error {
		calls.Add(1)
		return status.Error(codes.PermissionDenied, "no write access")
	}

	postEvidence(t, c, first, second)
	requireSyncWait(t, c)
	require.Equal(t, []bool{false, false}, evidenceOnServer(t, client, first, second))
	require.EqualValues(t, 1, calls.Load())
}

// The output of a failed step is only in the local cache, so the idle sweep must wait for its upload.
func TestPushBuildEvidence_NotIdle(t *testing.T) {
	c, client := newEvidenceCacheman(t)
	first := putEvidenceBlob(t, c, []byte("first log"))
	second := putEvidenceBlob(t, c, []byte("second log"))
	uploads, release := make(chan entities.Hash, 2), make(chan struct{})
	client.onPut = func(key entities.Hash) error {
		uploads <- key
		select {
		case <-release:
		case <-t.Context().Done():
		}
		return nil
	}
	require.True(t, c.uploadsIdle())

	postEvidence(t, c, first)
	postEvidence(t, c, second)
	require.Equal(t, first, <-uploads)
	require.False(t, c.uploadsIdle())
	release <- struct{}{}
	require.Equal(t, second, <-uploads)
	require.False(t, c.uploadsIdle())
	release <- struct{}{}
	requireSyncWait(t, c)
	require.True(t, c.uploadsIdle())
}

func TestPushBuildEvidence_NoRemotePush(t *testing.T) {
	tests := []struct {
		name   string
		config func(config *instance.Config)
	}{
		{name: "remote-read-only", config: func(config *instance.Config) { config.RemoteReadOnly = true }},
		{name: "local-only", config: func(config *instance.Config) { config.LocalOnly = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, client := newEvidenceCacheman(t)
			ninjaLog := putEvidenceBlob(t, c, []byte("# ninjago log v1"))
			tt.config(c.config)

			postEvidence(t, c, ninjaLog)
			require.Nil(t, c.evidenceDone)
			require.Equal(t, []bool{false}, evidenceOnServer(t, client, ninjaLog))
		})
	}
}
