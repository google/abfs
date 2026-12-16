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
	"testing"

	"github.com/stretchr/testify/require"
)

// testGraph builds a graph from edges between nodes 0..n-1 of the given
// types, in two segments.
func testGraph(types []string, edges map[uint32][]uint32) *graph {
	g := &graph{types: make([]uint8, len(types))}
	for i, typ := range types {
		g.types[i] = typeIndex[typ]
	}
	half := uint32(len(types) / 2)
	for _, r := range [][2]uint32{{0, half}, {half, uint32(len(types))}} {
		seg := segment{lo: r[0]}
		for id := r[0]; id < r[1]; id++ {
			seg.add(edges[id])
		}
		seg.finish()
		g.segs = append(g.segs, seg)
	}
	return g
}

func TestMarker_MapsAndDanglingTargets(t *testing.T) {
	require := require.New(t)
	// 0 ref root tree -> 1 blob; 2 dead tree -> 3 blob; 4, 5 deep tree
	// requests of 0 and 2; 6, 7 their deep trees; 8 eval request -> 9 env;
	// 10 eval response; 11 lfs request; 12 lfs result -> 13 blob.
	g := testGraph([]string{
		"tree", "blob", "tree", "blob",
		"deeptree-request", "deeptree-request", "deeptree", "deeptree",
		"eval-request", "env-vars", "eval-response",
		"lfs-request", "lfs-result", "blob",
	}, map[uint32][]uint32{
		0: {1}, 2: {3}, 4: {0}, 5: {2}, 8: {9}, 10: {8}, 12: {11, 13},
	})
	m := newMarker(g, 14)
	m.add(0)
	m.walk()
	rows := []mapRow{
		{from: 4, to: 6},
		{from: 5, to: 7},
		{from: 8, to: 10, time: 100},
		{from: 11, to: 12},
		{from: noNode, to: noNode},
	}
	counts := m.markMaps(g, [][]mapRow{rows[:2], rows[2:]}, 50)
	require.Equal(&MapCounts{Rows: 2, Live: 1, Expired: 1}, counts[MapPusher])
	require.Equal(&MapCounts{Rows: 1, Live: 1}, counts[MapEval])
	require.Equal(&MapCounts{Rows: 1, Live: 1}, counts[MapLFS])
	require.Equal(&MapCounts{Rows: 1, Live: 1, MissingTo: 1}, counts[MapNoRequest])
	var live []uint32
	for id := range uint32(14) {
		if m.live.has(id) {
			live = append(live, id)
		}
	}
	require.Equal([]uint32{0, 1, 4, 6, 8, 9, 10, 11, 12, 13}, live)

	// The eval row past the map retention keeps nothing.
	m = newMarker(g, 14)
	counts = m.markMaps(g, [][]mapRow{rows[2:3]}, 200)
	require.Equal(&MapCounts{Rows: 1, Expired: 1}, counts[MapEval])
	require.Zero(m.live.count())
}
