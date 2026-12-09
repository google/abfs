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

package gitpusher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	promexporter "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"

	"github.com/google/abfs/binding"
	shellgit "github.com/google/abfs/git"
	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote"
	abfsclient "github.com/google/abfs/shared/remote/grpc/client"
	"github.com/google/abfs/shared/remote/grpc/server"
	"github.com/google/abfs/shared/remote/servers/inmemory"
	"github.com/google/abfs/shared/telemetry/keys"
	"github.com/google/abfs/shared/version"
)

func newTestTracerProvider() (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	rec := tracetest.NewSpanRecorder()
	return sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)), rec
}

func newTestClientHandler(tp *sdktrace.TracerProvider) stats.Handler {
	return newSkipHandler(otelgrpc.NewClientHandler(
		otelgrpc.WithTracerProvider(tp),
		otelgrpc.WithPropagators(propagation.TraceContext{}),
		otelgrpc.WithFilter(filters.None(filters.HealthCheck())),
	))
}

func TestSkipHandler_SkippedCallKeepsParent(t *testing.T) {
	require := require.New(t)
	tp, rec := newTestTracerProvider()
	h := newTestClientHandler(tp)

	ctx, push := tp.Tracer("test").Start(context.Background(), "push")
	for _, m := range []string{"PutObject", "GetObject", "AddMapResult", "MapResults"} {
		rpcCtx := h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/abfs.ABFS/" + m})
		md, _ := metadata.FromOutgoingContext(rpcCtx)
		require.Empty(md.Get("traceparent"), "%s must not carry a trace header", m)
		h.HandleRPC(rpcCtx, &stats.Begin{Client: true, BeginTime: time.Now()})
		h.HandleRPC(rpcCtx, &stats.End{Client: true, EndTime: time.Now()})
		require.True(push.IsRecording(), "the end of a skipped %s must not end the push span", m)
	}
	require.Empty(rec.Ended(), "skipped calls make no spans")

	rpcCtx := h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/abfs.ABFS/PutRefs"})
	md, _ := metadata.FromOutgoingContext(rpcCtx)
	require.Len(md.Get("traceparent"), 1)
	h.HandleRPC(rpcCtx, &stats.End{Client: true, EndTime: time.Now()})
	require.True(push.IsRecording())
	push.End()

	ended := rec.Ended()
	require.Len(ended, 2)
	require.Equal("abfs.ABFS/PutRefs", ended[0].Name())
	require.Equal(push.SpanContext().SpanID(), ended[0].Parent().SpanID())
}

// headerRecorder records the trace header of each call the server receives.
type headerRecorder struct {
	mu      sync.Mutex
	headers map[string][]string
}

func (r *headerRecorder) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	md, _ := metadata.FromIncomingContext(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.headers[info.FullMethodName] = append(r.headers[info.FullMethodName], md.Get("traceparent")...)
	return ctx
}

func (r *headerRecorder) HandleRPC(context.Context, stats.RPCStats) {}

func (r *headerRecorder) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (r *headerRecorder) HandleConn(context.Context, stats.ConnStats) {}

func TestSkipHandler_ServerSeesNoTraceHeader(t *testing.T) {
	require := require.New(t)
	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(err)
	backend := inmemory.New()
	rec := &headerRecorder{headers: map[string][]string{}}
	s, err := server.NewGRPCServer(&server.GRPCServerOpts{
		Server:          backend,
		ExtraServerOpts: []grpc.ServerOption{grpc.StatsHandler(rec)},
	})
	require.NoError(err)
	go func() { _ = s.Serve(lis) }()
	defer s.GracefulStop()

	tp, _ := newTestTracerProvider()
	c, err := abfsclient.NewABFSClient(&abfsclient.ABFSClientOpts{
		Servers:      []string{fmt.Sprintf("localhost:%d", lis.Addr().(*net.TCPAddr).Port)},
		AuthInfo:     instance.CreateAuthInfo(instance.AuthTypeNone, "", "", true),
		StatsHandler: newTestClientHandler(tp),
	})
	require.NoError(err)
	defer func() { _ = c.Close() }()

	ctx, push := tp.Tracer("test").Start(context.Background(), "push")
	defer push.End()
	h := entities.EmptyFileHash
	require.NoError(c.PutObject(ctx, h, remote.ContentReaderFromBytes(nil)))
	r, err := c.GetObject(ctx, h)
	require.NoError(err)
	require.NoError(r.Close())
	_, err = c.MapResults(ctx, h)
	require.NoError(err)
	require.NoError(c.PutRefs(ctx, "example.com", "repo", []entities.RefHash{{Ref: "refs/heads/main", Hash: h}}))

	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Empty(rec.headers["/abfs.ABFS/PutObject"])
	require.Empty(rec.headers["/abfs.ABFS/GetObject"])
	require.Empty(rec.headers["/abfs.ABFS/MapResults"])
	require.Len(rec.headers["/abfs.ABFS/PutRefs"], 1)
	require.Contains(rec.headers["/abfs.ABFS/PutRefs"][0], push.SpanContext().TraceID().String())
	require.Empty(rec.headers["/grpc.health.v1.Health/Check"], "health checks carry no trace header")
}

func TestSetState_PhaseSpans(t *testing.T) {
	require := require.New(t)
	tp, rec := newTestTracerProvider()
	var wait time.Duration
	p := &pusher{
		config:      &ProjectConfig{Server: "example.com", Project: "repo"},
		telemetry:   newTestTelemetry(t, metricnoop.NewMeterProvider(), tp),
		remoteStats: func() (time.Duration, int64) { return wait, 0 },
	}

	ctx, push := p.telemetry.startPush(context.Background(), "example.com/repo", true)
	p.setState(ctx, PushStateFetch)
	p.setState(ctx, PushStateDiff)
	require.NoError(p.inSpan(ctx, "missing-hashes", func(context.Context) error { return nil }))
	_, symRefs := p.telemetry.tracer.Start(p.phaseCtx(ctx), "sym-refs")
	symRefs.End()
	p.setState(ctx, PushStatePushBlobs)
	wait = 2 * time.Second
	p.setState(ctx, PushStateSleep)
	require.Equal(PushStateSleep, p.state)
	push.End()

	ended := rec.Ended()
	var names []string
	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range ended {
		names = append(names, s.Name())
		byName[s.Name()] = s
	}
	require.Equal([]string{"fetch", "missing-hashes", "sym-refs", "diff", "push-blobs", "push"}, names)
	for _, n := range []string{"fetch", "diff", "push-blobs"} {
		require.Equal(push.SpanContext().SpanID(), byName[n].Parent().SpanID(), "%s is a child of the push span", n)
	}
	require.Equal(byName["diff"].SpanContext().SpanID(), byName["missing-hashes"].Parent().SpanID())
	require.Equal(byName["diff"].SpanContext().SpanID(), byName["sym-refs"].Parent().SpanID())
	for _, s := range ended {
		require.Equal(instrumentation.Scope{Name: scopeName, Version: version.Version()}, s.InstrumentationScope(), "scope of %s", s.Name())
	}
	var waited float64
	for _, kv := range byName["push-blobs"].Attributes() {
		if kv.Key == "abfs.process.remote_wait_seconds" {
			waited = kv.Value.AsFloat64()
		}
	}
	require.Equal(2.0, waited)
}

