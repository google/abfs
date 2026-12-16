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
	"time"
)

// PreviousListReport reports how this mark found the keys of the last list.
type PreviousListReport struct {
	Location     string    `json:"location"`
	Cycle        int64     `json:"cycle"`
	SnapshotTime time.Time `json:"snapshot_time"`
	// Complete tells that the cycle that wrote the list wrote all its markers.
	Complete bool                         `json:"complete"`
	Error    string                       `json:"error,omitempty"`
	Keys     int64                        `json:"keys"`
	Types    map[string]*PreviousListType `json:"types,omitempty"`
}

// PreviousListType counts the keys of one type of the previous list.
type PreviousListType struct {
	Keys             int64 `json:"keys"`
	StillUnreachable int64 `json:"still_unreachable"`
	Gone             int64 `json:"gone,omitempty"`
	// Live counts live keys by the class of their first root.
	Live    map[string]int64    `json:"live,omitempty"`
	Samples map[string][]string `json:"samples,omitempty"`
	// Rescued counts live keys whose marker a server cleared on a read.
	Rescued int64 `json:"rescued"`
}
