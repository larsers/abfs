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

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

// The mount hashes the outputs of the step before it answers, which takes seconds for an image of some GB.
const tapRecordTimeout = 30 * time.Second

// stepID returns the ID of the step in the name of Siso's output file, tap-<ID>-<random>.json.
func stepID(tapOutput string) string {
	name, ok := strings.CutPrefix(filepath.Base(tapOutput), "tap-")
	if !ok {
		return ""
	}
	i := strings.LastIndex(name, "-")
	if i < 0 {
		return ""
	}
	return name[:i]
}

// outDirInMount makes outDir relative to the mount, whose root has another path inside of nsjail.
func outDirInMount(outDir string, roots ...string) string {
	if !filepath.IsAbs(outDir) {
		return outDir
	}
	for _, root := range roots {
		if rel, err := filepath.Rel(root, outDir); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return outDir
}

// hasREAPISocket reports whether the mount serves Siso. Only such a mount takes tap records.
func hasREAPISocket(mountPoint string) bool {
	_, err := os.Lstat(filepath.Join(mountPoint, entities.REAPISocketFileName))
	return err == nil
}

// sisoReads sends the result of a step to the mount and returns the reads that Siso should see. Without an answer, as
// from a mount that does not serve Siso, these are all reads, and so they are if Siso uses another cache than the mount. The step then only misses the cache, so nothing is
// printed, which Siso would take for output of the step.
func sisoReads(client *http.Client, id, outDir string, result *fs.TapCmdResolvedResult) map[string]bindcas.CASBackendStat {
	if id == "" || result.ExitCode != 0 {
		return result.Reads
	}
	var resp filesystem.TapRecordResponse
	if err := postJSON(client, "http://unix/mnt/tap-record", newTapRecordInput(id, outDir, result), &resp); err != nil || resp.All {
		return result.Reads
	}
	reads := make(map[string]bindcas.CASBackendStat, len(resp.Reads))
	for _, p := range resp.Reads {
		if stat, ok := result.Reads[p]; ok {
			reads[p] = stat
		}
	}
	return reads
}

func newTapRecordInput(id, outDir string, result *fs.TapCmdResolvedResult) *filesystem.TapRecordInput {
	input := &filesystem.TapRecordInput{
		ID:        id,
		OutDir:    outDir,
		StartTime: result.StartTime,
		Reads:     make([]filesystem.TapRecordRead, 0, len(result.TapReads)),
		Writes:    make([]filesystem.TapRecordWrite, 0, len(result.Writes)),
		Deletes:   make([]string, 0, len(result.Deletes)),
	}
	for p, read := range result.TapReads {
		input.Reads = append(input.Reads, filesystem.TapRecordRead{
			Path:        p,
			Kind:        read.Kind,
			Mode:        read.Mode,
			Hash:        gitHash(&read.BackendStat),
			Size:        read.Size,
			IsARI:       read.IsARI,
			Dirty:       read.Dirty,
			Changed:     read.Changed,
			ModeUnknown: read.ModeUnknown,
			LaterDirty:  read.LaterDirty,
		})
	}
	for p, stat := range result.Writes {
		input.Writes = append(input.Writes, filesystem.TapRecordWrite{Path: p, Mode: stat.Mode, Hash: gitHash(&stat), Size: stat.Size})
	}
	for p := range result.Deletes {
		input.Deletes = append(input.Deletes, p)
	}
	return input
}

func gitHash(stat *bindcas.CASBackendStat) entities.Hash {
	if stat.IsARI || stat.Hash == nil {
		return entities.ZeroHash
	}
	return bindcas.ABFSHash(stat.Hash)
}
