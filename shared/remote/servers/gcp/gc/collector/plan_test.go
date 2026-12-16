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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// The plan puts each candidate below its deepest candidate parent, blocks a
// candidate with an unreachable parent that has an objects row and is not
// a candidate, such as one without an eligible marker, keeps a candidate on
// a cycle of edges, and fails every key below one the cycle may not delete.
// A parent without an objects row blocks nothing: nothing can read it.
func TestPlanDeletes(t *testing.T) {
	require := require.New(t)
	f := newStepFixture(t, 4)
	h := testHashes(13)
	blob, tree, commit, deep := h[0], h[1], h[2], h[3]
	f.object(blob, "blob", nil)
	f.object(tree, "tree", []Hash{blob})
	f.object(commit, "commit", []Hash{tree, blob})
	// deep links blob too, and is itself below commit only through tree.
	f.object(deep, "tree", []Hash{blob})
	f.object(h[4], "tree", []Hash{deep})
	f.object(h[5], "commit", []Hash{h[4]})
	// A parent outside the list with an objects row blocks its child, which
	// counts once for two such parents.
	outside, outside2, child := h[6], h[12], h[7]
	f.object(child, "blob", nil)
	f.objectWith(outside, "tree", []Hash{child}, nil, true)
	f.objectWith(outside2, "tree", []Hash{child}, nil, true)
	// A parent in the list without an objects row is no candidate and blocks
	// nothing.
	ghost, ghostChild := h[8], h[9]
	f.objectWith(ghost, "tree", []Hash{ghostChild}, nil, false)
	f.object(ghostChild, "blob", nil)
	// Two keys that link each other.
	f.object(h[10], "tree", []Hash{h[11]})
	f.object(h[11], "tree", []Hash{h[10]})

	res := f.mark(nil)
	p := res.plan
	level := func(k Hash) int {
		i := p.index(res.graph.find(k))
		for l, ids := range p.levels {
			if slices.Contains(ids, int32(i)) {
				return l
			}
		}
		return -1
	}
	require.Equal(-1, p.index(res.graph.find(ghost)))
	require.Equal(-1, p.index(res.graph.find(outside)))
	require.Equal(1, level(commit))
	require.Equal(2, level(tree))
	require.Equal(1, level(h[5]))
	require.Equal(2, level(h[4]))
	require.Equal(3, level(deep))
	require.Equal(4, level(blob))
	require.Equal(1, level(ghostChild))
	outcome := func(k Hash) keyOutcome { return p.outcome[p.index(res.graph.find(k))] }
	require.Equal(outcomeBlocked, outcome(child))
	require.Equal(outcomePending, outcome(ghostChild))
	require.Equal(outcomeUnplaced, outcome(h[10]))
	require.Equal(outcomeUnplaced, outcome(h[11]))
	rep := p.report
	require.Equal(int64(10), rep.Candidates)
	require.Zero(rep.Unrecorded)
	require.Equal([]ListHoldReport{{Cycle: stepListCycle, CompleteTime: f.now.Add(-200 * time.Hour), HoldHours: 88, EligibleTime: f.now.Add(-112 * time.Hour), Eligible: true, Unreachable: 10}}, rep.Lists)
	require.Equal(int64(1), rep.BlockedByNoncandidateParent)
	require.ElementsMatch([]string{outside.String() + ">" + child.String(), outside2.String() + ">" + child.String()}, rep.BlockedSamples)
	require.Equal(int64(2), rep.Unplaced)
	require.Equal(int64(7), rep.WouldDelete)
	require.Equal(int64(7*7), rep.WouldDeleteBytes)
	require.Equal(4, rep.Levels)
	require.Equal(&PlanTypeCount{Candidates: 3, WouldDelete: 2, WouldDeleteBytes: 14}, rep.Types["blob"])

	// With only blobs allowed, every blob below a tree or commit stays.
	p = f.mark(func(t string) bool { return t == "blob" }).plan
	require.Equal(int64(1), p.report.WouldDelete)
	require.Equal(int64(5), p.report.TypeNotAllowed)
	require.Equal(outcomeTypeNotAllowed, p.outcome[p.index(res.graph.find(commit))])
	require.Equal(outcomeBlocked, p.outcome[p.index(res.graph.find(blob))])
	require.Equal(outcomePending, p.outcome[p.index(res.graph.find(ghostChild))])
}

