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

// Package reapi serves the cache part of the Remote Execution API from an ABFS server. Blobs are the
// same objects that ABFS clients read and write. Clients address them by Git SHA-1, the hash that ABFS uses, or by SHA-256
// if the server has an index for it.
package reapi

import (
	"context"
	"errors"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/bazelbuild/remote-apis/build/bazel/semver"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
)

const (
	// An upload holds the window and tables of its compressor whatever its size, and for a larger blob a backend can
	// allocate a whole write buffer before it knows how much is coming. So an upload is charged one of two fixed costs
	// and not its size. Uploads wait when they would cost more than maxUploadMemory together. Cuts and the reads that hold
	// a whole blob in memory have budgets of their own, so that they never hold up an upload.
	smallUploadSize = 1 << 20
	smallUploadCost = 4 << 20
	largeUploadCost = 16 << 20
	maxUploadMemory = 2 << 30
	maxCutMemory    = 1 << 30
	maxReadMemory   = 1 << 30
)

// MaxRequestSize is the size of the messages that a gRPC server with these services should accept. The result of an
// action lists all its output files in one message, which can be above the 4 MiB that gRPC accepts by default.
const MaxRequestSize = 64 << 20

// Server implements the REAPI services. It keeps no state of its own: every answer comes from the ABFS server, whose
// garbage collector counts on being asked.
type Server struct {
	re.UnimplementedCapabilitiesServer
	re.UnimplementedContentAddressableStorageServer
	re.UnimplementedActionCacheServer
	bytestream.UnimplementedByteStreamServer
	server     remote.RemoteProvider
	index      SHA256Index
	chunks     ChunkIndex
	uploads    *semaphore.Weighted
	cutBudget  *semaphore.Weighted
	readBudget *semaphore.Weighted
	cuts       singleflight.Group
}

// New creates a Server on top of server, which should be the provider that the ABFS service uses, so that the same ACLs
// and logging apply. Roles are checked before a call, with MethodRoles. Both indexes can be nil: without index the server supports only Git SHA-1, and without chunks it
// does not cut large blobs.
func New(server remote.RemoteProvider, index SHA256Index, chunks ChunkIndex) *Server {
	return &Server{
		server:     &closingProvider{remote.NewCompressingProvider(server)},
		index:      index,
		chunks:     chunks,
		uploads:    semaphore.NewWeighted(maxUploadMemory),
		cutBudget:  semaphore.NewWeighted(maxCutMemory),
		readBudget: semaphore.NewWeighted(maxReadMemory),
	}
}

var (
	_ re.CapabilitiesServer              = (*Server)(nil)
	_ re.ContentAddressableStorageServer = (*Server)(nil)
	_ re.ActionCacheServer               = (*Server)(nil)
	_ bytestream.ByteStreamServer        = (*Server)(nil)
)

// Register registers the REAPI services.
func (s *Server) Register(g *grpc.Server) {
	re.RegisterCapabilitiesServer(g, s)
	re.RegisterContentAddressableStorageServer(g, s)
	re.RegisterActionCacheServer(g, s)
	bytestream.RegisterByteStreamServer(g, s)
}

// GetCapabilities implements CapabilitiesServer.
func (s *Server) GetCapabilities(ctx context.Context, req *re.GetCapabilitiesRequest) (*re.ServerCapabilities, error) {
	caps := &re.ServerCapabilities{
		CacheCapabilities: &re.CacheCapabilities{
			DigestFunctions:               s.digestFunctions(),
			ActionCacheUpdateCapabilities: &re.ActionCacheUpdateCapabilities{UpdateEnabled: mayStoreResults(ctx)},
			MaxBatchTotalSizeBytes:        maxBatchSize,
			SymlinkAbsolutePathStrategy:   re.SymlinkAbsolutePathStrategy_ALLOWED,
		},
		LowApiVersion:  &semver.SemVer{Major: 2, Minor: 0},
		HighApiVersion: &semver.SemVer{Major: 2, Minor: 11},
	}
	if s.chunks != nil {
		caps.CacheCapabilities.SplitBlobSupport = true
		caps.CacheCapabilities.SpliceBlobSupport = true
		// Without a horizon, every cut is at a multiple of the minimum size.
		caps.CacheCapabilities.RepMaxCdcParams = &re.RepMaxCdcParams{MinChunkSizeBytes: minChunkSize}
		// The first version with GetChunkMapping and RegisterChunkMapping.
		caps.HighApiVersion.Minor = 13
	}
	return caps, nil
}

// closingProvider closes the reader of the store with the decoded one, which a CompressingProvider leaves open.
type closingProvider struct {
	*remote.CompressingProvider
}

// GetObject implements remote.RemoteProvider.
func (p *closingProvider) GetObject(ctx context.Context, key entities.Hash) (remote.ContentReadCloser, error) {
	stored, err := p.RemoteProvider.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	decoded, err := remote.DecodeToRaw(stored)
	if err != nil {
		_ = stored.Close()
		return nil, err
	}
	if decoded == stored {
		return stored, nil
	}
	return remote.NewContentReaderWithCustomClose(decoded, func() error {
		return errors.Join(decoded.Close(), stored.Close())
	}), nil
}

// toStatus maps the errors of the ABFS server as the ABFS service does.
func toStatus(err error) error {
	if entities.IsNotExist(err) {
		return status.Error(codes.NotFound, "not found on the server")
	}
	return abfsgrpc.WrapErrorInStatus(err)
}
