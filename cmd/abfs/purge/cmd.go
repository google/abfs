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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/iafan/cwalk"
	"github.com/spf13/pflag"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem/kmod"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/root"
)

type purgeCmd struct {
	*root.RootCmd
	force bool
}

var (
	systemLibParentDir = "/usr/lib"
	mountPointsForType = bindcas.MountPointsForType
	casfsMounterPath   = kmod.CasfsMounterPath
	execCmdFn          = execCmd
	dpkgQueryPackages  = func() ([]byte, error) {
		return exec.Command("dpkg-query", "-W", "-f=${Package}\\t${db:Status-Abbrev}\\n", "abfs*", "casfs-dkms*").Output()
	}
)

var abfsBinaries = map[string]bool{
	"abfs":                     true,
	"abfs-server":              true,
	"abfseval":                 true,
	"cacheman":                 true,
	"casfs":                    true,
	"casfs-mounter":            true,
	"casfuse-mounter":          true,
	"abfs-resources":           true,
	"git-abfs":                 true,
	"tap-no-cgo":               true,
	"abfsbox":                  true,
	"abfsbox-no-cgo":           true,
	"ninjago":                  true,
	"ninjago-no-cgo":           true,
	"abfs-wrap-no-cgo":         true,
	"abfs-cmd-map-no-cgo":      true,
	"abfs-bazel-daemon":        true,
	"abfs-bazel-daemon-no-cgo": true,
	"abfs-rbe":                 true,
	"rbetap":                   true,
	"rbetap-no-cgo":            true,
}

func NewCmd(rootCmd *root.RootCmd) *purgeCmd {
	return &purgeCmd{RootCmd: rootCmd}
}

func (c *purgeCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:    "purge",
		Usage:   "[-f]",
		Aliases: []string{},
		Desc:    "Make best effort to purge all ABFS processes, systemd services, binaries, configurations, caches, and logs.",
	}
}

func (c *purgeCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.BoolVarP(&c.force, "force", "f", false, "Force without confirmation")
}

func (c *purgeCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)

	if !c.force {
		reader := bufio.NewReader(os.Stdin)
		log.Printf("Confirm purging all ABFS state (Y/n)")
		answer, _ := reader.ReadString('\n')
		if strings.ToUpper(strings.TrimSpace(answer)) != "Y" {
			log.Printf("Not confirmed with Y, purge skipped")
			return nil
		}
	}

	log.Println("Making best effort attempt to purge all ABFS state...")

	var baseDirOverride, instanceOverride string
	if c.RootCmd != nil {
		baseDirOverride = c.InstancesBaseDirOverride()
		instanceOverride = c.InstanceOverride()
	}
	if strings.TrimSpace(baseDirOverride) != "" {
		if abs, err := filepath.Abs(strings.TrimSpace(baseDirOverride)); err == nil {
			baseDirOverride = abs
		}
	}
	// Move out of any mounted directory so purge/child unmount processes don't keep mounts busy.
	_ = os.Chdir("/")

	log.Println("Trying to kill any active mounts...")
	unmountAll(baseDirOverride, instanceOverride)

	log.Println("Stopping and removing ABFS systemd services...")
	removeSystemdServices()

	log.Println("Stopping running ABFS processes...")
	killABFSProcesses()

	forceUnmountRemainingMounts()

	log.Println("Purging ABFS debian package...")
	purgeDebianPackage()

	log.Println("Removing ABFS binaries from user PATH...")
	removeBinaries()

	log.Println("Removing ABFS system configs and bash completions...")
	removeSystemConfigs()

	log.Println("Removing CASFS kernel module...")
	removeCASFS()

	log.Println("Removing ABFS configurations, caches, and logs...")
	if err := removeBaseDirConcurrently(ctx, baseDirOverride); err != nil {
		log.Printf("Warning: failed to remove ABFS base dir: %v", err)
	}

	log.Println("ABFS purge complete!")
	return nil
}

