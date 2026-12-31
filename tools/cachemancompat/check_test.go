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
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassifyScenarios(t *testing.T) {
	res := &Result{
		Base: "v1", Head: "head",
		BaseVersions: versionsAll("1.1.0"), HeadVersions: versionsAll("1.1.0"),
		Gates: Gates{}, Fixes: map[Direction]string{},
	}
	classifyScenarios([]ScenarioResult{
		{Direction: NewClientOldCacheman, Scenario: "ping"},
		{Direction: OldClientNewCacheman, Scenario: "ws", Err: "missing"},
	}, res)
	if len(res.Scenarios) != 2 {
		t.Errorf("classifyScenarios().Scenarios = %v, want 2 results", res.Scenarios)
	}
	if _, ok := res.Fixes[NewClientOldCacheman]; ok {
		t.Errorf("classifyScenarios().Fixes has %s, want only failing direction", NewClientOldCacheman)
	}
	if got, want := res.Fixes[OldClientNewCacheman], Remediation(OldClientNewCacheman, res.BaseVersions, res.HeadVersions); got != want {
		t.Errorf("classifyScenarios().Fixes[%s] = %q, want Remediation() %q", OldClientNewCacheman, got, want)
	}
	if !res.Failed() {
		t.Errorf("res.Failed() = false with a scenario failure, want true")
	}

	// In a direction the versions refuse, a failure is a warning with nothing to fix.
	refused := &Result{Gates: Gates{OldClientNewCacheman: true}, Fixes: map[Direction]string{}}
	classifyScenarios([]ScenarioResult{{Direction: OldClientNewCacheman, Scenario: "ws", Err: "missing"}}, refused)
	if len(refused.Fixes) != 0 || refused.Failed() {
		t.Errorf("classifyScenarios(refused direction) = Fixes %v, Failed %t; want no fix and no failure", refused.Fixes, refused.Failed())
	}
}

func TestCheckProbeFailure(t *testing.T) {
	// Trees with this tool but no go.mod, so the base probe does not build.
	base, head := writeTree(t, toolFiles(t)), writeTree(t, toolFiles(t))
	t.Chdir(t.TempDir())
	t.Setenv("TMPDIR", "rel-tmp")
	if err := os.Mkdir("rel-tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	var progress strings.Builder
	if res, err := check(t.Context(), checkOpts{baseDir: base, headDir: head, progress: &progress}); err == nil || !strings.Contains(err.Error(), "base ") {
		t.Errorf("check(trees without go.mod) = %+v, %v; want a base probe error", res, err)
	}
}

// fakeModule is a module with the import path of abfs and just the package the probe
// uses, so that the probe really compiles against it. A runner does not (the client,
// store and workspaces packages are missing), so trees use ownRunner.
var fakeModule = map[string]string{
	"go.mod": "module " + "github.com/google/abfs" + "\n\ngo 1.21\n",
	"shared/version/version.go": `package version

const (
	ABFSCachemanImplementedVersion = "1.1.0"
	ABFSCachemanRequiredVersion    = "1.1.0"
	CachemanABFSImplementedVersion = "1.1.0"
	CachemanABFSRequiredVersion    = "1.1.0"
)
`,
}

// ownRunner is a runner of the tree's own, which is built as-is and fails.
var ownRunner = map[string]string{
	filepath.Join(toolDir, "runner", "main.go"): "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(1) }\n",
}

// toolFiles returns what a tree needs to be checked: this tool's probe and ownRunner. It
// reads the probe from the working directory, so call it before t.Chdir.
func toolFiles(t *testing.T) map[string]string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("probe", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	files := maps.Clone(ownRunner)
	files[filepath.Join(toolDir, "probe", "main.go")] = string(src)
	return files
}

// writeTree writes the files of each map, in order, into a new directory.
func writeTree(t *testing.T, files ...map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, m := range files {
		for rel, content := range m {
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

// writeFakeTree writes fakeModule plus extra files into a new directory.
func writeFakeTree(t *testing.T, extra ...map[string]string) string {
	t.Helper()
	return writeTree(t, append([]map[string]string{fakeModule}, extra...)...)
}

func TestCheckFakeTrees(t *testing.T) {
	tool := toolFiles(t)
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rel-tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "rel-tmp")
	fakeABFS := fakeProgram(t, "exit 1")
	for _, tc := range []struct {
		name       string
		base, head map[string]string
		baseABFS   string
		wantErr    string
		wantIs     error
		wantBuilt  bool
	}{
		// The fake cacheman never starts: a harness error.
		{name: "cacheman_does_not_start", base: tool, head: tool, baseABFS: fakeABFS, wantErr: "control run", wantBuilt: true},
		{name: "abfs_build_fails", base: tool, head: tool, wantErr: "./cmd/abfs", wantBuilt: true},
		// A base older than the first release with this tool skips the check before
		// anything is built; a head without it is a harness error.
		{name: "base_predates_tool", head: tool, wantErr: "skipping the check", wantIs: ErrBasePredatesTool},
		{name: "head_without_tool", base: tool, wantErr: "head ", wantIs: ErrHeadMissingTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, head := writeFakeTree(t, tc.base), writeFakeTree(t, tc.head)
			before := []map[string]string{treeFiles(t, base), treeFiles(t, head)}
			var progress strings.Builder
			res, err := check(t.Context(), checkOpts{
				baseDir: base, headDir: head, baseABFS: tc.baseABFS, headABFS: fakeABFS, keepTmp: true, progress: &progress,
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("check() = %+v, %v; want error containing %q", res, err, tc.wantErr)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("check() = %v, want %v", err, tc.wantIs)
			}
			if built := strings.Contains(progress.String(), "scratch directory: "); built != tc.wantBuilt {
				t.Errorf("check(-keep-tmp) progress = %q, want a scratch directory: %t", progress.String(), tc.wantBuilt)
			}
			for i, dir := range []string{base, head} {
				if got := treeFiles(t, dir); !maps.Equal(got, before[i]) {
					t.Errorf("check() changed the files of %s from %v to %v, want them untouched", dir, before[i], got)
				}
			}
		})
	}
}

func TestDirLabel(t *testing.T) {
	for dir, want := range map[string]string{".": "worktree", "/tmp/abfs-v0.1.26/": "abfs-v0.1.26"} {
		if got := dirLabel(dir); got != want {
			t.Errorf("dirLabel(%q) = %q, want %q", dir, got, want)
		}
	}
}
