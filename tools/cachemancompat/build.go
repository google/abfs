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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

const toolDir = "tools/cachemancompat"

// ErrBasePredatesTool reports a base abfs checkout without this tool's runner and probe,
// i.e. older than the first release that contains them: the check is skipped until then.
var ErrBasePredatesTool = errors.New("predates " + toolDir + " (no runner/probe); skipping the check until a release contains this tool")

// ErrHeadMissingTool reports a head checkout without this tool's runner and probe.
var ErrHeadMissingTool = errors.New("has no " + toolDir + "/runner and " + toolDir + "/probe")

// hasTool reports whether the tree at dir has this tool's runner and probe.
func hasTool(dir string) (bool, error) {
	for _, sub := range []string{"runner", "probe"} {
		_, err := os.Stat(filepath.Join(dir, toolDir, sub))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// BuildABFS compiles cmd/abfs of the tree at dir.
func BuildABFS(ctx context.Context, dir, out string) error {
	return goBuild(ctx, dir, out, "./cmd/abfs")
}

// BuildRunner compiles the tree's own tools/cachemancompat/runner, so that each side runs
// the scenarios of its own version.
func BuildRunner(ctx context.Context, dir, out string) error {
	return goBuild(ctx, dir, out, "./"+path.Join(toolDir, "runner"))
}

func goBuild(ctx context.Context, dir, out, pkg string) error {
	args := []string{"build", "-o", out, pkg}
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "TMPDIR="+filepath.Dir(out))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s in %s: %w\n%s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return nil
}
