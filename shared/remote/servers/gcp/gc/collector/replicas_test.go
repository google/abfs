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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

func TestCheckReplicas(t *testing.T) {
	o := DefaultDryRunOpts()
	now := time.Now()
	good := gc.Server{Version: gc.ExtractorVersion, GC: true, TouchInterval: 36 * time.Hour, CacheTTL: 6 * time.Hour, LastSeen: now.Add(-time.Minute)}
	tests := []struct {
		name   string
		change func(r *gc.Server)
		want   string
	}{
		{"default settings", func(r *gc.Server) {}, ""},
		{"stale", func(r *gc.Server) { r.LastSeen = now.Add(-time.Hour); r.TouchInterval = 0 }, ""},
		{"no GC", func(r *gc.Server) { r.GC = false }, "runs without the garbage collector hooks"},
		{"old GC rules", func(r *gc.Server) { r.Version = gc.ExtractorVersion - 1 }, "older than version"},
		{"no touches", func(r *gc.Server) { r.TouchInterval = 0 }, "writes no touches"},
		{"long touch interval", func(r *gc.Server) { r.TouchInterval = 37 * time.Hour }, "touch interval 37h0m0s is longer than half the grace (36h0m0s)"},
		{"no TTL", func(r *gc.Server) { r.CacheTTL = 0 }, "without a TTL"},
		// The grace check of the TTL counts every server of the window
		// (TestGraceProblem), so a long TTL is no problem of a replica.
		{"long TTL", func(r *gc.Server) { r.CacheTTL = 70 * time.Hour }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := good
			r.ID = "r1"
			tt.change(&r)
			rep := checkReplicas([]gc.Server{r}, now, &o)
			if tt.want == "" {
				require.Empty(t, rep.Warnings)
				return
			}
			require.Len(t, rep.Warnings, 1)
			require.Contains(t, rep.Warnings[0], "replica r1: ")
			require.Contains(t, rep.Warnings[0], tt.want)
		})
	}
	good.ID = "srv-0-1a2b3c"
	rep := checkReplicas([]gc.Server{good, {ID: "srv-1-4d5e6f", LastSeen: now.Add(-time.Hour)}}, now, &o)
	require.Equal(t, ReplicaReport{Live: 1, Stale: 1, Hosts: 1, RowsPerHost: map[string]int64{"srv-0": 1}}, rep)
}

// The rows of AbfsGcServers count in the replica checks, except those of
// processes that recorded a stop, with or without a loss. A row that did not
// record a stop counts as a live host only within its serve limit.
func TestServerReplicas(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	row := func(id string, stopped bool, lost time.Time) gc.Server {
		s := gc.Server{ID: id, Version: gc.ExtractorVersion, GC: true, TouchInterval: 36 * time.Hour, CacheTTL: 6 * time.Hour, HeartbeatInterval: 5 * time.Minute, LastSeen: now.Add(-time.Minute), TouchLossTime: lost}
		if stopped {
			s.StoppedAt = now.Add(-time.Minute)
		}
		return s
	}
	atStop := now.Add(-time.Minute)
	crashed := row("srv-4-gg", false, time.Time{})
	crashed.LastSeen = now.Add(-12 * time.Minute)
	slow := row("srv-5-hh", false, time.Time{})
	slow.HeartbeatInterval, slow.LastSeen = time.Hour, now.Add(-21*time.Minute)
	replicas, stopped := serverReplicas([]gc.Server{
		row("srv-0-aa", false, time.Time{}), row("srv-1-bb", true, time.Time{}), row("srv-1-cc", false, time.Time{}),
		row("srv-2-dd", true, atStop), row("srv-3-ff", false, time.Time{}), crashed, slow,
	})
	require.Equal(t, int64(2), stopped)
	o := DefaultDryRunOpts()
	rep := checkReplicas(replicas, now, &o)
	// The crashed row is past 2 x 5 min + 30 s + 1 min; the row with an
	// interval above the largest counts with 10 min, so 21 min 30 s.
	require.Equal(t, int64(4), rep.Live)
	require.Equal(t, int64(1), rep.Stale)
	require.Equal(t, map[string]int64{"srv-0": 1, "srv-1": 1, "srv-3": 1, "srv-5": 1}, rep.RowsPerHost)
}

// The replica range of an autoscaled fleet counts the hosts of both tables,
// and its maximum is optional.
func TestReplicaCounts(t *testing.T) {
	now := time.Now()
	live := func(n int, prefix string) []gc.Server {
		var rows []gc.Server
		for i := range n {
			rows = append(rows, gc.Server{ID: prefix + string(rune('a'+i)) + "-x", GC: true, Version: gc.ExtractorVersion, TouchInterval: 36 * time.Hour, CacheTTL: 6 * time.Hour, LastSeen: now})
		}
		return rows
	}
	tests := []struct {
		name               string
		hosts              int
		expected, min, max int
		want               string
	}{
		{"exact", 3, 3, 0, 0, ""},
		{"exact, one more", 4, 3, 0, 0, "4 server hosts write a GC heartbeat, but 3 are expected"},
		{"below the minimum", 1, 0, 2, 0, "1 server hosts write a GC heartbeat, but at least 2 are expected"},
		{"at the minimum", 2, 0, 2, 0, ""},
		{"13 hosts and no maximum", 13, 0, 2, 0, ""},
		{"above the maximum", 12, 0, 2, 11, "12 server hosts write a GC heartbeat, but at most 11 are expected"},
		{"at the maximum", 11, 0, 2, 11, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := DefaultCondemnOpts()
			o.ExpectedReplicas, o.MinReplicas, o.MaxReplicas = tt.expected, tt.min, tt.max
			rep := checkReplicas(live(tt.hosts, "srv-"), now, &o.DryRunOpts)
			got := replicaCountProblems(&rep, &o)
			if tt.want == "" {
				require.Empty(t, got)
				return
			}
			require.Equal(t, []string{tt.want}, got)
		})
	}
}
