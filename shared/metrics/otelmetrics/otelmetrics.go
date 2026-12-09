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

// Package otelmetrics registers a shared/metrics provider that records on the
// global OpenTelemetry meter provider.
package otelmetrics

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/google/abfs/shared/metrics"
)

const (
	// ProviderName is the metrics-provider config value that selects this backend.
	ProviderName = "otel"
	// CardinalityLimit is the most attribute sets per instrument, in the SDK
	// that shared/telemetry sets up and in the caches here.
	CardinalityLimit = 2000
	scopeName        = "github.com/google/abfs/shared/metrics/otelmetrics"
)

// overflowSet is the set the SDK records under past CardinalityLimit.
var overflowSet = attribute.NewSet(attribute.Bool("otel.metric.overflow", true))

func init() {
	metrics.Register(ProviderName, newProvider)
}

func newProvider(enabled bool) metrics.Provider {
	if !enabled {
		return metrics.NewNoopProvider()
	}
	return metrics.WrapBackend(newBackend(otel.GetMeterProvider()))
}

type backend struct {
	meter metric.Meter
}

var _ metrics.Backend = (*backend)(nil)

func newBackend(mp metric.MeterProvider) *backend {
	return &backend{meter: mp.Meter(scopeName)}
}

// labelSets turns positional label values into attribute sets and caches up
// to CardinalityLimit of them.
type labelSets struct {
	labels []string
	sets   sync.Map
	size   atomic.Int32
}

func (l *labelSets) get(labelValues []string) attribute.Set {
	key := strings.Join(labelValues, "\x00")
	if set, ok := l.sets.Load(key); ok {
		return set.(attribute.Set)
	}
	kvs := make([]attribute.KeyValue, len(l.labels))
	for i, label := range l.labels {
		var v string
		if i < len(labelValues) {
			v = labelValues[i]
		}
		kvs[i] = attribute.String(label, v)
	}
	set := attribute.NewSet(kvs...)
	if l.size.Add(1) > CardinalityLimit {
		l.size.Add(-1)
		return set
	}
	if _, loaded := l.sets.LoadOrStore(key, set); loaded {
		l.size.Add(-1)
	}
	return set
}

type counter struct {
	labelSets
	inst metric.Float64Counter
}

func (c *counter) Inc(labelValues ...string) {
	c.Add(1, labelValues...)
}

func (c *counter) Add(val float64, labelValues ...string) {
	c.inst.Add(context.Background(), val, metric.WithAttributeSet(c.get(labelValues)))
}

type histogram struct {
	labelSets
	inst metric.Float64Histogram
}

func (h *histogram) Observe(val float64, labelValues ...string) {
	h.inst.Record(context.Background(), val, metric.WithAttributeSet(h.get(labelValues)))
}

// gauge keeps the current value per label set, since shared/metrics gauges
// support both Set and Add, and reports it when the reader collects.
type gauge struct {
	labelSets
	mu     sync.Mutex
	values map[attribute.Distinct]*gaugeValue
}

type gaugeValue struct {
	set   attribute.Set
	value float64
}

func (g *gauge) update(labelValues []string, f func(float64) float64) {
	set := g.get(labelValues)
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.values[set.Equivalent()]
	// The SDK keeps CardinalityLimit-1 sets plus its own overflow set, so
	// stopping one set earlier keeps it from merging others into this one.
	if !ok && len(g.values) >= CardinalityLimit-2 {
		set = overflowSet
		v, ok = g.values[set.Equivalent()]
	}
	if !ok {
		v = &gaugeValue{set: set}
		g.values[set.Equivalent()] = v
	}
	v.value = f(v.value)
}

func (g *gauge) Set(val float64, labelValues ...string) {
	g.update(labelValues, func(float64) float64 { return val })
}

func (g *gauge) Add(val float64, labelValues ...string) {
	g.update(labelValues, func(old float64) float64 { return old + val })
}

func (g *gauge) observe(_ context.Context, o metric.Float64Observer) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, v := range g.values {
		o.Observe(v.value, metric.WithAttributeSet(v.set))
	}
	return nil
}

// NewCounter implements metrics.Backend.
func (b *backend) NewCounter(name, help string, labels []string) metrics.Counter {
	inst, err := b.meter.Float64Counter(name, metric.WithDescription(help))
	if err != nil {
		log.Printf("Warning: metrics: failed to create counter %q: %v", name, err)
	}
	return &counter{labelSets: labelSets{labels: labels}, inst: inst}
}

// NewGauge implements metrics.Backend.
func (b *backend) NewGauge(name, help string, labels []string) metrics.Gauge {
	g := &gauge{labelSets: labelSets{labels: labels}, values: make(map[attribute.Distinct]*gaugeValue)}
	if _, err := b.meter.Float64ObservableGauge(name, metric.WithDescription(help), metric.WithFloat64Callback(g.observe)); err != nil {
		log.Printf("Warning: metrics: failed to create gauge %q: %v", name, err)
	}
	return g
}

// NewHistogram implements metrics.Backend.
func (b *backend) NewHistogram(name, help string, buckets []float64, labels []string) metrics.Histogram {
	opts := []metric.Float64HistogramOption{metric.WithDescription(help)}
	if len(buckets) > 0 {
		opts = append(opts, metric.WithExplicitBucketBoundaries(buckets...))
	}
	inst, err := b.meter.Float64Histogram(name, opts...)
	if err != nil {
		log.Printf("Warning: metrics: failed to create histogram %q: %v", name, err)
	}
	return &histogram{labelSets: labelSets{labels: labels}, inst: inst}
}

// Push implements metrics.Backend. The readers export on their own schedule.
func (b *backend) Push(context.Context) error {
	return nil
}

// Close implements metrics.Backend. shared/telemetry shuts the provider down.
func (b *backend) Close(context.Context) error {
	return nil
}
