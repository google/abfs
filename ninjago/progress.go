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

package ninjago

import (
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
)

const (
	progressReportInterval = 15 * time.Second
	progressReportTimeout  = 2 * time.Second
)

// buildProgress counts the work in flight in a ninja run and its progress events. The build
// goroutines only use atomics on it, so the hooks take no lock and read no clock.
type buildProgress struct {
	events   atomic.Int64
	builders atomic.Int64
	prepare  atomic.Int64
	lookup   atomic.Int64
	clean    atomic.Int64
}

// begin counts an operation in n as started and returns n for end.
func (p *buildProgress) begin(n *atomic.Int64) *atomic.Int64 {
	n.Add(1)
	return n
}

// end counts a progress event, then the operation in n as done. The reporter loads n before
// events, so this order never shows a finished operation without its progress event.
func (p *buildProgress) end(n *atomic.Int64) {
	p.events.Add(1)
	n.Add(-1)
}

// done counts the operation in n as done without a progress event.
func (p *buildProgress) done(n *atomic.Int64) {
	n.Add(-1)
}

type progressPusher interface {
	PushBuildProgress(req *protocol.PushBuildProgressReq) (*protocol.PushBuildProgressResp, error)
}

// progressReporter sends the progress of a ninja run to cacheman, until cacheman answers
// that it does not record it or does not know the request.
type progressReporter struct {
	counters   *buildProgress
	pusher     progressPusher
	req        protocol.PushBuildProgressReq
	lastEvents int64
	lastChange time.Time
	quit       chan struct{}
	done       chan struct{}
}

func newProgressClient(cacheDir string) *client.HttpClient {
	return client.NewHTTPClientWithTimeout(cacheDir, progressReportTimeout)
}

// newProgressReporter returns a reporter whose stall time starts at start.
func newProgressReporter(counters *buildProgress, pusher progressPusher, buildID string, start time.Time) *progressReporter {
	return &progressReporter{
		counters: counters,
		pusher:   pusher,
		req: protocol.PushBuildProgressReq{
			RunID:        uuid.NewString(),
			BuildID:      buildID,
			IntervalSecs: progressReportInterval.Seconds(),
		},
		lastEvents: counters.events.Load(),
		lastChange: start,
		quit:       make(chan struct{}),
		done:       make(chan struct{}),
	}
}

func (r *progressReporter) run(tick <-chan time.Time) {
	defer close(r.done)
	for {
		select {
		case <-r.quit:
			return
		case now := <-tick:
			if !r.report(now) {
				return
			}
		}
	}
}

// stop ends run without waiting for a report in flight, so that it never delays the build.
func (r *progressReporter) stop() {
	close(r.quit)
}

// report sends one report and returns whether to send more. A failed report is retried at
// the next tick.
func (r *progressReporter) report(now time.Time) bool {
	builders := r.counters.builders.Load()
	if events := r.counters.events.Load(); events != r.lastEvents {
		r.lastEvents = events
		r.lastChange = now
	}
	req := r.req
	req.StallSecs = now.Sub(r.lastChange).Seconds()
	req.BuildersBusy = builders
	req.ChecksPrepare = r.counters.prepare.Load()
	req.ChecksLookup = r.counters.lookup.Load()
	req.ChecksClean = r.counters.clean.Load()

	resp, err := r.pusher.PushBuildProgress(&req)
	var statusErr *client.StatusError
	if errors.As(err, &statusErr) && statusErr.Code == http.StatusNotFound {
		// A cacheman older than this endpoint.
		return false
	}
	if err != nil {
		return true
	}
	return resp.Enabled
}

func (c *ABFSBackend) startProgressReporter() {
	if c.dryRun {
		return
	}
	var buildID string
	if c.buildStart != nil {
		buildID = c.buildStart.BuildID
	}
	r := newProgressReporter(&c.progress, newProgressClient(c.config.CacheDir), buildID, time.Now())
	c.reporter = r
	go func() {
		ticker := time.NewTicker(progressReportInterval)
		defer ticker.Stop()
		r.run(ticker.C)
	}()
}

func (c *ABFSBackend) stopProgressReporter() {
	if c.reporter != nil {
		c.reporter.stop()
	}
}
