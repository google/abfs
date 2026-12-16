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
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/metrics"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

type gcpGCRunCmd struct {
	*root.RootCmd
	server   gcServer
	opts     collector.DeleteOpts
	dryRun   bool
	condemn  bool
	delete   bool
	deadline time.Duration
	report   string
	explain  []string
}

func (c *gcpGCRunCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "run",
		Usage: "(--dry-run | (--condemn | --delete) (--expected-replicas <n> | --min-replicas <n> [--max-replicas <n>])) --project <project> --instance <instance> --bucket <bucket> [--db <db>] [--bt-instance <instance>] [--report <file>] [--explain <key>[,<key>]]",
		Desc: `Run one garbage collection cycle and report it as JSON. Every mode takes the GC lease,
reads the refs at one snapshot, scans the abfsgc and maps tables and marks what the roots, the
retention rules and the grace keep. The cycle also scans the meta family of the objects
table to check that every object has a gc row.

--dry-run reports what a collection would remove and writes nothing but the garbage
collector state in Spanner. --condemn also clears the markers of live objects and marks the
unreachable objects that hold no marker of a complete list with the cycle number, after it
wrote their list to the bucket and its row to the Spanner table AbfsGcLists; once every marker
is written it completes that row. A marker of a complete list is never written again. It
deletes nothing, and servers with --gc clear the marker of any marked object they read. It
refuses, and writes no marker and no list, unless every check of the cycle passed:
--expected-replicas distinct server hosts, or at least --min-replicas and at most
--max-replicas, write a GC heartbeat, with settings that fit the timing rules; --grace
covers the largest cache TTL of the servers plus the longest push, 3h; no object lacks a gc row;
and no pin or root could not be read. An object without a gc row shows that servers ran
without --gc, so the cycle first deletes every row of AbfsGcLists, and later cycles write each
marker again with a hold of its own. --explain adds, per key, the root that keeps it.

--delete runs a condemn cycle that first deletes the unreachable objects whose marker is of
a complete list whose hold has ended: the grace plus 16h after the list was completed, or
longer when the cache TTL recorded with the list and the keep-alive interval of the live
mounts need it. It deletes the map rows that name them first, then each object after every
parent of it, each batch recorded in the bucket under abfsgc/deleted/ before its deletes, each
delete conditional on the marker the cycle read. It deletes only when every delete check
passed, and else only condemns and lists the reasons in the report: the list records are
readable; no server that may have run within the grace ran without link validation or with
an older version of the GC rules; the Bigtable instance has one cluster and the app profile
accepts conditional writes; and no live mount can hold the only copy of content it wrote. A
dry run and a condemn cycle report what a delete would remove. Each record holds the rows
it deletes, so that they can be written back. The chunks of deleted objects are removed after
the undo window, 7 days from the record of their batch, unless the row of the object is back; that step
deletes no chunk while the bucket has Object Versioning on, a retention policy, a default
event-based hold or object retention. With --deadline, the chunk step and the delete step
stop in time for the cycle to condemn and complete its list before the deadline, and the
next cycle continues them.
Needs the resources of 'abfs server gcp init --gc'.

Exit status: 0 when nothing was refused, stopped or skipped; 1 when the cycle failed; 2
when a flag did not parse; 3 when it refused to condemn; 4 when it refused to delete; 5 when a worker error stopped its
delete step; 6 when the chunk step deleted no chunks of a delete record past the undo
window, could not list the records, or left a record without its flag a day past the undo
window; 7 when the time budget of --deadline ran out before the chunk or delete step
finished. Of several, the lowest. A dry run exits 0, 1 or 2.`,
	}
}

