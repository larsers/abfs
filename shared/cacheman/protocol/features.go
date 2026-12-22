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

package protocol

const (
	// FeatureGCLocalWriteCheck is listed by a cacheman that keeps locally written content in
	// its cache until the server has confirmed that it holds the object. Cacheman lists it only
	// while its own config has gc-keepalive on.
	FeatureGCLocalWriteCheck = "gc-local-write-check"
	// FeatureREAPILookupObjects is listed by a cacheman that knows the object types of REAPI
	// lookup results, so that it can push them and find their links.
	FeatureREAPILookupObjects = "reapi-lookup-objects"
)
