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

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// Nodes with many, few and no edges round-trip through the blocks of a
// segment, also when a node's edges do not fit the current block.
func TestSegment_Blocks(t *testing.T) {
	require := require.New(t)
	sizes := []int{0, 3, minEdgeBlock - 3, 0, 4, maxEdgeBlock + 5, 0, 1, minEdgeBlock, 2}
	var want [][]uint32
	seg := segment{lo: 7}
	next := uint32(0)
	for _, n := range sizes {
		ids := make([]uint32, n)
		for i := range ids {
			ids[i] = next
			next++
		}
		want = append(want, ids)
		seg.add(ids)
	}
	seg.finish()
	require.Equal(len(sizes), seg.nodes())
	for k := range want {
		got := seg.nodeEdges(uint32(k))
		require.Len(got, len(want[k]), k)
		if len(want[k]) > 0 {
			require.Equal(want[k], got, k)
		}
	}
	for _, b := range seg.blocks {
		require.LessOrEqual(len(b), cap(b))
	}
	g := &graph{segs: []segment{seg}}
	require.Equal(want[1], g.edges(8))
	require.Nil(g.edges(6))
	require.Nil(g.edges(7 + uint32(len(sizes))))
}

func TestPrefixBounds(t *testing.T) {
	bounds, err := splitRange("", "", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"", "55555555", "aaaaaaaa", ""}, bounds)
	require.Equal(t, []string{"", "5555", "aaaa", ""}, prefixBounds(bounds))
	require.Equal(t, []string{"", "0000", "0001", ""}, prefixBounds([]string{"", "00000000", "00000001", "00010000", ""}))
	require.Equal(t, []string{"", ""}, prefixBounds([]string{"", ""}))
}

// A map row whose result has no gc row still names its request: the scan
// keeps its key, and the delete step removes it before the request.
func TestMapScan_KeepsRawKeys(t *testing.T) {
	require := require.New(t)
	f := newStepFixture(t, 4)
	h := testHashes(2)
	req, noNode := h[0], h[1]
	f.object(req, "blob", nil)
	f.mapRow(req, noNode, f.now.Add(-1000*time.Hour))
	res := f.mark(nil)
	require.Equal(int64(1), res.plan.report.MapRows)

	d := f.deleter(farLease(), nil)
	_, err := d.deleteStep(context.Background(), farLease(), res)
	require.NoError(err)
	require.Equal(int64(1), d.rep.Step.MapRowsDeleted)
	require.Equal(int64(1), d.rep.Step.Deleted)
	require.False(f.rowExists(gc.MapsTableName, req.String()+"#"+noNode.String()))
}
