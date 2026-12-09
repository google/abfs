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

// Package telemetry sets up the OpenTelemetry SDK for an ABFS process from the
// OTEL_* environment variables.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/stats"
)

// Role is the kind of ABFS process, which names its service.
type Role int

// RoleCommand is a command that runs and exits, such as mount. The others are
// the daemons.
const (
	RoleCommand Role = iota
	RoleServer
	RoleGitPusher
	RoleCacheman
)

// Config describes the process that sets up telemetry.
type Config struct {
	Role Role
	// Daemon builds the metric pipeline in Setup. Otherwise it is built at the
	// first Meter call, so a command that records no metric starts no exporter.
	Daemon     bool
	Instance   string
	Metrics    bool
	Attributes []attribute.KeyValue
}

// Telemetry holds what Setup built. A nil handler is not needed.
type Telemetry struct {
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider
	ClientHandler  stats.Handler
	ServerHandler  stats.Handler

	shutdowns []func(context.Context) error
}

// Shutdown flushes the signals in parallel.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	errs := make([]error, len(t.shutdowns))
	var wg sync.WaitGroup
	for i, shutdown := range t.shutdowns {
		wg.Go(func() { errs[i] = shutdown(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Setup sets the global providers and propagator of the signals that are on.
// An error of one signal leaves it off: Setup returns the error together with
// the Telemetry of the other signal, or with the no-op one.
func Setup(ctx context.Context, cfg Config) (*Telemetry, error) {
	t := &Telemetry{MeterProvider: noop.NewMeterProvider(), TracerProvider: tracenoop.NewTracerProvider()}
	// The SDK does not read OTEL_SDK_DISABLED itself.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return t, nil
	}
	var errs []error
	var rc readerConfig
	metricsOn := cfg.Metrics
	if metricsOn {
		var err error
		rc, err = readerConfigFromEnv(cfg.Daemon)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to set up metrics: %w", err))
		}
		metricsOn = err == nil && len(rc.exporters) > 0
	}
	tc, err := tracerConfigFromEnv()
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to set up traces: %w", err))
	}
	tracesOn := err == nil && len(tc.exporters) > 0
	if !metricsOn && !tracesOn {
		return t, errors.Join(errs...)
	}
	res, err := newResource(ctx, cfg)
	if err != nil {
		if metricsOn {
			errs = append(errs, fmt.Errorf("failed to set up metrics: %w", err))
		}
		if tracesOn {
			errs = append(errs, fmt.Errorf("failed to set up traces: %w", err))
		}
		return t, errors.Join(errs...)
	}

	if tracesOn {
		tp, err := newTracerProvider(ctx, res, cfg.Role, tc)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to set up traces: %w", err))
			tracesOn = false
		} else {
			t.TracerProvider = tp
			t.shutdowns = append(t.shutdowns, tp.Shutdown)
		}
	}
	if metricsOn {
		if cfg.Daemon {
			p, err := newMeterPipeline(ctx, res, rc)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("failed to set up metrics: %w", err))
				metricsOn = false
			case len(p.readers.readers) == 0:
				// newReaders logged why each reader is missing.
				if err := p.shutdown(ctx); err != nil {
					errs = append(errs, fmt.Errorf("failed to set up metrics: %w", err))
				}
				metricsOn = false
			default:
				t.MeterProvider = p.provider
				t.shutdowns = append(t.shutdowns, p.shutdown)
			}
		} else {
			lazy := newLazyMeterProvider(func() (*meterPipeline, error) {
				return newMeterPipeline(context.Background(), res, rc)
			})
			t.MeterProvider = lazy
			t.shutdowns = append(t.shutdowns, lazy.shutdown)
		}
	}

	propagator := newPropagator()
	if metricsOn {
		otel.SetMeterProvider(t.MeterProvider)
	}
	if tracesOn {
		t.ClientHandler = newClientHandler(t.TracerProvider, propagator)
		otel.SetTracerProvider(t.TracerProvider)
		otel.SetTextMapPropagator(propagator)
	}
	if cfg.Role == RoleServer && (metricsOn || tracesOn) {
		t.ServerHandler = newServerHandler(t.TracerProvider, t.MeterProvider, propagator)
	}
	return t, errors.Join(errs...)
}

type meterPipeline struct {
	provider *sdkmetric.MeterProvider
	readers  *readers
}

func newMeterPipeline(ctx context.Context, res *resource.Resource, rc readerConfig) (*meterPipeline, error) {
	r, err := newReaders(ctx, rc)
	if err != nil {
		return nil, err
	}
	opts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithCardinalityLimit(CardinalityLimit),
	}
	for _, v := range views() {
		opts = append(opts, sdkmetric.WithView(v))
	}
	for _, reader := range r.readers {
		opts = append(opts, sdkmetric.WithReader(reader))
	}
	p := &meterPipeline{provider: sdkmetric.NewMeterProvider(opts...), readers: r}
	r.start()
	return p, nil
}

func (p *meterPipeline) shutdown(ctx context.Context) error {
	if p.readers.spaced != nil {
		ctx = p.readers.spaced.waitForFinalExport(ctx)
	}
	// Scrapes go on during the spacing wait, but must not reach a reader the
	// provider has shut down.
	var errs []error
	if err := p.readers.stopServers(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := p.provider.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("failed to shut down the meter provider: %w", err))
	}
	return errors.Join(errs...)
}
