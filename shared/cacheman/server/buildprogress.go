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
	"sync"
	"time"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/metrics"
)

// buildRunMissedIntervals is how many report intervals a ninja run may miss before
// cacheman drops it as ended.
const buildRunMissedIntervals = 3

type buildRun struct {
	req        protocol.PushBuildProgressReq
	receivedAt time.Time
}

// buildRuns keeps the last progress report of each ninja run on the node.
type buildRuns struct {
	runsGauge   metrics.Gauge
	stallGauge  metrics.Gauge
	checksGauge metrics.Gauge

	mu   sync.Mutex
	runs map[string]buildRun
}

func (c *CacheMan) recordBuildProgress(req *protocol.PushBuildProgressReq, now time.Time) {
	b := &c.buildRuns
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.runs == nil {
		b.runs = make(map[string]buildRun)
	}
	b.runs[req.RunID] = buildRun{req: *req, receivedAt: now}
	c.setBuildProgressGaugesLocked(now)
}

func (c *CacheMan) setBuildProgressGauges(now time.Time) {
	c.buildRuns.mu.Lock()
	defer c.buildRuns.mu.Unlock()
	c.setBuildProgressGaugesLocked(now)
}

// setBuildProgressGaugesLocked drops the runs that stopped reporting and sets the gauges
// from the others. A run is idle when none of its builders runs a step, and the stall of a
// class is the longest time any of its runs has gone without progress.
func (c *CacheMan) setBuildProgressGaugesLocked(now time.Time) {
	b := &c.buildRuns
	var stallIdle, stallBusy float64
	var prepare, lookup, clean int64
	for id, run := range b.runs {
		age := now.Sub(run.receivedAt)
		interval := time.Duration(run.req.IntervalSecs * float64(time.Second))
		if age > buildRunMissedIntervals*interval {
			c.printer.Printf("Forgot ninja run %s of build %s after %s without a report\n", id, run.req.BuildID, age.Round(time.Second))
			delete(b.runs, id)
			continue
		}
		stall := run.req.StallSecs + age.Seconds()
		if run.req.BuildersBusy > 0 {
			stallBusy = max(stallBusy, stall)
		} else {
			stallIdle = max(stallIdle, stall)
		}
		prepare += run.req.ChecksPrepare
		lookup += run.req.ChecksLookup
		clean += run.req.ChecksClean
	}
	b.runsGauge.Set(float64(len(b.runs)))
	b.stallGauge.Set(stallIdle, "idle")
	b.stallGauge.Set(stallBusy, "busy")
	b.checksGauge.Set(float64(prepare), "prepare")
	b.checksGauge.Set(float64(lookup), "lookup")
	b.checksGauge.Set(float64(clean), "clean")
}
