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
	"log"
	"sync/atomic"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Some backends reject a point written less than 5 s after the previous point
// of the same series, also when it comes through a collector.
const minPointSpacing = 5 * time.Second

type finalExportKey struct{}

// spacedExporter spaces the final export at shutdown from the last periodic one.
type spacedExporter struct {
	sdkmetric.Exporter
	spacing    time.Duration
	now        func() time.Time
	after      func(time.Duration) <-chan time.Time
	cumulative bool

	// sem guards the fields below and is held for a whole export, as a channel
	// so that the shutdown wait can end with ctx.
	sem     chan struct{}
	last    time.Time
	closing bool
	finalAt time.Time

	unknown atomic.Bool
	skipped atomic.Bool
}

var _ sdkmetric.Exporter = (*spacedExporter)(nil)

func newSpacedExporter(exporter sdkmetric.Exporter) *spacedExporter {
	return &spacedExporter{
		Exporter: exporter,
		spacing:  minPointSpacing,
		now:      time.Now,
		after:    time.After,
		cumulative: exporter.Temporality(sdkmetric.InstrumentKindCounter) == metricdata.CumulativeTemporality &&
			exporter.Temporality(sdkmetric.InstrumentKindHistogram) == metricdata.CumulativeTemporality,
		sem: make(chan struct{}, 1),
	}
}

func (e *spacedExporter) lock(ctx context.Context) bool {
	select {
	case e.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *spacedExporter) unlock() {
	<-e.sem
}

// waitForFinalExport returns the context to shut down with, once the final
// export is spaced from the last one or the wait would pass the deadline.
func (e *spacedExporter) waitForFinalExport(ctx context.Context) context.Context {
	final := context.WithValue(ctx, finalExportKey{}, true)
	for waits := 0; ; waits++ {
		if !e.lock(ctx) {
			e.unknown.Store(true)
			return final
		}
		e.closing = true
		e.finalAt = e.now()
		noExport := e.last.IsZero()
		wait := e.last.Add(e.spacing).Sub(e.finalAt)
		e.unlock()
		if noExport || wait <= 0 {
			return final
		}
		// Only a delta tick moves the reference during a wait. Wait once more
		// for it, not again: ticks at a 5 s interval would last to the deadline.
		if waits == 2 {
			return final
		}
		if deadline, ok := ctx.Deadline(); ok && deadline.Sub(e.finalAt) < wait {
			return final
		}
		select {
		case <-e.after(wait):
		case <-ctx.Done():
			return final
		}
	}
}

// Export implements sdkmetric.Exporter.
func (e *spacedExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	final := ctx.Value(finalExportKey{}) != nil
	if !e.lock(ctx) {
		if final {
			e.skipped.Store(true)
			return nil
		}
		return ctx.Err()
	}
	defer e.unlock()
	if final {
		// All batches of the collection compare with the same reference.
		if e.unknown.Load() || (!e.last.IsZero() && e.last.Add(e.spacing).After(e.finalAt)) {
			e.skipped.Store(true)
			return nil
		}
		return e.Exporter.Export(ctx, rm)
	}
	if e.closing && e.cumulative {
		// The final export carries the same cumulative values, and a tick sent
		// now would start the wait again.
		return nil
	}
	// Every attempt counts, since a failed or aborted request may still have
	// landed.
	e.last = e.now()
	return e.Exporter.Export(ctx, rm)
}

// Shutdown implements sdkmetric.Exporter.
func (e *spacedExporter) Shutdown(ctx context.Context) error {
	switch {
	case e.skipped.Load() && e.unknown.Load():
		log.Printf("Warning: metrics: an export in flight outlasted the shutdown deadline, skipped the final export")
	case e.skipped.Load():
		log.Printf("Warning: metrics: skipped the final export, it would have come less than %v after the previous one", e.spacing)
	}
	return e.Exporter.Shutdown(ctx)
}
