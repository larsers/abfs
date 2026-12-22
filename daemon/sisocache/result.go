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
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/binding"
	pb "github.com/google/abfs/daemon/sisocache/proto"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
)

// pendingResult is a result that waits for its lookup key.
type pendingResult struct {
	instance string
	action   reapi.SHA256Digest
	result   *re.ActionResult
	tap      *filesystem.TapRecord
}

func (p *pendingResult) cost() int64 {
	return int64(1 + len(p.tap.Reads) + len(p.tap.Writes))
}

// UpdateActionResult implements ActionCacheServer.
func (s *Server) UpdateActionResult(ctx context.Context, req *re.UpdateActionResultRequest) (*re.ActionResult, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	action, err := reapi.ParseSHA256Digest(req.DigestFunction, req.ActionDigest)
	if err != nil {
		return nil, err
	}
	if req.ActionResult == nil {
		return nil, status.Error(codes.InvalidArgument, "missing action result")
	}
	if req.ActionResult.ExitCode != 0 {
		return nil, status.Errorf(codes.InvalidArgument, "action %s failed with exit code %d, only successful results are stored", action.Hash, req.ActionResult.ExitCode)
	}
	md := requestMetadataOf(ctx)
	tap, err := s.takeTapRecord(sess, md.ActionId)
	if err != nil {
		return nil, s.finish(ctx, sess, md, err)
	}
	pending := &pendingResult{instance: req.InstanceName, action: action, result: req.ActionResult, tap: tap}
	sess.pending.Add(md.ActionId, pending, pending.cost())
	return req.ActionResult, nil
}

func (s *Server) takeTapRecord(sess *session, step string) (*filesystem.TapRecord, error) {
	if sess.env.IsZero() {
		return nil, &ErrRefused{reason: refusedNoEnvironment, err: errNoEnvironment}
	}
	tap, ok := s.mnt.TapRecords().Take(step)
	if !ok {
		// A client that missed the answer sends the result again.
		pending, ok := sess.pending.Get(step)
		if !ok {
			return nil, refuse(refusedNoTapRecord, "it is not known what the step read")
		}
		return pending.tap, nil
	}
	if tap.Refused != "" {
		return nil, refuse(refusedTap, "%s", tap.Refused)
	}
	return tap, nil
}

// AddActionLookup stores the last result of a step under a lookup key.
func (s *Server) AddActionLookup(ctx context.Context, req *pb.AddActionLookupRequest) (*pb.AddActionLookupResponse, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	action, err := reapi.ParseSHA256Digest(req.DigestFunction, req.ActionDigest)
	if err != nil {
		return nil, err
	}
	if req.LookupKey == "" {
		return nil, status.Error(codes.InvalidArgument, "missing lookup key")
	}
	md := requestMetadataOf(ctx)
	if err := s.addResult(ctx, sess, req, action, md); err != nil {
		return nil, s.finish(ctx, sess, md, err)
	}
	sess.pending.Remove(md.ActionId)
	return &pb.AddActionLookupResponse{}, nil
}

// finish returns the status for a result that was not stored. After a refusal the client does not try again.
func (s *Server) finish(ctx context.Context, sess *session, md *re.RequestMetadata, err error) error {
	var refused *ErrRefused
	if !errors.As(err, &refused) {
		return toStatus(err)
	}
	s.metrics.refuse(ctx, refused.reason)
	sess.pending.Remove(md.ActionId)
	// The first output says more than the ID, but clients can leave it out.
	step := cmp.Or(md.TargetId, md.ActionId)
	switch refused.reason {
	case refusedNoEnvironment:
		// The session has logged this.
	case refusedNoTapRecord:
		// A build in which rbetap does not run has no record for any step.
		sess.noTapRecord.Do(func() {
			log.Printf("Did not store the result of %s: %v. Other steps of this client without a record are not logged", step, err)
		})
	default:
		log.Printf("Did not store the result of %s: %v", step, err)
	}
	return status.Errorf(codes.FailedPrecondition, "the result is not stored: %v", err)
}

