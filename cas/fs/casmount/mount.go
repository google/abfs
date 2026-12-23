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

package casmount

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/google/abfs/cas/cas/cachelayout"
)

// Magic is casfs's s_magic, as reported by statfs(2).
const Magic = 0xca5f5000

// Options configures a casfs mount.
type Options struct {
	CacheDir     string
	Local        bool
	Socket       string
	FetchTimeout int // milliseconds; zero uses the kernel default
}

// Mount provisions the cache layout, allocates a scratch instance, and mounts
// casfs at mntPoint. It automatically creates the target mntPoint directory
// if it does not exist, cleaning it up if the mount subsequently fails.
func Mount(mntPoint string, opts Options) (retErr error) {
	if opts.CacheDir == "" {
		return errors.New("cache directory must be provided")
	}

	createdMntPoint := false
	if fi, err := os.Stat(mntPoint); os.IsNotExist(err) {
		// Create the mount point directory as 0755
		if err := os.MkdirAll(mntPoint, 0755); err != nil {
			return fmt.Errorf("failed to create mount point %s: %w", mntPoint, err)
		}
		createdMntPoint = true
	} else if err != nil {
		return fmt.Errorf("mount point %s invalid: %w", mntPoint, err)
	} else if !fi.IsDir() {
		// Fail fast before allocating any scratch resources if the target is not a directory
		return fmt.Errorf("mount point %s exists but is not a directory", mntPoint)
	}

	defer func() {
		if retErr != nil && createdMntPoint {
			// If we created the directory but the mount failed, clean it up
			// so we don't leave orphaned empty directories around.
			_ = os.Remove(mntPoint)
		}
	}()

	if err := cachelayout.Provision(opts.CacheDir); err != nil {
		return fmt.Errorf("cache provisioning failed: %w", err)
	}

	scratch, err := cachelayout.CreateScratchInstance(opts.CacheDir)
	if err != nil {
		return fmt.Errorf("scratch instance: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if err := cachelayout.RemoveScratchInstance(opts.CacheDir, scratch); err != nil {
				log.Printf("Warning: failed to clean up scratch %s: %v", scratch, err)
			}
		}
	}()

	if err := mountAt(mntPoint, scratch, opts); err != nil {
		return err
	}
	committed = true
	return nil
}

func mountAt(mntPoint, scratch string, opts Options) error {
	fsfd, err := unix.Fsopen("casfs", 0)
	if err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			return fmt.Errorf("fsopen(casfs) denied: %w (mounting requires CAP_SYS_ADMIN)", err)
		}
		return mountLegacy(mntPoint, scratch, opts)
	}

	defer unix.Close(fsfd)

	for _, p := range params(scratch, opts) {
		if p.value == "" {
			err = unix.FsconfigSetFlag(fsfd, p.key)
		} else {
			err = unix.FsconfigSetString(fsfd, p.key, p.value)
		}
		if err != nil {
			if msg := kernelMsg(fsfd); msg != "" {
				return fmt.Errorf("fsconfig(%s) failed: %s", p.key, msg)
			}
			return fmt.Errorf("fsconfig(%s) failed: %w", p.key, err)
		}
	}

	if err := unix.FsconfigCreate(fsfd); err != nil {
		if msg := kernelMsg(fsfd); msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("fsconfig create failed: %w", err)
	}

	mfd, err := unix.Fsmount(fsfd, 0, 0)
	if err != nil {
		return fmt.Errorf("fsmount failed: %w", err)
	}
	defer unix.Close(mfd)

	return unix.MoveMount(mfd, "", unix.AT_FDCWD, mntPoint, unix.MOVE_MOUNT_F_EMPTY_PATH)
}

type param struct{ key, value string }

func params(scratch string, opts Options) []param {
	// Ordered rather than a map so failures are reproducible.
	p := []param{
		{"cache", opts.CacheDir},
		{"scratch", scratch},
	}
	if opts.Local {
		p = append(p, param{"local", ""})
	}
	if opts.Socket != "" {
		p = append(p, param{"socket", opts.Socket})
	}
	if opts.FetchTimeout > 0 {
		p = append(p, param{"fetch-timeout", fmt.Sprint(opts.FetchTimeout)})
	}
	return p
}

func mountLegacy(mntPoint, scratch string, opts Options) error {
	var sb strings.Builder
	for i, p := range params(scratch, opts) {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(p.key)
		if p.value != "" {
			sb.WriteByte('=')
			sb.WriteString(p.value)
		}
	}
	if err := syscall.Mount("none", mntPoint, "casfs", 0, sb.String()); err != nil {
		return fmt.Errorf("mount syscall failed: %w", err)
	}
	return nil
}

// kernelMsg drains the descriptive error the kernel leaves on the fs context.
func kernelMsg(fsfd int) string {
	buf := make([]byte, 1024)
	n, err := unix.Read(fsfd, buf)
	if err != nil || n <= 0 {
		return ""
	}
	raw := string(buf[:n])
	if i := strings.Index(raw, "casfs:"); i != -1 {
		return strings.TrimRight(raw[i:], "\r\n\x00 ")
	}
	return strings.TrimSpace(raw)
}

// Unmount unmounts the casfs filesystem at mntPoint and reclaims its scratch
// instance.
//
// The cache and scratch names are read from the mount table first: they are
// only available while the superblock is alive. Reap failures are reported but
// not fatal, since the next mount's sweep reclaims anything left behind.
func Unmount(mntPoint string) error {
	if isCasfs, err := IsCasfs(mntPoint); err != nil {
		return err
	} else if !isCasfs {
		return fmt.Errorf("the mounted file system on %s is not casfs", mntPoint)
	}

	cache, scratch, err := Lookup(mntPoint)
	if err != nil {
		log.Printf("Warning: cannot resolve scratch for %s: %v; "+
			"it will be reclaimed at the next mount", mntPoint, err)
	}

	if err := syscall.Unmount(mntPoint, 0); err != nil {
		return fmt.Errorf("umount syscall failed: %w", err)
	}

	if cache != "" && scratch != "" {
		// Rename aside in O(1); Sweep does the removal. Keeps unmount cheap
		// regardless of how much staging data the instance holds.
		if _, err := cachelayout.TombstoneScratchInstance(cache, scratch); err != nil {
			log.Printf("Warning: scratch reap incomplete: %v", err)
		}
	}
	return nil
}

// IsCasfs reports whether path is a casfs mount point.
func IsCasfs(path string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return false, err
	}
	return uint32(st.Type) == Magic, nil
}
