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
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Sweep reclaims tombstoned scratch instances under root, returning the number
// removed.
//
// Sweep is the correctness guarantee for scratch reclamation, not an
// optimization. Instances are orphaned on entirely routine paths: an unmount
// helper interrupted between umount(2) and its cleanup, or a serving daemon
// whose death is itself what unmounts the filesystem. Callers should run Sweep
// at provision time, which is the one path guaranteed to execute before a
// cache directory is used again — the same posture overlayfs takes with
// ovl_workdir_cleanup().
//
// Only DeadPrefix entries are removed. The prefix is the liveness signal: a
// tombstone is unreferenced by construction, so Sweep never has to consult the
// mount table, never needs privilege to inspect other namespaces, and cannot
// race a live mount. Live instances are left strictly alone.
//
// Errors on individual entries are accumulated rather than aborting the walk,
// so one unremovable tombstone does not strand the rest.
func Sweep(root string) (int, error) {
	base := filepath.Join(root, ScratchDir)
	dir, err := os.Open(base)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer dir.Close()

	// If another process is already sweeping this scratch directory,
	// silently skip rather than racing os.RemoveAll on the same trees.
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return 0, nil
		}
		return 0, err
	}
	defer syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)

	entries, err := dir.ReadDir(-1)
	if err != nil {
		return 0, err
	}

	var removed int
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), DeadPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(base, e.Name())); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// CountDead returns the number of tombstoned (.dead-*) scratch instances
// awaiting reclamation under root. It is a single ReadDir on root/scratch.
func CountDead(root string) (int, error) {
	base := filepath.Join(root, ScratchDir)
	entries, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var dead int
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), DeadPrefix) {
			dead++
		}
	}
	return dead, nil
}