func TestSetState_NotRecording(t *testing.T) {
	require := require.New(t)
	p := &pusher{config: &ProjectConfig{Server: "example.com", Project: "repo"}}
	ctx := context.Background()
	p.setState(ctx, PushStateFetch)
	require.Nil(p.phaseSpan, "no state span without a recording push span")
	require.Equal(ctx, p.phaseCtx(ctx))
	require.NoError(p.inSpan(ctx, "missing-hashes", func(context.Context) error { return nil }))
	p.setState(ctx, PushStateSleep)
	require.Equal(PushStateSleep, p.state)
}

func TestPusherTelemetry_StartPush(t *testing.T) {
	require := require.New(t)
	tp, rec := newTestTracerProvider()
	tel := newTestTelemetry(t, metricnoop.NewMeterProvider(), tp)

	_, span := tel.startPush(context.Background(), "example.com/repo", true)
	span.End()
	ended := rec.Ended()
	require.Len(ended, 1)
	require.Equal("push", ended[0].Name())
	require.Equal(instrumentation.Scope{Name: "github.com/google/abfs/gitpusher", Version: version.Version()}, ended[0].InstrumentationScope())
	attrs := map[string]any{}
	for _, kv := range ended[0].Attributes() {
		attrs[string(kv.Key)] = kv.Value.AsInterface()
	}
	require.Equal(map[string]any{string(keys.PushFirst): true, "abfs.project": "example.com/repo"}, attrs)
}

func TestNewGitPusher_Providers(t *testing.T) {
	require := require.New(t)
	injected, injectedRec := newTestTracerProvider()
	mp, reader := newTestMeterProvider(t)
	g := NewGitPusher(&NewGitPusherArgs{TracerProvider: injected, MeterProvider: mp})
	tel := newTestTelemetry(t, g.meterProvider, g.tracerProvider)
	ctx, span := tel.startPush(context.Background(), "repo", true)
	tel.pushed(ctx, nil, time.Second, true)
	span.End()
	require.Len(injectedRec.Ended(), 1, "the injected tracer provider records the push")
	require.Contains(collectMetrics(t, reader), "abfs.pusher.pushes", "the injected meter provider records the push")

	g = NewGitPusher(&NewGitPusherArgs{})
	require.Equal(otel.GetTracerProvider(), g.tracerProvider, "the global tracer provider is the default")
	require.Equal(otel.GetMeterProvider(), g.meterProvider, "the global meter provider is the default")
}

func TestGitPusher_StatsHandler(t *testing.T) {
	require := require.New(t)
	tel := newTestTelemetry(t, metricnoop.NewMeterProvider(), tracenoop.NewTracerProvider())
	g := NewGitPusher(&NewGitPusherArgs{})
	g.telemetry = tel
	require.Equal(tel.ioHandler(nil), g.statsHandler(), "bytes are counted without a client handler")

	tp, _ := newTestTracerProvider()
	inner := otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(tp))
	g = NewGitPusher(&NewGitPusherArgs{ClientHandler: inner})
	g.telemetry = tel
	require.Equal(tel.ioHandler(newSkipHandler(inner)), g.statsHandler(), "the client handler skips the per-object calls")
}

func newTestTelemetry(t *testing.T, mp metric.MeterProvider, tp trace.TracerProvider) *pusherTelemetry {
	tel, err := newPusherTelemetry(mp, tp)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tel.Close()) })
	return tel
}

func newTestMeterProvider(t *testing.T) (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })
	return mp, reader
}

func newMeteredTelemetry(t *testing.T) (*pusherTelemetry, *sdkmetric.ManualReader) {
	mp, reader := newTestMeterProvider(t)
	return newTestTelemetry(t, mp, tracenoop.NewTracerProvider()), reader
}

// collectMetrics returns the git-pusher metrics by name.
func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != scopeName {
			continue
		}
		require.Equal(t, version.Version(), sm.Scope.Version)
		for _, m := range sm.Metrics {
			got[m.Name] = m
		}
	}
	return got
}

// value returns the value of the point with exactly attrs, or the count of a
// histogram point.
func value(m metricdata.Metrics, attrs ...attribute.KeyValue) (float64, bool) {
	want := attribute.NewSet(attrs...)
	switch d := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, p := range d.DataPoints {
			if p.Attributes.Equals(&want) {
				return float64(p.Value), true
			}
		}
	case metricdata.Gauge[int64]:
		for _, p := range d.DataPoints {
			if p.Attributes.Equals(&want) {
				return float64(p.Value), true
			}
		}
	case metricdata.Gauge[float64]:
		for _, p := range d.DataPoints {
			if p.Attributes.Equals(&want) {
				return p.Value, true
			}
		}
	case metricdata.Histogram[float64]:
		for _, p := range d.DataPoints {
			if p.Attributes.Equals(&want) {
				return float64(p.Count), true
			}
		}
	}
	return 0, false
}

func requireValue(t *testing.T, want float64, m metricdata.Metrics, attrs ...attribute.KeyValue) {
	t.Helper()
	got, ok := value(m, attrs...)
	require.True(t, ok, "%s has no point %v", m.Name, attrs)
	require.Equal(t, want, got, "%s %v", m.Name, attrs)
}

type recordedTestPusher struct {
	rec projectRecord
}

