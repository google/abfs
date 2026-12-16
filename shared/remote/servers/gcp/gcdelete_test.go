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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

// deleteFixture is a condemnFixture whose cycles may delete: one server
// writes a live AbfsGcServers heartbeat, and fakeChecks answers for the Bigtable
// instance.
type deleteFixture struct {
	*condemnFixture
	checks *fakeChecks
}

func newDeleteFixture(t *testing.T) *deleteFixture {
	t.Helper()
	f := &deleteFixture{condemnFixture: newCondemnFixture(t), checks: &fakeChecks{clusters: []string{"c1"}}}
	f.server("srv-0-aa", false)
	return f
}

// server writes the heartbeat of a server process; lost records a lost touch.
func (f *deleteFixture) server(id string, lost bool) {
	f.t.Helper()
	s := &gc.Server{ID: id, Version: gc.ExtractorVersion, GC: true, TouchInterval: 36 * time.Hour, CacheTTL: time.Hour, HeartbeatInterval: 5 * time.Minute, LinkValidation: true}
	require.NoError(f.t, gc.WriteServer(context.Background(), f.s.casdb.SpannerClient(), s, lost, false))
}

// fakeChecks answers the checks of the Bigtable instance. hook runs once, at
// the next probe: after the mark of a cycle and before its delete step.
type fakeChecks struct {
	mu       sync.Mutex
	clusters []string
	probeErr error
	hook     func()
	probes   int
}

var _ collector.InstanceChecks = (*fakeChecks)(nil)

func (c *fakeChecks) Clusters(context.Context) ([]string, error) { return c.clusters, nil }

func (c *fakeChecks) ProbeConditionalWrite(context.Context) error {
	c.mu.Lock()
	c.probes++
	hook := c.hook
	c.hook = nil
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return c.probeErr
}

func (f *deleteFixture) deleteOpts() *collector.DeleteOpts {
	o := collector.DefaultDeleteOpts()
	o.Shards, o.ExpectedReplicas, o.Rate, o.BatchSize, o.DeleteRate = 3, 1, 0, 2, 0
	return &o
}

// delete runs a delete cycle and returns its result.
func (f *deleteFixture) delete(o *collector.DeleteOpts) *collector.Result {
	f.t.Helper()
	res, err := f.deleteWith(f.s.casdb.BTClient(), o)
	require.NoError(f.t, err)
	return res
}

// deleteWith runs a delete cycle whose collector uses the Bigtable client bt.
func (f *deleteFixture) deleteWith(bt *bigtable.Client, o *collector.DeleteOpts) (*collector.Result, error) {
	if o == nil {
		o = f.deleteOpts()
	}
	return collector.Delete(context.Background(), f.s.casdb.SpannerClient(), bt, f.s.storage.Bucket(f.bucket), f.s, f.checks, o)
}

// deletes runs a delete cycle that must not refuse.
func (f *deleteFixture) deletes(o *collector.DeleteOpts) *collector.Result {
	f.t.Helper()
	res := f.delete(o)
	require.Empty(f.t, res.Report.Delete.Refused)
	require.NotNil(f.t, res.Report.Delete.Step)
	return res
}

// age moves the completion of every complete list in AbfsGcLists back by 100 h,
// past the hold of 88 h at the default grace, so that a delete may remove
// their keys now.
func (f *deleteFixture) age() {
	f.t.Helper()
	ctx := context.Background()
	sp := f.s.casdb.SpannerClient()
	var muts []*spanner.Mutation
	err := sp.Single().Read(ctx, "AbfsGcLists", spanner.Key{collector.DefaultStateName}.AsPrefix(), []string{"Cycle", "CompleteTime"}).Do(func(row *spanner.Row) error {
		var cycle int64
		var complete spanner.NullTime
		if err := row.Columns(&cycle, &complete); err != nil {
			return err
		}
		if complete.Valid {
			muts = append(muts, spanner.Update("AbfsGcLists", []string{"Name", "Cycle", "CompleteTime"}, []any{collector.DefaultStateName, cycle, complete.Time.Add(-100 * time.Hour)}))
		}
		return nil
	})
	require.NoError(f.t, err)
	_, err = sp.Apply(ctx, muts)
	require.NoError(f.t, err)
}

// row returns the cells of the row key of table.
func (f *deleteFixture) row(table string, key entities.Hash) bigtable.Row {
	f.t.Helper()
	row, err := f.s.casdb.BTClient().Open(table).ReadRow(context.Background(), key.String())
	require.NoError(f.t, err)
	return row
}

func (f *deleteFixture) requireGone(keys ...entities.Hash) {
	f.t.Helper()
	for _, k := range keys {
		require.Empty(f.t, f.row("objects", k), "objects row of %s", k)
		f.s.forget(k)
		require.True(f.t, entities.IsNotExist(readObject(f.s, k)), "object %s", k)
	}
}

func (f *deleteFixture) requirePresent(keys ...entities.Hash) {
	f.t.Helper()
	for _, k := range keys {
		f.s.forget(k)
		require.NoError(f.t, readObject(f.s, k), "object %s", k)
	}
}

// newInterceptedClient returns a Bigtable client of the emulator whose calls
// pass through the interceptors.
func newInterceptedClient(t *testing.T, opts ...grpc.DialOption) *bigtable.Client {
	t.Helper()
	conn, err := grpc.NewClient(os.Getenv("BIGTABLE_EMULATOR_HOST"), append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	bt, err := bigtable.NewClient(context.Background(), emulatorProject, emulatorBigtable, option.WithGRPCConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { _ = bt.Close() })
	return bt
}

// condMutations intercepts the conditional mutations of a client: before
// runs ahead of each one and may answer it with an error, after runs once
// it returned.
func condMutations(before func(table, key string) error, after func(table, key string)) grpc.DialOption {
	return grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		m, ok := req.(*bigtablepb.CheckAndMutateRowRequest)
		if !ok {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		table, key := m.GetTableName()[strings.LastIndex(m.GetTableName(), "/")+1:], string(m.GetRowKey())
		if before != nil {
			if err := before(table, key); err != nil {
				return err
			}
		}
		err := invoker(ctx, method, req, reply, cc, opts...)
		if after != nil {
			after(table, key)
		}
		return err
	})
}

