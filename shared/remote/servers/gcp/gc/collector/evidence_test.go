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

package collector

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// The grace must cover the largest cache TTL of the servers that may have run
// within it, stopped ones and those of an older version too, plus the longest
// push. Without any such server it cannot be checked.
func TestGraceProblem(t *testing.T) {
	snapshot := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	o := DefaultDryRunOpts()
	start := windowStart(snapshot, o.Grace)
	server := func(id string, ttl time.Duration, lastSeen time.Time) gc.Server {
		return gc.Server{ID: id, GC: true, CacheTTL: ttl, LastSeen: lastSeen}
	}
	// ttl is the cache TTL of the server graceTTL finds, zero when it finds
	// none.
	tests := []struct {
		name    string
		servers []gc.Server
		want    string
		ttl     time.Duration
	}{
		{"no rows", nil, "no server that may have run within the grace wrote a GC heartbeat", 0},
		{"only rows before the window", []gc.Server{server("srv-0-aa", 6*time.Hour, snapshot.Add(-80*time.Hour))}, "no server that may have run", 0},
		{"default TTL", []gc.Server{server("srv-0-aa", 6*time.Hour, snapshot)}, "", 6 * time.Hour},
		{"TTL that fits exactly", []gc.Server{server("srv-0-aa", 69*time.Hour, snapshot)}, "", 69 * time.Hour},
		{"stopped server with a long TTL", []gc.Server{
			server("srv-0-aa", 6*time.Hour, snapshot),
			{ID: "srv-1-bb", CacheTTL: 70 * time.Hour, LastSeen: snapshot.Add(-time.Hour), StoppedAt: snapshot.Add(-time.Hour)},
		}, "grace 72h0m0s is shorter than the cache TTL 70h0m0s of server srv-1-bb plus the longest push 3h0m0s", 70 * time.Hour},
		{"crashed server before the window", []gc.Server{server("srv-0-aa", 6*time.Hour, snapshot), server("srv-1-bb", 70*time.Hour, start.Add(-31*time.Minute))}, "", 6 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &serverEvidence{servers: tt.servers, readTime: snapshot}
			got := e.graceProblem(start, &o)
			if tt.want == "" {
				require.Empty(t, got)
			} else {
				require.Contains(t, got, tt.want)
			}
			r, found := e.graceTTL(start)
			require.Equal(t, tt.ttl != 0, found)
			require.Equal(t, tt.ttl, r.CacheTTL)
		})
	}
}

// The live hosts are those whose rows may still serve: a row that did not
// record a stop counts within two heartbeat intervals, the write timeout and
// the clock skew margin of its last heartbeat, so a crashed pod replaced
// under a new name stops counting after about 11 minutes. Its settings are
// then no longer checked here; the window checks of a delete still read it.
func TestLiveBlockers_ServeLimit(t *testing.T) {
	require := require.New(t)
	now := time.Now()
	o := DefaultCondemnOpts()
	o.ExpectedReplicas = 3
	e := &serverEvidence{readTime: now}
	for _, id := range []string{"srv-0-aa", "srv-1-bb", "srv-2-cc"} {
		e.servers = append(e.servers, liveServer(id, now))
	}
	require.Empty(liveBlockers(e, &o))

	crashed := liveServer("srv-3-old", now)
	crashed.CacheTTL = 0
	limit := 2*crashed.HeartbeatInterval + gc.HeartbeatTimeout + clockSkewMargin
	require.Equal(11*time.Minute+30*time.Second, limit)
	crashed.LastSeen = now.Add(-limit)
	e.servers = append(e.servers, crashed)
	got := liveBlockers(e, &o)
	require.Len(got, 2)
	require.Contains(got[0], "replica srv-3-old: keeps cache entries without a TTL")
	require.Equal("4 server hosts write a GC heartbeat, but 3 are expected", got[1])

	e.servers[3].LastSeen = now.Add(-limit - time.Second)
	require.Empty(liveBlockers(e, &o))

	// Two live rows of one host count once, and refuse nothing.
	e.servers[3] = liveServer("srv-1-cafe", now)
	rep := checkReplicas(func() []gc.Server { r, _ := serverReplicas(e.servers); return r }(), now, &o.DryRunOpts)
	require.Equal(int64(3), rep.Hosts)
	require.Equal(int64(2), rep.RowsPerHost["srv-1"])
	require.Empty(liveBlockers(e, &o))
}

