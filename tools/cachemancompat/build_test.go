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
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// treeFiles returns the paths and contents of every file under dir.
func treeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestHasTool(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"both", map[string]string{
			filepath.Join(toolDir, "runner", "main.go"): "package main\n",
			filepath.Join(toolDir, "probe", "main.go"):  "package main\n",
		}, true},
		{"no_probe", map[string]string{filepath.Join(toolDir, "runner", "main.go"): "package main\n"}, false},
		{"neither", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := hasTool(writeTree(t, tc.files)); err != nil || got != tc.want {
				t.Errorf("hasTool(%v) = %t, %v; want %t, nil", tc.files, got, err, tc.want)
			}
		})
	}
	// The tool directory cannot be inspected when tools is a file.
	dir := writeTree(t, map[string]string{"tools": ""})
	if got, err := hasTool(dir); err == nil {
		t.Errorf("hasTool(tools is a file) = %t, nil; want error", got)
	}
}

func TestGoBuildError(t *testing.T) {
	// An ambient go.work above the tree must not break builds of the tree.
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "go.work"), []byte("go 1.21\nuse ./other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(parent, "tree")
	for _, files := range []map[string]string{fakeModule, toolFiles(t)} {
		for rel, content := range files {
			p := filepath.Join(sub, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := RunProbe(t.Context(), sub, filepath.Join(t.TempDir(), "probe")); err != nil {
		t.Errorf("RunProbe(tree under a parent go.work) = %v, want nil error", err)
	}

	if err := BuildABFS(t.Context(), t.TempDir(), filepath.Join(t.TempDir(), "abfs")); err == nil {
		t.Errorf("BuildABFS(empty dir) = nil, want error")
	}
	// The tree's own runner is built as-is, and nothing is written to the tree.
	dir := writeFakeTree(t, toolFiles(t))
	before := treeFiles(t, dir)
	if err := BuildRunner(t.Context(), dir, filepath.Join(t.TempDir(), "runner")); err != nil {
		t.Errorf("BuildRunner(tree with a runner) = %v, want nil error", err)
	}
	if got := treeFiles(t, dir); !maps.Equal(got, before) {
		t.Errorf("BuildRunner() changed the files of the tree from %v to %v, want them untouched", before, got)
	}
	// A broken runner reports the build error.
	own := t.TempDir()
	if err := os.MkdirAll(filepath.Join(own, toolDir, "runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := BuildRunner(t.Context(), own, filepath.Join(t.TempDir(), "runner")); !errors.As(err, &exitErr) {
		t.Errorf("BuildRunner(tree with an empty runner) = %v, want the go build *exec.ExitError", err)
	}
}
