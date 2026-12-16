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
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// stepFixture holds objects in an in-process Bigtable, every one condemned
// by the list of cycle 4, for a delete step of cycle 5 over a mark without
// roots, in which every object is unreachable.
type stepFixture struct {
	t      *testing.T
	client *bigtable.Client
	bucket *storage.BucketHandle
	now    time.Time
	keys   []Hash
	shards int
}

const (
	stepListCycle = 4
	stepCycle     = 5
)

func newStepFixture(t *testing.T, shards int, opts ...grpc.DialOption) *stepFixture {
	t.Helper()
	return &stepFixture{t: t, client: newHooksTestBigtable(t, opts...), bucket: newTestBucket(t), now: time.Now(), shards: shards}
}

// object writes the gc row, first written long ago, and the objects row of
// key, with the marker of the list unless marker says otherwise.
func (f *stepFixture) object(key Hash, typ string, edges []Hash) {
	f.objectWith(key, typ, edges, gc.MarkerValue(stepListCycle), true)
}

func (f *stepFixture) objectWith(key Hash, typ string, edges []Hash, marker []byte, row bool) {
	f.t.Helper()
	ctx := context.Background()
	old := bigtable.Time(f.now.Add(-1000 * time.Hour))
	gcRow := bigtable.NewMutation()
	gcRow.Set(gc.EdgesFamily, gc.LinksColumn, old, gc.PackEdges(edges))
	gcRow.Set(gc.EdgesFamily, gc.TypeColumn, old, []byte(typ))
	gcRow.Set(gc.EdgesFamily, gc.VersionColumn, old, versionBytes(gc.ExtractorVersion))
	require.NoError(f.t, f.client.Open(gc.TableName).Apply(ctx, key.String(), gcRow))
	if row {
		obj := bigtable.NewMutation()
		obj.Set(gc.ObjectsMetaFamily, "type", old, []byte(typ))
		obj.Set(gc.ObjectsMetaFamily, "size", old, versionBytes(7))
		obj.Set(objectsDataFamily, objectsContentColumn, old, fmt.Appendf(nil, `[{"size":7,"depot":"bucket","id":"%s-u-0"}]`, key))
		if marker != nil {
			obj.Set(gc.ObjectsFamily, gc.CondemnedColumn, bigtable.Now(), marker)
		}
		require.NoError(f.t, f.client.Open(gc.ObjectsTable).Apply(ctx, key.String(), obj))
	}
	f.keys = append(f.keys, key)
}

func (f *stepFixture) mapRow(from, to Hash, at time.Time) {
	f.t.Helper()
	mut := bigtable.NewMutation()
	mut.Set(gc.MapsFamily, "", bigtable.Time(at), []byte("1"))
	require.NoError(f.t, f.client.Open(gc.MapsTableName).Apply(context.Background(), from.String()+"#"+to.String(), mut))
}

func (f *stepFixture) bounds() []string {
	f.t.Helper()
	bounds, err := splitRange("", "", f.shards)
	require.NoError(f.t, err)
	return prefixBounds(bounds)
}

// mark scans the tables as a cycle does, with no root, and plans a delete
// of every key that holds the marker of the list, complete long ago, for the
// types allows accepts.
func (f *stepFixture) mark(allows func(string) bool) *Result {
	f.t.Helper()
	ctx := context.Background()
	bounds := f.bounds()
	g, _, err := scanNodes(ctx, f.client.Open(gc.TableName), bounds, f.now.Add(-DefaultGrace))
	require.NoError(f.t, err)
	_, _, err = scanEdges(ctx, f.client.Open(gc.TableName), bounds, g)
	require.NoError(f.t, err)
	maps, err := scanMaps(ctx, f.client.Open(gc.MapsTableName), bounds, g)
	require.NoError(f.t, err)
	live := newBitmap(g.size())
	scan, err := checkConsistency(ctx, f.client.Open(gc.ObjectsTable), bounds, g, live, f.now.Add(-time.Minute), true, nil)
	require.NoError(f.t, err)
	res := &Result{
		Report: &Report{Cycle: stepCycle, SnapshotTime: f.now},
		graph:  g, live: live, seen: scan.seen, unreachable: scan.unreachable, markers: scan.markers, bounds: bounds, maps: maps,
	}
	if allows == nil {
		allows = func(string) bool { return true }
	}
	eligible, lists := f.eligible(res)
	res.plan = planDeletes(res, eligible, lists, f.now.Add(-DefaultRetention).UnixMicro(), allows)
	return res
}

