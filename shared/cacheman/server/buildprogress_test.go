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
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/instance"
)

func newBuildProgressCacheMan(enabled bool) *CacheMan {
	c := &CacheMan{
		printer: new(DefaultPrinter),
		config:  &instance.Config{RecordClientMetrics: true},
	}
	c.recordMetrics.Store(enabled)
	return c
}

func TestBuildRuns_Aggregate(t *testing.T) {
	c := newBuildProgressCacheMan(true)
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, StallSecs: 100, ChecksPrepare: 1, ChecksLookup: 2}, t0)
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "b", IntervalSecs: 15, StallSecs: 50, ChecksPrepare: 3}, t0.Add(10*time.Second))
	require.Equal(t, buildProgressState{runs: 2, stallIdle: 110 * time.Second, checksPrepare: 4, checksLookup: 2}, c.buildProgress(t0.Add(10*time.Second)))

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "c", IntervalSecs: 15, StallSecs: 20, BuildersBusy: 2, ChecksLookup: 4, ChecksClean: 5}, t0.Add(10*time.Second))
	require.Equal(t, buildProgressState{
		runs:          3,
		stallIdle:     110 * time.Second,
		stallBusy:     20 * time.Second,
		checksPrepare: 4,
		checksLookup:  6,
		checksClean:   5,
	}, c.buildProgress(t0.Add(10*time.Second)))

	// A new report of a run replaces its previous one.
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, BuildersBusy: 1}, t0.Add(15*time.Second))
	require.Equal(t, buildProgressState{
		runs:          3,
		stallIdle:     55 * time.Second,
		stallBusy:     25 * time.Second,
		checksPrepare: 3,
		checksLookup:  4,
		checksClean:   5,
	}, c.buildProgress(t0.Add(15*time.Second)))
}

func TestBuildRuns_Expire(t *testing.T) {
	c := newBuildProgressCacheMan(true)
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, StallSecs: 700, ChecksLookup: 1}, t0)
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "b", IntervalSecs: 15, BuildersBusy: 1}, t0.Add(30*time.Second))

	require.Equal(t, buildProgressState{runs: 2, stallIdle: 744 * time.Second, stallBusy: 14 * time.Second, checksLookup: 1}, c.buildProgress(t0.Add(44*time.Second)))

	// a is kept until it has missed 3 intervals.
	require.Equal(t, buildProgressState{runs: 2, stallIdle: 745 * time.Second, stallBusy: 15 * time.Second, checksLookup: 1}, c.buildProgress(t0.Add(45*time.Second)))

	// a missed 3 intervals, b missed one.
	require.Equal(t, buildProgressState{runs: 1, stallBusy: 16 * time.Second}, c.buildProgress(t0.Add(46*time.Second)))

	require.Equal(t, buildProgressState{}, c.buildProgress(t0.Add(80*time.Second)))
}

// Metric collection skips the runs that stopped reporting without deleting or logging
// them, since it must not write the log.
func TestBuildRuns_ProgressIgnoresStaleRun(t *testing.T) {
	p := new(capturingPrinter)
	c := newBuildProgressCacheMan(true)
	c.printer = p
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", IntervalSecs: 15, ChecksLookup: 1}, t0)
	require.Equal(t, buildProgressState{}, c.buildProgress(t0.Add(46*time.Second)))
	require.Contains(t, c.buildRuns.runs, "a")
	require.Empty(t, p.logs)
}

// A report also drops the runs that stopped reporting, so the table stays small when
// nothing collects the metrics.
func TestBuildRuns_ExpireOnReport(t *testing.T) {
	c := newBuildProgressCacheMan(true)
	p := &lockCheckingPrinter{runs: &c.buildRuns}
	c.printer = p
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "a", BuildID: "build-1", IntervalSecs: 15}, t0)
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "b", IntervalSecs: 15}, t0.Add(46*time.Second))
	require.Len(t, c.buildRuns.runs, 1)
	require.Contains(t, c.buildRuns.runs, "b")
	require.Equal(t, []string{"Forgot ninja run a of build build-1 after 46s without a report\n"}, p.logs)
	require.False(t, p.lockHeld)
}

func newExpiringBuildRuns(c *CacheMan) {
	now := time.Now()
	c.buildRuns.runs = map[string]buildRun{
		"old": {req: protocol.PushBuildProgressReq{RunID: "old", BuildID: "build-1", IntervalSecs: 15}, receivedAt: now.Add(-time.Hour)},
		"new": {req: protocol.PushBuildProgressReq{RunID: "new", IntervalSecs: 15}, receivedAt: now},
	}
}

