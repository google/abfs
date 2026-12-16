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
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/remote/servers/gcp"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

func TestGCPFlags_GCHooks(t *testing.T) {
	tests := []struct {
		args       []string
		gc         bool
		ttl, touch time.Duration
	}{
		{nil, false, gcp.DefaultCacheTTL, gcp.DefaultGCTouchInterval},
		{[]string{"--gc", "--cache-ttl=5m", "--gc-touch-interval=30m"}, true, 5 * time.Minute, 30 * time.Minute},
	}
	for _, tt := range tests {
		cmd := NewStandaloneGCPServerCmd(root.NewRootCommand())
		fl := pflag.NewFlagSet("abfs-server", pflag.ContinueOnError)
		cmd.RegisterFlags(fl)
		require.NoError(t, fl.Parse(tt.args))
		require.Equal(t, tt.gc, cmd.gcpCmd.gc)
		require.Equal(t, tt.ttl, cmd.gcpCmd.cacheTTL)
		require.Equal(t, tt.touch, cmd.gcpCmd.gcTouchInterval)
	}
	// The heartbeat interval is fixed.
	cmd := NewStandaloneGCPServerCmd(root.NewRootCommand())
	fl := pflag.NewFlagSet("abfs-server", pflag.ContinueOnError)
	cmd.RegisterFlags(fl)
	require.ErrorContains(t, fl.Parse([]string{"--gc-heartbeat-interval=1m"}), "unknown flag: --gc-heartbeat-interval")
	// The cache TTL and touch interval are for tests and trials and not in the help.
	for _, name := range []string{"cache-ttl", "gc-touch-interval"} {
		require.True(t, fl.Lookup(name).Hidden, name)
		require.NotContains(t, fl.FlagUsages(), "--"+name, name)
	}
}

func TestGCPInitFlags_GC(t *testing.T) {
	for _, tt := range []struct {
		args []string
		gc   bool
	}{{nil, false}, {[]string{"--gc"}, true}} {
		cmd := &gcpInitCmd{RootCmd: root.NewRootCommand()}
		fl := pflag.NewFlagSet("init", pflag.ContinueOnError)
		cmd.RegisterFlags(fl)
		require.NoError(t, fl.Parse(tt.args))
		require.Equal(t, tt.gc, cmd.opts.GC)
	}
}

