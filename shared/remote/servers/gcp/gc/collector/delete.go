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
	"sync/atomic"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"
)

// DeleteStepReport reports the delete step of a cycle.
type DeleteStepReport struct {
	Records        string           `json:"records"`
	RecordsWritten int64            `json:"records_written"`
	RecordBytes    int64            `json:"record_bytes"`
	Deleted        int64            `json:"deleted"`
	DeletedBytes   int64            `json:"deleted_bytes"`
	Types          map[string]int64 `json:"types,omitempty"`
	// NotMatched counts keys whose marker changed since the scan, as after a
	// rescue; Unplaced counts keys on a cycle of edges.
	NotMatched       int64    `json:"not_matched"`
	NotMatchedSample []string `json:"not_matched_sample,omitempty"`
	Gone             int64    `json:"gone"`
	Blocked          int64    `json:"blocked"`
	TypeNotAllowed   int64    `json:"type_not_allowed,omitempty"`
	Unplaced         int64    `json:"unplaced,omitempty"`
	NotSent          int64    `json:"not_sent,omitempty"`
	// Unknown counts keys whose delete or read failed, read again at the end
	// of the step.
	Unknown        int64 `json:"unknown"`
	UnknownDeleted int64 `json:"unknown_deleted"`
	UnknownPresent int64 `json:"unknown_present"`
	GCRowsDeleted  int64 `json:"gc_rows_deleted"`
	GCRowsKept     int64 `json:"gc_rows_kept"`
	GCRowErrors    int64 `json:"gc_row_errors"`
	MapRowsDeleted int64 `json:"map_rows_deleted"`
	MapRowsKept    int64 `json:"map_rows_kept"`
	MapRowErrors   int64 `json:"map_row_errors"`
	// MapRowsNotSent counts the map rows of batches the step did not start.
	MapRowsNotSent int64 `json:"map_rows_not_sent,omitempty"`
	// Levels times the first levels, level 0 being the map rows.
	Levels  []LevelReport `json:"levels,omitempty"`
	Error   string        `json:"error,omitempty"`
	Seconds float64       `json:"seconds"`
}

// BudgetReport reports the time the chunk and delete steps had before the
// deadline of the run.
type BudgetReport struct {
	Deadline       time.Time `json:"deadline"`
	ReserveSeconds float64   `json:"reserve_seconds"`
	Seconds        float64   `json:"seconds"`
	// OutOfTime reports that the steps stopped when the budget ran out; the
	// next cycle continues them.
	OutOfTime bool `json:"out_of_time"`
}

// LevelReport times one level of the delete step.
type LevelReport struct {
	Level        int       `json:"level"`
	Keys         int64     `json:"keys"`
	Seconds      float64   `json:"seconds"`
	RangeSeconds []float64 `json:"range_seconds"`
}

type deleter struct {
	opts   *DeleteOpts
	sp     *spanner.Client
	bt     *bigtable.Client
	bucket *storage.BucketHandle
	checks InstanceChecks
	budget writeBudget
	rep    *DeleteReport
	// end is when the chunk and delete steps must stop; zero means never.
	end    time.Time
	timeUp atomic.Bool
}
