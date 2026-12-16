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
	"time"

	"cloud.google.com/go/bigtable"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

const keyReadBatch = 1000

// keyState is what the gc row and the objects row of a key hold.
type keyState struct {
	gcRow     bool
	written   time.Time
	touched   time.Time
	objectRow bool
	marker    []byte
}

func readKeyStates(ctx context.Context, bt *bigtable.Client, keys []Hash) ([]keyState, error) {
	states := make([]keyState, len(keys))
	gcFilter := bigtable.ChainFilters(bigtable.LatestNFilter(1), bigtable.InterleaveFilters(
		bigtable.ChainFilters(bigtable.FamilyFilter(gc.EdgesFamily), bigtable.ColumnFilter(gc.LinksColumn), bigtable.StripValueFilter()),
		bigtable.ChainFilters(bigtable.FamilyFilter(gc.TouchFamily), bigtable.StripValueFilter()),
	))
	objectsFilter := bigtable.InterleaveFilters(
		bigtable.ChainFilters(bigtable.FamilyFilter(gc.ObjectsMetaFamily), bigtable.LatestNFilter(1), bigtable.StripValueFilter()),
		bigtable.ChainFilters(bigtable.FamilyFilter(gc.ObjectsFamily), bigtable.ColumnFilter(gc.CondemnedColumn), bigtable.LatestNFilter(1)),
	)
	gcTable, objects := bt.Open(gc.TableName), bt.Open(gc.ObjectsTable)
	for lo := 0; lo < len(keys); lo += keyReadBatch {
		batch := keys[lo:min(lo+keyReadBatch, len(keys))]
		index := make(map[string]int, len(batch))
		rows := make(bigtable.RowList, len(batch))
		for i, k := range batch {
			rows[i] = k.String()
			index[rows[i]] = lo + i
		}
		err := gcTable.ReadRows(ctx, rows, func(row bigtable.Row) bool {
			st := &states[index[row.Key()]]
			for _, item := range row[gc.EdgesFamily] {
				st.gcRow = true
				st.written = item.Timestamp.Time()
			}
			st.touched = latest(row[gc.TouchFamily])
			return true
		}, bigtable.RowFilter(gcFilter))
		if err != nil {
			return nil, fmt.Errorf("failed to read rows of the table abfsgc: %w", err)
		}
		err = objects.ReadRows(ctx, rows, func(row bigtable.Row) bool {
			st := &states[index[row.Key()]]
			st.objectRow = len(row[gc.ObjectsMetaFamily]) > 0
			for _, item := range row[gc.ObjectsFamily] {
				st.marker = append([]byte{}, item.Value...)
			}
			return true
		}, bigtable.RowFilter(objectsFilter))
		if err != nil {
			return nil, fmt.Errorf("failed to read rows of the table objects: %w", err)
		}
	}
	return states, nil
}

// KeyReport explains the state of one key.
type KeyReport struct {
	Key       string `json:"key"`
	GCRow     bool   `json:"gc_row"`
	Type      string `json:"type,omitempty"`
	Reachable bool   `json:"reachable"`
	FirstRoot *Root  `json:"first_root,omitempty"`
	// WriteTime and TouchTime are read after the mark.
	WriteTime *time.Time `json:"write_time,omitempty"`
	TouchTime *time.Time `json:"touch_time,omitempty"`
	// Condemned is the cycle of the condemn marker.
	ObjectRow bool   `json:"object_row"`
	Condemned *int64 `json:"condemned,omitempty"`
}

func optTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (r *Result) explainKeys(ctx context.Context, bt *bigtable.Client, keys []Hash) ([]KeyReport, error) {
	states, err := readKeyStates(ctx, bt, keys)
	if err != nil {
		return nil, err
	}
	reports := make([]KeyReport, len(keys))
	for i, k := range keys {
		st := &states[i]
		kr := KeyReport{Key: k.String(), WriteTime: optTime(st.written), TouchTime: optTime(st.touched), ObjectRow: st.objectRow}
		if id := r.graph.find(k); id != noNode {
			kr.GCRow = true
			kr.Type = typeNames[r.graph.types[id]]
			kr.Reachable = r.live.has(id)
			kr.FirstRoot = r.firstRoot(id)
		}
		if st.marker != nil {
			c := gc.MarkerCycle(st.marker)
			kr.Condemned = &c
		}
		reports[i] = kr
	}
	return reports, nil
}
