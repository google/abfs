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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func BenchmarkProvision(b *testing.B) {
	for b.Loop() {
		b.StopTimer()
		root := b.TempDir()
		b.StartTimer()
		if err := Provision(root); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCreateScratchInstance(b *testing.B) {
	root := b.TempDir()
	if err := Provision(root); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := CreateScratchInstance(root); err != nil {
			b.Fatal(err)
		}
	}
}

func TestProvisionCreatesFullTree(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatalf("Provision: %v", err)
	}

	for _, store := range storeDirs {
		for _, shard := range []string{"000", "001", "00f", "010", "fff"} {
			p := filepath.Join(root, store, shard)
			if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
				t.Errorf("missing shard %s: %v", p, err)
			}
		}
		ents, err := os.ReadDir(filepath.Join(root, store))
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) != StorePrefixCount {
			t.Errorf("%s: got %d shards, want %d", store, len(ents), StorePrefixCount)
		}
	}

	if err := Validate(root); err != nil {
		t.Errorf("Validate after Provision: %v", err)
	}
}

func TestProvisionIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	if err := Provision(root); err != nil {
		t.Fatalf("second Provision: %v", err)
	}
}

func TestProvisionRepairsMissingShard(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	// Drop the marker and a shard: a torn tree must be rebuilt, not trusted.
	if err := os.Remove(MarkerPath(root)); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(root, BlobsDir, "abc")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(gone); err != nil {
		t.Errorf("shard not repaired: %v", err)
	}
}

func TestMarkerWrittenLast(t *testing.T) {
	root := t.TempDir()
	if _, err := SchemaVersion(root); !os.IsNotExist(err) {
		t.Errorf("want ErrNotExist before provisioning, got %v", err)
	}
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	v, err := SchemaVersion(root)
	if err != nil || v != LayoutSchema {
		t.Errorf("SchemaVersion = %d, %v; want %d", v, err, LayoutSchema)
	}
}

func TestValidateRejectsStaleSchema(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(MarkerPath(root), []byte("999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Validate(root); err == nil {
		t.Error("Validate accepted a stale schema")
	}
}

func TestScratchInstanceAllocationAndBuckets(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	name, err := CreateScratchInstance(root)
	if err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(ScratchInstancePath(root, name))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != ScratchDirMask+1 {
		t.Errorf("got %d buckets, want %d", len(ents), ScratchDirMask+1)
	}
}

func TestScratchInstancesAreDistinct(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for range 3 {
		name, err := CreateScratchInstance(root)
		if err != nil {
			t.Fatal(err)
		}
		if seen[name] {
			t.Fatalf("instance %q allocated twice", name)
		}
		seen[name] = true
	}
}

func TestRemoveScratchInstanceToleratesAbsence(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	// An unmodified kernel removes the tree in put_super; the reap must still
	// succeed so the mounter can ship ahead of the kernel change.
	if err := RemoveScratchInstance(root, "inst_7"); err != nil {
		t.Errorf("RemoveScratchInstance on absent instance: %v", err)
	}
}

func TestTombstoneAndSweep(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	name, err := CreateScratchInstance(root)
	if err != nil {
		t.Fatal(err)
	}
	// Leave staging data behind: Sweep must remove a non-empty tombstone.
	if err := os.WriteFile(filepath.Join(ScratchInstancePath(root, name), "3", "tmp_1"),
		[]byte("staged"), 0o644); err != nil {
		t.Fatal(err)
	}

	tomb, err := TombstoneScratchInstance(root, name)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tomb, DeadPrefix) {
		t.Errorf("tombstone %q lacks %q prefix", tomb, DeadPrefix)
	}
	if _, err := os.Stat(ScratchInstancePath(root, name)); !os.IsNotExist(err) {
		t.Error("instance still present after tombstone")
	}

	n, err := Sweep(root)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("Sweep removed %d, want 1", n)
	}
}

func TestSweepIgnoresLiveInstances(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateScratchInstance(root); err != nil {
		t.Fatal(err)
	}
	n, err := Sweep(root)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("Sweep removed %d live instances", n)
	}
}

func TestInvalidInstanceNamesRejected(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"..", "../escape", "a/b", ".", `a\b`} {
		if err := RemoveScratchInstance(root, bad); err == nil {
			t.Errorf("accepted invalid name %q", bad)
		}
	}
}

func TestPrefixNamesMatchKernelOrdering(t *testing.T) {
	names := prefixNames()
	if len(names) != StorePrefixCount {
		t.Fatalf("got %d names, want %d", len(names), StorePrefixCount)
	}
	for i, want := range map[int]string{0: "000", 1: "001", 15: "00f", 16: "010", 4095: "fff"} {
		if names[i] != want {
			t.Errorf("names[%d] = %q, want %q", i, names[i], want)
		}
	}
}
func TestCountDeadAndConcurrentSweepLock(t *testing.T) {
	root := t.TempDir()
	if err := Provision(root); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		name, err := CreateScratchInstance(root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := TombstoneScratchInstance(root, name); err != nil {
			t.Fatal(err)
		}
	}

	dead, err := CountDead(root)
	if err != nil || dead != 2 {
		t.Fatalf("CountDead = %d, %v; want 2, nil", dead, err)
	}

	dir, err := os.Open(filepath.Join(root, ScratchDir))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	if n, err := Sweep(root); err != nil || n != 0 {
		t.Fatalf("Sweep while locked = %d, %v; want 0, nil", n, err)
	}

	syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
	if n, err := Sweep(root); err != nil || n != 2 {
		t.Fatalf("Sweep after unlock = %d, %v; want 2, nil", n, err)
	}
	if dead, err := CountDead(root); err != nil || dead != 0 {
		t.Fatalf("CountDead after Sweep = %d, %v; want 0, nil", dead, err)
	}
}
