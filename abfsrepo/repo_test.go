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

package abfsrepo

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/manifest"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

func TestRelativeToRoot(t *testing.T) {
	tests := []struct {
		name        string
		repoRoot    string
		cwd         string
		inputPath   string
		expected    string
		expectError bool
	}{
		{
			name:        "error when cwd is empty",
			repoRoot:    "/repo/root",
			cwd:         "",
			inputPath:   ".",
			expected:    "",
			expectError: true,
		},
		{
			name:        "current directory (.)",
			repoRoot:    "/repo/root",
			cwd:         "/repo/root/a/b",
			inputPath:   ".",
			expected:    "a/b",
			expectError: false,
		},
		{
			name:        "child directory",
			repoRoot:    "/repo/root",
			cwd:         "/repo/root/a/b",
			inputPath:   "c",
			expected:    "a/b/c",
			expectError: false,
		},
		{
			name:        "parent directory via relative path",
			repoRoot:    "/repo/root",
			cwd:         "/repo/root/a/b",
			inputPath:   "../c",
			expected:    "a/c",
			expectError: false,
		},
		{
			name:        "absolute path inside repo",
			repoRoot:    "/repo/root",
			cwd:         "/repo/root/a/b",
			inputPath:   "/repo/root/x/y",
			expected:    "x/y",
			expectError: false,
		},
		{
			name:        "relative path escaping repo root",
			repoRoot:    "/repo/root",
			cwd:         "/repo/root/a",
			inputPath:   "../../outside",
			expected:    "",
			expectError: true,
		},
		{
			name:        "absolute path outside repo root",
			repoRoot:    "/repo/root",
			cwd:         "/repo/root/a",
			inputPath:   "/some/outside/path",
			expected:    "",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Repo{
				repoRoot: tt.repoRoot,
				cwd:      tt.cwd,
			}

			got, err := r.RelativeToRoot(tt.inputPath)
			if (err != nil) != tt.expectError {
				t.Fatalf("expected error: %v, got: %v", tt.expectError, err)
			}

			if got != tt.expected {
				t.Errorf("expected path %q, got %q", tt.expected, got)
			}
		})
	}
}

func TestSyncOptsFallbackToGit(t *testing.T) {
	opts := SyncOpts{
		Jobs:          4,
		FallbackToGit: true,
	}
	if !opts.FallbackToGit {
		t.Errorf("expected FallbackToGit to be true")
	}
}

func TestInitOptsFallbackToGit(t *testing.T) {
	opts := InitOpts{
		ManifestURL:   "https://example.com/manifest",
		FallbackToGit: true,
	}
	if !opts.FallbackToGit {
		t.Errorf("expected FallbackToGit to be true")
	}
}

func TestDetermineFallbackBranch(t *testing.T) {
	tests := []struct {
		name            string
		upstream        string
		defaultRevision string
		revision        string
		expectedBranch  string
		expectedOk      bool
	}{
		{
			name:            "revision is a hash with defaultRevision",
			upstream:        "",
			defaultRevision: "main",
			revision:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			expectedBranch:  "main",
			expectedOk:      true,
		},
		{
			name:            "upstream overrides defaultRevision",
			upstream:        "dev",
			defaultRevision: "main",
			revision:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			expectedBranch:  "dev",
			expectedOk:      true,
		},
		{
			name:            "upstream is a hash so falls back to defaultRevision",
			upstream:        "cafebabecafebabecafebabecafebabecafebabe",
			defaultRevision: "main",
			revision:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			expectedBranch:  "main",
			expectedOk:      true,
		},
		{
			name:            "defaultRevision is HEAD",
			upstream:        "",
			defaultRevision: "HEAD",
			revision:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			expectedBranch:  "",
			expectedOk:      true,
		},
		{
			name:            "no upstream and no defaultRevision with hash revision",
			upstream:        "",
			defaultRevision: "",
			revision:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			expectedBranch:  "",
			expectedOk:      true,
		},
		{
			name:            "revision matches default branch",
			upstream:        "",
			defaultRevision: "main",
			revision:        "main",
			expectedBranch:  "",
			expectedOk:      false,
		},
		{
			name:            "revision is a different branch from default branch",
			upstream:        "",
			defaultRevision: "main",
			revision:        "feature",
			expectedBranch:  "main",
			expectedOk:      true,
		},
		{
			name:            "revision matches upstream",
			upstream:        "dev",
			defaultRevision: "main",
			revision:        "dev",
			expectedBranch:  "",
			expectedOk:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			branch, ok := determineFallbackBranch(tt.upstream, tt.defaultRevision, tt.revision)
			if ok != tt.expectedOk {
				t.Fatalf("determineFallbackBranch() ok = %v, expected %v", ok, tt.expectedOk)
			}
			if branch != tt.expectedBranch {
				t.Fatalf("determineFallbackBranch() branch = %q, expected %q", branch, tt.expectedBranch)
			}
		})
	}
}

