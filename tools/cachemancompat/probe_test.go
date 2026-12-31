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

package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/abfs/shared/version"
)

const validProbeJSON = `{"Versions":{"ABFSCachemanImplementedVersion":"1.1.0","ABFSCachemanRequiredVersion":"1.1.0",` +
	`"CachemanABFSImplementedVersion":"1.1.0","CachemanABFSRequiredVersion":"1.1.0"}}`

func TestParseProbe(t *testing.T) {
	// Fields added by a newer probe are ignored.
	for name, out := range map[string]string{
		"valid":         validProbeJSON + "\n",
		"unknown_field": strings.Replace(validProbeJSON, `"Versions"`, `"Extra":{},"Versions"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := parseProbe([]byte(out))
			if err != nil {
				t.Fatalf("parseProbe(%s) = %v, want nil error", name, err)
			}
			if got, want := p.Versions.ABFSCachemanRequiredVersion, "1.1.0"; got != want {
				t.Errorf("parseProbe(%s).Versions.ABFSCachemanRequiredVersion = %q, want %q", name, got, want)
			}
		})
	}

	for name, out := range map[string]string{
		"empty":           ``,
		"not_json":        `unknown flavor`,
		"trailing_object": validProbeJSON + validProbeJSON,
		"missing_version": strings.Replace(validProbeJSON, `"CachemanABFSRequiredVersion":"1.1.0"`, `"CachemanABFSRequiredVersion":""`, 1),
		"bad_version":     strings.Replace(validProbeJSON, `"ABFSCachemanImplementedVersion":"1.1.0"`, `"ABFSCachemanImplementedVersion":"one"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parseProbe([]byte(out)); !errors.Is(err, ErrBadProbeOutput) {
				t.Errorf("parseProbe(%q) = %+v, %v; want ErrBadProbeOutput", out, got, err)
			}
		})
	}
}

func TestRunProbe(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	p, err := RunProbe(t.Context(), root, filepath.Join(t.TempDir(), "probe"))
	if err != nil {
		t.Fatalf("RunProbe(%s) = %v, want nil error", root, err)
	}
	if got, want := p.Versions.CachemanABFSRequiredVersion, version.CachemanABFSRequiredVersion; got != want {
		t.Errorf("RunProbe(%s).Versions.CachemanABFSRequiredVersion = %q, want %q", root, got, want)
	}

	// A tree the probe does not build in reports the error, and nothing is written to it.
	dir := t.TempDir()
	if _, err := RunProbe(t.Context(), dir, filepath.Join(t.TempDir(), "probe")); err == nil {
		t.Errorf("RunProbe(empty dir) = nil error, want error")
	}
	if got := treeFiles(t, dir); len(got) != 0 {
		t.Errorf("RunProbe(empty dir) wrote %v into the tree, want nothing", got)
	}

	// A probe whose output is invalid is reported.
	tree := writeFakeTree(t, toolFiles(t), map[string]string{"shared/version/version.go": strings.Replace(fakeModule["shared/version/version.go"], `"1.1.0"`, `"one"`, 1)})
	if _, err := RunProbe(t.Context(), tree, filepath.Join(t.TempDir(), "probe")); !errors.Is(err, ErrBadProbeOutput) {
		t.Errorf("RunProbe(tree with a bad version) = %v, want ErrBadProbeOutput", err)
	}
}
