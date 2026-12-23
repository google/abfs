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

package sweep

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/pflag"
	"go.coder.com/cli"

	"github.com/google/abfs/cas/cas/cachelayout"
	"github.com/google/abfs/cas/cmd/fs/root"
)

type cmd struct {
	*root.RootCommand

	dryRun bool
}

func NewCmd(r *root.RootCommand) cli.Command { return &cmd{RootCommand: r} }

func (c *cmd) Spec() cli.CommandSpec {
	return cli.CommandSpec{
		Name:  "sweep",
		Usage: "[--dry-run] <cache-dir>",
		Desc: "Reclaim tombstoned scratch instances from a casfs cache " +
			"directory.",
	}
}

func (c *cmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.BoolVar(&c.dryRun, "dry-run", false,
		"List what would be reclaimed without removing anything")
}

func (c *cmd) Run(fl *pflag.FlagSet) {
	if fl.NArg() != 1 {
		log.Fatal("Expected a single cache directory")
	}
	cacheDir := fl.Arg(0)

	if c.dryRun {
		if err := listTombstones(cacheDir); err != nil {
			log.Fatal(err)
		}
		return
	}

	n, err := cachelayout.Sweep(cacheDir)
	if err != nil {
		// Sweep accumulates per-entry errors rather than aborting, so report
		// what it managed to reclaim alongside the failure.
		log.Printf("Reclaimed %d tombstoned instance(s) before failing", n)
		log.Fatal(err)
	}
	fmt.Printf("Reclaimed %d tombstoned scratch instance(s)\n", n)
}

// listTombstones reports what Sweep would remove, with sizes, so the user can
// see how much space is recoverable before committing.
func listTombstones(cacheDir string) error {
	base := filepath.Join(cacheDir, cachelayout.ScratchDir)
	entries, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		fmt.Printf("No scratch directory under %s\n", cacheDir)
		return nil
	}
	if err != nil {
		return err
	}

	var count int
	var total int64
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), cachelayout.DeadPrefix) {
			continue
		}
		size := dirSize(filepath.Join(base, e.Name()))
		fmt.Printf("  %-40s %s\n", e.Name(), humanize(size))
		count++
		total += size
	}
	if count == 0 {
		fmt.Println("Nothing to reclaim.")
		return nil
	}
	fmt.Printf("\n%d tombstoned instance(s), %s total\n", count, humanize(total))
	return nil
}

func dirSize(path string) int64 {
	var total int64
	filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // best effort
		}
		if fi, err := d.Info(); err == nil && !d.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func humanize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
