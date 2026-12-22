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

package filesystem

import (
	"context"
	"errors"
	"fmt"
	iofs "io/fs"
	"log"
	"net"
	"path"
	"runtime"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/boundedcache"
	"github.com/google/abfs/shared/entities"
)

// These limit the memory for the records of steps whose results nobody stores. A record that goes too early costs the
// result of its step.
const (
	maxTapRecords     = 4096
	maxTapRecordPaths = 1 << 19
)

var errInvalidTapRecord = errors.New("invalid tap record")

// TapRecordInput is what one build step read and wrote. Paths start at the root of the mount.
type TapRecordInput struct {
	// ID names the step in later calls.
	ID string `json:"id"`
	// OutDir is the output directory of the build, relative to the mount.
	OutDir string `json:"outDir"`
	// StartTime is when the step started, by the clock that the kernel uses for file times.
	StartTime time.Time        `json:"startTime"`
	Reads     []TapRecordRead  `json:"reads"`
	Writes    []TapRecordWrite `json:"writes"`
	Deletes   []string         `json:"deletes"`
}

// TapRecordRead is the JSON form of fs.TapRead.
type TapRecordRead struct {
	Path        string         `json:"path"`
	Kind        fs.TapReadKind `json:"kind"`
	Mode        iofs.FileMode  `json:"mode"`
	Hash        entities.Hash  `json:"hash"`
	Size        int64          `json:"size"`
	IsARI       bool           `json:"isARI,omitempty"`
	Dirty       bool           `json:"dirty,omitempty"`
	Changed     bool           `json:"changed,omitempty"`
	ModeUnknown bool           `json:"modeUnknown,omitempty"`
	LaterDirty  bool           `json:"laterDirty,omitempty"`
}

// TapRecordWrite is the state of a written path after the step. The hash is zero if the path has none.
type TapRecordWrite struct {
	Path string        `json:"path"`
	Mode iofs.FileMode `json:"mode"`
	Hash entities.Hash `json:"hash"`
	Size int64         `json:"size"`
}

// TapRecordResponse lists the reads, as they were sent, that count as inputs of the step. With All, every read counts.
type TapRecordResponse struct {
	All   bool     `json:"all,omitempty"`
	Reads []string `json:"reads"`
}

// TapRecord is a checked TapRecordInput. Its paths are relative to the mount.
type TapRecord struct {
	// Refused is the reason why the result of the step must not be stored. It is empty if the result may be stored.
	Refused string
	OutDir  string
	// Reads are all reads that are not ignored, or nothing if the record is refused. Reads of attributes have a stat
	// mode, and only those of links have a hash. Directories of which only the existence counts have no hash either.
	Reads entities.Patch
	// Writes are the paths that exist after the step. Regular files have a hash pair.
	Writes entities.Patch
}

// TapRecords holds the records of steps until their results are stored.
type TapRecords struct {
	records *boundedcache.Cache[string, *TapRecord]

	mu        sync.Mutex
	hasClient func(pid int) bool
}

func NewTapRecords() *TapRecords {
	return &TapRecords{records: boundedcache.New[string, *TapRecord](maxTapRecords, maxTapRecordPaths)}
}

// Take returns the record of a step and forgets it.
func (t *TapRecords) Take(id string) (*TapRecord, bool) {
	return t.records.Remove(id)
}

// Dropped returns how many records went because there were too many.
func (t *TapRecords) Dropped() int64 {
	return t.records.Dropped()
}

func (t *TapRecords) DropAll() {
	t.records.Clear()
}

// SetClients tells which processes use the REAPI endpoint of the mount. hasClient gets the process that sent a record
// and reports whether it or one of its parents is such a client.
func (t *TapRecords) SetClients(hasClient func(pid int) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hasClient = hasClient
}

