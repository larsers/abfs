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
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/google/abfs/shared/loglimit"
	"github.com/google/abfs/shared/reload"
	"github.com/google/abfs/shared/remote"
)

// auditLogInterval is the time between two warnings that the server refuses nothing.
const auditLogInterval = 24 * time.Hour

const domainPattern = `[a-z0-9-]+(\.[a-z0-9-]+)+`

var (
	domainName = regexp.MustCompile(`^` + domainPattern + `$`)
	// Any visible ASCII characters can be before the "@".
	emailAddress = regexp.MustCompile(`^[!-?A-~]+@` + domainPattern + `$`)
)

// RolesFile gives roles to users and agents. It reads a changed file again at most once a minute.
type RolesFile struct {
	path  string
	table *reload.Reloader[*roleTable]

	refusals *loglimit.Log

	mu         sync.Mutex
	auditLogAt time.Time
}

// roleTable is the content of a roles file.
type roleTable struct {
	audit   bool
	users   map[string]Roles
	domains map[string]Roles
	// agents has SPIFFE IDs. One that ends with a slash is for every ID that starts with it.
	agents map[string]Roles
}

func (t *roleTable) roles(user remote.User) Roles {
	if id := user.SPIFFEID; id != "" {
		roles := t.agents[id]
		for i := range len(id) {
			if id[i] == '/' {
				roles |= t.agents[id[:i+1]]
			}
		}
		return roles
	}
	if user.Email == "" {
		return 0
	}
	roles := t.users[lowerASCII(user.Email)]
	if user.HostedDomain != "" {
		roles |= t.domains[lowerASCII(user.HostedDomain)]
	}
	return roles
}

// OpenRolesFile reads the file. The error names the line that is wrong.
func OpenRolesFile(path string) (*RolesFile, error) {
	// The process may change its directory before the file is read again.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	table, err := reload.New("roles file "+path, func() (*roleTable, error) {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return parseRoles(content)
	})
	if err != nil {
		return nil, err
	}
	f := &RolesFile{path: path, table: table, refusals: newRefusalLog()}
	f.logAudit(table.Get().audit)
	return f, nil
}

// Caller returns what the file says now about a user or agent.
func (f *RolesFile) Caller(user remote.User) Caller {
	table := f.table.Get()
	f.logAudit(table.audit)
	return Caller{User: user, Roles: table.roles(user), Audit: table.audit, refusals: f.refusals}
}

func (f *RolesFile) logAudit(audit bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !audit {
		f.auditLogAt = time.Time{}
		return
	}
	now := f.table.Now()
	if now.Before(f.auditLogAt) {
		return
	}
	f.auditLogAt = now.Add(auditLogInterval)
	log.Printf("WARNING: %s has audit: true, so the server only logs what it would refuse", f.path)
}

// rolesYAML has the keys of a roles file. A yaml.Node keeps the line of an entry for error messages.
type rolesYAML struct {
	Audit  bool        `yaml:"audit"`
	Reader []yaml.Node `yaml:"reader"`
	Writer []yaml.Node `yaml:"writer"`
	CI     []yaml.Node `yaml:"ci"`
	Pusher []yaml.Node `yaml:"pusher"`
	Admin  []yaml.Node `yaml:"admin"`
}

func parseRoles(content []byte) (*roleTable, error) {
	var file rolesYAML
	dec := yaml.NewDecoder(bytes.NewReader(content))
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is something after the end of the first YAML document")
	}

	t := &roleTable{audit: file.Audit, users: make(map[string]Roles), domains: make(map[string]Roles), agents: make(map[string]Roles)}
	for _, list := range []struct {
		role    Roles
		entries []yaml.Node
	}{{Reader, file.Reader}, {Writer, file.Writer}, {CI, file.CI}, {Pusher, file.Pusher}, {Admin, file.Admin}} {
		for _, entry := range list.entries {
			kind, name, _ := strings.Cut(entry.Value, ":")
			lower := lowerASCII(name)
			below, isPattern := strings.CutSuffix(name, "/*")
			switch {
			case kind == "user" && emailAddress.MatchString(lower):
				t.users[lower] |= list.role
			case kind == "domain" && domainName.MatchString(lower):
				t.domains[lower] |= list.role
			case kind == "agent" && isPattern && remote.IsSPIFFEID(below+"/x"):
				t.agents[below+"/"] |= list.role
			case kind == "agent" && remote.IsSPIFFEID(name):
				t.agents[name] |= list.role
			case kind == "agent":
				return nil, fmt.Errorf("line %d: invalid entry %q, write agent:spiffe://<trust domain>/<path>, with /* at the end for all agents below the path", entry.Line, entry.Value)
			default:
				return nil, fmt.Errorf("line %d: invalid entry %q, write user:<email>, domain:<domain> or agent:<SPIFFE ID> without spaces", entry.Line, entry.Value)
			}
		}
	}
	if len(t.users)+len(t.domains)+len(t.agents) == 0 {
		return nil, errors.New("no user, domain or agent has a role")
	}
	return t, nil
}
