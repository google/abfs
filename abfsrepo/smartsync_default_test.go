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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/casgit"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cmd/optflags"
	"github.com/google/abfs/shared/entities"
)

func boolPtr(b bool) *bool { return &b }

func setSmartSyncByDefault(t *testing.T, v bool) {
	t.Helper()
	old := SmartSyncByDefault
	SmartSyncByDefault = v
	t.Cleanup(func() { SmartSyncByDefault = old })
}

func TestResolveSmartSyncOffByDefault(t *testing.T) {
	setSmartSyncByDefault(t, false)
	tests := []struct {
		name         string
		argv         []string
		userPref     *bool
		manifestPref *bool
		want         bool
	}{
		{name: "manifest server only", want: false},
		{name: "flag", argv: []string{"-s"}, want: true},
		{name: "user config", userPref: boolPtr(true), want: true},
		{name: "manifest attribute", manifestPref: boolPtr(true), want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSmartSync(syncOptsFromArgs(t, tc.argv), nil, tc.userPref, tc.manifestPref, true)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// syncOptsFromArgs parses argv like `abfs repo sync` does (see
// cmd/abfs/repo.syncCmd.RegisterFlags).
func syncOptsFromArgs(t *testing.T, argv []string) SyncOpts {
	t.Helper()
	var opts SyncOpts
	fl := pflag.NewFlagSet("sync", pflag.ContinueOnError)
	optflags.OptBool(fl, &opts.SmartSync, "smart-sync", "s", "")
	optflags.OptBoolNegated(fl, &opts.SmartSync, "no-smart-sync", "", "")
	optflags.OptBoolNegated(fl, &opts.SmartSync, "head", "", "")
	fl.StringVarP(&opts.SmartTag, "smart-tag", "t", "", "")
	fl.StringVarP(&opts.ManifestServerUsername, "manifest-server-username", "u", "", "")
	fl.StringVarP(&opts.ManifestServerPassword, "manifest-server-password", "p", "", "")
	fl.StringP("manifest-name", "m", "", "")
	fl.BoolVarP(&opts.LocalOnly, "local-only", "l", false, "")
	fl.Bool("no-manifest-update", false, "")
	fl.Bool("nmu", false, "")
	require.NoError(t, fl.Parse(argv))
	opts.ExplicitManifest = fl.Changed("manifest-name")
	return opts
}

// The cases below are ported from git-repo's tests/test_subcmds_sync.py.

func TestResolveSmartSyncManifestDefault(t *testing.T) {
	setSmartSyncByDefault(t, true)
	tests := []struct {
		argv              []string
		manifestPref      *bool
		hasManifestServer bool
		wantSmartSync     bool
	}{
		// ABFS defaults to explicit smart sync whenever a <manifest-server> is defined,
		// unless <default sync-smartsync="false"/> explicitly opts out.
		{nil, nil, true, true},
		{nil, nil, false, false},
		{nil, boolPtr(true), true, true},
		{nil, boolPtr(true), false, true},
		{nil, boolPtr(false), true, false},
		{nil, boolPtr(false), false, false},
		{[]string{"-s"}, nil, false, true},
		{[]string{"--smart-sync"}, boolPtr(false), true, true},
		{[]string{"--smart-sync"}, boolPtr(true), true, true},
		{[]string{"--no-smart-sync"}, nil, true, false},
		{[]string{"--no-smart-sync"}, boolPtr(true), true, false},
		{[]string{"--head"}, nil, true, false},
		{[]string{"--head"}, boolPtr(true), true, false},
		{[]string{"-t", "tag123"}, nil, true, false},
		{[]string{"--smart-tag=tag123"}, boolPtr(true), true, false},
		{[]string{"-m", "other.xml"}, nil, true, false},
		{[]string{"--manifest-name=other.xml"}, boolPtr(true), true, false},
		{[]string{"-l"}, nil, true, false},
		{[]string{"--local-only"}, boolPtr(true), true, false},
		{[]string{"--nmu"}, nil, true, true},
		{[]string{"--no-manifest-update"}, boolPtr(true), true, true},
		{[]string{"--nmu"}, boolPtr(false), true, false},
		{[]string{"--nmu"}, nil, false, false},
		{[]string{"-s", "-l"}, nil, true, true},
		{[]string{"-s", "--nmu"}, nil, true, true},
	}
	for _, tc := range tests {
		name := strings.Join(tc.argv, " ") + " manifest=" + fmtBoolPtr(tc.manifestPref)
		if tc.hasManifestServer {
			name += " server=true"
		}
		t.Run(name, func(t *testing.T) {
			got, err := resolveSmartSync(syncOptsFromArgs(t, tc.argv), nil, nil, tc.manifestPref, tc.hasManifestServer)
			require.NoError(t, err)
			require.Equal(t, tc.wantSmartSync, got)
		})
	}
}

func TestResolveSmartSyncCheckoutAndUserConfig(t *testing.T) {
	setSmartSyncByDefault(t, true)
	tests := []struct {
		argv              []string
		checkoutPref      *bool
		userPref          *bool
		manifestPref      *bool
		hasManifestServer bool
		wantSmartSync     bool
	}{
		// Checkout true overrides manifest false, missing server, and user false.
		{nil, boolPtr(true), nil, boolPtr(false), true, true},
		{nil, boolPtr(true), boolPtr(false), nil, false, true},
		// Checkout false overrides server default, manifest true, and user true.
		{nil, boolPtr(false), nil, nil, true, false},
		{nil, boolPtr(false), nil, boolPtr(true), true, false},
		{nil, boolPtr(false), boolPtr(true), boolPtr(true), true, false},
		// Checkout unset falls back to user, then manifest, then hasManifestServer.
		{nil, nil, boolPtr(true), boolPtr(false), true, true},
		{nil, nil, boolPtr(true), nil, false, true},
		{nil, nil, boolPtr(false), nil, true, false},
		{nil, nil, boolPtr(false), boolPtr(true), true, false},
		{nil, nil, nil, boolPtr(true), false, true},
		{nil, nil, nil, boolPtr(false), true, false},
		{nil, nil, nil, nil, true, true},
		{nil, nil, nil, nil, false, false},
		// CLI flags override checkout.
		{[]string{"-s"}, boolPtr(false), nil, nil, false, true},
		{[]string{"--smart-sync"}, boolPtr(false), nil, boolPtr(true), true, true},
		{[]string{"--no-smart-sync"}, boolPtr(true), nil, boolPtr(true), true, false},
		{[]string{"--no-smart-sync"}, boolPtr(true), nil, nil, true, false},
		{[]string{"--head"}, boolPtr(true), nil, boolPtr(true), true, false},
		{[]string{"--head"}, boolPtr(true), nil, nil, true, false},
		// Target-selecting flags suppress default smart sync from checkout/user/server.
		{[]string{"-t", "tag123"}, boolPtr(true), nil, nil, true, false},
		{[]string{"-m", "other.xml"}, boolPtr(true), nil, nil, true, false},
		{[]string{"-l"}, boolPtr(true), nil, nil, true, false},
		{[]string{"--nmu"}, boolPtr(true), nil, nil, false, true},
		{[]string{"-s", "-l"}, boolPtr(true), nil, nil, true, true},
		// User false: never smart sync unless -s/-t is given.
		{[]string{"-s"}, nil, boolPtr(false), boolPtr(true), true, true},
		{[]string{"--smart-sync"}, nil, boolPtr(false), nil, false, true},
		{[]string{"-t", "tag123"}, nil, boolPtr(false), boolPtr(true), true, false},
		{[]string{"--nmu"}, nil, boolPtr(false), nil, true, false},
		// User true: suppressed by target-selecting flags unless -s is also given.
		{[]string{"--nmu"}, nil, boolPtr(true), nil, false, true},
		{[]string{"--no-smart-sync"}, nil, boolPtr(true), boolPtr(true), true, false},
		{[]string{"-t", "tag123"}, nil, boolPtr(true), nil, true, false},
		{[]string{"-m", "other.xml"}, nil, boolPtr(true), nil, true, false},
		{[]string{"-l"}, nil, boolPtr(true), nil, true, false},
	}
	for _, tc := range tests {
		name := strings.Join(tc.argv, " ")
		name += " checkout=" + fmtBoolPtr(tc.checkoutPref) + " user=" + fmtBoolPtr(tc.userPref) + " manifest=" + fmtBoolPtr(tc.manifestPref)
		if tc.hasManifestServer {
			name += " server=true"
		}
		t.Run(name, func(t *testing.T) {
			got, err := resolveSmartSync(syncOptsFromArgs(t, tc.argv), tc.checkoutPref, tc.userPref, tc.manifestPref, tc.hasManifestServer)
			require.NoError(t, err)
			require.Equal(t, tc.wantSmartSync, got)
		})
	}
}

func TestResolveSmartSyncDisableDefaultSmartSync(t *testing.T) {
	setSmartSyncByDefault(t, true)
	tests := []struct {
		name              string
		argv              []string
		checkoutPref      *bool
		userPref          *bool
		manifestPref      *bool
		hasManifestServer bool
		wantSmartSync     bool
	}{
		{
			name:              "overrides manifest server default",
			hasManifestServer: true,
			wantSmartSync:     false,
		},
		{
			name:              "overrides manifest sync-smartsync=true",
			manifestPref:      boolPtr(true),
			hasManifestServer: true,
			wantSmartSync:     false,
		},
		{
			name:              "explicit -s still enables smart sync",
			argv:              []string{"-s"},
			manifestPref:      boolPtr(true),
			hasManifestServer: true,
			wantSmartSync:     true,
		},
		{
			name:              "checkout pref true still enables smart sync",
			checkoutPref:      boolPtr(true),
			manifestPref:      boolPtr(true),
			hasManifestServer: true,
			wantSmartSync:     true,
		},
		{
			name:              "user pref true still enables smart sync",
			userPref:          boolPtr(true),
			manifestPref:      boolPtr(true),
			hasManifestServer: true,
			wantSmartSync:     true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := syncOptsFromArgs(t, tc.argv)
			opts.DisableDefaultSmartSync = true
			got, err := resolveSmartSync(opts, tc.checkoutPref, tc.userPref, tc.manifestPref, tc.hasManifestServer)
			require.NoError(t, err)
			require.Equal(t, tc.wantSmartSync, got)
		})
	}
}

func fmtBoolPtr(b *bool) string {
	if b == nil {
		return "unset"
	}
	if *b {
		return "true"
	}
	return "false"
}

func TestResolveSmartSyncManifestServerCredentials(t *testing.T) {
	setSmartSyncByDefault(t, true)
	tests := []struct {
		argv              []string
		userPref          *bool
		manifestPref      *bool
		hasManifestServer bool
		wantErr           bool
	}{
		{[]string{"-u", "user", "-p", "pass"}, nil, nil, false, true},
		{[]string{"-u", "user", "-p", "pass"}, nil, nil, true, false},
		{[]string{"-u", "user", "-p", "pass"}, nil, boolPtr(false), true, true},
		{[]string{"-u", "user", "-p", "pass"}, nil, boolPtr(true), false, false},
		{[]string{"-s", "-u", "user", "-p", "pass"}, nil, nil, false, false},
		{[]string{"-t", "tag", "-u", "user", "-p", "pass"}, nil, nil, false, false},
		{[]string{"--no-smart-sync", "-u", "user", "-p", "pass"}, nil, nil, true, true},
		{[]string{"-l", "-u", "user", "-p", "pass"}, nil, nil, true, true},
		{[]string{"--nmu", "-u", "user", "-p", "pass"}, nil, nil, true, false},
		{[]string{"--nmu", "-u", "user", "-p", "pass"}, nil, nil, false, true},
		{[]string{"-s", "-l", "-u", "user", "-p", "pass"}, nil, nil, true, false},
		{[]string{"-u", "user", "-p", "pass"}, boolPtr(true), nil, false, false},
		{[]string{"-u", "user", "-p", "pass"}, boolPtr(false), nil, true, true},
	}
	for _, tc := range tests {
		t.Run(strings.Join(tc.argv, " ")+" user="+fmtBoolPtr(tc.userPref)+" manifest="+fmtBoolPtr(tc.manifestPref), func(t *testing.T) {
			_, err := resolveSmartSync(syncOptsFromArgs(t, tc.argv), nil, tc.userPref, tc.manifestPref, tc.hasManifestServer)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUserSmartSyncPref(t *testing.T) {
	tests := []struct {
		content string
		want    *bool
	}{
		{"[sync]\n\tsmartsync = true\n", boolPtr(true)},
		{"[sync]\n\tsmartsync = false\n", boolPtr(false)},
		{"[sync]\n\tsmartsync = yes\n", boolPtr(true)},
		{"[sync]\n\tsmartsync = no\n", boolPtr(false)},
		{"[sync]\n\tsmartsync = on\n", boolPtr(true)},
		{"[sync]\n\tsmartsync = off\n", boolPtr(false)},
		{"[sync]\n\tsmartsync = bogus\n", nil},
		{"[sync]\n\tother = true\n", nil},
	}
	for _, tc := range tests {
		t.Run(tc.content, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("REPO_CONFIG_DIR", dir)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".repoconfig"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".repoconfig", "config"), []byte(tc.content), 0644))
			require.Equal(t, tc.want, userSmartSyncPref())
		})
	}

	t.Run("missing file", func(t *testing.T) {
		t.Setenv("REPO_CONFIG_DIR", t.TempDir())
		require.Nil(t, userSmartSyncPref())
	})

	t.Run("HOME fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("REPO_CONFIG_DIR", "")
		t.Setenv("HOME", home)
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".repoconfig"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".repoconfig", "config"), []byte("[sync]\n\tsmartsync = true\n"), 0644))
		require.Equal(t, boolPtr(true), userSmartSyncPref())
	})
}