func TestProjectTrackingBranchAndRefs(t *testing.T) {
	tests := []struct {
		name           string
		defaultRev     string
		remoteRev      string
		manifestBranch string
		project        *manifest.Project
		revision       string
		wantBranch     string
		wantRefs       []string
	}{
		{
			name:           "smart sync commit revision uses default revision and manifest branch",
			defaultRev:     "refs/heads/main",
			manifestBranch: "refs/heads/main",
			project: &manifest.Project{
				Name: "platform/build",
			},
			revision:   "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			wantBranch: "main",
			wantRefs: []string{
				"refs/remotes/aosp/main",
				"refs/remotes/m/main",
			},
		},
		{
			name:           "smart sync commit revision with project upstream and dest-branch",
			defaultRev:     "refs/heads/main",
			manifestBranch: "main",
			project: &manifest.Project{
				Name:       "platform/build",
				Upstream:   "refs/heads/android14-dev",
				DestBranch: "android14-release",
			},
			revision:   "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			wantBranch: "android14-dev",
			wantRefs: []string{
				"refs/remotes/aosp/main",
				"refs/remotes/aosp/android14-dev",
				"refs/remotes/aosp/android14-release",
				"refs/remotes/m/main",
			},
		},
		{
			name:           "branch revision strips refs/heads/ and tracks m/<manifestBranch>",
			defaultRev:     "refs/heads/main",
			manifestBranch: "refs/heads/main",
			project: &manifest.Project{
				Name: "platform/build",
			},
			revision:   "refs/heads/main",
			wantBranch: "main",
			wantRefs: []string{
				"refs/remotes/m/main",
			},
		},
		{
			name:           "tag revision falls back to default branch for tracking branch",
			defaultRev:     "refs/heads/main",
			manifestBranch: "refs/heads/main",
			project: &manifest.Project{
				Name: "platform/build",
			},
			revision:   "refs/tags/android-14.0.0_r1",
			wantBranch: "main",
			wantRefs: []string{
				"refs/remotes/m/main",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &Repo{
				manifestBranch: tc.manifestBranch,
				flatMan: &manifest.Manifest{
					Default: &manifest.Default{
						Revision: tc.defaultRev,
					},
				},
			}
			remote := &manifest.Remote{
				Name:     "aosp",
				Revision: tc.remoteRev,
			}

			gotBranch := r.projectTrackingBranch(tc.project, remote, tc.revision)
			if gotBranch != tc.wantBranch {
				t.Errorf("projectTrackingBranch() = %q, want %q", gotBranch, tc.wantBranch)
			}

			gotRefs := r.projectTrackingRefs(tc.project, remote, "aosp", tc.revision)
			if !slices.Equal(gotRefs, tc.wantRefs) {
				t.Errorf("projectTrackingRefs() = %v, want %v", gotRefs, tc.wantRefs)
			}
		})
	}
}

