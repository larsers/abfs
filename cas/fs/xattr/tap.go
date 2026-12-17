// Copyright 2025 Google LLC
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

package xattr

import (
	"bytes"
	"errors"
	"fmt"
	iofs "io/fs"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/fs/tapping"
)

const (
	minimumChannel    = 1024
	channelMultiplier = 256
)

func calculateChannelCapacity() int {
	capacity := runtime.NumCPU() * channelMultiplier
	if capacity < minimumChannel {
		return minimumChannel
	}
	return capacity
}

func RunTap(cmd *exec.Cmd, hasher fs.Hasher, tapPath string, pidInfo func(int), eventHandler func(t *fs.TapFSEntry)) (*fs.TapInfo, error) {
	execStart := time.Now()

	if err := syscall.Setpgid(0, 0); err != nil {
		return nil, err
	}

	fd, err := unix.Open(tapPath, unix.O_RDWR|unix.O_TMPFILE|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open tmp file for dir %s (%w)", tapPath, err)
	}
	defer unix.Close(fd)

	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	// Spawn reading of tap data
	var wg sync.WaitGroup
	var decodeErr error
	wg.Add(2)

	// Dynamically scale channel capacity matching production behavior
	taps := make(chan *fs.TapFSEntry, calculateChannelCapacity())
	tapReader := tapping.TapReaderCreate(fd)

	go func() {
		defer wg.Done()
		defer close(taps)

		decodeErr = tapping.TapDecode(tapReader, hasher, taps)
	}()

	go func() {
		defer wg.Done()
		defer func() {
			// Drain taps in case of panic
			for range taps {
			}
		}()

		for t := range taps {
			eventHandler(t)
		}
	}()

	var startTime time.Time
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts); err == nil {
		startTime = time.Unix(ts.Unix())
	}

	var exitErr *exec.ExitError
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if pidInfo != nil {
		pidInfo(cmd.Process.Pid)
	}
	if err := cmd.Wait(); err != nil && !errors.As(err, &exitErr) {
		return nil, err
	}

	info := &fs.TapInfo{
		Pid:       cmd.Process.Pid,
		ExitCode:  cmd.ProcessState.ExitCode(),
		Rusage:    cmd.ProcessState.SysUsage().(*syscall.Rusage),
		Timestamp: execStart,
		StartTime: startTime,
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
	}

	// Tell kernel tap driver we are finished and check ioctl result
	if err := tapReader.CmdDone(); err != nil {
		return nil, fmt.Errorf("tap reader handshake failed: %w", err)
	}

	wg.Wait()
	if decodeErr != nil {
		return nil, decodeErr
	}

	info.RunDuration = time.Since(execStart).Seconds()
	return info, nil
}

func RunTapCmd(cmd *exec.Cmd, hasher fs.Hasher, tapPath string, pidInfo func(int)) (*fs.TapCmdResult, error) {
	tapResult := &fs.TapCmdResult{}

	eventHandler := func(t *fs.TapFSEntry) {
		tapResult.TapEntries = append(tapResult.TapEntries, t)
	}

	info, err := RunTap(cmd, hasher, tapPath, pidInfo, eventHandler)
	if err != nil {
		return nil, err
	}
	tapResult.TapInfo = *info
	return tapResult, nil
}

// tapReads collects what a command read before it wrote the path itself.
type tapReads struct {
	reads  map[string]*fs.TapRead
	writes map[string]struct{}
}

func (r *tapReads) process(t *fs.TapFSEntry) {
	switch t.Type {
	case fs.TapFSOpenRead, fs.TapFSSymlinkRead:
		r.add(t.Path, t, fs.TapReadContent)
	case fs.TapFSReadDir:
		r.add(t.Path, t, fs.TapReadListing)
	case fs.TapFSStat:
		r.add(t.Path, t, fs.TapReadAttributes)
	case fs.TapFSLink:
		r.add(t.AuxPath, t, fs.TapReadContent)
		r.writes[t.Path] = struct{}{}
	case fs.TapFSRename:
		r.rename(t)
	case fs.TapFSAttrChange:
		if t.Mode.IsDir() {
			r.add(t.Path, t, fs.TapReadAttributes)
			return
		}
		r.add(t.Path, t, fs.TapReadContent)
		r.writes[t.Path] = struct{}{}
	case fs.TapFSMkdir, fs.TapFSSymlink, fs.TapFSOpenWrite, fs.TapFSUnlink:
		r.writes[t.Path] = struct{}{}
	}
}