// eligible returns the eligible marker values of res when the list of
// stepListCycle was completed long ago.
func (f *stepFixture) eligible(res *Result) ([]bool, []ListHoldReport) {
	o := DefaultDryRunOpts()
	holds := &listHolds{records: map[int64]*ListRecord{stepListCycle: {Cycle: stepListCycle, CompleteTime: f.now.Add(-200 * time.Hour)}}}
	return holds.eligible(res.markers, res.unreachable, f.now, 0, &o)
}

// deleter returns a deleter of cycle 5 whose writes check lease.
func (f *stepFixture) deleter(lease *Lease, change func(o *DeleteOpts)) *deleter {
	o := DefaultDeleteOpts()
	o.StateName, o.Holder, o.Shards, o.DeleteRate = DefaultStateName, "collector", f.shards, 0
	o.BatchSize = DefaultCondemnBatch
	if change != nil {
		change(&o)
	}
	return &deleter{opts: &o, bt: f.client, bucket: f.bucket, budget: writeBudget{deadline: o.WriteDeadline, lease: lease}, rep: &DeleteReport{}}
}

func (f *stepFixture) rowExists(table string, key string) bool {
	f.t.Helper()
	row, err := f.client.Open(table).ReadRow(context.Background(), key)
	require.NoError(f.t, err)
	return len(row) > 0
}

// call is a conditional write the delete step sent.
type call struct {
	table, key string
	start, end time.Time
}

// callLog records the conditional writes of a Bigtable client and the row
// counts of its reads of the objects table; slow delays the writes to the
// keys it matches.
type callLog struct {
	mu        sync.Mutex
	calls     []call
	inFlight  map[int]int
	maxFlight map[int]int
	maxRead   int
	rangeOf   func(key string) int
	slow      func(key string) bool
	slowRead  func(keys [][]byte) time.Duration
	after     func(c call)
	// fail, when set, returns the error a write fails with in place of
	// sending it.
	fail func(c call) error
}

func (l *callLog) options() []grpc.DialOption {
	l.inFlight, l.maxFlight = make(map[int]int), make(map[int]int)
	unary := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		m, ok := req.(*bigtablepb.CheckAndMutateRowRequest)
		if !ok {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		c := call{table: m.GetTableName()[strings.LastIndex(m.GetTableName(), "/")+1:], key: string(m.GetRowKey()), start: time.Now()}
		rng := l.rangeOf(c.key)
		if c.table != gc.TableName {
			l.mu.Lock()
			l.inFlight[rng]++
			l.maxFlight[rng] = max(l.maxFlight[rng], l.inFlight[rng])
			l.mu.Unlock()
		}
		if l.slow != nil && l.slow(c.key) {
			time.Sleep(20 * time.Millisecond)
		}
		var err error
		if l.fail != nil {
			err = l.fail(c)
		}
		if err == nil {
			err = invoker(ctx, method, req, reply, cc, opts...)
		}
		c.end = time.Now()
		l.mu.Lock()
		if c.table != gc.TableName {
			l.inFlight[rng]--
		}
		l.calls = append(l.calls, c)
		l.mu.Unlock()
		if l.after != nil {
			l.after(c)
		}
		return err
	}
	stream := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		s, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil || !strings.HasSuffix(method, "/ReadRows") {
			return s, err
		}
		return &readLog{ClientStream: s, l: l}, nil
	}
	return []grpc.DialOption{grpc.WithUnaryInterceptor(unary), grpc.WithStreamInterceptor(stream)}
}

type readLog struct {
	grpc.ClientStream
	l *callLog
}

func (r *readLog) SendMsg(m any) error {
	if req, ok := m.(*bigtablepb.ReadRowsRequest); ok && strings.HasSuffix(req.GetTableName(), "/"+gc.ObjectsTable) {
		keys := req.GetRows().GetRowKeys()
		r.l.mu.Lock()
		r.l.maxRead = max(r.l.maxRead, len(keys))
		r.l.mu.Unlock()
		if r.l.slowRead != nil {
			time.Sleep(r.l.slowRead(keys))
		}
	}
	return r.ClientStream.SendMsg(m)
}

