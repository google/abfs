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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/stats"

	"github.com/google/abfs/shared/dagsync"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/telemetry/keys"
	"github.com/google/abfs/shared/version"
)

const scopeName = "github.com/google/abfs/gitpusher"

// Push durations range from seconds for an update to hours for the first push
// of a large project.
var pushDurationBounds = []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400}

const mirrorRefreshInterval = 30 * time.Second

type pusherTelemetry struct {
	tracer trace.Tracer

	pushes          metric.Int64Counter
	pushDuration    metric.Float64Histogram
	io              metric.Int64Counter
	projects        metric.Int64ObservableUpDownCounter
	poolProjects    metric.Int64ObservableGauge
	failingProjects metric.Int64ObservableUpDownCounter
	oldestSuccess   metric.Float64ObservableGauge
	mirrorSize      metric.Int64ObservableUpDownCounter
	unmirrored      metric.Int64ObservableUpDownCounter
	dagRequests     metric.Int64ObservableUpDownCounter
	repos           metric.Int64ObservableUpDownCounter
	failingRepos    metric.Int64ObservableUpDownCounter
	registration    metric.Registration

	sent           metric.AddOption
	received       metric.AddOption
	now            func() time.Time
	mirrorInterval time.Duration
	readMirror     func(gitDir string) int64
	stop           chan struct{}
	kick           chan struct{}

	mu          sync.Mutex
	sched       *pushersScheduler
	repoByName  map[RepoName]*repoRecord
	dagKeys     map[[2]string]bool
	closed      bool
	mirrorsDone chan struct{}
}

func newPusherTelemetry(mp metric.MeterProvider, tp trace.TracerProvider) (*pusherTelemetry, error) {
	meter := mp.Meter(scopeName, metric.WithInstrumentationVersion(version.Version()))
	t := &pusherTelemetry{
		tracer:         tp.Tracer(scopeName, trace.WithInstrumentationVersion(version.Version())),
		sent:           metric.WithAttributeSet(attribute.NewSet(attribute.String("direction", "sent"))),
		received:       metric.WithAttributeSet(attribute.NewSet(attribute.String("direction", "received"))),
		now:            time.Now,
		mirrorInterval: mirrorRefreshInterval,
		readMirror:     packBytes,
		stop:           make(chan struct{}),
		kick:           make(chan struct{}, 1),
		repoByName:     make(map[RepoName]*repoRecord),
		dagKeys:        make(map[[2]string]bool),
	}
	var errs []error
	add := func(err error) {
		errs = append(errs, err)
	}
	var err error
	t.pushes, err = meter.Int64Counter("abfs.pusher.pushes", metric.WithUnit("{push}"),
		metric.WithDescription("Project pushes by result."))
	add(err)
	t.pushDuration, err = meter.Float64Histogram("abfs.pusher.push.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of a project push, from fetch to the end of upload."),
		metric.WithExplicitBucketBoundaries(pushDurationBounds...))
	add(err)
	t.io, err = meter.Int64Counter("abfs.pusher.io", metric.WithUnit("By"),
		metric.WithDescription("Bytes sent to and received from the ABFS server."))
	add(err)
	t.projects, err = meter.Int64ObservableUpDownCounter("abfs.pusher.project.count", metric.WithUnit("{project}"),
		metric.WithDescription("Projects of this pusher by push state and whether they were pushed successfully at least once."))
	add(err)
	t.poolProjects, err = meter.Int64ObservableGauge("abfs.pusher.pool.project.count", metric.WithUnit("{project}"),
		metric.WithDescription("Projects in the manifests of the whole pusher pool."))
	add(err)
	t.failingProjects, err = meter.Int64ObservableUpDownCounter("abfs.pusher.failing_project.count", metric.WithUnit("{project}"),
		metric.WithDescription("Projects of this pusher whose last push failed."))
	add(err)
	t.oldestSuccess, err = meter.Float64ObservableGauge("abfs.pusher.oldest_success.age", metric.WithUnit("s"),
		metric.WithDescription("Time since the least recent last successful push among the seeded projects."))
	add(err)
	t.mirrorSize, err = meter.Int64ObservableUpDownCounter("abfs.pusher.mirror.size", metric.WithUnit("By"),
		metric.WithDescription("Size of the pack files in the local mirrors, by whether the project is seeded."))
	add(err)
	t.unmirrored, err = meter.Int64ObservableUpDownCounter("abfs.pusher.unmirrored_project.count", metric.WithUnit("{project}"),
		metric.WithDescription("Projects of this pusher whose local mirror is not initialized yet."))
	add(err)
	t.dagRequests, err = meter.Int64ObservableUpDownCounter("abfs.pusher.dagsync.request.count", metric.WithUnit("{request}"),
		metric.WithDescription("Upload requests of the running pushes by dagsync state and type."))
	add(err)
	t.repos, err = meter.Int64ObservableUpDownCounter("abfs.pusher.repo.count", metric.WithUnit("{repo}"),
		metric.WithDescription("Watched manifest repositories by whether they were listed successfully at least once."))
	add(err)
	t.failingRepos, err = meter.Int64ObservableUpDownCounter("abfs.pusher.failing_repo.count", metric.WithUnit("{repo}"),
		metric.WithDescription("Watched manifest repositories whose last listing failed."))
	add(err)
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("failed to create git-pusher metrics: %w", err)
	}
	t.registration, err = meter.RegisterCallback(t.observe, t.projects, t.poolProjects, t.failingProjects,
		t.oldestSuccess, t.mirrorSize, t.unmirrored, t.dagRequests, t.repos, t.failingRepos)
	if err != nil {
		return nil, fmt.Errorf("failed to register git-pusher metrics: %w", err)
	}
	return t, nil
}