// A map row loss since the window start, less the time clients reuse map
// results and the time a keep-alive pass may take, is reported and changes
// no limit and no check.
func TestServerEvidence_MapRowLoss(t *testing.T) {
	require := require.New(t)
	c := newDeleteCase()
	e, snapshot, grace := c.ev.servers, c.ev.snapshot, c.o.Grace
	limit := grace - 36*time.Hour - 6*time.Hour - clockSkewMargin
	require.Equal(limit, e.keepAliveTouchLimit(snapshot, grace))
	_, lost := e.mapRowLoss(snapshot, grace)
	require.False(lost)

	e.servers[1].MapRowLossTime = snapshot.Add(-time.Hour)
	e.servers[2].MapRowLossTime = snapshot.Add(-2 * time.Hour)
	require.Equal(limit, e.keepAliveTouchLimit(snapshot, grace))
	at, lost := e.mapRowLoss(snapshot, grace)
	require.True(lost)
	require.Equal(snapshot.Add(-time.Hour), at)
	require.Empty(windowBlockers(e, snapshot, &c.o.DryRunOpts))

	// A loss of a process that stopped before map row losses are reported is
	// not reported, and a crashed row is not a loss.
	before := windowStart(snapshot, grace).Add(-clientMapReuse - keepAlivePassAllowance - time.Minute)
	e.servers[1] = stoppedServer("srv-1-bb", before)
	e.servers[1].MapRowLossTime = before
	e.servers[2] = liveServer("srv-2-cc", snapshot)
	e.servers[2].LastSeen = windowStart(snapshot, grace).Add(-time.Hour)
	_, lost = e.mapRowLoss(snapshot, grace)
	require.False(lost)
}

// The cache TTL a list records is the largest of every row whose process may
// have run in the window: rows that stopped in it and crashed rows whose last
// heartbeat is within the age of a live row before it count, older ones do
// not. A window without a row, or with a row that does not bound its
// answers, completes no list.
func TestServerEvidence_ListCacheTTL(t *testing.T) {
	require := require.New(t)
	snapshot := time.Now()
	grace := DefaultGrace
	start := windowStart(snapshot, grace)
	server := func(id string, ttl time.Duration, lastSeen, stopped time.Time) gc.Server {
		s := liveServer(id, snapshot)
		s.CacheTTL, s.LastSeen, s.StoppedAt = ttl, lastSeen, stopped
		return s
	}
	e := &serverEvidence{servers: []gc.Server{
		server("live-0-aa", 2*time.Hour, snapshot.Add(-time.Minute), time.Time{}),
		server("stopped-0-aa", 7*time.Hour, start.Add(-time.Hour), start.Add(time.Minute)),
		server("crashed-0-aa", 9*time.Hour, start.Add(-liveReplicaAge+time.Minute), time.Time{}),
		server("stopped-1-bb", 20*time.Hour, start.Add(-2*time.Hour), start.Add(-time.Minute)),
		server("crashed-1-bb", 30*time.Hour, start.Add(-liveReplicaAge-time.Minute), time.Time{}),
	}}
	ttl, reasons := e.listCacheTTL(snapshot, grace)
	require.Empty(reasons)
	require.Equal(9*time.Hour, ttl)

	e.servers = e.servers[3:]
	_, reasons = e.listCacheTTL(snapshot, grace)
	require.Equal([]string{"no server that may have run within the grace wrote a GC heartbeat, so the largest cache TTL is not known"}, reasons)

	noTTL := server("nottl-0-aa", 0, snapshot.Add(-time.Minute), time.Time{})
	noHooks := server("nohooks-0-aa", time.Hour, snapshot.Add(-time.Minute), time.Time{})
	noHooks.GC = false
	older := server("older-0-aa", time.Hour, snapshot.Add(-time.Minute), time.Time{})
	older.Version = gc.ExtractorVersion - 1
	e.servers = []gc.Server{older, noTTL, noHooks}
	_, reasons = e.listCacheTTL(snapshot, grace)
	require.Equal([]string{
		"server nohooks-0-aa runs without the garbage collector hooks",
		"server nottl-0-aa keeps cache entries without a TTL",
		fmt.Sprintf("server older-0-aa follows the GC rules of version %d, older than version %d of this collector", gc.ExtractorVersion-1, gc.ExtractorVersion),
	}, reasons)
}

func liveServer(id string, now time.Time) gc.Server {
	return gc.Server{
		ID: id, Version: gc.ExtractorVersion, GC: true, TouchInterval: 36 * time.Hour, CacheTTL: 6 * time.Hour,
		HeartbeatInterval: 5 * time.Minute, LinkValidation: true, LastSeen: now.Add(-time.Minute),
	}
}