func TestSyncProjectRemoves(t *testing.T) {
	// Use a short temp dir path so the unix domain socket path stays within sun_path limits.
	repoRoot, err := os.MkdirTemp("/tmp", "abfs-rm-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(repoRoot) })

	var mu sync.Mutex
	var deletedWorkDirs []string
	sockPath := filepath.Join(repoRoot, entities.ABFSSocketFileName)
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, "/git-repo/") {
				mu.Lock()
				deletedWorkDirs = append(deletedWorkDirs, strings.TrimPrefix(req.URL.Path, "/git-repo/"))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, req)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client, err := binding.NewClient(repoRoot, entities.ABFSSocketFileName, "", true, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	r := NewRepoForceRoot(RepoOpts{Client: client}, repoRoot)

	// Setup an active project that remains in the manifest: device/example/desktop/common
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, "device/example/desktop/common"), 0755))

	// Setup a removed project with nested path and distinct project name:
	// path: device/example/desktop/foo-kernels/6.6
	// name: platform/device/example/desktop/foo-kernels/6.6
	removedPath := "device/example/desktop/foo-kernels/6.6"
	removedWorkDir := filepath.Join(repoRoot, removedPath)
	removedGitDir := filepath.Join(repoRoot, ".repo/projects", removedPath+".git")
	removedObjProjDir := filepath.Join(repoRoot, ".repo/project-objects/platform", removedPath+".git")
	require.NoError(t, os.MkdirAll(removedWorkDir, 0755))
	require.NoError(t, os.MkdirAll(removedGitDir, 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(removedObjProjDir, "objects/pack"), 0755))
	relObj, err := filepath.Rel(removedGitDir, filepath.Join(removedObjProjDir, "objects"))
	require.NoError(t, err)
	require.NoError(t, os.Symlink(relObj, filepath.Join(removedGitDir, "objects")))

	// Setup a moved project whose old path is removed, but whose project-objects dir is still used by new/moved.
	oldMovedPath := "old/moved"
	oldMovedWorkDir := filepath.Join(repoRoot, oldMovedPath)
	oldMovedGitDir := filepath.Join(repoRoot, ".repo/projects", oldMovedPath+".git")
	sharedObjProjDir := filepath.Join(repoRoot, ".repo/project-objects/platform/moved.git")
	require.NoError(t, os.MkdirAll(oldMovedWorkDir, 0755))
	require.NoError(t, os.MkdirAll(oldMovedGitDir, 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(sharedObjProjDir, "objects/pack"), 0755))
	relSharedObj, err := filepath.Rel(oldMovedGitDir, filepath.Join(sharedObjProjDir, "objects"))
	require.NoError(t, err)
	require.NoError(t, os.Symlink(relSharedObj, filepath.Join(oldMovedGitDir, "objects")))

	activeProj := &manifest.Project{
		Name: "device/example/desktop/common",
		Path: "device/example/desktop/common",
	}
	movedProj := &manifest.Project{
		Name: "platform/moved",
		Path: "new/moved",
	}
	r.projectsByName = map[string]*manifest.Project{
		activeProj.Name: activeProj,
		movedProj.Name:  movedProj,
	}
	r.projectsByPath = map[string]*manifest.Project{
		activeProj.GetPath(): activeProj,
		movedProj.GetPath():  movedProj,
	}
	r.curProjects = map[string]struct{}{
		activeProj.GetPath(): {},
		removedPath:          {},
		oldMovedPath:         {},
	}

	require.NoError(t, r.syncProjectRemoves())

	// Daemon was notified to remove both git repos.
	mu.Lock()
	gotDeleted := slices.Clone(deletedWorkDirs)
	mu.Unlock()
	slices.Sort(gotDeleted)
	require.Equal(t, []string{removedPath, oldMovedPath}, gotDeleted)

	// Removed project worktree, .git dir, project-objects dir, and empty parent dirs are gone.
	_, err = os.Stat(removedWorkDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(repoRoot, "device/example/desktop/foo-kernels"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(removedGitDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(repoRoot, ".repo/projects/device/example/desktop/foo-kernels"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(removedObjProjDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(repoRoot, ".repo/project-objects/platform/device"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// Active sibling project remains intact.
	_, err = os.Stat(filepath.Join(repoRoot, "device/example/desktop/common"))
	require.NoError(t, err)

	// Moved project's old worktree, empty parent "old", and old .git dir are removed,
	// while shared project-objects dir is preserved.
	_, err = os.Stat(oldMovedWorkDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(repoRoot, "old"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(oldMovedGitDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(sharedObjProjDir)
	require.NoError(t, err)

	// curProjects only retains active projects.
	require.Equal(t, map[string]struct{}{activeProj.GetPath(): {}}, r.curProjects)
}

type recordingCASFS struct {
	bindcas.CASFS
	mu         sync.Mutex
	calls      []string
	err        error
	mknodPaths []string
	mknodErr   error
}

func (f *recordingCASFS) SetExcluded(path string, val bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if val {
		f.calls = append(f.calls, path)
	}
	return f.err
}

func (f *recordingCASFS) Mknod(path string, mode entities.FileMode, rDev int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mknodPaths = append(f.mknodPaths, path)
	return f.mknodErr
}

func TestRepoSymlink(t *testing.T) {
	t.Run("creates_and_excludes_dot_git", func(t *testing.T) {
		root := t.TempDir()
		projDir := filepath.Join(root, "example", "app")
		gitDir := filepath.Join(root, ".repo", "projects", "example", "app.git")
		if err := os.MkdirAll(projDir, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", projDir, err)
		}
		if err := os.MkdirAll(gitDir, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", gitDir, err)
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, CASFS: rec}
		dotGit := filepath.Join(projDir, ".git")

		// First call creates the symlink and marks it excluded via r.CASFS.
		if err := r.symlink(gitDir, dotGit, true); err != nil {
			t.Fatalf("r.symlink(%q, %q, true) failed: %v", gitDir, dotGit, err)
		}
		target, err := os.Readlink(dotGit)
		if err != nil {
			t.Fatalf("os.Readlink(%q) failed: %v", dotGit, err)
		}
		wantTarget := filepath.Join("..", "..", ".repo", "projects", "example", "app.git")
		if target != wantTarget {
			t.Errorf("os.Readlink(%q) = %q, want %q", dotGit, target, wantTarget)
		}
		if !slices.Equal(rec.calls, []string{dotGit}) {
			t.Errorf("SetExcluded calls = %v, want %v", rec.calls, []string{dotGit})
		}

		// Second call with matching existing symlink still enforces exclusion.
		if err := r.symlink(gitDir, dotGit, true); err != nil {
			t.Fatalf("second r.symlink(%q, %q, true) failed: %v", gitDir, dotGit, err)
		}
		if !slices.Equal(rec.calls, []string{dotGit, dotGit}) {
			t.Errorf("SetExcluded calls = %v, want %v", rec.calls, []string{dotGit, dotGit})
		}

		// Non-excluded symlink does not call SetExcluded.
		regularLink := filepath.Join(projDir, "link")
		if err := r.symlink(gitDir, regularLink, false); err != nil {
			t.Fatalf("r.symlink(%q, %q, false) failed: %v", gitDir, regularLink, err)
		}
		if !slices.Equal(rec.calls, []string{dotGit, dotGit}) {
			t.Errorf("SetExcluded calls after exclude=false = %v, want %v", rec.calls, []string{dotGit, dotGit})
		}

		// Exclusion errors propagate even on an existing matching symlink.
		rec.err = errors.New("exclude failed")
		if err := r.symlink(gitDir, dotGit, true); !errors.Is(err, rec.err) {
			t.Errorf("r.symlink(%q, %q, true) err = %v, want %v", gitDir, dotGit, err, rec.err)
		}
	})

	t.Run("self_target_and_replacements", func(t *testing.T) {
		root := t.TempDir()
		projDir := filepath.Join(root, "example", "app")
		gitDir := filepath.Join(root, ".repo", "projects", "example", "app.git")
		if err := os.MkdirAll(projDir, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", projDir, err)
		}
		if err := os.MkdirAll(gitDir, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", gitDir, err)
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, CASFS: rec}

		// Self-target skips symlink creation and still enforces exclusion.
		if err := r.symlink(gitDir, gitDir, true); err != nil {
			t.Fatalf("r.symlink self-target failed: %v", err)
		}
		if !slices.Equal(rec.calls, []string{gitDir}) {
			t.Errorf("SetExcluded calls for self-target = %v, want %v", rec.calls, []string{gitDir})
		}

		// Mismatched existing symlink is replaced and excluded.
		rec.calls = nil
		mismatched := filepath.Join(projDir, "mismatched")
		if err := os.Symlink("wrong/target", mismatched); err != nil {
			t.Fatalf("os.Symlink(%q) failed: %v", mismatched, err)
		}
		if err := r.symlink(gitDir, mismatched, true); err != nil {
			t.Fatalf("r.symlink replacing mismatched link failed: %v", err)
		}
		wantRel := filepath.Join("..", "..", ".repo", "projects", "example", "app.git")
		if got, err := os.Readlink(mismatched); err != nil {
			t.Fatalf("os.Readlink(%q) failed: %v", mismatched, err)
		} else if got != wantRel {
			t.Errorf("os.Readlink(%q) = %q, want %q", mismatched, got, wantRel)
		}
		if !slices.Equal(rec.calls, []string{mismatched}) {
			t.Errorf("SetExcluded calls after symlink replace = %v, want %v", rec.calls, []string{mismatched})
		}

		// Existing regular file (e.g. git worktree .git file) is replaced with a symlink.
		rec.calls = nil
		dotGitFile := filepath.Join(projDir, ".git")
		if err := os.WriteFile(dotGitFile, []byte("gitdir: ../../.repo/projects/example/app.git\n"), 0644); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", dotGitFile, err)
		}
		if err := r.symlink(gitDir, dotGitFile, true); err != nil {
			t.Fatalf("r.symlink replacing regular file failed: %v", err)
		}
		if got, err := os.Readlink(dotGitFile); err != nil {
			t.Fatalf("os.Readlink(%q) failed: %v", dotGitFile, err)
		} else if got != wantRel {
			t.Errorf("os.Readlink(%q) = %q, want %q", dotGitFile, got, wantRel)
		}
		if !slices.Equal(rec.calls, []string{dotGitFile}) {
			t.Errorf("SetExcluded calls after file replace = %v, want %v", rec.calls, []string{dotGitFile})
		}

		// Existing non-symlink directory is refused with ErrEntryADirectory.
		existingDir := filepath.Join(projDir, "real_dir")
		if err := os.MkdirAll(existingDir, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", existingDir, err)
		}
		if err := r.symlink(gitDir, existingDir, true); !errors.Is(err, entities.ErrEntryADirectory) {
			t.Errorf("r.symlink(%q, %q, true) err = %v, want %v", gitDir, existingDir, err, entities.ErrEntryADirectory)
		}
		if info, err := os.Lstat(existingDir); err != nil {
			t.Fatalf("os.Lstat(%q) failed: %v", existingDir, err)
		} else if !info.IsDir() {
			t.Errorf("%q mode = %v, want directory preserved", existingDir, info.Mode())
		}
	})

	t.Run("relative_repo_root", func(t *testing.T) {
		base := t.TempDir()
		t.Chdir(base)

		relRoot := "ws"
		srcFile := filepath.Join(relRoot, "example", "app", "file.txt")
		if err := os.MkdirAll(filepath.Dir(srcFile), 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", filepath.Dir(srcFile), err)
		}
		if err := os.WriteFile(srcFile, []byte("ok\n"), 0644); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", srcFile, err)
		}

		r := &Repo{repoRoot: relRoot, CASFS: &recordingCASFS{}}
		destLink := filepath.Join(relRoot, "dest.txt")
		if err := r.symlink(filepath.Join("example", "app", "file.txt"), destLink, false); err != nil {
			t.Fatalf("r.symlink with relative repoRoot failed: %v", err)
		}
		got, err := os.Readlink(destLink)
		if err != nil {
			t.Fatalf("os.Readlink(%q) failed: %v", destLink, err)
		}
		want := filepath.Join("example", "app", "file.txt")
		if got != want {
			t.Errorf("os.Readlink(%q) = %q, want %q", destLink, got, want)
		}
	})
}

func TestRepoEnsureGitSymlinks(t *testing.T) {
	t.Run("normal_and_idempotent_resync", func(t *testing.T) {
		root := t.TempDir()
		projDir := filepath.Join(root, "example", "app")
		gitDir := filepath.Join(root, ".repo", "projects", "example", "app.git")
		objDir := filepath.Join(root, ".repo", "project-objects", "platform", "example", "app.git", "objects")
		for _, d := range []string{projDir, gitDir, objDir} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
			}
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, CASFS: rec}
		dotGit := filepath.Join(projDir, ".git")
		gitObjs := filepath.Join(gitDir, "objects")

		if err := r.ensureGitSymlinks(projDir, gitDir, objDir); err != nil {
			t.Fatalf("first ensureGitSymlinks failed: %v", err)
		}
		if err := r.ensureGitSymlinks(projDir, gitDir, objDir); err != nil {
			t.Fatalf("second ensureGitSymlinks failed: %v", err)
		}
		wantCalls := []string{dotGit, gitObjs, dotGit, gitObjs}
		if !slices.Equal(rec.calls, wantCalls) {
			t.Errorf("SetExcluded calls = %v, want %v", rec.calls, wantCalls)
		}
	})

	t.Run("manifests_in_place_and_standalone_layouts", func(t *testing.T) {
		root := t.TempDir()
		manifestsDir := filepath.Join(root, ".repo", "manifests")
		manifestsGitDir := filepath.Join(root, ".repo", "manifests.git")
		manifestsObjPack := filepath.Join(manifestsGitDir, "objects", "pack")
		for _, d := range []string{manifestsDir, manifestsObjPack} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
			}
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, CASFS: rec}
		if err := r.ensureGitSymlinks(manifestsDir, manifestsGitDir, filepath.Join(manifestsGitDir, "objects")); err != nil {
			t.Fatalf("ensureGitSymlinks(manifests) failed: %v", err)
		}
		manifestsDotGit := filepath.Join(manifestsDir, ".git")
		if !slices.Equal(rec.calls, []string{manifestsDotGit}) {
			t.Errorf("SetExcluded calls for manifests = %v, want %v", rec.calls, []string{manifestsDotGit})
		}
		if info, err := os.Lstat(filepath.Join(manifestsGitDir, "objects")); err != nil {
			t.Fatalf("os.Lstat(manifests.git/objects) failed: %v", err)
		} else if !info.IsDir() {
			t.Errorf("manifests.git/objects mode = %v, want real directory", info.Mode())
		}
		if info, err := os.Stat(manifestsObjPack); err != nil || !info.IsDir() {
			t.Errorf("os.Stat(%q) = (%v, %v), want existing directory", manifestsObjPack, info, err)
		}

		// Standalone gitDir == <workDir>/.git skips both symlinks cleanly.
		standaloneDir := filepath.Join(root, "standalone")
		standaloneGit := filepath.Join(standaloneDir, ".git")
		if err := os.MkdirAll(filepath.Join(standaloneGit, "objects"), 0755); err != nil {
			t.Fatalf("os.MkdirAll(standalone) failed: %v", err)
		}
		rec.calls = nil
		if err := r.ensureGitSymlinks(standaloneDir, standaloneGit, filepath.Join(standaloneGit, "objects")); err != nil {
			t.Fatalf("ensureGitSymlinks(standalone) failed: %v", err)
		}
		if len(rec.calls) != 0 {
			t.Errorf("SetExcluded calls for standalone = %v, want empty", rec.calls)
		}
	})

	t.Run("missing_obj_dir_skips_objects_symlink", func(t *testing.T) {
		root := t.TempDir()
		projDir := filepath.Join(root, "example", "app")
		gitDir := filepath.Join(root, ".repo", "projects", "example", "app.git")
		missingObjDir := filepath.Join(root, ".repo", "project-objects", "platform", "example", "app.git", "objects")
		for _, d := range []string{projDir, gitDir} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
			}
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, CASFS: rec}
		if err := r.ensureGitSymlinks(projDir, gitDir, missingObjDir); err != nil {
			t.Fatalf("ensureGitSymlinks with missing objDir failed: %v", err)
		}
		dotGit := filepath.Join(projDir, ".git")
		if !slices.Equal(rec.calls, []string{dotGit}) {
			t.Errorf("SetExcluded calls = %v, want %v", rec.calls, []string{dotGit})
		}
		if _, err := os.Lstat(filepath.Join(gitDir, "objects")); !entities.IsNotExist(err) {
			t.Errorf("os.Lstat(gitDir/objects) err = %v, want IsNotExist", err)
		}
	})

	t.Run("preserves_real_fallback_dirs_and_propagates_exclude_errors", func(t *testing.T) {
		root := t.TempDir()
		workDir := filepath.Join(root, "fallback_proj")
		dotGit := filepath.Join(workDir, ".git")
		gitDir := filepath.Join(root, ".repo", "projects", "fallback_proj.git")
		gitObjs := filepath.Join(gitDir, "objects")
		objDir := filepath.Join(root, ".repo", "project-objects", "fallback_proj.git", "objects")
		for _, d := range []string{dotGit, filepath.Join(gitObjs, "pack"), objDir} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
			}
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, CASFS: rec}
		if err := r.ensureGitSymlinks(workDir, gitDir, objDir); err != nil {
			t.Fatalf("ensureGitSymlinks(fallback) failed: %v", err)
		}
		wantCalls := []string{dotGit, gitObjs}
		if !slices.Equal(rec.calls, wantCalls) {
			t.Errorf("SetExcluded calls = %v, want %v", rec.calls, wantCalls)
		}
		for _, dir := range []string{dotGit, gitObjs} {
			if info, err := os.Lstat(dir); err != nil {
				t.Fatalf("os.Lstat(%q) failed: %v", dir, err)
			} else if !info.IsDir() {
				t.Errorf("%q mode = %v, want real directory preserved", dir, info.Mode())
			}
		}

		// Exclusion error on preserved real .git propagates.
		rec.err = errors.New("dotgit exclude failed")
		if err := r.ensureGitSymlinks(workDir, gitDir, objDir); !errors.Is(err, rec.err) {
			t.Errorf("ensureGitSymlinks with .git exclude error = %v, want %v", err, rec.err)
		}

		// Exclusion error on preserved real objects propagates when .git is skipped.
		dotGitObjs := filepath.Join(dotGit, "objects")
		if err := os.MkdirAll(dotGitObjs, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", dotGitObjs, err)
		}
		rec.err = errors.New("objects exclude failed")
		if err := r.ensureGitSymlinks(workDir, dotGit, objDir); !errors.Is(err, rec.err) {
			t.Errorf("ensureGitSymlinks with objects exclude error = %v, want %v", err, rec.err)
		}
	})
}