// A map row goes only when the cycle may delete the types of both its ends,
// where an end without an object has no type and allows it, and one that
// names a candidate and stays keeps that candidate. An eval row
// past the map retention whose ends are live goes only when the cycle may
// delete eval requests and responses. So does one whose request is live and
// whose response has no gc row.
func TestPlanDeletes_MapRowTypes(t *testing.T) {
	require := require.New(t)
	f := newStepFixture(t, 4)
	h := testHashes(10)
	old := f.now.Add(-1000 * time.Hour)
	// Both ends are candidates.
	req, resp := h[0], h[1]
	f.object(req, "eval-request", nil)
	f.object(resp, "eval-response", nil)
	f.mapRow(req, resp, old)
	// The request is outside the list, the response a candidate.
	outReq, outResp := h[2], h[3]
	f.objectWith(outReq, "eval-request", nil, nil, true)
	f.object(outResp, "eval-response", nil)
	f.mapRow(outReq, outResp, old)
	// Both ends live.
	liveReq, liveResp := h[4], h[5]
	f.object(liveReq, "eval-request", nil)
	f.object(liveResp, "eval-response", nil)
	f.mapRow(liveReq, liveResp, old)
	// The response has no object, so the row's end has no node.
	absReq, absResp := h[6], h[7]
	f.object(absReq, "eval-request", nil)
	f.mapRow(absReq, absResp, old)
	// The request is live and the response has no object.
	danglingReq, danglingResp := h[8], h[9]
	f.object(danglingReq, "eval-request", nil)
	f.mapRow(danglingReq, danglingResp, old)

	res := f.mark(nil)
	for _, k := range []Hash{liveReq, liveResp, danglingReq} {
		res.live.set(res.graph.find(k))
	}
	eligible, lists := f.eligible(res)
	plan := func(allows func(string) bool) *deletePlan {
		return planDeletes(res, eligible, lists, f.now.Add(-DefaultRetention).UnixMicro(), allows)
	}
	rows := func(p *deletePlan) []string {
		var keys []string
		for _, r := range p.mapRows {
			keys = append(keys, r.key)
		}
		return keys
	}
	row := func(from, to Hash) string { return from.String() + "#" + to.String() }

	p := plan(func(string) bool { return true })
	require.ElementsMatch([]string{row(req, resp), row(outReq, outResp), row(liveReq, liveResp), row(absReq, absResp), row(danglingReq, danglingResp)}, rows(p))
	require.Equal(int64(3), p.report.MapRows)
	require.Equal(int64(2), p.report.ExpiredEvalMapRows)
	require.Zero(p.report.MapRowsKeptForTypes)
	require.Equal(int64(4), p.report.WouldDelete)

	// An end without a node has no type and allows the row.
	p = plan(func(t string) bool { return t == "eval-request" })
	require.ElementsMatch([]string{row(absReq, absResp), row(danglingReq, danglingResp)}, rows(p))
	require.Equal(int64(2), p.report.MapRowsKeptForTypes)
	require.Equal(int64(1), p.report.ExpiredEvalMapRows)
	outcome := func(k Hash) keyOutcome { return p.outcome[p.index(res.graph.find(k))] }
	require.Equal(outcomeBlocked, outcome(req))
	require.Equal(outcomeTypeNotAllowed, outcome(resp))
	require.Equal(outcomeTypeNotAllowed, outcome(outResp))
	require.Equal(int64(1), p.report.WouldDelete)
}

// The candidates are the unreachable keys whose marker is of a complete
// list whose hold has ended, each with its own marker value: a cycle can
// delete keys of two lists, and holds the keys of a list that is complete
// but still held, of a list that is not complete and of a cycle without a
// record.
func TestPlanDeletes_ByMarker(t *testing.T) {
	require := require.New(t)
	f := newStepFixture(t, 2)
	h := testHashes(6)
	for i, cycle := range []int64{1, 2, 3, 4, 6} {
		f.objectWith(h[i], "blob", nil, gc.MarkerValue(cycle), true)
	}
	f.objectWith(h[5], "blob", nil, nil, true)
	res := f.mark(nil)
	o := DefaultDryRunOpts()
	hold := DefaultGrace + condemnHoldMargin
	holds := &listHolds{records: map[int64]*ListRecord{
		1: {Cycle: 1, CompleteTime: f.now.Add(-hold - time.Hour)},
		2: {Cycle: 2, CompleteTime: f.now.Add(-hold)},
		3: {Cycle: 3, CompleteTime: f.now.Add(-hold + time.Second)},
		4: {Cycle: 4},
	}}
	eligible, lists := holds.eligible(res.markers, res.unreachable, f.now, 0, &o)
	p := planDeletes(res, eligible, lists, f.now.Add(-DefaultRetention).UnixMicro(), func(string) bool { return true })
	require.Equal(int64(2), p.report.Candidates)
	require.Equal(int64(1), p.report.Held)
	require.Equal(int64(2), p.report.Unrecorded)
	for i, cycle := range []int64{1, 2} {
		j := p.index(res.graph.find(h[i]))
		require.GreaterOrEqual(j, 0)
		require.Equal(gc.MarkerValue(cycle), p.values[p.markers[j]-1])
	}
	for _, k := range h[2:] {
		require.Equal(-1, p.index(res.graph.find(k)))
	}
	require.Len(p.report.Lists, 3)
	require.Equal([]bool{true, true, false}, []bool{p.report.Lists[0].Eligible, p.report.Lists[1].Eligible, p.report.Lists[2].Eligible})

	// An unread record makes no marker eligible and none recorded.
	unread := &listHolds{err: errors.New("unavailable")}
	eligible, lists = unread.eligible(res.markers, res.unreachable, f.now, 0, &o)
	require.Empty(lists)
	p = planDeletes(res, eligible, lists, f.now.Add(-DefaultRetention).UnixMicro(), func(string) bool { return true })
	require.Zero(p.report.Candidates)
	require.True(unread.recorded(gc.MarkerValue(6)))
}
