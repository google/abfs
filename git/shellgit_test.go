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

package git

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestParseFetch_SingleLine(t *testing.T) {
	require := require.New(t)

	fakeInput := "* 0000000000000000000000000000000000000000 5898b72344c8eb0e0e88b2419d775864be6bfa84 refs/tags/mirror-upstream"
	refs, err := parseFetchPorcelainOutput(strings.NewReader(fakeInput))
	require.NoError(err)
	require.Len(refs, 1)
	ref := refs[0]
	require.Equal("*", ref.StatusFlag)
	require.Equal("0000000000000000000000000000000000000000", ref.OldObjectId.String())
	require.Equal("5898b72344c8eb0e0e88b2419d775864be6bfa84", ref.NewObjectId.String())
	require.Equal("refs/tags/mirror-upstream", ref.LocalReference)
}

func TestParseFetch_SpaceFlag(t *testing.T) {
	require := require.New(t)

	fakeInput := "  0000000000000000000000000000000000000000 5898b72344c8eb0e0e88b2419d775864be6bfa84 refs/tags/mirror-upstream"
	refs, err := parseFetchPorcelainOutput(strings.NewReader(fakeInput))
	require.NoError(err)
	require.Len(refs, 1)
	ref := refs[0]
	require.Equal(" ", ref.StatusFlag)
	require.Equal("0000000000000000000000000000000000000000", ref.OldObjectId.String())
	require.Equal("5898b72344c8eb0e0e88b2419d775864be6bfa84", ref.NewObjectId.String())
	require.Equal("refs/tags/mirror-upstream", ref.LocalReference)
}

func TestParseFetch_MultipleLines(t *testing.T) {
	require := require.New(t)

	fakeInput := `  0000000000000000000000000000000000000000 5898b72344c8eb0e0e88b2419d775864be6bfa84 refs/tags/mirror-upstream
* 5898b72344c8eb0e0e88b2419d775864be6bfa84 dd464f319fb6e82f981e26fed3b76482f15bd746 refs/heads/release
- c3c8d20dc1b302a3ac16fe62c3302f1d0c5b6182 afc0e77b66b9e663e3d246f9e61d5ea8c91d131d refs/changes/91/210391/1
`
	refs, err := parseFetchPorcelainOutput(strings.NewReader(fakeInput))
	require.NoError(err)
	require.Len(refs, 3)
	require.Equal(&FetchedRef{
		StatusFlag:     " ",
		OldObjectId:    plumbing.ZeroHash,
		NewObjectId:    plumbing.NewHash("5898b72344c8eb0e0e88b2419d775864be6bfa84"),
		LocalReference: "refs/tags/mirror-upstream",
	}, refs[0])
	require.Equal(&FetchedRef{
		StatusFlag:     "*",
		OldObjectId:    plumbing.NewHash("5898b72344c8eb0e0e88b2419d775864be6bfa84"),
		NewObjectId:    plumbing.NewHash("dd464f319fb6e82f981e26fed3b76482f15bd746"),
		LocalReference: "refs/heads/release",
	}, refs[1])
	require.Equal(&FetchedRef{
		StatusFlag:     "-",
		OldObjectId:    plumbing.NewHash("c3c8d20dc1b302a3ac16fe62c3302f1d0c5b6182"),
		NewObjectId:    plumbing.NewHash("afc0e77b66b9e663e3d246f9e61d5ea8c91d131d"),
		LocalReference: "refs/changes/91/210391/1",
	}, refs[2])
}

func TestParseFetch_BadFormat(t *testing.T) {
	require := require.New(t)

	fakeInput := "badinput"
	_, err := parseFetchPorcelainOutput(strings.NewReader(fakeInput))
	require.Error(err)
}

func TestParseFetch_PartialLine(t *testing.T) {
	require := require.New(t)

	fakeInput := "* 0000000000000000000000000000000000000000"
	_, err := parseFetchPorcelainOutput(strings.NewReader(fakeInput))
	require.Error(err)
}

