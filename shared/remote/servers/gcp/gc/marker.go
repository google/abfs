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

package gc

import (
	"encoding/binary"

	"cloud.google.com/go/bigtable"
)

// MarkerValue returns the condemn marker of cycle.
func MarkerValue(cycle int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(cycle))
}

// MarkerCycle returns the cycle of a condemn marker, or -1 for an invalid one.
func MarkerCycle(marker []byte) int64 {
	if len(marker) != 8 {
		return -1
	}
	return int64(binary.BigEndian.Uint64(marker))
}

// MarkerPredicate matches an objects row whose newest condemn marker is marker.
func MarkerPredicate(marker []byte) bigtable.Filter {
	end := append(append([]byte{}, marker...), 0)
	return bigtable.ChainFilters(
		bigtable.FamilyFilter(ObjectsFamily),
		bigtable.ColumnFilter(CondemnedColumn),
		bigtable.LatestNFilter(1),
		bigtable.ValueRangeFilter(append([]byte{}, marker...), end),
	)
}
