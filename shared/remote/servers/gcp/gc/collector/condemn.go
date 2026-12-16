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
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"

	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// CondemnReport reports the condemn step of a cycle.
type CondemnReport struct {
	ExpectedReplicas int              `json:"expected_replicas,omitempty"`
	MinReplicas      int              `json:"min_replicas,omitempty"`
	MaxReplicas      int              `json:"max_replicas,omitempty"`
	Refused          []string         `json:"refused,omitempty"`
	Cleared          int64            `json:"cleared"`
	LiveList         string           `json:"live_list,omitempty"`
	List             string           `json:"list,omitempty"`
	Condemned        int64            `json:"condemned"`
	CondemnedBytes   int64            `json:"condemned_bytes"`
	Types            map[string]int64 `json:"types,omitempty"`
	Kept             int64            `json:"kept"`
	CacheTTLHours    float64          `json:"cache_ttl_hours"`
	NotCompleted     []string         `json:"not_completed,omitempty"`
	ListsRemoved     int64            `json:"lists_removed"`
	RecordsRemoved   int64            `json:"records_removed"`
	RecordsCleared   bool             `json:"records_cleared,omitempty"`
}

// ErrCondemnRefused reports that a condemn cycle found its preconditions
// broken and wrote no marker and no list.
type ErrCondemnRefused struct { //nolint:errname // upstream names typed errors ErrX, as remote.ErrObjectLinkValidation
	Reasons []string
}

var _ error = (*ErrCondemnRefused)(nil)

func (e *ErrCondemnRefused) Error() string {
	return "the GC cycle refused to condemn: " + strings.Join(e.Reasons, "; ")
}

// Condemn runs one garbage collection cycle that condemns the unreachable
// objects. A refused cycle returns its result with an *ErrCondemnRefused.
func Condemn(ctx context.Context, sp *spanner.Client, bt *bigtable.Client, bucket *storage.BucketHandle, objs remote.RemoteProvider, opts *CondemnOpts) (*Result, error) {
	o := *opts
	if err := o.Validate(); err != nil {
		return nil, err
	}
	if o.BatchSize == 0 {
		o.BatchSize = DefaultCondemnBatch
	}
	c := &condemner{opts: &o, bt: bt, bucket: bucket}
	return runCycle(ctx, sp, bt, objs, &o.DryRunOpts, c)
}

// blockingRootClasses are the root classes in which a root without a gc row
// stops a condemn: what such a root keeps is not known.
var blockingRootClasses = []string{
	string(RefSource), string(RefProjectStatus), string(RefPushedPacks), string(RefConfig), string(RefACL), string(RefWorkspace), string(RefSnapshot), string(RefMount), RootPermanent,
}

// condemnBlockers returns the reasons why the cycle must not condemn.
func condemnBlockers(r *Report, o *CondemnOpts) []string {
	var reasons []string
	add := func(format string, args ...any) {
		reasons = append(reasons, fmt.Sprintf(format, args...))
	}
	for _, w := range r.Replicas.Warnings {
		add("%s", w)
	}
	reasons = append(reasons, replicaCountProblems(&r.Replicas, o)...)
	switch {
	case !r.Consistency.Ran:
		add("the consistency check did not run")
	case r.Consistency.MissingGCRows > 0:
		add("%d objects have no gc row; run gc backfill", r.Consistency.MissingGCRows)
	}
	if r.Objects.OutdatedRows > 0 {
		add("%d gc rows have outdated edge rules; run gc backfill", r.Objects.OutdatedRows)
	}
	if r.Objects.NewerRows > 0 {
		add("%d gc rows have newer edge rules than this collector", r.Objects.NewerRows)
	}
	if r.LiveMounts.Errors > 0 {
		add("the pins of %d live mounts could not be read", r.LiveMounts.Errors)
	}
	if r.Workspaces.Errors > 0 {
		add("the pins of %d workspaces could not be read", r.Workspaces.Errors)
	}
	if r.Snapshots.Errors > 0 {
		add("the pins of %d snapshots could not be read", r.Snapshots.Errors)
	}
	for _, class := range blockingRootClasses {
		if c := r.Roots[class]; c != nil && c.Dangling > 0 {
			add("%d roots of class %s have no gc row", c.Dangling, class)
		}
	}
	return reasons
}

// condemner runs the condemn step of a cycle.
type condemner struct {
	opts   *CondemnOpts
	bt     *bigtable.Client
	bucket *storage.BucketHandle
	budget writeBudget
	prev   previousList
	// del is nil in a condemn cycle.
	del *deleter
}

