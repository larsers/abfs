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

// Package authz decides what the callers of an ABFS server may do. A file gives them roles.
package authz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/abfs/shared/loglimit"
	"github.com/google/abfs/shared/remote"
)

// Roles is a set of roles.
type Roles uint8

const (
	Reader Roles = 1 << iota
	Writer
	CI
	Pusher
	Admin

	AnyRole = Reader | Writer | CI | Pusher | Admin
)

var roleNames = []string{"reader", "writer", "ci", "pusher", "admin"}

// Names returns for example "writer", "ci".
func (r Roles) Names() []string {
	var names []string
	for i, name := range roleNames {
		if r&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	return names
}

// String returns for example "writer, ci or pusher".
func (r Roles) String() string {
	names := r.Names()
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " or " + names[last]
}

// Caller is who made a call, and what the roles file said about them at that time.
type Caller struct {
	remote.User
	Roles Roles
	// Audit is true if a call that the caller may not make is only logged.
	Audit bool

	refusals *loglimit.Log
}

type callerKey struct{}

// NewContext returns a context with the caller, so that all checks of a call use the same roles.
func NewContext(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// FromContext returns the caller from the context. There is none on a server without a roles file.
func FromContext(ctx context.Context) (Caller, bool) {
	caller, ok := ctx.Value(callerKey{}).(Caller)
	return caller, ok
}

// Has reports whether the caller has one of the roles. An admin has every role.
func (c Caller) Has(roles Roles) bool {
	return c.Roles&(roles|Admin) != 0
}

// Require refuses the call if the caller has none of the roles.
func (c Caller) Require(call string, roles Roles) error {
	if c.Has(roles) {
		return nil
	}
	return c.Refuse(call, "the role "+roles.String())
}

// Refuse logs that the caller may not make a call without what it needs, and returns the error for
// the caller. It returns nil if the roles file asks only for the log.
func (c Caller) Refuse(call, needs string) error {
	err := &remote.ErrPermissionDenied{Action: fmt.Sprintf("%s: %s needs %s", call, c.Name(), needs)}
	c.logRefusal(needs, err)
	if c.Audit {
		return nil
	}
	return err
}

var personalEmail = regexp.MustCompile(`^[a-z0-9._+'-]+@[a-z0-9.-]+$`)

// PersonalName returns the name under which refs/abfs/*/user/ holds the refs of a user, for example
// "kim=example.com". An "@" would end the ref in a hash-path. It returns an empty string for an
// email with other characters, so that no two users have the same name.
func PersonalName(email string) string {
	email = lowerASCII(email)
	if !personalEmail.MatchString(email) {
		return ""
	}
	return strings.Replace(email, "@", "=", 1)
}

// PersonalName returns the name under which refs/abfs/*/user/ holds the refs of the caller. The name of
// an agent is a hash, because a SPIFFE ID has slashes. It can't be the name of a user, which has a "=".
func (c Caller) PersonalName() string {
	if c.SPIFFEID != "" {
		sum := sha256.Sum256([]byte(c.SPIFFEID))
		return "agent." + hex.EncodeToString(sum[:8])
	}
	return PersonalName(c.Email)
}

// lowerASCII leaves other letters alone, because strings.ToLower turns the Kelvin sign into a "k".
func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