func TestRepoLinkShareableDir(t *testing.T) {
	t.Run("preserves_real_objects_dir_and_links_hooks", func(t *testing.T) {
		root := t.TempDir()
		proj := &manifest.Project{Name: "fallback_proj", Path: "fallback_proj"}
		gitDir := filepath.Join(root, ".repo", "projects", "fallback_proj.git")
		gitObjs := filepath.Join(gitDir, "objects")
		projObjsRoot := filepath.Join(root, ".repo", "project-objects", "fallback_proj.git")
		for _, d := range []string{
			filepath.Join(gitObjs, "pack"),
			filepath.Join(projObjsRoot, "objects"),
			filepath.Join(projObjsRoot, "hooks"),
		} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
			}
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, dotRepo: filepath.Join(root, ".repo"), CASFS: rec}
		if err := r.linkShareableDir(proj); err != nil {
			t.Fatalf("linkShareableDir(%+v) failed: %v", proj, err)
		}
		if !slices.Equal(rec.calls, []string{gitObjs}) {
			t.Errorf("SetExcluded calls = %v, want %v", rec.calls, []string{gitObjs})
		}
		if info, err := os.Lstat(gitObjs); err != nil {
			t.Fatalf("os.Lstat(%q) failed: %v", gitObjs, err)
		} else if !info.IsDir() {
			t.Errorf("%q mode = %v, want real directory preserved", gitObjs, info.Mode())
		}
		if _, err := os.Stat(filepath.Join(gitObjs, "pack")); err != nil {
			t.Errorf("os.Stat(%q) failed: %v", filepath.Join(gitObjs, "pack"), err)
		}
		if hooksLink, err := os.Readlink(filepath.Join(gitDir, "hooks")); err != nil || hooksLink == "" {
			t.Errorf("os.Readlink(hooks) = (%q, %v), want non-empty symlink", hooksLink, err)
		}

		rec.err = errors.New("real objects exclude failed")
		if err := r.linkShareableDir(proj); !errors.Is(err, rec.err) {
			t.Errorf("linkShareableDir with real objects exclude error = %v, want %v", err, rec.err)
		}
	})

	t.Run("creates_and_reexcludes_objects_symlink", func(t *testing.T) {
		root := t.TempDir()
		proj := &manifest.Project{Name: "example/app", Path: "example/app"}
		gitDir := filepath.Join(root, ".repo", "projects", "example", "app.git")
		gitObjs := filepath.Join(gitDir, "objects")
		projObjs := filepath.Join(root, ".repo", "project-objects", "example", "app.git", "objects")
		for _, d := range []string{gitDir, projObjs} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
			}
		}

		rec := &recordingCASFS{}
		r := &Repo{repoRoot: root, dotRepo: filepath.Join(root, ".repo"), CASFS: rec}

		// Missing gitDir/objects: creates symlink and marks it excluded.
		if err := r.linkShareableDir(proj); err != nil {
			t.Fatalf("first linkShareableDir failed: %v", err)
		}
		if !slices.Equal(rec.calls, []string{gitObjs}) {
			t.Errorf("SetExcluded calls after create = %v, want %v", rec.calls, []string{gitObjs})
		}
		if got, err := os.Readlink(gitObjs); err != nil || got == "" {
			t.Fatalf("os.Readlink(%q) = (%q, %v), want non-empty symlink", gitObjs, got, err)
		}

		// Existing matching symlink: re-enforces exclusion.
		if err := r.linkShareableDir(proj); err != nil {
			t.Fatalf("second linkShareableDir failed: %v", err)
		}
		if !slices.Equal(rec.calls, []string{gitObjs, gitObjs}) {
			t.Errorf("SetExcluded calls after re-sync = %v, want %v", rec.calls, []string{gitObjs, gitObjs})
		}

		// Exclusion error propagates on existing matching symlink.
		rec.err = errors.New("matching symlink exclude failed")
		if err := r.linkShareableDir(proj); !errors.Is(err, rec.err) {
			t.Errorf("linkShareableDir matching symlink exclude err = %v, want %v", err, rec.err)
		}

		// Exclusion error propagates on newly created symlink.
		if err := os.Remove(gitObjs); err != nil {
			t.Fatalf("os.Remove(%q) failed: %v", gitObjs, err)
		}
		rec.err = errors.New("new symlink exclude failed")
		if err := r.linkShareableDir(proj); !errors.Is(err, rec.err) {
			t.Errorf("linkShareableDir new symlink exclude err = %v, want %v", err, rec.err)
		}
	})
}