func (c *condemner) run(ctx context.Context, lease *Lease, res *Result) error {
	start := time.Now()
	r := res.Report
	rep := &CondemnReport{ExpectedReplicas: c.opts.ExpectedReplicas, MinReplicas: c.opts.MinReplicas, MaxReplicas: c.opts.MaxReplicas}
	r.Condemn = rep
	c.budget = writeBudget{deadline: c.opts.WriteDeadline, lease: lease}
	defer func() {
		r.Seconds.Condemn = time.Since(start).Seconds()
		r.Seconds.Total += r.Seconds.Condemn
	}()
	if err := c.clearRecords(ctx, lease, res); err != nil {
		return err
	}
	if rep.Refused = condemnBlockers(r, c.opts); len(rep.Refused) > 0 {
		for _, reason := range rep.Refused {
			log.Printf("Warning: GC cycle %d does not condemn: %s", r.Cycle, reason)
		}
		return &ErrCondemnRefused{Reasons: rep.Refused}
	}
	if c.del != nil {
		if err := c.del.check(ctx, lease, c, res); err != nil {
			return err
		}
	}

	// Cleared before the delete step, so a target of a root that came back
	// gets a full hold when condemned again.
	cleared, err := c.clearMarked(ctx, lease, res, rep)
	if err != nil {
		return err
	}
	r.PreviousList = c.reportPrevious(res, cleared)
	nodes := slices.Clone(res.unreachable)
	if c.del != nil {
		deleted, err := c.del.run(ctx, lease, res)
		if err != nil {
			return err
		}
		// A marker written to a deleted row would make a row of its own.
		if deleted != nil {
			nodes = slices.DeleteFunc(nodes, func(n sizedNode) bool { return deleted.has(n.id) })
		}
	}
	// A recorded marker is never written again: a later delete matches it.
	before := len(nodes)
	nodes = slices.DeleteFunc(nodes, func(n sizedNode) bool {
		return n.marker != 0 && res.holds.recorded(res.markers[n.marker-1])
	})
	rep.Kept = int64(before - len(nodes))
	if cycles := res.holds.prunable(r.Cycle, res.markers); len(cycles) > 0 {
		if err := lease.PruneListRecords(ctx, cycles); err != nil {
			if stops(ctx, err) {
				return err
			}
			log.Printf("Warning: %v", err)
		} else {
			rep.RecordsRemoved = int64(len(cycles))
		}
	}

	// The list and its record come before any marker, so a crashed run leaves
	// only markers of an incomplete list, which a later cycle rewrites.
	name := listObjectName(c.opts.StateName, r.Cycle)
	h := &listHeader{cycle: r.Cycle, snapshot: r.SnapshotTime, holder: c.opts.Holder, epoch: lease.Epoch, count: int64(len(nodes)), types: typeNames}
	next := 0
	err = writeList(ctx, c.budget, c.bucket, name, h, func() (listRecord, bool) {
		if next == len(nodes) {
			return listRecord{}, false
		}
		n := nodes[next]
		next++
		return listRecord{key: res.graph.key(n.id), typ: res.graph.types[n.id], size: n.size}, true
	})
	if err != nil {
		return err
	}
	rep.List = name
	if err := lease.RecordList(ctx, name, r.SnapshotTime); err != nil {
		return err
	}
	rep.Types = make(map[string]int64)
	for _, n := range nodes {
		rep.CondemnedBytes += n.size
		rep.Types[typeNames[res.graph.types[n.id]]]++
	}
	if err := c.mark(ctx, res.graph, nodes, r.Cycle); err != nil {
		return err
	}
	rep.Condemned = int64(len(nodes))
	// Read after every marker batch returned, so each server that cached
	// state from before a marker has a row in the window.
	servers, err := readServerEvidence(ctx, lease.client)
	if err != nil {
		return err
	}
	ttl, problems := servers.listCacheTTL(r.SnapshotTime, c.opts.Grace)
	if len(problems) > 0 {
		rep.NotCompleted = problems
		return fmt.Errorf("GC cycle %d wrote its markers but does not complete its list, so a later cycle writes them again: %s", r.Cycle, strings.Join(problems, "; "))
	}
	rep.CacheTTLHours = ttl.Hours()
	if err := lease.CompleteList(ctx, ttl, rep.Condemned); err != nil {
		return err
	}
	if rep.ListsRemoved, err = pruneLists(ctx, c.budget, c.bucket, c.opts.StateName, c.opts.KeepLists); err != nil {
		log.Printf("Warning: failed to remove old condemned lists: %v", err)
	}
	if c.del != nil {
		if c.del.rep.RecordsRemoved, err = pruneRecords(ctx, c.budget, c.bucket, c.opts.StateName, c.opts.KeepLists); err != nil {
			log.Printf("Warning: failed to remove old delete records: %v", err)
		}
		if c.del.rep.Refs.RecordsRemoved, err = pruneRefRecords(ctx, c.budget, c.bucket, c.opts.StateName, c.opts.KeepLists, refRecordRetention(max(lease.MaxGrace, c.opts.Grace), holdOf(ttl, r.LiveMounts.longestTouch, &c.opts.DryRunOpts))); err != nil {
			log.Printf("Warning: failed to remove old ref records: %v", err)
		}
	}
	log.Printf("GC cycle %d condemned %d objects of %d bytes, listed in %s; %d keep their markers", r.Cycle, rep.Condemned, rep.CondemnedBytes, name, rep.Kept)
	return nil
}