// Close waits for a running mirror refresh to finish.
func (t *pusherTelemetry) Close() error {
	err := t.registration.Unregister()
	t.mu.Lock()
	if !t.closed {
		t.closed = true
		close(t.stop)
	}
	done := t.mirrorsDone
	t.mu.Unlock()
	if done != nil {
		<-done
	}
	return err
}

func pushResult(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

// pushed counts every push attempt. A push that failed in init has no
// duration, since its sync never started.
func (t *pusherTelemetry) pushed(ctx context.Context, err error, d time.Duration, synced bool) {
	result := metric.WithAttributeSet(attribute.NewSet(attribute.String("result", pushResult(err))))
	t.pushes.Add(ctx, 1, result)
	if synced {
		t.pushDuration.Record(ctx, d.Seconds(), result)
	}
}

func (t *pusherTelemetry) watchProjects(sched *pushersScheduler) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sched = sched
	if t.closed || t.mirrorsDone != nil {
		return
	}
	t.mirrorsDone = make(chan struct{})
	go t.refreshMirrorsLoop(t.mirrorsDone)
}

// refreshMirrorsLoop keeps the disk reads for the mirror size out of the
// collection, which must not wait on I/O.
func (t *pusherTelemetry) refreshMirrorsLoop(done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(t.mirrorInterval)
	defer ticker.Stop()
	for {
		// A select picks at random among ready cases, so a closed stop alone
		// does not keep a ready ticker from starting another sweep.
		if t.stopped() {
			return
		}
		t.refreshMirrors()
		select {
		case <-t.stop:
			return
		case <-ticker.C:
		case <-t.kick:
		}
	}
}

// refreshMirrorsSoon starts a sweep without waiting for the ticker, so the
// mirrors of new projects do not read as unmirrored until the next tick.
func (t *pusherTelemetry) refreshMirrorsSoon() {
	select {
	case t.kick <- struct{}{}:
	default:
	}
}

func (t *pusherTelemetry) stopped() bool {
	select {
	case <-t.stop:
		return true
	default:
		return false
	}
}