// HasClient reports whether a record from process pid belongs to a step of a client of the REAPI endpoint of the mount.
// Only such a client may leave out the reads that the mount checks for it. Any other one needs all reads for the cache
// that it uses.
func (t *TapRecords) HasClient(pid int) bool {
	t.mu.Lock()
	hasClient := t.hasClient
	t.mu.Unlock()
	return pid > 0 && hasClient != nil && hasClient(pid)
}

// Add keeps a record. Nobody takes the records of a build that does not store results, so the oldest ones go. A record of
// more than half of maxTapRecordPaths paths is kept as refused, so that it does not push out the records of other steps.
func (t *TapRecords) Add(id string, record *TapRecord) {
	cost := int64(len(record.Reads) + len(record.Writes))
	if cost > maxTapRecordPaths/2 {
		record = &TapRecord{Refused: fmt.Sprintf("the step read and wrote %d paths, more than %d", cost, maxTapRecordPaths/2)}
		cost = 1
	}
	t.records.Add(id, record, cost)
}

type peerKey struct{}

// ConnContext keeps the client process of a Unix socket in the context of the requests on the connection, for
// http.Server.ConnContext.
func ConnContext(ctx context.Context, conn net.Conn) context.Context {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || credErr != nil {
		return ctx
	}
	// A process in a namespace that the mount cannot see has ID 0.
	return context.WithValue(ctx, peerKey{}, int(cred.Pid))
}

// peerPID returns the client process of a request, or 0 if it is not known.
func peerPID(ctx context.Context) int {
	pid, _ := ctx.Value(peerKey{}).(int)
	return pid
}

func (m *CasfsMount) TapRecords() *TapRecords {
	return m.tapRecords
}

// AddTapRecord checks and keeps what a step read and wrote, and returns the reads that count as its inputs.
func (m *CasfsMount) AddTapRecord(ctx context.Context, input *TapRecordInput) (*TapRecordResponse, error) {
	if m.tapRecords == nil {
		return nil, errors.New("tap records need mount-reapi")
	}
	if input.ID == "" {
		return nil, fmt.Errorf("%w: id is required", errInvalidTapRecord)
	}

	record := &TapRecord{OutDir: input.OutDir}
	step := &tappedStep{
		mount:     m,
		outDir:    input.OutDir,
		startTime: input.StartTime,
		changed:   make(map[string]struct{}, len(input.Writes)+len(input.Deletes)),
		deleted:   make(map[string]struct{}, len(input.Deletes)),
		dirs:      make(map[string]struct{}),
	}
	for _, w := range input.Writes {
		p, err := step.addChange(w.Path)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errInvalidTapRecord, err)
		}
		record.Writes = append(record.Writes, &entities.PatchEntry{Path: p, Mode: entities.ModeToFileMode(w.Mode), Hash: w.Hash, Size: w.Size})
	}
	for _, d := range input.Deletes {
		p, err := step.addChange(d)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errInvalidTapRecord, err)
		}
		step.deleted[p] = struct{}{}
	}

	ignored := NewIgnoredPaths(input.OutDir, m.initConfig != nil && m.initConfig.IgnoreSoongEnvAvail)
	resp := &TapRecordResponse{Reads: make([]string, 0, len(input.Reads))}
	for _, r := range input.Reads {
		p, err := cleanRelativePath(r.Path)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errInvalidTapRecord, err)
		}
		if ignored.Match(p) {
			continue
		}
		if r.Kind != fs.TapReadAttributes {
			resp.Reads = append(resp.Reads, r.Path)
		}
		if record.Refused != "" {
			continue
		}
		read, err := step.resolveRead(p, &r)
		if err != nil {
			record.Refused = err.Error()
			record.Reads = nil
			continue
		}
		record.Reads = append(record.Reads, read)
	}

	m.makePairs(ctx, record.Writes)

	// The client did not wait for the answer, so it did not leave out any reads.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.tapRecords.Add(input.ID, record)
	return resp, nil
}

