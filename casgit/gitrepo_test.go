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

import "testing"

func TestSetRemoteURL(t *testing.T) {
	tests := []struct {
		name        string
		remoteURL   string
		wantServer  string
		wantProject string
		wantErr     bool
	}{
		{
			name:        "https qualified host",
			remoteURL:   "https://fuchsia.googlesource.com/fuchsia",
			wantServer:  "fuchsia.googlesource.com",
			wantProject: "fuchsia",
		},
		{
			name:      "local path rejected",
			remoteURL: "/local/path/repo",
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := NewGitRepo(nil, "", "", "")
			err := repo.setRemoteURL(tc.remoteURL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("setRemoteURL(%q) = nil, want error", tc.remoteURL)
				}
				return
			}
			if err != nil {
				t.Fatalf("setRemoteURL(%q) unexpected error: %v", tc.remoteURL, err)
			}
			if repo.Server() != tc.wantServer {
				t.Errorf("Server() = %q, want %q", repo.Server(), tc.wantServer)
			}
			if repo.Project() != tc.wantProject {
				t.Errorf("Project() = %q, want %q", repo.Project(), tc.wantProject)
			}
		})
	}
}