func (f *deleteFixture) setMarker(key entities.Hash, cells ...[]byte) {
	f.t.Helper()
	mut := bigtable.NewMutation()
	mut.DeleteCellsInColumn(gc.ObjectsFamily, gc.CondemnedColumn)
	for i, c := range cells {
		mut.Set(gc.ObjectsFamily, gc.CondemnedColumn, bigtable.Time(time.Now().Add(time.Duration(i)*time.Second)), c)
	}
	require.NoError(f.t, f.s.casdb.BTClient().Open("objects").Apply(context.Background(), key.String(), mut))
}

// A delete removes an object only while the newest cell of its marker holds
// the value the scan read for that key, read in the conditional write itself:
// a marker changed between the read before the delete and the delete keeps
// the object. One cycle deletes the keys of two lists, each with its own
// value. A row deleted in between is counted deleted and gets no row back.
// The cycle writes no marker on a key whose recorded marker it read.
func TestDeleteGC_MatchesTheMarkerTheScanRead(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	exact := f.blob("exact marker", f.old)
	older := f.blob("older marker", f.old)
	newer := f.blob("newer marker", f.old)
	none := f.blob("marker cleared", f.old)
	twoCells := f.blob("old cell matches, newest does not", f.old)
	gone := f.blob("row deleted", f.old)
	f.delete(nil)
	// A key of another complete list, cycle 7, with a marker of its own.
	other := f.blob("marker of another list", f.old)
	f.setMarker(other, marker(7))
	_, err := f.s.casdb.SpannerClient().Apply(ctx, []*spanner.Mutation{spanner.Insert("AbfsGcLists",
		[]string{"Name", "Cycle", "SnapshotTime", "CompleteTime", "CacheTTLSeconds", "Markers"},
		[]any{collector.DefaultStateName, int64(7), f.old, time.Now().Add(-200 * time.Hour), int64(3600), int64(1)})})
	require.NoError(err)
	f.age()

	changes := map[string]func(){
		older.String():    func() { f.setMarker(older, marker(0)) },
		newer.String():    func() { f.setMarker(newer, marker(2)) },
		none.String():     func() { f.setMarker(none) },
		twoCells.String(): func() { f.setMarker(twoCells, marker(1), marker(0)) },
		gone.String(): func() {
			mut := bigtable.NewMutation()
			mut.DeleteRow()
			require.NoError(f.s.casdb.BTClient().Open("objects").Apply(context.Background(), gone.String(), mut))
		},
	}
	var mu sync.Mutex
	bt := newInterceptedClient(t, condMutations(func(table, key string) error {
		mu.Lock()
		change := changes[key]
		delete(changes, key)
		mu.Unlock()
		if table == "objects" && change != nil {
			change()
		}
		return nil
	}, nil))
	res, err := f.deleteWith(bt, nil)
	require.NoError(err)
	require.Empty(res.Report.Delete.Refused)
	require.Len(res.Report.Delete.Plan.Lists, 2)
	step := res.Report.Delete.Step
	require.Equal(int64(3), step.Deleted)
	require.Equal(int64(4), step.NotMatched)
	f.requireGone(exact, gone, other)
	f.requirePresent(older, newer, none, twoCells)
	require.Equal([][]byte{marker(0)}, f.markerCells(older))
	require.Equal([][]byte{marker(2)}, f.markerCells(newer))
	require.Empty(f.markerCells(none))
	require.Zero(res.Report.Condemn.Condemned)
}

// A key whose row is gone between the consistency scan and the read of the
// delete step is not condemned again, so that its marker does not write a
// row that holds only the marker. A key rescued in between stays without a
// marker until a later cycle condemns it again.
func TestDeleteGC_GoneRowGetsNoMarker(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	gone := f.blob("row gone before the delete step", f.old)
	kept := f.blob("rescued before the delete step", f.old)
	f.delete(nil)
	f.age()

	f.checks.hook = func() {
		del := bigtable.NewMutation()
		del.DeleteRow()
		require.NoError(f.s.casdb.BTClient().Open("objects").Apply(context.Background(), gone.String(), del))
		f.setMarker(kept)
	}
	res := f.deletes(nil)
	step := res.Report.Delete.Step
	require.Equal(int64(1), step.Gone)
	require.Equal(int64(1), step.NotMatched)
	require.Zero(step.Deleted)
	require.Empty(f.row("objects", gone))
	require.Empty(f.markerCells(kept))
	require.Zero(res.Report.Condemn.Condemned)

	res = f.deletes(nil)
	require.Equal(int64(1), res.Report.Condemn.Condemned)
	require.Equal([][]byte{marker(3)}, f.markerCells(kept))
}

// A server that reads a condemned commit between the mark and the delete
// step rescues it, and the step then keeps the commit and everything below
// it, which the next cycle finds live through the rescue's touch.
func TestDeleteGC_RescuedParentKeepsItsChildren(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	blob := f.blob("file", f.old)
	tree := f.tree(f.old, blob)
	commit := f.commit(tree, "dropped", f.old)
	other := f.blob("not read", f.old)
	f.delete(nil)
	f.age()

	require.NoError(f.s.enableGCHooks(context.Background(), &NewServerOpts{GCTouchInterval: time.Hour}))
	t.Cleanup(f.s.stopGCHooks)
	f.checks.hook = func() {
		f.s.forget(commit)
		require.NoError(readObject(f.s, commit))
	}
	res := f.deletes(nil)
	step := res.Report.Delete.Step
	require.Equal(int64(1), step.NotMatched)
	require.Equal([]string{commit.String()}, step.NotMatchedSample)
	require.Equal(int64(2), step.Blocked)
	require.Equal(int64(1), step.Deleted)
	f.requireGone(other)
	f.requirePresent(commit, tree, blob)

	res = f.run(nil)
	requireReachable(t, res, true, commit, tree, blob)
	require.Zero(res.Report.Delete.Plan.WouldDelete)
}

