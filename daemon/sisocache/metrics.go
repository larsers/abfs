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
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/google/abfs/filesystem"
)

const metricsScope = "github.com/google/abfs/daemon/sisocache"

// Why a result was not stored.
const (
	refusedNoEnvironment = "no_environment"
	refusedNoTapRecord   = "no_tap_record"
	refusedTap           = "tap"
	refusedNoResult      = "no_result"
	refusedMissingBlob   = "missing_blob"
	refusedMessage       = "message"
	refusedInputChanged  = "input_changed"
	refusedOutput        = "output"
	refusedNoTreeRoot    = "no_tree_root"
)

// Why a stored result was not returned.
const (
	droppedMissing    = "missing"
	droppedUnreadable = "unreadable"
	droppedExtraRead  = "extra_read"
	droppedSource     = "source"
	droppedHashPair   = "hash_pair"
	droppedOutput     = "output"
)

type serverMetrics struct {
	stored    metric.Int64Counter
	refused   metric.Int64Counter
	dropped   metric.Int64Counter
	refreshes metric.Int64Counter
	observed  metric.Registration
}

func newServerMetrics(sessions *sessions, tapRecords *filesystem.TapRecords) (*serverMetrics, error) {
	meter := otel.Meter(metricsScope)
	stored, err := meter.Int64Counter("abfs.mount.reapi.results_stored",
		metric.WithDescription("Results of build steps that the mount stored"))
	if err != nil {
		return nil, err
	}
	refused, err := meter.Int64Counter("abfs.mount.reapi.results_refused",
		metric.WithDescription("Results of build steps that the mount did not store, by reason"))
	if err != nil {
		return nil, err
	}
	dropped, err := meter.Int64Counter("abfs.mount.reapi.results_dropped",
		metric.WithDescription("Stored results that a lookup did not return, by reason"))
	if err != nil {
		return nil, err
	}
	refreshes, err := meter.Int64Counter("abfs.mount.reapi.refreshes",
		metric.WithDescription("Lookups that asked the server because no result on the node matched"))
	if err != nil {
		return nil, err
	}
	scratchSize, err := meter.Int64ObservableGauge("abfs.mount.reapi.scratch_size", metric.WithUnit("By"),
		metric.WithDescription("Size of the uploads that the mount keeps on disk for the running clients"))
	if err != nil {
		return nil, err
	}
	tapRecordsDropped, err := meter.Int64ObservableCounter("abfs.mount.reapi.tap_records_dropped",
		metric.WithDescription("Records of what a build step read and wrote that the mount dropped because it had too many"))
	if err != nil {
		return nil, err
	}
	observed, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(scratchSize, sessions.scratchSize())
		o.ObserveInt64(tapRecordsDropped, tapRecords.Dropped())
		return nil
	}, scratchSize, tapRecordsDropped)
	if err != nil {
		return nil, err
	}
	return &serverMetrics{stored: stored, refused: refused, dropped: dropped, refreshes: refreshes, observed: observed}, nil
}

func reasonAttribute(reason string) metric.AddOption {
	return metric.WithAttributes(attribute.String("reason", reason))
}

func (m *serverMetrics) refuse(ctx context.Context, reason string) {
	m.refused.Add(ctx, 1, reasonAttribute(reason))
}

func (m *serverMetrics) drop(ctx context.Context, reason string) {
	m.dropped.Add(ctx, 1, reasonAttribute(reason))
}
