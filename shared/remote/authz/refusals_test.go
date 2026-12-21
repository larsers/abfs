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
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/remote"
)

func TestRequire(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	const roles = "ci:\n  - user:build@example.com\n"
	f, err := OpenRolesFile(writeRoles(t, roles))
	require.NoError(err)
	caller := f.Caller(remote.User{Email: "build@example.com"})
	require.NoError(caller.Require("PutObject", Writer|CI|Pusher))
	require.Empty(logs.String())
	err = caller.Require("PutObject", Writer|Pusher)
	var denied *remote.ErrPermissionDenied
	require.ErrorAs(err, &denied)
	require.EqualError(err, "permission denied on PutObject: build@example.com needs the role writer or pusher")
	require.Contains(logs.String(), "Refused: "+err.Error()+" (the token has no hosted domain)")
	err = f.Caller(remote.User{SPIFFEID: testAgentID}).Require("Headers", AnyRole)
	require.ErrorContains(err, testAgentID+" needs the role reader")
	require.Contains(logs.String(), "Refused: "+err.Error()+"\n")

	f, err = OpenRolesFile(writeRoles(t, "audit: true\n"+roles))
	require.NoError(err)
	logs.Reset()
	require.NoError(f.Caller(remote.User{Email: "kim@example.com", HostedDomain: "example.com"}).Require("Headers", AnyRole))
	require.Contains(logs.String(), "Would refuse without audit: true: permission denied on Headers: "+
		"kim@example.com needs the role reader, writer, ci, pusher or admin (the hosted domain of the token is \"example.com\")")
}

func TestRefusalLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		logs := captureLog(t)
		f, err := OpenRolesFile(writeRoles(t, "writer:\n  - user:kim@example.com\n"))
		require.NoError(err)
		kim := f.Caller(remote.User{Email: "kim@example.com"})
		first := func() int { return strings.Count(logs.String(), "Refused: ") }

		for range 1000 {
			require.Error(kim.Require("AddMapResult", CI|Pusher))
		}
		require.Equal(1, first())
		require.Error(kim.Require("Mark", Admin))
		require.Equal(2, first(), "another missing role")

		time.Sleep(time.Minute)
		synctest.Wait()
		require.Contains(logs.String(), "999 more calls in the last minute for which kim@example.com needs the role ci or pusher")
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Error(kim.Require("AddMapResult", CI|Pusher))
		require.Equal(3, first())
	})
}

func TestRefusalLog_ManyUsers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		logs := captureLog(t)
		f, err := OpenRolesFile(writeRoles(t, "writer:\n  - user:kim@example.com\n"))
		require.NoError(err)
		for i := range 2 * maxRefusalKeys {
			require.Error(f.Caller(remote.User{Email: fmt.Sprintf("user%d@example.com", i)}).Require("Headers", AnyRole))
		}
		require.Equal(maxRefusalKeys+1, strings.Count(logs.String(), "Refused: "))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Contains(logs.String(), fmt.Sprintf("%d more calls in the last minute for which another user needs a role", maxRefusalKeys-1))
	})
}