// An object written again after its row was deleted keeps its new row and
// its gc row, whose links are newer than the grace start; the record of the
// batch holds the content descriptor of the deleted row.
func TestDeleteGC_RePutBetweenRowAndGCRowDelete(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	content := "written again"
	key := f.blob(content, f.old)
	oldDesc := f.row("objects", key)["data"]
	var done atomic.Bool
	bt := newInterceptedClient(t, condMutations(nil, func(table, k string) {
		if table == "objects" && k == key.String() && !done.Swap(true) {
			f.s.forget(key)
			f.blob(content, time.Now())
		}
	}))
	f.delete(nil)
	f.age()

	res, err := f.deleteWith(bt, nil)
	require.NoError(err)
	step := res.Report.Delete.Step
	require.Equal(int64(1), step.Deleted)
	require.Equal(int64(1), step.GCRowsKept)
	require.Zero(step.GCRowsDeleted)
	f.requirePresent(key)
	require.NotEmpty(f.row(gc.TableName, key)[gc.EdgesFamily])
	newDesc := f.row("objects", key)["data"]
	require.NotEqual(oldDesc, newDesc)

	var records [][]byte
	it := f.s.storage.Bucket(f.bucket).Objects(ctx, &storage.Query{Prefix: step.Records})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		require.NoError(err)
		r, err := f.s.storage.Bucket(f.bucket).Object(attrs.Name).NewReader(ctx)
		require.NoError(err)
		b, err := io.ReadAll(r)
		require.NoError(err)
		require.NoError(r.Close())
		records = append(records, b)
	}
	require.Len(records, 1)
	for _, item := range oldDesc {
		if item.Column == "data:content" {
			require.True(bytes.Contains(records[0], item.Value), "the record lacks the deleted descriptor")
		}
	}
	res = f.run(nil)
	requireReachable(t, res, true, key)
}

// The map rows that name a candidate go before any object: a row deleted,
// a row written or used since the grace start is kept and keeps both its
// ends, as does one whose delete fails; a row whose two ends are of types the
// cycle may not delete stays. An eval row past the map retention whose two
// ends stay is deleted, unless it was used since that threshold.
func TestDeleteGC_MapRows(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	old := f.old
	env := f.object(&binding.EnvVars{Vars: map[string]string{"PATH": "/bin"}}, old)
	f.ref("platform/a", "refs/heads/env", env, old)
	evalRow := func(name string, at time.Time) (req, resp entities.Hash) {
		req = f.object(&binding.EvalRequest{Version: binding.CurrentEvalRequestVersion, Command: name, EnvVars: env}, old)
		resp = f.object(&binding.EvalResponse{Version: binding.CurrentEvalResponseVersion, EvalRequest: req}, old)
		f.mapRow(req, resp, at)
		return req, resp
	}
	delReq, delResp := evalRow("deleted", old)
	usedReq, usedResp := evalRow("used after the scan", old)
	failReq, failResp := evalRow("delete fails", old)
	tree := f.tree(old, f.blob("tree of a dead deep tree", old))
	dtReq := f.object(&objects.DeepTreeRequest{Version: objects.CurrentDeepTreeRequestVersion, Tree: tree}, old)
	dt := f.object(&gitobjects.DeepTreeObject{DeepTree: entities.DeepTree{Entries: []*entities.DeepEntry{{Name: "d", Mode: entities.FileModeDir, Hash: tree}}}}, old)
	f.mapRow(dtReq, dt, old)
	// Eval rows whose ends a ref keeps.
	expReq, expResp := evalRow("expired", old)
	f.ref("platform/a", "refs/heads/exp", expResp, old)
	touchedReq, touchedResp := evalRow("expired, used after the scan", old)
	f.ref("platform/a", "refs/heads/touched", touchedResp, old)
	recentReq, recentResp := evalRow("recent", time.Now().Add(-time.Hour))
	f.ref("platform/a", "refs/heads/recent", recentResp, old)
	// A condemn cycle runs no delete step, so the expired rows stay for the
	// delete cycle.
	_, err := f.condemn(nil)
	require.NoError(err)
	f.age()

	f.checks.hook = func() {
		f.mapRow(usedReq, usedResp, time.Now())
		f.mapRow(touchedReq, touchedResp, time.Now())
	}
	var mu sync.Mutex
	var order []string
	failRow := failReq.String() + "#" + failResp.String()
	bt := newInterceptedClient(t, condMutations(func(table, key string) error {
		mu.Lock()
		order = append(order, table)
		mu.Unlock()
		if key == failRow {
			return status.Error(codes.PermissionDenied, "refused by the test")
		}
		return nil
	}, nil))
	o := f.deleteOpts()
	for _, t := range gc.TypeNames() {
		if t != string(objects.ObjectTypeDeepTreeRequest) && t != string(gitobjects.ObjectTypeDeepTree) {
			o.Types = append(o.Types, t)
		}
	}
	res, err := f.deleteWith(bt, o)
	require.NoError(err)
	require.Empty(res.Report.Delete.Refused)
	plan, step := res.Report.Delete.Plan, res.Report.Delete.Step
	require.Equal(int64(3), plan.MapRows)
	require.Equal(int64(1), plan.MapRowsKeptForTypes)
	require.Equal(int64(2), plan.ExpiredEvalMapRows)
	require.Equal(int64(2), step.MapRowsDeleted)
	require.Equal(int64(2), step.MapRowsKept)
	require.Equal(int64(1), step.MapRowErrors)
	firstObject := slices.Index(order, "objects")
	require.Positive(firstObject)
	require.NotContains(order[firstObject:], "maps", "a map row delete came after an object delete")

	mapRowExists := func(from, to entities.Hash) bool {
		row, err := f.s.casdb.BTClient().Open("maps").ReadRow(context.Background(), from.String()+"#"+to.String())
		require.NoError(err)
		return len(row) > 0
	}
	require.False(mapRowExists(delReq, delResp))
	f.requireGone(delReq, delResp)
	require.True(mapRowExists(usedReq, usedResp))
	require.True(mapRowExists(failReq, failResp))
	f.requirePresent(usedReq, usedResp, failReq, failResp)
	require.True(mapRowExists(dtReq, dt))
	f.requirePresent(dtReq, dt, tree)
	require.Equal(int64(2), step.TypeNotAllowed)
	require.False(mapRowExists(expReq, expResp))
	require.True(mapRowExists(touchedReq, touchedResp))
	require.True(mapRowExists(recentReq, recentResp))
	f.requirePresent(expReq, expResp, touchedReq, touchedResp, recentReq, recentResp)
}

