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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDryRunOpts_TimingCheck(t *testing.T) {
	o := DefaultDryRunOpts()
	o.Grace = 3 * time.Hour
	require.ErrorContains(t, o.Validate(), "grace 3h0m0s is not longer than the longest push 3h0m0s")
	// The check runs before anything is read or written.
	_, err := DryRun(context.Background(), nil, nil, nil, &o)
	require.ErrorContains(t, err, "is not longer than")

	o.Grace = 3*time.Hour + time.Minute
	require.NoError(t, o.Validate())
	o.LongestPush = -time.Minute
	require.ErrorContains(t, o.Validate(), "invalid longest push")
}

// A mount ref is rewritten every 15 minutes, so a shorter idle time would
// remove the refs of live mounts.
func TestDryRunOpts_MountIdleFloor(t *testing.T) {
	o := DefaultDryRunOpts()
	o.MountIdle = time.Hour - time.Second
	require.ErrorContains(t, o.Validate(), "mount idle time 59m59s is shorter than 1h0m0s")
	o.MountIdle = time.Hour
	require.NoError(t, o.Validate())
}

// Two attempts of the write deadline must fit into a quarter of the lease,
// the margin at which the watchdog stops the run.
func TestDryRunOpts_WriteDeadlineFitsLease(t *testing.T) {
	o := DefaultDryRunOpts()
	o.LeaseDuration = 4 * time.Minute
	o.WriteDeadline = 30 * time.Second
	require.NoError(t, o.Validate())
	o.WriteDeadline = 31 * time.Second
	require.ErrorContains(t, o.Validate(), "write deadline 31s is too long for the lease 4m0s")
}

// The types to delete must be known, there is at least one delete in
// flight per key range, so that the calls in flight do not exceed the
// workers, and the chunks of a deleted object outlive the signed URLs of its
// chunks that a server handed out before the delete.
func TestDeleteOpts_Validate(t *testing.T) {
	tests := []struct {
		change  func(o *DeleteOpts)
		wantErr string
	}{
		{func(o *DeleteOpts) {}, ""},
		{func(o *DeleteOpts) { o.Types = []string{"commit", "blob"} }, ""},
		{func(o *DeleteOpts) { o.Types = []string{"commits"} }, `invalid object type "commits"`},
		{func(o *DeleteOpts) { o.DeleteWorkers = 0 }, "invalid number of delete workers 0"},
		{func(o *DeleteOpts) { o.DeleteWorkers = DefaultScanShards - 1 }, "fewer than the 16 key ranges"},
		{func(o *DeleteOpts) { o.DeleteWorkers = DefaultScanShards }, ""},
		{func(o *DeleteOpts) { o.DeleteRate = -1 }, "invalid delete rate"},
		{func(o *DeleteOpts) { o.StartDelay = -time.Second }, "invalid delete start delay"},
		{func(o *DeleteOpts) { o.MinReplicas = 0 }, "invalid expected replicas 0"},
	}
	for _, tt := range tests {
		o := DefaultDeleteOpts()
		o.MinReplicas = 2
		tt.change(&o)
		err := o.Validate()
		if tt.wantErr == "" {
			require.NoError(t, err)
			continue
		}
		require.ErrorContains(t, err, tt.wantErr)
	}
}
