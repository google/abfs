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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	commandTimeout = 2 * time.Minute
	runnerTimeout  = 10 * time.Minute
)

// outcome is the result of one scenario within a suite.
type outcome struct {
	name string
	err  error
}

// suite runs scenarios against a cacheman. Anything that goes wrong while running them,
// including a runner that crashes, fails or times out, is a failed outcome: against a
// same-version cacheman that stops the check as a harness failure, against the other
// version it is a cross-version failure.
type suite func(ctx context.Context, e *cachemanEnv) []outcome

// runnerSuite runs every scenario of a runner binary. The runner prints one JSON line per
// scenario; the lines printed before it exits abnormally are kept, followed by a failed
// outcome for the abnormal exit.
func runnerSuite(label, runnerBin string) suite {
	return func(ctx context.Context, e *cachemanEnv) []outcome {
		ctx, cancel := context.WithTimeout(ctx, runnerTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, runnerBin, "-cache-dir", e.cacheDir)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, runErr := cmd.Output()
		var res []outcome
		var problems []error
		sc := bufio.NewScanner(bytes.NewReader(out))
		for sc.Scan() {
			var r struct{ Scenario, Err string }
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				problems = append(problems, fmt.Errorf("bad output line %q: %w", sc.Text(), err))
				continue
			}
			o := outcome{name: label + ": " + r.Scenario}
			if r.Err != "" {
				o.err = errors.New(r.Err)
			}
			res = append(res, o)
		}
		if err := sc.Err(); err != nil {
			problems = append(problems, err)
		}
		if runErr != nil {
			problems = append(problems, fmt.Errorf("exited: %w\n%s", runErr, strings.TrimSpace(stderr.String())))
		}
		if len(res) == 0 && len(problems) == 0 {
			problems = append(problems, errors.New("reported no scenarios"))
		}
		if len(problems) > 0 {
			res = append(res, outcome{name: label + ": runner", err: fmt.Errorf("runner %s: %w", runnerBin, errors.Join(problems...))})
		}
		return res
	}
}

func runABFS(ctx context.Context, e *cachemanEnv, abfsBin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, abfsBin, append(e.globalArgs(), args...)...)
	cmd.Env = append(os.Environ(), "ABFS_BASE_DIR="+e.baseDir)
	return cmd.CombinedOutput()
}

// cliSuite drives cacheman through CLI commands of the given abfs binary.
func cliSuite(label, abfsBin string) suite {
	commands := [][]string{{"cacheman", "ping"}, {"cacheman", "remote-ok"}, {"cacheman", "wait"}, {"ws", "list"}}
	return func(ctx context.Context, e *cachemanEnv) []outcome {
		var res []outcome
		for _, args := range commands {
			o := outcome{name: label + ": abfs " + strings.Join(args, " ")}
			if out, err := runABFS(ctx, e, abfsBin, args...); err != nil {
				o.err = fmt.Errorf("%w\n%s", err, strings.TrimSpace(string(out)))
			}
			res = append(res, o)
		}
		return res
	}
}

// runSuites starts a cacheman built as cachemanBin and runs the suites against it. If an
// outcome failed, it also returns the end of the cacheman logs (see logTail), read after
// cacheman stopped.
func runSuites(ctx context.Context, cachemanBin, workDir string, suites []suite) ([]outcome, string, error) {
	remote, err := startRemoteServer()
	if err != nil {
		return nil, "", err
	}
	defer remote.stop()
	env, err := startCacheman(ctx, cachemanBin, workDir, remote)
	if err != nil {
		return nil, "", err
	}
	defer env.stop()
	var res []outcome
	for _, s := range suites {
		res = append(res, s(ctx, env)...)
	}
	// Stop cacheman before reading its logs, so they are complete.
	env.stop()
	if slices.ContainsFunc(res, func(o outcome) bool { return o.err != nil }) {
		return res, env.logTail(), nil
	}
	return res, "", nil
}
