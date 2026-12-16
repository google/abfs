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
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/spanner"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

// staleLease records in AbfsGcState a lease of another holder that expired ten
// minutes ago, as a collector that crashed leaves it, so that the fence of
// the next lease has passed.
func (f *deleteFixture) staleLease() {
	f.t.Helper()
	_, err := f.s.casdb.SpannerClient().Apply(context.Background(), []*spanner.Mutation{spanner.Update("AbfsGcState",
		[]string{"Name", "LeaseHolder", "LeaseExpiry"}, []any{collector.DefaultStateName, "crashed-collector", time.Now().Add(-10 * time.Minute)})})
	require.NoError(f.t, err)
}

// undo runs gc undo of the cycles first to last with a Bigtable client that
// records the keys of the objects rows it writes, in order.
func (f *deleteFixture) undo(first, last int64) (*collector.UndoReport, []string) {
	f.t.Helper()
	var mu sync.Mutex
	var rows []string
	bt := newInterceptedClient(f.t, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if m, ok := req.(*bigtablepb.MutateRowRequest); ok && strings.HasSuffix(m.GetTableName(), "/objects") {
			mu.Lock()
			rows = append(rows, string(m.GetRowKey()))
			mu.Unlock()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}))
	o := collector.DefaultUndoOpts()
	o.Cycle, o.Through = first, last
	f.staleLease()
	rep, err := collector.Undo(context.Background(), f.s.casdb.SpannerClient(), bt, f.s.storage.Bucket(f.bucket), &o)
	require.NoError(f.t, err)
	return rep, rows
}

// The undo lists the delete records under the lease, so that no collector
// prunes them in between: while another holder's lease is valid, it fails on
// the lease.
func TestUndoGC_ListsUnderTheLease(t *testing.T) {
	require := require.New(t)
	f := newDeleteFixture(t)
	w := f.s.storage.Bucket(f.bucket).Object("abfsgc/deleted/" + collector.DefaultStateName + "/1/0-0-0").NewWriter(context.Background())
	require.NoError(w.Close())
	other, err := collector.AcquireLease(context.Background(), f.s.casdb.SpannerClient(), collector.DefaultStateName, "running-collector", collector.PhaseUndo, time.Hour, 0)
	require.NoError(err)
	t.Cleanup(other.Release)
	o := collector.DefaultUndoOpts()
	o.Cycle = 1
	_, err = collector.Undo(context.Background(), f.s.casdb.SpannerClient(), f.s.casdb.BTClient(), f.s.storage.Bucket(f.bucket), &o)
	var held *collector.ErrLeaseHeld
	require.ErrorAs(err, &held)
}

// An undo of cycles without delete records fails before it takes the lease,
// so the state keeps its cycle.
func TestUndoGC_RefusedUndoKeepsTheState(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	sp := f.s.casdb.SpannerClient()
	lease, err := collector.AcquireLease(ctx, sp, collector.DefaultStateName, "collector", collector.PhaseUndo, time.Hour, 0)
	require.NoError(err)
	lease.Release()
	state := func() []any {
		row, err := sp.Single().ReadRow(ctx, "AbfsGcState", spanner.Key{collector.DefaultStateName}, []string{"Cycle", "LeaseHolder", "CycleStartTime", "UpdateTime"})
		require.NoError(err)
		var cycle spanner.NullInt64
		var holder spanner.NullString
		var start, update spanner.NullTime
		require.NoError(row.Columns(&cycle, &holder, &start, &update))
		return []any{cycle, holder, start, update}
	}
	before := state()
	o := collector.DefaultUndoOpts()
	o.Cycle = 1
	_, err = collector.Undo(ctx, sp, f.s.casdb.BTClient(), f.s.storage.Bucket(f.bucket), &o)
	require.ErrorContains(err, "found no delete records")
	require.Equal(before, state())
}