// A refused delete never stops the condemn: the cycle publishes and
// completes its list, and the markers of complete lists stay for a later
// delete. A cycle before the hold of the first list has ended deletes
// nothing and refuses nothing. A probe error that is not a refusal code and
// a second cluster each refuse with a reason.
func TestDeleteGC_RefusedCycleCondemns(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	key := f.blob("unreachable file", f.old)
	o := f.deleteOpts()
	ready := func() {
		f.checks.clusters, f.checks.probeErr = []string{"c1"}, nil
	}
	ready()
	res := f.delete(o)
	require.Empty(res.Report.Delete.Refused)
	require.Zero(res.Report.Delete.Step.Deleted)
	require.Equal([][]byte{marker(1)}, f.markerCells(key))
	ready()
	res = f.delete(o)
	require.Equal(int64(1), res.Report.Delete.Plan.Held)
	require.Zero(res.Report.Delete.Step.Deleted)
	f.age()

	tests := []struct {
		name   string
		change func()
		want   string
	}{
		{"two clusters", func() { f.checks.clusters = []string{"c1", "c2"} }, "the Bigtable instance has 2 clusters"},
		{"probe fails", func() { f.checks.probeErr = status.Error(codes.Internal, "injected") }, "the conditional write probe failed: rpc error: code = Internal desc = injected"},
	}
	for _, tt := range tests {
		ready()
		tt.change()
		res := f.delete(o)
		r := res.Report
		require.Len(r.Delete.Refused, 1, tt.name)
		require.Contains(r.Delete.Refused[0], tt.want, tt.name)
		require.Nil(r.Delete.Step, tt.name)
		// The chunk step of older records runs in a refused cycle too.
		require.NotNil(r.Delete.Chunks, tt.name)
		require.Zero(r.Condemn.Condemned, tt.name)
		require.Equal([][]byte{marker(1)}, f.markerCells(key), tt.name)
		location, complete := f.listState()
		require.Equal(r.Condemn.List, location.StringVal, tt.name)
		require.True(complete.Bool, tt.name)
		f.age()
	}
	ready()
	res = f.delete(o)
	require.Empty(res.Report.Delete.Refused)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	f.requireGone(key)
}

// A mount without the keep-alive that abfs unmount ended refuses no deletes
// of blobs; a live one does.
func TestDeleteGC_EndedMountWithoutKeepAlive(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	recent := time.Now().Add(-time.Hour)
	f.mount("refs/abfs/mount/user/u/1", nil, recent)
	f.ref(entities.ABFSMetaProject, "refs/abfs/unmount/user/u/1", f.blob("unmount details", f.old), recent)
	key := f.blob("unreachable file", f.old)
	_, err := f.condemn(nil)
	require.NoError(err)
	f.age()

	res := f.deletes(nil)
	require.Equal(int64(1), res.Report.Refs[collector.RefMount].Ended)
	require.Zero(res.Report.LiveMounts.WithoutKeepAlive)
	require.Empty(res.Report.Delete.Warnings)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	f.requireGone(key)

	f.mount("refs/abfs/mount/user/u/2", nil, recent)
	f.age()
	res = f.delete(nil)
	require.Equal(int64(1), res.Report.LiveMounts.WithoutKeepAlive)
	require.True(slices.ContainsFunc(res.Report.Delete.Refused, func(s string) bool {
		return strings.Contains(s, "1 live mounts run without the GC keep-alive")
	}), "%q", res.Report.Delete.Refused)
	require.Nil(res.Report.Delete.Step)
}

// The cycle runs its steps in order: a refusal of the condemn checks stops
// the cycle before any delete check; the checks of the instance run before
// the markers of live keys are cleared, the delete step after that and
// before the cycle's own markers; and the second read of the servers runs
// after the first checks, so that a server of an older version that started
// in between refuses the deletes. A touch lost in between refuses nothing.
func TestDeleteGC_CycleOrder(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	live := f.blob("reached again", f.old)
	dead := f.blob("deleted", f.old)
	f.delete(nil)
	f.age()
	f.ref("platform/a", "refs/heads/main", f.tree(f.old, live), f.old)
	newer := f.blob("unreachable since the list", f.old)

	var mu sync.Mutex
	var events []string
	add := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	f.checks.hook = func() { add("checks") }
	mutateRows := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		s, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil || !strings.HasSuffix(method, "/MutateRows") {
			return s, err
		}
		return &mutateLog{ClientStream: s, add: add}, nil
	})
	bt := newInterceptedClient(t, mutateRows, condMutations(func(table, key string) error {
		if table == "objects" {
			add("delete")
		}
		return nil
	}, nil))
	res, err := f.deleteWith(bt, nil)
	require.NoError(err)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	require.Equal([]string{"checks", "clear", "delete", "mark"}, slices.Compact(events))
	f.requireGone(dead)
	require.Equal([][]byte{marker(2)}, f.markerCells(newer))

	// A server of an older version that starts after the first read of the
	// servers refuses at the second.
	other := f.blob("kept by an older server", f.old)
	_, err = f.condemn(nil)
	require.NoError(err)
	f.age()
	f.checks.hook = func() {
		s := &gc.Server{ID: "srv-0-old", Version: gc.ExtractorVersion - 1, GC: true, TouchInterval: 36 * time.Hour, CacheTTL: time.Hour, HeartbeatInterval: 5 * time.Minute, LinkValidation: true}
		require.NoError(gc.WriteServer(ctx, f.s.casdb.SpannerClient(), s, false, false))
	}
	// It ran in the window of the list too, which the cycle cannot complete.
	res, err = f.deleteWith(f.s.casdb.BTClient(), nil)
	require.ErrorContains(err, "does not complete its list")
	require.Len(res.Report.Delete.Refused, 2)
	require.Contains(res.Report.Delete.Refused[0], "server srv-0-old: follows the GC rules of version 4")
	require.Nil(res.Report.Delete.Step)
	f.requirePresent(other, newer)

	// A touch lost after the first read refuses nothing.
	_, err = f.s.casdb.SpannerClient().Apply(ctx, []*spanner.Mutation{spanner.Delete("AbfsGcServers", spanner.Key{"srv-0-old"})})
	require.NoError(err)
	f.age()
	f.checks.hook = func() { f.server("srv-0-aa", true) }
	res = f.deletes(nil)
	require.Equal(int64(2), res.Report.Delete.Step.Deleted)
	f.requireGone(other, newer)

	// With no server heartbeat the condemn checks refuse, and no delete
	// check runs.
	_, err = f.s.casdb.SpannerClient().Apply(ctx, []*spanner.Mutation{spanner.Delete("AbfsGcServers", spanner.AllKeys())})
	require.NoError(err)
	probes := f.checks.probes
	_, err = f.deleteWith(f.s.casdb.BTClient(), nil)
	var refused *collector.ErrCondemnRefused
	require.ErrorAs(err, &refused)
	require.Equal(probes, f.checks.probes)
}

