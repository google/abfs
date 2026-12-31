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
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunUsage(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"-unknown"},
		{"-base", "/tmp", "extra"},
		{"-head", "."},
	} {
		var stdout, stderr strings.Builder
		if got := run(args, &stdout, &stderr); got != 2 {
			t.Errorf("run(%v) = %d, want 2", args, got)
		}
		if !strings.Contains(stderr.String(), "-base-abfs") {
			t.Errorf("run(%v) stderr = %q, want the usage", args, stderr.String())
		}
	}
}

func TestRunToolError(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	var stdout, stderr strings.Builder
	args := []string{"-base", writeTree(t, toolFiles(t)), "-head", t.TempDir(), "-base-abfs", "/bin/true", "-head-abfs", "/bin/true", "-keep-tmp"}
	if got := run(args, &stdout, &stderr); got != 2 {
		t.Errorf("run(head without this tool) = %d, want 2", got)
	}
	if !strings.Contains(stderr.String(), "cachemancompat: head ") || !strings.Contains(stderr.String(), ErrHeadMissingTool.Error()) {
		t.Errorf("run(head without this tool) stderr = %q, want the %v error", stderr.String(), ErrHeadMissingTool)
	}
	if stdout.Len() != 0 {
		t.Errorf("run(head without this tool) stdout = %q, want no report", stdout.String())
	}
}

func TestRunBasePredatesTool(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	var stdout, stderr strings.Builder
	base := writeFakeTree(t)
	args := []string{"-base", base, "-head", writeTree(t, toolFiles(t)), "-keep-tmp"}
	if got := run(args, &stdout, &stderr); got != 0 {
		t.Errorf("run(base without this tool) = %d, want 0 (stderr %q)", got, stderr.String())
	}
	want := "cachemancompat: base " + base + " predates " + toolDir + " (no runner/probe); skipping the check until a release contains this tool\n"
	if stdout.String() != want {
		t.Errorf("run(base without this tool) stdout = %q, want %q", stdout.String(), want)
	}
	if strings.Contains(stderr.String(), "scratch directory") {
		t.Errorf("run(base without this tool) stderr = %q, want nothing built", stderr.String())
	}
}

func TestRunBaseNotABFS(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	head := writeTree(t, toolFiles(t))
	for name, base := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "missing"),
		"empty":   t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if got := run([]string{"-base", base, "-head", head}, &stdout, &stderr); got != 2 {
				t.Errorf("run(-base %s) = %d, want 2", name, got)
			}
			if !strings.Contains(stderr.String(), "is not an abfs checkout") {
				t.Errorf("run(-base %s) stderr = %q, want the not an abfs checkout error", name, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("run(-base %s) stdout = %q, want nothing", name, stdout.String())
			}
			_, err := check(t.Context(), checkOpts{baseDir: base, headDir: head, progress: io.Discard})
			if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrBasePredatesTool) {
				t.Errorf("check(-base %s) = %v, want an fs.ErrNotExist error that is not ErrBasePredatesTool", name, err)
			}
		})
	}
}