type packStubCASStore struct {
	entities.CASStore
	packsHash entities.Hash
	packsRaw  []byte
}

func (s *packStubCASStore) GetRefs(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error) {
	out := make([]entities.Hash, len(refs))
	for i, ref := range refs {
		if ref == binding.PacksRefs {
			out[i] = s.packsHash
		}
	}
	return out, nil
}

func (s *packStubCASStore) GetObject(ctx context.Context, hash entities.Hash) ([]byte, error) {
	if hash == s.packsHash {
		return s.packsRaw, nil
	}
	return nil, os.ErrNotExist
}

const testUpdateProjectRev = "4444444444444444444444444444444444444444"

func newUpdateProjectTestFixture(t *testing.T, objectsMode string, excludeErr, mknodErr error) (*Repo, *recordingCASFS, string, string, string, string) {
	t.Helper()
	packFiles := &binding.PackFiles{
		Version: binding.CurrentPackFilesVersion,
		Packs: []binding.PackEntry{{
			Type:        binding.CommitsPack,
			PackID:      "p1",
			PackedTime:  time.Unix(1700000000, 0),
			Content:     entities.NewHash("1111111111111111111111111111111111111111"),
			ContentSize: 10,
			Index:       entities.NewHash("2222222222222222222222222222222222222222"),
			IndexSize:   10,
		}},
	}
	packsRaw, err := packFiles.EncodeBytes()
	if err != nil {
		t.Fatalf("packFiles.EncodeBytes() failed: %v", err)
	}
	packsHash := entities.NewHash("3333333333333333333333333333333333333333")
	store := &packStubCASStore{packsHash: packsHash, packsRaw: packsRaw}

	root := t.TempDir()
	workDir := filepath.Join(root, "example", "app")
	gitDir := filepath.Join(root, ".repo", "projects", "example", "app.git")
	gitObjs := filepath.Join(gitDir, "objects")
	sharedObjs := filepath.Join(root, ".repo", "project-objects", "platform", "example", "app.git", "objects")
	for _, d := range []string{workDir, sharedObjs} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", d, err)
		}
	}

	if objectsMode == "gitdir_file" {
		if err := os.MkdirAll(filepath.Dir(gitDir), 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", filepath.Dir(gitDir), err)
		}
		if err := os.WriteFile(gitDir, []byte("not a dir\n"), 0644); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", gitDir, err)
		}
	} else {
		if err := os.MkdirAll(gitDir, 0755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", gitDir, err)
		}
		switch objectsMode {
		case "dir":
			if err := os.MkdirAll(gitObjs, 0755); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", gitObjs, err)
			}
		case "symlink":
			rel, err := filepath.Rel(gitDir, sharedObjs)
			if err != nil {
				t.Fatalf("filepath.Rel(%q, %q) failed: %v", gitDir, sharedObjs, err)
			}
			if err := os.Symlink(rel, gitObjs); err != nil {
				t.Fatalf("os.Symlink(%q, %q) failed: %v", rel, gitObjs, err)
			}
		case "missing":
		default:
			t.Fatalf("unknown objectsMode %q", objectsMode)
		}
		gitConfig := "[remote \"origin\"]\n\turl = https://example.googlesource.com/platform/example/app\n"
		if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(gitConfig), 0644); err != nil {
			t.Fatalf("os.WriteFile(config) failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(testUpdateProjectRev+"\n"), 0644); err != nil {
			t.Fatalf("os.WriteFile(HEAD) failed: %v", err)
		}
	}

	rec := &recordingCASFS{err: excludeErr, mknodErr: mknodErr}
	r := &Repo{
		repoRoot: root,
		dotRepo:  filepath.Join(root, ".repo"),
		CASFS:    rec,
		Git:      casgit.NewWithCASFS(store, rec),
	}
	return r, rec, workDir, gitDir, gitObjs, sharedObjs
}

