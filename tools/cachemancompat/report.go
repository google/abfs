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

package main

import (
	"fmt"
	"io"
	"slices"
)

// Result is the outcome of one check.
type Result struct {
	Base, Head   string
	BaseVersions Versions
	HeadVersions Versions
	Gates        Gates
	// SelfRefused reports that HEAD's own client refuses HEAD's own cacheman.
	SelfRefused bool
	Scenarios   []ScenarioResult
	Fixes       map[Direction]string
}

// refusedWarning explains why a failed scenario in a direction the interface versions
// refuse is a warning rather than a failure, and why it still matters.
const refusedWarning = "declared incompatible by the version bump; enforced only by `abfs doctor` / " +
	"doctor.PreflightCheck, so running mount daemons and other unchecked paths will still break"

// Failed reports whether CI must fail: HEAD refuses itself, or a scenario failed in a
// direction the interface versions do not refuse. Failures in a refused direction are
// warnings.
func (r *Result) Failed() bool { return r.SelfRefused || len(r.failures(false)) > 0 }

// failures returns the failed scenarios of the directions the interface versions refuse
// (refused) or do not refuse (!refused).
func (r *Result) failures(refused bool) []ScenarioResult {
	var out []ScenarioResult
	for _, d := range r.Scenarios {
		if d.Err != "" && r.Gates[d.Direction] == refused {
			out = append(out, d)
		}
	}
	return out
}

// Print writes a human-readable report.
func (r *Result) Print(w io.Writer) {
	_, _ = fmt.Fprintf(w, "client <-> cacheman interface: %s (base) vs %s (head)\n", r.Base, r.Head)
	baseVersions := r.BaseVersions.list()
	for i, nv := range r.HeadVersions.list() {
		_, _ = fmt.Fprintf(w, "  %-32s %s -> %s\n", nv[0], baseVersions[i][1], nv[1])
	}
	for _, d := range []Direction{NewClientOldCacheman, OldClientNewCacheman} {
		state := "NOT refused by the version check"
		if r.Gates[d] {
			state = "refused by the version check (bumped)"
		}
		_, _ = fmt.Fprintf(w, "  %-26s %s\n", d, state)
	}
	if r.SelfRefused {
		_, _ = fmt.Fprintf(w, "  %-26s REFUSED: HEAD's client refuses HEAD's own cacheman\n", headSelf)
	}
	_, _ = fmt.Fprintf(w, "\nCross-version scenarios:\n")
	for _, d := range r.Scenarios {
		switch {
		case d.Err == "":
			_, _ = fmt.Fprintf(w, "  ok   [%s] %s\n", d.Direction, d.Scenario)
		case r.Gates[d.Direction]:
			_, _ = fmt.Fprintf(w, "  WARN [%s] %s\n       %s\n", d.Direction, d.Scenario, d.Err)
		default:
			_, _ = fmt.Fprintf(w, "  FAIL [%s] %s\n       %s\n", d.Direction, d.Scenario, d.Err)
		}
	}
	logged := map[Direction]bool{}
	for _, d := range r.Scenarios {
		if d.Log != "" && !logged[d.Direction] {
			logged[d.Direction] = true
			_, _ = fmt.Fprintf(w, "\nCacheman log of %s:%s\n", d.Direction, d.Log)
		}
	}
	warnings := r.failures(true)
	if len(warnings) > 0 {
		_, _ = fmt.Fprintf(w, "\nWarnings (%d), %s:\n", len(warnings), refusedWarning)
		for _, d := range warnings {
			_, _ = fmt.Fprintf(w, "  - [%s] %s\n", d.Direction, d.Scenario)
		}
	}
	for _, dir := range []Direction{NewClientOldCacheman, OldClientNewCacheman} {
		if !r.Gates[dir] || slices.ContainsFunc(warnings, func(d ScenarioResult) bool { return d.Direction == dir }) {
			continue
		}
		_, _ = fmt.Fprintf(w, "\nNote: %s is refused by the version check, but every scenario passes across versions (compatible despite the bump).\n", dir)
	}
	if !r.Failed() {
		_, _ = fmt.Fprintf(w, "\nPASS\n")
		return
	}
	_, _ = fmt.Fprintf(w, "\nFAIL: the client <-> cacheman interface is incompatible across these versions.\nHow to fix:\n")
	if r.SelfRefused {
		_, _ = fmt.Fprintf(w, "  * %s: %s\n", headSelf, SelfRemediation(r.HeadVersions))
	}
	for _, d := range []Direction{NewClientOldCacheman, OldClientNewCacheman} {
		if fix, ok := r.Fixes[d]; ok {
			_, _ = fmt.Fprintf(w, "  * %s: %s\n", d, fix)
		}
	}
}
