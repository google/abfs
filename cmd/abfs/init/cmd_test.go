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

package init

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/root"
)

func setupTopLevelInitTest(t *testing.T) (*initCmd, string) {
	t.Helper()
	baseDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("ABFS_INSTANCE", "")
	t.Setenv("ABFS_BASE_DIR", "")

	r := root.NewRootCommand()
	rootFlags := pflag.NewFlagSet("abfs", pflag.ContinueOnError)
	r.RegisterFlags(rootFlags)
	require.NoError(t, rootFlags.Parse([]string{"-d", baseDir, "-i", "default"}))

	ic := NewCmd(r)
	inst := r.ResolveInstance()
	cp := &cmd.ConfigProvider{Instance: inst, Config: inst.Config}
	newCP := func() (*cmd.ConfigProvider, error) { return cp, nil }
	require.NoError(t, cmd.SetEmbedded(ic, newCP))
	for _, target := range ic.Spec().ProviderInjects {
		require.NoError(t, cmd.SetEmbedded(target, newCP))
	}

	return ic, baseDir
}

func TestInitCmd_NoSystemdFlagForwarded(t *testing.T) {
	ic, baseDir := setupTopLevelInitTest(t)

	initFlags := pflag.NewFlagSet("init", pflag.ContinueOnError)
	ic.RegisterFlags(initFlags)
	require.NotNil(t, initFlags.Lookup("no-systemd"))
	require.NoError(t, initFlags.Parse([]string{"--no-systemd"}))

	require.NoError(t, ic.Exec(t.Context(), initFlags))

	instDir := filepath.Join(baseDir, "default")
	_, err := os.Stat(filepath.Join(instDir, "config"))
	require.NoError(t, err, "config file should be written")
	_, err = os.Stat(filepath.Join(instDir, "cache", "tmp"))
	require.NoError(t, err, "local cache should be initialized")
}

func TestInitCmd_DefaultFailsFastWithoutSystemctl(t *testing.T) {
	ic, _ := setupTopLevelInitTest(t)

	initFlags := pflag.NewFlagSet("init", pflag.ContinueOnError)
	ic.RegisterFlags(initFlags)
	require.NoError(t, initFlags.Parse([]string{}))

	err := ic.Exec(t.Context(), initFlags)
	require.ErrorIs(t, err, exec.ErrNotFound)
	require.ErrorContains(t, err, "systemctl --user")
	require.ErrorContains(t, err, "--no-systemd")
}
