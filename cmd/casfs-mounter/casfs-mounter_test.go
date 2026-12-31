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
	"os"
	"path/filepath"
	"testing"

	"github.com/google/abfs/cas/cas/cachelayout"
	"github.com/stretchr/testify/require"
)

func TestScratchSuffix(t *testing.T) {
	cases := []struct {
		index int
		want  string
	}{
		{0, "a"},
		{1, "b"},
		{25, "z"},
		{26, "aa"},
		{27, "ab"},
		{51, "az"},
		{52, "ba"},
		{701, "zz"},
		{702, "aaa"},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, scratchSuffix(tc.index), "index=%d", tc.index)
	}

	seen := make(map[string]int, 1000)
	for i := 0; i < 1000; i++ {
		s := scratchSuffix(i)
		require.NotEmpty(t, s)
		for _, ch := range s {
			require.True(t, ch >= 'a' && ch <= 'z', "non-lowercase-alpha char %q in %q", ch, s)
		}
		prev, dup := seen[s]
		require.False(t, dup, "duplicate suffix %q at %d and %d", s, prev, i)
		seen[s] = i
	}
}

func TestAllocScratchBeyond26(t *testing.T) {
	require := require.New(t)
	cacheDir := t.TempDir()
	require.NoError(os.MkdirAll(filepath.Join(cacheDir, cachelayout.ScratchDir), 0755))

	const total = 30
	allocated := make([]string, total)
	for i := range total {
		name, err := allocScratch(cacheDir)
		require.NoError(err)
		allocated[i] = name
	}

	require.Equal("abfs_mnt_a", allocated[0])
	require.Equal("abfs_mnt_z", allocated[25])
	require.Equal("abfs_mnt_aa", allocated[26])
	require.Equal("abfs_mnt_ad", allocated[29])

	// Tombstoning an earlier slot frees it for immediate reuse.
	_, err := cachelayout.TombstoneScratchInstance(cacheDir, "abfs_mnt_b")
	require.NoError(err)

	reused, err := allocScratch(cacheDir)
	require.NoError(err)
	require.Equal("abfs_mnt_b", reused)
}
