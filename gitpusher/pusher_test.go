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

package gitpusher

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/fastgit"
	shellgit "github.com/google/abfs/git"
	"github.com/google/abfs/shared/entities"
)

func TestRefreshRefObjects_RetryOnBadObject(t *testing.T) {
	tempDir := t.TempDir()

	// Create a fake git executable
	fakeGitPath := filepath.Join(tempDir, "fake_git")
	fakeGitScript := `#!/bin/bash
# Log calls
echo "$@" >> ` + filepath.Join(tempDir, "git_calls.log") + `

if [[ "$1" == "show-ref" ]]; then
	echo "1234567890abcdef1234567890abcdef12345678 refs/heads/main"
	exit 0
fi

if [[ "$*" == *"rev-list"* ]]; then
	# Read stdin if --stdin is present
	if [[ "$*" == *"--stdin"* ]]; then
		stdin_content=$(cat)
		echo "STDIN: $stdin_content" >> ` + filepath.Join(tempDir, "git_calls.log") + `
		if [[ "$stdin_content" == *"^"* ]]; then
			echo "fatal: bad object fake_sha" >&2
			exit 128
		fi
	fi
	echo "abcdef1234567890abcdef1234567890abcdef12"
	exit 0
fi

exit 0
`
	err := os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755)
	require.NoError(t, err)

	repoPath := filepath.Join(tempDir, "repo.git")
	err = os.MkdirAll(repoPath, 0755)
	require.NoError(t, err)

	pushedRefsFile := filepath.Join(repoPath, "pushed-refs")
	// Create pushed-refs with a hash that will be used as exclusion
	err = os.WriteFile(pushedRefsFile, []byte("9876543210fedcba9876543210fedcba98765432 refs/heads/main\n"), 0644)
	require.NoError(t, err)

	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: pushedRefsFile,
		shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
		config: &ProjectConfig{
			Server:  "example.com",
			Project: "repo",
		},
	}

	err = p.refreshRefObjects()
	require.NoError(t, err)

	// Verify pushed-refs was deleted
	_, err = os.Stat(pushedRefsFile)
	require.True(t, os.IsNotExist(err), "pushed-refs file should have been deleted")

	// Verify git calls
	calls, err := os.ReadFile(filepath.Join(tempDir, "git_calls.log"))
	require.NoError(t, err)
	callsStr := string(calls)

	// Should have called rev-list twice
	require.Equal(t, 2, strings.Count(callsStr, "rev-list"))
	// First call should have had exclusion in stdin
	require.Contains(t, callsStr, "STDIN: 1234567890abcdef1234567890abcdef12345678\n^9876543210fedcba9876543210fedcba98765432")
}

func TestRefreshRefObjects_RetryOnBadObject_Failure(t *testing.T) {
	tempDir := t.TempDir()

	// Create a fake git executable that always fails on rev-list
	fakeGitPath := filepath.Join(tempDir, "fake_git")
	fakeGitScript := `#!/bin/bash
# Log calls
echo "$@" >> ` + filepath.Join(tempDir, "git_calls.log") + `

if [[ "$1" == "show-ref" ]]; then
	echo "1234567890abcdef1234567890abcdef12345678 refs/heads/main"
	exit 0
fi

if [[ "$*" == *"rev-list"* ]]; then
	echo "fatal: bad object fake_sha" >&2
	exit 128
fi

exit 0
`
	err := os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755)
	require.NoError(t, err)

	repoPath := filepath.Join(tempDir, "repo.git")
	err = os.MkdirAll(repoPath, 0755)
	require.NoError(t, err)

	pushedRefsFile := filepath.Join(repoPath, "pushed-refs")
	err = os.WriteFile(pushedRefsFile, []byte("9876543210fedcba9876543210fedcba98765432 refs/heads/main\n"), 0644)
	require.NoError(t, err)

	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: pushedRefsFile,
		shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
		config: &ProjectConfig{
			Server:  "example.com",
			Project: "repo",
		},
	}

	err = p.refreshRefObjects()
	require.Error(t, err)
	require.Contains(t, err.Error(), "error waiting on `git rev-list`")

	// Verify git calls
	calls, err := os.ReadFile(filepath.Join(tempDir, "git_calls.log"))
	require.NoError(t, err)
	callsStr := string(calls)

	// Should have called rev-list twice before giving up
	require.Equal(t, 2, strings.Count(callsStr, "rev-list"))
}

type fakeCASStore struct {
	entities.CASStore
	mu         sync.Mutex
	objects    map[entities.Hash][]byte
	mapResults map[entities.Hash][]entities.Hash
	mapCalls   map[entities.Hash]int
	mapErrFn   func(entities.Hash) error
}

func (f *fakeCASStore) PutObject(ctx context.Context, key entities.Hash, content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = content
	return nil
}

func (f *fakeCASStore) MapResults(ctx context.Context, from entities.Hash) ([]entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mapCalls == nil {
		f.mapCalls = make(map[entities.Hash]int)
	}
	f.mapCalls[from]++
	if f.mapErrFn != nil {
		if err := f.mapErrFn(from); err != nil {
			return nil, err
		}
	}
	return f.mapResults[from], nil
}

