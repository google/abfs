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

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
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

// Telemetry holds the providers that Setup built.
type Telemetry struct {
	MeterProvider metric.MeterProvider

	shutdown func(context.Context) error
}

// Shutdown exports the remaining metrics and stops the exporters.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t.shutdown == nil {
		return nil
	}
	return t.shutdown(ctx)
}

// Setup builds the meter provider described by cfg and the environment, and
// sets it as the global meter provider. With metrics off it sets nothing.
func Setup(ctx context.Context, cfg Config) (*Telemetry, error) {
	off := &Telemetry{MeterProvider: noop.NewMeterProvider()}
	// The SDK does not read OTEL_SDK_DISABLED itself.
	if !cfg.Metrics || strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return off, nil
	}
	rc, err := readerConfigFromEnv(cfg.Daemon)
	if err != nil {
		return nil, err
	}
	if len(rc.exporters) == 0 {
		return off, nil
	}
	res, err := newResource(ctx, cfg)
	if err != nil {
		return nil, err
	}

	var t *Telemetry
	if cfg.Daemon {
		p, err := newMeterPipeline(ctx, res, rc)
		if err != nil {
			return nil, err
		}
		t = &Telemetry{MeterProvider: p.provider, shutdown: p.shutdown}
	} else {
		lazy := newLazyMeterProvider(func() (*meterPipeline, error) {
			return newMeterPipeline(context.Background(), res, rc)
		})
		t = &Telemetry{MeterProvider: lazy, shutdown: lazy.shutdown}
	}
	otel.SetMeterProvider(t.MeterProvider)
	return t, nil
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