// A delete cycle whose time budget runs out stops its delete step without an
// error and still condemns: it writes and completes its list, marks what
// became unreachable since the last list, and reports the stop as its
// outcome. The batch it was in when the budget ran out is sent in full, and
// the keys of the batches it did not start keep their markers. An undo of the
// cycle restores every key its record names. The next cycle, without a
// deadline, deletes the rest.
func TestDeleteGC_OutOfTime(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	// The depots of the server, which the undo reads the chunks from.
	require.NoError(f.s.setMasterDepot(context.Background(), f.bucket, false))
	t.Cleanup(func() { _ = f.s.storage.Close() })
	var dead []entities.Hash
	for i := range 6 {
		dead = append(dead, f.blob(fmt.Sprintf("deleted %d", i), f.old))
	}
	f.delete(nil)
	f.age()
	newer := f.blob("unreachable since the list", f.old)

	// One key range and one delete in flight: the clock of the budget passes
	// its end during the first delete, and the step sends the rest of that
	// batch of two and no other.
	o := f.deleteOpts()
	o.Shards, o.DeleteWorkers = 1, 1
	o.Deadline = time.Now().Add(collector.DeadlineReserve + time.Hour)
	var ahead atomic.Int64
	o.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	var deletes atomic.Int32
	bt := newInterceptedClient(t, condMutations(func(table, key string) error {
		if table == "objects" && deletes.Add(1) == 1 {
			ahead.Store(int64(2 * time.Hour))
		}
		return nil
	}, nil))
	res, err := f.deleteWith(bt, o)
	require.NoError(err)
	r := res.Report
	require.Equal(collector.OutcomeDeleteOutOfTime, r.Outcome())
	require.True(r.Delete.Budget.OutOfTime)
	require.Empty(r.Delete.Step.Error)
	require.Equal(int32(2), deletes.Load())
	require.Equal(int64(2), r.Delete.Step.Deleted)
	require.Equal(int64(len(dead)-2), r.Delete.Step.NotSent)
	require.NotEmpty(r.Condemn.List)
	require.True(f.listRecord(r.Cycle).Complete())
	require.Equal(int64(1), r.Condemn.Condemned)
	require.Equal(int64(len(dead)-2), r.Condemn.Kept)
	require.Equal([][]byte{marker(byte(r.Cycle))}, f.markerCells(newer))
	var deleted, left []entities.Hash
	for _, k := range dead {
		if len(f.row("objects", k)) == 0 {
			deleted = append(deleted, k)
			continue
		}
		left = append(left, k)
		require.Equal([][]byte{marker(byte(r.Cycle - 1))}, f.markerCells(k))
	}
	require.Len(deleted, 2)

	rep, _ := f.undo(r.Cycle, r.Cycle)
	require.Equal(int64(2), rep.Restored)
	require.Zero(rep.Present)
	require.Zero(rep.NotRestored())
	f.requirePresent(dead...)

	res = f.deletes(nil)
	require.Equal(collector.OutcomeOK, res.Report.Outcome())
	require.Nil(res.Report.Delete.Budget)
	require.Equal(int64(len(left)), res.Report.Delete.Step.Deleted)
	f.requireGone(left...)
	f.requirePresent(deleted...)
}

// mutateLog records whether each bulk write of the objects table clears
// markers or sets them.
type mutateLog struct {
	grpc.ClientStream
	add func(string)
}

func (m *mutateLog) SendMsg(msg any) error {
	if req, ok := msg.(*bigtablepb.MutateRowsRequest); ok && strings.HasSuffix(req.GetTableName(), "/objects") {
		e := "clear"
		for _, entry := range req.GetEntries() {
			for _, mut := range entry.GetMutations() {
				if mut.GetSetCell() != nil {
					e = "mark"
				}
			}
		}
		m.add(e)
	}
	return m.ClientStream.SendMsg(msg)
}

// A delete whose outcome is unknown after its retries is read again at the
// end of the step: a key whose row stays keeps its marker, as does its child,
// which it blocked; a key whose row is gone counts as deleted and gets no
// marker. A read that fails stops the cycle before its list; the next cycle
// plans from the markers and deletes.
func TestDeleteGC_UnknownOutcome(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	kept := f.blob("child of the kept parent", f.old)
	keptParent := f.tree(f.old, kept)
	child := f.blob("child of the deleted parent", f.old)
	parent := f.tree(f.old, child)
	f.delete(nil)
	f.age()

	unavailable := status.Error(codes.Unavailable, "injected")
	bt := newInterceptedClient(t, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		m, ok := req.(*bigtablepb.CheckAndMutateRowRequest)
		switch {
		case !ok || !strings.HasSuffix(m.GetTableName(), "/objects"):
		case string(m.GetRowKey()) == keptParent.String():
			return unavailable
		case string(m.GetRowKey()) == parent.String():
			_ = invoker(ctx, method, req, reply, cc, opts...)
			return unavailable
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}))
	res, err := f.deleteWith(bt, nil)
	require.NoError(err)
	step := res.Report.Delete.Step
	require.Equal(int64(2), step.Unknown)
	require.Equal(int64(1), step.UnknownPresent)
	require.Equal(int64(1), step.UnknownDeleted)
	require.Equal(int64(2), step.Blocked)
	require.Equal(int64(1), step.Deleted)
	f.requireGone(parent)
	f.requirePresent(keptParent, kept, child)
	for _, k := range []entities.Hash{keptParent, kept, child} {
		require.Equal([][]byte{marker(1)}, f.markerCells(k), k)
	}
	require.Zero(res.Report.Condemn.Condemned)

	// The next cycle cannot read the kept parent again.
	f.age()
	var failReads atomic.Bool
	reads := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		s, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil || !strings.HasSuffix(method, "/ReadRows") {
			return s, err
		}
		return &failingRead{ClientStream: s, key: keptParent.String(), fail: &failReads}, nil
	})
	bt = newInterceptedClient(t, reads, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if m, ok := req.(*bigtablepb.CheckAndMutateRowRequest); ok && string(m.GetRowKey()) == keptParent.String() {
			failReads.Store(true)
			return unavailable
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}))
	_, err = f.deleteWith(bt, nil)
	require.ErrorContains(err, "whose delete had an unknown outcome")
	location, _ := f.listState()
	require.Equal("abfsgc/condemned/default/2", location.StringVal)
	f.requirePresent(keptParent, kept)

	f.age()
	res = f.deletes(nil)
	require.Equal(int64(2), res.Report.Delete.Step.Deleted)
	f.requireGone(keptParent, kept, child)
}