func (c *gcpGCRunCmd) RegisterFlags(fl *pflag.FlagSet) {
	c.opts = collector.DefaultDeleteOpts()
	c.server.registerFlags(fl, appProfileUsage)
	fl.BoolVar(&c.dryRun, "dry-run", false, "Report what a collection would remove and change nothing")
	fl.BoolVar(&c.condemn, "condemn", false, "Mark the unreachable objects as condemned and delete nothing")
	fl.BoolVar(&c.delete, "delete", false, "Delete the unreachable objects whose condemn marker has held long enough, then condemn as --condemn does")
	fl.IntVar(&c.opts.ExpectedReplicas, "expected-replicas", 0, "With --condemn or --delete, the number of distinct server hosts that must run with --gc, for a fleet of fixed size (this or --min-replicas is required)")
	fl.IntVar(&c.opts.MinReplicas, "min-replicas", 0, "With --condemn or --delete, the smallest number of distinct server hosts that must run with --gc, for a fleet whose size changes: the autoscaler minimum less the servers a disruption budget lets stop at once")
	fl.IntVar(&c.opts.MaxReplicas, "max-replicas", 0, "With --min-replicas, the largest number of distinct server hosts with --gc (0 means no limit)")
	fl.StringSliceVar(&c.opts.Types, "delete-types", nil, "In delete mode, the object types, separated by commas, that the cycle may delete (default: every type)")
	fl.BoolVar(&c.opts.AcceptMountsWithoutKeepAlive, "accept-mounts-without-keepalive", false, "In delete mode, delete blobs, trees and eval objects while live mounts run without gc-keepalive, whose caches may hold the only copy of content they wrote; the check then only warns")
	fl.DurationVar(&c.deadline, "deadline", 0, fmt.Sprintf("In delete mode, the time from the start of the command by which the run must end, such as the activeDeadlineSeconds of its Kubernetes Job. The chunk and delete steps stop %s before it, plus the time to write the list and the markers, and the next cycle continues them (0 means no limit)", collector.DeadlineReserve))
	fl.DurationVar(&c.opts.StartDelay, "delete-start-delay", 0, "In delete mode, a pause before the delete step, for tests")
	fl.StringVar(&c.report, "report", "", "Write the JSON report to this file instead of stdout")
	fl.DurationVar(&c.opts.Grace, "grace", collector.DefaultGrace, "Keep objects written or touched within this time before the snapshot, and what they reach")
	fl.DurationVar(&c.opts.MountIdle, "mount-idle", collector.DefaultMountIdle, "Count a mount as live, keeping its ref and the commits it was pinned to, while it wrote its mount ref within this time and has no unmount ref; delete mode removes older mount refs. At least 1h, four times the interval at which clients rewrite their mount ref")
	fl.DurationVar(&c.opts.Retention, "retention", collector.DefaultRetention, "Keep what build, build-start and unmount refs reach for this time after they were written, and eval map results written or used within it; delete mode removes older refs and eval map rows. A mount ref with an unmount ref keeps only its mount details, until it goes with that unmount ref or 14 days after its last write, whichever comes first")
	fl.DurationVar(&c.opts.SnapshotRetention, "snapshot-retention", collector.DefaultSnapshotRetention, "Keep what the ref of a workspace snapshot reaches, with the commits its mount was pinned to, for this time after the ref was written; delete mode removes older ones")
	fl.DurationVar(&c.opts.LongestPush, "longest-push", collector.DefaultLongestPush, "The longest push or build upload, for the check of --grace")
	markHidden(fl, "delete-start-delay", "mount-idle", "snapshot-retention", "longest-push")
	fl.StringSliceVar(&c.explain, "explain", nil, "Object keys, separated by commas, whose gc row, reachability, first root, times and condemn marker the report explains")
}

var deleteOnlyFlags = []string{
	"delete-types", "accept-mounts-without-keepalive", "deadline", "delete-start-delay",
}

func (c *gcpGCRunCmd) checkOpts(fl *pflag.FlagSet) error {
	modes := 0
	for _, m := range []bool{c.dryRun, c.condemn, c.delete} {
		if m {
			modes++
		}
	}
	if modes != 1 {
		return errors.New("pass one of --dry-run, --condemn and --delete")
	}
	if !c.delete {
		var set []string
		for _, name := range deleteOnlyFlags {
			if fl.Changed(name) {
				set = append(set, "--"+name)
			}
		}
		if len(set) > 0 {
			return fmt.Errorf("only delete mode takes %s", strings.Join(set, ", "))
		}
	}
	if c.deadline < 0 || (c.deadline > 0 && c.deadline <= collector.DeadlineReserve) {
		return fmt.Errorf("invalid deadline %s: it must be longer than the reserve of %s", c.deadline, collector.DeadlineReserve)
	}
	var err error
	switch {
	case c.delete:
		err = c.opts.Validate()
	case c.condemn:
		err = c.opts.CondemnOpts.Validate()
	default:
		err = c.opts.DryRunOpts.Validate()
	}
	if err != nil {
		return err
	}
	c.opts.Explain, err = parseKeys("--explain", c.explain)
	return err
}

