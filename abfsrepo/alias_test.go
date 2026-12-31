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
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShellSplit(t *testing.T) {
	tests := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{in: "", want: nil},
		{in: "  ", want: nil},
		{in: "-s", want: []string{"-s"}},
		{in: "-s  -j 8", want: []string{"-s", "-j", "8"}},
		{in: `-t 'my tag'`, want: []string{"-t", "my tag"}},
		{in: `-t "my tag"`, want: []string{"-t", "my tag"}},
		{in: `-t my\ tag`, want: []string{"-t", "my tag"}},
		{in: `"a\"b" 'a\b'`, want: []string{`a"b`, `a\b`}},
		{in: `a""b ''`, want: []string{"ab", ""}},
		{in: `'unterminated`, wantErr: true},
		{in: `trailing\`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, err := shellSplit(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestSplitAlias(t *testing.T) {
	name, args, err := SplitAlias("  sync -s -t 'a b'  ")
	require.NoError(t, err)
	require.Equal(t, "sync", name)
	require.Equal(t, []string{"-s", "-t", "a b"}, args)

	name, args, err = SplitAlias("sync")
	require.NoError(t, err)
	require.Equal(t, "sync", name)
	require.Empty(t, args)

	_, _, err = SplitAlias("   ")
	require.Error(t, err)
}

func TestLookupAlias(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("REPO_CONFIG_DIR", userDir)
	writeRepoConfig(t, filepath.Join(userDir, ".repoconfig", "config"), "[alias]\n\tss = sync -s\n")

	v, ok := LookupAlias("", "ss")
	require.True(t, ok)
	require.Equal(t, "sync -s", v)

	_, ok = LookupAlias("", "missing")
	require.False(t, ok)
}