func TestParseLongListTree(t *testing.T) {
	require := require.New(t)

	// Test regular file
	line := "100644 blob e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 12345\tfoo/bar/baz.txt"
	ent, err := parseLongListTree(line)
	require.NoError(err)
	require.Equal("foo/bar/baz.txt", ent.Name)
	require.Equal(entities.FileModeRegular, ent.Mode)
	require.Equal(entities.EmptyFileHash, ent.Hash)
	require.Equal(int64(12345), ent.Size)

	// Test tree (directory) with size "-"
	line = "040000 tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904 -\tfoo/bar"
	ent, err = parseLongListTree(line)
	require.NoError(err)
	require.Equal("foo/bar", ent.Name)
	require.Equal(entities.FileModeDir, ent.Mode)
	require.Equal(entities.EmptyDirHash, ent.Hash)
	require.Equal(int64(0), ent.Size)

	// Test path with spaces
	line = "100755 blob e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 99\tfoo/bar/my file name.sh"
	ent, err = parseLongListTree(line)
	require.NoError(err)
	require.Equal("foo/bar/my file name.sh", ent.Name)
	require.Equal(entities.FileModeExecutable, ent.Mode)
	require.Equal(entities.EmptyFileHash, ent.Hash)
	require.Equal(int64(99), ent.Size)

	// Test bad format
	_, err = parseLongListTree("badformat")
	require.Error(err)

	// Test invalid hash
	_, err = parseLongListTree("100644 blob invalidhash 123\tfoo.txt")
	require.Error(err)

	// Test invalid mode
	_, err = parseLongListTree("999999 blob e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 123\tfoo.txt")
	require.Error(err)

	// Test invalid size
	_, err = parseLongListTree("100644 blob e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 badsize\tfoo.txt")
	require.Error(err)
}

func TestGitCloneBareWithWorktree(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	shgit := NewShellGit("")

	// Create a source repo
	srcDir := t.TempDir()
	_, err := shgit.runGitCommand(srcDir, "init")
	require.NoError(err)
	_, err = shgit.runGitCommand(srcDir, "config", "user.name", "Test User")
	require.NoError(err)
	_, err = shgit.runGitCommand(srcDir, "config", "user.email", "test@example.com")
	require.NoError(err)
	_, err = shgit.runGitCommand(srcDir, "commit", "--allow-empty", "-m", "initial commit")
	require.NoError(err)

	// Target bare gitDir and workTree in nested non-existent paths
	baseDir := t.TempDir()
	gitDir := filepath.Join(baseDir, "nested", "gitdir.git")
	workTree := filepath.Join(baseDir, "nested", "worktree")

	err = shgit.GitCloneBareWithWorktree(ctx, gitDir, workTree, srcDir, "origin", "HEAD")
	require.NoError(err)

	// Verify core.bare and core.worktree config
	bareVal, err := shgit.GetConfig(gitDir, "core.bare", "")
	require.NoError(err)
	require.Equal("false", bareVal)

	workTreeAbs, err := filepath.Abs(workTree)
	require.NoError(err)

	worktreeVal, err := shgit.GetConfig(gitDir, "core.worktree", "")
	require.NoError(err)
	require.Equal(workTreeAbs, worktreeVal)

	// Verify .git symlink in worktree points to gitDir relatively
	dotGitFile := filepath.Join(workTree, ".git")
	target, err := os.Readlink(dotGitFile)
	require.NoError(err)
	expectedRel, err := filepath.Rel(workTree, gitDir)
	require.NoError(err)
	require.Equal(expectedRel, target)

	// Verify git status runs cleanly in workTree
	statusOut, err := shgit.runGitCommand(workTree, "status", "--porcelain")
	require.NoError(err)
	require.Empty(strings.TrimSpace(statusOut))
}

func TestConfigWithNonGitConfigFileOrDir(t *testing.T) {
	require := require.New(t)
	shgit := NewShellGit("")

	t.Run("repo with config directory", func(t *testing.T) {
		repoDir := t.TempDir()
		_, err := shgit.runGitCommand(repoDir, "init")
		require.NoError(err)

		// Create a directory named "config" in repo root
		configDir := filepath.Join(repoDir, "config")
		require.NoError(os.Mkdir(configDir, 0755))
		require.NoError(os.WriteFile(filepath.Join(configDir, "something.txt"), []byte("data"), 0644))

		// AddConfig, GetConfig, GetAllConfigs should succeed using the git dir
		err = shgit.AddConfig(repoDir, "custom.testkey", "testval1")
		require.NoError(err)

		val, err := shgit.GetConfig(repoDir, "custom.testkey", "")
		require.NoError(err)
		require.Equal("testval1", val)

		vals, err := shgit.GetAllConfigs(repoDir, "custom.testkey")
		require.NoError(err)
		require.Equal([]string{"testval1"}, vals)
	})

	t.Run("repo with non-git regular config file", func(t *testing.T) {
		repoDir := t.TempDir()
		_, err := shgit.runGitCommand(repoDir, "init")
		require.NoError(err)

		// Create a regular file named "config" in repo root
		configFile := filepath.Join(repoDir, "config")
		require.NoError(os.WriteFile(configFile, []byte("NOT_A_GIT_CONFIG\n"), 0644))

		err = shgit.AddConfig(repoDir, "custom.filekey", "testval2")
		require.NoError(err)

		val, err := shgit.GetConfig(repoDir, "custom.filekey", "")
		require.NoError(err)
		require.Equal("testval2", val)

		// Ensure non-git config file was not overwritten or corrupted
		content, err := os.ReadFile(configFile)
		require.NoError(err)
		require.Equal("NOT_A_GIT_CONFIG\n", string(content))
	})

	t.Run("bare repo", func(t *testing.T) {
		bareDir := t.TempDir()
		_, err := shgit.runGitCommand(bareDir, "init", "--bare")
		require.NoError(err)

		err = shgit.AddConfig(bareDir, "custom.barekey", "bareval")
		require.NoError(err)

		val, err := shgit.GetConfig(bareDir, "custom.barekey", "")
		require.NoError(err)
		require.Equal("bareval", val)

		vals, err := shgit.GetAllConfigs(bareDir, "custom.barekey")
		require.NoError(err)
		require.Equal([]string{"bareval"}, vals)
	})
}

