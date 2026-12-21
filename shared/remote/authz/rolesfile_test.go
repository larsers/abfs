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
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/reload"
	"github.com/google/abfs/shared/remote"
)

func writeRoles(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "roles.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	return path
}

// logBuffer can be read while a timer logs.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func captureLog(t *testing.T) *logBuffer {
	var buf logBuffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestCallerRoles(t *testing.T) {
	f, err := OpenRolesFile(writeRoles(t, `
reader:
  - user:dashboard@tools.iam.gserviceaccount.com
writer:  # developers
  - domain:Example.com
ci:
  - user:Release@ci.iam.gserviceaccount.com
pusher:
admin:
  - user:kim@example.com
  - user:release@ci.iam.gserviceaccount.com
`))
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		user remote.User
		want Roles
	}{
		{"listed", remote.User{Email: "dashboard@tools.iam.gserviceaccount.com"}, Reader},
		{"letter case", remote.User{Email: "DashBoard@tools.iam.gserviceaccount.com"}, Reader},
		{"two lists", remote.User{Email: "release@ci.iam.gserviceaccount.com"}, CI | Admin},
		{"domain", remote.User{Email: "sam@example.com", HostedDomain: "EXAMPLE.com"}, Writer},
		{"domain and user", remote.User{Email: "kim@example.com", HostedDomain: "example.com"}, Writer | Admin},
		{"other email in the domain", remote.User{Email: "sam@example.org", HostedDomain: "example.com"}, Writer},
		{"email domain without the claim", remote.User{Email: "sam@example.com"}, 0},
		{"subdomain", remote.User{Email: "sam@dev.example.com", HostedDomain: "dev.example.com"}, 0},
		{"longer domain", remote.User{Email: "sam@example.com", HostedDomain: "notexample.com"}, 0},
		{"Kelvin sign", remote.User{Email: "\u212aim@example.com"}, 0},
		{"not listed", remote.User{Email: "sam@example.org"}, 0},
		{"no email", remote.User{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := f.Caller(tc.user)
			require.Equal(t, tc.user.Email, caller.Email)
			require.Equal(t, tc.want, caller.Roles)
			require.False(t, caller.Audit)
		})
	}
}

