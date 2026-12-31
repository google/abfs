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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"

	goversion "github.com/hashicorp/go-version"
)

// versionFile declares the client <-> cacheman interface versions.
const versionFile = "shared/version/version.go"

// ErrBadProbeOutput reports probe output that does not have the expected shape.
var ErrBadProbeOutput = errors.New("bad probe output")

// Versions are the client <-> cacheman interface version constants of version.go.
type Versions struct {
	ABFSCachemanImplementedVersion string
	ABFSCachemanRequiredVersion    string
	CachemanABFSImplementedVersion string
	CachemanABFSRequiredVersion    string
}

// list returns the constants as name/value pairs in display order.
func (v Versions) list() [][2]string {
	return [][2]string{
		{"ABFSCachemanImplementedVersion", v.ABFSCachemanImplementedVersion},
		{"ABFSCachemanRequiredVersion", v.ABFSCachemanRequiredVersion},
		{"CachemanABFSImplementedVersion", v.CachemanABFSImplementedVersion},
		{"CachemanABFSRequiredVersion", v.CachemanABFSRequiredVersion},
	}
}

// Probe is what probe/ reports about one tree: the interface versions. Its JSON output is
// a contract between versions of this tool, so fields are only ever added.
type Probe struct {
	Versions Versions
}

// RunProbe compiles the tree's own tools/cachemancompat/probe as bin and runs it.
func RunProbe(ctx context.Context, dir, bin string) (*Probe, error) {
	if err := goBuild(ctx, dir, bin, "./"+path.Join(toolDir, "probe")); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("probe of %s: %w\n%s", dir, err, stderr.String())
	}
	p, err := parseProbe(out)
	if err != nil {
		return nil, fmt.Errorf("probe of %s: %w", dir, err)
	}
	return p, nil
}

// parseProbe ignores fields it does not know, which a newer tree's probe may add.
func parseProbe(out []byte) (*Probe, error) {
	dec := json.NewDecoder(bytes.NewReader(out))
	var p Probe
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadProbeOutput, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing data after the JSON object", ErrBadProbeOutput)
	}
	for _, nv := range p.Versions.list() {
		if _, err := goversion.NewVersion(nv[1]); err != nil {
			return nil, fmt.Errorf("%w: %s %s = %q: %v", ErrBadProbeOutput, versionFile, nv[0], nv[1], err)
		}
	}
	return &p, nil
}