func TestBuildRuns_ExpireOnMaintenance(t *testing.T) {
	c := newBuildProgressCacheMan(true)
	c.closeChan = make(chan struct{})
	p := &lockCheckingPrinter{runs: &c.buildRuns}
	c.printer = p
	newExpiringBuildRuns(c)

	// The index is disabled, which must not skip the expiry.
	require.NoError(t, c.maintenanceWork())
	require.Len(t, c.buildRuns.runs, 1)
	require.Contains(t, c.buildRuns.runs, "new")
	require.Len(t, p.logs, 1)
	require.True(t, strings.HasPrefix(p.logs[0], "Forgot ninja run old of build build-1 after "), p.logs[0])
	require.False(t, p.lockHeld)
}

// Stop closes the printer, so maintenance that runs after Stop must not expire runs or log.
func TestBuildRuns_NoExpireAfterStop(t *testing.T) {
	c := newBuildProgressCacheMan(true)
	c.closeChan = make(chan struct{})
	p := new(capturingPrinter)
	c.printer = p
	newExpiringBuildRuns(c)

	close(c.closeChan)
	require.NoError(t, c.maintenanceWork())
	require.Len(t, c.buildRuns.runs, 2)
	require.Empty(t, p.logs)

	// The maintenance loop also returns at once without logging.
	require.NoError(t, c.maintenance(context.Background()))
	require.Len(t, c.buildRuns.runs, 2)
	require.Empty(t, p.logs)
}

// lockCheckingPrinter records whether buildRuns.mu was held when a line was written.
type lockCheckingPrinter struct {
	capturingPrinter
	runs     *buildRuns
	lockHeld bool
}

func (p *lockCheckingPrinter) Printf(format string, v ...any) {
	if p.runs.mu.TryLock() {
		p.runs.mu.Unlock()
	} else {
		p.lockHeld = true
	}
	p.capturingPrinter.Printf(format, v...)
}

func TestClientDuration(t *testing.T) {
	tests := []struct {
		name string
		secs float64
		want time.Duration
	}{
		{name: "Zero", secs: 0, want: 0},
		{name: "Seconds", secs: 1.5, want: 1500 * time.Millisecond},
		{name: "Negative", secs: -3, want: 0},
		{name: "NaN", secs: math.NaN(), want: 0},
		{name: "NegativeInf", secs: math.Inf(-1), want: 0},
		{name: "Max", secs: maxClientDuration.Seconds(), want: maxClientDuration},
		{name: "Huge", secs: 1e19, want: maxClientDuration},
		{name: "Inf", secs: math.Inf(1), want: maxClientDuration},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, clientDuration(tt.secs))
		})
	}
}

func TestBuildRuns_BadDurations(t *testing.T) {
	c := newBuildProgressCacheMan(true)
	t0 := time.Unix(1000, 0)

	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "huge", IntervalSecs: 1e19, StallSecs: 1e19}, t0)
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "negative", IntervalSecs: 15, StallSecs: -5, BuildersBusy: 1}, t0)
	require.Equal(t, buildProgressState{runs: 2, stallIdle: maxClientDuration + time.Second, stallBusy: time.Second}, c.buildProgress(t0.Add(time.Second)))

	// A NaN interval counts as 0, so the run is skipped as soon as time passes.
	c.recordBuildProgress(&protocol.PushBuildProgressReq{RunID: "nan", IntervalSecs: math.NaN(), StallSecs: math.NaN()}, t0.Add(time.Second))
	require.Contains(t, c.buildRuns.runs, "nan")
	require.Equal(t, buildProgressState{runs: 2, stallIdle: maxClientDuration + 2*time.Second, stallBusy: 2 * time.Second}, c.buildProgress(t0.Add(2*time.Second)))
}

func TestHandlePushBuildProgress(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
	}{
		{name: "metrics on at start", enabled: true},
		// The config has metrics on, but cacheman started with them off.
		{name: "metrics off at start", enabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mp, reader := newTestMeterProvider(t)
			c := newBuildProgressCacheMan(tt.enabled)
			tel, err := newCachemanTelemetry(mp, c)
			require.NoError(t, err)
			c.telemetry = tel
			w := httptest.NewRecorder()
			body := `{"RunID": "a", "BuildID": "b", "IntervalSecs": 15, "StallSecs": 3, "ChecksPrepare": 1}`
			r := httptest.NewRequest(http.MethodPost, "/push-build-progress", strings.NewReader(body))
			c.httpHandler().ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var resp protocol.PushBuildProgressResp
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, tt.enabled, resp.Enabled)
			if !tt.enabled {
				require.Empty(t, c.buildRuns.runs)
				require.Equal(t, map[string]float64{"": 0}, values(t, reader, "abfs.build.active_ninja_runs"))
				return
			}
			require.Equal(t, map[string]float64{"": 1}, values(t, reader, "abfs.build.active_ninja_runs"))
			require.Equal(t, map[string]float64{"prepare": 1, "lookup": 0, "clean": 0}, values(t, reader, "abfs.build.cache.active_checks", "phase"))
			stall := values(t, reader, "abfs.build.progress.stall", "builders")
			require.InDelta(t, 3.0, stall["idle"], 1)
			require.Zero(t, stall["busy"])
		})
	}
}