func (f *fakeCASStore) mapCallCount(from entities.Hash) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mapCalls[from]
}

func (f *fakeCASStore) GetRefs(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error) {
	return []entities.Hash{entities.ZeroHash}, nil
}

func TestDeepTreeForTree(t *testing.T) {
	t.Run("NormalTree", func(t *testing.T) {
		tempDir := t.TempDir()

		// Create a fake git executable
		fakeGitPath := filepath.Join(tempDir, "fake_git")
		fakeGitScript := `#!/bin/bash
if [[ "$1" == "ls-tree" ]]; then
	# Output some fake ls-tree entries separated by NUL byte
	printf "100644 blob e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 12345\tfoo/bar/baz.txt\0"
	printf "040000 tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904 -\tfoo/bar\0"
	exit 0
fi
exit 0
`
		err := os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755)
		require.NoError(t, err)

		repoPath := filepath.Join(tempDir, "repo.git")
		err = os.MkdirAll(repoPath, 0755)
		require.NoError(t, err)

		store := &fakeCASStore{objects: make(map[entities.Hash][]byte)}
		p := &pusher{
			dirPath:     repoPath,
			shgit:       &shellgit.ShellGit{BinPath: fakeGitPath},
			store:       store,
			deepTreeMap: make(map[entities.Hash]entities.Hash),
		}

		treeHash := entities.NewHash("abcdef1234567890abcdef1234567890abcdef12")
		entries, err := p.deepTreeForTree(context.Background(), treeHash)
		require.NoError(t, err)

		require.Len(t, entries, 4)
		require.Equal(t, "", entries[0].Name)
		require.Equal(t, entities.FileModeDir, entries[0].Mode)
		require.Equal(t, treeHash, entries[0].Hash)

		require.Equal(t, "foo", entries[1].Name)
		require.Equal(t, entities.FileModeDir, entries[1].Mode)

		require.Equal(t, "bar", entries[2].Name)
		require.Equal(t, entities.FileModeDir, entries[2].Mode)

		require.Equal(t, "baz.txt", entries[3].Name)
		require.Equal(t, entities.FileModeRegular, entries[3].Mode)
		require.Equal(t, int64(12345), entries[3].Size)
	})

	t.Run("ThresholdedTree", func(t *testing.T) {
		tempDir := t.TempDir()

		// Create a fake git executable that generates more than 1000 entries
		fakeGitPath := filepath.Join(tempDir, "fake_git")
		fakeGitScript := `#!/bin/bash
if [[ "$1" == "ls-tree" ]]; then
	# We want foo/bar/file_i.txt to exceed 1000 entries
	i=1
	while [ $i -le 1005 ]; do
		printf "100644 blob e69de29bb2d1d6434b8b29ae775ad8c2e48c5391 12345\tfoo/bar/file_$i.txt\0"
		i=$((i+1))
	done
	printf "040000 tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904 -\tfoo/bar\0"
	exit 0
fi
exit 0
`
		err := os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755)
		require.NoError(t, err)

		repoPath := filepath.Join(tempDir, "repo.git")
		err = os.MkdirAll(repoPath, 0755)
		require.NoError(t, err)

		store := &fakeCASStore{objects: make(map[entities.Hash][]byte)}
		p := &pusher{
			dirPath:     repoPath,
			shgit:       &shellgit.ShellGit{BinPath: fakeGitPath},
			store:       store,
			deepTreeMap: make(map[entities.Hash]entities.Hash),
		}

		treeHash := entities.NewHash("abcdef1234567890abcdef1234567890abcdef12")
		entries, err := p.deepTreeForTree(context.Background(), treeHash)
		require.NoError(t, err)

		// The root entries should contain foo/bar which is thresholded (FileModeDeepTree)
		// and has the deep tree hash.
		require.Len(t, entries, 3)
		require.Equal(t, "", entries[0].Name)
		require.Equal(t, entities.FileModeDir, entries[0].Mode)

		require.Equal(t, "foo", entries[1].Name)
		require.Equal(t, entities.FileModeDir, entries[1].Mode)

		require.Equal(t, "bar", entries[2].Name)
		require.Equal(t, entities.FileModeDeepTree, entries[2].Mode)

		// The stored objects map should contain the sub-DeepTree object
		require.Len(t, store.objects, 1)

		// Let's assert that the hash matches the entries[2].Hash
		require.Contains(t, store.objects, entries[2].Hash)
	})
}

