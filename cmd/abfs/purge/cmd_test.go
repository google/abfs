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

package purge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRemoveBinariesFromPathAndVersionedDir(t *testing.T) {
	tmpDir := t.TempDir()
	origSysLib := systemLibParentDir
	systemLibParentDir = filepath.Join(tmpDir, "usr_lib")
	defer func() { systemLibParentDir = origSysLib }()

	devBinDir := filepath.Join(tmpDir, "dev_gobin")
	verBinDir := filepath.Join(devBinDir, "abfs-0.1", "bin")
	if err := os.MkdirAll(verBinDir, 0755); err != nil {
		t.Fatal(err)
	}

	topDispatcher := filepath.Join(devBinDir, "abfs")
	topNinjago := filepath.Join(devBinDir, "ninjago")
	topResources := filepath.Join(devBinDir, "abfs-resources")
	topRbe := filepath.Join(devBinDir, "abfs-rbe")
	verAbfs := filepath.Join(verBinDir, "abfs")
	verCacheman := filepath.Join(verBinDir, "cacheman")
	unrelatedTool := filepath.Join(devBinDir, "my-other-tool")
	checkout := filepath.Join(devBinDir, "abfs-casfs")
	if err := os.MkdirAll(checkout, 0755); err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{topDispatcher, verAbfs, verCacheman, unrelatedTool} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, sym := range []string{topNinjago, topResources, topRbe} {
		if err := os.Symlink("abfs", sym); err != nil {
			t.Fatal(err)
		}
	}

	origPath := os.Getenv("PATH")
	defer func() { _ = os.Setenv("PATH", origPath) }()
	// Simulate PATH containing only the dispatched versioned bin dir (not devBinDir directly).
	_ = os.Setenv("PATH", verBinDir)

	// Ensure parentLibDirs -> pathDirs also cleans devBinDir when PATH has verBinDir:
	removeBinaries()

	for _, removed := range []string{
		topDispatcher,
		topNinjago,
		topResources,
		topRbe,
		verAbfs,
		verCacheman,
		filepath.Join(devBinDir, "abfs-0.1"),
	} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, err=%v", removed, err)
		}
	}
	if _, err := os.Stat(unrelatedTool); err != nil {
		t.Fatalf("expected unrelated tool %s to be preserved, got: %v", unrelatedTool, err)
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("expected checkout %s to be preserved, got: %v", checkout, err)
	}
}