// clearRecords deletes every list record when the scan found objects without
// a gc row: servers without --gc do not rescue, so no old marker can be
// trusted. It runs before the checks, which refuse such a cycle.
func (c *condemner) clearRecords(ctx context.Context, lease *Lease, res *Result) error {
	r := res.Report
	n := r.Consistency.MissingGCRows
	if res.tooNew != nil {
		n += res.tooNew.WithoutGCRow
	}
	if n == 0 {
		return nil
	}
	if err := lease.ClearListRecords(ctx); err != nil {
		return err
	}
	res.holds, res.plan = &listHolds{}, nil
	if r.Delete != nil {
		r.Delete.Plan = nil
	}
	r.Condemn.RecordsCleared = true
	log.Printf("Warning: GC cycle %d found %d objects without a gc row, which a server without --gc wrote; it deleted the records of every condemned list, so that every marker is written again and held anew", r.Cycle, n)
	return nil
}

// mark sets the condemn marker of nodes to cycle. The mutation deletes the
// column first, so the row holds only the new value.
func (c *condemner) mark(ctx context.Context, g *graph, nodes []sizedNode, cycle int64) error {
	table := c.bt.Open(gc.ObjectsTable)
	lim := newLimiter(c.opts.Rate)
	value := gc.MarkerValue(cycle)
	rows := make([]string, 0, c.opts.BatchSize)
	for lo := 0; lo < len(nodes); lo += c.opts.BatchSize {
		rows = rows[:0]
		for _, n := range nodes[lo:min(lo+c.opts.BatchSize, len(nodes))] {
			rows = append(rows, g.key(n.id).String())
		}
		if err := lim.wait(ctx, len(rows)); err != nil {
			return err
		}
		mut := bigtable.NewMutation()
		mut.DeleteCellsInColumn(gc.ObjectsFamily, gc.CondemnedColumn)
		mut.Set(gc.ObjectsFamily, gc.CondemnedColumn, bigtable.Now(), value)
		if err := applyBulk(ctx, c.budget, table, rows, mut); err != nil {
			return fmt.Errorf("failed to write the condemn markers of cycle %d: %w", cycle, err)
		}
	}
	return nil
}

// clearMarked deletes the markers of live keys and writes them to the live list.
// It races no delete: a delete never creates a row, a live key is no candidate.
func (c *condemner) clearMarked(ctx context.Context, lease *Lease, res *Result, rep *CondemnReport) (bitmap, error) {
	cleared := newBitmap(res.graph.size())
	rows := make([]string, len(res.marked))
	lines := make([]liveKey, len(res.marked))
	for i, n := range res.marked {
		cleared.set(n.id)
		rows[i] = res.graph.key(n.id).String()
		lines[i] = liveKey{Key: rows[i], Type: typeNames[res.graph.types[n.id]], Root: res.firstRoot(n.id), Marker: gc.MarkerCycle(res.markers[n.marker-1])}
	}
	if err := c.clearMarkers(ctx, rows); err != nil {
		return nil, err
	}
	rep.Cleared = int64(len(rows))
	if len(lines) == 0 {
		return cleared, nil
	}
	name := listObjectName(c.opts.StateName, res.Report.Cycle) + liveSuffix
	err := createObject(ctx, c.budget, c.bucket, name, runID(c.opts.Holder, lease.Epoch), "application/gzip", func(w io.Writer) error {
		zw := gzip.NewWriter(w)
		enc := json.NewEncoder(zw)
		for i := range lines {
			if err := enc.Encode(&lines[i]); err != nil {
				return err
			}
		}
		return zw.Close()
	})
	if err != nil {
		return nil, err
	}
	rep.LiveList = name
	return cleared, nil
}

func (c *condemner) clearMarkers(ctx context.Context, rows []string) error {
	table := c.bt.Open(gc.ObjectsTable)
	lim := newLimiter(c.opts.Rate)
	mut := bigtable.NewMutation()
	mut.DeleteCellsInColumn(gc.ObjectsFamily, gc.CondemnedColumn)
	for lo := 0; lo < len(rows); lo += c.opts.BatchSize {
		batch := rows[lo:min(lo+c.opts.BatchSize, len(rows))]
		if err := lim.wait(ctx, len(batch)); err != nil {
			return err
		}
		if err := applyBulk(ctx, c.budget, table, batch, mut); err != nil {
			return fmt.Errorf("failed to clear the condemn markers of live objects: %w", err)
		}
	}
	return nil
}