func TestPusherInit_WithNegativeRefspecs(t *testing.T) {
	tempDir := t.TempDir()
	repoPath := filepath.Join(tempDir, "repo.git")

	// Pre-create repo with negative refspec in config
	err := ensureGitRepo(repoPath)
	require.NoError(t, err)

	configContent := `[core]
	repositoryformatversion = 0
	filemode = true
	bare = true
[remote "origin"]
	url = https://example.com/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
	fetch = ^refs/changes/*/meta
	fetch = ^refs/changes/*/robot-comments
	fetch = ^refs/cache-automerge/*
`
	err = os.WriteFile(filepath.Join(repoPath, "config"), []byte(configContent), 0644)
	require.NoError(t, err)

	mockRemote := new(MockRemoteProvider)
	mockRemote.On("GetRefs", mock.Anything, "example.com", "repo", []string{binding.PacksRefs}).Return([]entities.Hash{entities.ZeroHash}, nil).Maybe()
	mockRemote.On("GetObject", mock.Anything, entities.ZeroHash).Return(nil, entities.ErrNotExist).Maybe()

	store := &fakeCASStore{
		objects: make(map[entities.Hash][]byte),
	}
	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: filepath.Join(repoPath, "pushed-refs"),
		shgit:          &shellgit.ShellGit{BinPath: "/usr/bin/git"},
		abfsClient:     mockRemote,
		store:          store,
		config: &ProjectConfig{
			Server:  "example.com",
			Project: "repo",
			FetchConfig: FetchConfig{
				FetchRefSpecs: []string{
					"+refs/heads/*:refs/remotes/origin/*",
					"^refs/changes/*/meta",
					"^refs/changes/*/robot-comments",
					"^refs/cache-automerge/*",
				},
				PackingStrategy: binding.PackingStrategyCommits,
			},
		},
		remoteName: "origin",
	}

	err = p.init()
	require.NoError(t, err)
	require.Equal(t, PushStateInitialized, p.state)
}

// Shorthands for the table tests of helper object selection.
type (
	refMap     = map[string]entities.Hash
	commitRefs = map[entities.Hash]string
)

func testHash(digit string) entities.Hash {
	return entities.NewHash(strings.Repeat(digit, 40))
}

func TestChangedBranchTips(t *testing.T) {
	c1, c2 := testHash("1"), testHash("2")
	const main, dev, change, tag = "refs/heads/main", "refs/heads/dev", "refs/changes/01/1/1", "refs/tags/t1"
	tests := []struct {
		name                string
		pushedRefs, newRefs refMap
		want                commitRefs
	}{
		{"unchanged", refMap{main: c1}, refMap{main: c1}, commitRefs{}},
		{"new branch at a pushed commit", refMap{main: c1}, refMap{main: c1, dev: c1}, commitRefs{c1: dev}},
		{"deleted branch", refMap{main: c1, dev: c2}, refMap{main: c1}, commitRefs{}},
		{"only other refs move", refMap{main: c1}, refMap{main: c1, change: c2, tag: c2}, commitRefs{}},
		{"branch moves with a change ref", refMap{main: c1}, refMap{main: c2, change: c2}, commitRefs{c2: main}},
		{"branch moves to a pushed change ref", refMap{main: c1, change: c2}, refMap{main: c2, change: c2}, commitRefs{c2: main}},
		{"branch moves to a pushed tag", refMap{main: c1, tag: c2}, refMap{main: c2, tag: c2}, commitRefs{c2: main}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, changedBranchTips(tc.pushedRefs, tc.newRefs))
		})
	}
}

func TestDefaultBranchTips(t *testing.T) {
	c1, c2, c3 := testHash("1"), testHash("2"), testHash("3")
	const dev, main, config = "refs/heads/dev", "refs/heads/main", "refs/meta/config"
	refs := refMap{dev: c1, main: c2, config: c3}
	tests := []struct {
		name       string
		refs       refMap
		headTarget string
		want       commitRefs
	}{
		{"HEAD is another branch", refs, dev, commitRefs{c1: dev, c2: main}},
		{"HEAD is main", refs, main, commitRefs{c2: main}},
		{"no HEAD", refs, "", commitRefs{c2: main}},
		{"HEAD not a branch", refs, config, commitRefs{c2: main}},
		{"no default branch", refMap{dev: c1}, main, commitRefs{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, defaultBranchTips(tc.refs, tc.headTarget))
		})
	}
}

