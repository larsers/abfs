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

package sisocache

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/boundedcache"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/envvars"
)

// These limit the memory for one client process. At a limit, the client gets fewer results from the cache or stores fewer.
const (
	maxMessageMemory = 256 << 20
	maxResultMemory  = 64 << 20
	// maxPendingPaths limits the results that wait for their lookup key by the paths in their tap records.
	maxPendingPaths = 1 << 19
	// maxMatchedDirs is different: at this limit, the directories are only compared once more.
	maxMatchedDirs = 1 << 18
)

// maxParents ends the search for the client of a step in a process tree that changes while it is read.
const maxParents = 64

const defaultOutDir = "out"

// session is what the server keeps for one client process, which has many connections. All of it goes when the process
// ends.
type session struct {
	process *process
	load    sync.Once
	// noTapRecord is for the log line about steps without a tap record.
	noTapRecord sync.Once
	// env is the hash of the environment, or zero if it is not known. Without it, the client gets no results and cannot
	// store any, because a step could depend on a variable that differs.
	env entities.Hash
	// outDir is the output directory of the build, relative to the mount.
	outDir string

	scratch *scratch
	// messages are the commands and directories of the results that ListActions returned.
	messages *boundedcache.Cache[entities.SHA256, []byte]
	results  *boundedcache.Cache[resultKey, *re.ActionResult]
	pending  *boundedcache.Cache[string, *pendingResult]
	matched  matchedDirs
}

// resultKey has the step, so that a step only gets a result that was checked for it.
type resultKey struct {
	step   string
	action entities.SHA256
}

func newSession(p *process, cacheDir string) *session {
	return &session{
		process:  p,
		outDir:   defaultOutDir,
		scratch:  &scratch{dir: cacheDir},
		messages: boundedcache.New[entities.SHA256, []byte](0, maxMessageMemory),
		results:  boundedcache.New[resultKey, *re.ActionResult](0, maxResultMemory),
		pending:  boundedcache.New[string, *pendingResult](0, maxPendingPaths),
	}
}

func (s *session) loadEnvironment(mountPoint string) error {
	content, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", s.process.pid))
	if err != nil {
		return err
	}
	// A process that has ended has an empty one, and after that another process can have the ID.
	if len(content) == 0 || s.process.exited() {
		return errors.New("the process has ended or has no environment")
	}
	var vars []string
	for v := range bytes.SplitSeq(content, []byte{0}) {
		vars = append(vars, string(v))
	}
	env := &binding.EnvVars{Vars: envvars.NormalizedEnvVarsOf(vars, mountPoint)}
	if err := env.Encode(); err != nil {
		return err
	}
	for _, v := range vars {
		if dir, ok := strings.CutPrefix(v, entities.OutDirVar+"="); ok && dir != "" {
			s.outDir = outDirOrDefault(dir, mountPoint)
		}
	}
	s.env = env.Hash
	return nil
}

// outDirOrDefault returns dir relative to the mount, or the default if it is outside. A wrong directory only changes which
// results are tried first.
func outDirOrDefault(dir, mountPoint string) string {
	if !filepath.IsAbs(dir) {
		return path.Clean(dir)
	}
	if rel, err := filepath.Rel(mountPoint, dir); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return defaultOutDir
}

func (s *session) isOutput(p string) bool {
	return p == s.outDir || strings.HasPrefix(p, s.outDir+"/")
}

type sessions struct {
	mountPoint string
	cacheDir   string
	tapRecords *filesystem.TapRecords
	// unknown is for clients whose process is not visible, such as one in another container. It has no environment.
	unknown *session
	ending  sync.WaitGroup

	mu     sync.Mutex
	byPID  map[int]*session
	closed bool
}

func newSessions(mountPoint, cacheDir string, tapRecords *filesystem.TapRecords) *sessions {
	return &sessions{
		mountPoint: mountPoint,
		cacheDir:   cacheDir,
		tapRecords: tapRecords,
		unknown:    newSession(nil, cacheDir),
		byPID:      make(map[int]*session),
	}
}

func (s *sessions) connect(conn net.Conn) (*session, error) {
	p, err := peerProcess(conn)
	if err != nil {
		s.unknown.load.Do(func() {
			log.Printf("Cannot tell which process a REAPI client is, so it gets no cached results and stores none: %v", err)
		})
		return s.unknown, nil
	}
	return s.open(p)
}

// open returns the session of a process and takes over p.
func (s *sessions) open(p *process) (*session, error) {
	sess, err := s.add(p)
	if err != nil {
		p.close()
		return nil, err
	}
	if sess.process != p {
		p.close()
	}
	sess.load.Do(func() {
		if err := sess.loadEnvironment(s.mountPoint); err != nil {
			log.Printf("Failed to read the environment of REAPI client %d, so it gets no cached results and stores none: %v", sess.process.pid, err)
			return
		}
		log.Printf("REAPI client %d has the environment %s and the output directory %s", sess.process.pid, sess.env, sess.outDir)
	})
	return sess, nil
}

func (s *sessions) add(p *process) (*session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("the server is stopping")
	}
	// As long as the process has not exited, no other one can have its ID.
	if sess, ok := s.byPID[p.pid]; ok && !sess.process.exited() {
		return sess, nil
	}
	sess := newSession(p, s.cacheDir)
	s.byPID[p.pid] = sess
	s.ending.Go(func() {
		p.wait()
		s.end(sess)
	})
	return sess, nil
}

// hasClient reports whether process pid or one of its parents is a client. Siso runs each step as its child, or as a
// child of a shell. The parents are those of the running process, so a process ID that went to another process later
// cannot join it to a client.
func (s *sessions) hasClient(pid int) bool {
	for range maxParents {
		if pid <= 1 {
			return false
		}
		if s.isClient(pid) {
			return true
		}
		parent, err := parentPID(pid)
		if err != nil {
			return false
		}
		pid = parent
	}
	return false
}

func (s *sessions) isClient(pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byPID[pid]
	return ok && !s.closed && !sess.process.exited()
}

func (s *sessions) end(sess *session) {
	s.mu.Lock()
	if s.byPID[sess.process.pid] == sess {
		delete(s.byPID, sess.process.pid)
	}
	// Tap records do not tell which process they belong to.
	if len(s.byPID) == 0 {
		s.tapRecords.DropAll()
	}
	s.mu.Unlock()

	// Calls can still run. They fail if they need an upload.
	sess.scratch.close()
	sess.process.close()
}

func (s *sessions) scratchSize() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var size int64
	for _, sess := range s.byPID {
		size += sess.scratch.size()
	}
	return size
}

func (s *sessions) close() {
	s.mu.Lock()
	s.closed = true
	for _, sess := range s.byPID {
		sess.process.close()
	}
	s.mu.Unlock()
	s.ending.Wait()
}

// matchedDirs remembers the source directories whose files had the content that a result needs. Other steps mostly need
// the same ones. If such a file changes later, the client finds out itself.
type matchedDirs struct {
	mu   sync.Mutex
	dirs map[matchedDir]struct{}
}

type matchedDir struct {
	path   string
	digest entities.SHA256
}

func (m *matchedDirs) has(d matchedDir) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.dirs[d]
	return ok
}

func (m *matchedDirs) add(d matchedDir) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dirs == nil || len(m.dirs) >= maxMatchedDirs {
		m.dirs = make(map[matchedDir]struct{})
	}
	m.dirs[d] = struct{}{}
}