func (p *recordedTestPusher) Push(context.Context) error                             { return nil }
func (p *recordedTestPusher) Stat() PusherStat                                       { return PusherStat{} }
func (p *recordedTestPusher) SyncDump(context.Context, io.Writer)                    {}
func (p *recordedTestPusher) SyncValidate(context.Context, io.Writer, time.Duration) {}
func (p *recordedTestPusher) record() *projectRecord                                 { return &p.rec }

type fakeDAGStats map[string]map[string]int64

func (f fakeDAGStats) Stats() dagsync.Stats { return dagsync.Stats{States: f} }

// newRecordedScheduler runs the pushers by project name, all on this worker.
func newRecordedScheduler(t *testing.T, pushers map[string]*recordedTestPusher) *pushersScheduler {
	sched := newPushersScheduler(0, 1, 1, 0, func(pc *ProjectConfig) Pusher { return pushers[pc.Project] })
	for name := range pushers {
		require.NoError(t, sched.AddProject(recordedProject(name), "test-repo"))
	}
	t.Cleanup(func() { require.NoError(t, sched.Stop()) })
	return sched
}

func recordedProject(name string) *ProjectConfig {
	return &ProjectConfig{
		Server:      "example.com",
		Project:     name,
		URL:         "example.com/" + name,
		FetchConfig: FetchConfig{PushInterval: time.Hour},
	}
}

// mirrorWithPacks returns a bare repository directory whose pack files have
// the given sizes, next to an index file that does not count.
func mirrorWithPacks(t *testing.T, sizes ...int) string {
	dir := filepath.Join(t.TempDir(), "repo.git")
	packDir := filepath.Join(dir, "objects", "pack")
	require.NoError(t, os.MkdirAll(packDir, 0o755))
	for i, size := range sizes {
		require.NoError(t, os.WriteFile(filepath.Join(packDir, fmt.Sprintf("pack-%d.pack", i)), make([]byte, size), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(packDir, fmt.Sprintf("pack-%d.idx", i)), make([]byte, 50), 0o644))
	}
	return dir
}

func stateAttrs(st PushState, seeded bool) []attribute.KeyValue {
	return []attribute.KeyValue{attribute.String("state", st.String()), attribute.Bool("seeded", seeded)}
}

var testNow = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

// recordAll gives every git-pusher instrument a point.
func recordAll(t *testing.T, tel *pusherTelemetry) map[string]*recordedTestPusher {
	tel.now = func() time.Time { return testNow }
	pushers := map[string]*recordedTestPusher{"a": {}, "b": {}, "c": {}, "d": {}}
	pushers["a"].rec.setDir(mirrorWithPacks(t, 600, 400))
	pushers["a"].rec.setState(PushStateSleep)
	pushers["a"].rec.setLastSuccess(testNow.Add(-time.Hour))
	pushers["b"].rec.setDir(mirrorWithPacks(t, 500))
	pushers["b"].rec.setState(PushStateSleep)
	pushers["b"].rec.setLastSuccess(testNow.Add(-time.Minute))
	pushers["b"].rec.setFailing(true)
	pushers["c"].rec.setDir(mirrorWithPacks(t, 4000))
	pushers["c"].rec.setState(PushStatePushBlobs)
	pushers["c"].rec.setDAGSync(fakeDAGStats{"queued": {"blob": 7}})
	pushers["d"].rec.setDir(filepath.Join(t.TempDir(), "not-fetched.git"))
	pushers["d"].rec.setState(PushStateFetch)
	tel.watchProjects(newRecordedScheduler(t, pushers))
	tel.refreshMirrors()

	listed := &repoRecord{}
	listed.listed.Store(true)
	failing := &repoRecord{}
	failing.failing.Store(true)
	tel.watchRepo("listed", listed)
	tel.watchRepo("failing", failing)
	tel.watchRepo("new", &repoRecord{})

	tel.pushed(context.Background(), nil, 90*time.Second, true)
	h := tel.ioHandler(nil)
	ctx := h.TagRPC(context.Background(), &stats.RPCTagInfo{FullMethodName: "/abfs.ABFS/PutObject"})
	h.HandleRPC(ctx, &stats.OutPayload{Client: true, Length: 100})
	h.HandleRPC(ctx, &stats.InPayload{Client: true, Length: 30})
	return pushers
}

func TestPusherTelemetry_Instruments(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	recordAll(t, tel)

	tests := []struct {
		name string
		unit string
		kind string
		keys []string
	}{
		{name: "abfs.pusher.pushes", unit: "{push}", kind: "counter", keys: []string{"result"}},
		{name: "abfs.pusher.push.duration", unit: "s", kind: "histogram", keys: []string{"result"}},
		{name: "abfs.pusher.project.count", unit: "{project}", kind: "updowncounter", keys: []string{"seeded", "state"}},
		{name: "abfs.pusher.pool.project.count", unit: "{project}", kind: "gauge"},
		{name: "abfs.pusher.failing_project.count", unit: "{project}", kind: "updowncounter"},
		{name: "abfs.pusher.oldest_success.age", unit: "s", kind: "gauge"},
		{name: "abfs.pusher.mirror.size", unit: "By", kind: "updowncounter", keys: []string{"seeded"}},
		{name: "abfs.pusher.unmirrored_project.count", unit: "{project}", kind: "updowncounter"},
		{name: "abfs.pusher.dagsync.request.count", unit: "{request}", kind: "updowncounter", keys: []string{"state", "type"}},
		{name: "abfs.pusher.io", unit: "By", kind: "counter", keys: []string{"direction"}},
		{name: "abfs.pusher.repo.count", unit: "{repo}", kind: "updowncounter", keys: []string{"listed"}},
		{name: "abfs.pusher.failing_repo.count", unit: "{repo}", kind: "updowncounter"},
	}
	got := collectMetrics(t, reader)
	require.Len(got, len(tests))
	for _, tt := range tests {
		m, ok := got[tt.name]
		require.True(ok, "%s is recorded", tt.name)
		require.Equal(tt.unit, m.Unit, "unit of %s", tt.name)
		var kind string
		var sets []attribute.Set
		switch d := m.Data.(type) {
		case metricdata.Sum[int64]:
			kind = "updowncounter"
			if d.IsMonotonic {
				kind = "counter"
			}
			require.Equal(metricdata.CumulativeTemporality, d.Temporality)
			for _, p := range d.DataPoints {
				sets = append(sets, p.Attributes)
			}
		case metricdata.Histogram[float64]:
			kind = "histogram"
			for _, p := range d.DataPoints {
				sets = append(sets, p.Attributes)
			}
		case metricdata.Gauge[int64]:
			kind = "gauge"
			for _, p := range d.DataPoints {
				sets = append(sets, p.Attributes)
			}
		case metricdata.Gauge[float64]:
			kind = "gauge"
			for _, p := range d.DataPoints {
				sets = append(sets, p.Attributes)
			}
		}
		require.Equal(tt.kind, kind, "kind of %s", tt.name)
		require.NotEmpty(sets, "%s has points", tt.name)
		for _, set := range sets {
			var keys []string
			for _, kv := range set.ToSlice() {
				keys = append(keys, string(kv.Key))
			}
			require.Equal(tt.keys, keys, "attribute keys of %s", tt.name)
		}
	}
}

