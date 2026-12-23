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

package provision

import (
	"errors"
	"fmt"
	"io/fs"
	"log"

	"github.com/spf13/pflag"
	"go.coder.com/cli"

	"github.com/google/abfs/cas/cas/cachelayout"
	"github.com/google/abfs/cas/cmd/fs/root"
)

type cmd struct {
	*root.RootCommand

	scratch  string
	validate bool
}

func NewCmd(r *root.RootCommand) cli.Command { return &cmd{RootCommand: r} }

func (c *cmd) Spec() cli.CommandSpec {
	return cli.CommandSpec{
		Name:  "provision",
		Usage: "[--scratch <name>] [--validate] <cache-dir>",
		Desc: "Create the casfs cache directory topology. The kernel " +
			"validates this layout rather than creating it, so a cache " +
			"directory must be provisioned before it can be mounted.",
	}
}

func (c *cmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.StringVar(&c.scratch, "scratch", "",
		"Also create a scratch instance with this name (for test harnesses; "+
			"mounting normally allocates its own)")
	fl.BoolVar(&c.validate, "validate", false,
		"Check an existing layout instead of creating one")
}

func (c *cmd) Run(fl *pflag.FlagSet) {
	if fl.NArg() != 1 {
		log.Fatal("Expected a single cache directory")
	}
	cacheDir := fl.Arg(0)

	if c.validate {
		if err := cachelayout.Validate(cacheDir); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				log.Fatalf("%s is not provisioned: %v", cacheDir, err)
			}
			log.Fatal(err)
		}
		fmt.Printf("%s: layout schema v%d, valid\n", cacheDir, cachelayout.LayoutSchema)
		return
	}

	if err := cachelayout.Provision(cacheDir); err != nil {
		log.Fatalf("provisioning %s: %v", cacheDir, err)
	}

	if c.scratch != "" {
		if err := cachelayout.CreateNamedScratchInstance(cacheDir, c.scratch); err != nil {
			log.Fatalf("creating scratch instance %q: %v", c.scratch, err)
		}
		fmt.Printf("Created scratch instance %s\n", c.scratch)
	}

	fmt.Printf("Provisioned %s (schema v%d)\n", cacheDir, cachelayout.LayoutSchema)
}