func TestRemoveBaseDirConcurrentlyHonorsFlagOverride(t *testing.T) {
	tmpDir := t.TempDir()
	flagBaseDir := filepath.Join(tmpDir, "flag_base")
	envBaseDir := filepath.Join(tmpDir, "env_base")
	if err := os.MkdirAll(filepath.Join(flagBaseDir, "default", "logs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flagBaseDir, "default", "logs", "cacheman.log"), []byte("log\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(envBaseDir, 0755); err != nil {
		t.Fatal(err)
	}

	origEnv := os.Getenv("ABFS_BASE_DIR")
	defer func() {
		if origEnv == "" {
			_ = os.Unsetenv("ABFS_BASE_DIR")
		} else {
			_ = os.Setenv("ABFS_BASE_DIR", origEnv)
		}
	}()
	_ = os.Setenv("ABFS_BASE_DIR", envBaseDir)

	if err := removeBaseDirConcurrently(context.Background(), flagBaseDir); err != nil {
		t.Fatalf("removeBaseDirConcurrently failed: %v", err)
	}
	if _, err := os.Stat(flagBaseDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, err=%v", flagBaseDir, err)
	}
	if _, err := os.Stat(envBaseDir); err != nil {
		t.Fatalf("expected %s to remain untouched when --abfs-base-dir override was passed, got: %v", envBaseDir, err)
	}
}

func TestUnmountAllAndFallbackMountCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	origMountPoints := mountPointsForType
	origCasfsMounter := casfsMounterPath
	origExecCmd := execCmdFn
	origInstEnv := os.Getenv("ABFS_INSTANCE")
	defer func() {
		mountPointsForType = origMountPoints
		casfsMounterPath = origCasfsMounter
		execCmdFn = origExecCmd
		if origInstEnv == "" {
			_ = os.Unsetenv("ABFS_INSTANCE")
		} else {
			_ = os.Setenv("ABFS_INSTANCE", origInstEnv)
		}
	}()
	_ = os.Unsetenv("ABFS_INSTANCE")

	var calls [][]string
	execCmdFn = func(command string, args []string, errorMsg string) bool {
		calls = append(calls, append([]string{command}, args...))
		return true
	}

	// 1. With 0 active mounts and uninitialized ~/.abfs/default, unmountAll is a silent no-op.
	mountPointsForType = func(mntType string) ([]string, error) {
		return nil, nil
	}
	unmountAll(filepath.Join(tmpDir, "uninitialized_base"), "")
	if len(calls) != 0 {
		t.Fatalf("expected 0 child calls when no mounts are active, got %v", calls)
	}

	// 2. With active casfs mount and only non-default instance 'alt' initialized under custom base dir,
	// unmountAll discovers 'alt' and forwards --abfs-base-dir and --instance alt.
	customBase := filepath.Join(tmpDir, "custom_abfs")
	if err := os.MkdirAll(filepath.Join(customBase, "alt", "cache", "tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	mountPointsForType = func(mntType string) ([]string, error) {
		if mntType == "casfs" {
			return []string{"/tmp/src"}, nil
		}
		return nil, nil
	}
	unmountAll(customBase, "")
	if len(calls) != 1 {
		t.Fatalf("expected 1 unmount call, got %v", calls)
	}
	wantArgs := []string{"--abfs-base-dir", customBase, "--instance", "alt", "unmount", "-k", "--reason", "purge", "--all", "-f", "--skip-health-check"}
	if !reflect.DeepEqual(calls[0][1:], wantArgs) {
		t.Fatalf("expected args %v, got %v", wantArgs, calls[0][1:])
	}

	// 3. When ~/.abfs has already been deleted (no initialized cache), unmountAll skips StoreProvider
	// and forceUnmountRemainingMounts tears down remaining casfs and fuse.abfs mounts (with sudo umount / -l fallback).
	calls = nil
	unmountAll(filepath.Join(tmpDir, "deleted_base"), "")
	if len(calls) != 0 {
		t.Fatalf("expected unmountAll to skip abfs unmount when no cache dir exists, got %v", calls)
	}

	mountPointsForType = func(mntType string) ([]string, error) {
		switch mntType {
		case "casfs":
			return []string{"/mnt/cas1", "/mnt/cas2"}, nil
		case "fuse.abfs":
			return []string{"/mnt/fuse1"}, nil
		default:
			return nil, nil
		}
	}
	casfsMounterPath = func() (string, error) {
		return "/usr/lib/abfs-0.1/bin/casfs-mounter", nil
	}
	execCmdFn = func(command string, args []string, errorMsg string) bool {
		calls = append(calls, append([]string{command}, args...))
		// Simulate casfs-mounter succeeding on /mnt/cas1, failing on /mnt/cas2 (with sudo umount also busy -> lazy umount),
		// and fusermount failing on /mnt/fuse1 (sudo umount succeeds).
		if command == "/usr/lib/abfs-0.1/bin/casfs-mounter" && len(args) == 2 && args[1] == "/mnt/cas1" {
			return true
		}
		if command == "sudo" && reflect.DeepEqual(args, []string{"umount", "/mnt/fuse1"}) {
			return true
		}
		if command == "sudo" && reflect.DeepEqual(args, []string{"umount", "-l", "/mnt/cas2"}) {
			return true
		}
		return false
	}

	forceUnmountRemainingMounts()

	wantCalls := [][]string{
		{"/usr/lib/abfs-0.1/bin/casfs-mounter", "-u", "/mnt/cas1"},
		{"/usr/lib/abfs-0.1/bin/casfs-mounter", "-u", "/mnt/cas2"},
		{"sudo", "umount", "/mnt/cas2"},
		{"sudo", "umount", "-l", "/mnt/cas2"},
		{"fusermount", "-u", "/mnt/fuse1"},
		{"sudo", "umount", "/mnt/fuse1"},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("expected fallback unmount calls:\n%v\ngot:\n%v", wantCalls, calls)
	}

	// Verify fallback still works if casfs-mounter binary is missing.
	calls = nil
	mountPointsForType = func(mntType string) ([]string, error) {
		if mntType == "casfs" {
			return []string{"/mnt/cas_only"}, nil
		}
		return nil, nil
	}
	casfsMounterPath = func() (string, error) {
		return "", errors.New("not found")
	}
	execCmdFn = func(command string, args []string, errorMsg string) bool {
		calls = append(calls, append([]string{command}, args...))
		return true
	}
	forceUnmountRemainingMounts()
	if !reflect.DeepEqual(calls, [][]string{{"sudo", "umount", "/mnt/cas_only"}}) {
		t.Fatalf("expected direct sudo umount when casfs-mounter missing, got %v", calls)
	}
}

func TestPurgeDebianPackageSkipsAptWhenNoneInstalled(t *testing.T) {
	origQuery := dpkgQueryPackages
	origExec := execCmdFn
	defer func() {
		dpkgQueryPackages = origQuery
		execCmdFn = origExec
	}()

	var calls [][]string
	execCmdFn = func(command string, args []string, errorMsg string) bool {
		calls = append(calls, append([]string{command}, args...))
		return true
	}

	// 1. Only 'un'/'pn' or unrelated packages -> no sudo apt purge executed.
	dpkgQueryPackages = func() ([]byte, error) {
		return []byte("abfs\tun\ncasfs-dkms\tpn\nabfs-other-unrelated\tii\n"), nil
	}
	purgeDebianPackage()
	if len(calls) != 0 {
		t.Fatalf("expected 0 sudo apt purge calls when no ABFS/CASFS debs are installed, got %v", calls)
	}

	// 2. Installed ('ii') and residual-config ('rc') packages are purged together.
	dpkgQueryPackages = func() ([]byte, error) {
		return []byte("abfs\tii\nabfs-userspace\tii\nabfs-common\tii\nabfs-bin-0.2\tii\nabfs-client-0.1\trc\nabfs-client-0.2\tii\nabfs-pusher\tii\ncasfs-dkms\tii\ncasfs-dkms-0.2\tii\n"), nil
	}
	purgeDebianPackage()
	want := [][]string{
		{"sudo", "apt", "purge", "--allow-change-held-packages", "-y", "abfs", "abfs-userspace", "abfs-common", "abfs-bin-0.2", "abfs-client-0.1", "abfs-client-0.2", "abfs-pusher", "casfs-dkms", "casfs-dkms-0.2"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("expected %v, got %v", want, calls)
	}
}
