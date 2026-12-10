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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLFSConfigEndpoint(t *testing.T) {
	shgit := NewShellGit("")
	repo := t.TempDir()
	_, err := shgit.runGitCommand(repo, "init", "--bare")
	require.NoError(t, err)

	included := filepath.Join(t.TempDir(), "included")
	require.NoError(t, os.WriteFile(included, []byte("[lfs]\n\turl = https://included.example.com\n"), 0644))

	tests := []struct {
		name      string
		config    string
		want      string
		wantNamed bool
	}{
		{
			name:      "lfs.url wins over remote lfsurl",
			config:    "[remote \"origin\"]\n\tlfsurl = https://remote.example.com\n[lfs]\n\turl = https://lfs.example.com\n",
			want:      "https://lfs.example.com",
			wantNamed: true,
		},
		{
			name:      "remote lfsurl alone",
			config:    "[remote \"origin\"]\n\tlfsurl = https://remote.example.com\n",
			want:      "https://remote.example.com",
			wantNamed: true,
		},
		{
			name:   "include is not followed",
			config: "[include]\n\tpath = " + included + "\n",
		},
		{
			name:      "last lfs.url wins",
			config:    "[lfs]\n\turl = https://first.example.com\n[lfs]\n\turl = https://last.example.com\n",
			want:      "https://last.example.com",
			wantNamed: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), ".lfsconfig")
			require.NoError(t, os.WriteFile(file, []byte(tt.config), 0644))
			blob, err := shgit.runGitCommand(repo, "hash-object", "-w", file)
			require.NoError(t, err)

			endpoint, named := shgit.LFSConfigEndpoint(repo, "origin", strings.TrimSpace(blob))
			require.Equal(t, tt.want, endpoint)
			require.Equal(t, tt.wantNamed, named)
		})
	}
}