// gc run takes exactly one mode, and --condemn and --delete need the expected
// number or range of server hosts. The other modes reject the flags only
// delete mode reads.
func TestGCPGCRunFlags_Modes(t *testing.T) {
	tests := []struct {
		args    []string
		wantErr string
	}{
		{nil, "pass one of --dry-run, --condemn and --delete"},
		{[]string{"--dry-run", "--condemn", "--expected-replicas=3"}, "pass one of --dry-run, --condemn and --delete"},
		{[]string{"--dry-run"}, ""},
		{[]string{"--condemn"}, "invalid expected replicas 0"},
		{[]string{"--dry-run", "--explain=nothex"}, `invalid key "nothex"`},
		{[]string{"--condemn", "--expected-replicas=3", "--explain=" + strings.Repeat("ab", 20)}, ""},
		// The grace must exceed the longest push, and the mount idle time
		// four rewrites of a mount ref.
		{[]string{"--dry-run", "--grace=20m", "--longest-push=20m"}, "grace 20m0s is not longer than the longest push 20m0s"},
		{[]string{"--dry-run", "--grace=90m", "--longest-push=20m"}, ""},
		{[]string{"--dry-run", "--mount-idle=30m"}, "mount idle time 30m0s is shorter than 1h0m0s"},
		{[]string{"--dry-run", "--mount-idle=1h"}, ""},
		{[]string{"--dry-run", "--retention=0"}, "invalid retention 0s: it must be positive"},
		// An autoscaled fleet gives a range instead of the exact count.
		{[]string{"--condemn", "--min-replicas=2"}, ""},
		{[]string{"--condemn", "--min-replicas=2", "--max-replicas=11"}, ""},
		{[]string{"--condemn", "--max-replicas=11"}, "invalid expected replicas 0"},
		{[]string{"--condemn", "--min-replicas=3", "--max-replicas=2"}, "is below min replicas 3"},
		{[]string{"--condemn", "--expected-replicas=3", "--min-replicas=2"}, "expected replicas excludes min and max replicas"},
		{[]string{"--condemn", "--expected-replicas=3", "--max-replicas=4"}, "expected replicas excludes min and max replicas"},
		{[]string{"--condemn", "--min-replicas=-1"}, "cannot be negative"},
		// The flags of delete mode have no effect in the other modes.
		{[]string{"--condemn", "--min-replicas=2", "--accept-mounts-without-keepalive"}, "only delete mode takes --accept-mounts-without-keepalive"},
		{[]string{"--dry-run", "--accept-mounts-without-keepalive"}, "only delete mode takes --accept-mounts-without-keepalive"},
		{[]string{"--dry-run", "--delete-types=commit"}, "only delete mode takes --delete-types"},
		{[]string{"--condemn", "--min-replicas=2", "--delete-start-delay=5m"}, "only delete mode takes --delete-start-delay"},
		{[]string{"--condemn", "--min-replicas=2", "--deadline=4h"}, "only delete mode takes --deadline"},
		// Delete mode implies the condemn and takes its checks.
		{[]string{"--delete"}, "invalid expected replicas 0"},
		{[]string{"--delete", "--condemn", "--min-replicas=2"}, "pass one of --dry-run, --condemn and --delete"},
		{[]string{"--delete", "--dry-run", "--min-replicas=2"}, "pass one of --dry-run, --condemn and --delete"},
		{[]string{"--delete", "--min-replicas=2"}, ""},
		{[]string{"--delete", "--min-replicas=2", "--delete-types=commit,blob", "--accept-mounts-without-keepalive", "--delete-start-delay=5m"}, ""},
		{[]string{"--delete", "--min-replicas=2", "--delete-types=commits"}, `invalid object type "commits"`},
		// The deadline must leave the steps some time after the reserve.
		{[]string{"--delete", "--min-replicas=2", "--deadline=4h"}, ""},
		{[]string{"--delete", "--min-replicas=2", "--deadline=10m"}, "invalid deadline 10m0s: it must be longer than the reserve of 10m0s"},
		{[]string{"--delete", "--min-replicas=2", "--deadline=-1h"}, "invalid deadline -1h0m0s"},
		{[]string{"--delete", "--min-replicas=2", "--chunk-delay=1h"}, "unknown flag: --chunk-delay"},
	}
	for _, tt := range tests {
		c := &gcpGCRunCmd{RootCmd: root.NewRootCommand()}
		fl := pflag.NewFlagSet("run", pflag.ContinueOnError)
		c.RegisterFlags(fl)
		err := fl.Parse(tt.args)
		if err == nil {
			err = c.checkOpts(fl)
		}
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, tt.args)
			continue
		}
		require.NoError(t, err, tt.args)
	}
	c := &gcpGCRunCmd{RootCmd: root.NewRootCommand()}
	fl := pflag.NewFlagSet("run", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	require.NoError(t, fl.Parse([]string{"--condemn", "--expected-replicas=3"}))
	require.Equal(t, 3, c.opts.ExpectedReplicas)
	require.Equal(t, float64(collector.DefaultCondemnRate), c.opts.Rate)
	require.Equal(t, collector.DefaultKeepLists, c.opts.KeepLists)
	require.Equal(t, float64(2000), c.opts.DeleteRate)
	require.Equal(t, 32, c.opts.DeleteWorkers)
	require.Equal(t, float64(500), c.opts.ChunkRate)
	require.Equal(t, 16, c.opts.Shards)
	require.Equal(t, 5*time.Minute, c.opts.LeaseDuration)
	require.Equal(t, 30*time.Second, c.opts.WriteDeadline)
	require.True(t, c.opts.Consistency)
	require.Equal(t, 720*time.Hour, c.opts.Retention)
	require.Zero(t, c.opts.StartDelay)
	require.Zero(t, c.deadline)
	require.True(t, c.opts.Deadline.IsZero())
	// The pause before the delete step and the timing settings are for tests
	// and trials and not in the help.
	for _, name := range []string{"delete-start-delay", "mount-idle", "snapshot-retention", "longest-push"} {
		require.True(t, fl.Lookup(name).Hidden, name)
		require.NotContains(t, fl.FlagUsages(), "--"+name, name)
	}
}

