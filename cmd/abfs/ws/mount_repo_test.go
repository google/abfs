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

package ws

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/abfsrepo"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/user"
)

func TestMountRepoPinnedDisablesDefaultSmartSync(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	pinnedHash := entities.NewHash("33f60dc34f0b8ba7ab3a258be104597f8ec5e1ab")

	tests := []struct {
		name          string
		authType      instance.AuthType
		opts          MountRepoOpts
		wantSmartSync *bool
		wantInitArgs  []string
	}{
		{
			name: "branch mount leaves smart sync unset for default resolution",
			opts: MountRepoOpts{
				MountPoint: "/mnt/ws",
				Branch:     "main",
			},
			wantSmartSync: nil,
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
			},
		},
		{
			name:     "gcpsa auth disables smart sync by default on branch mount",
			authType: instance.AuthTypeGCPSA,
			opts: MountRepoOpts{
				MountPoint: "/mnt/ws",
				Branch:     "main",
			},
			wantSmartSync: boolPtr(false),
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"--no-smart-sync",
			},
		},
		{
			name:     "gcpsa auth honors explicit -s",
			authType: instance.AuthTypeGCPSA,
			opts: MountRepoOpts{
				MountPoint: "/mnt/ws",
				Branch:     "main",
				SmartSync:  boolPtr(true),
			},
			wantSmartSync: boolPtr(true),
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"--smart-sync",
			},
		},
		{
			name:     "gcpsa auth with smart-tag leaves smart sync unset",
			authType: instance.AuthTypeGCPSA,
			opts: MountRepoOpts{
				MountPoint: "/mnt/ws",
				Branch:     "main",
				SmartTag:   "release-tag",
			},
			wantSmartSync: nil,
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
			},
		},
		{
			name: "pinned manifest hash disables smart sync by default",
			opts: MountRepoOpts{
				MountPoint:   "/mnt/ws",
				ManifestHash: pinnedHash,
			},
			wantSmartSync: boolPtr(false),
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"-m", "/mnt/ws/.repo/pinned.xml",
				"--no-smart-sync",
			},
		},
		{
			name: "pinned manifest file disables smart sync by default",
			opts: MountRepoOpts{
				MountPoint:   "/mnt/ws",
				ManifestFile: "/tmp/pinned.xml",
			},
			wantSmartSync: boolPtr(false),
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"-m", "/mnt/ws/.repo/pinned.xml",
				"--no-smart-sync",
			},
		},
		{
			name: "pinned manifest file honors explicit -s",
			opts: MountRepoOpts{
				MountPoint:   "/mnt/ws",
				ManifestFile: "/tmp/pinned.xml",
				SmartSync:    boolPtr(true),
			},
			wantSmartSync: boolPtr(true),
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"-m", "/mnt/ws/.repo/pinned.xml",
				"--smart-sync",
			},
		},
		{
			name: "pinned manifest file with smart-tag leaves smart sync unset",
			opts: MountRepoOpts{
				MountPoint:   "/mnt/ws",
				ManifestFile: "/tmp/pinned.xml",
				SmartTag:     "release-tag",
			},
			wantSmartSync: nil,
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"-m", "/mnt/ws/.repo/pinned.xml",
			},
		},
		{
			name: "branch mount with --no-smart-sync persists to repo init",
			opts: MountRepoOpts{
				MountPoint: "/mnt/ws",
				Branch:     "main",
				SmartSync:  boolPtr(false),
			},
			wantSmartSync: boolPtr(false),
			wantInitArgs: []string{
				"repo", "init", "https://example.googlesource.com/platform/manifest",
				"-b", "main",
				"--no-smart-sync",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &mountRepoCmd{
				wsCmd: &wsCmd{
					ConfigProvider: &cmd.ConfigProvider{
						Config: &instance.Config{
							ManifestScheme:      "https",
							ManifestServer:      "example.googlesource.com",
							ManifestProjectName: "platform/manifest",
							AuthType:            tc.authType,
						},
					},
				},
				MountRepoOpts: tc.opts,
			}
			require.Equal(t, tc.wantSmartSync, c.effectiveSmartSync())
			require.Equal(t, tc.wantInitArgs, c.repoInitArgs())
		})
	}
}