func (s *Server) addResult(ctx context.Context, sess *session, req *pb.AddActionLookupRequest, action reapi.SHA256Digest, md *re.RequestMetadata) error {
	if sess.env.IsZero() {
		return &ErrRefused{reason: refusedNoEnvironment, err: errNoEnvironment}
	}
	pending, ok := sess.pending.Get(md.ActionId)
	if !ok || pending.action != action || pending.instance != req.InstanceName {
		return refuse(refusedNoResult, "step %q has no result for action %s", md.ActionId, action.Hash)
	}
	key, err := newLookupKey(sess, req.InstanceName, req.LookupKey)
	if err != nil {
		return err
	}
	unstableListings := filesystem.HasUnstableListings(md.ActionMnemonic, md.TargetId)
	result, outputs, err := s.buildResult(ctx, sess, key, pending, unstableListings)
	if err != nil {
		return err
	}
	return s.storeResult(ctx, sess, key, result, outputs)
}

func newLookupKey(sess *session, instance, lookupKey string) (*binding.REAPILookupKey, error) {
	key := &binding.REAPILookupKey{
		Version:        binding.CurrentREAPILookupVersion,
		InstanceName:   instance,
		DigestFunction: re.DigestFunction_SHA256.String(),
		LookupKey:      lookupKey,
		Environment:    sess.env,
	}
	if err := key.Encode(); err != nil {
		return nil, fmt.Errorf("failed to encode lookup key %s: %w", lookupKey, err)
	}
	return key, nil
}

// buildResult makes the object of a result. It fails if it is not certain that the step would do the same on another
// machine on which everything in the object matches.
func (s *Server) buildResult(ctx context.Context, sess *session, key *binding.REAPILookupKey, pending *pendingResult, unstableListings bool) (*binding.REAPILookupResult, *stepOutputs, error) {
	read := func(d reapi.SHA256Digest) ([]byte, error) {
		return s.readBlob(ctx, sess, d)
	}
	action := &re.Action{}
	actionRaw, err := readMessage(pending.action, read, action)
	if err != nil {
		return nil, nil, err
	}
	commandDigest, err := parseDigest(action.CommandDigest)
	if err != nil {
		return nil, nil, refuse(refusedMessage, "invalid command digest: %w", err)
	}
	command := &re.Command{}
	commandRaw, err := readMessage(commandDigest, read, command)
	if err != nil {
		return nil, nil, err
	}
	root, err := parseDigest(action.InputRootDigest)
	if err != nil {
		return nil, nil, refuse(refusedMessage, "invalid input root digest: %w", err)
	}
	tree, err := readInputTree(root, read)
	if err != nil {
		return nil, nil, asRefusal(err)
	}

	extraReads, attributes, err := s.checkReads(ctx, tree, pending.tap, unstableListings)
	if err != nil {
		return nil, nil, err
	}
	outputs, err := s.collectOutputs(ctx, sess, command.WorkingDirectory, pending.result, pending.tap)
	if err != nil {
		return nil, nil, err
	}
	resultRaw, err := proto.MarshalOptions{Deterministic: true}.Marshal(normalizeResult(pending.result))
	if err != nil {
		return nil, nil, refuse(refusedMessage, "failed to serialize the action result: %w", err)
	}
	result := &binding.REAPILookupResult{
		Key:          key.Hash,
		Action:       actionRaw,
		Command:      commandRaw,
		Directories:  tree.messages,
		ActionResult: resultRaw,
		ExtraReads:   extraReads,
		Attributes:   attributes,
		Outputs:      outputs.all,
	}
	if err := result.Encode(); err != nil {
		return nil, nil, fmt.Errorf("failed to encode the result of action %s: %w", pending.action.Hash, err)
	}
	return result, outputs, nil
}

func readMessage(d reapi.SHA256Digest, read func(reapi.SHA256Digest) ([]byte, error), message proto.Message) ([]byte, error) {
	raw, err := read(d)
	if err != nil {
		return nil, asRefusal(fmt.Errorf("failed to read message %s: %w", d.Hash, err))
	}
	if err := parseMessage(raw, message); err != nil {
		return nil, refuse(refusedMessage, "invalid message %s: %w", d.Hash, err)
	}
	return raw, nil
}

