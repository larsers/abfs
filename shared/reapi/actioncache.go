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
	"log"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

// maxTreeSize limits the messages that describe an output directory, which the server reads into memory.
const maxTreeSize = 64 << 20

func actionKey(instance string, function re.DigestFunction_Value, action *re.Digest) (*binding.REAPIActionKey, error) {
	if err := checkDigestFunction(function); err != nil {
		return nil, err
	}
	d, err := parseDigest(action)
	if err != nil {
		return nil, err
	}
	key := &binding.REAPIActionKey{
		InstanceName:   instance,
		DigestFunction: function.String(),
		ActionHash:     d.hash.String(),
		ActionSize:     d.size,
	}
	if err := key.Encode(); err != nil {
		return nil, fmt.Errorf("failed to encode the key of action %s: %w", d.hash, err)
	}
	return key, nil
}

// newestResult returns the result of key that the server received last, as stored and parsed, or nil. The order of map
// results differs between servers, so it can not tell. Of results received at the same time, the highest hash wins, so
// that all servers return the same one.
func (s *Server) newestResult(ctx context.Context, key entities.Hash) (*binding.REAPIActionResult, *re.ActionResult, error) {
	hashes, err := s.server.MapResults(ctx, key)
	if err != nil {
		if entities.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var newest *binding.REAPIActionResult
	var newestParsed *re.ActionResult
	for _, hash := range hashes {
		content, err := remote.FetchBlob(ctx, s.server, hash)
		if err != nil {
			if entities.IsNotExist(err) {
				continue
			}
			return nil, nil, fmt.Errorf("failed to fetch action result %s: %w", hash, err)
		}
		// A result that cannot be read must not hide the others or block an update that replaces it.
		stored, parsed, err := decodeResult(hash, content)
		if err != nil {
			log.Printf("Skipping action result %s: %v", hash, err)
			continue
		}
		if newest == nil || stored.Received.After(newest.Received) ||
			stored.Received.Equal(newest.Received) && bytes.Compare(stored.Hash[:], newest.Hash[:]) > 0 {
			newest, newestParsed = stored, parsed
		}
	}
	return newest, newestParsed, nil
}

func decodeResult(hash entities.Hash, content []byte) (*binding.REAPIActionResult, *re.ActionResult, error) {
	stored := &binding.REAPIActionResult{}
	if err := stored.Decode(hash, content); err != nil {
		return nil, nil, fmt.Errorf("failed to decode: %w", err)
	}
	parsed := &re.ActionResult{}
	if err := proto.Unmarshal(stored.Result, parsed); err != nil {
		return nil, nil, fmt.Errorf("failed to parse the message: %w", err)
	}
	return stored, parsed, nil
}

// GetActionResult implements ActionCacheServer.
func (s *Server) GetActionResult(ctx context.Context, req *re.GetActionResultRequest) (*re.ActionResult, error) {
	key, err := actionKey(req.InstanceName, req.DigestFunction, req.ActionDigest)
	if err != nil {
		return nil, err
	}
	// Only the result that is returned counts as used, so that the ones it replaced can expire.
	mapCtx, use := remote.WithMapUse(ctx)
	stored, result, err := s.newestResult(mapCtx, key.Hash)
	if err != nil {
		return nil, toStatus(err)
	}
	if result == nil {
		return nil, status.Errorf(codes.NotFound, "no result for action %s", key.ActionHash)
	}
	use.Record(stored.Hash)
	return result, nil
}

// UpdateActionResult implements ActionCacheServer.
func (s *Server) UpdateActionResult(ctx context.Context, req *re.UpdateActionResultRequest) (*re.ActionResult, error) {
	key, err := actionKey(req.InstanceName, req.DigestFunction, req.ActionDigest)
	if err != nil {
		return nil, err
	}
	if req.ActionResult == nil {
		return nil, status.Error(codes.InvalidArgument, "missing action result")
	}
	if req.ActionResult.ExitCode != 0 {
		return nil, status.Errorf(codes.InvalidArgument, "action %s failed with exit code %d, only successful results are stored", key.ActionHash, req.ActionResult.ExitCode)
	}
	blobs, err := s.resultBlobs(ctx, req.ActionResult)
	if err != nil {
		return nil, toStatus(err)
	}
	content, err := proto.MarshalOptions{Deterministic: true}.Marshal(req.ActionResult)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize the result of action %s: %w", key.ActionHash, err)
	}
	if err := s.storeResult(ctx, key, req.ActionResult, content, blobs); err != nil {
		return nil, toStatus(err)
	}
	return req.ActionResult, nil
}