// failingRead fails a read of the objects table that names key once fail is
// set.
type failingRead struct {
	grpc.ClientStream
	key    string
	fail   *atomic.Bool
	failed bool
}

func (r *failingRead) SendMsg(m any) error {
	if req, ok := m.(*bigtablepb.ReadRowsRequest); ok && r.fail.Load() && strings.HasSuffix(req.GetTableName(), "/objects") {
		for _, k := range req.GetRows().GetRowKeys() {
			if string(k) == r.key {
				r.failed = true
			}
		}
	}
	return r.ClientStream.SendMsg(m)
}

func (r *failingRead) RecvMsg(m any) error {
	if r.failed {
		return status.Error(codes.PermissionDenied, "read refused by the test")
	}
	return r.ClientStream.RecvMsg(m)
}

// A condemn cycle and the delete cycles after it over objects of every
// retention class delete, once the hold of the list has ended and not before,
// exactly the objects that are still unreachable with its marker, with the
// map rows that name them, and leave every object a root reaches readable.
// The delete cycle writes no marker to a deleted key and deletes what its
// plan counted. A key of the list whose objects row was removed before the
// scan is no candidate and keeps none of its children.
func TestDeleteGC_EndToEnd(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	old, recentRef := f.old, time.Now().Add(-time.Hour)
	var live, dead []entities.Hash
	keep := func(k ...entities.Hash) { live = append(live, k...) }
	drop := func(k ...entities.Hash) { dead = append(dead, k...) }

	// A branch moved by a force push.
	oldBlob := f.blob("old file", old)
	oldTree := f.tree(old, oldBlob)
	oldCommit := f.commit(oldTree, "old", old)
	drop(oldBlob, oldTree, oldCommit)
	newBlob := f.blob("new file", old)
	newTree := f.tree(old, newBlob)
	newCommit := f.commit(newTree, "new", old)
	f.ref("platform/a", "refs/heads/main", newCommit, old)
	status := f.blob("status", old)
	f.ref("platform/a", binding.ProjectStatusRef, status, old)
	keep(newBlob, newTree, newCommit, status)

	// Builds and unmounts past their retention and within it.
	oldLog := f.blob("old ninja log", old)
	oldOutput := f.blob("old output", old)
	oldRootEnd := f.tree(old, oldOutput)
	oldBuild := f.object(&binding.BuildInfo{Version: binding.CurrentBuildInfoVersion, BuildStartData: binding.BuildStartData{BuildID: "b1"}, NinjaLog: oldLog.String(), RootEnd: oldRootEnd.String()}, old)
	f.ref(entities.ABFSMetaProject, "refs/abfs/build/user/u/b1", oldBuild, old)
	drop(oldLog, oldOutput, oldRootEnd, oldBuild)
	newLog := f.blob("new ninja log", old)
	newBuild := f.object(&binding.BuildInfo{Version: binding.CurrentBuildInfoVersion, BuildStartData: binding.BuildStartData{BuildID: "b2"}, NinjaLog: newLog.String()}, old)
	f.ref(entities.ABFSMetaProject, "refs/abfs/build/user/u/b2", newBuild, recentRef)
	keep(newLog, newBuild)
	oldUnmount := f.blob("old unmount details", old)
	f.ref(entities.ABFSMetaProject, "refs/abfs/unmount/user/u/3", oldUnmount, old)
	drop(oldUnmount)
	newUnmount := f.blob("new unmount details", old)
	f.ref(entities.ABFSMetaProject, "refs/abfs/unmount/user/u/4", newUnmount, recentRef)
	keep(newUnmount)

	// Eval maps unused past the map retention and used recently.
	env := f.object(&binding.EnvVars{Vars: map[string]string{"PATH": "/bin"}}, old)
	keep(env)
	evalRow := func(name string, at time.Time) []entities.Hash {
		out := f.blob(name+" output", old)
		req := f.object(&binding.EvalRequest{Version: binding.CurrentEvalRequestVersion, Command: name, EnvVars: env}, old)
		resp := f.object(&binding.EvalResponse{
			Version:     binding.CurrentEvalResponseVersion,
			EvalRequest: req,
			WritePatch:  entities.Patch{{Path: "out/" + name, Mode: entities.FileModeRegular, Hash: out}},
		}, old)
		f.mapRow(req, resp, at)
		return []entities.Hash{out, req, resp}
	}
	drop(evalRow("old step", old)...)
	keep(evalRow("new step", recentRef)...)

	// Pusher maps of a live tree and of a tree nothing reaches, and LFS.
	pusherRow := func(tree entities.Hash) []entities.Hash {
		req := f.object(&objects.DeepTreeRequest{Version: objects.CurrentDeepTreeRequestVersion, Tree: tree}, old)
		result := f.object(&gitobjects.DeepTreeObject{DeepTree: entities.DeepTree{Entries: []*entities.DeepEntry{{Name: "d", Mode: entities.FileModeDir, Hash: tree}}}}, old)
		f.mapRow(req, result, old)
		return []entities.Hash{req, result}
	}
	keep(pusherRow(newTree)...)
	drop(pusherRow(oldTree)...)
	lfsContent := f.blob("lfs content", old)
	lfsReq := f.object(&binding.LFSRequest{LFSOID: "oid"}, old)
	lfsRes := f.object(&binding.LFSResult{LFSRequest: lfsReq, ABFSOID: lfsContent}, old)
	f.mapRow(lfsReq, lfsRes, old)
	keep(lfsContent, lfsReq, lfsRes)

	// A live mount, an idle one, a workspace, recent and touched objects.
	pinnedBlob := f.blob("pinned file", old)
	pinnedTree := f.tree(old, pinnedBlob)
	pinnedCommit := f.commit(pinnedTree, "pinned", old)
	liveDetails, livePinned := f.mount("refs/abfs/mount/user/u/1", []string{pinnedCommit.String()}, recentRef)
	keep(pinnedBlob, pinnedTree, pinnedCommit, liveDetails, livePinned)
	idleBlob := f.blob("idle file", old)
	idleTree := f.tree(old, idleBlob)
	idleCommit := f.commit(idleTree, "idle", old)
	idleDetails, idlePinned := f.mount("refs/abfs/mount/user/u/2", []string{idleCommit.String()}, old)
	drop(idleBlob, idleTree, idleCommit, idleDetails, idlePinned)
	wsBlob := f.blob("workspace file", old)
	wsTree := f.tree(old, wsBlob)
	ws := f.workspace("refs/abfs/ws/user/u/ws1", entities.Hash{}, wsTree)
	keep(wsBlob, wsTree, ws)
	recentBlob := f.blob("reached by a recent tree", old)
	keep(recentBlob, f.tree(time.Now(), recentBlob))
	touched := f.blob("touched", old)
	f.touch(touched, time.Now())
	keep(touched)

	// A gc row without an objects row, and a parent whose objects row goes
	// after the first list.
	missing := objects.HashBlobBytes([]byte("never pushed"))
	danglingTree, _ := treeOf(missing)
	f.gcRow(danglingTree, "tree", []entities.Hash{missing}, old)
	orphan := f.blob("child of a parent without a row", old)
	rowless := f.tree(old, orphan)
	drop(orphan)

	_, err := f.condemn(nil)
	require.NoError(err)
	del := bigtable.NewMutation()
	del.DeleteRow()
	require.NoError(f.s.casdb.BTClient().Open("objects").Apply(context.Background(), rowless.String(), del))
	o := f.deleteOpts()
	o.AcceptMountsWithoutKeepAlive = true
	res := f.deletes(o)
	plan := res.Report.Delete.Plan
	require.Zero(plan.Candidates)
	require.Equal(int64(len(dead)), plan.Held)
	require.Zero(res.Report.Delete.Step.Deleted)
	require.Zero(res.Report.Condemn.Condemned)
	f.age()

	res = f.deletes(o)
	r := res.Report
	require.Equal(int64(len(dead)), r.Delete.Plan.Candidates)
	require.Zero(r.Delete.Plan.BlockedByNoncandidateParent)
	require.Len(r.Delete.Warnings, 1)
	require.Contains(r.Delete.Warnings[0], "1 live mounts run without the GC keep-alive")
	step := r.Delete.Step
	require.Equal(int64(len(dead)), step.Deleted)
	require.Equal(r.Delete.Plan.WouldDelete, step.Deleted)
	require.Zero(step.NotMatched + step.Blocked + step.Unknown + step.Gone)
	require.Equal(int64(2), step.MapRowsDeleted)
	require.Equal(step.Deleted, step.GCRowsDeleted)
	require.Zero(r.Condemn.Condemned)
	f.requireGone(dead...)
	for _, k := range dead {
		require.Empty(f.row(gc.TableName, k), "gc row of %s", k)
	}
	f.requirePresent(live...)
	require.NotEmpty(f.row(gc.TableName, danglingTree))
	require.NotEmpty(f.row(gc.TableName, rowless))

	// The next cycle finds every remaining object where it was.
	res = f.run(nil)
	requireReachable(t, res, true, live...)
	require.Equal(int64(2), res.Report.Objects.Unreachable)
}

