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

import "testing"

func TestMultipleTombstonesOfSameInstance(t *testing.T) {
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
		tomb, err := TombstoneScratchInstance(root, name)
		if err != nil {
			t.Fatal(err)
		}
		if seen[tomb] {
			t.Fatalf("duplicate tombstone name %q", tomb)
		}
		seen[tomb] = true
	}
	n, err := Sweep(root)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("Sweep removed %d, want 3", n)
	}
}
