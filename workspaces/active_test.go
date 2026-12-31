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

package workspaces

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/abfs/shared/bindcas"
)

type setupEmptyCASFS struct {
	bindcas.CASFS
}

func (s *setupEmptyCASFS) SetExcluded(string, bool) error { return nil }

func (s *setupEmptyCASFS) CreateGitObjects(parent, name string) error {
	return os.MkdirAll(filepath.Join(parent, name), 0755)
}

func TestSetupEmptyGitRepos_WritesABFSInitializedMarker(t *testing.T) {
	root := t.TempDir()
	casfs := &setupEmptyCASFS{}

	if err := SetupEmptyGitRepos(casfs, root, "fuchsia", "fuchsia/.git", "fuchsia/.git/objects"); err != nil {
		t.Fatalf("SetupEmptyGitRepos failed: %v", err)
	}

	marker := filepath.Join(root, "fuchsia", ".git", ".abfs_initialized")
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("expected %s to exist: %v", marker, err)
	}
	if string(data) != "true\n" {
		t.Fatalf("unexpected marker content: %q", string(data))
	}
}