func TestParseXMLBool(t *testing.T) {
	tests := []struct {
		in        string
		wantValue bool
		wantOK    bool
	}{
		{"true", true, true},
		{"yes", true, true},
		{"1", true, true},
		{"TRUE", true, true},
		{"false", false, true},
		{"no", false, true},
		{"0", false, true},
		{"", false, false},
		{"bogus", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			value, ok := parseConfigBool(tc.in)
			require.Equal(t, tc.wantValue, value)
			require.Equal(t, tc.wantOK, ok)
		})
	}
}

func TestLoadManifestSmartSyncFromInclude(t *testing.T) {
	root := t.TempDir()
	manifestsDir := filepath.Join(root, ".repo", "manifests")
	require.NoError(t, os.MkdirAll(manifestsDir, 0755))
	r := NewRepoForceRoot(RepoOpts{}, root)
	require.NoError(t, r.writeRootManifest("default.xml"))

	write := func(name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(manifestsDir, name), []byte(content), 0644))
	}
	write("default.xml", `<manifest>
  <remote name="aosp" fetch=".."/>
  <include name="common.xml"/>
  <project name="p1"/>
</manifest>`)

	write("common.xml", `<manifest><default remote="aosp" revision="main" sync-smartsync="true"/></manifest>`)
	require.NoError(t, r.loadManifest(t.Context()))
	require.Equal(t, "true", r.flatMan.Default.SyncSmartSync)

	write("common.xml", `<manifest><default remote="aosp" revision="main"/></manifest>`)
	require.NoError(t, r.loadManifest(t.Context()))
	require.Empty(t, r.flatMan.Default.SyncSmartSync)
}

