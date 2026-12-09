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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/google/abfs/shared/telemetry/keys"
)

// keepGlobalTracing restores the global tracer provider and propagator after
// the test. The default OTel globals delegate for good to the first provider
// and propagator set, for the rest of the test binary.
func keepGlobalTracing(t *testing.T) {
	prevTracer := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		if otel.GetTracerProvider() != prevTracer {
			otel.SetTracerProvider(prevTracer)
		}
		if otel.GetTextMapPropagator() != prevPropagator {
			otel.SetTextMapPropagator(prevPropagator)
		}
	})
}

func TestSetup_TracesActivation(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name     string
		exporter string
		disabled string
		wantOn   bool
		wantErr  string
	}{
		{name: "Unset"},
		{name: "None", exporter: "none"},
		{name: "NoneWithSpaces", exporter: " none "},
		{name: "SDKDisabled", exporter: "console", disabled: "true"},
		{name: "Console", exporter: "console", wantOn: true},
		{name: "List", exporter: "Console, none", wantOn: true},
		{name: "Unknown", exporter: "zipkin", wantErr: "zipkin"},
		{name: "MetricsOnlyName", exporter: "prometheus", wantErr: `unsupported traces exporter "prometheus"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalTracing(t)
			t.Setenv("OTEL_TRACES_EXPORTER", tt.exporter)
			t.Setenv("OTEL_SDK_DISABLED", tt.disabled)
			globalTracer := otel.GetTracerProvider()
			globalPropagator := otel.GetTextMapPropagator()

			tel, err := Setup(context.Background(), Config{Role: RoleGitPusher, Daemon: true})
			if tt.wantErr != "" {
				require.ErrorContains(err, tt.wantErr)
				require.Equal(globalTracer, otel.GetTracerProvider(), "a failed setup sets no global tracer provider")
				require.Equal(globalPropagator, otel.GetTextMapPropagator(), "a failed setup sets no global propagator")
				require.Nil(tel.ClientHandler, "no client handler with tracing off")
				require.Nil(tel.ServerHandler, "no server handler with tracing off")
				return
			}
			require.NoError(err, "error from Setup")
			t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })

			if !tt.wantOn {
				require.IsType(tracenoop.TracerProvider{}, tel.TracerProvider)
				require.Nil(tel.ClientHandler, "no client handler with tracing off")
				require.Nil(tel.ServerHandler, "no server handler with tracing off")
				require.Equal(globalTracer, otel.GetTracerProvider(), "tracing off sets no global tracer provider")
				require.Equal(globalPropagator, otel.GetTextMapPropagator(), "tracing off sets no global propagator")
				return
			}
			require.IsType(&sdktrace.TracerProvider{}, tel.TracerProvider)
			require.Equal(tel.TracerProvider, otel.GetTracerProvider(), "tracing on sets the global tracer provider")
			require.ElementsMatch([]string{"traceparent", "tracestate", "baggage"}, otel.GetTextMapPropagator().Fields())
			require.NotNil(tel.ClientHandler, "client handler with tracing on")
			require.Nil(tel.ServerHandler, "only the server gets a server handler")
		})
	}
}

func TestTracerConfigFromEnv(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name          string
		exporter      string
		tracesProto   string
		proto         string
		wantExporters []string
		wantProto     string
		wantErr       string
	}{
		{name: "Unset"},
		{name: "Blank", exporter: " "},
		{name: "None", exporter: "none"},
		{name: "OTLP", exporter: "otlp", wantExporters: []string{"otlp"}, wantProto: "http/protobuf"},
		{name: "List", exporter: "OTLP, console", wantExporters: []string{"otlp", "console"}, wantProto: "http/protobuf"},
		{name: "ListWithNone", exporter: "console,none", wantExporters: []string{"console"}},
		{name: "Twice", exporter: "console,Console", wantErr: `traces exporter "console" is listed twice`},
		{name: "Unknown", exporter: "zipkin", wantErr: `unsupported traces exporter "zipkin" in OTEL_TRACES_EXPORTER`},
		{name: "PrometheusIsMetricsOnly", exporter: "prometheus", wantErr: `unsupported traces exporter "prometheus"`},
		{name: "Empty", exporter: "otlp,", wantErr: `unsupported traces exporter ""`},
		{name: "GRPC", exporter: "otlp", proto: "grpc", wantExporters: []string{"otlp"}, wantProto: "grpc"},
		{name: "TracesProtocolWins", exporter: "otlp", tracesProto: "grpc", proto: "http/protobuf", wantExporters: []string{"otlp"}, wantProto: "grpc"},
		{name: "InvalidProtocol", exporter: "otlp", proto: "http/json", wantErr: `unsupported OTLP protocol "http/json"`},
		{name: "ProtocolUnusedWithoutOTLP", exporter: "console", proto: "http/json", wantExporters: []string{"console"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_EXPORTER", tt.exporter)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", tt.tracesProto)
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", tt.proto)
			tc, err := tracerConfigFromEnv()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err, "error from tracerConfigFromEnv")
			require.Equal(t, tt.wantExporters, tc.exporters, "exporters")
			require.Equal(t, tt.wantProto, tc.otlpProtocol, "OTLP protocol")
		})
	}
}

func TestNewSpanExporter(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name  string
		proto string
		want  sdktrace.SpanExporter
	}{
		{name: "otlp", proto: "grpc", want: &otlptrace.Exporter{}},
		{name: "otlp", proto: "http/protobuf", want: &otlptrace.Exporter{}},
		{name: "console", want: &stdouttrace.Exporter{}},
	}
	for _, tt := range tests {
		t.Run(tt.name+tt.proto, func(t *testing.T) {
			exporter, err := newSpanExporter(context.Background(), tt.name, tt.proto)
			require.NoError(t, err, "error from newSpanExporter")
			require.IsType(t, tt.want, exporter)
			require.NoError(t, exporter.Shutdown(context.Background()), "error shutting down the exporter")
		})
	}
}

func TestNewTracerProvider_ExporterList(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	c := newOTLPCollector(t, false)
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	tp, err := newTracerProvider(context.Background(), resource.Empty(), RoleCommand, tracerConfig{exporters: []string{"otlp", "console"}, otlpProtocol: "http/protobuf"})
	require.NoError(err, "error from newTracerProvider")
	_, span := tp.Tracer("test").Start(context.Background(), "listed")
	span.End()
	require.NoError(tp.Shutdown(context.Background()), "error from Shutdown")
	require.Equal(int32(1), c.traces.Load(), "OTLP span exports")
}

func TestSetup_TracesWithoutMetrics(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	keepGlobalTracing(t)
	keepGlobalMeterProvider(t)
	t.Setenv("OTEL_TRACES_EXPORTER", "console")
	t.Setenv("OTEL_METRICS_EXPORTER", "prometheus")
	globalMeter := otel.GetMeterProvider()

	tel, err := Setup(context.Background(), Config{Role: RoleServer, Daemon: true})
	require.NoError(err, "error from Setup")
	t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })
	require.Equal(globalMeter, otel.GetMeterProvider(), "tracing sets no global meter provider")
	require.NotNil(tel.ServerHandler, "the server traces its calls")
}

// recording reports whether tp records a span started in ctx with attrs.
func recording(ctx context.Context, tp trace.TracerProvider, attrs ...attribute.KeyValue) bool {
	_, span := tp.Tracer("test").Start(ctx, "span", trace.WithAttributes(attrs...))
	defer span.End()
	return span.IsRecording()
}

func TestSetup_Sampler(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name    string
		role    Role
		sampler string
		attrs   []attribute.KeyValue
		want    bool
	}{
		{name: "PusherRoot", role: RoleGitPusher},
		{name: "PusherFirstPush", role: RoleGitPusher, attrs: []attribute.KeyValue{keys.PushFirst.Bool(true)}, want: true},
		{name: "ServerFirstPush", role: RoleServer, attrs: []attribute.KeyValue{keys.PushFirst.Bool(true)}},
		{name: "CommandFirstPush", role: RoleCommand, attrs: []attribute.KeyValue{keys.PushFirst.Bool(true)}},
		{name: "FromEnvironment", role: RoleServer, sampler: "always_on", want: true},
		{name: "UnknownKeepsDefault", role: RoleGitPusher, sampler: "parentbased_always_of"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalTracing(t)
			t.Setenv("OTEL_TRACES_EXPORTER", "console")
			t.Setenv("OTEL_TRACES_SAMPLER", tt.sampler)

			tel, err := Setup(context.Background(), Config{Role: tt.role, Daemon: tt.role != RoleCommand})
			require.NoError(err, "error from Setup")
			t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })
			require.Equal(tt.want, recording(context.Background(), tel.TracerProvider, tt.attrs...))
		})
	}
}

func TestDefaultSampler(t *testing.T) {
	clearOTelEnv(t)
	sampledParent := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	}))
	unsampledParent := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{1},
		Remote:  true,
	}))
	tests := []struct {
		name  string
		role  Role
		arg   string
		ctx   context.Context
		attrs []attribute.KeyValue
		want  bool
	}{
		{name: "root", role: RoleGitPusher, ctx: context.Background()},
		{name: "first push", role: RoleGitPusher, ctx: context.Background(), attrs: []attribute.KeyValue{keys.PushFirst.Bool(true)}, want: true},
		{name: "re-push at ratio 1", role: RoleGitPusher, arg: "1", ctx: context.Background(), attrs: []attribute.KeyValue{keys.PushFirst.Bool(false)}, want: true},
		{name: "re-push at ratio 0", role: RoleGitPusher, arg: "0", ctx: context.Background(), attrs: []attribute.KeyValue{keys.PushFirst.Bool(false)}},
		{name: "sampled parent", role: RoleGitPusher, ctx: sampledParent, want: true},
		{name: "unsampled parent", role: RoleGitPusher, ctx: unsampledParent, attrs: []attribute.KeyValue{keys.PushFirst.Bool(true)}},
		{name: "server root", role: RoleServer, ctx: context.Background()},
		{name: "server sampled parent", role: RoleServer, ctx: sampledParent, want: true},
		{name: "cacheman sampled parent", role: RoleCacheman, ctx: sampledParent, want: true},
		{name: "command first push", role: RoleCommand, ctx: context.Background(), attrs: []attribute.KeyValue{keys.PushFirst.Bool(true)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tt.arg)
			tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(defaultSampler(tt.role)))
			require.Equal(t, tt.want, recording(tt.ctx, tp, tt.attrs...))
		})
	}
}

func TestPushRatio(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		arg  string
		want float64
	}{
		{"", defaultPushRatio},
		{"0.5", 0.5},
		{" 1 ", 1},
		{"0", 0},
		{"2", defaultPushRatio},
		{"-1", defaultPushRatio},
		{"x", defaultPushRatio},
		{"NaN", defaultPushRatio},
		{"Inf", defaultPushRatio},
		{"-Inf", defaultPushRatio},
	}
	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tt.arg)
			require.Equal(t, tt.want, pushRatio())
		})
	}
}

func TestPropagator(t *testing.T) {
	require := require.New(t)
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("test").Start(context.Background(), "span")
	defer span.End()
	carrier := propagation.MapCarrier{}
	newPropagator().Inject(ctx, carrier)
	require.Contains(carrier["traceparent"], span.SpanContext().TraceID().String())
}

// otlpCollector counts the OTLP/HTTP exports it receives per signal. With
// hang set, it answers no request until the test ends.
type otlpCollector struct {
	traces  atomic.Int32
	metrics atomic.Int32
}

func newOTLPCollector(t *testing.T, hang bool) *otlpCollector {
	c := &otlpCollector{}
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			c.traces.Add(1)
		case "/v1/metrics":
			c.metrics.Add(1)
		}
		if hang {
			select {
			case <-done:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(func() {
		close(done)
		srv.Close()
	})
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	return c
}

func TestShutdown_FlushesSpansAndMetrics(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	keepGlobalTracing(t)
	keepGlobalMeterProvider(t)
	c := newOTLPCollector(t, false)
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	tel, err := Setup(context.Background(), Config{Metrics: true})
	require.NoError(err, "error from Setup")
	_, span := tel.TracerProvider.Tracer("test").Start(context.Background(), "span")
	span.End()
	counter, err := tel.MeterProvider.Meter("test").Int64Counter("test.runs")
	require.NoError(err, "error creating counter")
	counter.Add(context.Background(), 1)

	require.NoError(tel.Shutdown(context.Background()), "error from Shutdown")
	require.Equal(int32(1), c.traces.Load(), "span exports")
	require.Equal(int32(1), c.metrics.Load(), "metric exports")
}

// A collector that does not answer must not hold a command past the context
// it gives Shutdown, for spans and metrics alike.
func TestShutdown_BoundedByContext(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	keepGlobalTracing(t)
	keepGlobalMeterProvider(t)
	c := newOTLPCollector(t, true)
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	tel, err := Setup(context.Background(), Config{Metrics: true})
	require.NoError(err, "error from Setup")
	_, span := tel.TracerProvider.Tracer("test").Start(context.Background(), "span")
	span.End()
	counter, err := tel.MeterProvider.Meter("test").Int64Counter("test.runs")
	require.NoError(err, "error creating counter")
	counter.Add(context.Background(), 1)

	const timeout = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	require.Error(tel.Shutdown(ctx), "Shutdown reports the export it gave up")
	require.Less(time.Since(start), timeout+time.Second, "Shutdown returns once its context ends")
	require.Equal(int32(1), c.traces.Load(), "span exports started")
	require.Equal(int32(1), c.metrics.Load(), "metric exports started in parallel")
}

// A configuration error of one signal leaves that signal off and the other on.
func TestSetup_SignalErrorLeavesOtherOn(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name        string
		metrics     string
		traces      string
		wantErr     string
		wantMetrics bool
		wantTraces  bool
	}{
		{name: "BadMetrics", metrics: "statsd", traces: "console", wantErr: `unsupported metrics exporter "statsd"`, wantTraces: true},
		{name: "BadTraces", metrics: "console", traces: "zipkin", wantErr: `"zipkin"`, wantMetrics: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalTracing(t)
			keepGlobalMeterProvider(t)
			t.Setenv("OTEL_METRICS_EXPORTER", tt.metrics)
			t.Setenv("OTEL_TRACES_EXPORTER", tt.traces)
			globalMeter, globalTracer := otel.GetMeterProvider(), otel.GetTracerProvider()

			tel, err := Setup(context.Background(), Config{Metrics: true})
			require.ErrorContains(err, tt.wantErr)
			require.NotNil(tel, "Setup returns the signals that work")
			t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })
			_, lazy := tel.MeterProvider.(*lazyMeterProvider)
			require.Equal(tt.wantMetrics, lazy, "metrics on")
			require.Equal(tt.wantMetrics, otel.GetMeterProvider() != globalMeter, "global meter provider set")
			_, sdk := tel.TracerProvider.(*sdktrace.TracerProvider)
			require.Equal(tt.wantTraces, sdk, "traces on")
			require.Equal(tt.wantTraces, otel.GetTracerProvider() != globalTracer, "global tracer provider set")
		})
	}
}

// A resource error leaves every signal off and joins the errors of each.
func TestSetup_ResourceError(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	keepGlobalTracing(t)
	keepGlobalMeterProvider(t)
	t.Setenv("OTEL_METRICS_EXPORTER", "statsd")
	t.Setenv("OTEL_TRACES_EXPORTER", "console")
	errResource := errors.New("no resource")
	prev := detectResource
	detectResource = func(context.Context, ...resource.Option) (*resource.Resource, error) { return nil, errResource }
	t.Cleanup(func() { detectResource = prev })
	globalMeter, globalTracer := otel.GetMeterProvider(), otel.GetTracerProvider()

	tel, err := Setup(context.Background(), Config{Metrics: true})
	require.ErrorIs(err, errResource)
	require.ErrorContains(err, `failed to set up metrics: unsupported metrics exporter "statsd"`)
	require.ErrorContains(err, "failed to set up traces: failed to create the resource: no resource")
	require.NotNil(tel, "Setup returns the no-op Telemetry")
	require.IsType(noop.MeterProvider{}, tel.MeterProvider)
	require.IsType(tracenoop.TracerProvider{}, tel.TracerProvider)
	require.Nil(tel.ClientHandler)
	require.NoError(tel.Shutdown(context.Background()), "error from Shutdown")
	require.Equal(globalMeter, otel.GetMeterProvider(), "no global meter provider")
	require.Equal(globalTracer, otel.GetTracerProvider(), "no global tracer provider")
}