func TestSaveTreeHelperObjects_Wiring(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
	t.Setenv("GIT_CONFIG_VALUE_0", "all")

	runGit := func(t *testing.T, dir, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", append([]string{"--git-dir=" + dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_AUTHOR_DATE=1700000000 +0000",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_COMMITTER_DATE=1700000000 +0000",
		)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}

	reqHashes := func(t *testing.T, tree entities.Hash) (entities.Hash, entities.Hash) {
		t.Helper()
		dt := &binding.DeepTreeRequest{Version: binding.CurrentDeepTreeRequestVersion, Tree: tree}
		require.NoError(t, dt.Encode())
		dm := &binding.DigestMapRequest{Version: binding.CurrentDigestMapRequestVersion, Tree: tree}
		require.NoError(t, dm.Encode())
		return dt.Hash, dm.Hash
	}

	newRepo := func(t *testing.T) (repoPath string, c1, c2, c3, t2 entities.Hash) {
		t.Helper()
		repoPath = filepath.Join(t.TempDir(), "repo.git")
		require.NoError(t, os.MkdirAll(repoPath, 0755))
		runGit(t, repoPath, "", "init", "--bare")
		b1 := runGit(t, repoPath, "hello\n", "hash-object", "-w", "--stdin")
		t1 := runGit(t, repoPath, "100644 blob "+b1+"\ta.txt\n", "mktree")
		c1 = entities.NewHash(runGit(t, repoPath, "", "commit-tree", t1, "-m", "c1"))
		b2 := runGit(t, repoPath, "world\n", "hash-object", "-w", "--stdin")
		t2Hex := runGit(t, repoPath, "100644 blob "+b1+"\ta.txt\n100644 blob "+b2+"\tb.txt\n", "mktree")
		t2 = entities.NewHash(t2Hex)
		c2 = entities.NewHash(runGit(t, repoPath, "", "commit-tree", t2Hex, "-p", c1.String(), "-m", "c2"))
		c3 = entities.NewHash(runGit(t, repoPath, "", "commit-tree", t2Hex, "-p", c1.String(), "-m", "c3-same-tree"))
		return repoPath, c1, c2, c3, t2
	}

	newTestPusher := func(t *testing.T, repoPath string) (*pusher, *fakeCASStore, *MockRemoteProvider) {
		t.Helper()
		repo, err := fastgit.Open(repoPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = repo.Close() })
		store := &fakeCASStore{
			objects:    make(map[entities.Hash][]byte),
			mapResults: make(map[entities.Hash][]entities.Hash),
		}
		mockRemote := new(MockRemoteProvider)
		p := &pusher{
			dirPath:        repoPath,
			pushedRefsFile: filepath.Join(repoPath, "pushed-refs"),
			shgit:          &shellgit.ShellGit{BinPath: "/usr/bin/git"},
			store:          store,
			abfsClient:     mockRemote,
			deepTreeMap:    make(map[entities.Hash]entities.Hash),
			objAccesser:    &dagSyncObjectAccessor{repo: repo},
			config:         &ProjectConfig{Server: "example.com", Project: "repo"},
		}
		return p, store, mockRemote
	}

	t.Run("fast_forward_to_pushed_change_ref_excludes_old_objects_and_saves_helpers", func(t *testing.T) {
		repoPath, c1, c2, _, t2 := newRepo(t)
		runGit(t, repoPath, "", "update-ref", "refs/heads/main", c2.String())
		runGit(t, repoPath, "", "update-ref", "refs/changes/01/1/1", c2.String())

		p, store, mockRemote := newTestPusher(t, repoPath)
		p.startupHelpersDone = true // isolate changedBranchTips path
		require.NoError(t, writePushedRefs(p.pushedRefsFile, refMap{
			"refs/heads/main":     c1,
			"refs/changes/01/1/1": c2,
		}))

		require.NoError(t, p.doRefreshRefObjects())
		require.Empty(t, p.newBlobs, "RevListObjects should exclude blobs already pushed via change ref")
		require.Empty(t, p.newObjects, "RevListObjects should exclude objects already pushed via change ref")
		require.Equal(t, commitRefs{c2: "refs/heads/main"}, p.newCommits)

		dtReq, dmReq := reqHashes(t, t2)
		mockRemote.On("AddMapResult", mock.Anything, dtReq, mock.Anything).Return(nil).Once()
		mockRemote.On("AddMapResult", mock.Anything, dmReq, mock.Anything).Return(nil).Once()

		require.NoError(t, p.saveTreeHelperObjects(t.Context()))
		mockRemote.AssertExpectations(t)
		require.Equal(t, 1, store.mapCallCount(dtReq))
		require.Equal(t, 1, store.mapCallCount(dmReq))
		require.Contains(t, store.objects, dtReq)
		require.Contains(t, store.objects, dmReq)
	})

	t.Run("startup_check_runs_once_on_no_ref_change_using_headTarget", func(t *testing.T) {
		repoPath, _, c2, _, t2 := newRepo(t)
		runGit(t, repoPath, "", "update-ref", "refs/heads/dev", c2.String())

		p, store, mockRemote := newTestPusher(t, repoPath)
		p.headTarget = "refs/heads/dev"
		require.NoError(t, writePushedRefs(p.pushedRefsFile, refMap{"refs/heads/dev": c2}))

		require.NoError(t, p.doRefreshRefObjects())
		require.Empty(t, p.newCommits)

		dtReq, dmReq := reqHashes(t, t2)
		mockRemote.On("AddMapResult", mock.Anything, dtReq, mock.Anything).Return(nil).Once()
		mockRemote.On("AddMapResult", mock.Anything, dmReq, mock.Anything).Return(nil).Once()

		require.NoError(t, p.saveTreeHelperObjects(t.Context()))
		require.True(t, p.startupHelpersDone)
		require.Equal(t, 1, store.mapCallCount(dtReq))
		require.Equal(t, 1, store.mapCallCount(dmReq))

		// Second call with no ref changes should not re-run the startup check.
		require.NoError(t, p.saveTreeHelperObjects(t.Context()))
		mockRemote.AssertExpectations(t)
		require.Equal(t, 1, store.mapCallCount(dtReq))
		require.Equal(t, 1, store.mapCallCount(dmReq))
	})

	t.Run("deduplicates_shared_tree_across_commits", func(t *testing.T) {
		repoPath, _, c2, c3, t2 := newRepo(t)
		runGit(t, repoPath, "", "update-ref", "refs/heads/dev", c2.String())
		runGit(t, repoPath, "", "update-ref", "refs/heads/main", c3.String())

		p, store, mockRemote := newTestPusher(t, repoPath)
		p.headTarget = "refs/heads/dev"
		p.newRefs = refMap{"refs/heads/dev": c2, "refs/heads/main": c3}

		dtReq, dmReq := reqHashes(t, t2)
		mockRemote.On("AddMapResult", mock.Anything, dtReq, mock.Anything).Return(nil).Once()
		mockRemote.On("AddMapResult", mock.Anything, dmReq, mock.Anything).Return(nil).Once()

		require.NoError(t, p.saveTreeHelperObjects(t.Context()))
		mockRemote.AssertExpectations(t)
		require.Equal(t, 1, store.mapCallCount(dtReq))
		require.Equal(t, 1, store.mapCallCount(dmReq))
	})

	t.Run("startup_check_bounded_retry_on_error", func(t *testing.T) {
		repoPath, _, c2, _, t2 := newRepo(t)
		runGit(t, repoPath, "", "update-ref", "refs/heads/main", c2.String())

		// Transient error recovers on second attempt and then stops.
		p, store, mockRemote := newTestPusher(t, repoPath)
		p.newRefs = refMap{"refs/heads/main": c2}
		failOnce := true
		store.mapErrFn = func(entities.Hash) error {
			if failOnce {
				failOnce = false
				return errors.New("transient bigtable error")
			}
			return nil
		}
		dtReq, dmReq := reqHashes(t, t2)
		mockRemote.On("AddMapResult", mock.Anything, dtReq, mock.Anything).Return(nil).Once()
		mockRemote.On("AddMapResult", mock.Anything, dmReq, mock.Anything).Return(nil).Once()

		require.Error(t, p.saveTreeHelperObjects(t.Context()))
		require.False(t, p.startupHelpersDone)
		require.NoError(t, p.saveTreeHelperObjects(t.Context()))
		require.True(t, p.startupHelpersDone)
		require.NoError(t, p.saveTreeHelperObjects(t.Context()))
		mockRemote.AssertExpectations(t)

		// Persistent error stops after maxStartupHelperAttempts so later pushes succeed.
		p2, store2, _ := newTestPusher(t, repoPath)
		p2.newRefs = refMap{"refs/heads/main": c2}
		store2.mapErrFn = func(entities.Hash) error { return errors.New("persistent error") }
		for range maxStartupHelperAttempts {
			require.Error(t, p2.saveTreeHelperObjects(t.Context()))
			require.False(t, p2.startupHelpersDone)
		}
		require.NoError(t, p2.saveTreeHelperObjects(t.Context()))
	})
}

