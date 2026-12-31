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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeRepoConfig(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0644))
}

func TestUserRepoConfigPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REPO_CONFIG_DIR", dir)
	p, err := userRepoConfigPath()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, ".repoconfig", "config"), p)

	home := t.TempDir()
	t.Setenv("REPO_CONFIG_DIR", "")
	t.Setenv("HOME", home)
	p, err = userRepoConfigPath()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".repoconfig", "config"), p)
}

func TestLookupRepoConfig(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("REPO_CONFIG_DIR", userDir)
	writeRepoConfig(t, filepath.Join(userDir, ".repoconfig", "config"), "[alias]\n\tss = sync -s\n\tsh = sync --head\n")

	repoRoot := t.TempDir()
	writeRepoConfig(t, checkoutRepoConfigPath(repoRoot), "[alias]\n\tss = sync -s -j 4\n")

	// Checkout config takes precedence over user config.
	v, ok := lookupRepoConfig(repoRoot, "alias.ss")
	require.True(t, ok)
	require.Equal(t, "sync -s -j 4", v)

	// Falls back to user config.
	v, ok = lookupRepoConfig(repoRoot, "alias.sh")
	require.True(t, ok)
	require.Equal(t, "sync --head", v)

	// Outside a checkout, only the user config is used.
	v, ok = lookupRepoConfig("", "alias.ss")
	require.True(t, ok)
	require.Equal(t, "sync -s", v)

	_, ok = lookupRepoConfig(repoRoot, "alias.missing")
	require.False(t, ok)

	// Missing config files are ignored.
	t.Setenv("REPO_CONFIG_DIR", t.TempDir())
	_, ok = lookupRepoConfig(t.TempDir(), "alias.ss")
	require.False(t, ok)
}
