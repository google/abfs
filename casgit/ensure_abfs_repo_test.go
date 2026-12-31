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

package casgit

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/abfs/shared/bindcas"
)

type ensureRepoCASFS struct {
	bindcas.CASFS
	createCalls []string
	excluded    map[string]bool
}

func (m *ensureRepoCASFS) CreateGitObjects(parent, name string) error {
	target := filepath.Join(parent, name)
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("objects dir already exists: %s", target)
	}
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	m.createCalls = append(m.createCalls, target)
	return nil
}

func (m *ensureRepoCASFS) SetExcluded(p string, val bool) error {
	if m.excluded == nil {
		m.excluded = make(map[string]bool)
	}
	m.excluded[p] = val
	return nil
}

func assertMarkerWritten(t *testing.T, gitDir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(gitDir, ABFSInitializedMarker))
	if err != nil || string(data) != "true\n" {
		t.Fatalf("unexpected marker state: data=%q err=%v", string(data), err)
	}
}

func TestEnsureABFSRepo_PreservesExistingObjects(t *testing.T) {
	gitDir := filepath.Join(t.TempDir(), ".git")
	packFile := filepath.Join(gitDir, "objects", "pack", "pack-1234.pack")
	looseObj := filepath.Join(gitDir, "objects", "ab", "cdef")
	for _, f := range []string{packFile, looseObj} {
		if err := os.MkdirAll(filepath.Dir(f), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	casfs := &ensureRepoCASFS{}
	if err := NewWithCASFS(nil, casfs).EnsureABFSRepo(gitDir, gitDir); err != nil {
		t.Fatalf("EnsureABFSRepo failed: %v", err)
	}

	assertMarkerWritten(t, gitDir)
	if len(casfs.createCalls) != 0 {
		t.Fatalf("expected 0 CreateGitObjects calls, got %v", casfs.createCalls)
	}
	if !casfs.excluded[gitDir] {
		t.Fatalf("expected %s to be marked excluded", gitDir)
	}
	for _, f := range []string{packFile, looseObj} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("expected %s preserved: %v", f, err)
		}
	}
}

func TestEnsureABFSRepo_ReplacesEmptyGitInitDir(t *testing.T) {
	gitDir := filepath.Join(t.TempDir(), ".git")
	for _, sub := range []string{"info", "pack"} {
		if err := os.MkdirAll(filepath.Join(gitDir, "objects", sub), 0755); err != nil {
			t.Fatal(err)
		}
	}

	casfs := &ensureRepoCASFS{}
	if err := NewWithCASFS(nil, casfs).EnsureABFSRepo(gitDir, gitDir); err != nil {
		t.Fatalf("EnsureABFSRepo failed: %v", err)
	}

	assertMarkerWritten(t, gitDir)
	if len(casfs.createCalls) != 1 || casfs.createCalls[0] != filepath.Join(gitDir, "objects") {
		t.Fatalf("expected CreateGitObjects on objects dir, got %v", casfs.createCalls)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "objects", "pack")); err != nil {
		t.Fatalf("expected objects/pack to exist: %v", err)
	}
}

func TestEnsureABFSRepo_CreatesMissingObjectsDir(t *testing.T) {
	gitDir := filepath.Join(t.TempDir(), ".git")
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		t.Fatal(err)
	}

	casfs := &ensureRepoCASFS{}
	if err := NewWithCASFS(nil, casfs).EnsureABFSRepo(gitDir, gitDir); err != nil {
		t.Fatalf("EnsureABFSRepo failed: %v", err)
	}

	assertMarkerWritten(t, gitDir)
	if len(casfs.createCalls) != 1 || casfs.createCalls[0] != filepath.Join(gitDir, "objects") {
		t.Fatalf("expected CreateGitObjects on missing objects dir, got %v", casfs.createCalls)
	}
}

func TestEnsureABFSRepo_PreservesSymlink(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "project-objects", "objects")
	if err := os.MkdirAll(filepath.Join(target, "pack"), 0755); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(ws, "projects", "foo.git")
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(gitDir, "objects")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	casfs := &ensureRepoCASFS{}
	if err := NewWithCASFS(nil, casfs).EnsureABFSRepo(gitDir, gitDir); err != nil {
		t.Fatalf("EnsureABFSRepo failed: %v", err)
	}

	assertMarkerWritten(t, gitDir)
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink, got fi=%v err=%v", link, fi, err)
	}
	if len(casfs.createCalls) != 0 {
		t.Fatalf("expected 0 CreateGitObjects calls on symlink, got %v", casfs.createCalls)
	}
}
