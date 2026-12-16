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

// CondemnReport reports the condemn step of a cycle.
type CondemnReport struct {
	ExpectedReplicas int              `json:"expected_replicas,omitempty"`
	MinReplicas      int              `json:"min_replicas,omitempty"`
	MaxReplicas      int              `json:"max_replicas,omitempty"`
	Refused          []string         `json:"refused,omitempty"`
	Cleared          int64            `json:"cleared"`
	LiveList         string           `json:"live_list,omitempty"`
	List             string           `json:"list,omitempty"`
	Condemned        int64            `json:"condemned"`
	CondemnedBytes   int64            `json:"condemned_bytes"`
	Types            map[string]int64 `json:"types,omitempty"`
	Kept             int64            `json:"kept"`
	CacheTTLHours    float64          `json:"cache_ttl_hours"`
	NotCompleted     []string         `json:"not_completed,omitempty"`
	ListsRemoved     int64            `json:"lists_removed"`
	RecordsRemoved   int64            `json:"records_removed"`
	RecordsCleared   bool             `json:"records_cleared,omitempty"`
}