func TestOpenRolesFile_Errors(t *testing.T) {
	for _, tc := range []struct{ name, content, wantErr string }{
		{"empty", "", "no user or domain has a role"},
		{"only comments", "# reader:\n", "no user or domain has a role"},
		{"only audit", "audit: true\n", "no user or domain has a role"},
		{"empty lists", "reader: []\nadmin:\n", "no user or domain has a role"},
		{"not YAML", "admin:\n\t- user:kim@example.com\n", "yaml: line"},
		{"unknown key", "admin:\n  - user:kim@example.com\nwriters:\n  - domain:example.com\n", "line 3: field writers not found"},
		{"key twice", "admin:\n  - user:kim@example.com\nadmin:\n  - user:sam@example.com\n", "line 3"},
		{"second document", "admin:\n  - user:kim@example.com\n---\naudit: true\n", "after the end of the first YAML document"},
		{"audit is not a boolean", "audit: maybe\nadmin:\n  - user:kim@example.com\n", "line 1"},
		{"no list", "admin: user:kim@example.com\n", "line 1"},
		{"no prefix", "admin:\n  - kim@example.com\n", `line 2: invalid entry "kim@example.com"`},
		{"other prefix", "admin:\n  - user:kim@example.com\n  - group:all@example.com\n", `line 3: invalid entry "group:all@example.com"`},
		{"space after the prefix", "admin:\n  - user: kim@example.com\n", "line 2: invalid entry"},
		{"empty entry", "admin:\n  - user:kim@example.com\n  -\n", "line 3: invalid entry"},
		{"no email", "admin:\n  - user:kim\n", "line 2: invalid entry"},
		{"two at signs", "admin:\n  - user:kim@sam@example.com\n", "line 2: invalid entry"},
		{"user is a domain", "admin:\n  - user:@example.com\n", "line 2: invalid entry"},
		{"domain is an email", "writer:\n  - domain:kim@example.com\n", "line 2: invalid entry"},
		{"domain with a pattern", "writer:\n  - domain:*.example.com\n", "line 2: invalid entry"},
		{"domain without a dot", "writer:\n  - domain:com\n", "line 2: invalid entry"},
		{"letters outside ASCII", "admin:\n  - user:k\u00edm@example.com\n", "line 2: invalid entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := OpenRolesFile(writeRoles(t, tc.content))
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
	_, err := OpenRolesFile(filepath.Join(t.TempDir(), "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRolesFileReload(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	path := writeRoles(t, "writer:\n  - user:kim@example.com\n")
	f, err := OpenRolesFile(path)
	require.NoError(err)
	now := time.Now()
	f.table.Now = func() time.Time { return now }
	kim := remote.User{Email: "kim@example.com"}
	update := func(content string) {
		require.NoError(os.WriteFile(path, []byte(content), 0600))
		now = now.Add(reload.Interval)
	}

	update("admin:\n  - user:kim@example.com\n")
	require.Equal(Admin, f.Caller(kim).Roles)
	for _, broken := range []string{"", "admin:\n  - user:kim\n", "admins:\n  - user:sam@example.com\n"} {
		update(broken)
		require.Equal(Admin, f.Caller(kim).Roles, "broken file %q", broken)
	}
	require.Equal(3, strings.Count(logs.String(), "still using the previous one"), logs.String())
	require.NoError(os.Remove(path))
	now = now.Add(reload.Interval)
	require.Equal(Admin, f.Caller(kim).Roles)
	update("reader:\n  - user:sam@example.com\n")
	require.Zero(f.Caller(kim).Roles)
}

// The kubelet writes a ConfigMap into a new directory and then replaces the link to it.
func TestRolesFileReload_ConfigMap(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	dir := t.TempDir()
	write := func(version, content string) {
		require.NoError(os.Mkdir(filepath.Join(dir, version), 0755))
		require.NoError(os.WriteFile(filepath.Join(dir, version, "roles.yaml"), []byte(content), 0600))
		require.NoError(os.Symlink(version, filepath.Join(dir, "..data_tmp")))
		require.NoError(os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")))
	}
	write("..1", "writer:\n  - user:kim@example.com\n")
	path := filepath.Join(dir, "roles.yaml")
	require.NoError(os.Symlink(filepath.Join("..data", "roles.yaml"), path))
	f, err := OpenRolesFile(path)
	require.NoError(err)
	now := time.Now()
	f.table.Now = func() time.Time { return now }
	kim := remote.User{Email: "kim@example.com"}
	require.Equal(Writer, f.Caller(kim).Roles)

	write("..2", "admin:\n  - user:kim@example.com\n")
	require.NoError(os.RemoveAll(filepath.Join(dir, "..1")))
	require.Equal(Writer, f.Caller(kim).Roles)
	now = now.Add(reload.Interval)
	require.Equal(Admin, f.Caller(kim).Roles)
	require.Empty(logs.String())
}

func TestAuditWarning(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	const roles = "admin:\n  - user:kim@example.com\n"
	path := writeRoles(t, "audit: true\n"+roles)
	f, err := OpenRolesFile(path)
	require.NoError(err)
	warnings := func() int { return strings.Count(logs.String(), "has audit: true") }
	require.Equal(1, warnings(), "at the start")

	now := time.Now()
	f.table.Now = func() time.Time { return now }
	now = now.Add(auditLogInterval - time.Minute)
	require.True(f.Caller(remote.User{}).Audit)
	require.Equal(1, warnings())
	now = now.Add(2 * time.Minute)
	f.Caller(remote.User{})
	f.Caller(remote.User{})
	require.Equal(2, warnings(), "once a day")

	require.NoError(os.WriteFile(path, []byte(roles), 0600))
	now = now.Add(auditLogInterval)
	require.False(f.Caller(remote.User{}).Audit)
	require.Equal(2, warnings())
	require.NoError(os.WriteFile(path, []byte("audit: true\n"+roles), 0600))
	now = now.Add(reload.Interval)
	f.Caller(remote.User{})
	require.Equal(3, warnings(), "turned on again")
}
