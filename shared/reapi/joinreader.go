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
	"context"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
)

// joinWindow is how many chunks a joinReader reads at the same time.
const joinWindow = 8

type joinChunk struct {
	data []byte
	err  error
}

// joinReader reads chunks in order and returns io.EOF only if they make up the blob that the client named. The caller
// must call stop.
type joinReader struct {
	ctx    context.Context
	cancel context.CancelFunc
	server *Server
	digest blobDigest
	reads  sync.WaitGroup
	// The compressor can still read in its goroutine when PutObject has returned.
	mu      sync.Mutex
	stopped bool
	hasher  hash.Hash
	// chunks and names are those that no read has started for, and window holds the reads in progress, both in order.
	chunks   []blobDigest
	names    []entities.Hash
	window   []chan joinChunk
	data     []byte
	err      error
	failed   atomic.Pointer[error]
	verified atomic.Bool
}

func newJoinReader(ctx context.Context, s *Server, d blobDigest, chunks []blobDigest, names []entities.Hash) *joinReader {
	ctx, cancel := context.WithCancel(ctx)
	return &joinReader{ctx: ctx, cancel: cancel, server: s, digest: d, hasher: d.newHasher(), chunks: chunks, names: names}
}

// stop ends the reads ahead and waits for them, so that the caller can release their memory. Reads after it start no new
// read of a chunk and fail.
func (r *joinReader) stop() {
	r.cancel()
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.reads.Wait()
}

// failure returns the error that ended the join, or nil. It does not wait for a Read in progress.
func (r *joinReader) failure() error {
	if err := r.failed.Load(); err != nil {
		return *err
	}
	return nil
}

func (r *joinReader) next() ([]byte, error) {
	for len(r.window) < joinWindow && len(r.chunks) > 0 {
		chunk, name := r.chunks[0], r.names[0]
		r.chunks, r.names = r.chunks[1:], r.names[1:]
		done := make(chan joinChunk, 1)
		r.reads.Go(func() {
			data, err := r.server.readBlob(r.ctx, name, chunk)
			done <- joinChunk{data, err}
		})
		r.window = append(r.window, done)
	}
	if len(r.window) == 0 {
		if got := hex.EncodeToString(r.hasher.Sum(nil)); got != r.digest.hash {
			return nil, status.Errorf(codes.InvalidArgument, "the chunks have the hash %s, expected %s", got, r.digest.hash)
		}
		r.verified.Store(true)
		return nil, io.EOF
	}
	chunk := <-r.window[0]
	r.window = r.window[1:]
	r.hasher.Write(chunk.data)
	return chunk.data, chunk.err
}

func (r *joinReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.err == nil && len(r.data) == 0 {
		if r.stopped {
			return 0, status.Errorf(codes.Aborted, "the join of %s has ended", r.digest.hash)
		}
		r.data, r.err = r.next()
		if r.err != nil && !errors.Is(r.err, io.EOF) {
			r.failed.Store(&r.err)
		}
	}
	if r.err != nil {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
