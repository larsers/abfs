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

// Package sisocache lets Siso use ABFS as its cache through a mount. It serves the cache part of the Remote Execution API on
// a Unix socket in the mount. Siso finds the results of a step by a lookup key, and the mount checks what Siso does not
// know: the environment, listed directories, reads of attributes and reads of files that the step changed later.
package sisocache

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/bazelbuild/remote-apis/build/bazel/semver"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
)

const (
	// maxBatchSize leaves room for the rest of the message in the 4 MiB that gRPC clients accept.
	maxBatchSize   = 4_000_000
	maxRequestSize = 8 << 20
	stopTimeout    = 5 * time.Second

	requestMetadataKey = "build.bazel.remote.execution.v2.requestmetadata-bin"
)

// Mount is the part of a filesystem.Mount that the server uses.
type Mount interface {
	Matches(ctx context.Context, goCnt int64, path string, patch entities.Patch) error
	HashStats(ctx context.Context, goCnt int64, prefix string, paths []string) (result []entities.HashStat, errs map[string]string)
	TapRecords() *filesystem.TapRecords
	HashPairs() *filesystem.HashPairs
}

// Store is the part of an entities.CASStore that the server uses.
type Store interface {
	entities.BlobStore
	entities.MapStore
	GetObject(ctx context.Context, key entities.Hash) ([]byte, error)
	PutObject(ctx context.Context, key entities.Hash, content []byte) error
	IsObjectRemote(ctx context.Context, key entities.Hash) (bool, error)
}

// Options are the parts of the mount daemon that a Server works with.
type Options struct {
	MountPoint string
	// CacheDir gets the files with uploads.
	CacheDir string
	Mount    Mount
	Store    Store
	// Debug logs why a lookup did not return a stored result.
	Debug bool
}

// Server implements the REAPI services.
type Server struct {
	re.UnimplementedCapabilitiesServer
	re.UnimplementedContentAddressableStorageServer
	re.UnimplementedActionCacheServer
	bytestream.UnimplementedByteStreamServer
	mnt      Mount
	store    Store
	pairs    *filesystem.HashPairs
	sessions *sessions
	metrics  *serverMetrics
	debug    bool
	grpc     *grpc.Server
}

var (
	_ re.CapabilitiesServer              = (*Server)(nil)
	_ re.ContentAddressableStorageServer = (*Server)(nil)
	_ re.ActionCacheServer               = (*Server)(nil)
	_ bytestream.ByteStreamServer        = (*Server)(nil)
)

// New creates a Server. The mount must keep tap records and hash pairs.
func New(opts Options) (*Server, error) {
	switch {
	case opts.MountPoint == "":
		return nil, errors.New("the mount point is required")
	case opts.CacheDir == "":
		return nil, errors.New("the cache directory is required")
	case opts.Mount == nil || opts.Store == nil:
		return nil, errors.New("the mount and the store are required")
	case opts.Mount.TapRecords() == nil || opts.Mount.HashPairs() == nil:
		return nil, errors.New("the mount does not keep tap records and hash pairs")
	}
	sessions := newSessions(opts.MountPoint, opts.CacheDir, opts.Mount.TapRecords())
	opts.Mount.TapRecords().SetClients(sessions.hasClient)
	metrics, err := newServerMetrics(sessions, opts.Mount.TapRecords())
	if err != nil {
		return nil, fmt.Errorf("failed to create metrics: %w", err)
	}
	s := &Server{
		mnt:      opts.Mount,
		store:    opts.Store,
		pairs:    opts.Mount.HashPairs(),
		sessions: sessions,
		metrics:  metrics,
		debug:    opts.Debug,
	}
	s.grpc = grpc.NewServer(grpc.Creds(&peerCredentials{sessions: s.sessions}), grpc.MaxRecvMsgSize(maxRequestSize))
	re.RegisterCapabilitiesServer(s.grpc, s)
	re.RegisterContentAddressableStorageServer(s.grpc, s)
	s.grpc.RegisterService(actionCacheService(), s)
	bytestream.RegisterByteStreamServer(s.grpc, s)
	return s, nil
}

// Serve answers the clients of l until Stop.
func (s *Server) Serve(l net.Listener) error {
	return s.grpc.Serve(l)
}

// Stop closes the listener, lets running calls end for a short time and frees everything that clients left.
func (s *Server) Stop() {
	stopped := make(chan struct{})
	go func() {
		s.grpc.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(stopTimeout):
		s.grpc.Stop()
	}
	s.mnt.TapRecords().SetClients(nil)
	s.sessions.close()
	_ = s.metrics.observed.Unregister()
}

// actionCacheService returns the standard service with the two calls that Siso adds to it.
func actionCacheService() *grpc.ServiceDesc {
	desc := re.ActionCache_ServiceDesc
	desc.Methods = append([]grpc.MethodDesc{
		unaryMethod("ListActions", (*Server).ListActions),
		unaryMethod("AddActionLookup", (*Server).AddActionLookup),
	}, desc.Methods...)
	return &desc
}

func unaryMethod[Req, Resp any](name string, call func(*Server, context.Context, *Req) (*Resp, error)) grpc.MethodDesc {
	return grpc.MethodDesc{
		MethodName: name,
		// The server has no interceptors.
		Handler: func(srv any, ctx context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			req := new(Req)
			if err := decode(req); err != nil {
				return nil, err
			}
			return call(srv.(*Server), ctx, req)
		},
	}
}

// GetCapabilities implements CapabilitiesServer.
func (s *Server) GetCapabilities(ctx context.Context, req *re.GetCapabilitiesRequest) (*re.ServerCapabilities, error) {
	// With a later version, the commands of Siso do not tell output files from directories. Another version also changes
	// all lookup keys.
	version := &semver.SemVer{Major: 2, Minor: 0}
	return &re.ServerCapabilities{
		CacheCapabilities: &re.CacheCapabilities{
			DigestFunctions:               []re.DigestFunction_Value{re.DigestFunction_SHA256},
			ActionCacheUpdateCapabilities: &re.ActionCacheUpdateCapabilities{UpdateEnabled: true},
			MaxBatchTotalSizeBytes:        maxBatchSize,
			SymlinkAbsolutePathStrategy:   re.SymlinkAbsolutePathStrategy_ALLOWED,
		},
		LowApiVersion:  version,
		HighApiVersion: version,
	}, nil
}

// sessionOf returns the session of the client that made the call.
func sessionOf(ctx context.Context) (*session, error) {
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(*peerInfo); ok {
			return info.session, nil
		}
	}
	return nil, status.Error(codes.Internal, "the call has no session")
}

// requestMetadataOf returns what the client says about the step that the call is for.
func requestMetadataOf(ctx context.Context) *re.RequestMetadata {
	md := &re.RequestMetadata{}
	for _, v := range metadata.ValueFromIncomingContext(ctx, requestMetadataKey) {
		if err := proto.Unmarshal([]byte(v), md); err != nil {
			return &re.RequestMetadata{}
		}
	}
	return md
}

// toStatus maps an error to the status for the client. After RESOURCE_EXHAUSTED, INTERNAL, UNAVAILABLE, ABORTED and
// UNKNOWN, Siso repeats the call with growing pauses while the step waits, so these codes are only for a store or a mount
// that can answer later. After any other code it goes on without the cache, except that UNIMPLEMENTED and
// PERMISSION_DENIED from ListActions fail the step.
func toStatus(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, errNoEnvironment):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, errInvalidMessage):
		return status.Error(codes.InvalidArgument, err.Error())
	case entities.IsNotExist(err):
		return status.Error(codes.NotFound, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}