// makePairs makes the pairs of written files before the client asks for the files by SHA-256.
func (m *CasfsMount) makePairs(ctx context.Context, writes entities.Patch) {
	grp, ctx := errgroup.WithContext(ctx)
	grp.SetLimit(runtime.GOMAXPROCS(0))
	for _, w := range writes {
		if !w.Mode.IsFile() || w.Hash.IsZero() {
			continue
		}
		grp.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Without a pair the client uploads the file.
			if _, err := m.pairs.makeSized(ctx, w.Hash, w.Size); err != nil {
				log.Printf("Failed to make the hash pair of %s: %v", w.Path, err)
			}
			return nil
		})
	}
	_ = grp.Wait()
}

type tappedStep struct {
	mount     *CasfsMount
	outDir    string
	startTime time.Time
	// changed are the paths that the step wrote or deleted, deleted only the latter, dirs the directories that they are in.
	changed map[string]struct{}
	deleted map[string]struct{}
	dirs    map[string]struct{}
}

func (s *tappedStep) addChange(name string) (string, error) {
	p, err := cleanRelativePath(name)
	if err != nil {
		return "", err
	}
	s.changed[p] = struct{}{}
	s.dirs[path.Dir(p)] = struct{}{}
	return p, nil
}

// changedPath reports whether the step changed p or a directory above it.
func (s *tappedStep) changedPath(p string) bool {
	return isInOrBelow(p, s.changed)
}

// replacedPath reports whether the step changed p, or deleted or moved a directory above it.
func (s *tappedStep) replacedPath(p string) bool {
	_, ok := s.changed[p]
	return ok || isInOrBelow(p, s.deleted)
}

func isInOrBelow(p string, paths map[string]struct{}) bool {
	for ; p != "." && p != "/" && p != ""; p = path.Dir(p) {
		if _, ok := paths[p]; ok {
			return true
		}
	}
	return false
}

// resolveRead returns what another mount must have for the same read. It fails if that is not known for sure.
func (s *tappedStep) resolveRead(p string, r *TapRecordRead) (*entities.PatchEntry, error) {
	read := &entities.PatchEntry{Path: p, Mode: entities.ModeToFileMode(r.Mode)}
	switch r.Kind {
	case fs.TapReadAttributes:
		return s.resolveAttributes(read, r)

	case fs.TapReadListing:
		read.State = entities.PatchEntryStateDir
		if _, ok := s.dirs[p]; ok {
			read.State = entities.PatchEntryStateDirModified
			return read, nil
		}
		if IsUnstableListing(p, s.outDir) {
			return read, nil
		}
		if r.Changed || r.Hash.IsZero() {
			return nil, fmt.Errorf("directory %s changed while the step ran", p)
		}
		read.Hash = r.Hash
		return read, nil

	case fs.TapReadContent:
		read.Size = r.Size
		switch {
		case r.IsARI:
			return nil, fmt.Errorf("%s is a pointer to a file outside of ABFS", p)
		case r.Changed:
			return nil, fmt.Errorf("%s changed while the step ran", p)
		case r.ModeUnknown:
			return nil, fmt.Errorf("the mode of %s before the step changed it is not known", p)
		case r.Dirty:
			if s.changedPath(p) {
				return nil, fmt.Errorf("%s had local changes and the step changed it", p)
			}
			hash, size, err := s.unchangedContent(p)
			if err != nil {
				return nil, err
			}
			read.Hash, read.Size = hash, size
			return read, nil
		case r.LaterDirty && s.changedPath(p):
			// The file now does not tell whether someone else changed it before the step did.
			return nil, fmt.Errorf("%s got local changes while the step ran", p)
		case !read.Mode.IsFileOrSymlink() || r.Hash.IsZero():
			return nil, fmt.Errorf("%s has no known content", p)
		case !s.replacedPath(p):
			if err := s.checkContent(p, r.Hash); err != nil {
				return nil, err
			}
		}
		read.Hash = r.Hash
		return read, nil

	default:
		return nil, fmt.Errorf("unknown kind %d of read of %s", r.Kind, p)
	}
}