// refreshMirrors stops between projects once Close is called, as Close waits
// for it.
func (t *pusherTelemetry) refreshMirrors() {
	t.mu.Lock()
	sched := t.sched
	t.mu.Unlock()
	if sched == nil {
		return
	}
	pushers, _ := sched.pushersAndPoolSize()
	for _, p := range pushers {
		if t.stopped() {
			return
		}
		if rp, ok := p.(recordedPusher); ok {
			rec := rp.record()
			rec.mirrorBytes.Store(t.readMirror(rec.dirPath))
		}
	}
}

func (t *pusherTelemetry) watchRepo(name RepoName, rec *repoRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.repoByName[name] = rec
}

func (t *pusherTelemetry) unwatchRepo(name RepoName) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.repoByName, name)
}

func (t *pusherTelemetry) observe(_ context.Context, o metric.Observer) error {
	t.mu.Lock()
	sched := t.sched
	repos := make([]*repoRecord, 0, len(t.repoByName))
	for _, r := range t.repoByName {
		repos = append(repos, r)
	}
	t.mu.Unlock()
	if sched == nil {
		return nil
	}

	pushers, pool := sched.pushersAndPoolSize()
	var states [PushStatePushPacks + 1][2]int64
	dag := make(map[[2]string]int64)
	var failing, unmirrored, mirrorSeeded, mirrorPending int64
	var oldest time.Time
	for _, p := range pushers {
		rp, ok := p.(recordedPusher)
		if !ok {
			continue
		}
		rec := rp.record()
		st := rec.snapshot()
		seeded := !st.lastSuccess.IsZero()
		if st.state >= PushStateCreated && st.state <= PushStatePushPacks {
			states[st.state][boolIndex(seeded)]++
		}
		if st.failing {
			failing++
		}
		if seeded && (oldest.IsZero() || st.lastSuccess.Before(oldest)) {
			oldest = st.lastSuccess
		}
		switch size := rec.mirrorBytes.Load(); {
		case size < 0:
			unmirrored++
		case seeded:
			mirrorSeeded += size
		default:
			mirrorPending += size
		}
		if st.dag != nil {
			for state, types := range st.dag.Stats().States {
				for typ, count := range types {
					dag[[2]string{state, typ}] += count
				}
			}
		}
	}

	// Every state is reported, as zero if no project has it, so a sum over
	// pushers is complete.
	for st := PushStateCreated; st <= PushStatePushPacks; st++ {
		for _, seeded := range []bool{false, true} {
			o.ObserveInt64(t.projects, states[st][boolIndex(seeded)], metric.WithAttributes(
				attribute.String("state", st.String()), attribute.Bool("seeded", seeded)))
		}
	}
	o.ObserveInt64(t.poolProjects, int64(pool))
	o.ObserveInt64(t.failingProjects, failing)
	// Zero would read as a push that just finished, so the age waits for a
	// seeded project.
	if !oldest.IsZero() {
		o.ObserveFloat64(t.oldestSuccess, t.now().Sub(oldest).Seconds())
	}
	o.ObserveInt64(t.mirrorSize, mirrorSeeded, metric.WithAttributes(attribute.Bool("seeded", true)))
	o.ObserveInt64(t.mirrorSize, mirrorPending, metric.WithAttributes(attribute.Bool("seeded", false)))
	o.ObserveInt64(t.unmirrored, unmirrored)
	// Pairs seen before are reported as zero once no dagsync runs, so a
	// finished upload does not read as a missing series.
	t.mu.Lock()
	for key := range dag {
		t.dagKeys[key] = true
	}
	dagKeys := make([][2]string, 0, len(t.dagKeys))
	for key := range t.dagKeys {
		dagKeys = append(dagKeys, key)
	}
	t.mu.Unlock()
	for _, key := range dagKeys {
		o.ObserveInt64(t.dagRequests, dag[key], metric.WithAttributes(
			attribute.String("state", key[0]), attribute.String("type", key[1])))
	}

	var listed, failingRepos int64
	for _, r := range repos {
		if r.listed.Load() {
			listed++
		}
		if r.failing.Load() {
			failingRepos++
		}
	}
	o.ObserveInt64(t.repos, listed, metric.WithAttributes(attribute.Bool("listed", true)))
	o.ObserveInt64(t.repos, int64(len(repos))-listed, metric.WithAttributes(attribute.Bool("listed", false)))
	o.ObserveInt64(t.failingRepos, failingRepos)
	return nil
}

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}

