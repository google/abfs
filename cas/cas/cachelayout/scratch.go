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

package cachelayout

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// allocAttempts bounds the retry loop when picking a unique instance name.
	// Collisions are vanishingly unlikely with a 64-bit random suffix; the
	// bound exists so a genuinely broken directory cannot spin forever.
	allocAttempts = 1000

	// tombstoneAttempts bounds the same retry when renaming an instance aside.
	tombstoneAttempts = 1000
)

// ScratchInstancePath returns the absolute path of a named instance.
func ScratchInstancePath(root, name string) string {
	return filepath.Join(root, ScratchDir, name)
}

// CreateScratchInstance allocates a uniquely-named scratch instance.
// Names are never reused, so a crashed mount's leftovers can never be
// inherited by a later one, and the kernel's instance index is decoupled
// from the directory name entirely.
func CreateScratchInstance(root string) (string, error) {
	base := filepath.Join(root, ScratchDir)
	if err := mkdir(base); err != nil {
		return "", err
	}
	for range allocAttempts {
		name := ScratchInstancePrefix + strconv.FormatUint(rand.Uint64(), 36)
		path := filepath.Join(base, name)
		err := os.Mkdir(path, dirMode)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if err := populateScratchInstance(path); err != nil {
			os.RemoveAll(path)
			return "", err
		}
		return name, nil
	}
	return "", fmt.Errorf("could not allocate a scratch instance under %s", base)
}

// CreateNamedScratchInstance creates a scratch instance with a caller-chosen
// name, failing if it already exists.
//
// CreateScratchInstance should be preferred: a generated name is never reused,
// so a crashed mount's leftovers cannot be inherited. This exists for test
// harnesses and tooling that need a predictable instance name.
func CreateNamedScratchInstance(root, name string) error {
	if err := validInstanceName(name); err != nil {
		return err
	}
	base := filepath.Join(root, ScratchDir)
	if err := mkdir(base); err != nil {
		return err
	}
	path := filepath.Join(base, name)
	if err := os.Mkdir(path, dirMode); err != nil {
		return err // including EEXIST: a live instance must not be reused
	}
	if err := populateScratchInstance(path); err != nil {
		os.RemoveAll(path)
		return err
	}
	return nil
}

// populateScratchInstance creates the inode buckets under an already-created
// instance directory.
func populateScratchInstance(path string) error {
	if err := os.Chmod(path, dirMode); err != nil {
		return err
	}
	if err := parallelMkdir(path, bucketNames()); err != nil {
		return fmt.Errorf("scratch buckets for %s: %w", filepath.Base(path), err)
	}
	return nil
}

// RemoveScratchInstance deletes an instance and everything under it.
//
// Absence is not an error: against an unmodified kernel module, put_super has
// already removed the tree by the time the caller runs. That tolerance is what
// makes this safe to ship ahead of the corresponding kernel change.
func RemoveScratchInstance(root, name string) error {
	if name == "" {
		return nil
	}
	if err := validInstanceName(name); err != nil {
		return err
	}
	err := os.RemoveAll(ScratchInstancePath(root, name))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// TombstoneScratchInstance renames an instance aside in a single rename(2),
// returning the tombstone name.
//
// This is O(1) regardless of how much staging data the instance holds, which
// is the point: it lets an unmount return promptly and defers the actual
// removal to Sweep. It also narrows the interrupt window to one syscall — a
// caller killed mid-reap would otherwise leave a half-deleted tree under a
// live-looking name, whereas the worst case here is an intact tombstone.
//
// Renaming also frees the instance index for immediate reuse without risking
// a new mount inheriting a previous one's leftovers.
//
// The destination must not be created beforehand: os.Rename refuses a
// destination that already exists as a directory, returning EEXIST without
// issuing the syscall. That precheck also makes this safe against a colliding
// tombstone, so we simply pick another name and retry.
func TombstoneScratchInstance(root, name string) (string, error) {
	if err := validInstanceName(name); err != nil {
		return "", err
	}
	base := filepath.Join(root, ScratchDir)
	old := filepath.Join(base, name)

	for range tombstoneAttempts {
		tomb := DeadPrefix + name + "-" + strconv.FormatUint(rand.Uint64(), 36)
		err := os.Rename(old, filepath.Join(base, tomb))
		switch {
		case err == nil:
			return tomb, nil
		case errors.Is(err, fs.ErrNotExist):
			return "", nil // already gone; nothing to reclaim
		case errors.Is(err, fs.ErrExist):
			continue // name collision; try another
		default:
			return "", err
		}
	}
	return "", fmt.Errorf("could not find an unused tombstone name for %s in %s", name, base)
}

// validInstanceName rejects anything that could escape the scratch directory.
// The name reaches the kernel as a mount option and is joined into paths here,
// so treat it as untrusted even though we generate it ourselves.
func validInstanceName(name string) error {
	if name == "" ||
		name[0] == '.' ||
		strings.ContainsAny(name, `/\`) ||
		strings.Contains(name, "..") {
		return fmt.Errorf("invalid scratch instance name %q", name)
	}
	return nil
}