// The Prometheus names are the ones the sysadmin guide lists.
func TestPusherTelemetry_PrometheusNames(t *testing.T) {
	require := require.New(t)
	reg := prometheus.NewRegistry()
	exporter, err := promexporter.New(promexporter.WithRegisterer(reg))
	require.NoError(err)
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	t.Cleanup(func() { require.NoError(mp.Shutdown(context.Background())) })
	recordAll(t, newTestTelemetry(t, mp, tracenoop.NewTracerProvider()))

	families, err := reg.Gather()
	require.NoError(err)
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	slices.Sort(names)
	require.Equal([]string{
		"abfs_pusher_dagsync_request_count",
		"abfs_pusher_failing_project_count",
		"abfs_pusher_failing_repo_count",
		"abfs_pusher_io_bytes_total",
		"abfs_pusher_mirror_size_bytes",
		"abfs_pusher_oldest_success_age_seconds",
		"abfs_pusher_pool_project_count",
		"abfs_pusher_project_count",
		"abfs_pusher_push_duration_seconds",
		"abfs_pusher_pushes_total",
		"abfs_pusher_repo_count",
		"abfs_pusher_unmirrored_project_count",
		"target_info",
	}, names)
}

func TestPusherTelemetry_Projects(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	pushers := recordAll(t, tel)

	got := collectMetrics(t, reader)
	projects := got["abfs.pusher.project.count"]
	for st := PushStateCreated; st <= PushStatePushPacks; st++ {
		for _, seeded := range []bool{true, false} {
			_, ok := value(projects, stateAttrs(st, seeded)...)
			require.True(ok, "state %s seeded %t is reported, as zero if no project has it", st, seeded)
		}
	}
	requireValue(t, 2, projects, stateAttrs(PushStateSleep, true)...)
	requireValue(t, 0, projects, stateAttrs(PushStateSleep, false)...)
	requireValue(t, 1, projects, stateAttrs(PushStatePushBlobs, false)...)
	requireValue(t, 1, projects, stateAttrs(PushStateFetch, false)...)
	requireValue(t, 0, projects, stateAttrs(PushStateDiff, false)...)
	requireValue(t, 4, got["abfs.pusher.pool.project.count"])
	requireValue(t, 1, got["abfs.pusher.failing_project.count"])
	requireValue(t, 3600, got["abfs.pusher.oldest_success.age"])
	requireValue(t, 1500, got["abfs.pusher.mirror.size"], attribute.Bool("seeded", true))
	requireValue(t, 4000, got["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))
	requireValue(t, 1, got["abfs.pusher.unmirrored_project.count"])
	requireValue(t, 7, got["abfs.pusher.dagsync.request.count"], attribute.String("state", "queued"), attribute.String("type", "blob"))

	// A dagsync that finished must not leave its last counts behind.
	pushers["c"].rec.setDAGSync(nil)
	pushers["c"].rec.setState(PushStateSleep)
	got = collectMetrics(t, reader)
	requireValue(t, 0, got["abfs.pusher.dagsync.request.count"], attribute.String("state", "queued"), attribute.String("type", "blob"))
	requireValue(t, 0, got["abfs.pusher.project.count"], stateAttrs(PushStatePushBlobs, false)...)
	requireValue(t, 1, got["abfs.pusher.project.count"], stateAttrs(PushStateSleep, false)...)
}

func TestPusherTelemetry_OldestSuccess(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	tel.now = func() time.Time { return testNow }
	p := &recordedTestPusher{}
	tel.watchProjects(newRecordedScheduler(t, map[string]*recordedTestPusher{"a": p}))

	// Zero would read as a push that just finished.
	_, ok := collectMetrics(t, reader)["abfs.pusher.oldest_success.age"]
	require.False(ok, "no age before a project is seeded")

	p.rec.setLastSuccess(testNow.Add(-time.Minute))
	requireValue(t, 60, collectMetrics(t, reader)["abfs.pusher.oldest_success.age"])
}

func TestPusherTelemetry_PoolProjects(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	sched := newPushersScheduler(0, 2, 1, 0, func(*ProjectConfig) Pusher { return &recordedTestPusher{} })
	t.Cleanup(func() { require.NoError(sched.Stop()) })
	assigned := 0
	for i := 0; i < 20; i++ {
		p := &ProjectConfig{
			Server:      "example.com",
			Project:     fmt.Sprintf("proj-%d", i),
			URL:         fmt.Sprintf("example.com/proj-%d", i),
			FetchConfig: FetchConfig{PushInterval: time.Hour},
		}
		if sched.cHasher.IsAssignedToCurrentWorker(p.Name().String()) {
			assigned++
		}
		require.NoError(sched.AddProject(p, "test-repo"))
	}
	require.NotZero(assigned)
	require.Less(assigned, 20)
	tel.watchProjects(sched)

	got := collectMetrics(t, reader)
	requireValue(t, 20, got["abfs.pusher.pool.project.count"])
	var own int64
	for _, p := range got["abfs.pusher.project.count"].Data.(metricdata.Sum[int64]).DataPoints {
		own += p.Value
	}
	require.Equal(int64(assigned), own, "each pusher counts only its own projects")
}

func TestPusherTelemetry_NoConfigYet(t *testing.T) {
	tel, reader := newMeteredTelemetry(t)
	tel.watchRepo("repo", &repoRecord{})
	require.Empty(t, collectMetrics(t, reader), "nothing is reported before the first config")
}

func TestPusherTelemetry_Repos(t *testing.T) {
	tel, reader := newMeteredTelemetry(t)
	tel.watchProjects(newRecordedScheduler(t, nil))
	listed := &repoRecord{}
	listed.listed.Store(true)
	failing := &repoRecord{}
	failing.failing.Store(true)
	tel.watchRepo("listed", listed)
	tel.watchRepo("failing", failing)
	tel.watchRepo("new", &repoRecord{})
	tel.watchRepo("new", &repoRecord{})

	got := collectMetrics(t, reader)
	requireValue(t, 1, got["abfs.pusher.repo.count"], attribute.Bool("listed", true))
	requireValue(t, 2, got["abfs.pusher.repo.count"], attribute.Bool("listed", false))
	requireValue(t, 1, got["abfs.pusher.failing_repo.count"])

	for _, name := range []RepoName{"listed", "failing", "new"} {
		tel.unwatchRepo(name)
	}
	got = collectMetrics(t, reader)
	requireValue(t, 0, got["abfs.pusher.repo.count"], attribute.Bool("listed", true))
	requireValue(t, 0, got["abfs.pusher.repo.count"], attribute.Bool("listed", false))
	requireValue(t, 0, got["abfs.pusher.failing_repo.count"])
}

func TestPusherTelemetry_Pushed(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{err: nil, want: "ok"},
		{err: errors.New("fetch failed"), want: "error"},
		{err: fmt.Errorf("push: %w", context.Canceled), want: "canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			require := require.New(t)
			tel, reader := newMeteredTelemetry(t)
			tp, _ := newTestTracerProvider()
			ctx, span := tp.Tracer("test").Start(context.Background(), "push")
			tel.pushed(ctx, tt.err, 90*time.Second, true)
			span.End()

			got := collectMetrics(t, reader)
			result := attribute.String("result", tt.want)
			requireValue(t, 1, got["abfs.pusher.pushes"], result)
			requirePushExemplar(t, span.SpanContext().TraceID(), got)
			points := got["abfs.pusher.push.duration"].Data.(metricdata.Histogram[float64]).DataPoints
			require.Len(points, 1)
			require.Equal(attribute.NewSet(result), points[0].Attributes)
			require.Equal(90.0, points[0].Sum)
			require.Equal(pushDurationBounds, points[0].Bounds)
		})
	}
}