func TestRepoUpdateProjectObjectsDir(t *testing.T) {
	stopErr := errors.New("stop after recording mknod")
	tests := []struct {
		name         string
		objectsMode  string
		wantPackRoot func(gitObjs, sharedObjs string) string
		wantExcluded bool
	}{
		{
			name:         "real_objects_dir_receives_packs_and_stays_excluded",
			objectsMode:  "dir",
			wantPackRoot: func(gitObjs, _ string) string { return filepath.Join(gitObjs, "pack") },
			wantExcluded: true,
		},
		{
			name:         "symlink_objects_keeps_shared_obj_dir",
			objectsMode:  "symlink",
			wantPackRoot: func(_, sharedObjs string) string { return filepath.Join(sharedObjs, "pack") },
			wantExcluded: false,
		},
		{
			name:         "missing_objects_keeps_shared_obj_dir",
			objectsMode:  "missing",
			wantPackRoot: func(_, sharedObjs string) string { return filepath.Join(sharedObjs, "pack") },
			wantExcluded: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, workDir, gitDir, gitObjs, sharedObjs := newUpdateProjectTestFixture(t, tc.objectsMode, nil, stopErr)
			proj := &manifest.Project{Name: "platform/example/app", Path: "example/app"}
			remote := &manifest.Remote{Name: "origin"}

			err := r.updateProject(t.Context(), proj, remote, workDir, gitDir, sharedObjs, "origin", testUpdateProjectRev, SyncOpts{})
			if !errors.Is(err, stopErr) {
				t.Fatalf("updateProject(objectsMode=%q) err = %v, want %v", tc.objectsMode, err, stopErr)
			}
			wantDir := tc.wantPackRoot(gitObjs, sharedObjs)
			if len(rec.mknodPaths) == 0 {
				t.Fatalf("updateProject(objectsMode=%q) Mknod paths = %v, want non-empty under %q", tc.objectsMode, rec.mknodPaths, wantDir)
			}
			for _, p := range rec.mknodPaths {
				if filepath.Dir(p) != wantDir {
					t.Errorf("updateProject(objectsMode=%q) Mknod path %q dir = %q, want %q", tc.objectsMode, p, filepath.Dir(p), wantDir)
				}
			}
			gotExcluded := slices.Contains(rec.calls, gitObjs)
			if gotExcluded != tc.wantExcluded {
				t.Errorf("updateProject(objectsMode=%q) SetExcluded(%q) = %v, want %v (calls = %v)", tc.objectsMode, gitObjs, gotExcluded, tc.wantExcluded, rec.calls)
			}
		})
	}
}

