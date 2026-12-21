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

package grpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

func TestPermissionDeniedInEveryCall(t *testing.T) {
	denied := &remote.ErrPermissionDenied{Action: "test"}
	client, stop := grpcPipe(t, &ServerImpl{
		HeadersImpl:      func(context.Context, []remote.Hash) ([]entities.ObjectHeader, error) { return nil, denied },
		SHA256Impl:       func(context.Context, []remote.Hash) ([]entities.SHA256, error) { return nil, denied },
		GetObjectImpl:    func(context.Context, remote.Hash) (remote.ContentReadCloser, error) { return nil, denied },
		PutObjectImpl:    func(context.Context, remote.Hash, remote.ContentReadCloser) error { return denied },
		MapResultsImpl:   func(context.Context, remote.Hash) ([]remote.Hash, error) { return nil, denied },
		AddMapResultImpl: func(context.Context, remote.Hash, remote.Hash) error { return denied },
		GetRefsImpl:      func(context.Context, string, string, []string) ([]remote.Hash, error) { return nil, denied },
		SearchRefsImpl: func(context.Context, string, string, string, int) ([]remote.ProjectRefHash, error) {
			return nil, denied
		},
		PutRefsImpl: func(context.Context, string, string, []remote.RefHash) error { return denied },
		VersionImpl: func(context.Context) (string, error) { return "", denied },
	})
	defer stop()

	ctx := context.Background()
	key := entities.EmptyFileHash
	for name, call := range map[string]func() error{
		"Headers":      func() error { _, err := client.Headers(ctx, []remote.Hash{key}); return err },
		"SHA256":       func() error { _, err := client.SHA256(ctx, []remote.Hash{key}); return err },
		"GetObject":    func() error { _, err := client.GetObject(ctx, key); return err },
		"PutObject":    func() error { return client.PutObject(ctx, key, remote.NewBlobReaderFromBytes([]byte("x"))) },
		"MapResults":   func() error { _, err := client.MapResults(ctx, key); return err },
		"AddMapResult": func() error { return client.AddMapResult(ctx, key, key) },
		"GetRefs":      func() error { _, err := client.GetRefs(ctx, "s", "p", []string{"HEAD"}); return err },
		"SearchRefs":   func() error { _, err := client.SearchRefs(ctx, "s", "p", "refs/", 0); return err },
		"PutRefs":      func() error { return client.PutRefs(ctx, "s", "p", []remote.RefHash{{Ref: "HEAD", Hash: key}}) },
		"Version":      func() error { _, err := client.Version(ctx); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := call()
			require.Equal(t, codes.PermissionDenied, status.Code(err), "error: %v", err)
		})
	}
}

func TestWhoAmI(t *testing.T) {
	require := require.New(t)
	s := NewPBServer(&ServerImpl{})
	reply, err := s.WhoAmI(context.Background(), &pb.WhoAmIRequest{})
	require.NoError(err)
	require.Equal("unknown", reply.Email)
	require.False(reply.EmailVerified)

	ctx := remote.NewContextWithUser(context.Background(), remote.User{Email: "kim@example.com", Subject: "1234"})
	reply, err = s.WhoAmI(ctx, &pb.WhoAmIRequest{})
	require.NoError(err)
	require.Equal("kim@example.com", reply.Email)
	require.True(reply.EmailVerified)
}