func TestMountRepoBranchFlag(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	tests := []struct {
		name          string
		args          []string
		wantBranch    string
		wantSmartSync *bool
	}{
		{
			name:       "default_main",
			args:       []string{"--tmp-ws", "/tmp/ws"},
			wantBranch: "main",
		},
		{
			name:          "smart_sync",
			args:          []string{"--ws", "my-ws", "-s", "/tmp/ws"},
			wantBranch:    "main",
			wantSmartSync: boolPtr(true),
		},
		{
			name:       "short_branch_flag",
			args:       []string{"--tmp-ws", "-b", "android16-release", "/tmp/ws"},
			wantBranch: "android16-release",
		},
		{
			name:       "long_branch_flag",
			args:       []string{"--tmp-ws", "--branch", "custom-branch", "/tmp/ws"},
			wantBranch: "custom-branch",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newMountRepoCmd(&wsCmd{})
			fl := pflag.NewFlagSet("mount-repo", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			if err := fl.Parse(tc.args); err != nil {
				t.Fatalf("fl.Parse(%v) failed: %v", tc.args, err)
			}
			if got := c.effectiveBranch(); got != tc.wantBranch {
				t.Errorf("effectiveBranch() after Parse(%v) = %q, want %q", tc.args, got, tc.wantBranch)
			}
			require.Equal(t, tc.wantSmartSync, c.SmartSync)
		})
	}
}

func TestNewMountRepoCmd_DefaultsBranch(t *testing.T) {
	tests := []struct {
		name       string
		opts       MountRepoOpts
		wantBranch string
	}{
		{
			name: "empty_branch_defaults_to_main",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
				TempWS:     true,
			},
			wantBranch: DefaultBranch,
		},
		{
			name: "explicit_branch_preserved",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
				TempWS:     true,
				Branch:     "android16-release",
			},
			wantBranch: "android16-release",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := NewMountRepoCmd(nil, tc.opts)
			if got := c.effectiveBranch(); got != tc.wantBranch {
				t.Errorf("NewMountRepoCmd(nil, %+v).effectiveBranch() = %q, want %q", tc.opts, got, tc.wantBranch)
			}
		})
	}
}

func TestMountRepo_RepoInitArgs(t *testing.T) {
	cfg := &instance.Config{
		ManifestScheme:      "https",
		ManifestServer:      "android.googlesource.com",
		ManifestProjectName: "platform/manifest",
	}
	testHash := entities.NewHash("0123456789abcdef0123456789abcdef01234567")

	tests := []struct {
		name           string
		opts           MountRepoOpts
		manifestBranch string
		wantArgs       []string
	}{
		{
			name: "default_main",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-b", "main",
			},
		},
		{
			name:           "config_manifest_branch_master",
			manifestBranch: "master",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-b", "master",
			},
		},
		{
			name:           "explicit_branch_overrides_config",
			manifestBranch: "master",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "main",
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-b", "main",
			},
		},
		{
			name: "custom_branch",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
				Branch:     "android16-release",
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-b", "android16-release",
			},
		},
		{
			name: "groups",
			opts: MountRepoOpts{
				MountPoint: "/tmp/ws",
				Groups:     []string{"group1", "group2"},
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-g", "group1,group2",
				"-b", "main",
			},
		},
		{
			name: "manifest_file",
			opts: MountRepoOpts{
				MountPoint:   "/tmp/ws",
				ManifestFile: "/tmp/default.xml",
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-b", "main",
				"-m", "/tmp/ws/.repo/pinned.xml",
				"--no-smart-sync",
			},
		},
		{
			name: "manifest_hash_and_fallback_to_git",
			opts: MountRepoOpts{
				MountPoint:    "/tmp/ws",
				ManifestHash:  testHash,
				FallbackToGit: true,
			},
			wantArgs: []string{
				"repo", "init", "https://android.googlesource.com/platform/manifest",
				"-b", "main",
				"-m", "/tmp/ws/.repo/pinned.xml",
				"--no-smart-sync",
				"--fallback-to-git",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testCfg := *cfg
			if tc.manifestBranch != "" {
				testCfg.ManifestBranch = tc.manifestBranch
			}
			c := NewMountRepoCmd(nil, tc.opts)
			c.ConfigProvider = &cmd.ConfigProvider{
				Config: &testCfg,
			}
			gotArgs := c.repoInitArgs()
			if !slices.Equal(gotArgs, tc.wantArgs) {
				t.Errorf("repoInitArgs() with opts %+v = %v, want %v", tc.opts, gotArgs, tc.wantArgs)
			}
		})
	}
}

