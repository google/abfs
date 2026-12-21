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
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/remote/servers/gcp"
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
