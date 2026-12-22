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

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/google/abfs/shared/remote/authz"
)

const (
	blobWriters   = authz.Writer | authz.CI | authz.Pusher
	resultWriters = authz.CI | authz.Pusher

	byteStream = "/google.bytestream.ByteStream/"
)

// MethodRoles are the roles that can call each method of the services, by full method name. The store of a
// Server doesn't check roles, so a server with a roles file needs them. GetChunkMapping is a read, although
// it can store the chunks of a blob: the server does that for itself.
var MethodRoles = map[string]authz.Roles{
	re.Capabilities_GetCapabilities_FullMethodName: authz.AnyRole,

	re.ContentAddressableStorage_FindMissingBlobs_FullMethodName:     authz.AnyRole,
	re.ContentAddressableStorage_BatchReadBlobs_FullMethodName:       authz.AnyRole,
	re.ContentAddressableStorage_GetTree_FullMethodName:              authz.AnyRole,
	re.ContentAddressableStorage_GetChunkMapping_FullMethodName:      authz.AnyRole,
	re.ContentAddressableStorage_SplitBlob_FullMethodName:            authz.AnyRole,
	re.ContentAddressableStorage_BatchUpdateBlobs_FullMethodName:     blobWriters,
	re.ContentAddressableStorage_RegisterChunkMapping_FullMethodName: blobWriters,
	re.ContentAddressableStorage_SpliceBlob_FullMethodName:           blobWriters,

	re.ActionCache_GetActionResult_FullMethodName:    authz.AnyRole,
	re.ActionCache_UpdateActionResult_FullMethodName: resultWriters,

	byteStream + "Read":             authz.AnyRole,
	byteStream + "QueryWriteStatus": authz.AnyRole,
	byteStream + "Write":            blobWriters,
}

// mayStoreResults reports whether the caller can call UpdateActionResult, as far as the roles decide it.
func mayStoreResults(ctx context.Context) bool {
	caller, ok := authz.FromContext(ctx)
	return !ok || caller.Audit || caller.Has(resultWriters)
}
