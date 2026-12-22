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
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type mockRefusingABFSClient struct {
	ABFSClient
	headersErr error
	putErr     error
	// putFails is the number of PutObject calls that fail with putErr.
	putFails atomic.Int32
}

func (m *mockRefusingABFSClient) Headers(ctx context.Context, keys []entities.Hash) ([]entities.ObjectHeader, error) {
	if m.headersErr != nil {
		return nil, m.headersErr
	}
	return m.ABFSClient.Headers(ctx, keys)
}

func (m *mockRefusingABFSClient) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	if m.putFails.Add(-1) >= 0 {
		_ = reader.Close()
		return m.putErr
	}
	return m.ABFSClient.PutObject(ctx, key, reader)
}

func TestHandleWaitFor(t *testing.T) {
	refused := abfsgrpc.WrapErrorInStatus(&remote.ErrPermissionDenied{Action: "writing objects"})
	tests := []struct {
		name       string
		headersErr error
		putErr     error
		putFails   int32
		wantCode   int
		wantBody   string
	}{
		{name: "wait refused", headersErr: refused, wantCode: http.StatusForbidden, wantBody: "writing objects"},
		{name: "object refused", putErr: refused, putFails: 1000, wantCode: http.StatusForbidden, wantBody: "writing objects"},
		{name: "object denied by a backend", putErr: status.Error(codes.PermissionDenied, "bucket"), putFails: 2, wantCode: http.StatusOK, wantBody: "true"},
		{name: "object unavailable", putErr: status.Error(codes.Unavailable, "unavailable"), putFails: 2, wantCode: http.StatusOK, wantBody: "true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
			defer func() {
				require.NoError(t, inst.Close())
			}()

			c, err := New(inst, nil)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, c.Stop())
			}()

			client := &mockRefusingABFSClient{ABFSClient: inmemory.New(), headersErr: tt.headersErr, putErr: tt.putErr}
			client.putFails.Store(tt.putFails)
			c.config.LocalOnly = false
			c.abfsClient = client
			c.setupDAGSync(context.Background(), c.config, true)
			c.getSync().FailCooldown = time.Millisecond

			content := []byte("blob content")
			hash := objects.HashBlobBytes(content)
			require.NoError(t, c.store.WriteBlob(context.Background(), hash, bytes.NewReader(content)))

			body, err := json.Marshal(protocol.WaitForRequest{Objects: []entities.Hash{hash}})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.httpHandler().ServeHTTP(w, httptest.NewRequest("POST", "http://localhost/wait-for", bytes.NewReader(body)))
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("wait-for without a timeout did not return")
			}

			require.Equal(t, tt.wantCode, w.Code)
			require.Contains(t, w.Body.String(), tt.wantBody)
		})
	}
}