// rangeTree is a fixture of two object levels and map rows in every range:
// trees on level 1, each linking blobs on level 2, and map rows from trees
// to blobs.
type rangeTree struct {
	trees, blobs []Hash
	level        map[string]int
}

func newRangeTree(f *stepFixture, rangeOf func(string) int) *rangeTree {
	rt := &rangeTree{level: make(map[string]int)}
	keys := testHashes(2000)
	perRange := make(map[int]int)
	var rest []Hash
	for _, k := range keys {
		if r := rangeOf(k.String()); perRange[r] < 3 {
			perRange[r]++
			rt.trees = append(rt.trees, k)
			continue
		}
		rest = append(rest, k)
	}
	children := make([][]Hash, len(rt.trees))
	for i, b := range rest[:40*len(rt.trees)] {
		children[i%len(rt.trees)] = append(children[i%len(rt.trees)], b)
		rt.blobs = append(rt.blobs, b)
		f.object(b, "blob", nil)
		rt.level[b.String()] = 2
	}
	for i, tr := range rt.trees {
		f.object(tr, "tree", children[i])
		rt.level[tr.String()] = 1
		if i%3 != 2 {
			f.mapRow(tr, children[i][0], f.now.Add(-1000*time.Hour))
			rt.level[tr.String()+"#"+children[i][0].String()] = 0
		}
	}
	return rt
}

// The delete step deletes the map rows first, then each level in every
// range before the next level starts, with one worker per range that sends
// its keys in key order with its share of the calls in flight, and reads at
// most 100 rows per request. A range whose record cannot be written stops
// the step: no later level starts, the calls already sent end with an
// outcome, and every key not deleted stays to be condemned again.
func TestDeleteLevel_RangeWorkers(t *testing.T) {
	// With two calls in flight per range, the order in which the server sees
	// two of them is up to the scheduler, so the key order is checked with
	// one.
	for _, workers := range []int{DefaultDeleteWorkers, 16} {
		t.Run(fmt.Sprintf("all levels, %d workers", workers), func(t *testing.T) { testRangeWorkers(t, workers) })
	}
	t.Run("record write fails", testRangeWorkersRecordFails)
}

func testRangeWorkers(t *testing.T, workers int) {
	require := require.New(t)
	ctx := context.Background()
	log := &callLog{}
	f := &stepFixture{t: t, now: time.Now(), shards: 16}
	s := &step{bounds: f.bounds()}
	log.rangeOf = s.rangeOf
	log.slow = func(key string) bool { return s.rangeOf(key) == 5 }
	f.client, f.bucket = newHooksTestBigtable(t, log.options()...), newTestBucket(t)
	rt := newRangeTree(f, s.rangeOf)
	res := f.mark(nil)
	require.Equal(int64(len(rt.trees)+len(rt.blobs)), res.plan.report.WouldDelete)
	require.Equal(2, res.plan.report.Levels)

	d := f.deleter(farLease(), func(o *DeleteOpts) { o.DeleteWorkers = workers })
	deleted, err := d.deleteStep(ctx, farLease(), res)
	require.NoError(err)
	rep := d.rep.Step
	require.Empty(rep.Error)
	require.Equal(int64(len(rt.trees)+len(rt.blobs)), rep.Deleted)
	require.Equal(deleted.count(), rep.Deleted)
	require.Equal(int64(len(rt.trees)*2/3), rep.MapRowsDeleted)
	require.Equal(rep.Deleted, rep.GCRowsDeleted)
	require.Equal(int64(3), int64(len(rep.Levels)))
	for _, k := range append(slices.Clone(rt.trees), rt.blobs...) {
		require.False(f.rowExists(gc.ObjectsTable, k.String()), k)
		require.False(f.rowExists(gc.TableName, k.String()), k)
	}

	levelOf := func(c call) int {
		if c.table == gc.MapsTableName {
			return 0
		}
		return rt.level[c.key]
	}
	end := make(map[int]time.Time)
	for _, c := range log.calls {
		end[levelOf(c)] = maxTime(end[levelOf(c)], c.end)
	}
	for _, c := range log.calls {
		if l := levelOf(c); l > 0 {
			require.False(c.start.Before(end[l-1]), "a call of level %d started before level %d ended", l, l-1)
		}
	}
	share := workers / 16
	for rng, n := range log.maxFlight {
		require.LessOrEqual(n, share, "range %d", rng)
	}
	require.Equal(share, log.maxFlight[5])
	if share == 1 {
		byRange := make(map[[2]int][]call)
		for _, c := range log.calls {
			if c.table != gc.TableName {
				id := [2]int{levelOf(c), s.rangeOf(c.key)}
				byRange[id] = append(byRange[id], c)
			}
		}
		for id, calls := range byRange {
			slices.SortFunc(calls, func(a, b call) int { return a.start.Compare(b.start) })
			require.True(slices.IsSortedFunc(calls, func(a, b call) int { return strings.Compare(a.key, b.key) }), "level %d range %d", id[0], id[1])
		}
	}
	require.Positive(log.maxRead)
	require.LessOrEqual(log.maxRead, deleteReadBatch)
	require.Greater(len(rt.blobs)/16, deleteReadBatch, "a range must hold more keys than one read")
}