func TestNativeRepoInit_SmartSyncDefaultConfig(t *testing.T) {
	old := abfsrepo.SmartSyncByDefault
	abfsrepo.SmartSyncByDefault = true
	t.Cleanup(func() { abfsrepo.SmartSyncByDefault = old })

	boolPtr := func(b bool) *bool { return &b }
	pinnedHash := entities.NewHash("33f60dc34f0b8ba7ab3a258be104597f8ec5e1ab")

	gitBin, err := exec.LookPath("git")
	require.NoError(t, err)

	binDir := t.TempDir()
	require.NoError(t, os.Symlink(gitBin, filepath.Join(binDir, "git")))
	fakeRepo := filepath.Join(binDir, "repo")
	require.NoError(t, os.WriteFile(fakeRepo, []byte("#!/bin/sh\nexit 0\n"), 0755))
	t.Setenv("PATH", binDir)

	tests := []struct {
		name                   string
		authType               instance.AuthType
		opts                   MountRepoOpts
		wantSmartSyncDefault   string
		expectSmartSyncDefault bool
	}{
		{
			name:                   "branch mount sets repo.smartsyncdefault=explicit",
			opts:                   MountRepoOpts{Branch: "main"},
			wantSmartSyncDefault:   "explicit",
			expectSmartSyncDefault: true,
		},
		{
			name:                   "branch mount with --no-smart-sync still sets checkout fallback",
			opts:                   MountRepoOpts{Branch: "main", SmartSync: boolPtr(false)},
			wantSmartSyncDefault:   "explicit",
			expectSmartSyncDefault: true,
		},
		{
			name:                   "pinned manifest hash omits repo.smartsyncdefault",
			opts:                   MountRepoOpts{ManifestHash: pinnedHash},
			expectSmartSyncDefault: false,
		},
		{
			name:                   "pinned manifest file omits repo.smartsyncdefault",
			opts:                   MountRepoOpts{ManifestFile: "/tmp/pinned.xml"},
			expectSmartSyncDefault: false,
		},
		{
			name:                   "gcpsa auth omits repo.smartsyncdefault",
			authType:               instance.AuthTypeGCPSA,
			opts:                   MountRepoOpts{Branch: "main"},
			expectSmartSyncDefault: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mntDir := t.TempDir()
			manifestGitDir := filepath.Join(mntDir, ".repo", "manifests.git")
			require.NoError(t, os.MkdirAll(manifestGitDir, 0755))
			manifestCfg := filepath.Join(manifestGitDir, "config")
			require.NoError(t, os.WriteFile(manifestCfg, nil, 0644))

			opts := tc.opts
			opts.MountPoint = mntDir
			c := &mountRepoCmd{
				wsCmd: &wsCmd{
					ConfigProvider: &cmd.ConfigProvider{
						Config: &instance.Config{
							ManifestScheme:            "https",
							ManifestServer:            "example.googlesource.com",
							ManifestProjectName:       "platform/manifest",
							AuthType:                  tc.authType,
							RepoNativeRepoIntegration: true,
						},
					},
				},
				MountRepoOpts: opts,
			}

			require.NoError(t, c.nativeRepoInit(t.Context(), "https://example.googlesource.com/platform/manifest"))

			out, err := exec.Command(gitBin, "config", "-f", manifestCfg, "repo.smartsyncdefault").Output()
			if tc.expectSmartSyncDefault {
				require.NoError(t, err)
				require.Equal(t, tc.wantSmartSyncDefault, strings.TrimSpace(string(out)))
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestParseRepoVersion(t *testing.T) {
	tests := []struct {
		output          string
		want            repoVersion
		wantOK          bool
		wantHasFeatures bool
	}{
		{"repo version v2.74\n       (from https://gerrit.googlesource.com/git-repo)\n", repoVersion{2, 74, 0}, true, true},
		{"repo version v2.74.1\n", repoVersion{2, 74, 1}, true, true},
		{"repo version 2.74\n", repoVersion{2, 74, 0}, true, true},
		{"repo version v2.73.1\n", repoVersion{2, 73, 1}, true, false},
		{"repo version v2.74-4-gabcdef1\n", repoVersion{}, false, false},
		{"<repo not installed>\nrepo launcher version 2.75\n", repoVersion{}, false, false},
		{"repo version unknown\n", repoVersion{}, false, false},
		{"", repoVersion{}, false, false},
	}
	for _, tc := range tests {
		got, ok := parseRepoVersion(tc.output)
		require.Equal(t, tc.wantOK, ok, "output=%q", tc.output)
		require.Equal(t, tc.want, got, "output=%q", tc.output)
		require.Equal(t, tc.wantHasFeatures, ok && got.GreaterOrEqual(staticSmartSyncRepoVersion), "output=%q", tc.output)
	}
}

func TestNativeRepoInitAndSyncVersionGating(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	require.NoError(t, err)

	mnt, binDir := t.TempDir(), t.TempDir()
	t.Chdir(mnt)
	cfgPath := filepath.Join(mnt, ".repo", "manifests.git", "config")
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0755))
	require.NoError(t, os.WriteFile(cfgPath, []byte("[branch \"default\"]\n\tmerge = refs/heads/main\n"), 0644))

	callLog := filepath.Join(t.TempDir(), "call.log")
	script := "#!/bin/sh\nset -e\nif [ \"$1\" = \"--version\" ]; then\n  printf '%s' \"$TEST_REPO_VER_OUT\"\n  exit \"${TEST_REPO_VER_EXIT:-0}\"\nfi\nprintf 'ARGS:%s|SYNC_BRANCH=%s\\n' \"$*\" \"${SYNC_BRANCH-<unset>}\" > " + callLog + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "repo"), []byte(script), 0755))
	require.NoError(t, os.Symlink(gitBin, filepath.Join(binDir, "git")))
	t.Setenv("PATH", binDir)
	t.Setenv("SYNC_BRANCH", "")
	require.NoError(t, os.Unsetenv("SYNC_BRANCH"))

	c := &mountRepoCmd{
		wsCmd: &wsCmd{
			ConfigProvider: &cmd.ConfigProvider{Config: &instance.Config{
				ManifestScheme: "https", ManifestServer: "example.googlesource.com", ManifestProjectName: "platform/manifest",
				RepoNativeRepoIntegration: true,
				SyncBranch:                map[string]string{"main": "git_main-warmup", "android16-release": "git_android16-warmup"},
			}},
			CachemanProvider: &cmd.CachemanProvider{},
		},
		MountRepoOpts: MountRepoOpts{MountPoint: mnt, Branch: "main"},
	}

	require.NoError(t, c.repoInit(t.Context()))
	for branch, wantSB := range c.Config.SyncBranch {
		out, err := exec.Command("git", "config", "-f", cfgPath, "--get", fmt.Sprintf("repo.%s.smartsyncbranch", branch)).Output()
		require.NoError(t, err)
		require.Equal(t, wantSB, strings.TrimSpace(string(out)))
	}
	_, err = exec.Command("git", "config", "-f", cfgPath, "--get", "repo.smartsync").Output()
	require.Error(t, err)

	tests := []struct {
		name        string
		verOut      string
		verExit     string
		wantPresent []string
		wantAbsent  []string
	}{
		{"v2_74", "repo version v2.74\n", "0", []string{"--force-jobs", "SYNC_BRANCH=<unset>"}, nil},
		{"v2_73", "repo version v2.73\n", "0", []string{"SYNC_BRANCH=git_main-warmup"}, []string{"--force-jobs"}},
		{"unparsable", "unexpected version banner\n", "0", []string{"SYNC_BRANCH=git_main-warmup"}, []string{"--force-jobs"}},
		{"command_error", "", "1", []string{"SYNC_BRANCH=git_main-warmup"}, []string{"--force-jobs"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_REPO_VER_OUT", tc.verOut)
			t.Setenv("TEST_REPO_VER_EXIT", tc.verExit)
			require.NoError(t, c.repoSync(t.Context()))

			got, err := os.ReadFile(callLog)
			require.NoError(t, err)
			for _, sub := range tc.wantPresent {
				require.Contains(t, string(got), sub)
			}
			for _, absent := range tc.wantAbsent {
				require.NotContains(t, string(got), absent)
			}
		})
	}
}