// resolveAttributes keeps the type, the executable bit and the size that the step saw. The size of a link is that of its
// target, which the hash stands for.
func (s *tappedStep) resolveAttributes(read *entities.PatchEntry, r *TapRecordRead) (*entities.PatchEntry, error) {
	if r.Changed {
		return nil, fmt.Errorf("attributes of %s changed while the step ran", read.Path)
	}
	isFile, isSymlink := read.Mode.IsFile(), read.Mode == entities.FileModeSymlink
	read.Mode.SetStat()
	switch {
	case isSymlink:
		// Links never have local changes: casfs stores the target when it makes them.
		if r.Hash.IsZero() {
			return nil, fmt.Errorf("link %s has no known target", read.Path)
		}
		read.Hash = r.Hash
	case !isFile:
	case r.LaterDirty:
		if s.changedPath(read.Path) {
			return nil, fmt.Errorf("%s got local changes while the step ran", read.Path)
		}
		if err := s.checkContent(read.Path, r.Hash); err != nil {
			return nil, err
		}
		read.Size = r.Size
	case !r.Dirty:
		read.Size = r.Size
	case s.changedPath(read.Path):
		return nil, fmt.Errorf("%s had local changes and the step changed it", read.Path)
	default:
		// The size is read before the times, so that they also show a change in between.
		fi, err := s.mount.casfs.Lstat(read.Path)
		if err != nil {
			return nil, fmt.Errorf("failed to stat %s: %w", read.Path, err)
		}
		if err := s.checkUnchanged(read.Path); err != nil {
			return nil, err
		}
		read.Size = fi.Size()
	}
	return read, nil
}

// unchangedContent returns the hash of a file with local changes, if it still has the content that the step read.
func (s *tappedStep) unchangedContent(p string) (entities.Hash, int64, error) {
	stat, err := s.mount.casfs.BackendStat(p)
	if err != nil {
		return entities.ZeroHash, 0, fmt.Errorf("failed to hash %s: %w", p, err)
	}
	if stat.IsARI || !stat.Mode.IsRegular() {
		return entities.ZeroHash, 0, fmt.Errorf("%s was replaced after the step started", p)
	}

	// The times are read after the hash, so that they also show a change in between.
	if err := s.checkUnchanged(p); err != nil {
		return entities.ZeroHash, 0, err
	}
	return bindcas.ABFSHash(stat.Hash), stat.Size, nil
}

// checkContent fails if a file that had no local changes when the step opened it has other content now, because the step
// could have read that. The times answer this with one call for most files, but they are also new if the file was first
// looked at during the step. Local changes are no reason to fail: casfs reports them for each file that was read through a
// shared mapping, as Java and Rust do. Only for such a file with new times, casfs has to hash the content here.
func (s *tappedStep) checkContent(p string, hash entities.Hash) error {
	if s.checkUnchanged(p) == nil {
		return nil
	}
	stat, err := s.mount.casfs.BackendStat(p)
	if err != nil {
		return fmt.Errorf("failed to read hash of %s: %w", p, err)
	}
	if stat.IsARI || bindcas.ABFSHash(stat.Hash) != hash {
		return fmt.Errorf("%s changed while the step ran", p)
	}
	return nil
}

// checkUnchanged fails if the file changed after the step started. The change time shows a file that was renamed to this
// path or got another modification time. Equal times can be a change in the same tick.
func (s *tappedStep) checkUnchanged(p string) error {
	fi, err := s.mount.casfs.Lstat(p)
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", p, err)
	}
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.ModTime().Before(s.startTime) || !time.Unix(sys.Ctim.Unix()).Before(s.startTime) {
		return fmt.Errorf("%s changed after the step started", p)
	}
	return nil
}
