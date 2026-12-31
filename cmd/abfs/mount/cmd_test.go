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

package mount

import (
	"reflect"
	"testing"

	"github.com/spf13/pflag"

	"github.com/google/abfs/cmd/abfs/ws"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
)

func TestMountBranchScenarios(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	testHash := "0123456789abcdef0123456789abcdef01234567"

	tests := []struct {
		name           string
		args           []string
		manifestBranch string
		wantOpts       ws.MountRepoOpts
	}{
		{
			name: "default_main",
			args: []string{"/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "main",
			},
		},
		{
			name: "smart_sync",
			args: []string{"-s", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "main",
				SmartSync:  boolPtr(true),
			},
		},
		{
			name: "smart_tag",
			args: []string{"-t", "build-tag-123", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "main",
				SmartTag:   "build-tag-123",
			},
		},
		{
			name: "short_branch_flag",
			args: []string{"-b", "android16-release", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "android16-release",
			},
		},
		{
			name: "long_branch_flag_with_smart_sync",
			args: []string{"--branch", "custom-branch", "--smart-sync", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "custom-branch",
				SmartSync:  boolPtr(true),
			},
		},
		{
			name: "manifest_file",
			args: []string{"-f", "/tmp/default.xml", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint:   "/tmp/ws",
				Branch:       "main",
				ManifestFile: "/tmp/default.xml",
			},
		},
		{
			name: "manifest_hash_tmp_ws",
			args: []string{"-h", testHash, "--tmp-ws", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				MountPoint:   "/tmp/ws",
				TempWS:       true,
				Branch:       "main",
				ManifestHash: entities.NewHash(testHash),
			},
		},
		{
			name: "named_ws_groups_fallback_to_git",
			args: []string{"--ws", "my-ws", "-g", "group1,group2", "--fallback-to-git", "/tmp/ws"},
			wantOpts: ws.MountRepoOpts{
				WSName:        "my-ws",
				MountPoint:    "/tmp/ws",
				Branch:        "main",
				Groups:        []string{"group1", "group2"},
				FallbackToGit: true,
			},
		},
		{
			name:           "config_manifest_branch_master",
			args:           []string{"-s", "/tmp/ws"},
			manifestBranch: "master",
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "master",
				SmartSync:  boolPtr(true),
			},
		},
		{
			name:           "explicit_branch_overrides_config",
			args:           []string{"-b", "main", "/tmp/ws"},
			manifestBranch: "master",
			wantOpts: ws.MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "main",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCmd(nil)
			if tc.manifestBranch != "" {
				c.ConfigProvider = &cmd.ConfigProvider{
					Config: &instance.Config{
						ManifestBranch: tc.manifestBranch,
					},
				}
			}
			fl := pflag.NewFlagSet("mount", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			if err := fl.Parse(tc.args); err != nil {
				t.Fatalf("fl.Parse(%v) failed: %v", tc.args, err)
			}
			c.mountPoint = fl.Arg(0)

			gotOpts := c.workspaceMountOpts()
			if !reflect.DeepEqual(gotOpts, tc.wantOpts) {
				t.Errorf("workspaceMountOpts() with args %v = %+v, want %+v", tc.args, gotOpts, tc.wantOpts)
			}
		})
	}
}