func TestPusherTelemetry_PushedNotSynced(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	tel.pushed(context.Background(), errors.New("init failed"), 0, false)

	got := collectMetrics(t, reader)
	requireValue(t, 1, got["abfs.pusher.pushes"], attribute.String("result", "error"))
	_, ok := got["abfs.pusher.push.duration"]
	require.False(ok, "a push that never synced has no duration")
}

// requirePushExemplar checks that each push point carries the push span as
// exemplar, the duration's only if it has a point.
func requirePushExemplar(t *testing.T, traceID trace.TraceID, got map[string]metricdata.Metrics) {
	t.Helper()
	require := require.New(t)
	pushes := got["abfs.pusher.pushes"].Data.(metricdata.Sum[int64]).DataPoints
	require.NotEmpty(pushes)
	for _, p := range pushes {
		require.Len(p.Exemplars, 1, "the push span is the exemplar of pushes")
		require.Equal(traceID.String(), fmt.Sprintf("%x", p.Exemplars[0].TraceID))
	}
	if m, ok := got["abfs.pusher.push.duration"]; ok {
		for _, p := range m.Data.(metricdata.Histogram[float64]).DataPoints {
			require.Len(p.Exemplars, 1, "the push span is the exemplar of push.duration")
			require.Equal(traceID.String(), fmt.Sprintf("%x", p.Exemplars[0].TraceID))
		}
	}
}

