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

package authz

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/remote"
)

func TestPersonalName(t *testing.T) {
	for email, want := range map[string]string{
		"kim@example.com":                       "kim=example.com",
		"Kim.Li+x_1-'@Example.COM":              "kim.li+x_1-'=example.com",
		"build@acme-ci.iam.gserviceaccount.com": "build=acme-ci.iam.gserviceaccount.com",
		"":                                      "",
		"kim":                                   "",
		"kim=example.com@example.org":           "",
		"kim/x@example.com":                     "",
		"kim@example.com/x":                     "",
		"kim@sam@example.com":                   "",
		"kim @example.com":                      "",
		"kim@example.com\n":                     "",
		"\u212aim@example.com":                  "",
	} {
		require.Equal(t, want, PersonalName(email), "%q", email)
	}
}

func TestPersonalName_Agent(t *testing.T) {
	// The first 16 digits that sha256sum prints for the ID. A change would orphan the refs of agents.
	agent := Caller{User: remote.User{SPIFFEID: testAgentID}}
	require.Equal(t, "agent.39cb90b985234d08", agent.PersonalName())
	require.Empty(t, Caller{}.PersonalName())
	require.Equal(t, "kim=example.com", Caller{User: remote.User{Email: "Kim@example.com"}}.PersonalName())
}
