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

package binding

import (
	"time"

	"github.com/google/abfs/shared/objects"
)

const (
	ObjectTypeREAPIActionKey    ObjectType = "reapi-action-key"
	ObjectTypeREAPIActionResult ObjectType = "reapi-action-result"
)

// REAPIActionKey names an action of the Remote Execution API. Map rows lead from it to the results of the action.
type REAPIActionKey struct {
	JSONBaseObject
	InstanceName   string `json:",omitempty"`
	DigestFunction string
	ActionHash     string
	ActionSize     int64
}

func init() {
	objects.Factory.Register(ObjectTypeREAPIActionKey, func() Object {
		return new(REAPIActionKey)
	})
}

func (k *REAPIActionKey) Encode() error {
	return ObjectJSONEncode(k, ObjectTypeREAPIActionKey)
}

func (k *REAPIActionKey) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(k, ObjectTypeREAPIActionKey, hash, content)
}

// Links returns nothing: an action does not have to be in the store.
func (k *REAPIActionKey) Links() []Hash {
	return []Hash{}
}

// REAPIActionResult is one result of an action.
type REAPIActionResult struct {
	JSONBaseObject
	ActionKey Hash
	// Received is when the server stored the result. The newest result of an action is the one it returns.
	Received time.Time
	// Result is the serialized ActionResult message.
	Result []byte
	// Blobs are all blobs the result needs, including the files inside output directories.
	Blobs []Hash
}

func init() {
	objects.Factory.Register(ObjectTypeREAPIActionResult, func() Object {
		return new(REAPIActionResult)
	})
}

func (r *REAPIActionResult) Encode() error {
	return ObjectJSONEncode(r, ObjectTypeREAPIActionResult)
}

func (r *REAPIActionResult) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(r, ObjectTypeREAPIActionResult, hash, content)
}

func (r *REAPIActionResult) Links() []Hash {
	return append([]Hash{r.ActionKey}, r.Blobs...)
}