func killABFSProcesses() {
	myPid := os.Getpid()
	myPpid := os.Getppid()
	myUid := os.Getuid()

	entries, err := os.ReadDir("/proc")
	if err != nil {
		log.Printf("Warning: failed to read /proc: %v", err)
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		// Don't kill self.
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if pid == myPid || pid == myPpid {
			continue
		}

		// Only look at user processes.
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			if int(stat.Uid) != myUid {
				continue
			}
		}

		// Kill any abfs related processes.
		exePath, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err != nil {
			continue
		}

		exeName := filepath.Base(exePath)
		if abfsBinaries[exeName] {
			proc, err := os.FindProcess(pid)
			if err == nil {
				if err := proc.Kill(); err != nil {
					log.Printf("Warning: failed to kill process %d (%s): %v", pid, exeName, err)
				}
			}
		}
	}
}

// execCmd runs a command, logging a warning if it fails, and returns whether it
// succeeded.
func execCmd(command string, args []string, errorMsg string) bool {
	cmd := exec.Command(command, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		log.Printf("Warning: %s: %v", errorMsg, err)
		return false
	}
	return true
}

func removeSystemdServices() {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Printf("Warning: failed to get user home dir: %v", err)
		return
	}

	systemdDir := filepath.Join(home, ".config", "systemd", "user")
	patterns := []string{
		filepath.Join(systemdDir, "cacheman@*.service"),
	}

	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			log.Printf("Warning: glob failed for pattern %s: %v", pattern, err)
			continue
		}
		for _, match := range matches {
			unit := filepath.Base(match)
			execCmd("systemctl", []string{"--user", "stop", unit}, fmt.Sprintf("failed to stop systemd service %s", unit))
			execCmd("systemctl", []string{"--user", "disable", unit}, fmt.Sprintf("failed to disable systemd service %s", unit))
			if err := os.Remove(match); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("Warning: failed to remove service file %s: %v", match, err)
			}
		}
	}

	execCmd("systemctl", []string{"--user", "daemon-reload"}, "systemctl daemon-reload failed")
}

func activeMountsByType() (casfsMounts, fuseMounts []string) {
	if pts, err := mountPointsForType("casfs"); err == nil {
		casfsMounts = pts
	}
	if pts, err := mountPointsForType("fuse.abfs"); err == nil {
		fuseMounts = pts
	}
	return casfsMounts, fuseMounts
}

func resolvePurgeBaseDir(baseDirOverride string) (string, error) {
	baseDir := strings.TrimSpace(baseDirOverride)
	if baseDir == "" {
		baseDir = strings.TrimSpace(os.Getenv("ABFS_BASE_DIR"))
	}
	if baseDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		baseDir = filepath.Join(home, ".abfs")
	}
	return baseDir, nil
}

func resolveUnmountInstance(baseDir, instanceOverride string) (string, bool) {
	if baseDir == "" {
		return "", false
	}
	inst := strings.TrimSpace(instanceOverride)
	if inst == "" {
		inst = strings.TrimSpace(os.Getenv("ABFS_INSTANCE"))
	}
	if inst == "" {
		inst = "default"
	}
	if fi, err := os.Stat(filepath.Join(baseDir, inst, "cache", "tmp")); err == nil && fi.IsDir() {
		return inst, true
	}
	if strings.TrimSpace(instanceOverride) == "" {
		matches, _ := filepath.Glob(filepath.Join(baseDir, "*", "cache", "tmp"))
		for _, m := range matches {
			if fi, err := os.Stat(m); err == nil && fi.IsDir() {
				found := filepath.Base(filepath.Dir(filepath.Dir(m)))
				if found != "" && found != "." {
					return found, true
				}
			}
		}
	}
	return "", false
}

func unmountAll(baseDirOverride, instanceOverride string) {
	casfsMounts, fuseMounts := activeMountsByType()
	if len(casfsMounts) == 0 && len(fuseMounts) == 0 {
		log.Println("No active ABFS mounts detected")
		return
	}

	baseDir, _ := resolvePurgeBaseDir(baseDirOverride)
	inst, hasCache := resolveUnmountInstance(baseDir, instanceOverride)
	if !hasCache {
		// No initialized local cache exists for StoreProvider; forceUnmountRemainingMounts()
		// will tear down the mounts after ABFS processes are stopped.
		return
	}

	abfsBin := "abfs"
	if exe, err := os.Executable(); err == nil && exe != "" {
		abfsBin = exe
	}
	var args []string
	if strings.TrimSpace(baseDirOverride) != "" {
		args = append(args, "--abfs-base-dir", strings.TrimSpace(baseDirOverride))
	}
	if inst != "" && (strings.TrimSpace(instanceOverride) != "" || inst != "default") {
		args = append(args, "--instance", inst)
	}
	args = append(args, "unmount", "-k", "--reason", string(binding.WSMountInactiveReasonPurge), "--all", "-f", "--skip-health-check")
	execCmdFn(abfsBin, args, "failed to unmount all abfs mounts")
}