func (c *gcpGCRunCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)
	m := newCycleMetrics(metrics.GetProvider())
	r, err := c.run(ctx, fl)
	return m.endCycle(c.mode(), r, err)
}

func (m *cycleMetrics) endCycle(mode string, r *collector.Report, err error) error {
	result, code := cycleExit(r, err)
	m.record(mode, result, r, time.Now())
	if code == 0 || code == 1 {
		return err
	}
	return clierr.CLIErrWithExitCode(code, "%s", outcomeMessage(r, err))
}

func (c *gcpGCRunCmd) mode() string {
	switch {
	case c.delete:
		return collector.PhaseDelete
	case c.condemn:
		return collector.PhaseCondemn
	case c.dryRun:
		return collector.PhaseDryRun
	}
	return ""
}

// outcomeExitCodes are the exit codes of the outcomes of a cycle; a cycle
// that failed exits 1. Of several outcomes, Report.Outcome returns the one
// with the lowest code.
var outcomeExitCodes = map[string]int{
	collector.OutcomeOK:              0,
	collector.OutcomeCondemnRefused:  3,
	collector.OutcomeDeleteRefused:   4,
	collector.OutcomeDeleteStopped:   5,
	collector.OutcomeChunksSkipped:   6,
	collector.OutcomeDeleteOutOfTime: 7,
}

// A cycle without a report failed, whatever its outcome.
func cycleExit(r *collector.Report, err error) (string, int) {
	var refused *collector.ErrCondemnRefused
	switch {
	case r == nil:
		return "error", 1
	case errors.As(err, &refused):
		return collector.OutcomeCondemnRefused, outcomeExitCodes[collector.OutcomeCondemnRefused]
	case err != nil:
		return "error", 1
	}
	outcome := r.Outcome()
	return outcome, outcomeExitCodes[outcome]
}

func outcomeMessage(r *collector.Report, err error) string {
	if err != nil {
		return err.Error()
	}
	outcome := r.Outcome()
	switch outcome {
	case collector.OutcomeCondemnRefused:
		return fmt.Sprintf("the GC cycle %d refused to condemn: %s", r.Cycle, strings.Join(r.Condemn.Refused, "; "))
	case collector.OutcomeDeleteRefused:
		return fmt.Sprintf("the GC cycle %d refused to delete and only condemned: %s", r.Cycle, strings.Join(r.Delete.Refused, "; "))
	case collector.OutcomeDeleteStopped:
		return fmt.Sprintf("the GC cycle %d stopped its delete step: %s", r.Cycle, r.Delete.Step.Error)
	case collector.OutcomeChunksSkipped:
		c := r.Delete.Chunks
		switch {
		case c.ListFailed:
			return fmt.Sprintf("the GC cycle %d could not list the delete records and deleted no chunks: %s", r.Cycle, strings.Join(c.Skipped, "; "))
		case c.RecordsSkipped > 0:
			return fmt.Sprintf("the GC cycle %d deleted no chunks of %d delete records past the undo window: %s", r.Cycle, c.RecordsSkipped, strings.Join(c.Skipped, "; "))
		default:
			return fmt.Sprintf("the GC cycle %d left %d delete records without the chunks-done flag a day past the undo window: %d unreadable records, %d errors, %d bucket deletes refused, %d chunks of an unknown depot", r.Cycle, c.Unflagged, c.RecordErrors, c.Errors, c.DeleteRefused, c.UnknownDepot)
		}
	case collector.OutcomeDeleteOutOfTime:
		return fmt.Sprintf("the GC cycle %d ran out of its time budget of %.0f s before its chunk and delete steps finished; it condemned, and the next cycle continues them", r.Cycle, r.Delete.Budget.Seconds)
	}
	return fmt.Sprintf("the GC cycle %d ended with outcome %s", r.Cycle, outcome)
}