func (s *Server) storeResult(ctx context.Context, key *binding.REAPIActionKey, update *re.ActionResult, content []byte, blobs []entities.Hash) error {
	mapCtx, use := remote.WithMapUse(ctx)
	newest, newestParsed, err := s.newestResult(mapCtx, key.Hash)
	if err != nil {
		return err
	}
	received := time.Now().UTC()
	if newest != nil {
		if equalResults(newestParsed, update) {
			use.Record(newest.Hash)
			return nil
		}
		// The clock of the server that stored it can be ahead.
		if !received.After(newest.Received) {
			received = newest.Received.Add(1)
		}
	}
	result := &binding.REAPIActionResult{ActionKey: key.Hash, Received: received, Result: content, Blobs: blobs}
	if err := result.Encode(); err != nil {
		return fmt.Errorf("failed to encode the result of action %s: %w", key.ActionHash, err)
	}
	if err := s.server.PutObject(ctx, key.Hash, remote.NewReaderFromBytes(key.Encoded)); err != nil {
		return fmt.Errorf("failed to store the key of action %s: %w", key.ActionHash, err)
	}
	if err := s.server.PutObject(ctx, result.Hash, remote.NewReaderFromBytes(result.Encoded)); err != nil {
		return fmt.Errorf("failed to store the result of action %s: %w", key.ActionHash, err)
	}
	return s.server.AddMapResult(ctx, key.Hash, result.Hash)
}

// equalResults ignores the execution metadata. Its timestamps differ each time an action runs, also when the outputs do
// not.
func equalResults(a, b *re.ActionResult) bool {
	a, b = proto.CloneOf(a), proto.CloneOf(b)
	a.ExecutionMetadata, b.ExecutionMetadata = nil, nil
	return proto.Equal(a, b)
}

// resultBlobs returns all blobs that result needs and fails if the server does not have one of them.
func (s *Server) resultBlobs(ctx context.Context, result *re.ActionResult) ([]entities.Hash, error) {
	var digests []blobDigest
	seen := make(map[entities.Hash]bool)
	add := func(what string, d *re.Digest) error {
		blob, err := parseDigest(d)
		if err != nil {
			return fmt.Errorf("invalid digest of %s: %w", what, err)
		}
		if !blob.isEmpty() && !seen[blob.hash] {
			seen[blob.hash] = true
			digests = append(digests, blob)
		}
		return nil
	}
	for _, f := range result.OutputFiles {
		if err := add(f.Path, f.Digest); err != nil {
			return nil, err
		}
	}
	for _, dir := range result.OutputDirectories {
		if dir.RootDirectoryDigest != nil {
			return nil, status.Errorf(codes.InvalidArgument, "root_directory_digest of %s is not supported, use tree_digest", dir.Path)
		}
		if err := add(dir.Path, dir.TreeDigest); err != nil {
			return nil, err
		}
		tree, err := s.fetchTree(ctx, dir)
		if err != nil {
			return nil, err
		}
		for _, d := range append([]*re.Directory{tree.Root}, tree.Children...) {
			for _, f := range d.GetFiles() {
				if err := add(dir.Path+"/.../"+f.Name, f.Digest); err != nil {
					return nil, err
				}
			}
		}
	}
	for what, d := range map[string]*re.Digest{"stdout": result.StdoutDigest, "stderr": result.StderrDigest} {
		if d == nil {
			continue
		}
		if err := add(what, d); err != nil {
			return nil, err
		}
	}

	missing, err := s.missingBlobs(ctx, digests)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "%d blobs of the action result are missing, the first is %s", len(missing), digests[missing[0]].hash)
	}
	blobs := make([]entities.Hash, len(digests))
	for i, d := range digests {
		blobs[i] = d.hash
	}
	return blobs, nil
}

func (s *Server) fetchTree(ctx context.Context, dir *re.OutputDirectory) (_ *re.Tree, retErr error) {
	tree := &re.Tree{}
	d, err := parseDigest(dir.TreeDigest)
	if err != nil {
		return nil, err
	}
	if d.isEmpty() {
		return tree, nil
	}
	if d.size > maxTreeSize {
		return nil, status.Errorf(codes.InvalidArgument, "tree of %s has %d bytes, the limit is %d", dir.Path, d.size, maxTreeSize)
	}
	reader, err := s.openBlob(ctx, d)
	if entities.IsNotExist(err) {
		return nil, status.Errorf(codes.FailedPrecondition, "tree %s of %s is missing", d.hash, dir.Path)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the tree of %s: %w", dir.Path, err)
	}
	defer entities.CloseErrCheck(reader, &retErr)
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read the tree of %s: %w", dir.Path, err)
	}
	if err := proto.Unmarshal(content, tree); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to parse the tree of %s: %v", dir.Path, err)
	}
	return tree, nil
}
