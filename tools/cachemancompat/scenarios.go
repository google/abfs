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
	"context"
	"fmt"
	"path/filepath"
)

// The verdict comes from real cacheman processes, because the client <-> cacheman contract
// lives in imperative code (paths, status codes, client shims for older responses) and some
// incompatibilities are purely behavioral: v0.1.25 clients stopped waiting for object
// uploads before exchanging workspace refs and rely on cacheman tolerating the resulting
// link-validation errors, which v0.1.24 cacheman reports to the caller.
//
// For each direction, the client side's runner and CLI commands first run against a
// cacheman built from the same tree; a failure there means the harness or that tree is
// broken, not that the versions are incompatible. Then the same runner and CLI commands run
// against a cacheman built from the other tree. This happens in every direction, including
// those the interface versions refuse: the bump is only enforced by `abfs doctor` and
// doctor.PreflightCheck, so running mount daemons and other unchecked paths still talk to
// the other version (Result decides what a failure there means).

// ScenarioResult is the outcome of one scenario against the other side's cacheman.
type ScenarioResult struct {
	Direction Direction
	Scenario  string
	Err       string `json:",omitempty"`
	// Log is the end of that cacheman's logs, set on failed scenarios.
	Log string `json:",omitempty"`
}

// Binaries are the programs built from both trees.
type Binaries struct {
	HeadABFS, BaseABFS     string
	HeadRunner, BaseRunner string
}

// RunScenarios runs the scenarios of both directions.
func RunScenarios(ctx context.Context, bins Binaries, workDir string) ([]ScenarioResult, error) {
	type side struct{ label, abfs, runner string }
	head := side{"head", bins.HeadABFS, bins.HeadRunner}
	base := side{"base", bins.BaseABFS, bins.BaseRunner}
	var results []ScenarioResult
	for i, p := range []struct {
		dir              Direction
		client, cacheman side
	}{
		{NewClientOldCacheman, head, base},
		{OldClientNewCacheman, base, head},
	} {
		suites := []suite{runnerSuite(p.client.label+" client library", p.client.runner), cliSuite(p.client.label, p.client.abfs)}
		control, logTail, err := runSuites(ctx, p.client.abfs, filepath.Join(workDir, fmt.Sprintf("%d-control", i)), suites)
		// An interrupt kills runners and cacheman mid-scenario; what they report then is
		// neither a harness failure nor an incompatibility.
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s control run interrupted: %w", p.dir, ctx.Err())
		}
		if err != nil {
			return nil, fmt.Errorf("%s control run: %w", p.dir, err)
		}
		for _, o := range control {
			if o.err != nil {
				return nil, fmt.Errorf("%s: %q fails even without version skew, fix the harness or the tree first: %v%s",
					p.dir, o.name, o.err, logTail)
			}
		}
		skew, logTail, err := runSuites(ctx, p.cacheman.abfs, filepath.Join(workDir, fmt.Sprintf("%d-skew", i)), suites)
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s interrupted: %w", p.dir, ctx.Err())
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.dir, err)
		}
		for _, o := range skew {
			r := ScenarioResult{Direction: p.dir, Scenario: o.name}
			if o.err != nil {
				r.Err, r.Log = o.err.Error(), logTail
			}
			results = append(results, r)
		}
	}
	return results, nil
}