// Each run is a new series, so these are gauges: a counter would have one
// point, in which a rate sees no increase.
type cycleMetrics struct {
	end    metrics.Gauge
	keys   metrics.Gauge
	chunks metrics.Gauge
}

func newCycleMetrics(p metrics.Provider) *cycleMetrics {
	return &cycleMetrics{
		end:    p.NewGauge("abfs_gc_cycle_end_timestamp_seconds", "Time at which a GC cycle ended, in seconds since the epoch, by mode and result: ok, the outcome that set the exit code, or error.", []string{"mode", "result"}),
		keys:   p.NewGauge("abfs_gc_cycle_keys", "Objects that a GC cycle condemned or deleted, by mode and action.", []string{"mode", "action"}),
		chunks: p.NewGauge("abfs_gc_cycle_chunks_deleted", "Chunks that the chunk step of a GC delete cycle deleted, by depot.", []string{"depot"}),
	}
}

// record sets zero counts for the steps the mode does not run; r may be nil.
func (m *cycleMetrics) record(mode, result string, r *collector.Report, end time.Time) {
	m.end.Set(float64(end.Unix()), mode, result)
	if r == nil || mode == collector.PhaseDryRun {
		return
	}
	var condemned int64
	if r.Condemn != nil {
		condemned = r.Condemn.Condemned
	}
	m.keys.Set(float64(condemned), mode, "condemned")
	if mode != collector.PhaseDelete {
		return
	}
	var deleted, rows, objects int64
	if d := r.Delete; d != nil {
		if d.Step != nil {
			deleted = d.Step.Deleted
		}
		if d.Chunks != nil {
			rows, objects = d.Chunks.ChunkRowsDeleted, d.Chunks.BucketObjectsDeleted
		}
	}
	m.keys.Set(float64(deleted), mode, "deleted")
	m.chunks.Set(float64(rows), "bigtable")
	m.chunks.Set(float64(objects), "bucket")
}

// run returns nil when the cycle stopped before its report was written.
func (c *gcpGCRunCmd) run(ctx context.Context, fl *pflag.FlagSet) (*collector.Report, error) {
	start := time.Now()
	if err := c.checkOpts(fl); err != nil {
		return nil, err
	}
	if c.deadline > 0 {
		c.opts.Deadline = start.Add(c.deadline)
	}
	if err := c.server.check(); err != nil {
		return nil, err
	}
	profile := checkAppProfile(ctx, &c.server.opts)
	if c.delete && len(profile.Problems) > 0 {
		return nil, fmt.Errorf("the Bigtable app profile %s does not fit a delete cycle: %s", profile.ID, strings.Join(profile.Problems, "; "))
	}
	server, clients, err := c.server.open(ctx)
	if err != nil {
		return nil, err
	}
	defer closeServer(server)
	o := &c.server.opts
	bucket := clients.Storage.Bucket(o.BucketName)
	var res *collector.Result
	switch {
	case c.delete:
		checks := collector.NewInstanceChecks(o.ProjectID, o.BtInstance, clients.Bigtable)
		res, err = collector.Delete(ctx, clients.Spanner, clients.Bigtable, bucket, server, checks, &c.opts)
	case c.condemn:
		res, err = collector.Condemn(ctx, clients.Spanner, clients.Bigtable, bucket, server, &c.opts.CondemnOpts)
	default:
		res, err = collector.DryRun(ctx, clients.Spanner, clients.Bigtable, server, &c.opts.DryRunOpts)
	}
	if res == nil {
		return nil, err
	}
	res.Report.AppProfile = profile
	if werr := writeReport(c.report, res.Report); werr != nil {
		return nil, errors.Join(err, werr)
	}
	return res.Report, err
}

func writeReport(file string, report *collector.Report) error {
	// One line is one log entry where the logs of a container are collected.
	data, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("failed to encode the GC report: %w", err)
	}
	data = append(data, '\n')
	if file == "" {
		_, err = os.Stdout.Write(data)
		return err
	}
	if err := os.WriteFile(file, data, 0o644); err != nil {
		return fmt.Errorf("failed to write the GC report: %w", err)
	}
	return nil
}