// pointReads calls read with the table and the row keys of each point read
// of a client, and range with the table of each scan of a key range.
func pointReads(read func(table string, keys [][]byte), ranges func(table string)) grpc.DialOption {
	return grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		s, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil || !strings.HasSuffix(method, "/ReadRows") {
			return s, err
		}
		return &readSeen{ClientStream: s, read: read, ranges: ranges}, nil
	})
}

type readSeen struct {
	grpc.ClientStream
	read   func(table string, keys [][]byte)
	ranges func(table string)
}

func (r *readSeen) SendMsg(m any) error {
	if req, ok := m.(*bigtablepb.ReadRowsRequest); ok {
		table := req.GetTableName()[strings.LastIndex(req.GetTableName(), "/")+1:]
		if keys := req.GetRows().GetRowKeys(); len(keys) > 0 {
			r.read(table, keys)
		}
		if len(req.GetRows().GetRowRanges()) > 0 {
			r.ranges(table)
		}
	}
	return r.ClientStream.SendMsg(m)
}

// Only a delete cycle checks the objects written during its consistency
// scan, and it deletes when each of them has a gc row by the time it is
// checked: then it reads only their gc rows. A condemn cycle and a dry run
// count them and read nothing more.
func TestDeleteGC_ChecksObjectsWrittenDuringTheScan(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	dead := f.blob("deleted", f.old)
	const n = 250
	var written []entities.Hash
	isWritten := make(map[string]bool)
	for i := range n {
		content := fmt.Sprintf("written during the scan %d", i)
		key := objects.HashBlobBytes([]byte(content))
		require.NoError(putRaw(f.s, key, fmt.Appendf(nil, "blob %d\x00%s", len(content), content)))
		written = append(written, key)
		isWritten[key.String()] = true
	}

	var mu sync.Mutex
	reads := make(map[string]int)
	var scanStarted func()
	bt := newInterceptedClient(t, pointReads(func(table string, keys [][]byte) {
		mu.Lock()
		defer mu.Unlock()
		for _, k := range keys {
			if isWritten[string(k)] {
				reads[table]++
			}
		}
	}, func(table string) {
		mu.Lock()
		started := scanStarted
		mu.Unlock()
		if table == "objects" && started != nil {
			started()
		}
	}))
	readsOf := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := maps.Clone(reads)
		clear(reads)
		return out
	}

	res, err := collector.Condemn(ctx, f.s.casdb.SpannerClient(), bt, f.s.storage.Bucket(f.bucket), f.s, &f.deleteOpts().CondemnOpts)
	require.NoError(err)
	require.Equal(int64(n), res.Report.Consistency.TooNew)
	require.Nil(res.Report.Delete.TooNew)
	require.Empty(readsOf())

	o := f.deleteOpts().DryRunOpts
	res, err = collector.DryRun(ctx, f.s.casdb.SpannerClient(), bt, f.s, &o)
	require.NoError(err)
	require.Equal(int64(n), res.Report.Consistency.TooNew)
	require.Nil(res.Report.Delete.TooNew)
	require.Empty(readsOf())

	// The gc rows land once the scan of the table abfsgc is done, as those of
	// uploads during the cycle do; the scan of the objects waits for them.
	f.age()
	var once sync.Once
	mu.Lock()
	scanStarted = func() {
		once.Do(func() {
			for _, k := range written {
				f.gcRow(k, "blob", nil, time.Now())
			}
		})
	}
	mu.Unlock()
	res, err = f.deleteWith(bt, nil)
	require.NoError(err)
	require.Equal(int64(n), res.Report.Consistency.TooNew)
	require.Equal(&collector.TooNewReport{Keys: n}, res.Report.Delete.TooNew)
	require.Empty(res.Report.Delete.Refused)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	require.Equal(map[string]int{gc.TableName: n}, readsOf())
	f.requireGone(dead)
}