func (r *tapReads) add(path string, t *fs.TapFSEntry, kind fs.TapReadKind) {
	if _, ok := r.writes[path]; ok {
		return
	}
	read, ok := r.reads[path]
	if ok && !read.Dirty && t.Dirty {
		read.LaterDirty = true
	}
	if ok && kind == fs.TapReadAttributes {
		switch read.Kind {
		case fs.TapReadAttributes:
			read.Changed = read.Changed || attributesDiffer(read, t)
		case fs.TapReadContent:
			read.Changed = read.Changed || contentDiffers(read, t)
		case fs.TapReadListing:
			read.Changed = read.Changed || !t.Mode.IsDir()
		}
		return
	}
	if !ok || read.Kind == fs.TapReadAttributes {
		content := &fs.TapRead{
			BackendStat: fs.BackendStat{IsARI: t.IsARI, ARI: t.ARI, Hash: t.Hash, Mode: t.Mode, Size: t.Size},
			Kind:        kind,
			Dirty:       t.Dirty,
			ModeUnknown: !ok && t.Type == fs.TapFSAttrChange && kind == fs.TapReadContent,
		}
		if ok && kind == fs.TapReadListing {
			content.Changed = read.Changed || !read.Mode.IsDir()
		}
		if ok && kind == fs.TapReadContent {
			content.Changed = read.Changed || contentDiffers(read, t)
			content.Mode = read.Mode
			// The mount checks that a dirty file did not change since the command started, so also not between the two.
			content.Dirty = read.Dirty || t.Dirty
		}
		// The mark stays, unless the new read has local changes itself, which the mount checks in another way.
		content.LaterDirty = ok && read.LaterDirty && !content.Dirty
		r.reads[path] = content
		return
	}
	if contentDiffers(read, t) {
		read.Changed = true
	}
}

// contentDiffers reports whether t shows another state than read. It compares the mode only if one of them is dirty,
// because the content is not in the event then. A snapshot by anyone gives a dirty file its hash, and reading a file
// through a shared mapping makes it dirty, so neither shows a change.
func contentDiffers(read *fs.TapRead, t *fs.TapFSEntry) bool {
	// The event of a change has the new mode. Changes of the mode of a directory do not count as writes of the command.
	if t.Type != fs.TapFSAttrChange && t.Mode != read.Mode && !(t.Mode.IsDir() && read.Mode.IsDir()) {
		return true
	}
	if read.Dirty || t.Dirty {
		return false
	}
	return t.IsARI != read.IsARI || t.ARI != read.ARI || !read.Hash.Equals(t.Hash) || t.Mode.IsRegular() && t.Size != read.Size
}

// attributesDiffer compares the target of a symlink in place of its size, which is only known for sure once it is loaded.
// The size of a dirty file is not in the event.
func attributesDiffer(read *fs.TapRead, t *fs.TapFSEntry) bool {
	switch {
	case t.Mode != read.Mode:
		return true
	case read.Dirty || t.Dirty:
		return false
	case t.Mode&iofs.ModeSymlink != 0:
		return !read.Hash.Equals(t.Hash)
	}
	return t.Mode.IsRegular() && t.Size != read.Size
}

