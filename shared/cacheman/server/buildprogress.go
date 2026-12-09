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
	"math"
	"sync"
	"time"

	"github.com/google/abfs/shared/cacheman/protocol"
)

const buildRunMissedIntervals = 3

// maxClientDuration caps the durations a client sends so that they cannot overflow.
const maxClientDuration = 30 * 24 * time.Hour

type buildRun struct {
	req        protocol.PushBuildProgressReq
	receivedAt time.Time
}

type buildRuns struct {
	mu   sync.Mutex
	runs map[string]buildRun
}

// buildProgressState counts a run as idle when none of its builders runs a step.
type buildProgressState struct {
	runs          int64
	stallIdle     time.Duration
	stallBusy     time.Duration
	checksPrepare int64
	checksLookup  int64
	checksClean   int64
}

func (c *CacheMan) recordBuildProgress(req *protocol.PushBuildProgressReq, now time.Time) {
	b := &c.buildRuns
	b.mu.Lock()
	if b.runs == nil {
		b.runs = make(map[string]buildRun)
	}
	b.runs[req.RunID] = buildRun{req: *req, receivedAt: now}
	// Also expire here, so the table stays small when nothing collects the metrics.
	expired := b.expireLocked(now)
	b.mu.Unlock()
	c.logExpiredBuildRuns(expired, now)
}

// buildProgress is read at metric collection, so it skips stale runs instead of
// deleting and logging them.
func (c *CacheMan) buildProgress(now time.Time) buildProgressState {
	b := &c.buildRuns
	b.mu.Lock()
	defer b.mu.Unlock()
	var s buildProgressState
	for _, run := range b.runs {
		if run.expired(now) {
			continue
		}
		stall := clientDuration(run.req.StallSecs) + now.Sub(run.receivedAt)
		if run.req.BuildersBusy > 0 {
			s.stallBusy = max(s.stallBusy, stall)
		} else {
			s.stallIdle = max(s.stallIdle, stall)
		}
		s.checksPrepare += run.req.ChecksPrepare
		s.checksLookup += run.req.ChecksLookup
		s.checksClean += run.req.ChecksClean
		s.runs++
	}
	return s
}

func (c *CacheMan) expireBuildRuns(now time.Time) {
	b := &c.buildRuns
	b.mu.Lock()
	expired := b.expireLocked(now)
	b.mu.Unlock()
	c.logExpiredBuildRuns(expired, now)
}

func (b *buildRuns) expireLocked(now time.Time) map[string]buildRun {
	var expired map[string]buildRun
	for id, run := range b.runs {
		if !run.expired(now) {
			continue
		}
		if expired == nil {
			expired = make(map[string]buildRun)
		}
		expired[id] = run
		delete(b.runs, id)
	}
	return expired
}

func (c *CacheMan) logExpiredBuildRuns(expired map[string]buildRun, now time.Time) {
	for id, run := range expired {
		c.printer.Printf("Forgot ninja run %s of build %s after %s without a report\n", id, run.req.BuildID, now.Sub(run.receivedAt).Round(time.Second))
	}
}

func (r buildRun) expired(now time.Time) bool {
	return now.Sub(r.receivedAt) > buildRunMissedIntervals*clientDuration(r.req.IntervalSecs)
}

func clientDuration(secs float64) time.Duration {
	switch {
	case math.IsNaN(secs) || secs <= 0:
		return 0
	case secs >= maxClientDuration.Seconds():
		return maxClientDuration
	}
	return time.Duration(secs * float64(time.Second))
}