func testRangeWorkersRecordFails(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	log := &callLog{}
	f := &stepFixture{t: t, now: time.Now(), shards: 16}
	s := &step{bounds: f.bounds()}
	log.rangeOf = s.rangeOf
	var slow atomic.Bool
	log.slowRead = func(keys [][]byte) time.Duration {
		if slow.Load() && len(keys) > 0 && s.rangeOf(string(keys[0])) == 3 {
			return 300 * time.Millisecond
		}
		return 0
	}
	f.client, f.bucket = newHooksTestBigtable(t, log.options()...), newTestBucket(t)
	rt := newRangeTree(f, s.rangeOf)
	taken := f.bucket.Object(recordObjectName(DefaultStateName, stepCycle, 1, 3, 0)).NewWriter(ctx)
	taken.Metadata = map[string]string{runIDMetadata: "another-collector#9"}
	require.NoError(taken.Close())
	res := f.mark(nil)

	d := f.deleter(farLease(), nil)
	slow.Store(true)
	deleted, err := d.deleteStep(ctx, farLease(), res)
	slow.Store(false)
	require.NoError(err)
	rep := d.rep.Step
	require.Contains(rep.Error, `written by the GC run "another-collector#9"`)
	require.Zero(rep.Unknown)
	var deletedTrees int
	for _, c := range log.calls {
		require.NotEqual(2, rt.level[c.key], "a call of level 2 was sent")
	}
	p := res.plan
	for i, id := range p.cands {
		key := res.graph.key(id).String()
		gone := !f.rowExists(gc.ObjectsTable, key)
		require.Equal(gone, deleted.has(id), key)
		require.Equal(gone, p.outcome[i] == outcomeDeleted, key)
		if gone {
			deletedTrees++
			require.Equal(1, rt.level[key])
		}
	}
	require.Positive(deletedTrees, "no other range matched a key before the failure")
	// No key of the range whose record failed was deleted.
	for _, tr := range rt.trees {
		if s.rangeOf(tr.String()) == 3 {
			require.True(f.rowExists(gc.ObjectsTable, tr.String()), tr)
		}
	}
	for _, c := range log.calls {
		if c.table == gc.ObjectsTable {
			require.True(deleted.has(res.graph.find(entities.NewHash(c.key))), "key %s was sent but is not deleted", c.key)
		}
	}
	for _, b := range rt.blobs {
		oc := p.outcome[p.index(res.graph.find(b))]
		require.True(oc == outcomeBlocked || oc == outcomeNotSent, "blob %s: %d", b, oc)
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// No conditional write starts once the wall clock is within two write
// deadlines and the clock skew margin of the expiry of the lease, so that a
// collector that lost its lease stops deleting before another can take it
// over. The keys not reached stay to be condemned again.
func TestDeleteGC_StopsBeforeLeaseExpiry(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	start := time.Now()
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	orig := wallNow
	wallNow = func() time.Time { return time.Unix(0, clock.Load()) }
	t.Cleanup(func() { wallNow = orig })
	lease := &Lease{Epoch: 3}
	expiry := start.Add(time.Hour)
	lease.expiry.Store(expiry.UnixNano())

	log := &callLog{rangeOf: func(string) int { return 0 }}
	var objectCalls atomic.Int32
	log.after = func(c call) {
		if c.table == gc.ObjectsTable && objectCalls.Add(1) == 3 {
			clock.Store(expiry.Add(-2*DefaultWriteDeadline - clockSkewMargin + time.Second).UnixNano())
		}
	}
	f := newStepFixture(t, 1, log.options()...)
	for _, k := range testHashes(10) {
		f.object(k, "blob", nil)
	}
	res := f.mark(nil)
	d := f.deleter(lease, func(o *DeleteOpts) { o.DeleteWorkers = 1 })
	_, err := d.deleteStep(ctx, lease, res)
	require.ErrorIs(err, errLeaseExpiring)
	rep := d.rep.Step
	require.Equal(errLeaseExpiring.Error(), rep.Error)
	require.Equal(int32(3), objectCalls.Load())
	var gcCalls int
	for _, c := range log.calls {
		if c.table == gc.TableName {
			gcCalls++
		}
	}
	require.Equal(2, gcCalls)
	require.Equal(int64(3), rep.Deleted)
	require.Equal(int64(7), rep.NotSent)
	require.Equal(int64(1), rep.GCRowErrors)
	require.Zero(rep.Unknown)
}

// A step whose run is cancelled sends no call after that, counts the keys
// it did not reach as not sent, not as unknown, and returns the error, so
// that the cycle writes no list.
func TestDeleteStep_StopsWhenCancelled(t *testing.T) {
	require := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &callLog{rangeOf: func(string) int { return 0 }}
	var objectCalls atomic.Int32
	log.after = func(c call) {
		if c.table == gc.ObjectsTable && objectCalls.Add(1) == 3 {
			cancel()
		}
	}
	f := newStepFixture(t, 1, log.options()...)
	for _, k := range testHashes(10) {
		f.object(k, "blob", nil)
	}
	res := f.mark(nil)
	d := f.deleter(farLease(), func(o *DeleteOpts) { o.DeleteWorkers = 1 })
	_, err := d.deleteStep(ctx, farLease(), res)
	require.ErrorIs(err, context.Canceled)
	rep := d.rep.Step
	require.Equal(int32(3), objectCalls.Load())
	require.Equal(int64(3), rep.Deleted)
	require.Equal(int64(7), rep.NotSent)
	require.Zero(rep.Unknown)
}

// A step whose budget runs out starts no batch after that and ends without an
// error, so that the cycle goes on to its list. The batch it is in is sent in
// full, so its record names only keys it deleted; a key of the record left to
// a later cycle would lose its chunks an undo window after this record, before
// the undo window of its delete ends. The keys of the batches not started
// count as not sent and keep their rows for the next cycle.
func TestDeleteStep_StopsWhenOutOfTime(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	start := time.Now()
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	orig := wallNow
	wallNow = func() time.Time { return time.Unix(0, clock.Load()) }
	t.Cleanup(func() { wallNow = orig })
	end := start.Add(time.Minute)

	log := &callLog{rangeOf: func(string) int { return 0 }}
	var objectCalls atomic.Int32
	log.after = func(c call) {
		if c.table == gc.ObjectsTable && objectCalls.Add(1) == 2 {
			clock.Store(end.UnixNano())
		}
	}
	f := newStepFixture(t, 1, log.options()...)
	for _, k := range testHashes(10) {
		f.object(k, "blob", nil)
	}
	res := f.mark(nil)
	d := f.deleter(farLease(), func(o *DeleteOpts) { o.DeleteWorkers, o.BatchSize = 1, 4 })
	d.end = end
	d.rep.Budget = &BudgetReport{}
	deleted, err := d.deleteStep(ctx, farLease(), res)
	require.NoError(err)
	require.True(d.timeUp.Load())
	rep := d.rep.Step
	require.Empty(rep.Error)
	require.Equal(int32(4), objectCalls.Load())
	require.Equal(int64(4), rep.Deleted)
	require.Equal(int64(6), rep.NotSent)
	require.Zero(rep.Unknown)
	require.Equal(int64(1), rep.RecordsWritten)
	_, entries, err := readRecord(ctx, f.bucket, recordObjectName(DefaultStateName, stepCycle, 1, 0, 0))
	require.NoError(err)
	require.Len(entries, 4)
	for _, e := range entries {
		require.False(f.rowExists(gc.ObjectsTable, e.key.String()), e.key)
	}
	var present int
	for _, k := range f.keys {
		if f.rowExists(gc.ObjectsTable, k.String()) {
			present++
			require.False(deleted.has(res.graph.find(k)))
		}
	}
	require.Equal(6, present)
	d.endBudget(stepCycle)
	require.True(d.rep.Budget.OutOfTime)
}

// A budget that runs out after the last delete the step could send leaves
// nothing to the next cycle, so the cycle is not out of time. A key blocked
// by the plan, here by a parent that is no candidate, is no work left by the
// budget.
func TestDeleteStep_OutOfTimeWithNothingLeft(t *testing.T) {
	require := require.New(t)
	start := time.Now()
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	orig := wallNow
	wallNow = func() time.Time { return time.Unix(0, clock.Load()) }
	t.Cleanup(func() { wallNow = orig })
	end := start.Add(time.Minute)

	log := &callLog{rangeOf: func(string) int { return 0 }}
	log.after = func(c call) {
		if c.table == gc.ObjectsTable {
			clock.Store(end.UnixNano())
		}
	}
	f := newStepFixture(t, 1, log.options()...)
	h := testHashes(3)
	parent, outside, child := h[0], h[1], h[2]
	f.object(child, "blob", nil)
	f.object(parent, "tree", []Hash{child})
	f.objectWith(outside, "tree", []Hash{child}, nil, true)
	res := f.mark(nil)
	require.Equal(int64(1), res.plan.report.WouldDelete)

	d := f.deleter(farLease(), func(o *DeleteOpts) { o.DeleteWorkers = 1 })
	d.end = end
	d.rep.Budget = &BudgetReport{}
	_, err := d.deleteStep(context.Background(), farLease(), res)
	require.NoError(err)
	rep := d.rep.Step
	require.Equal(int64(1), rep.Deleted)
	require.Zero(rep.NotSent)
	require.Equal(int64(1), rep.Blocked)
	require.True(d.timeUp.Load())
	d.endBudget(stepCycle)
	require.False(d.rep.Budget.OutOfTime)
}

// A budget that runs out before the map rows leaves them and blocks their
// ends. No key counts as not sent, and the cycle is still out of time.
func TestDeleteStep_OutOfTimeBeforeTheMapRows(t *testing.T) {
	require := require.New(t)
	f := newStepFixture(t, 1)
	h := testHashes(2)
	for _, k := range h {
		f.object(k, "blob", nil)
	}
	f.mapRow(h[0], h[1], f.now.Add(-1000*time.Hour))
	res := f.mark(nil)
	d := f.deleter(farLease(), nil)
	d.end = time.Now().Add(-time.Minute)
	d.rep.Budget = &BudgetReport{}
	_, err := d.deleteStep(context.Background(), farLease(), res)
	require.NoError(err)
	rep := d.rep.Step
	require.Equal(int64(1), rep.MapRowsNotSent)
	require.Zero(rep.MapRowsDeleted)
	require.Zero(rep.Deleted)
	require.Zero(rep.NotSent)
	require.Equal(int64(2), rep.Blocked)
	require.True(f.rowExists(gc.MapsTableName, h[0].String()+"#"+h[1].String()))
	d.endBudget(stepCycle)
	require.True(d.rep.Budget.OutOfTime)
}

// A delete that fails with an error that is not transient stops the step: no
// other delete is sent, and the key it was sent for is read again.
func TestDeleteStep_StopsAfterAPermanentError(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	log := &callLog{rangeOf: func(string) int { return 0 }}
	var objectCalls atomic.Int32
	log.fail = func(c call) error {
		if c.table == gc.ObjectsTable && objectCalls.Add(1) == 2 {
			return status.Error(codes.PermissionDenied, "denied")
		}
		return nil
	}
	f := newStepFixture(t, 1, log.options()...)
	for _, k := range testHashes(10) {
		f.object(k, "blob", nil)
	}
	res := f.mark(nil)
	d := f.deleter(farLease(), func(o *DeleteOpts) { o.DeleteWorkers = 1 })
	_, err := d.deleteStep(ctx, farLease(), res)
	require.NoError(err)
	rep := d.rep.Step
	require.Contains(rep.Error, "PermissionDenied")
	require.Equal(int32(2), objectCalls.Load())
	require.Equal(int64(1), rep.Deleted)
	require.Equal(int64(1), rep.Unknown)
	require.Equal(int64(1), rep.UnknownPresent)
	require.Equal(int64(8), rep.NotSent)
}