// The collection reads the size of the last refresh, never the disk.
func TestPusherTelemetry_MirrorSizeIsCached(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	p := &recordedTestPusher{}
	dir := mirrorWithPacks(t, 100)
	p.rec.setDir(dir)
	// Set without watchProjects, so no refresh loop runs.
	tel.mu.Lock()
	tel.sched = newRecordedScheduler(t, map[string]*recordedTestPusher{"a": p})
	tel.mu.Unlock()

	got := collectMetrics(t, reader)
	requireValue(t, 1, got["abfs.pusher.unmirrored_project.count"])
	requireValue(t, 0, got["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))

	tel.refreshMirrors()
	got = collectMetrics(t, reader)
	requireValue(t, 0, got["abfs.pusher.unmirrored_project.count"])
	requireValue(t, 100, got["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))

	require.NoError(os.WriteFile(filepath.Join(dir, "objects", "pack", "pack-new.pack"), make([]byte, 50), 0o644))
	requireValue(t, 100, collectMetrics(t, reader)["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))
	tel.refreshMirrors()
	requireValue(t, 150, collectMetrics(t, reader)["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))
}

func TestPusherTelemetry_MirrorRefreshLoop(t *testing.T) {
	require := require.New(t)
	mp, reader := newTestMeterProvider(t)
	tel, err := newPusherTelemetry(mp, tracenoop.NewTracerProvider())
	require.NoError(err)
	t.Cleanup(func() { _ = tel.Close() })
	tel.mirrorInterval = time.Millisecond
	p := &recordedTestPusher{}
	dir := mirrorWithPacks(t, 100)
	p.rec.setDir(dir)
	tel.watchProjects(newRecordedScheduler(t, map[string]*recordedTestPusher{"a": p}))

	require.Eventually(func() bool {
		return p.rec.mirrorBytes.Load() == 100
	}, time.Minute, time.Millisecond, "the loop refreshes the size on its own")
	requireValue(t, 100, collectMetrics(t, reader)["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))

	require.NoError(os.WriteFile(filepath.Join(dir, "objects", "pack", "pack-new.pack"), make([]byte, 50), 0o644))
	require.Eventually(func() bool {
		return p.rec.mirrorBytes.Load() == 150
	}, time.Minute, time.Millisecond, "the loop picks up a new pack")

	require.NoError(tel.Close())
	select {
	case <-tel.mirrorsDone:
	default:
		require.Fail("Close returns after the loop stopped")
	}
	require.NoError(tel.Close(), "a second Close is harmless")
}

func TestPusherTelemetry_CloseUnregisters(t *testing.T) {
	require := require.New(t)
	mp, reader := newTestMeterProvider(t)
	tel, err := newPusherTelemetry(mp, tracenoop.NewTracerProvider())
	require.NoError(err)
	t.Cleanup(func() { _ = tel.Close() })
	recordAll(t, tel)
	require.Len(collectMetrics(t, reader), 12)

	require.NoError(tel.Close())
	var names []string
	for name := range collectMetrics(t, reader) {
		names = append(names, name)
	}
	require.ElementsMatch([]string{"abfs.pusher.pushes", "abfs.pusher.push.duration", "abfs.pusher.io"}, names,
		"only the synchronous instruments keep their points after Close")
}

func TestPusherTelemetry_CloseStopsSweep(t *testing.T) {
	require := require.New(t)
	tel := newTestTelemetry(t, metricnoop.NewMeterProvider(), tracenoop.NewTracerProvider())
	entered := make(chan struct{})
	release := make(chan struct{})
	var reads atomic.Int32
	tel.readMirror = func(string) int64 {
		if reads.Add(1) == 1 {
			close(entered)
			<-release
		}
		return 1
	}
	pushers := map[string]*recordedTestPusher{"a": {}, "b": {}, "c": {}}
	for _, p := range pushers {
		p.rec.setDir(t.TempDir())
	}
	tel.watchProjects(newRecordedScheduler(t, pushers))
	<-entered

	closed := make(chan error, 1)
	go func() { closed <- tel.Close() }()
	require.Eventually(tel.stopped, time.Minute, time.Millisecond)
	close(release)
	require.NoError(<-closed)
	require.Equal(int32(1), reads.Load(), "the sweep stops after the project it was reading")
	var unread int
	for _, p := range pushers {
		if p.rec.mirrorBytes.Load() < 0 {
			unread++
		}
	}
	require.Equal(2, unread)
}

func TestPusherTelemetry_RefreshMirrorsSoon(t *testing.T) {
	require := require.New(t)
	tel := newTestTelemetry(t, metricnoop.NewMeterProvider(), tracenoop.NewTracerProvider())
	tel.mirrorInterval = time.Hour
	swept := make(chan struct{})
	var once sync.Once
	tel.readMirror = func(dir string) int64 {
		once.Do(func() { close(swept) })
		return packBytes(dir)
	}
	early := &recordedTestPusher{}
	early.rec.setDir(t.TempDir())
	pushers := map[string]*recordedTestPusher{"early": early}
	sched := newRecordedScheduler(t, pushers)
	tel.watchProjects(sched)
	// The first sweep has listed the projects before a is added, as at startup.
	<-swept

	p := &recordedTestPusher{}
	p.rec.setDir(mirrorWithPacks(t, 100))
	pushers["a"] = p
	require.NoError(sched.AddProject(recordedProject("a"), "test-repo"))
	tel.refreshMirrorsSoon()
	require.Eventually(func() bool {
		return p.rec.mirrorBytes.Load() == 100
	}, time.Minute, time.Millisecond, "the kick sweeps long before the ticker")
}

func TestGitPusher_NewProjectPusherRefreshesMirrors(t *testing.T) {
	tel := newTestTelemetry(t, metricnoop.NewMeterProvider(), tracenoop.NewTracerProvider())
	g := &GitPusher{telemetry: tel, projectStoragePath: t.TempDir()}
	g.newProjectPusher(recordedProject("a"))
	g.newProjectPusher(recordedProject("b"))
	require.Len(t, tel.kick, 1, "kicks wait as one sweep")
}

// countingHandler counts the payloads it is handed.
type countingHandler struct {
	payloads int
}

func (h *countingHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (h *countingHandler) HandleRPC(_ context.Context, s stats.RPCStats) {
	switch s.(type) {
	case *stats.InPayload, *stats.OutPayload:
		h.payloads++
	}
}

func (h *countingHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (h *countingHandler) HandleConn(context.Context, stats.ConnStats) {}

func TestPusherTelemetry_IOHandler(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	inner := &countingHandler{}
	h := tel.ioHandler(newSkipHandler(inner))
	tp, _ := newTestTracerProvider()
	pushCtx, push := tp.Tracer("test").Start(context.Background(), "push")
	defer push.End()

	ctx := h.TagRPC(pushCtx, &stats.RPCTagInfo{FullMethodName: "/abfs.ABFS/PutObject"})
	h.HandleRPC(ctx, &stats.OutPayload{Client: true, Length: 100})
	h.HandleRPC(ctx, &stats.InPayload{Client: true, Length: 30})
	ctx = h.TagRPC(context.Background(), &stats.RPCTagInfo{FullMethodName: "/abfs.ABFS/PutRefs"})
	h.HandleRPC(ctx, &stats.OutPayload{Client: true, Length: 5})

	got := collectMetrics(t, reader)
	requireValue(t, 105, got["abfs.pusher.io"], attribute.String("direction", "sent"))
	requireValue(t, 30, got["abfs.pusher.io"], attribute.String("direction", "received"))
	require.Equal(1, inner.payloads, "the inner handler still skips the per-object calls")
	for _, p := range got["abfs.pusher.io"].Data.(metricdata.Sum[int64]).DataPoints {
		require.Empty(p.Exemplars, "byte counts take no exemplars")
	}
}

// Collection reads a project's state while its pushes run, which the race
// detector checks.
func TestPusherTelemetry_CollectDuringPush(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	repoPath := filepath.Join(t.TempDir(), "repo.git")
	require.NoError(ensureGitRepo(repoPath))
	require.NoError(os.WriteFile(filepath.Join(repoPath, "config"), []byte(`[core]
	repositoryformatversion = 0
	bare = true
[remote "origin"]
	url = `+filepath.Join(t.TempDir(), "missing.git")+`
	fetch = +refs/heads/*:refs/remotes/origin/*
`), 0o644))
	p := &pusher{
		dirPath:    repoPath,
		shgit:      &shellgit.ShellGit{BinPath: "/usr/bin/git"},
		abfsClient: inmemory.New(),
		store:      &fakeCASStore{objects: make(map[entities.Hash][]byte)},
		config: &ProjectConfig{Server: "example.com", Project: "repo", URL: "example.com/repo",
			FetchConfig: FetchConfig{PushInterval: time.Millisecond}},
		remoteName: "origin",
		state:      PushStateInitialized,
		lastStatus: &binding.ProjectStatus{},
		telemetry:  tel,
	}
	p.rec.setDir(repoPath)
	sched := newPushersScheduler(0, 1, 1, 0, func(*ProjectConfig) Pusher { return p })
	require.NoError(sched.AddProject(p.config, "test-repo"))
	tel.watchProjects(sched)

	require.Eventually(func() bool {
		n, _ := value(collectMetrics(t, reader)["abfs.pusher.pushes"], attribute.String("result", "error"))
		return n >= 3
	}, time.Minute, time.Millisecond, "pushes from a missing remote fail")
	require.NoError(sched.Stop())

	got := collectMetrics(t, reader)
	requireValue(t, 1, got["abfs.pusher.failing_project.count"])
	requireValue(t, 1, got["abfs.pusher.project.count"], stateAttrs(PushStateSleep, false)...)
	requireValue(t, 0, got["abfs.pusher.mirror.size"], attribute.Bool("seeded", false))
}

// putRefsSpanRemote starts a span for each PutRefs, as the gRPC client handler
// does.
type putRefsSpanRemote struct {
	remote.RemoteCloser
	tracer trace.Tracer
}

func (r *putRefsSpanRemote) PutRefs(ctx context.Context, server, project string, refs []entities.RefHash) error {
	_, span := r.tracer.Start(ctx, "put-refs")
	defer span.End()
	return r.RemoteCloser.PutRefs(ctx, server, project, refs)
}

func TestPush_InitFailureEndsCreatedSpanBeforeStatus(t *testing.T) {
	require := require.New(t)
	tp, rec := newTestTracerProvider()
	notDir := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(notDir, nil, 0o644))
	p := &pusher{
		dirPath:    filepath.Join(notDir, "repo.git"),
		abfsClient: &putRefsSpanRemote{RemoteCloser: inmemory.New(), tracer: tp.Tracer("test")},
		store:      &fakeCASStore{objects: make(map[entities.Hash][]byte)},
		config:     &ProjectConfig{Server: "example.com", Project: "repo"},
		state:      PushStateCreated,
		telemetry:  newTestTelemetry(t, metricnoop.NewMeterProvider(), tp),
	}
	require.Error(p.Push(context.Background()), "the mirror cannot be created under a file")

	var names []string
	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range rec.Ended() {
		names = append(names, s.Name())
		byName[s.Name()] = s
	}
	require.Equal([]string{"created", "put-refs", "push"}, names)
	require.False(byName["created"].EndTime().After(byName["put-refs"].StartTime()), "the status write is not part of the created phase")
}

// pushSpanTraceID returns the trace of the one ended push span.
func pushSpanTraceID(t *testing.T, rec *tracetest.SpanRecorder) trace.TraceID {
	var ids []trace.TraceID
	for _, s := range rec.Ended() {
		if s.Name() == "push" {
			ids = append(ids, s.SpanContext().TraceID())
		}
	}
	require.Len(t, ids, 1)
	return ids[0]
}

func TestPush_InitFailureRecordsPush(t *testing.T) {
	require := require.New(t)
	tp, rec := newTestTracerProvider()
	mp, reader := newTestMeterProvider(t)
	notDir := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(notDir, nil, 0o644))
	p := &pusher{
		dirPath:    filepath.Join(notDir, "repo.git"),
		abfsClient: inmemory.New(),
		store:      &fakeCASStore{objects: make(map[entities.Hash][]byte)},
		config:     &ProjectConfig{Server: "example.com", Project: "repo"},
		state:      PushStateCreated,
		telemetry:  newTestTelemetry(t, mp, tp),
	}
	require.Error(p.Push(context.Background()), "the mirror cannot be created under a file")

	got := collectMetrics(t, reader)
	requireValue(t, 1, got["abfs.pusher.pushes"], attribute.String("result", "error"))
	_, ok := got["abfs.pusher.push.duration"]
	require.False(ok, "a push that failed in init has no duration")
	requirePushExemplar(t, pushSpanTraceID(t, rec), got)
}

// statusFailRemote fails to write the project status ref.
type statusFailRemote struct {
	remote.RemoteCloser
}

func (r *statusFailRemote) PutRefs(ctx context.Context, server, project string, refs []entities.RefHash) error {
	for _, ref := range refs {
		if ref.Ref == binding.ProjectStatusRef {
			return errors.New("status write failed")
		}
	}
	return r.RemoteCloser.PutRefs(ctx, server, project, refs)
}

func TestPush_StatusFailureRecordsError(t *testing.T) {
	require := require.New(t)
	tp, rec := newTestTracerProvider()
	mp, reader := newTestMeterProvider(t)
	srv := inmemory.New()
	p := newSourcePusher(t, newTestTelemetry(t, mp, tp), srv)
	p.abfsClient = &statusFailRemote{RemoteCloser: srv}
	require.ErrorContains(p.Push(context.Background()), "failed to put project status")

	got := collectMetrics(t, reader)
	_, ok := value(got["abfs.pusher.pushes"], attribute.String("result", "ok"))
	require.False(ok, "the status failure is the push result")
	requireValue(t, 1, got["abfs.pusher.pushes"], attribute.String("result", "error"))
	requireValue(t, 1, got["abfs.pusher.push.duration"], attribute.String("result", "error"))
	requirePushExemplar(t, pushSpanTraceID(t, rec), got)
}

func TestEndSpan(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		code   codes.Code
		events int
	}{
		{name: "ok", err: nil, code: codes.Unset, events: 0},
		{name: "error", err: errors.New("fetch failed"), code: codes.Error, events: 1},
		{name: "canceled", err: fmt.Errorf("push: %w", context.Canceled), code: codes.Unset, events: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			tp, rec := newTestTracerProvider()
			_, span := tp.Tracer("test").Start(context.Background(), "push")
			endSpan(span, tt.err)
			p := &pusher{}
			_, p.phaseSpan = tp.Tracer("test").Start(context.Background(), "fetch")
			p.endStateSpan(tt.err)
			require.Nil(p.phaseSpan)
			p.endStateSpan(tt.err)

			ended := rec.Ended()
			require.Len(ended, 2, "a second endStateSpan ends nothing")
			for _, s := range ended {
				require.Equal(tt.code, s.Status().Code, "status of %s", s.Name())
				require.Len(s.Events(), tt.events, "events of %s", s.Name())
				if tt.err != nil && tt.events > 0 {
					require.Equal(tt.err.Error(), s.Status().Description)
					require.Equal("exception", s.Events()[0].Name)
				}
			}
		})
	}
}

// uploadHookRemote calls onPut before each object upload.
type uploadHookRemote struct {
	remote.RemoteCloser
	onPut func()
}

func (r *uploadHookRemote) PutObject(ctx context.Context, key entities.Hash, content remote.ContentReadCloser) error {
	r.onPut()
	return r.RemoteCloser.PutObject(ctx, key, content)
}

// newSourceRepo returns a git repository with one commit on main.
func newSourceRepo(t *testing.T) string {
	src := filepath.Join(t.TempDir(), "src")
	run := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
			"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run(filepath.Dir(src), "init", "-b", "main", src)
	require.NoError(t, os.WriteFile(filepath.Join(src, "f.txt"), []byte("hello"), 0o644))
	run(src, "add", ".")
	run(src, "commit", "-m", "first")
	return src
}

// newSourcePusher returns a pusher of a fresh source repository, which reads
// and writes srv.
func newSourcePusher(t *testing.T, tel *pusherTelemetry, srv remote.RemoteCloser) *pusher {
	repoPath := filepath.Join(t.TempDir(), "repo.git")
	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: filepath.Join(repoPath, pushedRefsFile),
		shgit:          &shellgit.ShellGit{BinPath: "/usr/bin/git"},
		abfsClient:     srv,
		store:          remote.NewRemoteStore(srv),
		deepTreeMap:    make(map[entities.Hash]entities.Hash),
		config: &ProjectConfig{Server: "example.com", Project: "repo", URL: newSourceRepo(t),
			FetchConfig: FetchConfig{
				PushInterval:    time.Hour,
				Workers:         4,
				FetchRefSpecs:   []string{"+refs/heads/*:refs/heads/*"},
				PackingStrategy: binding.PackingStrategyCommits,
			}},
		remoteName: "origin",
		state:      PushStateCreated,
		telemetry:  tel,
	}
	p.rec.setDir(repoPath)
	return p
}

func TestPusherTelemetry_SuccessfulPush(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	srv := inmemory.New()
	p := newSourcePusher(t, tel, srv)
	// A collection while dagsync uploads teaches the telemetry its state and
	// type pairs.
	var once sync.Once
	var uploadCollectErr error
	p.abfsClient = &uploadHookRemote{RemoteCloser: srv, onPut: func() {
		if p.rec.snapshot().dag == nil {
			return
		}
		once.Do(func() {
			var rm metricdata.ResourceMetrics
			uploadCollectErr = reader.Collect(context.Background(), &rm)
		})
	}}
	sched := newPushersScheduler(0, 1, 1, 0, func(*ProjectConfig) Pusher { return p })
	require.NoError(sched.AddProject(p.config, "test-repo"))
	tel.watchProjects(sched)

	require.Eventually(func() bool {
		_, ok := value(collectMetrics(t, reader)["abfs.pusher.pushes"], attribute.String("result", "ok"))
		return ok
	}, time.Minute, 10*time.Millisecond, "the push succeeds")
	require.NoError(sched.Stop())
	require.NoError(uploadCollectErr)

	got := collectMetrics(t, reader)
	requireValue(t, 1, got["abfs.pusher.pushes"], attribute.String("result", "ok"))
	requireValue(t, 1, got["abfs.pusher.project.count"], stateAttrs(PushStateSleep, true)...)
	requireValue(t, 0, got["abfs.pusher.failing_project.count"])
	_, ok := got["abfs.pusher.oldest_success.age"]
	require.True(ok, "a seeded project has an age")
	dag, _ := got["abfs.pusher.dagsync.request.count"].Data.(metricdata.Sum[int64])
	points := dag.DataPoints
	require.NotEmpty(points, "the pairs seen during the upload stay reported")
	for _, pt := range points {
		require.Zero(pt.Value, "no dagsync runs after the push: %v", pt.Attributes.ToSlice())
	}
	requireValue(t, 0, got["abfs.pusher.dagsync.request.count"], attribute.String("state", "queued"), attribute.String("type", "blob"))
}

// blockingLister lists nothing until its repo is removed.
type blockingLister struct{}

func (blockingLister) ListProjects(ctx context.Context) ([]*ProjectConfig, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockingLister) Stat() RepoStat { return RepoStat{} }

func TestGitPusher_RemovedRepoIsUnwatched(t *testing.T) {
	tel, reader := newMeteredTelemetry(t)
	g := NewGitPusher(&NewGitPusherArgs{})
	g.telemetry = tel
	g.projectSched = newRecordedScheduler(t, nil)
	tel.watchProjects(g.projectSched)
	g.repoSched = newRepoScheduler(func(c *RepoConfig) ProjectLister {
		tel.watchRepo(c.Name(), &repoRecord{})
		return blockingLister{}
	}, g.projectSched)
	repo := &RepoConfig{Manifest: ManifestConfig{Server: "example.com", Project: "manifest"}}

	g.handleReposChange(&GitPusherPoolConfig{Repos: []*RepoConfig{repo}})
	g.poolConfig = &GitPusherPoolConfig{Repos: []*RepoConfig{repo}}
	requireValue(t, 1, collectMetrics(t, reader)["abfs.pusher.repo.count"], attribute.Bool("listed", false))

	g.handleReposChange(&GitPusherPoolConfig{})
	requireValue(t, 0, collectMetrics(t, reader)["abfs.pusher.repo.count"], attribute.Bool("listed", false))
}

func TestNewRepoWatcher_WatchesRepo(t *testing.T) {
	require := require.New(t)
	tel, reader := newMeteredTelemetry(t)
	tel.watchProjects(newRecordedScheduler(t, nil))
	g := NewGitPusher(&NewGitPusherArgs{})
	g.telemetry = tel
	config := &RepoConfig{Manifest: ManifestConfig{Server: "example.com", Project: "manifest"}}

	w := newRepoWatcher(config, g).(*RepoWatcher)
	tel.mu.Lock()
	rec := tel.repoByName[config.Name()]
	tel.mu.Unlock()
	require.Same(&w.rec, rec, "the watcher's own record is read")
	requireValue(t, 1, collectMetrics(t, reader)["abfs.pusher.repo.count"], attribute.Bool("listed", false))
}
