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
	"sync"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/embedded"
	"go.opentelemetry.io/otel/metric/noop"
)

// lazyMeterProvider builds its pipeline at the first Meter call.
type lazyMeterProvider struct {
	embedded.MeterProvider

	build func() (*meterPipeline, error)

	mu       sync.Mutex
	done     bool // build ran or shutdown came first
	provider metric.MeterProvider
	pipeline *meterPipeline
}

var _ metric.MeterProvider = (*lazyMeterProvider)(nil)

func newLazyMeterProvider(build func() (*meterPipeline, error)) *lazyMeterProvider {
	return &lazyMeterProvider{build: build, provider: noop.NewMeterProvider()}
}

// Meter implements metric.MeterProvider.
func (l *lazyMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	l.mu.Lock()
	if !l.done {
		l.done = true
		p, err := l.build()
		if err != nil {
			log.Printf("Warning: metrics: %v, continuing without metrics", err)
		} else {
			l.pipeline = p
			l.provider = p.provider
		}
	}
	provider := l.provider
	l.mu.Unlock()
	return provider.Meter(name, opts...)
}

// shutdown shuts down the pipeline if Meter built one. Later Meter calls
// return no-op meters.
func (l *lazyMeterProvider) shutdown(ctx context.Context) error {
	l.mu.Lock()
	l.done = true
	p := l.pipeline
	l.pipeline = nil
	l.provider = noop.NewMeterProvider()
	l.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.shutdown(ctx)
}
