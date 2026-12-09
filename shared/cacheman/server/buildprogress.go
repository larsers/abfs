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

package server

import (
	"math"
	"sync"
	"time"

	"github.com/google/abfs/shared/cacheman/protocol"
)

const buildRunMissedIntervals = 3

// maxClientDuration caps the durations a client sends so that they cannot overflow.
const maxClientDuration = 30 * 24 * time.Hour

type buildRun struct {
	req        protocol.PushBuildProgressReq
	receivedAt time.Time
}

type buildRuns struct {
	mu   sync.Mutex
	runs map[string]buildRun
}

// buildProgressState counts a run as idle when none of its builders runs a step.
type buildProgressState struct {
	runs          int64
	stallIdle     time.Duration
	stallBusy     time.Duration
	checksPrepare int64
	checksLookup  int64
	checksClean   int64
}

func (c *CacheMan) recordBuildProgress(req *protocol.PushBuildProgressReq, now time.Time) {
	b := &c.buildRuns
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.runs == nil {
		b.runs = make(map[string]buildRun)
	}
	b.runs[req.RunID] = buildRun{req: *req, receivedAt: now}
	// Also expire here, so the table stays small when nothing collects the metrics.
	c.expireBuildRunsLocked(now)
}

func (c *CacheMan) buildProgress(now time.Time) buildProgressState {
	b := &c.buildRuns
	b.mu.Lock()
	defer b.mu.Unlock()
	c.expireBuildRunsLocked(now)
	var s buildProgressState
	for _, run := range b.runs {
		stall := clientDuration(run.req.StallSecs) + now.Sub(run.receivedAt)
		if run.req.BuildersBusy > 0 {
			s.stallBusy = max(s.stallBusy, stall)
		} else {
			s.stallIdle = max(s.stallIdle, stall)
		}
		s.checksPrepare += run.req.ChecksPrepare
		s.checksLookup += run.req.ChecksLookup
		s.checksClean += run.req.ChecksClean
	}
	s.runs = int64(len(b.runs))
	return s
}

func (c *CacheMan) expireBuildRunsLocked(now time.Time) {
	b := &c.buildRuns
	for id, run := range b.runs {
		age := now.Sub(run.receivedAt)
		interval := clientDuration(run.req.IntervalSecs)
		if age > buildRunMissedIntervals*interval {
			c.printer.Printf("Forgot ninja run %s of build %s after %s without a report\n", id, run.req.BuildID, age.Round(time.Second))
			delete(b.runs, id)
		}
	}
}

func clientDuration(secs float64) time.Duration {
	switch {
	case math.IsNaN(secs) || secs <= 0:
		return 0
	case secs >= maxClientDuration.Seconds():
		return maxClientDuration
	}
	return time.Duration(secs * float64(time.Second))
}
