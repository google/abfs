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
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
)

const hexDigits = "0123456789abcdef"

// Provision idempotently creates the full cache topology under root.
//
// It fast-paths on the marker: when the recorded schema matches, Provision
// returns after a single file read, so the cost is paid once per cache
// directory rather than once per mount.
func Provision(root string) error {
	if markerCurrent(root) {
		return nil
	}

	if err := mkdir(root); err != nil {
		return fmt.Errorf("cache root %s: %w", root, err)
	}

	shards := prefixNames()
	for _, store := range storeDirs {
		dir := filepath.Join(root, store)
		if err := mkdir(dir); err != nil {
			return fmt.Errorf("store %s: %w", store, err)
		}
		if err := parallelMkdir(dir, shards); err != nil {
			return fmt.Errorf("store %s shards: %w", store, err)
		}
	}

	if err := mkdir(filepath.Join(root, ScratchDir)); err != nil {
		return fmt.Errorf("scratch root: %w", err)
	}

	return writeMarker(root)
}

// Validate reports whether root holds a usable layout. It is deliberately
// O(1): it checks the marker and the top-level directories, not the 12k
// shards. It mirrors the gate the kernel will enforce, and exists as the
// executable specification of that check.
func Validate(root string) error {
	v, err := SchemaVersion(root)
	if err != nil {
		return err
	}
	if v != LayoutSchema {
		return fmt.Errorf("cache layout at %s is schema v%d, want v%d", root, v, LayoutSchema)
	}
	dirs := []string{BlobsDir, ObjectsDir, ArisDir, ScratchDir}
	for _, d := range dirs {
		if err := checkDir(filepath.Join(root, d)); err != nil {
			return err
		}
	}
	return nil
}

// prefixNames returns the shard names in kernel order: zero-counting, rendered
// as StorePrefixHexDigits lowercase hex digits.
func prefixNames() []string {
	names := make([]string, StorePrefixCount)
	for i := range names {
		b := make([]byte, StorePrefixHexDigits)
		n := i
		for a := StorePrefixHexDigits - 1; a >= 0; a-- {
			b[a] = hexDigits[n&0xf]
			n >>= 4
		}
		names[i] = string(b)
	}
	return names
}

// bucketNames returns the scratch inode bucket names.
func bucketNames() []string {
	names := make([]string, ScratchDirMask+1)
	for i := range names {
		names[i] = strconv.Itoa(i)
	}
	return names
}

// parallelMkdir creates children of parent concurrently.

func parallelMkdir(parent string, names []string) error {
	workers := min(runtime.GOMAXPROCS(0), len(names))
	if workers < 1 {
		workers = 1
	}

	var wg sync.WaitGroup
	errs := make([]error, workers)

	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < len(names); i += workers {
				if err := mkdir(filepath.Join(parent, names[i])); err != nil && errs[w] == nil {
					errs[w] = err
				}
			}
		}(w)
	}
	wg.Wait()

	return errors.Join(errs...)
}

// mkdir creates dir if absent and asserts its mode.
func mkdir(dir string) error {
	err := os.Mkdir(dir, dirMode)
	switch {
	case err == nil:
		// Mkdir applies the caller's umask; the kernel force-sets 0755 after
		// creation, so we do the same rather than inherit an arbitrary mask.
		return os.Chmod(dir, dirMode)
	case os.IsExist(err):
		if err := checkDir(dir); err != nil {
			return err
		}
		// If the directory already exists (e.g. from a previous failed run or
		// restrictive umask), enforce the required 0755 permissions.
		return os.Chmod(dir, dirMode)
	default:
		return err
	}
}

func checkDir(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s exists but is not a directory", dir)
	}
	return nil
}
