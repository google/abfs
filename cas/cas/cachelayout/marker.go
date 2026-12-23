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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MarkerPath returns the location of the schema marker under root.
func MarkerPath(root string) string { return filepath.Join(root, MarkerName) }

// SchemaVersion reads the recorded layout schema. It returns a wrapped
// fs.ErrNotExist when the tree has never been provisioned, so callers can
// distinguish "absent" from "stale" with errors.Is.
func SchemaVersion(root string) (int, error) {
	b, err := os.ReadFile(MarkerPath(root))
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, fmt.Errorf("unparseable layout marker at %s: %w", MarkerPath(root), err)
	}
	return v, nil
}

// markerCurrent reports whether the marker records the schema we provision.
// A missing or unparseable marker is not an error here: it simply means the
// tree must be (re)provisioned.
func markerCurrent(root string) bool {
	v, err := SchemaVersion(root)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		return false
	}
	return v == LayoutSchema
}

// writeMarker records the schema atomically. Callers must invoke this only
// after the whole tree exists: the marker is what lets a later Provision skip
// the walk, so writing it early would make a partial tree look complete.
func writeMarker(root string) error {
	final := MarkerPath(root)
	tmp, err := os.CreateTemp(root, MarkerName+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once renamed

	if _, err := fmt.Fprintf(tmp, "%d\n", LayoutSchema); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, final)
}