// rename counts as a read of the source, because its content ends up in the result.
func (r *tapReads) rename(t *fs.TapFSEntry) {
	source := *t
	if t.Mode.IsDir() {
		// The event does not tell what is in the directory.
		source.Dirty = true
	}
	r.add(t.AuxPath, &source, fs.TapReadContent)
	r.writes[t.Path] = struct{}{}

	if !t.Mode.IsDir() {
		return
	}
	var moved []string
	for path := range r.writes {
		if below, ok := strings.CutPrefix(path, t.AuxPath+"/"); ok {
			moved = append(moved, t.Path+"/"+below)
		}
	}
	for _, path := range moved {
		r.writes[path] = struct{}{}
	}
}

// resolveHandler returns an event handler that adds reads and deletes to out
// and tracks the written paths in tracker.
func resolveHandler(out *fs.TapCmdResolvedResult, tracker *fs.TapTrack) func(t *fs.TapFSEntry) {
	filterMap := make(map[string]struct{})
	reads := &tapReads{reads: out.TapReads, writes: make(map[string]struct{})}

	updateRead := func(t *fs.TapFSEntry) {
		// Check if path already exists as a write
		if _, filter := filterMap[t.Path]; filter {
			return
		}
		// Add to read path
		out.Reads[t.Path] = fs.BackendStat{
			IsARI: t.IsARI,
			ARI:   t.ARI,
			Hash:  t.Hash,
			Mode:  t.Mode,
			Size:  t.Size,
		}
	}
	updateWrite := func(t *fs.TapFSEntry) {
		filterMap[t.Path] = struct{}{}
		tracker.Add(t.Path, t.Mode)
	}
	removeWrite := func(path string) {
		tracker.Remove(path)
	}
	updateDelete := func(path string) {
		tracker.Remove(path)
		filterMap[path] = struct{}{}
		out.Deletes[path] = struct{}{}
	}

	return func(t *fs.TapFSEntry) {
		reads.process(t)
		switch t.Type {
		// Read events
		case fs.TapFSOpenRead, fs.TapFSStat, fs.TapFSSymlinkRead, fs.TapFSReadDir:
			updateRead(t)
		case fs.TapFSMkdir, fs.TapFSOpenWrite, fs.TapFSSymlink:
			// Add write data
			updateWrite(t)
		case fs.TapFSUnlink:
			// Remove any write record we have and add to delete
			removeWrite(t.Path)
			updateDelete(t.Path)
		case fs.TapFSRename:
			// Add delete and write record
			tracker.Rename(t.AuxPath, t.Path, t.Mode)
			filterMap[t.AuxPath] = struct{}{}
			filterMap[t.Path] = struct{}{}
			out.Deletes[t.AuxPath] = struct{}{}
		case fs.TapFSLink:
			// The hash and mode are those of the source, AuxPath
			source := *t
			source.Path = t.AuxPath
			updateRead(&source)
			updateWrite(t)

		case fs.TapFSAttrChange:
			// Add a read record and a write record
			updateRead(t)
			updateWrite(t)
		}
	}
}

func RunTapCmdResolved(cmd *exec.Cmd, casfs fs.FS, hasher fs.Hasher, tapPath string, pidInfo func(int)) (*fs.TapCmdResolvedResult, error) {
	out := fs.NewTapCmdResolvedResult()
	tracker := fs.NewTapTrack()

	info, err := RunTap(cmd, hasher, tapPath, pidInfo, resolveHandler(out, tracker))
	if err != nil {
		return nil, err
	}
	hashStart := time.Now()

	// Hash write data by walking the tree
	walkFunc := func(path string, mode iofs.FileMode) error {
		if mode.IsDir() {
			// Don't hash directories, just add to write list
			out.Writes[path] = fs.BackendStat{
				Mode: mode,
				Hash: hasher.EmptyDirHash(),
			}
		} else {
		retry:
			bs, err := casfs.BackendStat(filepath.Join(casfs.MountPath(), path))
			if err != nil {
				if err == syscall.EINTR {
					goto retry
				}
				return err
			}
			out.Writes[path] = *bs
		}
		return nil
	}

	if err := tracker.Walk(walkFunc); err != nil {
		return nil, err
	}
	info.HashDuration = time.Since(hashStart).Seconds()
	out.TapInfo = *info
	return out, nil
}