func TestSyncSymRefs_ClearsHeadTargetWhenDetached(t *testing.T) {
	tempDir := t.TempDir()
	modeFile := filepath.Join(tempDir, "mode")
	fakeGitPath := filepath.Join(tempDir, "fake_git")
	fakeGitScript := `#!/bin/bash
if [[ "$1" == "ls-remote" ]]; then
	if [[ "$(cat ` + modeFile + `)" == "attached" ]]; then
		printf "ref: refs/heads/dev\tHEAD\n"
	fi
	printf "1234567890abcdef1234567890abcdef12345678\tHEAD\n"
	exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755))
	require.NoError(t, os.WriteFile(modeFile, []byte("attached"), 0644))

	mockRemote := new(MockRemoteProvider)
	mockRemote.On("GetRefs", mock.Anything, "example.com", "repo", []string{"HEAD"}).Return([]entities.Hash{entities.ZeroHash}, nil)
	mockRemote.On("PutObject", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockRemote.On("PutRefs", mock.Anything, "example.com", "repo", mock.Anything).Return(nil)

	p := &pusher{
		shgit:      &shellgit.ShellGit{BinPath: fakeGitPath},
		abfsClient: mockRemote,
		config:     &ProjectConfig{Server: "example.com", Project: "repo", URL: "https://example.com/repo.git"},
	}

	require.NoError(t, p.syncSymRefs(t.Context()))
	require.Equal(t, "refs/heads/dev", p.headTarget)

	require.NoError(t, os.WriteFile(modeFile, []byte("detached"), 0644))
	require.NoError(t, p.syncSymRefs(t.Context()))
	require.Empty(t, p.headTarget)
}

func TestScopedExcludedHashes(t *testing.T) {
	cMainOld, cMainNew := testHash("1"), testHash("2")
	cOtherBranch := testHash("3")
	cOldChange, cPS1, cPS2 := testHash("4"), testHash("5"), testHash("6")
	cTagOld, cTagNew := testHash("7"), testHash("8")
	cMeta, cNewPS1 := testHash("9"), testHash("a")
	cTooOldPS, cCutoffPS, cLatestPS := testHash("b"), testHash("c"), testHash("d")

	pushed := refMap{
		"refs/heads/main":     cMainOld,
		"refs/heads/release":  cOtherBranch,
		"refs/heads/dup":      cOtherBranch,
		"refs/changes/99/9/1": cOldChange,
		"refs/changes/01/1/1": cPS1,
		"refs/changes/03/3/1": cTooOldPS,
		"refs/changes/03/3/2": cCutoffPS,
		"refs/tags/v1":        cTagOld,
	}
	next := refMap{
		"refs/heads/main":        cMainNew,
		"refs/heads/release":     cOtherBranch,
		"refs/heads/dup":         cOtherBranch,
		"refs/changes/99/9/1":    cOldChange,
		"refs/changes/01/1/1":    cPS1,
		"refs/changes/01/1/2":    cPS2,
		"refs/changes/99/9/meta": cMeta,
		"refs/changes/02/2/1":    cNewPS1,
		"refs/changes/03/3/1002": cLatestPS,
		"refs/tags/v1":           cTagNew,
	}

	got := scopedExcludedHashes(pushed, next)
	require.ElementsMatch(t, []entities.Hash{cMainOld, cOtherBranch, cPS1, cCutoffPS, cTagOld}, got)
}

func TestRefreshRefObjects_SkipsRevListWhenNoNewHashes(t *testing.T) {
	tempDir := t.TempDir()
	callsFile := filepath.Join(tempDir, "git_calls.log")
	fakeGitPath := filepath.Join(tempDir, "fake_git")
	fakeGitScript := `#!/bin/bash
echo "$@" >> ` + callsFile + `
if [[ "$1" == "show-ref" ]]; then
	echo "1111111111111111111111111111111111111111 refs/heads/main"
	echo "1111111111111111111111111111111111111111 refs/tags/alias"
	exit 0
fi
if [[ "$*" == *"rev-list"* ]]; then
	echo "rev-list should not be called" >&2
	exit 1
fi
exit 0
`
	require.NoError(t, os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755))

	repoPath := filepath.Join(tempDir, "repo.git")
	require.NoError(t, os.MkdirAll(repoPath, 0755))
	pushedRefsFile := filepath.Join(repoPath, "pushed-refs")
	require.NoError(t, writePushedRefs(pushedRefsFile, refMap{
		"refs/heads/main":    testHash("1"),
		"refs/heads/deleted": testHash("2"),
	}))

	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: pushedRefsFile,
		shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
		config:         &ProjectConfig{Server: "example.com", Project: "repo"},
	}

	require.NoError(t, p.refreshRefObjects())
	require.Empty(t, p.newBlobs)
	require.Empty(t, p.newObjects)
	calls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	require.NotContains(t, string(calls), "rev-list")
}

func TestRefreshRefObjects_ScopedProbeThreshold(t *testing.T) {
	tests := []struct {
		name             string
		probeCount       int
		wantFullExcludes bool
	}{
		{"below_limit_keeps_scoped", scopedExcludeMaxCommits - 1, false},
		{"at_limit_falls_back", scopedExcludeMaxCommits, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			callsFile := filepath.Join(tempDir, "git_calls.log")
			fakeGitPath := filepath.Join(tempDir, "fake_git")
			fakeGitScript := `#!/bin/bash
if [[ "$1" == "show-ref" ]]; then
	echo "2222222222222222222222222222222222222222 refs/heads/main"
	echo "3333333333333333333333333333333333333333 refs/changes/99/9/1"
	exit 0
fi
if [[ "$1" == "rev-list" ]]; then
	stdin_content=$(cat)
	if [[ "$*" == *"--count"* ]]; then
		echo "PROBE: $(echo "$stdin_content" | sort | tr '\n' ' ')" >> "` + callsFile + `"
		echo "` + strconv.Itoa(tc.probeCount) + `"
		exit 0
	fi
	echo "OBJECTS: $(echo "$stdin_content" | sort | tr '\n' ' ')" >> "` + callsFile + `"
	echo "2222222222222222222222222222222222222222"
	exit 0
fi
exit 0
`
			require.NoError(t, os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755))

			repoPath := filepath.Join(tempDir, "repo.git")
			require.NoError(t, os.MkdirAll(repoPath, 0755))
			pushedRefsPath := filepath.Join(repoPath, "pushed-refs")
			require.NoError(t, writePushedRefs(pushedRefsPath, refMap{
				"refs/heads/main":     testHash("1"),
				"refs/changes/99/9/1": testHash("3"),
			}))

			p := &pusher{
				dirPath:        repoPath,
				pushedRefsFile: pushedRefsPath,
				shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
				config:         &ProjectConfig{Server: "example.com", Project: "repo"},
			}

			require.NoError(t, p.refreshRefObjects())
			calls, err := os.ReadFile(callsFile)
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
			require.Len(t, lines, 2)
			require.True(t, strings.HasPrefix(lines[0], "PROBE:"))
			require.Contains(t, lines[0], "^"+testHash("1").String())
			require.NotContains(t, lines[0], "^"+testHash("3").String())
			require.True(t, strings.HasPrefix(lines[1], "OBJECTS:"))
			require.Contains(t, lines[1], "^"+testHash("1").String())
			if tc.wantFullExcludes {
				require.Contains(t, lines[1], "^"+testHash("3").String())
			} else {
				require.NotContains(t, lines[1], "^"+testHash("3").String())
			}
		})
	}
}

func TestRefreshRefObjects_ScopedProbeErrors(t *testing.T) {
	t.Run("bad_object_deletes_pushed_refs_and_retries", func(t *testing.T) {
		tempDir := t.TempDir()
		callsFile := filepath.Join(tempDir, "git_calls.log")
		fakeGitPath := filepath.Join(tempDir, "fake_git")
		fakeGitScript := `#!/bin/bash
if [[ "$1" == "show-ref" ]]; then
	echo "2222222222222222222222222222222222222222 refs/heads/main"
	echo "3333333333333333333333333333333333333333 refs/changes/99/9/1"
	exit 0
fi
if [[ "$1" == "rev-list" ]]; then
	stdin_content=$(cat)
	if [[ "$*" == *"--count"* ]]; then
		echo "PROBE" >> "` + callsFile + `"
		echo "fatal: bad object 1111111111111111111111111111111111111111" >&2
		exit 128
	fi
	echo "OBJECTS: $(echo "$stdin_content" | tr '\n' ' ')" >> "` + callsFile + `"
	echo "2222222222222222222222222222222222222222"
	exit 0
fi
exit 0
`
		require.NoError(t, os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755))
		repoPath := filepath.Join(tempDir, "repo.git")
		require.NoError(t, os.MkdirAll(repoPath, 0755))
		pushedRefsPath := filepath.Join(repoPath, "pushed-refs")
		require.NoError(t, writePushedRefs(pushedRefsPath, refMap{
			"refs/heads/main":     testHash("1"),
			"refs/changes/99/9/1": testHash("3"),
		}))

		p := &pusher{
			dirPath:        repoPath,
			pushedRefsFile: pushedRefsPath,
			shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
			config:         &ProjectConfig{Server: "example.com", Project: "repo"},
		}
		require.NoError(t, p.refreshRefObjects())
		_, err := os.Stat(pushedRefsPath)
		require.True(t, os.IsNotExist(err))
		calls, err := os.ReadFile(callsFile)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
		require.Len(t, lines, 2)
		require.Equal(t, "PROBE", lines[0])
		require.True(t, strings.HasPrefix(lines[1], "OBJECTS:"))
		require.Contains(t, lines[1], testHash("2").String())
		require.Contains(t, lines[1], testHash("3").String())
		require.NotContains(t, lines[1], "^")
	})

	t.Run("other_error_fails_fast_preserving_pushed_refs", func(t *testing.T) {
		tempDir := t.TempDir()
		callsFile := filepath.Join(tempDir, "git_calls.log")
		fakeGitPath := filepath.Join(tempDir, "fake_git")
		fakeGitScript := `#!/bin/bash
if [[ "$1" == "show-ref" ]]; then
	echo "2222222222222222222222222222222222222222 refs/heads/main"
	echo "3333333333333333333333333333333333333333 refs/changes/99/9/1"
	exit 0
fi
if [[ "$1" == "rev-list" ]]; then
	cat >/dev/null
	if [[ "$*" == *"--count"* ]]; then
		echo "PROBE" >> "` + callsFile + `"
		echo "fatal: corrupt repository" >&2
		exit 128
	fi
	echo "OBJECTS" >> "` + callsFile + `"
	exit 1
fi
exit 0
`
		require.NoError(t, os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755))
		repoPath := filepath.Join(tempDir, "repo.git")
		require.NoError(t, os.MkdirAll(repoPath, 0755))
		pushedRefsPath := filepath.Join(repoPath, "pushed-refs")
		require.NoError(t, writePushedRefs(pushedRefsPath, refMap{
			"refs/heads/main":     testHash("1"),
			"refs/changes/99/9/1": testHash("3"),
		}))

		p := &pusher{
			dirPath:        repoPath,
			pushedRefsFile: pushedRefsPath,
			shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
			config:         &ProjectConfig{Server: "example.com", Project: "repo"},
		}
		require.ErrorContains(t, p.refreshRefObjects(), "corrupt repository")
		_, err := os.Stat(pushedRefsPath)
		require.NoError(t, err)
		calls, err := os.ReadFile(callsFile)
		require.NoError(t, err)
		require.Equal(t, "PROBE", strings.TrimSpace(string(calls)))
	})
}

func TestRefreshRefObjects_EmptyScopedFallsBackWithoutProbe(t *testing.T) {
	tempDir := t.TempDir()
	callsFile := filepath.Join(tempDir, "git_calls.log")
	fakeGitPath := filepath.Join(tempDir, "fake_git")
	fakeGitScript := `#!/bin/bash
if [[ "$1" == "show-ref" ]]; then
	echo "1111111111111111111111111111111111111111 refs/changes/99/9/1"
	echo "2222222222222222222222222222222222222222 refs/tags/new"
	exit 0
fi
if [[ "$1" == "rev-list" ]]; then
	stdin_content=$(cat)
	echo "CALL: $* | $(echo "$stdin_content" | sort | tr '\n' ' ')" >> ` + callsFile + `
	echo "2222222222222222222222222222222222222222"
	exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(fakeGitPath, []byte(fakeGitScript), 0755))

	repoPath := filepath.Join(tempDir, "repo.git")
	require.NoError(t, os.MkdirAll(repoPath, 0755))
	pushedRefsFile := filepath.Join(repoPath, "pushed-refs")
	require.NoError(t, writePushedRefs(pushedRefsFile, refMap{
		"refs/changes/99/9/1": testHash("1"),
	}))

	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: pushedRefsFile,
		shgit:          &shellgit.ShellGit{BinPath: fakeGitPath},
		config:         &ProjectConfig{Server: "example.com", Project: "repo"},
	}

	require.NoError(t, p.refreshRefObjects())
	calls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	callsStr := string(calls)
	require.Equal(t, 1, strings.Count(callsStr, "CALL:"))
	require.NotContains(t, callsStr, "--count")
	require.Contains(t, callsStr, "^"+testHash("1").String())
}

