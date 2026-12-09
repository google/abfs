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
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// knownInstruments lists the instruments the views are written for.
var knownInstruments = []sdkmetric.Instrument{
	{Name: "rpc.server.call.duration", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
	{Name: "rpc.server.request.size", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
	{Name: "rpc.server.response.size", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
	{Name: "rpc.client.call.duration", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
	{Name: "rpc.client.request.size", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
	{Name: "rpc.client.response.size", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelgrpc.ScopeName}},
	{Name: "rpc.server.call.duration", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: "example.com/other"}},
	{Name: "http.client.request.duration", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelhttp.ScopeName}},
	{Name: "http.client.request.body.size", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelhttp.ScopeName}},
	{Name: "http.client.active_requests", Kind: sdkmetric.InstrumentKindUpDownCounter, Scope: instrumentation.Scope{Name: otelhttp.ScopeName}},
	{Name: "http.server.request.duration", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: otelhttp.ScopeName}},
	{Name: "abfs_mount_time_seconds", Kind: sdkmetric.InstrumentKindHistogram, Scope: instrumentation.Scope{Name: "github.com/google/abfs/shared/metrics/otelmetrics"}},
	{Name: "abfs_build_cache_hits_total", Kind: sdkmetric.InstrumentKindCounter, Scope: instrumentation.Scope{Name: "github.com/google/abfs/shared/metrics/otelmetrics"}},
}

// In the default view matching mode every matching view adds a stream, so a
// second match would export an instrument twice.
func TestViews_Disjoint(t *testing.T) {
	vs := views()
	used := make([]bool, len(vs))
	for _, inst := range knownInstruments {
		var matches []int
		for i, v := range vs {
			if _, ok := v(inst); ok {
				matches = append(matches, i)
				used[i] = true
			}
		}
		require.LessOrEqual(t, len(matches), 1, "%s of scope %s matches views %v", inst.Name, inst.Scope.Name, matches)
	}
	for i, u := range used {
		require.True(t, u, "view %d matches no known instrument", i)
	}
}

func newViewsTestProvider(t *testing.T) (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	reader := sdkmetric.NewManualReader()
	opts := []sdkmetric.Option{sdkmetric.WithReader(reader)}
	for _, v := range views() {
		opts = append(opts, sdkmetric.WithView(v))
	}
	provider := sdkmetric.NewMeterProvider(opts...)
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	return provider, reader
}

func histogramPoints(t *testing.T, reader *sdkmetric.ManualReader, scope, name string) []metricdata.HistogramDataPoint[float64] {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm), "error collecting")
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != scope {
			continue
		}
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m.Data.(metricdata.Histogram[float64]).DataPoints
			}
		}
	}
	t.Fatalf("%s of scope %s not collected", name, scope)
	return nil
}

func TestViews_RPCClientDropsServerAddress(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	provider, reader := newViewsTestProvider(t)
	h, err := provider.Meter(otelgrpc.ScopeName).Float64Histogram("rpc.client.call.duration", metric.WithUnit("s"))
	require.NoError(err, "error creating histogram")
	for _, port := range []int{40001, 40002} {
		h.Record(ctx, 0.001, metric.WithAttributes(
			attribute.String("rpc.method", "storage.v2.Storage/ReadObject"),
			attribute.String("server.address", "10.0.0.1"),
			attribute.Int("server.port", port),
		))
	}

	points := histogramPoints(t, reader, otelgrpc.ScopeName, "rpc.client.call.duration")
	require.Len(points, 1, "calls on two ports form one series")
	require.Equal(uint64(2), points[0].Count)
	for _, key := range []attribute.Key{"server.address", "server.port"} {
		require.False(points[0].Attributes.HasValue(key), "%s is dropped", key)
	}
	require.True(points[0].Attributes.HasValue("rpc.method"))
}

func TestViews_HTTPClientKeepsLowCardinalityAttributes(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	provider, reader := newViewsTestProvider(t)
	h, err := provider.Meter(otelhttp.ScopeName).Float64Histogram("http.client.request.duration", metric.WithUnit("s"))
	require.NoError(err, "error creating histogram")
	kept := []attribute.KeyValue{
		attribute.String("http.request.method", "GET"),
		attribute.Int("http.response.status_code", 503),
		attribute.String("error.type", "503"),
		attribute.String("network.protocol.name", "http"),
		attribute.String("network.protocol.version", "1.1"),
		attribute.String("url.scheme", "https"),
	}
	for _, host := range []string{"oauth2.googleapis.com", "storage.googleapis.com"} {
		h.Record(ctx, 0.01, metric.WithAttributes(append([]attribute.KeyValue{
			attribute.String("server.address", host),
			attribute.Int("server.port", 443),
			attribute.String("url.full", "https://"+host+"/token"),
		}, kept...)...))
	}

	points := histogramPoints(t, reader, otelhttp.ScopeName, "http.client.request.duration")
	require.Len(points, 1, "calls to two hosts form one series")
	require.Equal(attribute.NewSet(kept...), points[0].Attributes)
}

func TestViews_RPCServerDurationBuckets(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	provider, reader := newViewsTestProvider(t)
	for _, scope := range []string{otelgrpc.ScopeName, "example.com/other"} {
		h, err := provider.Meter(scope).Float64Histogram("rpc.server.call.duration", metric.WithUnit("s"))
		require.NoError(err, "error creating histogram")
		h.Record(ctx, 200e-6)
	}

	points := histogramPoints(t, reader, otelgrpc.ScopeName, "rpc.server.call.duration")
	require.Len(points, 1)
	require.Equal(50e-6, points[0].Bounds[0], "lowest bucket")
	require.Equal(3600.0, points[0].Bounds[len(points[0].Bounds)-1], "highest bucket")
	require.Equal(uint64(1), points[0].BucketCounts[2], "a 200 us call lands in the bucket up to 250 us")

	other := histogramPoints(t, reader, "example.com/other", "rpc.server.call.duration")
	require.NotEqual(points[0].Bounds, other[0].Bounds, "the view applies to otelgrpc only")
}
