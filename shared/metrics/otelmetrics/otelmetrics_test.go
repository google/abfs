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

package otelmetrics

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	promexporter "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/google/abfs/shared/metrics"
)

func newTestBackend(t *testing.T) (*backend, *sdkmetric.ManualReader) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	return newBackend(provider), reader
}

func collect(t *testing.T, reader *sdkmetric.ManualReader, name string) metricdata.Aggregation {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm), "error collecting metrics")
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m.Data
			}
		}
	}
	t.Fatalf("metric %q not collected", name)
	return nil
}

func attrs(kvs ...string) attribute.Set {
	var list []attribute.KeyValue
	for i := 0; i < len(kvs); i += 2 {
		list = append(list, attribute.String(kvs[i], kvs[i+1]))
	}
	return attribute.NewSet(list...)
}

func key(kvs ...string) attribute.Distinct {
	set := attrs(kvs...)
	return set.Equivalent()
}

func TestBackend_Counter(t *testing.T) {
	require := require.New(t)
	b, reader := newTestBackend(t)

	c := b.NewCounter("requests_total", "Count of requests", []string{"method", "result"})
	c.Inc("Headers", "ok")
	c.Add(2, "Headers", "ok")
	c.Inc("Headers", "not_found")

	sum, ok := collect(t, reader, "requests_total").(metricdata.Sum[float64])
	require.True(ok, "counter is not a sum")
	require.True(sum.IsMonotonic)
	require.Equal(metricdata.CumulativeTemporality, sum.Temporality)
	got := map[attribute.Distinct]float64{}
	for _, dp := range sum.DataPoints {
		got[dp.Attributes.Equivalent()] = dp.Value
	}
	require.Equal(map[attribute.Distinct]float64{
		key("method", "Headers", "result", "ok"):        3,
		key("method", "Headers", "result", "not_found"): 1,
	}, got)
}

func TestBackend_Gauge(t *testing.T) {
	require := require.New(t)
	b, reader := newTestBackend(t)

	g := b.NewGauge("in_flight", "Count of requests in progress", []string{"method"})
	g.Set(5, "Headers")
	g.Add(-2, "Headers")
	g.Add(1, "GetObject")

	gauge, ok := collect(t, reader, "in_flight").(metricdata.Gauge[float64])
	require.True(ok, "gauge is not a gauge")
	got := map[attribute.Distinct]float64{}
	for _, dp := range gauge.DataPoints {
		got[dp.Attributes.Equivalent()] = dp.Value
	}
	require.Equal(map[attribute.Distinct]float64{
		key("method", "Headers"):   3,
		key("method", "GetObject"): 1,
	}, got)
}

func TestBackend_Histogram(t *testing.T) {
	require := require.New(t)
	b, reader := newTestBackend(t)

	h := b.NewHistogram("duration_seconds", "Duration in seconds", []float64{0.001, 0.01, 0.1}, []string{"method"})
	h.Observe(0.0005, "Headers")
	h.Observe(0.05, "Headers")

	hist, ok := collect(t, reader, "duration_seconds").(metricdata.Histogram[float64])
	require.True(ok, "histogram is not a histogram")
	require.Equal(metricdata.CumulativeTemporality, hist.Temporality)
	require.Len(hist.DataPoints, 1)
	dp := hist.DataPoints[0]
	require.Equal([]float64{0.001, 0.01, 0.1}, dp.Bounds)
	require.Equal([]uint64{1, 0, 1, 0}, dp.BucketCounts)
	require.Equal(uint64(2), dp.Count)
	require.Equal(attrs("method", "Headers"), dp.Attributes)
}

func TestBackend_MissingLabelValues(t *testing.T) {
	b, reader := newTestBackend(t)

	b.NewCounter("requests_total", "Count of requests", []string{"method", "result"}).Inc("Headers")

	sum := collect(t, reader, "requests_total").(metricdata.Sum[float64])
	require.Len(t, sum.DataPoints, 1)
	require.Equal(t, attrs("method", "Headers", "result", ""), sum.DataPoints[0].Attributes)
}

func TestLabelSets_Cap(t *testing.T) {
	require := require.New(t)
	l := &labelSets{labels: []string{"id"}}
	for i := range CardinalityLimit + 10 {
		require.Equal(attrs("id", strconv.Itoa(i)), l.get([]string{strconv.Itoa(i)}))
	}
	stored := 0
	l.sets.Range(func(any, any) bool { stored++; return true })
	require.Equal(CardinalityLimit, stored, "cached label sets")
	require.Equal(attrs("id", "5"), l.get([]string{"5"}), "a cached set")
}