func forceUnmountRemainingMounts() {
	casfsMounts, fuseMounts := activeMountsByType()
	if len(casfsMounts) == 0 && len(fuseMounts) == 0 {
		return
	}

	mounterBin, mounterErr := casfsMounterPath()
	for _, mnt := range casfsMounts {
		if mounterErr == nil && mounterBin != "" {
			if execCmdFn(mounterBin, []string{"-u", mnt}, fmt.Sprintf("casfs-mounter -u %s failed, falling back to sudo umount", mnt)) {
				continue
			}
		}
		if !execCmdFn("sudo", []string{"umount", mnt}, fmt.Sprintf("sudo umount %s failed, trying lazy unmount", mnt)) {
			execCmdFn("sudo", []string{"umount", "-l", mnt}, fmt.Sprintf("failed to lazy-unmount %s", mnt))
		}
	}
	for _, mnt := range fuseMounts {
		if execCmdFn("fusermount", []string{"-u", mnt}, fmt.Sprintf("fusermount -u %s failed, falling back to sudo umount", mnt)) {
			continue
		}
		if !execCmdFn("sudo", []string{"umount", mnt}, fmt.Sprintf("sudo umount %s failed, trying lazy unmount", mnt)) {
			execCmdFn("sudo", []string{"umount", "-l", mnt}, fmt.Sprintf("failed to lazy-unmount %s", mnt))
		}
	}
}

var (
	abfsDebExactPkgs = map[string]bool{
		"abfs":           true,
		"abfs-userspace": true,
		"abfs-common":    true,
		"abfs-server":    true,
		"abfs-pusher":    true,
		"casfs-dkms":     true,
	}
	abfsDebPkgPrefixes = []string{
		"abfs-bin-",
		"abfs-client",
		"casfs-dkms-",
	}
)

func isABFSManagedDebPkg(pkg string) bool {
	if abfsDebExactPkgs[pkg] {
		return true
	}
	for _, prefix := range abfsDebPkgPrefixes {
		if strings.HasPrefix(pkg, prefix) {
			return true
		}
	}
	return false
}

func purgeDebianPackage() {
	var installedPkgs []string
	out, _ := dpkgQueryPackages()
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] != "un" && fields[1] != "pn" && isABFSManagedDebPkg(fields[0]) {
			installedPkgs = append(installedPkgs, fields[0])
		}
	}
	if len(installedPkgs) == 0 {
		log.Println("No ABFS or CASFS Debian packages installed")
		return
	}
	args := append([]string{"apt", "purge", "--allow-change-held-packages", "-y"}, installedPkgs...)
	execCmdFn("sudo", args, "failed to purge abfs and casfs-dkms debian packages")
}

func removeBinaries() {
	pathEnv := os.Getenv("PATH")
	pathDirs := filepath.SplitList(pathEnv)
	var parentLibDirs []string
	seenParent := map[string]bool{}
	addParentLibDir := func(p string) {
		if p != "" && !seenParent[p] {
			seenParent[p] = true
			parentLibDirs = append(parentLibDirs, p)
		}
	}
	addParentLibDir(systemLibParentDir)

	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		pathDirs = append(pathDirs, exeDir)
		verDir := filepath.Dir(exeDir)
		if filepath.Base(exeDir) == "bin" && strings.HasPrefix(filepath.Base(verDir), "abfs-") {
			parentDir := filepath.Dir(verDir)
			addParentLibDir(parentDir)
			if filepath.Clean(parentDir) != filepath.Clean(systemLibParentDir) {
				pathDirs = append(pathDirs, parentDir)
			}
		}
	}

	for _, dir := range pathDirs {
		if dir == "" {
			continue
		}
		verDir := filepath.Dir(dir)
		if filepath.Base(dir) == "bin" && strings.HasPrefix(filepath.Base(verDir), "abfs-") {
			parentDir := filepath.Dir(verDir)
			addParentLibDir(parentDir)
			if filepath.Clean(parentDir) != filepath.Clean(systemLibParentDir) {
				pathDirs = append(pathDirs, parentDir)
			}
		} else {
			addParentLibDir(dir)
		}
	}

	var versionedDirs []string
	for _, parent := range parentLibDirs {
		// Only versioned installs like abfs-0.2: parent can be any PATH entry, and
		// may also hold e.g. an abfs-casfs checkout.
		matches, _ := filepath.Glob(filepath.Join(parent, "abfs-[0-9]*"))
		for _, m := range matches {
			if fi, err := os.Stat(m); err == nil && fi.IsDir() {
				versionedDirs = append(versionedDirs, m)
				pathDirs = append(pathDirs, filepath.Join(m, "bin"))
			}
		}
	}

	for b := range abfsBinaries {
		for _, dir := range pathDirs {
			if dir == "" {
				continue
			}
			target := filepath.Join(dir, b)
			if stat, err := os.Lstat(target); err == nil && !stat.IsDir() {
				if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
					execCmd("sudo", []string{"rm", "-f", target}, fmt.Sprintf("failed to remove binary %s", target))
				}
			}
		}
	}

	for _, vdir := range versionedDirs {
		if err := os.RemoveAll(vdir); err != nil {
			execCmd("sudo", []string{"rm", "-rf", vdir}, fmt.Sprintf("failed to remove versioned directory %s", vdir))
		}
	}
}

