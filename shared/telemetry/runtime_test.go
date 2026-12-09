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

package telemetry

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type runtimeMetric struct {
	unit      string
	monotonic bool
	attrs     []attribute.Key
}

// runtimeMetrics are the go.* metrics that runtime.Start reports when no
// opt-in metric is listed in OTEL_GO_X_RUNTIME_METRICS_OPTIN.
var runtimeMetrics = map[string]runtimeMetric{
	"go.memory.used":        {unit: "By", attrs: []attribute.Key{"go.memory.type"}},
	"go.memory.limit":       {unit: "By"},
	"go.memory.allocated":   {unit: "By", monotonic: true},
	"go.memory.allocations": {unit: "{allocation}", monotonic: true},
	"go.memory.gc.goal":     {unit: "By"},
	"go.goroutine.count":    {unit: "{goroutine}"},
	"go.processor.limit":    {unit: "{thread}"},
	"go.config.gogc":        {unit: "%"},
}

func TestStartRuntimeMetrics(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	// go.memory.limit is reported only when a limit is set.
	prevLimit := debug.SetMemoryLimit(1 << 40)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })
	provider, reader := newViewsTestProvider(t)

	require.NoError(startRuntimeMetrics(provider), "error from startRuntimeMetrics")
	var rm metricdata.ResourceMetrics
	require.NoError(reader.Collect(context.Background(), &rm), "error collecting")

	got := make(map[string]runtimeMetric)
	for _, sm := range rm.ScopeMetrics {
		require.Equal(runtime.ScopeName, sm.Scope.Name, "scope")
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(ok, "%s is an int64 sum, not %T", m.Name, m.Data)
			require.NotEmpty(sum.DataPoints, "%s has no point", m.Name)
			keys := make(map[attribute.Key]bool)
			for _, dp := range sum.DataPoints {
				for _, kv := range dp.Attributes.ToSlice() {
					keys[kv.Key] = true
				}
			}
			var attrs []attribute.Key
			for k := range keys {
				attrs = append(attrs, k)
			}
			got[m.Name] = runtimeMetric{unit: m.Unit, monotonic: sum.IsMonotonic, attrs: attrs}
		}
	}
	require.Equal(runtimeMetrics, got)
}

// The Prometheus exporter gives the runtime metrics the names that
// doc/sysadmin/README.md lists.
func TestStartRuntimeMetrics_PrometheusNames(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	prevLimit := debug.SetMemoryLimit(1 << 40)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })
	reader, handler, err := newPrometheusReader()
	require.NoError(err, "error from newPrometheusReader")
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(provider.Shutdown(context.Background())) })

	require.NoError(startRuntimeMetrics(provider), "error from startRuntimeMetrics")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(http.StatusOK, rec.Code)

	var got []string
	for line := range strings.Lines(rec.Body.String()) {
		fields := strings.Fields(line)
		if len(fields) == 4 && fields[0] == "#" && fields[1] == "TYPE" && strings.HasPrefix(fields[2], "go_") {
			got = append(got, fields[2])
		}
	}
	require.ElementsMatch([]string{
		"go_memory_used_bytes",
		"go_memory_limit_bytes",
		"go_memory_allocated_bytes_total",
		"go_memory_allocations_total",
		"go_memory_gc_goal_bytes",
		"go_goroutine_count",
		"go_processor_limit",
		"go_config_gogc_percent",
	}, got)
	require.Contains(rec.Body.String(), "go_memory_type=", "go_memory_used_bytes has no go_memory_type label")
	require.NotContains(rec.Body.String(), "go_memory_detailed_type", "the detailed memory type is exported")
}

func TestSetup_RuntimeMetrics(t *testing.T) {
	clearOTelEnv(t)
	prevLimit := debug.SetMemoryLimit(1 << 40)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })
	daemon := Config{Role: RoleCacheman, Daemon: true, Metrics: true, RuntimeMetrics: true}
	tests := []struct {
		name     string
		cfg      Config
		exporter string
		disabled bool
		// holdPort makes the Prometheus listener fail to bind.
		holdPort bool
		wantLazy bool
		wantNoop bool
		want     bool
	}{
		{name: "Daemon", cfg: daemon, want: true},
		{name: "DaemonWithout", cfg: Config{Role: RoleCacheman, Daemon: true, Metrics: true}},
		{name: "MetricsOff", cfg: Config{Role: RoleCacheman, Daemon: true, RuntimeMetrics: true}, wantNoop: true},
		{name: "Command", cfg: Config{Metrics: true, RuntimeMetrics: true}, wantLazy: true},
		{name: "SDKDisabled", cfg: daemon, disabled: true, wantNoop: true},
		{name: "PrometheusListenFailure", cfg: daemon, exporter: "prometheus", holdPort: true, wantNoop: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalTracing(t)
			keepGlobalMeterProvider(t)
			c := newOTLPCollector(t, false)
			exporter := tt.exporter
			if exporter == "" {
				exporter = "otlp"
			}
			t.Setenv("OTEL_METRICS_EXPORTER", exporter)
			if tt.disabled {
				t.Setenv("OTEL_SDK_DISABLED", "true")
			}
			if tt.holdPort {
				held, err := net.Listen("tcp", "localhost:0")
				require.NoError(err, "error holding a port")
				t.Cleanup(func() { require.NoError(held.Close()) })
				host, port, err := net.SplitHostPort(held.Addr().String())
				require.NoError(err, "error splitting the held address")
				t.Setenv("OTEL_EXPORTER_PROMETHEUS_HOST", host)
				t.Setenv("OTEL_EXPORTER_PROMETHEUS_PORT", port)
				captureLog(t)
			}

			global := otel.GetMeterProvider()
			tel, err := Setup(context.Background(), tt.cfg)
			require.NoError(err, "error from Setup")
			require.Equal(!tt.wantNoop, tel.MetricsOn(), "MetricsOn")
			lazy, isLazy := tel.MeterProvider.(*lazyMeterProvider)
			require.Equal(tt.wantLazy, isLazy, "lazy meter provider")
			if isLazy {
				require.Nil(lazy.pipeline, "runtime metrics built the pipeline of a command")
			}
			if tt.wantNoop {
				require.IsType(noop.MeterProvider{}, tel.MeterProvider)
				require.Equal(global, otel.GetMeterProvider(), "metrics off sets no global meter provider")
			} else {
				require.Equal(tel.MeterProvider, otel.GetMeterProvider(), "metrics on sets the global meter provider")
			}
			require.NoError(tel.Shutdown(context.Background()), "error from Shutdown")

			if tt.wantNoop || tt.wantLazy {
				require.Zero(c.metrics.Load(), "metric exports")
			}
			exported := c.exportedMetrics(t)
			var got []string
			for name, attrs := range exported {
				require.False(attrs["go.memory.detailed_type"], "%s carries go.memory.detailed_type", name)
				if strings.HasPrefix(name, "go.") {
					got = append(got, name)
				}
			}
			if !tt.want {
				require.Empty(got, "runtime metrics exported")
				return
			}
			require.ElementsMatch(slices.Collect(maps.Keys(runtimeMetrics)), got)
			require.Equal(map[string]bool{"go.memory.type": true}, exported["go.memory.used"], "attributes of go.memory.used")
		})
	}
}