// packBytes returns the size of the pack files of a bare git repository, or -1
// when the repository is not initialized yet. Loose objects are not counted.
func packBytes(gitDir string) int64 {
	entries, err := os.ReadDir(filepath.Join(gitDir, "objects", "pack"))
	if err != nil {
		return -1
	}
	var total int64
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".pack") {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

type recordedPusher interface {
	record() *projectRecord
}

var _ recordedPusher = (*pusher)(nil)

func (s *pusher) record() *projectRecord {
	return &s.rec
}

type dagStatser interface {
	Stats() dagsync.Stats
}

// projectRecord keeps a copy of the push state that the metrics read, since
// the pusher writes its own fields without a lock.
type projectRecord struct {
	dirPath string
	// mirrorBytes is the pack size from the last refresh, -1 while the mirror
	// is not initialized or not read yet.
	mirrorBytes atomic.Int64

	mu          sync.Mutex
	state       PushState
	lastSuccess time.Time
	failing     bool
	dag         dagStatser
}

type projectSnapshot struct {
	state       PushState
	lastSuccess time.Time
	failing     bool
	dag         dagStatser
}

func (r *projectRecord) setDir(dirPath string) {
	r.dirPath = dirPath
	r.mirrorBytes.Store(-1)
}

func (r *projectRecord) snapshot() projectSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return projectSnapshot{state: r.state, lastSuccess: r.lastSuccess, failing: r.failing, dag: r.dag}
}

func (r *projectRecord) setState(st PushState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = st
}

func (r *projectRecord) setLastSuccess(t time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastSuccess = t
}

func (r *projectRecord) setFailing(failing bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failing = failing
}

// setDAGSync takes nil, not a nil *dagsync.DAGSync, when no dagsync runs.
func (r *projectRecord) setDAGSync(d dagStatser) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dag = d
}

type repoRecord struct {
	listed  atomic.Bool
	failing atomic.Bool
}

// ioHandler counts the payload bytes of every call, also the per-object calls
// that skipHandler hides from tracing.
type ioHandler struct {
	inner     stats.Handler
	telemetry *pusherTelemetry
}

var _ stats.Handler = (*ioHandler)(nil)

func (t *pusherTelemetry) ioHandler(inner stats.Handler) stats.Handler {
	return &ioHandler{inner: inner, telemetry: t}
}

func (h *ioHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	if h.inner == nil {
		return ctx
	}
	return h.inner.TagRPC(ctx, info)
}

func (h *ioHandler) HandleRPC(ctx context.Context, s stats.RPCStats) {
	// Byte counts gain nothing from exemplars, and the push context would offer
	// every message to the exemplar reservoir under its lock.
	switch st := s.(type) {
	case *stats.OutPayload:
		h.telemetry.io.Add(context.Background(), int64(st.Length), h.telemetry.sent)
	case *stats.InPayload:
		h.telemetry.io.Add(context.Background(), int64(st.Length), h.telemetry.received)
	}
	if h.inner != nil {
		h.inner.HandleRPC(ctx, s)
	}
}

func (h *ioHandler) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	if h.inner == nil {
		return ctx
	}
	return h.inner.TagConn(ctx, info)
}

func (h *ioHandler) HandleConn(ctx context.Context, s stats.ConnStats) {
	if h.inner != nil {
		h.inner.HandleConn(ctx, s)
	}
}

// The default sampler always traces a push with first set.
func (t *pusherTelemetry) startPush(ctx context.Context, project string, first bool) (context.Context, trace.Span) {
	return t.tracer.Start(ctx, "push", trace.WithAttributes(
		keys.PushFirst.Bool(first),
		attribute.String("abfs.project", project),
	))
}

