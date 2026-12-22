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
	"bytes"
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
)

const (
	ObjectTypeREAPIActionKey    ObjectType = "reapi-action-key"
	ObjectTypeREAPIActionResult ObjectType = "reapi-action-result"
	ObjectTypeREAPILookupKey    ObjectType = "reapi-lookup-key"
	ObjectTypeREAPILookupResult ObjectType = "reapi-lookup-result"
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

// CurrentREAPILookupVersion is the version of what a REAPILookupResult holds and of how clients check it. Raise it with
// every change to either, also to the paths that clients ignore, so that clients of different versions never share results.
const CurrentREAPILookupVersion = 1

// REAPILookupKey names a build step before its inputs are known. Map rows lead from it to the results of the step, one
// for each set of inputs.
type REAPILookupKey struct {
	JSONBaseObject
	// Version is the CurrentREAPILookupVersion of the client that stored the results.
	Version        int
	InstanceName   string `json:",omitempty"`
	DigestFunction string
	LookupKey      string
	// Environment is the hash of the environment of the client.
	Environment Hash
}

func init() {
	objects.Factory.Register(ObjectTypeREAPILookupKey, func() Object {
		return new(REAPILookupKey)
	})
}

func (k *REAPILookupKey) Encode() error {
	return ObjectJSONEncode(k, ObjectTypeREAPILookupKey)
}

func (k *REAPILookupKey) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(k, ObjectTypeREAPILookupKey, hash, content)
}

// Links returns nothing: the environment is only compared and does not have to be in the store.
func (k *REAPILookupKey) Links() []Hash {
	return []Hash{}
}

// REAPIOutput names the content of an output by both of its hashes.
type REAPIOutput struct {
	SHA256 entities.SHA256
	Hash   Hash
	Size   int64
}

// REAPIAttributes are what a step saw of a path without reading its content. Size is only set for regular files, and Hash
// only for symlinks. It is that of the target, because the size of a symlink is not always known.
type REAPIAttributes struct {
	Path string
	Mode entities.FileMode
	Size int64 `json:",omitempty"`
	Hash Hash  `json:",omitzero"`
}

// REAPILookupResult is one result of a build step, with everything a client needs to check it and to use it. It holds
// nothing that differs between two machines that ran the same step, so that both store the same object.
type REAPILookupResult struct {
	JSONBaseObject
	Key Hash
	// Action, Command and Directories are serialized messages, byte for byte as the client sent them, because it names
	// them by digest. Encode sorts the directories and leaves out the empty one. The action leads to the root.
	Action      []byte   `json:",omitempty"`
	Command     []byte   `json:",omitempty"`
	Directories [][]byte `json:",omitempty"`
	// ActionResult is a serialized message. Whoever creates the object sorts its lists and removes the execution
	// metadata, which has the times and the machine.
	ActionResult []byte `json:",omitempty"`
	// ExtraReads are the reads that the directories do not show, each path once. Encode sorts them and keeps only path,
	// mode and hash. The hash is zero if only the existence counts.
	ExtraReads entities.Patch `json:",omitempty"`
	// Attributes are the paths of which the step read only attributes, unless the directories show them, each path once.
	// They are not in ExtraReads, because a patch cannot tell an executable file from a symlink there. Encode sorts them.
	Attributes []REAPIAttributes `json:",omitempty"`
	// Outputs are all blobs the result needs, including the files inside output directories. Encode sorts them.
	Outputs []REAPIOutput `json:",omitempty"`
}

func init() {
	objects.Factory.Register(ObjectTypeREAPILookupResult, func() Object {
		return new(REAPILookupResult)
	})
}

func (r *REAPILookupResult) Encode() error {
	directories := slices.DeleteFunc(slices.Clone(r.Directories), func(d []byte) bool { return len(d) == 0 })
	slices.SortFunc(directories, bytes.Compare)
	r.Directories = slices.CompactFunc(directories, bytes.Equal)

	reads := make(entities.Patch, len(r.ExtraReads))
	for i, read := range r.ExtraReads {
		reads[i] = &entities.PatchEntry{Path: read.Path, Mode: read.Mode, Hash: read.Hash}
	}
	// The patch sorts itself by path only, which leaves the order of equal paths to the caller.
	slices.SortFunc(reads, func(a, b *entities.PatchEntry) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(a.Mode, b.Mode), bytes.Compare(a.Hash[:], b.Hash[:]))
	})
	r.ExtraReads = reads

	r.Attributes = slices.Clone(r.Attributes)
	slices.SortFunc(r.Attributes, func(a, b REAPIAttributes) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(a.Mode, b.Mode), cmp.Compare(a.Size, b.Size), bytes.Compare(a.Hash[:], b.Hash[:]))
	})

	outputs := slices.Clone(r.Outputs)
	slices.SortFunc(outputs, func(a, b REAPIOutput) int { return bytes.Compare(a.SHA256[:], b.SHA256[:]) })
	r.Outputs = slices.Compact(outputs)

	return ObjectJSONEncode(r, ObjectTypeREAPILookupResult)
}

func (r *REAPILookupResult) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(r, ObjectTypeREAPILookupResult, hash, content)
}

// Links leaves out the extra reads and the attributes: they are only compared with the files of a mount, and nothing fetches them.
func (r *REAPILookupResult) Links() []Hash {
	links := make([]Hash, 0, 1+len(r.Outputs))
	links = append(links, r.Key)
	for _, out := range r.Outputs {
		links = append(links, out.Hash)
	}
	return links
}
