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
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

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