type noopCASStore struct{ entities.CASStore }

func (s *noopCASStore) GetRefs(context.Context, string, string, []string) ([]entities.Hash, error) {
	return nil, os.ErrNotExist
}
func (s *noopCASStore) SearchRefs(context.Context, string, string, string, int) ([]entities.ProjectRefHash, error) {
	return nil, nil
}
func (s *noopCASStore) Close() error { return nil }

type noopCASFS struct{ bindcas.CASFS }

func (f *noopCASFS) SetExcluded(string, bool) error                 { return nil }
func (f *noopCASFS) CreateGitObjects(string, string) error          { return nil }
func (f *noopCASFS) HashStat(string) (*entities.HashStat, error)    { return nil, os.ErrNotExist }
func (f *noopCASFS) Hash(string) (entities.Hash, error)             { return entities.Hash{}, os.ErrNotExist }
func (f *noopCASFS) Mknod(string, entities.FileMode, int) error     { return nil }
func (f *noopCASFS) SetHash(string, entities.Hash) error            { return nil }
func (f *noopCASFS) SetHashSize(string, entities.Hash, int64) error { return nil }

func TestSyncDefaultExplicitSmartSyncNoToTFallback(t *testing.T) {
	setSmartSyncByDefault(t, true)
	gitBin, err := exec.LookPath("git")
	require.NoError(t, err)
	binDir := t.TempDir()
	require.NoError(t, os.Symlink(gitBin, filepath.Join(binDir, "git")))
	t.Setenv("PATH", binDir)
	t.Setenv("REPO_CONFIG_DIR", t.TempDir())
	t.Setenv("SYNC_BRANCH", "")
	require.NoError(t, os.Unsetenv("SYNC_BRANCH"))
	t.Setenv("SYNC_TARGET", "unwarmed_target-trunk_staging-userdebug")

	serverCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serverCalls++
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprint(w, `<?xml version="1.0"?>
<methodResponse>
  <params>
    <param>
      <value>
        <array>
          <data>
            <value><boolean>0</boolean></value>
            <value><string>Target unwarmed_target-trunk_staging-userdebug not found on branch main-warmup</string></value>
          </data>
        </array>
      </value>
    </param>
  </params>
</methodResponse>`)
	}))
	defer server.Close()

	initBare := func(dir, branch string, files map[string]string) {
		require.NoError(t, os.MkdirAll(dir, 0755))
		gitEnv := append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
		)
		run := func(cwd string, args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = cwd
			cmd.Env = gitEnv
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "git %v failed: %s", args, string(out))
		}
		run(dir, "init", "--bare", "-b", branch)
		work := t.TempDir()
		run(work, "init", "-b", branch)
		run(work, "remote", "add", "origin", dir)
		for p, content := range files {
			full := filepath.Join(work, p)
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
			require.NoError(t, os.WriteFile(full, []byte(content), 0644))
		}
		run(work, "add", "-A")
		run(work, "commit", "-m", "init")
		run(work, "push", "origin", branch)
	}

	remotesDir := filepath.Join(t.TempDir(), "remotes")
	manifestRemote := filepath.Join(remotesDir, "manifest.git")
	projRemote := filepath.Join(remotesDir, "p1")
	gitRepoRemote := filepath.Join(remotesDir, "git-repo.git")

	// Manifest has <manifest-server> and omits sync-smartsync on <default>.
	manifestXML := fmt.Sprintf(`<manifest>
  <remote name="origin" fetch="%s"/>
  <default revision="main" remote="origin"/>
  <manifest-server url="%s"/>
  <project path="p1" name="p1"/>
</manifest>`, remotesDir, server.URL)

	initBare(manifestRemote, "main", map[string]string{"default.xml": manifestXML})
	initBare(projRemote, "main", map[string]string{"README.md": "hello\n"})
	initBare(gitRepoRemote, "stable", map[string]string{"repo": "#!/bin/sh\n"})

	wsDir := filepath.Join(t.TempDir(), "ws")
	require.NoError(t, os.MkdirAll(wsDir, 0755))
	st := &noopCASStore{}
	fs := &noopCASFS{}
	r := NewRepoForceRoot(RepoOpts{
		Store: st,
		CASFS: fs,
		Git:   casgit.NewWithCASFS(st, fs),
	}, wsDir)

	require.NoError(t, r.Init(t.Context(), InitOpts{
		ManifestURL:    manifestRemote,
		ManifestBranch: "main",
		ManifestName:   "default.xml",
		RepoURL:        gitRepoRemote,
		RepoRev:        "stable",
		FallbackToGit:  true,
	}))

	// Default sync (no -s flag) performs an explicit smart sync on the warmup
	// branch and fails instead of falling back to ToT when the target is missing.
	err = r.Sync(t.Context(), nil, SyncOpts{
		Jobs:          1,
		FallbackToGit: true,
		SyncBranch:    map[string]string{"main": "main-warmup"},
	})
	require.ErrorContains(t, err, "unwarmed_target-trunk_staging-userdebug")
	require.Equal(t, 1, serverCalls)

	// Passing --no-smart-sync / --head skips the manifest server and syncs ToT.
	noSmartSync := false
	require.NoError(t, r.Sync(t.Context(), nil, SyncOpts{
		Jobs:          1,
		SmartSync:     &noSmartSync,
		FallbackToGit: true,
		SyncBranch:    map[string]string{"main": "main-warmup"},
	}))
	require.Equal(t, 1, serverCalls)
}