// A server that crashed after the condemn, its row left without a stop,
// refuses nothing: the cycles before the hold has ended delete nothing, and
// the first one after it deletes.
func TestDeleteGC_HoldAfterServerCrash(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	key := f.blob("unreachable file", f.old)
	_, err := f.condemn(nil)
	require.NoError(err)
	f.serverRow("srv-0-crashed", 36*time.Hour, time.Now().Add(-2*time.Hour), time.Time{}, time.Time{})

	for range 2 {
		res := f.deletes(nil)
		require.Zero(res.Report.Delete.Step.Deleted)
		require.Equal(int64(1), res.Report.Delete.Plan.Held)
		require.Equal([][]byte{marker(1)}, f.markerCells(key))
	}
	ageList(t, f.s, 1, 87*time.Hour)
	res := f.deletes(nil)
	require.Zero(res.Report.Delete.Step.Deleted, "an hour of the hold is left")
	ageList(t, f.s, 1, 2*time.Hour)
	res = f.deletes(nil)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	f.requireGone(key)
}

// A key that a server reads during the hold is rescued: its marker goes and
// its touch keeps it live at the next mark, so the delete after the hold
// keeps it, and a later condemn marks it again with a hold of its own.
func TestDeleteGC_RescuedDuringHoldSurvives(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	rescued := f.blob("read during the hold", f.old)
	dead := f.blob("not read", f.old)
	_, err := f.condemn(nil)
	require.NoError(err)

	require.NoError(f.s.enableGCHooks(context.Background(), &NewServerOpts{GCTouchInterval: time.Hour}))
	t.Cleanup(f.s.stopGCHooks)
	f.s.forget(rescued)
	_, err = f.s.Headers(ctx, []entities.Hash{rescued})
	require.NoError(err)
	require.Empty(f.markerCells(rescued))
	f.age()

	res := f.deletes(nil)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	f.requireGone(dead)
	f.requirePresent(rescued)
	requireReachable(t, res, true, rescued)
	require.Empty(f.markerCells(rescued))
}

// A parent written after the list of its child, which nothing reaches, gets
// its own marker one cycle later and holds the child until its own hold has
// ended; then both go in one step, the parent first.
func TestDeleteGC_ParentAfterListHoldsChild(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	child := f.blob("child", f.old)
	_, err := f.condemn(nil)
	require.NoError(err)
	parent := f.tree(f.old, child)
	_, err = f.condemn(nil)
	require.NoError(err)
	require.Equal([][]byte{marker(1)}, f.markerCells(child))
	require.Equal([][]byte{marker(2)}, f.markerCells(parent))

	ageList(t, f.s, 1, 100*time.Hour)
	res := f.deletes(nil)
	plan := res.Report.Delete.Plan
	require.Equal(int64(1), plan.Candidates)
	require.Equal(int64(1), plan.Held)
	require.Equal(int64(1), plan.BlockedByNoncandidateParent)
	require.Equal([]string{parent.String() + ">" + child.String()}, plan.BlockedSamples)
	require.Zero(res.Report.Delete.Step.Deleted)
	f.requirePresent(parent, child)
	require.Equal([][]byte{marker(1)}, f.markerCells(child))

	ageList(t, f.s, 2, 100*time.Hour)
	res = f.deletes(nil)
	require.Equal(int64(2), res.Report.Delete.Step.Deleted)
	f.requireGone(parent, child)
}

// withoutGCRow stores a blob as a server without --gc does, with no gc row,
// and moves the time of its objects row back to at.
func (f *deleteFixture) withoutGCRow(content string, at time.Time) entities.Hash {
	f.t.Helper()
	key := objects.HashBlobBytes([]byte(content))
	require.NoError(f.t, putRaw(f.s, key, fmt.Appendf(nil, "blob %d\x00%s", len(content), content)))
	mut := bigtable.NewMutation()
	mut.DeleteCellsInFamily("meta")
	for _, item := range f.row("objects", key)["meta"] {
		mut.Set("meta", strings.TrimPrefix(item.Column, "meta:"), bigtable.Time(at), item.Value)
	}
	require.NoError(f.t, f.s.casdb.BTClient().Open("objects").Apply(context.Background(), key.String(), mut))
	return key
}

// GC turned off for longer than the hold and on again without removing its
// state: a key read while it was off kept a marker whose hold has ended. The
// first cycle finds the object a server without --gc wrote, refuses and
// deletes every list record; after the backfill the key is marked again and
// deleted only once that new marker has held.
func TestDeleteGC_OffAndOnAgainHoldsAnew(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	used := f.blob("used while GC was off", f.old)
	_, err := f.condemn(nil)
	require.NoError(err)
	require.Equal([][]byte{marker(1)}, f.markerCells(used))

	ageList(t, f.s, 1, 100*time.Hour)
	f.s.forget(used)
	require.NoError(readObject(f.s, used))
	require.Equal([][]byte{marker(1)}, f.markerCells(used), "a server without --gc does not rescue")
	added := f.withoutGCRow("added while GC was off", f.old)

	res, err := f.deleteWith(f.s.casdb.BTClient(), nil)
	var refused *collector.ErrCondemnRefused
	require.ErrorAs(err, &refused)
	require.Equal(int64(1), res.Report.Consistency.MissingGCRows)
	require.True(res.Report.Condemn.RecordsCleared)
	require.NotNil(res.Report.Delete)
	require.Nil(res.Report.Delete.Plan, "the plan rests on the cleared records")
	require.Nil(f.listRecord(1))
	f.requirePresent(used)
	require.Equal([][]byte{marker(1)}, f.markerCells(used))

	f.gcRow(added, "blob", nil, f.old)
	res = f.deletes(nil)
	require.False(res.Report.Condemn.RecordsCleared)
	require.Zero(res.Report.Delete.Step.Deleted)
	cycle := res.Report.Cycle
	require.Equal([][]byte{marker(byte(cycle))}, f.markerCells(used))

	ageList(t, f.s, cycle, 87*time.Hour)
	res = f.deletes(nil)
	require.Zero(res.Report.Delete.Step.Deleted, "an hour of the new hold is left")
	f.requirePresent(used)
	ageList(t, f.s, cycle, 2*time.Hour)
	res = f.deletes(nil)
	require.Equal(int64(2), res.Report.Delete.Step.Deleted)
	f.requireGone(used, added)
}
