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
	"io"
	"os"
	"path/filepath"
)

type checkOpts struct {
	baseDir, headDir   string
	baseABFS, headABFS string
	keepTmp            bool
	progress           io.Writer
}

// check never writes into the -base or -head checkouts: everything it builds goes to a
// scratch directory. Each checkout builds its own abfs, runner and probe, so a base abfs
// checkout older than the first release containing this tool returns ErrBasePredatesTool.
func check(ctx context.Context, o checkOpts) (*Result, error) {
	headHasTool, err := hasTool(o.headDir)
	if err != nil {
		return nil, err
	}
	if !headHasTool {
		return nil, fmt.Errorf("head %s %w", o.headDir, ErrHeadMissingTool)
	}
	baseHasTool, err := hasTool(o.baseDir)
	if err != nil {
		return nil, err
	}
	if !baseHasTool {
		// Only an abfs checkout can predate this tool; anything else (a wrong or empty
		// -base) must not pass as skipped.
		if _, err := os.Stat(filepath.Join(o.baseDir, versionFile)); err != nil {
			return nil, fmt.Errorf("base %s is not an abfs checkout: %w", o.baseDir, err)
		}
		return nil, fmt.Errorf("base %s %w", o.baseDir, ErrBasePredatesTool)
	}
	tmp, err := os.MkdirTemp("", "cachemancompat-")
	if err != nil {
		return nil, err
	}
	absTmp, err := filepath.Abs(tmp)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	tmp = absTmp
	if o.keepTmp {
		_, _ = fmt.Fprintf(o.progress, "scratch directory: %s\n", tmp)
	} else {
		defer func() { _ = os.RemoveAll(tmp) }()
	}

	baseLabel, headLabel := dirLabel(o.baseDir), dirLabel(o.headDir)
	_, _ = fmt.Fprintf(o.progress, "probing the interfaces of %s and %s ...\n", baseLabel, headLabel)
	base, err := RunProbe(ctx, o.baseDir, filepath.Join(tmp, "probe-base"))
	if err != nil {
		return nil, fmt.Errorf("base %s: %w", o.baseDir, err)
	}
	head, err := RunProbe(ctx, o.headDir, filepath.Join(tmp, "probe-head"))
	if err != nil {
		return nil, fmt.Errorf("head %s: %w", o.headDir, err)
	}
	gates, err := ComputeGates(base.Versions, head.Versions)
	if err != nil {
		return nil, err
	}
	selfRefused, err := refuses(head.Versions, head.Versions)
	if err != nil {
		return nil, err
	}
	res := &Result{
		Base: baseLabel, Head: headLabel,
		BaseVersions: base.Versions, HeadVersions: head.Versions,
		Gates: gates, SelfRefused: selfRefused, Fixes: map[Direction]string{},
	}

	bins := Binaries{
		HeadABFS: o.headABFS, BaseABFS: o.baseABFS,
		HeadRunner: filepath.Join(tmp, "runner-head"), BaseRunner: filepath.Join(tmp, "runner-base"),
	}
	_, _ = fmt.Fprintf(o.progress, "building abfs and the scenario runner from %s and %s ...\n", baseLabel, headLabel)
	// The runners first, so that a runner that does not build fails before the longer abfs
	// builds.
	if err := BuildRunner(ctx, o.baseDir, bins.BaseRunner); err != nil {
		return nil, err
	}
	if err := BuildRunner(ctx, o.headDir, bins.HeadRunner); err != nil {
		return nil, err
	}
	if bins.BaseABFS == "" {
		bins.BaseABFS = filepath.Join(tmp, "abfs-base")
		if err := BuildABFS(ctx, o.baseDir, bins.BaseABFS); err != nil {
			return nil, err
		}
	}
	if bins.HeadABFS == "" {
		bins.HeadABFS = filepath.Join(tmp, "abfs-head")
		if err := BuildABFS(ctx, o.headDir, bins.HeadABFS); err != nil {
			return nil, err
		}
	}

	_, _ = fmt.Fprintf(o.progress, "running cacheman scenarios ...\n")
	results, err := RunScenarios(ctx, bins, filepath.Join(tmp, "scenarios"))
	if err != nil {
		return nil, err
	}
	classifyScenarios(results, res)
	return res, nil
}

func dirLabel(dir string) string {
	cleaned := filepath.Clean(dir)
	if cleaned == "." {
		return "worktree"
	}
	return filepath.Base(cleaned)
}

// classifyScenarios records the results and, for each direction the versions do not refuse
// that has a failed scenario, how to fix it. Failures in a refused direction are warnings
// (see Result) and have nothing to fix.
func classifyScenarios(results []ScenarioResult, res *Result) {
	for _, d := range results {
		if d.Err != "" && !res.Gates[d.Direction] {
			res.Fixes[d.Direction] = Remediation(d.Direction, res.BaseVersions, res.HeadVersions)
		}
		res.Scenarios = append(res.Scenarios, d)
	}
}