func TestMountRepoChildCommandsSetMountPointDirAndPWD(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	require.NoError(t, err)

	base := t.TempDir()
	realDir := filepath.Join(base, "real-mount-directory-target")
	require.NoError(t, os.MkdirAll(filepath.Join(realDir, ".repo", "manifests.git"), 0o755))
	cfgPath := filepath.Join(realDir, ".repo", "manifests.git", "config")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[branch \"default\"]\n\tmerge = refs/heads/main\n"), 0o644))

	linkDir := filepath.Join(base, "m")
	require.NoError(t, os.Symlink(realDir, linkDir))

	recordFile := filepath.Join(t.TempDir(), "pwd.log")
	binDir := t.TempDir()
	recorderScript := "#!/bin/sh\nset -e\nif [ \"$1\" = \"--version\" ]; then\n  printf 'repo version v2.74\\n'\n  exit 0\nfi\nprintf 'PWD=%s\\nREAL=%s\\n' \"$PWD\" \"$(pwd -P)\" > " + recordFile + "\n"
	fakeRepo := filepath.Join(binDir, "repo")
	fakeABFS := filepath.Join(binDir, "abfs")
	require.NoError(t, os.WriteFile(fakeRepo, []byte(recorderScript), 0o755))
	require.NoError(t, os.WriteFile(fakeABFS, []byte(recorderScript), 0o755))
	require.NoError(t, os.Symlink(gitBin, filepath.Join(binDir, "git")))

	t.Setenv("PATH", binDir)
	origArg0 := os.Args[0]
	os.Args[0] = fakeABFS
	t.Cleanup(func() { os.Args[0] = origArg0 })

	// Simulate mountRepoCmd.runForeground after os.Chdir(c.MountPoint): process cwd
	// is inside the mount while inherited PWD points elsewhere.
	stalePWD := t.TempDir()
	t.Chdir(linkDir)
	t.Setenv("PWD", stalePWD)

	newCmd := func(native bool) *mountRepoCmd {
		return &mountRepoCmd{
			wsCmd: &wsCmd{
				ConfigProvider: &cmd.ConfigProvider{
					Config: &instance.Config{
						ManifestScheme:            "https",
						ManifestServer:            "example.googlesource.com",
						ManifestProjectName:       "platform/manifest",
						RepoNativeRepoIntegration: native,
					},
				},
				CachemanProvider: &cmd.CachemanProvider{},
			},
			MountRepoOpts: MountRepoOpts{
				MountPoint: linkDir,
				Branch:     "main",
			},
		}
	}

	wantReal, err := filepath.EvalSymlinks(realDir)
	require.NoError(t, err)

	tests := []struct {
		name string
		run  func(context.Context) error
	}{
		{"repoInit", func(ctx context.Context) error { return newCmd(false).repoInit(ctx) }},
		{"repoSync", func(ctx context.Context) error { return newCmd(false).repoSync(ctx) }},
		{"autoSetup", func(ctx context.Context) error { return newCmd(false).autoSetup(ctx) }},
		{"nativeRepoInit", func(ctx context.Context) error { return newCmd(true).repoInit(ctx) }},
		{"nativeRepoSync", func(ctx context.Context) error { return newCmd(true).repoSync(ctx) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(recordFile)
			require.NoError(t, tc.run(t.Context()))

			out, err := os.ReadFile(recordFile)
			require.NoError(t, err)
			want := fmt.Sprintf("PWD=%s\nREAL=%s\n", linkDir, wantReal)
			require.Equal(t, want, string(out))
		})
	}
}

func TestMountRepoRejectsExistingWorkspaceWithMissingSnapshot(t *testing.T) {
	currUser, err := user.CurrentUser()
	require.NoError(t, err)

	missingHash := entities.NewHash("6abfa421046d4ea0b4315527d2fd22404f782d94")
	store := &fakeListStore{
		refs: map[string]entities.Hash{
			"refs/abfs/ws/user/" + currUser.Username + "/broken-ws": missingHash,
		},
	}
	c := &mountRepoCmd{
		wsCmd: &wsCmd{
			StoreProvider:    &cmd.StoreProvider{Store: store},
			CachemanProvider: &cmd.CachemanProvider{},
		},
		MountRepoOpts: MountRepoOpts{
			MountPoint: filepath.Join(t.TempDir(), "mnt"),
			WSName:     "broken-ws",
		},
	}

	err = c.runForeground(t.Context())
	require.ErrorContains(t, err, "Workspace broken-ws already exists.")
}
