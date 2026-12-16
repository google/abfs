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
	"fmt"
	"log"
	"time"
)

// Report is the result of a dry run.
type Report struct {
	Cycle           int64                   `json:"cycle"`
	Phase           string                  `json:"phase"`
	Holder          string                  `json:"holder"`
	StartTime       time.Time               `json:"start_time"`
	SnapshotTime    time.Time               `json:"snapshot_time"`
	Settings        Settings                `json:"settings"`
	Refs            map[RefClass]*RefCounts `json:"refs"`
	RefsToTombstone int64                   `json:"refs_to_tombstone"`
	LiveMounts      MountCounts             `json:"live_mounts"`
	Workspaces      MountCounts             `json:"workspaces"`
	Snapshots       MountCounts             `json:"snapshots"`
	Replicas        ReplicaReport           `json:"replicas"`
	AppProfile      *ProfileReport          `json:"app_profile,omitempty"`
	// Roots counts the roots per class; a root without a gc row is dangling.
	Roots        map[string]*RootCounts  `json:"roots"`
	Objects      ObjectCounts            `json:"objects"`
	Types        map[string]*TypeReport  `json:"types"`
	Edges        EdgeCounts              `json:"edges"`
	Maps         map[MapClass]*MapCounts `json:"maps"`
	Consistency  ConsistencyReport       `json:"consistency"`
	Condemn      *CondemnReport          `json:"condemn,omitempty"`
	PreviousList *PreviousListReport     `json:"previous_list,omitempty"`
	// Delete reports the delete step, and in the other modes what one would
	// delete.
	Delete  *DeleteReport `json:"delete,omitempty"`
	Explain []KeyReport   `json:"explain,omitempty"`
	Memory  MemoryReport  `json:"memory"`
	Seconds Timings       `json:"seconds"`
}

// Settings records the options of the run.
type Settings struct {
	GraceHours             float64 `json:"grace_hours"`
	MountIdleHours         float64 `json:"mount_idle_hours"`
	RetentionHours         float64 `json:"retention_hours"`
	SnapshotRetentionHours float64 `json:"snapshot_retention_hours"`
	// CacheTTLHours is the largest cache TTL of the servers that may have
	// run within the grace.
	CacheTTLHours    float64 `json:"cache_ttl_hours"`
	LongestPushHours float64 `json:"longest_push_hours"`
	Shards           int     `json:"shards"`
}

// RootCounts counts the roots of one class.
type RootCounts struct {
	Roots    int64 `json:"roots"`
	Dangling int64 `json:"dangling"`
}

// ObjectCounts counts the objects of the table abfsgc.
type ObjectCounts struct {
	Rows        int64 `json:"rows"`
	Reachable   int64 `json:"reachable"`
	Unreachable int64 `json:"unreachable"`
	Recent      int64 `json:"recent"`
	// TouchOnly counts rows with a touch and no edges.
	TouchOnly int64 `json:"touch_only"`
	// OutdatedRows counts rows of an older edge extractor, which a backfill
	// rewrites; NewerRows counts rows of a newer one.
	OutdatedRows int64 `json:"outdated_rows"`
	NewerRows    int64 `json:"newer_rows"`
	// ReachableBytes and UnreachableBytes are nil without the consistency pass.
	ReachableBytes   *int64 `json:"reachable_bytes,omitempty"`
	UnreachableBytes *int64 `json:"unreachable_bytes,omitempty"`
}

// TypeReport counts the objects and edges of one type.
type TypeReport struct {
	Objects           int64    `json:"objects"`
	Reachable         int64    `json:"reachable"`
	Unreachable       int64    `json:"unreachable"`
	Edges             int64    `json:"edges"`
	OutdatedRows      int64    `json:"outdated_rows"`
	UnreachableSample []string `json:"unreachable_sample,omitempty"`
}

// MemoryReport reports the memory of the run.
type MemoryReport struct {
	PeakHeapBytes uint64 `json:"peak_heap_bytes"`
	PeakSysBytes  uint64 `json:"peak_sys_bytes"`
	KeysBytes     int64  `json:"keys_bytes"`
	EdgesBytes    int64  `json:"edges_bytes"`
	MapRowsBytes  int64  `json:"map_rows_bytes"`
}

// Timings records the seconds each step took.
type Timings struct {
	Refs        float64 `json:"refs"`
	Mounts      float64 `json:"mounts"`
	Scan        float64 `json:"scan"`
	Mark        float64 `json:"mark"`
	Consistency float64 `json:"consistency"`
	Condemn     float64 `json:"condemn,omitempty"`
	Total       float64 `json:"total"`
}

// The outcomes of a cycle that ended without an error, in the order Outcome checks.
const (
	OutcomeOK              = "ok"
	OutcomeCondemnRefused  = "condemn_refused"
	OutcomeDeleteRefused   = "delete_refused"
	OutcomeDeleteStopped   = "delete_stopped"
	OutcomeChunksSkipped   = "chunks_skipped"
	OutcomeDeleteOutOfTime = "delete_out_of_time"
)

// Outcome returns the first outcome the cycle had, or OutcomeOK, as for a dry run.
func (r *Report) Outcome() string {
	switch {
	case r.Condemn != nil && len(r.Condemn.Refused) > 0:
		return OutcomeCondemnRefused
	case r.Delete == nil:
		return OutcomeOK
	case len(r.Delete.Refused) > 0:
		return OutcomeDeleteRefused
	case r.Delete.Step != nil && r.Delete.Step.Error != "":
		return OutcomeDeleteStopped
	case r.Delete.Chunks != nil && (r.Delete.Chunks.ListFailed || r.Delete.Chunks.RecordsSkipped > 0 || r.Delete.Chunks.Unflagged > 0):
		return OutcomeChunksSkipped
	case r.Delete.Budget != nil && r.Delete.Budget.OutOfTime:
		return OutcomeDeleteOutOfTime
	}
	return OutcomeOK
}

func logSummary(r *Report) {
	var mapsExpired int64
	for _, mc := range r.Maps {
		mapsExpired += mc.Expired
	}
	var danglingRoots int64
	for _, c := range r.Roots {
		danglingRoots += c.Dangling
	}
	missing := "not checked"
	if r.Consistency.Ran {
		missing = fmt.Sprint(r.Consistency.MissingGCRows)
	}
	log.Printf("GC %s cycle %d: %d objects, %d reachable, %d unreachable, %d dangling edges, %d dangling roots, %d refs and %d map rows to expire, missing gc rows %s, peak heap %d MiB, %.0f s",
		r.Phase, r.Cycle, r.Objects.Rows, r.Objects.Reachable, r.Objects.Unreachable, r.Edges.Dangling, danglingRoots,
		r.RefsToTombstone, mapsExpired, missing, r.Memory.PeakHeapBytes>>20, r.Seconds.Total)
}
