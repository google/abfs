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
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	promexporter "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/version"
)

func newTestMeterProvider(t *testing.T) (metric.MeterProvider, *sdkmetric.ManualReader) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })
	return mp, reader
}

// collectMetrics returns the metrics of the cacheman scope by name.
func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != scopeName {
			continue
		}
		require.Equal(t, version.Version(), sm.Scope.Version, "scope version")
		for _, m := range sm.Metrics {
			got[m.Name] = m
		}
	}
	return got
}

// pointKey joins the values of keys in attrs, with "" for a missing key.
func pointKey(attrs attribute.Set, keys []string) string {
	values := make([]string, len(keys))
	for i, k := range keys {
		if v, ok := attrs.Value(attribute.Key(k)); ok {
			values[i] = v.String()
		}
	}
	return strings.Join(values, ",")
}

// values returns the points of a counter, up-down counter or gauge by the values of keys,
// or nil when the metric has no points.
func values(t *testing.T, reader *sdkmetric.ManualReader, name string, keys ...string) map[string]float64 {
	t.Helper()
	m, ok := collectMetrics(t, reader)[name]
	if !ok {
		return nil
	}
	got := make(map[string]float64)
	switch d := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, p := range d.DataPoints {
			got[pointKey(p.Attributes, keys)] = float64(p.Value)
		}
	case metricdata.Sum[float64]:
		for _, p := range d.DataPoints {
			got[pointKey(p.Attributes, keys)] = p.Value
		}
	case metricdata.Gauge[float64]:
		for _, p := range d.DataPoints {
			got[pointKey(p.Attributes, keys)] = p.Value
		}
	default:
		t.Fatalf("%s: unexpected data %T", name, m.Data)
	}
	return got
}

type histPoint struct {
	count uint64
	sum   float64
}

// histograms returns the points of a histogram by the values of keys, or nil when the
// metric has no points.
func histograms(t *testing.T, reader *sdkmetric.ManualReader, name string, keys ...string) map[string]histPoint {
	t.Helper()
	m, ok := collectMetrics(t, reader)[name]
	if !ok {
		return nil
	}
	d, ok := m.Data.(metricdata.Histogram[float64])
	require.True(t, ok, "%s: unexpected data %T", name, m.Data)
	got := make(map[string]histPoint)
	for _, p := range d.DataPoints {
		got[pointKey(p.Attributes, keys)] = histPoint{count: p.Count, sum: p.Sum}
	}
	return got
}

type fakeTelemetryState struct {
	age      time.Duration
	progress buildProgressState
}

func (s *fakeTelemetryState) oldestServerRPCAge(time.Time) time.Duration { return s.age }

func (s *fakeTelemetryState) buildProgress(time.Time) buildProgressState { return s.progress }

// recordAll records a value in every instrument.
func recordAll(t *testing.T, mp metric.MeterProvider) *cachemanTelemetry {
	tel, err := newCachemanTelemetry(mp, &fakeTelemetryState{
		age:      3 * time.Second,
		progress: buildProgressState{runs: 2, stallIdle: 40 * time.Second, stallBusy: 5 * time.Second, checksPrepare: 1, checksLookup: 2, checksClean: 3},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tel.Close()) })
	ctx := context.Background()
	tel.fetchDequeued(ctx, "blob", time.Second)
	tel.fetched(ctx, "blob", 2*time.Second, nil)
	tel.stepsReported(ctx, &protocol.PushBuildMetricsReq{
		BuildGoal:     "droid",
		Status:        "success",
		AndroidTarget: "t",
		Steps: &protocol.BuildStepStats{
			RunTypes:          map[string]uint32{"local": 1},
			MissReasons:       map[string]uint32{"no_result": 1},
			NotLookedUp:       map[string]uint32{"cache_off": 1},
			RejectedResponses: map[string]uint32{"skipped": 1},
			CacheHitRunSecs:   3,
			CacheHitCPUSecs:   4,
			ExecutedRunSecs:   1,
		},
	})
	return tel
}

