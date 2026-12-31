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

package sysreport

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/root"
)

func TestCaptureModinfo_Success(t *testing.T) {
	reportDir := t.TempDir()
	cmd := &sysReportCmd{reportDir: reportDir}

	expected := "filename:       /lib/modules/6.1/updates/dkms/casfs.ko\nversion:        1.0\n"
	err := cmd.captureModinfoWith(
		func() ([]byte, error) {
			return []byte(expected), nil
		},
		filepath.Join(reportDir, "nonexistent_filesystems"),
	)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(reportDir, "modinfo.txt"))
	require.NoError(t, err)
	require.Equal(t, expected, string(got))
}

func TestCaptureModinfo_LocallyInsmoded(t *testing.T) {
	reportDir := t.TempDir()
	fsFile := filepath.Join(reportDir, "filesystems")
	require.NoError(t, os.WriteFile(fsFile, []byte("nodev\tsysfs\n\text4\nnodev\tcasfs\n"), 0644))

	cmd := &sysReportCmd{reportDir: reportDir}
	err := cmd.captureModinfoWith(
		func() ([]byte, error) {
			return []byte("modinfo: ERROR: Module casfs not found.\n"), errors.New("exit status 1")
		},
		fsFile,
	)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(reportDir, "modinfo.txt"))
	require.NoError(t, err)
	require.Contains(t, string(got), "modinfo: ERROR: Module casfs not found.")
	require.Contains(t, string(got), "casfs is an available filesystem in /proc/filesystems (locally insmoded)")
}

func TestCaptureModinfo_NotLoaded(t *testing.T) {
	reportDir := t.TempDir()
	fsFile := filepath.Join(reportDir, "filesystems")
	require.NoError(t, os.WriteFile(fsFile, []byte("nodev\tsysfs\n\text4\n"), 0644))

	cmd := &sysReportCmd{reportDir: reportDir}
	err := cmd.captureModinfoWith(
		func() ([]byte, error) {
			return []byte("modinfo: ERROR: Module casfs not found.\n"), errors.New("exit status 1")
		},
		fsFile,
	)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(reportDir, "modinfo.txt"))
	require.NoError(t, err)
	require.Contains(t, string(got), "modinfo: ERROR: Module casfs not found.")
	require.Contains(t, string(got), "casfs is not loaded (not present in /proc/filesystems)")
}

// clearInstanceEnv isolates a test from the user's instance environment. It also restores the variables after the
// test because resolving an instance sets them for the whole process.
func clearInstanceEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ABFS_INSTANCE", "")
	t.Setenv("ABFS_BASE_DIR", "")
}

func TestBuildInstanceCmd_Default(t *testing.T) {
	clearInstanceEnv(t)
	cmd := &sysReportCmd{RootCmd: root.NewRootCommand()}
	journalCmd := cmd.buildInstanceCmd("cacheman", "journal")
	require.Equal(t, []string{"abfs", "cacheman", "journal"}, journalCmd)

	restartInfoCmd := cmd.buildInstanceCmd("cacheman", "restart-info")
	require.Equal(t, []string{"abfs", "cacheman", "restart-info"}, restartInfoCmd)
}

func TestBuildInstanceCmd_CustomInstance(t *testing.T) {
	clearInstanceEnv(t)
	rootCmd := root.NewRootCommand()
	fl := pflag.NewFlagSet("abfs", pflag.ContinueOnError)
	rootCmd.RegisterFlags(fl)
	require.NoError(t, fl.Parse([]string{"--instance", "other"}))

	cmd := &sysReportCmd{RootCmd: rootCmd}
	journalCmd := cmd.buildInstanceCmd("cacheman", "journal")
	require.Equal(t, []string{"abfs", "--instance", "other", "cacheman", "journal"}, journalCmd)

	restartInfoCmd := cmd.buildInstanceCmd("cacheman", "restart-info")
	require.Equal(t, []string{"abfs", "--instance", "other", "cacheman", "restart-info"}, restartInfoCmd)
}