func TestRepoUpdateProjectObjectsDirFailFast(t *testing.T) {
	excludeErr := errors.New("exclude failed")
	stopErr := errors.New("unexpected mknod call")
	tests := []struct {
		name        string
		objectsMode string
		excludeErr  error
		wantErr     error
		wantExclude bool
	}{
		{
			name:        "real_objects_dir_exclude_error",
			objectsMode: "dir",
			excludeErr:  excludeErr,
			wantErr:     excludeErr,
			wantExclude: true,
		},
		{
			name:        "lstat_non_notexist_error",
			objectsMode: "gitdir_file",
			wantErr:     syscall.ENOTDIR,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, workDir, gitDir, gitObjs, sharedObjs := newUpdateProjectTestFixture(t, tc.objectsMode, tc.excludeErr, stopErr)
			proj := &manifest.Project{Name: "platform/example/app", Path: "example/app"}
			remote := &manifest.Remote{Name: "origin"}

			err := r.updateProject(t.Context(), proj, remote, workDir, gitDir, sharedObjs, "origin", testUpdateProjectRev, SyncOpts{FallbackToGit: true})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("updateProject(objectsMode=%q, FallbackToGit=true) err = %v, want %v", tc.objectsMode, err, tc.wantErr)
			}
			if len(rec.mknodPaths) != 0 {
				t.Errorf("updateProject(objectsMode=%q, FallbackToGit=true) Mknod paths = %v, want empty", tc.objectsMode, rec.mknodPaths)
			}
			var wantCalls []string
			if tc.wantExclude {
				wantCalls = []string{gitObjs}
			}
			if !slices.Equal(rec.calls, wantCalls) {
				t.Errorf("updateProject(objectsMode=%q, FallbackToGit=true) SetExcluded calls = %v, want %v", tc.objectsMode, rec.calls, wantCalls)
			}
			if _, statErr := os.Lstat(filepath.Join(workDir, ".git")); !entities.IsNotExist(statErr) {
				t.Errorf("updateProject(objectsMode=%q, FallbackToGit=true) os.Lstat(.git) = %v, want IsNotExist", tc.objectsMode, statErr)
			}
		})
	}
}
