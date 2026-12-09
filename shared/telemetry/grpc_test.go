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
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
)

// rpc drives h through one call of method.
func rpc(ctx context.Context, h stats.Handler, client bool, method string) context.Context {
	start := time.Now()
	ctx = h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: method})
	h.HandleRPC(ctx, &stats.Begin{Client: client, BeginTime: start})
	h.HandleRPC(ctx, &stats.End{Client: client, BeginTime: start, EndTime: start.Add(200 * time.Microsecond)})
	return ctx
}

func TestClientHandler_TracesAndPropagates(t *testing.T) {
	require := require.New(t)
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	h := newClientHandler(tp, newPropagator())

	ctx, parent := tp.Tracer("test").Start(context.Background(), "parent")
	rpcCtx := rpc(ctx, h, true, "/abfs.ABFS/PutRefs")
	md, _ := metadata.FromOutgoingContext(rpcCtx)
	require.Len(md.Get("traceparent"), 1)
	require.Contains(md.Get("traceparent")[0], parent.SpanContext().TraceID().String())

	rpc(ctx, h, true, "/grpc.health.v1.Health/Check")
	parent.End()
	var names []string
	for _, s := range rec.Ended() {
		names = append(names, s.Name())
	}
	require.Equal([]string{"abfs.ABFS/PutRefs", "parent"}, names, "health checks get no span")
}

// A client handler built on a short command's lazy meter provider must not
// build the metric pipeline: otelgrpc asks for a meter when a handler is built.
func TestSetup_ClientHandlerLeavesLazyMeterUnbuilt(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	keepGlobalTracing(t)
	keepGlobalMeterProvider(t)
	t.Setenv("OTEL_TRACES_EXPORTER", "console")
	t.Setenv("OTEL_METRICS_EXPORTER", "console")

	tel, err := Setup(context.Background(), Config{Metrics: true})
	require.NoError(err, "error from Setup")
	t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })
	lazy, ok := tel.MeterProvider.(*lazyMeterProvider)
	require.True(ok, "a command gets the lazy meter provider")
	require.NotNil(tel.ClientHandler)
	rpc(context.Background(), tel.ClientHandler, true, "/abfs.ABFS/Headers")
	require.Nil(lazy.pipeline, "the client handler built the metric pipeline")
}

func TestServerHandler_Metrics(t *testing.T) {
	require := require.New(t)
	reader := sdkmetric.NewManualReader()
	opts := []sdkmetric.Option{sdkmetric.WithReader(reader)}
	for _, v := range views() {
		opts = append(opts, sdkmetric.WithView(v))
	}
	h := newServerHandler(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(opts...), newPropagator())

	rpc(context.Background(), h, false, "/abfs.ABFS/Headers")
	rpc(context.Background(), h, false, "/grpc.health.v1.Health/Check")
	rpc(context.Background(), h, false, "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo")

	points := histogramPoints(t, reader, otelgrpc.ScopeName, "rpc.server.call.duration")
	require.Len(points, 1, "health checks and reflection are not recorded")
	method, _ := points[0].Attributes.Value("rpc.method")
	require.Equal("abfs.ABFS/Headers", method.AsString())
	code, ok := points[0].Attributes.Value("rpc.status_code")
	require.True(ok, "status code attribute")
	require.Equal("OK", code.AsString())
	require.Equal(uint64(1), points[0].BucketCounts[2], "a 200 us call lands in the bucket up to 250 us")
}

func TestServerHandler_Traces(t *testing.T) {
	require := require.New(t)
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	h := newServerHandler(tp, noop.NewMeterProvider(), newPropagator())

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"))
	rpc(ctx, h, false, "/abfs.ABFS/Headers")
	ended := rec.Ended()
	require.Len(ended, 1)
	require.Equal("0af7651916cd43dd8448eb211c80319c", ended[0].SpanContext().TraceID().String(), "the server span joins the caller's trace")
}

func TestSetup_ServerHandler(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		name    string
		role    Role
		metrics bool
		traces  string
		want    bool
	}{
		{name: "Off", role: RoleServer},
		{name: "Metrics", role: RoleServer, metrics: true, want: true},
		{name: "Traces", role: RoleServer, traces: "console", want: true},
		{name: "PusherMetrics", role: RoleGitPusher, metrics: true},
		{name: "CachemanTraces", role: RoleCacheman, traces: "console"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			keepGlobalTracing(t)
			keepGlobalMeterProvider(t)
			t.Setenv("OTEL_TRACES_EXPORTER", tt.traces)
			t.Setenv("OTEL_METRICS_EXPORTER", "prometheus")
			t.Setenv("OTEL_EXPORTER_PROMETHEUS_PORT", "0")

			tel, err := Setup(context.Background(), Config{Role: tt.role, Daemon: true, Metrics: tt.metrics})
			require.NoError(err, "error from Setup")
			t.Cleanup(func() { require.NoError(tel.Shutdown(context.Background()), "error from Shutdown") })
			require.Equal(tt.want, tel.ServerHandler != nil, "server handler")
		})
	}
}