// lfsPointer returns the Git LFS pointer file for content.
func lfsPointer(content []byte) string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n",
		sha256.Sum256(content), len(content))
}

// commitLFSPointers creates a repository in repoDir with one commit per map,
// each writing the given pointers to the given paths, all tracked by LFS.
func commitLFSPointers(t *testing.T, shgit *ShellGit, repoDir string, commits ...map[string]string) {
	t.Helper()
	require := require.New(t)
	require.NoError(os.MkdirAll(repoDir, 0755))
	_, err := shgit.runGitCommand(repoDir, "init")
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("*.bin filter=lfs diff=lfs merge=lfs -text\n"), 0644))
	for _, pointers := range commits {
		for p, pointer := range pointers {
			require.NoError(os.MkdirAll(filepath.Join(repoDir, filepath.Dir(p)), 0755))
			require.NoError(os.WriteFile(filepath.Join(repoDir, p), []byte(pointer), 0644))
		}
		_, err = shgit.runGitCommand(repoDir, "add", ".")
		require.NoError(err)
		_, err = shgit.runGitCommand(repoDir, "-c", "user.name=Test User", "-c", "user.email=test@example.com",
			"commit", "-m", "set lfs pointers")
		require.NoError(err)
	}
}

// moveAndLink moves oldPath to newPath and puts a relative symlink to it at
// oldPath.
func moveAndLink(t *testing.T, oldPath, newPath string) {
	t.Helper()
	require := require.New(t)
	require.NoError(os.MkdirAll(filepath.Dir(newPath), 0755))
	require.NoError(os.Rename(oldPath, newPath))
	rel, err := filepath.Rel(filepath.Dir(oldPath), newPath)
	require.NoError(err)
	require.NoError(os.Symlink(rel, oldPath))
}

