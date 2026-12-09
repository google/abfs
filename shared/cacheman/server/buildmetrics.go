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

package server

import (
	"math"
	"slices"
)

// Label values reported by name: the run types of ninjago/ninjalog and the
// binding.CacheReason* values. boundedLabel reports any other value as "other".
var (
	buildRunTypes = []string{
		"local",
		"local-no-tap",
		"fallback-busy",
		"fallback-error",
		"remote",
		"cached",
		"delayed-cached",
	}
	buildMissReasons        = []string{"no_result", "skipped", "mismatch", "apply_failed"}
	buildNotLookedUpReasons = []string{"cache_off", "phony_output"}
	buildRejectReasons      = []string{"skipped", "mismatch", "apply_failed"}
)

func boundedLabel(v string, known []string) string {
	if slices.Contains(known, v) {
		return v
	}
	return "other"
}

func validSeconds(v float64) bool {
	return v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v)
}
