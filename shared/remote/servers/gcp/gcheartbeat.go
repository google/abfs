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

package gcp

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

const (
	DefaultGCHeartbeatInterval = 5 * time.Minute
	heartbeatTimeout           = gc.HeartbeatTimeout
	firstHeartbeatRetry        = 5 * time.Second
)

// Tests change these.
var (
	firstHeartbeatTimeout = time.Minute
	writeServer           = gc.WriteServer
)

func (g *gcHooks) losses() int64 {
	if g.toucher == nil {
		return 0
	}
	st := g.toucher.Stats()
	return st.Dropped + st.Failed
}

// A lost map row touch only shortens the retention of an eval map row.
func (g *gcHooks) mapRowLosses() int64 {
	if g.toucher == nil {
		return 0
	}
	st := g.toucher.Stats()
	return st.MapRowsDropped + st.MapRowsFailed
}

func (g *gcHooks) touchesLate() bool {
	return g.toucher != nil && g.toucher.Late()
}

// checkHeartbeat fails once the heartbeat is stale: the collector counts a
// process in a cycle window only while its heartbeat is recent.
func (g *gcHooks) checkHeartbeat() error {
	if g.heartbeatStale == 0 {
		return nil
	}
	now, last := cacheNow(), g.lastHeartbeat.Load()
	if now > last && now-last > g.heartbeatStale {
		return &remote.ErrUnavailable{Reason: fmt.Sprintf("GC heartbeat stale: none written for %d s", now-last)}
	}
	return nil
}

// CheckGCHeartbeat fails while the GC heartbeat is stale. It does no I/O.
func (s *GCPServer) CheckGCHeartbeat(context.Context) error {
	return s.gcHooks.checkHeartbeat()
}

// startHeartbeat writes the first heartbeat before the server serves.
func (s *GCPServer) startHeartbeat(ctx context.Context, interval time.Duration) error {
	g := &s.gcHooks
	log.Printf("GC server ID %s, heartbeat every %s", g.server.ID, interval)
	g.lastAttempt = 0
	first, cancelFirst := context.WithTimeout(ctx, firstHeartbeatTimeout)
	defer cancelFirst()
	for {
		err := s.heartbeat(first)
		if err == nil {
			break
		}
		select {
		case <-first.Done():
			if ctx.Err() != nil {
				return fmt.Errorf("failed to write the first GC heartbeat: %w", context.Cause(ctx))
			}
			return fmt.Errorf("failed to write the first GC heartbeat within %s: %w", firstHeartbeatTimeout, err)
		case <-time.After(firstHeartbeatRetry):
		}
	}
	g.heartbeatStale = seconds(2*interval + heartbeatTimeout)
	// Not tied to ctx, so that a server draining its calls keeps its row fresh.
	loop, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-loop.Done():
				return
			case <-ticker.C:
			}
			_ = s.heartbeat(loop)
		}
	}()
	g.stopHeartbeat = func() {
		cancel()
		<-done
	}
	return nil
}

func (s *GCPServer) heartbeat(ctx context.Context) error {
	g := &s.gcHooks
	start := cacheNow()
	if g.heartbeatLate(start) {
		log.Printf("Warning: no GC heartbeat attempt for over the heartbeat interval plus %s; recording the gap as a touch loss", gc.TouchDrainBound)
		g.pausePending = true
	}
	hctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
	defer cancel()
	if g.pausedSince() {
		log.Printf("Warning: the wall clock advanced more than the monotonic clock by over %s since the last GC heartbeat; recording the pause as a touch loss", maxPause)
		g.pausePending = true
	}
	// Read the slots first: a late touch leaves them after its loss is counted.
	late := g.touchesLate()
	losses, mapRowLosses := g.losses(), g.mapRowLosses()
	err := writeServer(hctx, s.casdb.SpannerClient(), &g.server, g.pausePending || late || losses > g.reportedLosses, mapRowLosses > g.reportedMapRowLosses)
	if err == nil {
		g.reportedLosses, g.reportedMapRowLosses = losses, mapRowLosses
		g.pausePending = false
		g.hasRow = true
		g.lastHeartbeat.Store(start)
		return nil
	}
	if ctx.Err() == nil {
		g.heartbeatFailures.Add(1)
		log.Printf("Warning: %v", err)
	}
	return err
}
