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

// The cachemancompat command fails when an abfs client and a cacheman daemon built from two
// abfs checkouts (-base and -head) cannot work together and the virtual interface versions
// in shared/version/version.go do not refuse the pairing, or when those versions make the
// -head client refuse its own cacheman. It is a first step: it catches the regressions its
// scenarios exercise, not every possible incompatibility.
//
// It builds abfs and the scenario runner (runner/) from both checkouts and runs the runner
// and CLI commands of each client side against the other side's cacheman. In a direction
// the versions refuse, failures are only warnings: the bump is enforced by `abfs doctor`
// and doctor.PreflightCheck alone. A probe (probe/) reports each tree's version
// constants. Each checkout builds its own abfs, runner and probe, so the base must contain
// this tool; until a release does (the first one that includes it), the check is skipped
// with exit status 0. The checkouts are never written to.
//
// The tool is Linux-only (cacheman children are tied to it with Pdeathsig).
//
// Usage:
//
//	go run ./tools/cachemancompat -base /path/to/base [-head .]
//
// Exit status: 0 compatible (possibly with warnings) or skipped because the base predates
// this tool, 1 incompatible, 2 tool or harness error, or interrupted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cachemancompat", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseDir := fs.String("base", "", "base abfs checkout directory")
	headDir := fs.String("head", ".", "head abfs checkout directory")
	baseABFS := fs.String("base-abfs", "", "prebuilt abfs binary of base (skips building it)")
	headABFS := fs.String("head-abfs", "", "prebuilt abfs binary of head (skips building it)")
	keepTmp := fs.Bool("keep-tmp", false, "keep the scratch directory (cacheman logs, binaries) for debugging")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *baseDir == "" {
		fs.Usage()
		return 2
	}
	// Stop the builds, runners and cacheman processes when interrupted (e.g. by a CI timeout).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// After the first signal, restore the default handling so that a second one kills the
	// tool right away.
	go func() {
		<-ctx.Done()
		stop()
	}()
	res, err := check(ctx, checkOpts{
		baseDir:  *baseDir,
		headDir:  *headDir,
		baseABFS: *baseABFS,
		headABFS: *headABFS,
		keepTmp:  *keepTmp,
		progress: stderr,
	})
	if ctx.Err() != nil {
		_, _ = fmt.Fprintf(stderr, "cachemancompat: interrupted: %v\n", ctx.Err())
		return 2
	}
	if errors.Is(err, ErrBasePredatesTool) {
		_, _ = fmt.Fprintf(stdout, "cachemancompat: %v\n", err)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "cachemancompat: %v\n", err)
		return 2
	}
	res.Print(stdout)
	if res.Failed() {
		return 1
	}
	return 0
}