func TestCachemanTelemetry_Instruments(t *testing.T) {
	build := []string{"android_target", "build_goal", "status"}
	tests := []struct {
		name string
		unit string
		kind string
		keys []string
	}{
		{name: "abfs.build.steps", unit: "{step}", kind: "counter", keys: append(build, "run_type")},
		{name: "abfs.build.cache.lookup_misses", unit: "{step}", kind: "counter", keys: append(build, "reason")},
		{name: "abfs.build.steps.not_looked_up", unit: "{step}", kind: "counter", keys: append(build, "reason")},
		{name: "abfs.build.cache.rejected_responses", unit: "{response}", kind: "counter", keys: append(build, "reason")},
		{name: "abfs.build.step.time", unit: "s", kind: "counter", keys: append(build, "source")},
		{name: "abfs.build.cache.saved_cpu_time", unit: "s", kind: "counter", keys: build},
		{name: "abfs.build.cache.time_hit.ratio", unit: "1", kind: "histogram", keys: build},
		{name: "abfs.cacheman.fetch.wait_time", unit: "s", kind: "histogram", keys: []string{"type"}},
		{name: "abfs.cacheman.fetch.duration", unit: "s", kind: "histogram", keys: []string{"result", "type"}},
		{name: "abfs.cacheman.server_rpc.oldest.age", unit: "s", kind: "gauge"},
		{name: "abfs.build.active_ninja_runs", unit: "{run}", kind: "updowncounter"},
		{name: "abfs.build.progress.stall", unit: "s", kind: "gauge", keys: []string{"builders"}},
		{name: "abfs.build.cache.active_checks", unit: "{check}", kind: "updowncounter", keys: []string{"phase"}},
	}
	mp, reader := newTestMeterProvider(t)
	recordAll(t, mp)
	got := collectMetrics(t, reader)
	require.Len(t, got, len(tests))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, ok := got[tt.name]
			require.True(t, ok, "metric is recorded")
			require.Equal(t, tt.unit, m.Unit)
			require.NotEmpty(t, m.Description)
			var kind string
			var sets []attribute.Set
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				kind = map[bool]string{true: "counter", false: "updowncounter"}[d.IsMonotonic]
				for _, p := range d.DataPoints {
					sets = append(sets, p.Attributes)
				}
			case metricdata.Sum[float64]:
				kind = map[bool]string{true: "counter", false: "updowncounter"}[d.IsMonotonic]
				for _, p := range d.DataPoints {
					sets = append(sets, p.Attributes)
				}
			case metricdata.Gauge[float64]:
				kind = "gauge"
				for _, p := range d.DataPoints {
					sets = append(sets, p.Attributes)
				}
			case metricdata.Histogram[float64]:
				kind = "histogram"
				for _, p := range d.DataPoints {
					sets = append(sets, p.Attributes)
				}
			default:
				t.Fatalf("unexpected data %T", m.Data)
			}
			require.Equal(t, tt.kind, kind)
			require.NotEmpty(t, sets)
			for _, s := range sets {
				var keys []string
				for _, kv := range s.ToSlice() {
					keys = append(keys, string(kv.Key))
				}
				require.ElementsMatch(t, tt.keys, keys)
			}
		})
	}
}

func TestCachemanTelemetry_ObservedValues(t *testing.T) {
	mp, reader := newTestMeterProvider(t)
	recordAll(t, mp)
	require.Equal(t, map[string]float64{"": 3}, values(t, reader, "abfs.cacheman.server_rpc.oldest.age"))
	require.Equal(t, map[string]float64{"": 2}, values(t, reader, "abfs.build.active_ninja_runs"))
	require.Equal(t, map[string]float64{"idle": 40, "busy": 5}, values(t, reader, "abfs.build.progress.stall", "builders"))
	require.Equal(t, map[string]float64{"prepare": 1, "lookup": 2, "clean": 3}, values(t, reader, "abfs.build.cache.active_checks", "phase"))
}

// The fetch timings carry the span of the fetch as an exemplar.
func TestCachemanTelemetry_FetchExemplar(t *testing.T) {
	mp, reader := newTestMeterProvider(t)
	tel, err := newCachemanTelemetry(mp, &fakeTelemetryState{})
	require.NoError(t, err)
	defer func() { require.NoError(t, tel.Close()) }()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{2},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	tel.fetchDequeued(ctx, "map", time.Millisecond)
	tel.fetched(ctx, "map", time.Second, nil)

	got := collectMetrics(t, reader)
	for _, name := range []string{"abfs.cacheman.fetch.wait_time", "abfs.cacheman.fetch.duration"} {
		d := got[name].Data.(metricdata.Histogram[float64])
		require.Len(t, d.DataPoints, 1, name)
		require.Len(t, d.DataPoints[0].Exemplars, 1, name)
		require.Equal(t, sc.TraceID().String(), trace.TraceID(d.DataPoints[0].Exemplars[0].TraceID).String(), name)
	}
}

// After Close, the observable instruments report nothing.
func TestCachemanTelemetry_Close(t *testing.T) {
	mp, reader := newTestMeterProvider(t)
	tel, err := newCachemanTelemetry(mp, &fakeTelemetryState{progress: buildProgressState{runs: 1}})
	require.NoError(t, err)
	require.Equal(t, map[string]float64{"": 1}, values(t, reader, "abfs.build.active_ninja_runs"))
	require.NoError(t, tel.Close())
	require.Empty(t, values(t, reader, "abfs.build.active_ninja_runs"))
}

// The instruments keep these names in the Prometheus exposition.
func TestCachemanTelemetry_PrometheusNames(t *testing.T) {
	reg := prometheus.NewRegistry()
	exporter, err := promexporter.New(promexporter.WithRegisterer(reg))
	require.NoError(t, err)
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })
	recordAll(t, mp)

	families, err := reg.Gather()
	require.NoError(t, err)
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	slices.Sort(names)
	require.Equal(t, []string{
		"abfs_build_active_ninja_runs",
		"abfs_build_cache_active_checks",
		"abfs_build_cache_lookup_misses_total",
		"abfs_build_cache_rejected_responses_total",
		"abfs_build_cache_saved_cpu_time_seconds_total",
		"abfs_build_cache_time_hit_ratio",
		"abfs_build_progress_stall_seconds",
		"abfs_build_step_time_seconds_total",
		"abfs_build_steps_not_looked_up_total",
		"abfs_build_steps_total",
		"abfs_cacheman_fetch_duration_seconds",
		"abfs_cacheman_fetch_wait_time_seconds",
		"abfs_cacheman_server_rpc_oldest_age_seconds",
		"target_info",
	}, names)
}