func TestBackend_GaugeOverflow(t *testing.T) {
	require := require.New(t)
	b, reader := newTestBackend(t)

	g := b.NewGauge("in_flight", "Count of requests in progress", []string{"id"}).(*gauge)
	for i := range CardinalityLimit + 10 {
		g.Set(1, strconv.Itoa(i))
	}
	g.Add(5, strconv.Itoa(CardinalityLimit+20))
	g.Add(2, "0")

	require.Len(g.values, CardinalityLimit-1, "gauge values")
	data := collect(t, reader, "in_flight").(metricdata.Gauge[float64])
	got := map[attribute.Distinct]float64{}
	for _, dp := range data.DataPoints {
		got[dp.Attributes.Equivalent()] = dp.Value
	}
	require.Len(got, CardinalityLimit-1, "gauge points")
	require.Equal(6.0, got[overflowSet.Equivalent()], "the overflow series")
	require.Equal(3.0, got[key("id", "0")])
}

// The process owns the pipeline, so the facade's Push and Close leave it alone.
func TestBackend_PushAndCloseLeavePipeline(t *testing.T) {
	require := require.New(t)
	b, reader := newTestBackend(t)
	b.NewCounter("requests_total", "Count of requests", nil).Inc()

	require.NoError(b.Push(context.Background()), "error from Push")
	require.NoError(b.Close(context.Background()), "error from Close")
	require.NotNil(collect(t, reader, "requests_total"), "Close shut down the pipeline")
}

func TestNewProvider_UsesGlobalMeterProvider(t *testing.T) {
	require := require.New(t)
	prev := otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetMeterProvider(prev) })
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(provider.Shutdown(context.Background())) })
	otel.SetMeterProvider(provider)

	metrics.NewProvider(ProviderName, false).NewCounter("disabled_total", "Disabled", nil).Inc()
	metrics.NewProvider(ProviderName, true).NewCounter("enabled_total", "Enabled", nil).Inc()

	var rm metricdata.ResourceMetrics
	require.NoError(reader.Collect(context.Background(), &rm), "error collecting metrics")
	require.Len(rm.ScopeMetrics, 1)
	require.Equal(scopeName, rm.ScopeMetrics[0].Scope.Name)
	require.Len(rm.ScopeMetrics[0].Metrics, 1)
	require.Equal("enabled_total", rm.ScopeMetrics[0].Metrics[0].Name)
}

// The metrics that upstream components create through shared/metrics keep
// their Prometheus names.
func TestUpstreamMetrics_PrometheusNames(t *testing.T) {
	require := require.New(t)
	reg := prometheus.NewRegistry()
	exporter, err := promexporter.New(promexporter.WithRegisterer(reg))
	require.NoError(err, "error creating the Prometheus exporter")
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	t.Cleanup(func() { require.NoError(provider.Shutdown(context.Background())) })
	p := metrics.WrapBackend(newBackend(provider))

	build := []string{"build_goal", "status", "android_target"}
	for _, g := range []string{"abfs_cacheman_memory_bytes", "abfs_cacheman_local_cache_size_bytes", "abfs_cacheman_eviction_total"} {
		p.NewGauge(g, "gauge", nil).Set(1)
	}
	p.NewHistogram("abfs_build_duration_seconds", "h", []float64{30, 60}, build).Observe(40, "goal", "ok", "t")
	p.NewHistogram("abfs_build_cache_hit_ratio", "h", []float64{0.5, 1}, build).Observe(0.7, "goal", "ok", "t")
	p.NewHistogram("abfs_build_phase_duration_seconds", "h", []float64{1, 10}, append(build, "phase")).Observe(2, "goal", "ok", "t", "ninja")
	p.NewCounter("abfs_build_cache_hits_total", "c", build).Add(3, "goal", "ok", "t")
	p.NewCounter("abfs_build_cache_misses_total", "c", build).Add(1, "goal", "ok", "t")
	p.NewTimer("abfs_mount_time_seconds", "timer", []float64{2, 5}, nil).Stop()

	families, err := reg.Gather()
	require.NoError(err, "error gathering")
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	slices.Sort(names)
	require.Equal([]string{
		"abfs_build_cache_hit_ratio",
		"abfs_build_cache_hits_total",
		"abfs_build_cache_misses_total",
		"abfs_build_duration_seconds",
		"abfs_build_phase_duration_seconds",
		"abfs_cacheman_eviction_total",
		"abfs_cacheman_local_cache_size_bytes",
		"abfs_cacheman_memory_bytes",
		"abfs_mount_time_seconds",
		"target_info",
	}, names)
}