// skippedMethods are the per-object calls of a push, which get no span.
var skippedMethods = map[string]bool{
	"/" + pb.ABFS_ServiceDesc.ServiceName + "/PutObject":    true,
	"/" + pb.ABFS_ServiceDesc.ServiceName + "/GetObject":    true,
	"/" + pb.ABFS_ServiceDesc.ServiceName + "/AddMapResult": true,
	"/" + pb.ABFS_ServiceDesc.ServiceName + "/MapResults":   true,
}

type skippedKey struct{}

// skipHandler is needed as an otelgrpc filter still sends the trace header, and
// the inner HandleRPC of a skipped call would end the push span in its context.
type skipHandler struct {
	inner stats.Handler
}

var _ stats.Handler = (*skipHandler)(nil)

func newSkipHandler(inner stats.Handler) *skipHandler {
	return &skipHandler{inner: inner}
}

func (h *skipHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	if skippedMethods[info.FullMethodName] {
		return context.WithValue(ctx, skippedKey{}, true)
	}
	return h.inner.TagRPC(ctx, info)
}

func (h *skipHandler) HandleRPC(ctx context.Context, s stats.RPCStats) {
	if ctx.Value(skippedKey{}) != nil {
		return
	}
	h.inner.HandleRPC(ctx, s)
}

func (h *skipHandler) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	return h.inner.TagConn(ctx, info)
}

func (h *skipHandler) HandleConn(ctx context.Context, s stats.ConnStats) {
	h.inner.HandleConn(ctx, s)
}

func (g *GitPusher) statsHandler() stats.Handler {
	if g.clientHandler == nil {
		return g.telemetry.ioHandler(nil)
	}
	return g.telemetry.ioHandler(newSkipHandler(g.clientHandler))
}

// setState starts a state span only when the push span in ctx records.
func (s *pusher) setState(ctx context.Context, st PushState) {
	s.state = st
	s.rec.setState(st)
	s.endStateSpan(nil)
	if st == PushStateSleep || st == PushStateInitialized {
		return
	}
	push := trace.SpanFromContext(ctx)
	if !push.IsRecording() {
		return
	}
	_, s.phaseSpan = s.telemetry.tracer.Start(ctx, st.String())
	if s.remoteStats != nil {
		s.phaseWait, s.phaseSent = s.remoteStats()
	}
}

// The remote wait and bytes count all pushes of the process.
func (s *pusher) endStateSpan(err error) {
	if s.phaseSpan == nil {
		return
	}
	if s.remoteStats != nil {
		wait, sent := s.remoteStats()
		s.phaseSpan.SetAttributes(
			attribute.Float64("abfs.process.remote_wait_seconds", (wait-s.phaseWait).Seconds()),
			attribute.Int64("abfs.process.remote_bytes_sent", sent-s.phaseSent),
		)
	}
	endSpan(s.phaseSpan, err)
	s.phaseSpan = nil
}

// phaseCtx parents a call's spans on the open phase span.
func (s *pusher) phaseCtx(ctx context.Context) context.Context {
	if s.phaseSpan == nil {
		return ctx
	}
	return trace.ContextWithSpan(ctx, s.phaseSpan)
}

func (s *pusher) setStateAttributes(kv ...attribute.KeyValue) {
	if s.phaseSpan != nil {
		s.phaseSpan.SetAttributes(kv...)
	}
}

func (s *pusher) inSpan(ctx context.Context, name string, fn func(ctx context.Context) error) error {
	if s.phaseSpan == nil {
		return fn(ctx)
	}
	ctx, span := s.telemetry.tracer.Start(trace.ContextWithSpan(ctx, s.phaseSpan), name)
	err := fn(ctx)
	endSpan(span, err)
	return err
}

func endSpan(span trace.Span, err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func (g *GitPusher) remoteStats() (time.Duration, int64) {
	var wait time.Duration
	var sent int64
	if g.limitedRemote != nil {
		wait = g.limitedRemote.WaitTime()
	}
	if g.abfsClient != nil {
		sent = g.abfsClient.Stat().BytesSent
	}
	return wait, sent
}