// The server and every GC command take --gcp-client-metrics, off by default.
func TestGCPGCFlags_ClientMetrics(t *testing.T) {
	run := &gcpGCRunCmd{RootCmd: root.NewRootCommand()}
	backfill := &gcpGCBackfillCmd{RootCmd: root.NewRootCommand()}
	undo := &gcpGCUndoCmd{RootCmd: root.NewRootCommand()}
	walk := &gcpGCWalkCmd{RootCmd: root.NewRootCommand()}
	server := NewStandaloneGCPServerCmd(root.NewRootCommand())
	for _, tt := range []struct {
		register func(*pflag.FlagSet)
		got      *bool
	}{
		{run.RegisterFlags, &run.server.opts.ClientMetrics},
		{backfill.RegisterFlags, &backfill.server.opts.ClientMetrics},
		{undo.RegisterFlags, &undo.server.opts.ClientMetrics},
		{walk.RegisterFlags, &walk.server.opts.ClientMetrics},
		{server.RegisterFlags, &server.gcpCmd.clientMetrics},
	} {
		fl := pflag.NewFlagSet("gc", pflag.ContinueOnError)
		tt.register(fl)
		require.NoError(t, fl.Parse(nil))
		require.False(t, *tt.got)
		require.NoError(t, fl.Parse([]string{"--gcp-client-metrics"}))
		require.True(t, *tt.got)
	}
}

// gc undo needs the first cycle and takes a range of cycles in order. Its
// workers, lease and write deadline are fixed.
func TestGCPGCUndoFlags(t *testing.T) {
	tests := []struct {
		args    []string
		wantErr string
	}{
		{nil, "pass --cycle"},
		{[]string{"--cycle=2"}, ""},
		{[]string{"--cycle=2", "--through=4"}, ""},
		{[]string{"--cycle=3", "--through=2"}, "the last cycle to undo, 2, is before the first, 3"},
		{[]string{"--cycle=-1"}, "invalid cycle -1"},
	}
	for _, tt := range tests {
		c := &gcpGCUndoCmd{RootCmd: root.NewRootCommand()}
		fl := pflag.NewFlagSet("undo", pflag.ContinueOnError)
		c.RegisterFlags(fl)
		require.NoError(t, fl.Parse(tt.args))
		err := c.checkOpts()
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, tt.args)
			continue
		}
		require.NoError(t, err, tt.args)
		require.Equal(t, collector.DefaultUndoWorkers, c.opts.Workers)
		require.Equal(t, collector.DefaultLeaseDuration, c.opts.LeaseDuration)
		require.Equal(t, collector.DefaultWriteDeadline, c.opts.WriteDeadline)
	}
}

// Every GC command opens a read-only server whose caches hold one entry and
// whose clients open small pools.
func TestGCServer_Opts(t *testing.T) {
	run := &gcpGCRunCmd{RootCmd: root.NewRootCommand()}
	backfill := &gcpGCBackfillCmd{RootCmd: root.NewRootCommand()}
	undo := &gcpGCUndoCmd{RootCmd: root.NewRootCommand()}
	walk := &gcpGCWalkCmd{RootCmd: root.NewRootCommand()}
	for _, tt := range []struct {
		register func(*pflag.FlagSet)
		server   *gcServer
	}{
		{run.RegisterFlags, &run.server},
		{backfill.RegisterFlags, &backfill.server},
		{undo.RegisterFlags, &undo.server},
		{walk.RegisterFlags, &walk.server},
	} {
		fl := pflag.NewFlagSet("gc", pflag.ContinueOnError)
		tt.register(fl)
		require.NoError(t, fl.Parse([]string{"--project=p", "--instance=i", "--bucket=b"}))
		require.NoError(t, tt.server.check())
		tt.server.setOpts()
		o := tt.server.opts
		require.True(t, o.GC && o.GCReadOnly && o.SmallPools)
		require.Equal(t, 1, o.MaxCachedHeaders)
		require.Equal(t, 1, o.MaxCachedContents)
	}
}
