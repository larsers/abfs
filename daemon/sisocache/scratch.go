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
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
)

// maxScratchSize limits the uploads of one client process. A full Android build without hits is estimated to send about
// 15 GB, so this leaves room for four times as much.
const maxScratchSize = 64 << 30

// errScratchFull costs the result that needs the upload, but not the step.
var errScratchFull = fmt.Errorf("the client uploaded more than %d bytes", int64(maxScratchSize))

// scratch holds the uploads of a client process. Siso uploads each message once and counts on it for the whole build, but
// most of them never get into a stored result. The file has no name, so nothing is left of it after a crash.
type scratch struct {
	dir string

	mu     sync.Mutex
	file   *os.File
	end    int64
	blobs  map[entities.SHA256]scratchBlob
	closed bool
}

type scratchBlob struct {
	offset int64
	size   int64
}

// reserve returns the file and the place in it for a blob. Blobs are written at the same time.
func (s *scratch) reserve(size int64) (*os.File, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, 0, os.ErrClosed
	}
	if size > maxScratchSize-s.end {
		return nil, 0, errScratchFull
	}
	if s.file == nil {
		file, err := os.CreateTemp(s.dir, "reapi-uploads-*")
		if err != nil {
			return nil, 0, err
		}
		if err := os.Remove(file.Name()); err != nil {
			_ = file.Close()
			return nil, 0, err
		}
		s.file = file
		s.blobs = make(map[entities.SHA256]scratchBlob)
	}
	offset := s.end
	s.end += size
	return s.file, offset, nil
}

// put adds a blob. The reader must return an error in place of io.EOF if the content is not that of d.
func (s *scratch) put(d reapi.SHA256Digest, content io.Reader) error {
	if _, ok := s.open(d); ok {
		return nil
	}
	file, offset, err := s.reserve(d.Size)
	if err != nil {
		return fmt.Errorf("failed to make room for upload %s: %w", d.Hash, err)
	}
	n, err := io.Copy(io.NewOffsetWriter(file, offset), content)
	if err != nil {
		return fmt.Errorf("failed to write upload %s: %w", d.Hash, err)
	}
	if n != d.Size {
		return fmt.Errorf("upload %s has %d bytes, expected %d", d.Hash, n, d.Size)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	s.blobs[d.Hash] = scratchBlob{offset: offset, size: d.Size}
	return nil
}

func (s *scratch) open(d reapi.SHA256Digest) (io.Reader, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	blob, ok := s.blobs[d.Hash]
	if !ok || blob.size != d.Size {
		return nil, false
	}
	return io.NewSectionReader(s.file, blob.offset, blob.size), true
}

func (s *scratch) size() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0
	}
	return s.end
}

// close deletes the file. Reads and writes in progress fail.
func (s *scratch) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.blobs = nil
	if s.file != nil {
		_ = s.file.Close()
	}
}
