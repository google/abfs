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
	"errors"
	"fmt"
	"time"

	"github.com/google/abfs/shared/instance"
)

const (
	DefaultGrace       = 72 * time.Hour
	DefaultMountIdle   = 336 * time.Hour
	DefaultRetention   = 720 * time.Hour
	DefaultLongestPush = 3 * time.Hour
	DefaultScanShards  = 16

	DefaultSnapshotRetention = 720 * time.Hour

	// minMountIdle keeps the ref of a live mount between two rewrites.
	minMountIdle = 4 * instance.GCKeepAliveRefInterval
)

// DryRunOpts sets a dry run of the garbage collector.
type DryRunOpts struct {
	// Grace keeps every object written or touched within it before the
	// snapshot, and everything such an object reaches.
	Grace time.Duration
	// MountIdle, Retention and SnapshotRetention are how long the refs and
	// map rows stay roots after their last write or use. Retention covers
	// the build, build-start and unmount refs and the eval map rows.
	MountIdle         time.Duration
	Retention         time.Duration
	SnapshotRetention time.Duration
	LongestPush       time.Duration
	// Consistency reads the meta family of every object row; tests turn it off.
	Consistency   bool
	Shards        int
	LeaseDuration time.Duration
	// WriteDeadline bounds one attempt of a Bigtable write. Two attempts must
	// fit into a quarter of the lease, the margin at which the run stops.
	WriteDeadline time.Duration
	// Holder and StateName default to DefaultHolder and DefaultStateName.
	Holder    string
	StateName string
	// Explain lists keys whose state and first root the report explains.
	Explain []Hash
}

// DefaultDryRunOpts returns the default options.
func DefaultDryRunOpts() DryRunOpts {
	return DryRunOpts{
		Grace:             DefaultGrace,
		MountIdle:         DefaultMountIdle,
		Retention:         DefaultRetention,
		SnapshotRetention: DefaultSnapshotRetention,
		LongestPush:       DefaultLongestPush,
		Consistency:       true,
		Shards:            DefaultScanShards,
		LeaseDuration:     DefaultLeaseDuration,
		WriteDeadline:     DefaultWriteDeadline,
	}
}

// Validate checks the options.
func (o *DryRunOpts) Validate() error {
	for _, d := range []struct {
		name  string
		value time.Duration
	}{
		{"grace", o.Grace}, {"mount idle time", o.MountIdle}, {"retention", o.Retention},
		{"snapshot retention", o.SnapshotRetention}, {"lease duration", o.LeaseDuration},
		{"write deadline", o.WriteDeadline},
	} {
		if d.value <= 0 {
			return fmt.Errorf("invalid %s %s: it must be positive", d.name, d.value)
		}
	}
	if o.LongestPush < 0 {
		return fmt.Errorf("invalid longest push %s: it cannot be negative", o.LongestPush)
	}
	if o.Grace <= o.LongestPush {
		return fmt.Errorf("grace %s is not longer than the longest push %s", o.Grace, o.LongestPush)
	}
	if o.MountIdle < minMountIdle {
		return fmt.Errorf("mount idle time %s is shorter than %s, four times the interval at which clients rewrite their mount ref", o.MountIdle, minMountIdle)
	}
	if o.Shards <= 0 {
		return fmt.Errorf("invalid number of shards %d", o.Shards)
	}
	if 2*o.WriteDeadline > o.LeaseDuration/4 {
		return fmt.Errorf("write deadline %s is too long for the lease %s: two attempts must fit into a quarter of it", o.WriteDeadline, o.LeaseDuration)
	}
	return nil
}

const (
	DefaultCondemnRate  = 5000
	DefaultKeepLists    = 7
	DefaultCondemnBatch = 2000
)

// CondemnOpts sets a condemn cycle of the garbage collector.
type CondemnOpts struct {
	DryRunOpts
	// ExpectedReplicas is the number of server hosts that must write a GC
	// heartbeat. An autoscaled fleet sets MinReplicas and MaxReplicas instead.
	ExpectedReplicas int
	MinReplicas      int
	MaxReplicas      int
	// Rate is in rows per second; zero means no limit.
	Rate      float64
	KeepLists int
	BatchSize int
}

// DefaultCondemnOpts returns the default options.
func DefaultCondemnOpts() CondemnOpts {
	return CondemnOpts{DryRunOpts: DefaultDryRunOpts(), Rate: DefaultCondemnRate, KeepLists: DefaultKeepLists}
}

// Validate checks the options.
func (o *CondemnOpts) Validate() error {
	if err := o.DryRunOpts.Validate(); err != nil {
		return err
	}
	switch {
	case !o.Consistency:
		return errors.New("a condemn cycle needs the consistency check")
	case o.ExpectedReplicas < 0 || o.MinReplicas < 0 || o.MaxReplicas < 0:
		return fmt.Errorf("invalid expected replicas %d, min replicas %d or max replicas %d: they cannot be negative", o.ExpectedReplicas, o.MinReplicas, o.MaxReplicas)
	case o.ExpectedReplicas == 0 && o.MinReplicas == 0:
		return fmt.Errorf("invalid expected replicas %d: a condemn cycle needs the number of server hosts that run with GC, or the smallest number with min replicas", o.ExpectedReplicas)
	case o.ExpectedReplicas > 0 && (o.MinReplicas > 0 || o.MaxReplicas > 0):
		return errors.New("expected replicas excludes min and max replicas")
	case o.MaxReplicas > 0 && o.MaxReplicas < o.MinReplicas:
		return fmt.Errorf("invalid max replicas %d: it is below min replicas %d", o.MaxReplicas, o.MinReplicas)
	case o.KeepLists <= 0:
		return fmt.Errorf("invalid number of kept lists %d", o.KeepLists)
	case o.Rate < 0 || o.BatchSize < 0:
		return fmt.Errorf("invalid rate %g or batch size %d", o.Rate, o.BatchSize)
	}
	return nil
}
