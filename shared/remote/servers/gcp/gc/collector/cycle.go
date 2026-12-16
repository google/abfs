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

// Result holds the report and the mark of a dry run.
type Result struct {
	Report *Report
	graph  *graph
	live   bitmap
	first  map[uint32]rootRef
	roots  *rootTable
	// unreachable lists, in key order, the unreachable nodes that the
	// consistency scan found an objects row for.
	unreachable []sizedNode
	marked      []sizedNode
	markers     [][]byte
	tooNew      *TooNewReport
	tooNewErr   error
	seen        bitmap
	servers     *serverEvidence
	holds       *listHolds
	bounds      []string
	maps        *mapScan
	plan        *deletePlan
	expiredRefs []expiredRef
}