func TestRefreshRefObjects_ScopedEquivalenceOnRealRepo(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
	t.Setenv("GIT_CONFIG_VALUE_0", "all")

	repoPath := filepath.Join(t.TempDir(), "repo.git")
	runGit := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", append([]string{"--git-dir=" + repoPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_AUTHOR_DATE=1700000000 +0000",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_COMMITTER_DATE=1700000000 +0000",
		)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	mkCommit := func(content, name, parent string) entities.Hash {
		t.Helper()
		b := runGit(content, "hash-object", "-w", "--stdin")
		tr := runGit("100644 blob "+b+"\t"+name+"\n", "mktree")
		args := []string{"commit-tree", tr, "-m", name}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		return entities.NewHash(runGit("", args...))
	}

	require.NoError(t, os.MkdirAll(repoPath, 0755))
	runGit("", "init", "--bare")

	cBase := mkCommit("base\n", "a.txt", "")
	cMainNext := mkCommit("main2\n", "a.txt", cBase.String())
	cChange1 := mkCommit("cl1\n", "a.txt", cBase.String())
	cOrphanPS1 := mkCommit("orphan1\n", "o.txt", "")
	cOrphanPS2 := mkCommit("orphan2\n", "o.txt", cOrphanPS1.String())
	cForceOld := mkCommit("force-old\n", "f.txt", cBase.String())
	cForce := mkCommit("force\n", "f.txt", cBase.String())
	cUnrelatedChange := mkCommit("unrelated-old-change\n", "u.txt", cBase.String())
	tagObj := entities.NewHash(runGit(
		"object "+cBase.String()+"\ntype commit\ntag v1\ntagger t <t@t> 1700000000 +0000\n\nv1\n",
		"mktag",
	))

	pushed := refMap{
		"refs/heads/main":     cBase,
		"refs/heads/force":    cForceOld,
		"refs/changes/10/1/1": cOrphanPS1,
		// Excluded from scopedExcludedHashes so len(scoped) < len(oldHashes) and the probe runs.
		"refs/changes/99/9/1": cUnrelatedChange,
	}
	next := refMap{
		"refs/heads/main":     cMainNext,
		"refs/heads/force":    cForce,
		"refs/changes/10/1/1": cOrphanPS1,
		"refs/changes/10/1/2": cOrphanPS2,
		"refs/changes/20/2/1": cChange1,
		"refs/changes/99/9/1": cUnrelatedChange,
		"refs/tags/v1":        tagObj,
	}
	for ref, h := range next {
		runGit("", "update-ref", ref, h.String())
	}

	pushedRefsFile := filepath.Join(repoPath, "pushed-refs")
	require.NoError(t, writePushedRefs(pushedRefsFile, pushed))

	// Verify buffered write round-trips cleanly.
	roundTrip, err := readPushedRefs(pushedRefsFile)
	require.NoError(t, err)
	require.Equal(t, pushed, roundTrip)

	sg := &shellgit.ShellGit{BinPath: "/usr/bin/git"}
	p := &pusher{
		dirPath:        repoPath,
		pushedRefsFile: pushedRefsFile,
		shgit:          sg,
		config:         &ProjectConfig{Server: "example.com", Project: "repo"},
	}
	require.NoError(t, p.refreshRefObjects())

	// Compare against full oldHashes baseline.
	fullRev, err := sg.RevListObjects(
		repoPath,
		[]entities.Hash{cMainNext, cForce, cOrphanPS2, cChange1, tagObj},
		[]entities.Hash{cBase, cForceOld, cOrphanPS1, cUnrelatedChange},
	)
	require.NoError(t, err)
	require.ElementsMatch(t, fullRev.Blobs, p.newBlobs)
	require.ElementsMatch(t, fullRev.Objects, p.newObjects)
	require.Contains(t, p.newObjects, tagObj)
}
