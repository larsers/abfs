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
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/google/abfs/cmd/abfs/server"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/metrics"
	"github.com/google/abfs/shared/metrics/otelmetrics"
	"github.com/google/abfs/shared/telemetry"
)

func main() {
	fl := pflag.NewFlagSet(os.Args[0], pflag.ExitOnError)
	fl.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Description: Start ABFS server for blobs, objects and map results.\n")
		fl.PrintDefaults()
		os.Exit(1)
	}

	serverCmd := server.NewStandaloneGCPServerCmd(root.NewRootCommand())
	serverCmd.RegisterFlags(fl)

	if err := fl.Parse(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "failed to parse flags: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tel := startTelemetry(ctx)
	serverCmd.SetTelemetryProvider(&cmd.TelemetryProvider{
		MeterProvider:  tel.MeterProvider,
		TracerProvider: tel.TracerProvider,
		ServerHandler:  tel.ServerHandler,
	})
	err := serverCmd.Run(ctx)
	// Up to 5 s of spacing from the last export, plus the export itself.
	flushCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := tel.Shutdown(flushCtx); err != nil {
		log.Printf("Failed to flush telemetry on exit: %v", err)
	}
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "server failed: %v\n", err)
		os.Exit(1)
	}
}

// startTelemetry turns on metrics when OTEL_METRICS_EXPORTER names an exporter
// other than none, and traces when OTEL_TRACES_EXPORTER does. This binary reads
// no instance config, so the variable takes the place of metrics-provider. A
// signal that fails to start stays off.
func startTelemetry(ctx context.Context) *telemetry.Telemetry {
	named, parseErr := telemetry.MetricsExporterNamed()
	tel, err := telemetry.Setup(ctx, telemetry.Config{
		Role:   telemetry.RoleServer,
		Daemon: true,
		// Setup reports a value it cannot parse and leaves metrics off.
		Metrics:        named || parseErr != nil,
		Attributes:     cmd.TelemetryAttributes(metrics.DefaultLabels()),
		RuntimeMetrics: true,
	})
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	for _, err := range errs {
		if err != nil {
			log.Printf("Warning: %v, continuing without that signal", err)
		}
	}
	if tel.MetricsOn() {
		// The facade records into the meter provider that Setup set as global.
		metrics.SetProvider(metrics.NewProvider(otelmetrics.ProviderName, true))
	}
	return tel
}
