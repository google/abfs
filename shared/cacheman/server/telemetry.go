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
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/version"
)

const scopeName = "github.com/google/abfs/shared/cacheman/server"

var (
	fetchDurationBuckets = []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 120, 300}
	timeHitRatioBuckets  = []float64{0.0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 0.95, 0.99, 1.0}

	idleBuilders  = attribute.NewSet(attribute.String("builders", "idle"))
	busyBuilders  = attribute.NewSet(attribute.String("builders", "busy"))
	prepareChecks = attribute.NewSet(attribute.String("phase", "prepare"))
	lookupChecks  = attribute.NewSet(attribute.String("phase", "lookup"))
	cleanChecks   = attribute.NewSet(attribute.String("phase", "clean"))
)

// telemetryState is the cacheman state that the observable instruments read at collection.
type telemetryState interface {
	oldestServerRPCAge(now time.Time) time.Duration
	buildProgress(now time.Time) buildProgressState
}

// cachemanTelemetry records the cacheman metrics that are not part of shared/metrics.
type cachemanTelemetry struct {
	steps         metric.Int64Counter
	lookupMisses  metric.Int64Counter
	notLookedUp   metric.Int64Counter
	rejected      metric.Int64Counter
	stepTime      metric.Float64Counter
	savedCPUTime  metric.Float64Counter
	timeHitRatio  metric.Float64Histogram
	fetchWait     metric.Float64Histogram
	fetchDuration metric.Float64Histogram

	registration metric.Registration
}

func newCachemanTelemetry(mp metric.MeterProvider, state telemetryState) (*cachemanTelemetry, error) {
	meter := mp.Meter(scopeName, metric.WithInstrumentationVersion(version.Version()))
	t := &cachemanTelemetry{}
	var (
		rpcAge, stall metric.Float64ObservableGauge
		runs, checks  metric.Int64ObservableUpDownCounter
		errs          [13]error
	)
	t.steps, errs[0] = meter.Int64Counter("abfs.build.steps",
		metric.WithDescription("Build steps that completed, by run type."),
		metric.WithUnit("{step}"))
	t.lookupMisses, errs[1] = meter.Int64Counter("abfs.build.cache.lookup_misses",
		metric.WithDescription("Build steps executed because the cache had no usable response, by reason."),
		metric.WithUnit("{step}"))
	t.notLookedUp, errs[2] = meter.Int64Counter("abfs.build.steps.not_looked_up",
		metric.WithDescription("Build steps executed without a cache lookup, by reason."),
		metric.WithUnit("{step}"))
	t.rejected, errs[3] = meter.Int64Counter("abfs.build.cache.rejected_responses",
		metric.WithDescription("Cached responses that builds did not use, by reason."),
		metric.WithUnit("{response}"))
	t.stepTime, errs[4] = meter.Float64Counter("abfs.build.step.time",
		metric.WithDescription("Run time of build steps: source=cache is the time measured by the builds that produced the cached steps, source=executed is the time of the steps executed after a cache miss, source=not_looked_up is the time of the steps executed without a cache lookup."),
		metric.WithUnit("s"))
	t.savedCPUTime, errs[5] = meter.Float64Counter("abfs.build.cache.saved_cpu_time",
		metric.WithDescription("User and system CPU time of the build steps taken from the cache, as measured by the builds that produced them."),
		metric.WithUnit("s"))
	t.timeHitRatio, errs[6] = meter.Float64Histogram("abfs.build.cache.time_hit.ratio",
		metric.WithDescription("Ratio (0.0 to 1.0) of step run time taken from the cache in a build, each step weighted by its run time."),
		metric.WithUnit("1"),
		metric.WithExplicitBucketBoundaries(timeHitRatioBuckets...))
	t.fetchWait, errs[7] = meter.Float64Histogram("abfs.cacheman.fetch.wait_time",
		metric.WithDescription("Time a fetch request waited in the cacheman queue before a worker took it."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(fetchDurationBuckets...))
	t.fetchDuration, errs[8] = meter.Float64Histogram("abfs.cacheman.fetch.duration",
		metric.WithDescription("Time a cacheman worker took to fetch a requested item from the server and store it."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(fetchDurationBuckets...))
	rpcAge, errs[9] = meter.Float64ObservableGauge("abfs.cacheman.server_rpc.oldest.age",
		metric.WithDescription("Age of the oldest RPC that cacheman has open to the ABFS server, 0 when none is open."),
		metric.WithUnit("s"))
	runs, errs[10] = meter.Int64ObservableUpDownCounter("abfs.build.active_ninja_runs",
		metric.WithDescription("Ninja runs on the node that reported their progress in the last 3 report intervals."),
		metric.WithUnit("{run}"))
	stall, errs[11] = meter.Float64ObservableGauge("abfs.build.progress.stall",
		metric.WithDescription("Longest time a ninja run on the node has gone without progress, by whether any of its builders runs a step, 0 when no run is in that class."),
		metric.WithUnit("s"))
	checks, errs[12] = meter.Int64ObservableUpDownCounter("abfs.build.cache.active_checks",
		metric.WithDescription("Cache checks open in the ninja runs on the node, by phase."),
		metric.WithUnit("{check}"))
	if err := errors.Join(errs[:]...); err != nil {
		return nil, fmt.Errorf("failed to create cacheman instruments: %w", err)
	}

	var err error
	t.registration, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		now := time.Now()
		o.ObserveFloat64(rpcAge, state.oldestServerRPCAge(now).Seconds())
		p := state.buildProgress(now)
		o.ObserveInt64(runs, p.runs)
		o.ObserveFloat64(stall, p.stallIdle.Seconds(), metric.WithAttributeSet(idleBuilders))
		o.ObserveFloat64(stall, p.stallBusy.Seconds(), metric.WithAttributeSet(busyBuilders))
		o.ObserveInt64(checks, p.checksPrepare, metric.WithAttributeSet(prepareChecks))
		o.ObserveInt64(checks, p.checksLookup, metric.WithAttributeSet(lookupChecks))
		o.ObserveInt64(checks, p.checksClean, metric.WithAttributeSet(cleanChecks))
		return nil
	}, rpcAge, runs, stall, checks)
	if err != nil {
		return nil, fmt.Errorf("failed to register cacheman metric callback: %w", err)
	}
	return t, nil
}

