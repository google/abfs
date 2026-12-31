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

package cacheman

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/store/localcache"
)

func setupInitTestCmd(t *testing.T, localOnly bool) (*initCmd, *instance.Instance) {
	t.Helper()
	baseDir := t.TempDir()
	instDir := filepath.Join(baseDir, "default")
	cacheDir := filepath.Join(instDir, "cache")
	logDir := filepath.Join(instDir, "logs")
	cfgFile := filepath.Join(instDir, "config")
	require.NoError(t, os.MkdirAll(instDir, 0700))

	inst := &instance.Instance{
		Name:       "default",
		BaseDir:    baseDir,
		ConfigFile: cfgFile,
		Flavor:     instance.ABFSFlavor,
		BinaryName: "abfs",
		Config: &instance.Config{
			CacheDir:  cacheDir,
			LogDir:    logDir,
			LocalOnly: localOnly,
		},
		LocalConfig: &instance.ConfigOptional{},
		FlagsConfig: &instance.ConfigOptional{},
	}

	rootCmd := root.NewRootCommand()
	c := NewCmd(rootCmd, nil)
	c.ConfigProvider = &cmd.ConfigProvider{Instance: inst}
	return NewInitCmd(c), inst
}

func TestInitCmd_NoSystemdSkipsServiceSetup(t *testing.T) {
	tests := []struct {
		name      string
		localOnly bool
	}{
		{name: "standard", localOnly: false},
		{name: "local-only", localOnly: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("PATH", t.TempDir())
			ic, inst := setupInitTestCmd(t, tc.localOnly)

			fl := pflag.NewFlagSet("init", pflag.ContinueOnError)
			ic.RegisterFlags(fl)
			require.NoError(t, fl.Parse([]string{"--no-systemd"}))

			require.NoError(t, ic.Exec(t.Context(), fl))

			_, err := os.Stat(inst.ConfigFile)
			require.NoError(t, err, "config file should be written")
			_, err = os.Stat(inst.Config.LogDir)
			require.NoError(t, err, "log directory should be created")
			_, err = os.Stat(filepath.Join(inst.Config.CacheDir, "tmp"))
			require.NoError(t, err, "local cache should be initialized")
			if tc.localOnly {
				ver, err := os.ReadFile(filepath.Join(inst.Config.CacheDir, localcache.VersionFile))
				require.NoError(t, err, "local-only init should write cache version file")
				require.Equal(t, localcache.CacheVersion, string(ver))
			}
		})
	}
}

func TestInitCmd_DefaultFailsFastWithoutSystemctl(t *testing.T) {
	tests := []struct {
		name      string
		localOnly bool
	}{
		{name: "standard", localOnly: false},
		{name: "local-only", localOnly: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("PATH", t.TempDir())
			ic, _ := setupInitTestCmd(t, tc.localOnly)

			fl := pflag.NewFlagSet("init", pflag.ContinueOnError)
			ic.RegisterFlags(fl)
			require.NoError(t, fl.Parse([]string{}))

			err := ic.Exec(t.Context(), fl)
			require.Error(t, err)
			require.ErrorIs(t, err, exec.ErrNotFound)
			require.ErrorContains(t, err, "systemctl --user")
			require.ErrorContains(t, err, "--no-systemd")
		})
	}
}
