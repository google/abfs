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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
)

func TestReaderConfigFromEnv(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name          string
		exporter      string
		metricsProto  string
		proto         string
		daemon        bool
		wantExporters []string
		wantProto     string
		wantErr       string
	}{
		{name: "Default", daemon: true, wantExporters: []string{"otlp"}, wantProto: "http/protobuf"},
		{name: "OTLP", exporter: "otlp", daemon: true, wantExporters: []string{"otlp"}, wantProto: "http/protobuf"},
		{name: "List", exporter: "OTLP, console", daemon: true, wantExporters: []string{"otlp", "console"}, wantProto: "http/protobuf"},
		{name: "ListWithNone", exporter: "prometheus,none,console", daemon: true, wantExporters: []string{"prometheus", "console"}},
		{name: "None", exporter: "none", daemon: true},
		{name: "PrometheusInDaemon", exporter: "prometheus", daemon: true, wantExporters: []string{"prometheus"}},
		{name: "PrometheusSkippedInCommand", exporter: "prometheus"},
		{name: "PrometheusSkippedInCommandList", exporter: "prometheus,console", wantExporters: []string{"console"}},
		{name: "Twice", exporter: "otlp,otlp", daemon: true, wantErr: `metrics exporter "otlp" is listed twice`},
		{name: "Unknown", exporter: "statsd", daemon: true, wantErr: `unsupported metrics exporter "statsd"`},
		{name: "Empty", exporter: "otlp,", daemon: true, wantErr: `unsupported metrics exporter ""`},
		{name: "GRPC", proto: "grpc", daemon: true, wantExporters: []string{"otlp"}, wantProto: "grpc"},
		{name: "MetricsProtocolWins", metricsProto: "grpc", proto: "http/protobuf", daemon: true, wantExporters: []string{"otlp"}, wantProto: "grpc"},
		{name: "InvalidProtocol", proto: "http/json", daemon: true, wantErr: `unsupported OTLP protocol "http/json"`},
		{name: "ProtocolUnusedWithoutOTLP", exporter: "console", proto: "http/json", daemon: true, wantExporters: []string{"console"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_METRICS_EXPORTER", tt.exporter)
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", tt.metricsProto)
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", tt.proto)
			rc, err := readerConfigFromEnv(tt.daemon)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err, "error from readerConfigFromEnv")
			require.Equal(t, tt.wantExporters, rc.exporters, "exporters")
			require.Equal(t, tt.wantProto, rc.otlpProtocol, "OTLP protocol")
		})
	}
}

func TestReaderConfigFromEnv_PrometheusAddress(t *testing.T) {
	clearOTelEnv(t)
	t.Setenv("OTEL_METRICS_EXPORTER", "prometheus")
	rc, err := readerConfigFromEnv(true)
	require.NoError(t, err, "error from readerConfigFromEnv")
	require.Equal(t, "localhost:9464", rc.prometheusAddr)

	t.Setenv("OTEL_EXPORTER_PROMETHEUS_HOST", "0.0.0.0")
	t.Setenv("OTEL_EXPORTER_PROMETHEUS_PORT", "9465")
	rc, err = readerConfigFromEnv(true)
	require.NoError(t, err, "error from readerConfigFromEnv")
	require.Equal(t, "0.0.0.0:9465", rc.prometheusAddr)
}

func TestNewReaders(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	ctx := context.Background()
	r, err := newReaders(ctx, readerConfig{exporters: []string{"otlp", "console", "prometheus"}, otlpProtocol: "grpc", prometheusAddr: "localhost:0"})
	require.NoError(err, "error from newReaders")
	require.Len(r.readers, 3)
	require.NotNil(r.spaced, "the OTLP exporter is spaced")
	require.Len(r.servers, 1)
	addr := r.servers[0].lis.Addr().String()

	require.NoError(r.shutdown(ctx), "error from shutdown")
	_, err = net.Dial("tcp", addr)
	require.Error(err, "the listener is still open after shutdown")
}

func TestMeterPipeline_ServesPrometheus(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	p, err := newMeterPipeline(ctx, resource.Empty(), readerConfig{exporters: []string{"prometheus"}, prometheusAddr: "localhost:0"})
	require.NoError(err, "error from newMeterPipeline")
	c, err := p.provider.Meter("test").Int64Counter("ops")
	require.NoError(err, "error creating counter")
	c.Add(ctx, 1)
	url := "http://" + p.readers.servers[0].lis.Addr().String() + "/metrics"

	resp, err := http.Get(url)
	require.NoError(err, "error scraping")
	body, err := io.ReadAll(resp.Body)
	require.NoError(err, "error reading the scrape")
	require.NoError(resp.Body.Close())
	require.Equal(http.StatusOK, resp.StatusCode)
	require.Contains(string(body), "ops_total")

	require.NoError(p.shutdown(ctx), "error from shutdown")
	_, err = http.Get(url)
	require.Error(err, "the server still answers after shutdown")
}