func removeSystemConfigs() {
	for _, target := range []string{
		"/etc/bash_completion.d/abfs",
		"/usr/share/bash-completion/completions/abfs",
		"/etc/abfs/default_version",
		"/etc/modprobe.d/casfs.conf",
		"/etc/modules-load.d/casfs.conf",
		"/etc/apt/apt.conf.d/01autoremove-abfs",
		"/etc/apt/apt.conf.d/01autoremove-casfs",
	} {
		if stat, err := os.Stat(target); err == nil && !stat.IsDir() {
			if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				execCmd("sudo", []string{"rm", "-f", target}, fmt.Sprintf("failed to remove %s", target))
			}
		}
	}
	if err := os.Remove("/etc/abfs"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		execCmd("sudo", []string{"rmdir", "--ignore-fail-on-non-empty", "/etc/abfs"}, "failed to remove /etc/abfs")
	}
}

// casfsLoaded reports whether the casfs filesystem is registered with the
// kernel, i.e. whether the casfs kernel module is loaded. If
// /proc/filesystems can't be read, it assumes casfs is loaded.
func casfsLoaded() bool {
	data, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		log.Printf("Warning: failed to read /proc/filesystems: %v", err)
		return true
	}
	for _, line := range strings.Split(string(data), "\n") {
		// Each line is an optional "nodev" flag followed by the filesystem name.
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == "casfs" {
			return true
		}
	}
	return false
}

func removeCASFS() {
	if !casfsLoaded() {
		log.Println("CASFS kernel module is not loaded")
		return
	}
	if execCmd("sudo", []string{"modprobe", "-r", "casfs"}, "modprobe -r casfs failed, trying rmmod") {
		return
	}
	// casfs built from source and loaded with insmod isn't installed under
	// /lib/modules, so modprobe can't find it.
	execCmd("sudo", []string{"rmmod", "casfs"}, "failed to remove casfs kernel module")
}

func removeBaseDirConcurrently(ctx context.Context, baseDirOverride string) error {
	baseDir, err := resolvePurgeBaseDir(baseDirOverride)
	if err != nil {
		return err
	}

	if _, err := os.Stat(baseDir); err != nil {
		return nil
	}

	numWorkers := runtime.NumCPU()
	toRemove := make(chan string, numWorkers*4)
	var wg sync.WaitGroup
	wg.Add(numWorkers)

	for i := 0; i < numWorkers; i++ {
		go func() {
			defer wg.Done()
			for p := range toRemove {
				if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
					log.Printf("Warning: failed to remove file %s: %v", p, err)
				}
			}
		}()
	}

	err = cwalk.Walk(baseDir, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !info.IsDir() {
			toRemove <- filepath.Join(baseDir, path)
		}
		return nil
	})

	close(toRemove)
	wg.Wait()

	if err != nil {
		return err
	}

	if err := os.RemoveAll(baseDir); err != nil {
		log.Printf("Warning: failed to remove base directory %s: %v", baseDir, err)
		return err
	}
	return nil
}
