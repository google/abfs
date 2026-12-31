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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestParseRevListOutput_Empty(t *testing.T) {
	require := require.New(t)
	r, err := parseRevListObjectsOutput(strings.NewReader(""))
	require.NoError(err)
	require.Empty(r.Blobs)
	require.Empty(r.Objects)
}

func TestParseRevListOutput_AllObjects(t *testing.T) {
	require := require.New(t)
	hash1 := entities.NewHash("5898b72344c8eb0e0e88b2419d775864be6bfa84")
	hash2 := entities.NewHash("dd464f319fb6e82f981e26fed3b76482f15bd746")
	hash3 := entities.NewHash("c3c8d20dc1b302a3ac16fe62c3302f1d0c5b6182")
	fakeInput := fmt.Sprintf("%s\n%s\n%s\n", hash1, hash2, hash3)
	r, err := parseRevListObjectsOutput(strings.NewReader(fakeInput))
	require.NoError(err)
	require.Empty(r.Blobs)
	require.Equal([]entities.Hash{hash1, hash2, hash3}, r.Objects)
}

func TestParseRevListOutput_AllBlobs(t *testing.T) {
	require := require.New(t)
	hash1 := entities.NewHash("5898b72344c8eb0e0e88b2419d775864be6bfa84")
	hash2 := entities.NewHash("dd464f319fb6e82f981e26fed3b76482f15bd746")
	hash3 := entities.NewHash("c3c8d20dc1b302a3ac16fe62c3302f1d0c5b6182")
	fakeInput := fmt.Sprintf("~%s\n~%s\n~%s\n", hash1, hash2, hash3)
	r, err := parseRevListObjectsOutput(strings.NewReader(fakeInput))
	require.NoError(err)
	require.Empty(r.Objects)
	require.Equal([]entities.Hash{hash1, hash2, hash3}, r.Blobs)
}

func TestParseRevListOutput_Mix(t *testing.T) {
	require := require.New(t)
	hash1 := entities.NewHash("5898b72344c8eb0e0e88b2419d775864be6bfa84")
	hash2 := entities.NewHash("dd464f319fb6e82f981e26fed3b76482f15bd746")
	hash3 := entities.NewHash("c3c8d20dc1b302a3ac16fe62c3302f1d0c5b6182")
	fakeInput := fmt.Sprintf("%s\n~%s\n%s\n", hash1, hash2, hash3)
	r, err := parseRevListObjectsOutput(strings.NewReader(fakeInput))
	require.NoError(err)
	require.Equal([]entities.Hash{hash1, hash3}, r.Objects)
	require.Equal([]entities.Hash{hash2}, r.Blobs)
}

func TestBuildRevListStdin(t *testing.T) {
	h1 := entities.NewHash("5898b72344c8eb0e0e88b2419d775864be6bfa84")
	h2 := entities.NewHash("dd464f319fb6e82f981e26fed3b76482f15bd746")
	require.Equal(t, "", buildRevListStdin(nil, nil))
	require.Equal(t, h1.String(), buildRevListStdin([]entities.Hash{h1}, nil))
	require.Equal(t, "^"+h2.String(), buildRevListStdin(nil, []entities.Hash{h2}))
	require.Equal(t, h1.String()+"\n^"+h2.String(), buildRevListStdin([]entities.Hash{h1}, []entities.Hash{h2}))
	require.Equal(t, h1.String()+"\n"+h2.String()+"\n^"+h1.String()+"\n^"+h2.String(),
		buildRevListStdin([]entities.Hash{h1, h2}, []entities.Hash{h1, h2}))
}

func TestRevListReachesLimit(t *testing.T) {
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

	runGit("", "init", "--bare")
	blob := runGit("hello\n", "hash-object", "-w", "--stdin")
	tree := runGit("100644 blob "+blob+"\ta.txt\n", "mktree")
	c1 := entities.NewHash(runGit("", "commit-tree", tree, "-m", "c1"))
	c2 := entities.NewHash(runGit("", "commit-tree", tree, "-p", c1.String(), "-m", "c2"))
	c3 := entities.NewHash(runGit("", "commit-tree", tree, "-p", c2.String(), "-m", "c3"))

	sg := &ShellGit{BinPath: "/usr/bin/git"}

	_, err := sg.RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{c1}, 0)
	require.Error(t, err)
	_, err = sg.RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{c1}, -1)
	require.Error(t, err)

	reached, err := sg.RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{c1}, 10)
	require.NoError(t, err)
	require.False(t, reached)

	reached, err = sg.RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{c1}, 2)
	require.NoError(t, err)
	require.True(t, reached)

	reached, err = sg.RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{c1}, 1)
	require.NoError(t, err)
	require.True(t, reached)

	reached, err = sg.RevListReachesLimit(repoPath, []entities.Hash{c1}, []entities.Hash{c3}, 1)
	require.NoError(t, err)
	require.False(t, reached)

	missing := entities.NewHash(strings.Repeat("f", 40))
	_, err = sg.RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{missing}, 10)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bad object")

	badGit := filepath.Join(t.TempDir(), "bad_git")
	require.NoError(t, os.WriteFile(badGit, []byte("#!/bin/sh\ncat >/dev/null\necho not-a-number\n"), 0755))
	_, err = (&ShellGit{BinPath: badGit}).RevListReachesLimit(repoPath, []entities.Hash{c3}, nil, 10)
	require.ErrorIs(t, err, strconv.ErrSyntax)
	require.ErrorContains(t, err, "not-a-number")

	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("ARGS_FILE", argsFile)
	recGit := filepath.Join(t.TempDir(), "rec_git")
	require.NoError(t, os.WriteFile(recGit, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >\"$ARGS_FILE\"\ncat >/dev/null\necho 0\n"), 0755))
	reached, err = (&ShellGit{BinPath: recGit}).RevListReachesLimit(repoPath, []entities.Hash{c3}, []entities.Hash{c1}, 7)
	require.NoError(t, err)
	require.False(t, reached)
	gotArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Equal(t, "rev-list --count --max-count=7 --stdin", strings.TrimSpace(string(gotArgs)))
}
