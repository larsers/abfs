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
	"crypto/sha256"
	"errors"
	"io"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
)

// The functions here are for servers that name all blobs by SHA-256. They fail with a gRPC status, except for errors of
// the functions that they are given.

var onlySHA256 = digestFunctions{re.DigestFunction_SHA256}

// SHA256Digest is a checked digest.
type SHA256Digest struct {
	Hash entities.SHA256
	Size int64
}

// IsEmpty reports whether d is the empty blob, which exists in REAPI even if nobody stored it.
func (d SHA256Digest) IsEmpty() bool {
	return d.Size == 0 && d.Hash == sha256.Sum256(nil)
}

func newSHA256Digest(d blobDigest, err error) (SHA256Digest, error) {
	if err != nil {
		return SHA256Digest{}, err
	}
	return SHA256Digest{Hash: entities.NewSHA256(d.hash), Size: d.size}, nil
}

func ParseSHA256Digest(function re.DigestFunction_Value, d *re.Digest) (SHA256Digest, error) {
	return newSHA256Digest(onlySHA256.parseDigest(function, d))
}

// ParseSHA256ReadResource parses the resource name of a ByteStream read.
func ParseSHA256ReadResource(name string) (SHA256Digest, error) {
	return newSHA256Digest(onlySHA256.parseReadResource(name))
}

// CheckSHA256Update returns the digest of an upload if its data is that blob.
func CheckSHA256Update(function re.DigestFunction_Value, r *re.BatchUpdateBlobsRequest_Request) (SHA256Digest, error) {
	return newSHA256Digest(onlySHA256.checkUpdate(function, r))
}

// SendSHA256Blob answers a ByteStream read of d, which is the blob in its resource name. It does not open an empty blob.
func SendSHA256Blob(stream bytestream.ByteStream_ReadServer, req *bytestream.ReadRequest, d SHA256Digest, open func() (io.ReadCloser, error)) error {
	return sendBlob(stream, req, blobDigest{function: re.DigestFunction_SHA256, hash: d.Hash.String(), size: d.Size}, open)
}

// ReceiveSHA256Upload passes the content of a ByteStream upload to store and answers the client. The reader returns an
// error in place of io.EOF if the content is not the blob. An empty blob is not passed on.
func ReceiveSHA256Upload(stream bytestream.ByteStream_WriteServer, store func(d SHA256Digest, content io.Reader) error) error {
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "no write request")
	}
	if err != nil {
		return err
	}
	blob, err := onlySHA256.parseWriteResource(first.ResourceName)
	if err != nil {
		return err
	}
	d := SHA256Digest{Hash: entities.NewSHA256(blob.hash), Size: blob.size}
	return receiveUpload(stream, first, blob, func(content io.Reader) error {
		return store(d, content)
	})
}
