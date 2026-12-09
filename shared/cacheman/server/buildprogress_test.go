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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/instance"
)

type buildProgressFakes struct {
	runs, stall, checks *fakeMetric
}

func newBuildProgressCacheMan(enabled bool) (*CacheMan, *buildProgressFakes) {
	f := &buildProgressFakes{runs: newFakeMetric(), stall: newFakeMetric(), checks: newFakeMetric()}
	c := &CacheMan{
		printer: new(DefaultPrinter),
		config:  &instance.Config{RecordClientMetrics: true},
		buildRuns: buildRuns{
			runsGauge:   f.runs,
			stallGauge:  f.stall,
			checksGauge: f.checks,
		},
	}
	c.recordMetrics.Store(enabled)
	return c, f
}

// lastValues returns the last value set for each label value.
func lastValues(m *fakeMetric) map[string]float64 {
	last := make(map[string]float64)
	for k, v := range m.get() {
		last[k] = v[len(v)-1]
	}
	return last
}

func TestBuildRuns_Aggregate(t *testing.T) {
	c, f := newBuildProgressCacheMan(true)
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, StallSecs: 100, ChecksPrepare: 1, ChecksLookup: 2}, t0)
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "b", IntervalSecs: 15, StallSecs: 50, ChecksPrepare: 3}, t0.Add(10*time.Second))
	require.Equal(t, map[string]float64{"": 2}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 110, "busy": 0}, lastValues(f.stall))

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "c", IntervalSecs: 15, StallSecs: 20, BuildersBusy: 2, ChecksLookup: 4, ChecksClean: 5}, t0.Add(10*time.Second))
	require.Equal(t, map[string]float64{"": 3}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 110, "busy": 20}, lastValues(f.stall))
	require.Equal(t, map[string]float64{"prepare": 4, "lookup": 6, "clean": 5}, lastValues(f.checks))

	// A new report of a run replaces its previous one.
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, BuildersBusy: 1}, t0.Add(15*time.Second))
	require.Equal(t, map[string]float64{"": 3}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 55, "busy": 25}, lastValues(f.stall))
	require.Equal(t, map[string]float64{"prepare": 3, "lookup": 4, "clean": 5}, lastValues(f.checks))
}

func TestBuildRuns_Expire(t *testing.T) {
	c, f := newBuildProgressCacheMan(true)
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, StallSecs: 700, ChecksLookup: 1}, t0)
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "b", IntervalSecs: 15, BuildersBusy: 1}, t0.Add(30*time.Second))

	c.setBuildProgressGauges(t0.Add(44 * time.Second))
	require.Equal(t, map[string]float64{"": 2}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 744, "busy": 14}, lastValues(f.stall))

	// a is kept until it has missed 3 intervals.
	c.setBuildProgressGauges(t0.Add(45 * time.Second))
	require.Equal(t, map[string]float64{"": 2}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 745, "busy": 15}, lastValues(f.stall))

	// a missed 3 intervals, b missed one.
	c.setBuildProgressGauges(t0.Add(46 * time.Second))
	require.Equal(t, map[string]float64{"": 1}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 0, "busy": 16}, lastValues(f.stall))
	require.Equal(t, map[string]float64{"prepare": 0, "lookup": 0, "clean": 0}, lastValues(f.checks))

	c.setBuildProgressGauges(t0.Add(80 * time.Second))
	require.Equal(t, map[string]float64{"": 0}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"idle": 0, "busy": 0}, lastValues(f.stall))
}

func TestSetPeriodicGauges(t *testing.T) {
	c, f := newBuildProgressCacheMan(true)
	c.index = &EmptyIndex{}
	c.memGauge = newFakeMetric()
	c.cacheSizeGauge = newFakeMetric()
	c.evictionGauge = newFakeMetric()
	c.serverRPCAgeGauge = newFakeMetric()
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, StallSecs: 5, ChecksLookup: 1}, t0)
	c.setPeriodicGauges(t0.Add(10 * time.Second))
	require.Equal(t, map[string]float64{"idle": 15, "busy": 0}, lastValues(f.stall))

	c.setPeriodicGauges(t0.Add(46 * time.Second))
	require.Equal(t, map[string]float64{"": 0}, lastValues(f.runs))
	require.Equal(t, map[string]float64{"prepare": 0, "lookup": 0, "clean": 0}, lastValues(f.checks))
}

func TestHandlePushBuildProgress(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
	}{
		{name: "metrics on at start", enabled: true},
		// The config has metrics on, but cacheman started with them off.
		{name: "metrics off at start", enabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, f := newBuildProgressCacheMan(tt.enabled)
			w := httptest.NewRecorder()
			body := `{"RunID": "a", "BuildID": "b", "IntervalSecs": 15, "StallSecs": 3, "ChecksPrepare": 1}`
			r := httptest.NewRequest(http.MethodPost, "/push-build-progress", strings.NewReader(body))
			c.httpHandler().ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var resp protocol.PushBuildProgressResp
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, tt.enabled, resp.Enabled)
			if !tt.enabled {
				require.Empty(t, f.runs.get())
				require.Empty(t, f.stall.get())
				require.Empty(t, f.checks.get())
				return
			}
			require.Equal(t, map[string]float64{"": 1}, lastValues(f.runs))
			require.Equal(t, map[string]float64{"prepare": 1, "lookup": 0, "clean": 0}, lastValues(f.checks))
			require.InDelta(t, 3.0, lastValues(f.stall)["idle"], 1)
		})
	}
}
