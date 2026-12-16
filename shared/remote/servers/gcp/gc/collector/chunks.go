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

const (
	DefaultChunkRate = 500
)

// ChunkStepReport reports the chunk step of a delete cycle.
type ChunkStepReport struct {
	Skipped           []string `json:"skipped,omitempty"`
	RecordsSkipped    int64    `json:"records_skipped"`
	ListFailed        bool     `json:"list_failed,omitempty"`
	Records           int64    `json:"records"`
	RecordsDone       int64    `json:"records_done"`
	RecordsWaiting    int64    `json:"records_waiting"`
	RecordsGCRowsDone int64    `json:"records_gc_rows_done"`
	RecordErrors      int64    `json:"record_errors,omitempty"`
	RecordsNotReached int64    `json:"records_not_reached,omitempty"`
	// Unflagged counts records past the undo window and a day still without
	// the flag, other than those the budget stopped before any key of them
	// failed and those that wait only for a younger record; they are never
	// pruned.
	Unflagged              int64   `json:"unflagged"`
	OldestUnflaggedSeconds float64 `json:"oldest_unflagged_seconds,omitempty"`
	Keys                   int64   `json:"keys"`
	KeysHeld               int64   `json:"keys_held"`
	RecordsHeld            int64   `json:"records_held"`
	KeptRowPresent         int64   `json:"kept_row_present"`
	RePutAfterDelete       int64   `json:"reput_after_delete"`
	RowAbsent              int64   `json:"row_absent"`
	ChunkRowsDeleted       int64   `json:"chunk_rows_deleted"`
	BucketObjectsDeleted   int64   `json:"bucket_objects_deleted"`
	ChunksGone             int64   `json:"chunks_gone"`
	RestoredAfterRecord    int64   `json:"restored_after_record"`
	DeleteRefused          int64   `json:"delete_refused"`
	UnknownDepot           int64   `json:"unknown_depot,omitempty"`
	GCRowsDeleted          int64   `json:"gc_rows_deleted"`
	GCRowsKept             int64   `json:"gc_rows_kept"`
	Errors                 int64   `json:"errors"`
	ErrorSample            string  `json:"error_sample,omitempty"`
	Seconds                float64 `json:"seconds"`
}
