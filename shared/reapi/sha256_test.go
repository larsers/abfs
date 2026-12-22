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

package reapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
)

func TestParseSHA256Digest(t *testing.T) {
	d := sha256Digest([]byte("content"))
	want := SHA256Digest{Hash: entities.NewSHA256(d.Hash), Size: 7}
	for _, tt := range []struct {
		name     string
		function re.DigestFunction_Value
		digest   *re.Digest
		code     codes.Code
	}{
		{"function", re.DigestFunction_SHA256, d, codes.OK},
		{"function left out", re.DigestFunction_UNKNOWN, d, codes.OK},
		{"Git", re.DigestFunction_GITSHA1, gitDigest([]byte("content")), codes.InvalidArgument},
		{"negative size", re.DigestFunction_SHA256, &re.Digest{Hash: d.Hash, SizeBytes: -1}, codes.InvalidArgument},
		{"missing", re.DigestFunction_SHA256, nil, codes.InvalidArgument},
	} {
		got, err := ParseSHA256Digest(tt.function, tt.digest)
		require.Equal(t, tt.code, status.Code(err), "%s: %v", tt.name, err)
		if tt.code == codes.OK {
			require.Equal(t, want, got, tt.name)
			require.False(t, got.IsEmpty())
		}
	}

	empty, err := ParseSHA256Digest(re.DigestFunction_SHA256, sha256Digest(nil))
	require.NoError(t, err)
	require.True(t, empty.IsEmpty())
}

func TestParseSHA256ReadResource(t *testing.T) {
	d := sha256Digest([]byte("content"))
	for _, tt := range []struct {
		name     string
		resource string
		code     codes.Code
	}{
		{"SHA-256", "inst/blobs/" + d.Hash + "/7", codes.OK},
		{"Git", "inst/blobs/gitsha1/" + gitDigest([]byte("content")).Hash + "/7", codes.InvalidArgument},
		{"compressed", "inst/compressed-blobs/zstd/" + d.Hash + "/7", codes.Unimplemented},
	} {
		got, err := ParseSHA256ReadResource(tt.resource)
		require.Equal(t, tt.code, status.Code(err), "%s: %v", tt.name, err)
		if tt.code == codes.OK {
			require.Equal(t, SHA256Digest{Hash: entities.NewSHA256(d.Hash), Size: 7}, got)
		}
	}
}

func TestCheckSHA256Update(t *testing.T) {
	d := sha256Digest([]byte("content"))
	for _, tt := range []struct {
		name   string
		digest *re.Digest
		data   string
		code   codes.Code
	}{
		{"right", d, "content", codes.OK},
		{"wrong size", &re.Digest{Hash: d.Hash, SizeBytes: 8}, "content", codes.InvalidArgument},
		{"other content", d, "CONTENT", codes.InvalidArgument},
	} {
		_, err := CheckSHA256Update(re.DigestFunction_SHA256, &re.BatchUpdateBlobsRequest_Request{Digest: tt.digest, Data: []byte(tt.data)})
		require.Equal(t, tt.code, status.Code(err), "%s: %v", tt.name, err)
	}
}

// readStream is the server side of a ByteStream read.
type readStream struct {
	bytestream.ByteStream_ReadServer
	sent []byte
}

func (s *readStream) Context() context.Context { return context.Background() }

func (s *readStream) Send(resp *bytestream.ReadResponse) error {
	s.sent = append(s.sent, resp.Data...)
	return nil
}

func TestSendSHA256Blob(t *testing.T) {
	content := randomContent(readChunkSize + 10)
	errOpen := errors.New("the store does not answer")
	for _, tt := range []struct {
		name          string
		content       []byte
		offset, limit int64
		openErr       error
		want          []byte
		code          codes.Code
	}{
		{name: "whole", content: content, want: content},
		{name: "part", content: content, offset: 5, limit: readChunkSize + 1, want: content[5 : readChunkSize+6]},
		{name: "limit after the end", content: content, offset: readChunkSize, limit: 100, want: content[readChunkSize:]},
		{name: "empty blob is not opened", openErr: errOpen},
		{name: "offset after the end", content: content, offset: int64(len(content)) + 1, code: codes.OutOfRange},
		{name: "negative limit", content: content, limit: -1, code: codes.InvalidArgument},
		{name: "missing", content: content, openErr: entities.NotExistErrf("no blob"), code: codes.NotFound},
		{name: "failing store", content: content, openErr: errOpen, code: codes.Unknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, err := ParseSHA256Digest(re.DigestFunction_SHA256, sha256Digest(tt.content))
			require.NoError(t, err)
			stream := &readStream{}
			err = SendSHA256Blob(stream, &bytestream.ReadRequest{ReadOffset: tt.offset, ReadLimit: tt.limit}, d, func() (io.ReadCloser, error) {
				if tt.openErr != nil {
					return nil, tt.openErr
				}
				return io.NopCloser(bytes.NewReader(tt.content)), nil
			})
			require.Equal(t, tt.code, status.Code(err), "%v", err)
			require.True(t, bytes.Equal(tt.want, stream.sent))
		})
	}
}