// normalizeResult returns a copy without anything that differs between two machines that ran the same step.
func normalizeResult(result *re.ActionResult) *re.ActionResult {
	result = proto.CloneOf(result)
	result.ExecutionMetadata = nil
	for _, f := range result.OutputFiles {
		f.Contents = nil
	}
	slices.SortFunc(result.OutputFiles, comparePaths)
	slices.SortFunc(result.OutputDirectories, comparePaths)
	slices.SortFunc(result.OutputSymlinks, comparePaths)
	slices.SortFunc(result.OutputFileSymlinks, comparePaths)      //nolint:staticcheck // a field of version 2.0
	slices.SortFunc(result.OutputDirectorySymlinks, comparePaths) //nolint:staticcheck // a field of version 2.0
	return result
}

func comparePaths[N interface{ GetPath() string }](a, b N) int {
	return cmp.Compare(a.GetPath(), b.GetPath())
}

func (s *Server) storeResult(ctx context.Context, sess *session, key *binding.REAPILookupKey, result *binding.REAPILookupResult, outputs *stepOutputs) error {
	stored, err := s.isStored(ctx, key, result)
	if err != nil {
		return err
	}
	// The key, the result and the map row are written again, as ninjago does, because cacheman can have dropped the push
	// of the map row.
	if !stored {
		for _, out := range outputs.uploads {
			if err := s.storeUpload(ctx, sess, out); err != nil {
				return err
			}
		}
	}
	if err := s.store.PutObject(ctx, key.Hash, key.Encoded); err != nil {
		return fmt.Errorf("failed to store lookup key %s: %w", key.LookupKey, err)
	}
	if err := s.store.PutObject(ctx, result.Hash, result.Encoded); err != nil {
		return fmt.Errorf("failed to store the result of lookup key %s: %w", key.LookupKey, err)
	}
	if err := s.store.AddMapResult(ctx, key.Hash, result.Hash); err != nil {
		return fmt.Errorf("failed to add the result to lookup key %s: %w", key.LookupKey, err)
	}
	if !stored {
		s.metrics.stored.Add(ctx, 1)
	}
	return nil
}

func (s *Server) isStored(ctx context.Context, key *binding.REAPILookupKey, result *binding.REAPILookupResult) (bool, error) {
	hashes, err := s.store.MapResults(ctx, key.Hash)
	if err != nil && !entities.IsNotExist(err) {
		return false, fmt.Errorf("failed to read the results of lookup key %s: %w", key.LookupKey, err)
	}
	if !slices.Contains(hashes, result.Hash) {
		return false, nil
	}
	// A result that cacheman did not push yet needs its outputs. cacheman answers from its own index if it has the object,
	// and else asks the server.
	stored, err := s.store.IsObjectRemote(ctx, result.Hash)
	if err != nil {
		return false, fmt.Errorf("failed to look for result %s: %w", result.Hash, err)
	}
	return stored, nil
}

// storeUpload makes the pair from the stored blob, as for all other files. The pair expires, because the mount does not
// keep the blob.
func (s *Server) storeUpload(ctx context.Context, sess *session, out binding.REAPIOutput) error {
	content, ok := sess.scratch.open(reapi.SHA256Digest{Hash: out.SHA256, Size: out.Size})
	if !ok {
		return refuse(refusedMissingBlob, "output %s is gone", out.SHA256)
	}
	if err := s.store.WriteBlob(ctx, out.Hash, out.Size, content); err != nil {
		return fmt.Errorf("failed to store output %s: %w", out.SHA256, err)
	}
	pair, err := s.pairs.MakeUploaded(ctx, out.Hash)
	if err != nil {
		return err
	}
	if pair.SHA256 != out.SHA256 {
		return refuse(refusedOutput, "output %s was stored as %s", out.SHA256, pair.SHA256)
	}
	return nil
}