// fetchDequeued records how long a fetch of kind waited in the queue.
func (t *cachemanTelemetry) fetchDequeued(ctx context.Context, kind string, wait time.Duration) {
	t.fetchWait.Record(ctx, wait.Seconds(), metric.WithAttributes(attribute.String("type", kind)))
}

// fetched records a fetch of kind that took d and ended with err.
func (t *cachemanTelemetry) fetched(ctx context.Context, kind string, d time.Duration, err error) {
	t.fetchDuration.Record(ctx, d.Seconds(), metric.WithAttributes(
		attribute.String("type", kind),
		attribute.String("result", fetchResultLabel(err)),
	))
}

// stepsReported records the step counts and run times of a finished build. Label values
// that the client sends are mapped to fixed lists.
func (t *cachemanTelemetry) stepsReported(ctx context.Context, req *protocol.PushBuildMetricsReq) {
	steps := req.Steps
	build := []attribute.KeyValue{
		attribute.String("build_goal", req.BuildGoal),
		attribute.String("status", req.Status),
		attribute.String("android_target", req.AndroidTarget),
	}
	with := func(key, value string) metric.MeasurementOption {
		return metric.WithAttributes(append(build[:len(build):len(build)], attribute.String(key, value))...)
	}

	for runType, n := range steps.RunTypes {
		t.steps.Add(ctx, int64(n), with("run_type", boundedLabel(runType, buildRunTypes)))
	}
	for reason, n := range steps.MissReasons {
		t.lookupMisses.Add(ctx, int64(n), with("reason", boundedLabel(reason, buildMissReasons)))
	}
	for reason, n := range steps.NotLookedUp {
		t.notLookedUp.Add(ctx, int64(n), with("reason", boundedLabel(reason, buildNotLookedUpReasons)))
	}
	for reason, n := range steps.RejectedResponses {
		t.rejected.Add(ctx, int64(n), with("reason", boundedLabel(reason, buildRejectReasons)))
	}

	if !validSeconds(steps.CacheHitRunSecs) || !validSeconds(steps.CacheHitCPUSecs) || !validSeconds(steps.ExecutedRunSecs) || !validSeconds(steps.NotLookedUpRunSecs) {
		return
	}
	t.stepTime.Add(ctx, steps.CacheHitRunSecs, with("source", "cache"))
	t.stepTime.Add(ctx, steps.ExecutedRunSecs, with("source", "executed"))
	t.stepTime.Add(ctx, steps.NotLookedUpRunSecs, with("source", "not_looked_up"))
	t.savedCPUTime.Add(ctx, steps.CacheHitCPUSecs, metric.WithAttributes(build...))
	if total := steps.CacheHitRunSecs + steps.ExecutedRunSecs; total > 0 {
		t.timeHitRatio.Record(ctx, steps.CacheHitRunSecs/total, metric.WithAttributes(build...))
	}
}

// Close unregisters the observable instruments.
func (t *cachemanTelemetry) Close() error {
	return t.registration.Unregister()
}
