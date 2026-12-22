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
	"errors"
	"fmt"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	"github.com/google/abfs/shared/remote"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

// The reason and domain of the detail that marks a refusal by the access rules of the server.
const (
	accessRefusedReason = "ACCESS_RULES"
	accessRefusedDomain = "abfs.ABFS"
)

// WrapErrorInStatus looks for specific typed errors (like ErrObjectLinkValidation, ErrPermissionDenied or ErrUnavailable) and wraps them in a grpc Status error if found.
func WrapErrorInStatus(err error) error {
	var linkErr *remote.ErrObjectLinkValidation
	if errors.As(err, &linkErr) {
		st, err := LinkValidationToStatus(linkErr)
		if err != nil {
			return err
		}
		return st.Err()
	}

	var permErr *remote.ErrPermissionDenied
	if errors.As(err, &permErr) {
		st, err := status.New(codes.PermissionDenied, permErr.Error()).WithDetails(&errdetails.ErrorInfo{
			Reason: accessRefusedReason,
			Domain: accessRefusedDomain,
		})
		if err != nil {
			return err
		}
		return st.Err()
	}

	var mismatchErr *remote.ErrRefMismatch
	if errors.As(err, &mismatchErr) {
		st := status.New(codes.Aborted, mismatchErr.Error())
		stWithDetails, detailErr := st.WithDetails(&pb.RefMismatch{
			Ref:     mismatchErr.Ref,
			Current: HashToBytes(mismatchErr.Current),
			Actual:  HashToBytes(mismatchErr.Actual),
		})
		if detailErr != nil {
			return detailErr
		}
		return stWithDetails.Err()
	}

	var unavailableErr *remote.ErrUnavailable
	if errors.As(err, &unavailableErr) {
		return status.Error(codes.Unavailable, err.Error())
	}

	var invalidErr *remote.ErrInvalidArgument
	if errors.As(err, &invalidErr) {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	return err
}

// maxMissingLinksInStatus bounds the links listed in a missing-links status. The status is sent in
// the grpc-status-details-bin trailer, at about 84 bytes per listed link, and proxies limit the size
// of response headers (60 KB on some load balancers). 160 links make about 14 KB, which leaves room
// for other headers and longer hashes. Clients push the listed links and retry, so a partial list
// converges.
const maxMissingLinksInStatus = 160

func LinkValidationToStatus(e *remote.ErrObjectLinkValidation) (*status.Status, error) {
	seen := make(map[Hash]struct{}, len(e.MissingLinks))
	details := make([]protoadapt.MessageV1, 0, min(len(e.MissingLinks), maxMissingLinksInStatus))
	for _, l := range e.MissingLinks {
		if _, ok := seen[l]; ok {
			continue
		}
		seen[l] = struct{}{}
		if len(details) < maxMissingLinksInStatus {
			details = append(details, &pb.ObjectLink{Key: HashToBytes(l)})
		}
	}
	msg := fmt.Sprintf("One or more of the provided object's links is missing. Details: %d missing, %d listed", len(seen), len(details))
	return status.New(codes.FailedPrecondition, msg).WithDetails(details...)
}

// UnwrapMissingLinkError looks for a grpc status error that has any ObjectLink or RefMismatch details and unwraps it
// into a native Go error if found.
func UnwrapMissingLinkError(err error) error {
	if s, ok := status.FromError(err); ok {
		var objs []Hash
		for _, detail := range s.Details() {
			switch t := detail.(type) {
			case *pb.ObjectLink:
				h := HashFromInputBytes(t.Key)
				objs = append(objs, h)
			case *pb.RefMismatch:
				return &remote.ErrRefMismatch{
					Ref:     t.Ref,
					Current: HashFromInputBytes(t.Current),
					Actual:  HashFromInputBytes(t.Actual),
				}
			}
		}
		if len(objs) > 0 {
			return &remote.ErrObjectLinkValidation{MissingLinks: objs}
		}
	}
	return err
}

// IsAccessRefusal reports whether the access rules of the server refused the request. Other causes of PermissionDenied,
// such as an old client version or a storage backend, do not count, because they can hit requests that are allowed.
func IsAccessRefusal(err error) bool {
	var permErr *remote.ErrPermissionDenied
	if errors.As(err, &permErr) {
		return true
	}
	s, ok := status.FromError(err)
	if !ok || s.Code() != codes.PermissionDenied {
		return false
	}
	for _, detail := range s.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.Reason == accessRefusedReason && info.Domain == accessRefusedDomain {
			return true
		}
	}
	return false
}
