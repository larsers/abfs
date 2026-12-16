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
	"fmt"
	"io"
	"os"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

// IndexedBlob is the name and size of a blob in ABFS.
type IndexedBlob struct {
	Hash entities.Hash
	Size int64
}

// SHA256Index finds blobs by the SHA-256 hash of their content. An entry does not mean that the blob still exists.
type SHA256Index interface {
	// LookupSHA256 returns one blob per hash, in the same order. The blob of an unknown hash is zero.
	LookupSHA256(ctx context.Context, hashes []entities.SHA256) ([]IndexedBlob, error)
	// StoreSHA256 adds an entry. The caller must have computed both hashes from the same content.
	StoreSHA256(ctx context.Context, hash entities.SHA256, blob IndexedBlob) error
}

// resolve returns the names of the blobs in ABFS, in the order of digests. The name of a blob that is not in the index
// with that size is zero.
func (s *Server) resolve(ctx context.Context, digests []blobDigest) ([]entities.Hash, error) {
	names := make([]entities.Hash, len(digests))
	var hashes []entities.SHA256
	var indexes []int
	for i, d := range digests {
		switch {
		case d.isEmpty():
			names[i] = entities.EmptyFileHash
		case d.isSHA256():
			hashes = append(hashes, entities.NewSHA256(d.hash))
			indexes = append(indexes, i)
		default:
			names[i] = entities.NewHash(d.hash)
		}
	}
	if len(hashes) == 0 {
		return names, nil
	}
	blobs, err := s.index.LookupSHA256(ctx, hashes)
	if err != nil {
		return nil, fmt.Errorf("failed to look up %d SHA-256 hashes: %w", len(hashes), err)
	}
	if len(blobs) != len(hashes) {
		return nil, fmt.Errorf("expected %d index entries, got %d", len(hashes), len(blobs))
	}
	for i, blob := range blobs {
		if blob.Size == digests[indexes[i]].size {
			names[indexes[i]] = blob.Hash
		}
	}
	return names, nil
}

// putSHA256Blob stores an upload that the client named by SHA-256. PutObject needs the Git hash first, so the content
// waits in memory or in a temporary file until the upload is complete.
func (s *Server) putSHA256Blob(ctx context.Context, d blobDigest, upload io.Reader) error {
	hasher := newGitBlobHasher(d.size)
	var content io.Reader
	if d.size <= smallUploadSize {
		buf := bytes.NewBuffer(make([]byte, 0, d.size))
		if _, err := io.Copy(io.MultiWriter(buf, hasher), upload); err != nil {
			return err
		}
		content = buf
	} else {
		file, err := createUnlinkedTemp()
		if err != nil {
			return uploadFileError(d, err)
		}
		defer func() { _ = file.Close() }()
		if _, err := io.Copy(io.MultiWriter(file, hasher), upload); err != nil {
			return uploadFileError(d, err)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return uploadFileError(d, err)
		}
		content = file
	}

	blob := IndexedBlob{Hash: entities.Hash(hasher.Sum(nil)), Size: d.size}
	if err := s.server.PutObject(ctx, blob.Hash, remote.NewBlobReader(io.NopCloser(content), d.size)); err != nil {
		return err
	}
	if err := s.index.StoreSHA256(ctx, entities.NewSHA256(d.hash), blob); err != nil {
		return fmt.Errorf("failed to store the SHA-256 hash of %s: %w", blob.Hash, err)
	}
	return nil
}

// createUnlinkedTemp returns a temporary file without a name, so that nothing is left behind even if the server is killed.
func createUnlinkedTemp() (*os.File, error) {
	file, err := os.CreateTemp("", "abfs-reapi-upload-")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// uploadFileError drops the error chain, because a missing temporary directory must not look like a missing blob.
func uploadFileError(d blobDigest, err error) error {
	return status.Errorf(codes.Internal, "failed to keep the upload of %s in a temporary file: %v", d.hash, err)
}