func TestInstallLFSFilters_UpdateIndexStoresPointer(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not installed")
	}
	// No global or system config may set the LFS filter for this test.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	tests := []struct {
		name        string
		linkGitDir  bool
		linkObjects bool
	}{
		{name: "git dir"},
		{name: "linked git dir", linkGitDir: true},
		{name: "repo layout", linkGitDir: true, linkObjects: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			ctx := t.Context()
			shgit := NewShellGit("")

			paths := []string{"big.bin", "sub/dir/nested.bin", "with space.bin"}
			oldPointers := make(map[string]string)
			newPointers := make(map[string]string)
			contents := make(map[string][]byte)
			for _, p := range paths {
				oldPointers[p] = lfsPointer(bytes.Repeat([]byte("old content of "+p+"\n"), 10000))
				contents[p] = bytes.Repeat([]byte("content of "+p+"\n"), 10000)
				newPointers[p] = lfsPointer(contents[p])
			}

			base := t.TempDir()
			repoDir := filepath.Join(base, "work")
			commitLFSPointers(t, shgit, repoDir, oldPointers, newPointers)

			if tt.linkGitDir {
				// A repo checkout links the project .git to a directory elsewhere.
				gitDir := filepath.Join(base, "projects", "work.git")
				moveAndLink(t, filepath.Join(repoDir, ".git"), gitDir)
				if tt.linkObjects {
					// The hooks and objects of that directory link to the
					// shared project objects directory.
					objDir := filepath.Join(base, "project-objects", "work.git")
					require.NoError(os.MkdirAll(filepath.Join(gitDir, "rr-cache"), 0755))
					for _, d := range []string{"hooks", "rr-cache", "objects"} {
						moveAndLink(t, filepath.Join(gitDir, d), filepath.Join(objDir, d))
					}
				}
			}

			// The git steps of the client LFS setup. Writing the content stands
			// in for setting the file to the LFS object in a mount.
			require.NoError(shgit.InstallLFSFilters(ctx, repoDir))
			for _, p := range paths {
				require.NoError(os.WriteFile(filepath.Join(repoDir, p), contents[p], 0644))
			}
			require.NoError(shgit.UpdateIndexFiles(ctx, repoDir, paths))
			require.NoError(shgit.InstallLFSHooks(repoDir))

			status, err := shgit.runGitCommand(repoDir, "status", "--porcelain")
			require.NoError(err)
			require.Empty(strings.TrimSpace(status))

			for _, p := range paths {
				headBlob, err := shgit.runGitCommand(repoDir, "rev-parse", "HEAD:"+p)
				require.NoError(err)
				indexBlob, err := shgit.runGitCommand(repoDir, "rev-parse", ":"+p)
				require.NoError(err)
				require.Equal(headBlob, indexBlob, p)
				indexContent, err := shgit.runGitCommand(repoDir, "cat-file", "blob", ":"+p)
				require.NoError(err)
				require.Equal(newPointers[p], indexContent, p)
			}

			clean, err := shgit.runGitCommand(repoDir, "config", "--local", "--get", "filter.lfs.clean")
			require.NoError(err)
			require.Equal("git-lfs clean -- %f", strings.TrimSpace(clean))
			require.FileExists(filepath.Join(repoDir, ".git", "hooks", "pre-push"))

			// A checkout downloads nothing: with an unreachable LFS server it
			// succeeds and writes the pointer files.
			_, err = shgit.runGitCommand(repoDir, "config", "lfs.url", "http://127.0.0.1:1/")
			require.NoError(err)
			_, err = shgit.runGitCommand(repoDir, "checkout", "-f", "HEAD~1")
			require.NoError(err)
			for _, p := range paths {
				got, err := os.ReadFile(filepath.Join(repoDir, p))
				require.NoError(err)
				require.Equal(oldPointers[p], string(got), p)
			}
		})
	}
}

func TestInstallLFSFilters_GlobalConfig(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not installed")
	}
	tests := []struct {
		name        string
		config      string
		wantInstall bool
		wantErr     bool
	}{
		{
			name: "filter set",
			config: "[filter \"lfs\"]\n" +
				"\tclean = git-lfs clean -- %f\n" +
				"\tsmudge = git-lfs smudge --skip -- %f\n" +
				"\tprocess = git-lfs filter-process --skip\n" +
				"\trequired = true\n",
		},
		{
			name:   "only process set",
			config: "[filter \"lfs\"]\n\tprocess = git-lfs filter-process --skip\n",
		},
		{
			name:        "empty clean",
			config:      "[filter \"lfs\"]\n\tclean =\n",
			wantInstall: true,
		},
		{
			name:    "broken config",
			config:  "[filter \"lfs\"\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
			shgit := NewShellGit("")
			repoDir := filepath.Join(t.TempDir(), "work")
			commitLFSPointers(t, shgit, repoDir, map[string]string{"big.bin": lfsPointer([]byte("lfs content\n"))})

			globalConfig := filepath.Join(t.TempDir(), "gitconfig")
			require.NoError(os.WriteFile(globalConfig, []byte(tt.config), 0644))
			t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)

			err := shgit.InstallLFSFilters(t.Context(), repoDir)
			if tt.wantErr {
				require.Error(err)
				require.NoError(os.WriteFile(globalConfig, nil, 0644))
			} else {
				require.NoError(err)
			}

			local, err := shgit.runGitCommand(repoDir, "config", "--local", "--list")
			require.NoError(err)
			if tt.wantInstall {
				require.Contains(local, "filter.lfs.clean=git-lfs clean -- %f")
			} else {
				require.NotContains(local, "filter.lfs")
			}
		})
	}
}

func TestUpdateIndexFiles_NoFiles(t *testing.T) {
	// Neither the git binary nor the repository exists, so running anything
	// would fail.
	shgit := NewShellGit(filepath.Join(t.TempDir(), "no-git"))
	require.NoError(t, shgit.UpdateIndexFiles(t.Context(), filepath.Join(t.TempDir(), "no-repo"), nil))
	require.NoError(t, shgit.UpdateIndexFiles(t.Context(), filepath.Join(t.TempDir(), "no-repo"), []string{}))
}