// A busy port drops the prometheus reader only.
func TestNewReaders_ListenFailure(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	ctx := context.Background()
	held, err := net.Listen("tcp", "localhost:0")
	require.NoError(err, "error holding a port")
	t.Cleanup(func() { require.NoError(held.Close()) })
	logs := captureLog(t)

	r, err := newReaders(ctx, readerConfig{exporters: []string{"console", "prometheus", "otlp"}, otlpProtocol: "grpc", prometheusAddr: held.Addr().String()})
	require.NoError(err, "error from newReaders")
	t.Cleanup(func() { require.NoError(r.shutdown(ctx)) })
	require.Len(r.readers, 2, "console and OTLP readers")
	require.NotNil(r.spaced, "the OTLP exporter is kept")
	require.Empty(r.servers)
	require.Equal(1, strings.Count(logs.String(), "Warning: metrics: failed to listen on "+held.Addr().String()), "warnings in %q", logs)
}

// The Prometheus server answers during the spacing wait and is stopped before
// the provider shuts down its readers.
func TestMeterPipeline_ShutdownOrder(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	clock := &fakeClock{t: time.Now()}
	r, err := newReaders(ctx, readerConfig{exporters: []string{"prometheus"}, prometheusAddr: "localhost:0"})
	require.NoError(err, "error from newReaders")
	addr := r.servers[0].lis.Addr().String()
	scrape := func() error {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	var duringWait, duringFinal error
	exporter := &fakeExporter{clock: clock, onExport: func(ctx context.Context) {
		if ctx.Value(finalExportKey{}) != nil {
			duringFinal = scrape()
		}
	}}
	r.spaced = newSpacedExporter(exporter)
	r.spaced.now = clock.now
	r.spaced.after = clock.after
	r.readers = append(r.readers, sdkmetric.NewPeriodicReader(r.spaced, sdkmetric.WithInterval(time.Hour)))
	opts := []sdkmetric.Option{}
	for _, reader := range r.readers {
		opts = append(opts, sdkmetric.WithReader(reader))
	}
	p := &meterPipeline{provider: sdkmetric.NewMeterProvider(opts...), readers: r}
	r.start()
	c, err := p.provider.Meter("test").Float64Counter("requests")
	require.NoError(err, "error creating counter")
	c.Add(ctx, 1)
	require.NoError(p.provider.ForceFlush(ctx), "error from ForceFlush")
	clock.onWait = func(d time.Duration) {
		duringWait = scrape()
		clock.advance(d)
	}

	shutdownCtx, cancel := context.WithDeadline(ctx, clock.now().Add(15*time.Second))
	defer cancel()
	require.NoError(p.shutdown(shutdownCtx), "error from shutdown")
	require.NoError(duringWait, "scrape during the spacing wait")
	require.Error(duringFinal, "scrape during the final export")
}

func TestPrometheusHandler_OpenMetricsExemplars(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	reader, handler, err := newPrometheusReader()
	require.NoError(err, "error from newPrometheusReader")
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(provider.Shutdown(ctx)) })

	h, err := provider.Meter("test").Float64Histogram("op.duration", metric.WithUnit("s"))
	require.NoError(err, "error creating histogram")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{2},
		TraceFlags: trace.FlagsSampled,
	})
	h.Record(trace.ContextWithSpanContext(ctx, sc), 0.2)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", "application/openmetrics-text;version=1.0.0")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(http.StatusOK, rec.Code)
	require.True(strings.HasPrefix(rec.Header().Get("Content-Type"), "application/openmetrics-text"), "content type %q", rec.Header().Get("Content-Type"))
	require.Contains(rec.Body.String(), `trace_id="01000000000000000000000000000000"`, "the histogram carries an exemplar")
}

// captureExporter counts the points per metric of the last export.
type captureExporter struct {
	points map[string]int
}

func (e *captureExporter) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (e *captureExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

func (e *captureExporter) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	e.points = map[string]int{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Histogram[float64]:
				e.points[m.Name] = len(data.DataPoints)
			case metricdata.Sum[int64]:
				e.points[m.Name] = len(data.DataPoints)
			}
		}
	}
	return nil
}

func (e *captureExporter) ForceFlush(context.Context) error { return nil }

func (e *captureExporter) Shutdown(context.Context) error { return nil }

func TestPeriodicReader_CardinalityLimitByKind(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	exporter := &captureExporter{}
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(newPeriodicReader(exporter)))
	t.Cleanup(func() { require.NoError(provider.Shutdown(ctx)) })
	meter := provider.Meter("test")
	h, err := meter.Float64Histogram("op.duration")
	require.NoError(err, "error creating histogram")
	c, err := meter.Int64Counter("ops")
	require.NoError(err, "error creating counter")

	series := histogramCardinalityLimit + 10
	for i := range series {
		set := metric.WithAttributes(attribute.Int("id", i))
		h.Record(ctx, 1, set)
		c.Add(ctx, 1, set)
	}
	require.NoError(provider.ForceFlush(ctx), "error from ForceFlush")
	require.Equal(map[string]int{"op.duration": histogramCardinalityLimit, "ops": series}, exporter.points)
}