// Objects that delete cycles removed come back from their delete records
// alone: children before parents across the cycles of the range, each with
// the chunks that the chunk step keeps for the undo window. Each is readable
// through the server, carries no condemn marker and is recent for the next
// cycle, whose scan reads the restored gc rows and which condemns none of
// them. A map row that expired comes back with a new time and survives the
// next cycle. The undo lease does not stop the next cycle from deleting.
func TestUndoGC_RestoresDeletedRows(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	// The depots of the server, so that a large blob has a chunk row and a
	// bucket chunk.
	require.NoError(f.s.setMasterDepot(ctx, f.bucket, false))
	t.Cleanup(func() { _ = f.s.storage.Close() })
	old := f.old
	large := strings.Repeat("large file ", 100000)
	blob := f.blob(large, old)
	small := f.blob("small file", old)
	tree := f.tree(old, blob, small)
	commit := f.commit(tree, "dropped", old)
	env := f.object(&binding.EnvVars{Vars: map[string]string{"PATH": "/bin"}}, old)
	req := f.object(&binding.EvalRequest{Version: binding.CurrentEvalRequestVersion, Command: "expired", EnvVars: env}, old)
	resp := f.object(&binding.EvalResponse{Version: binding.CurrentEvalResponseVersion, EvalRequest: req}, old)
	f.ref("platform/a", "refs/heads/exp", resp, old)
	f.mapRow(req, resp, old)
	mapRow := func() bigtable.Row {
		row, err := f.s.casdb.BTClient().Open("maps").ReadRow(ctx, req.String()+"#"+resp.String())
		require.NoError(err)
		return row
	}
	var chunks []struct{ Depot, ID string }
	for _, item := range f.row("objects", blob)["data"] {
		if item.Column == "data:content" {
			require.NoError(json.Unmarshal(item.Value, &chunks))
		}
	}
	require.Len(chunks, 2)
	require.Equal([]string{"bigtable", "bucket"}, []string{chunks[0].Depot, chunks[1].Depot})
	// The blob is recent in the first mark, so that cycle 2 deletes its
	// parents and cycle 3 the blob.
	f.touch(blob, time.Now())
	_, err := f.condemn(nil)
	require.NoError(err)
	mut := bigtable.NewMutation()
	mut.DeleteCellsInFamily(gc.TouchFamily)
	require.NoError(f.s.casdb.BTClient().Open(gc.TableName).Apply(ctx, blob.String(), mut))
	f.age()
	res := f.deletes(nil)
	require.Equal(int64(3), res.Report.Delete.Step.Deleted)
	require.Equal(int64(1), res.Report.Delete.Step.MapRowsDeleted)
	f.age()
	res = f.deletes(nil)
	require.Equal(int64(1), res.Report.Delete.Step.Deleted)
	f.requireGone(commit, tree, small, blob)
	require.Empty(mapRow())
	// The chunk steps of these cycles keep the chunks for the undo window.
	chunkRow, err := f.s.casdb.BTClient().Open("chunks").ReadRow(ctx, chunks[0].ID)
	require.NoError(err)
	require.NotEmpty(chunkRow)
	_, err = f.s.storage.Bucket(f.bucket).Object(chunks[1].ID).Attrs(ctx)
	require.NoError(err)

	rep, rows := f.undo(2, 3)
	require.Equal(int64(4), rep.Restored)
	require.Equal(int64(1), rep.MapRowsRestored)
	require.Zero(rep.NotRestored())
	require.Equal([]string{blob.String(), small.String(), tree.String(), commit.String()}, rows)
	require.NotEmpty(mapRow())
	f.requirePresent(commit, tree, small, blob, req, resp)
	got, err := f.s.GetObject(ctx, blob)
	require.NoError(err)
	content, err := io.ReadAll(got)
	require.NoError(err)
	require.Equal("blob 1100000\x00"+large, string(content))
	for _, k := range []entities.Hash{commit, tree, small, blob} {
		require.Empty(f.markerCells(k), k)
	}

	// The next cycle deletes, finds the restored objects recent and keeps
	// the map row, which it would expire with its old time.
	f.age()
	res = f.deletes(nil)
	require.Zero(res.Report.Delete.Step.Deleted)
	require.Zero(res.Report.Delete.Step.MapRowsDeleted)
	require.Zero(res.Report.Condemn.Condemned)
	require.NotEmpty(mapRow())
	f.requirePresent(commit, tree, small, blob, req, resp)
}
