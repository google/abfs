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

package mount

import (
	"log"

	"github.com/spf13/pflag"
	"go.coder.com/cli"

	"github.com/google/abfs/cas/cmd/fs/root"
	"github.com/google/abfs/cas/fs/casmount"
)

type cmd struct {
	*root.RootCommand

	cacheDir     string
	local        bool
	partialClone bool
	socket       string
	fetchTimeout int
}

func NewCmd(r *root.RootCommand) cli.Command { return &cmd{RootCommand: r} }

func (c *cmd) Spec() cli.CommandSpec {
	return cli.CommandSpec{
		Name:  "mount",
		Usage: "--cache-dir <cache-dir> [--local] [--socket <path>] <mount-point>",
		Desc: "Mount a casfs filesystem, provisioning the cache layout and " +
			"allocating a scratch instance.",
	}
}

func (c *cmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.StringVar(&c.cacheDir, "cache-dir", "", "The CASFS cache directory")
	fl.BoolVar(&c.local, "local", false, "Only use local objects")
	fl.StringVar(&c.socket, "socket", "", "Path to the cache daemon socket")
	fl.IntVar(&c.fetchTimeout, "fetch-timeout", 0,
		"Remote fetch timeout in milliseconds (0 uses the kernel default)")
}

func (c *cmd) Run(fl *pflag.FlagSet) {
	if fl.NArg() != 1 {
		log.Fatal("Expected a single mount point")
	}
	err := casmount.Mount(fl.Arg(0), casmount.Options{
		CacheDir:     c.cacheDir,
		Local:        c.local,
		Socket:       c.socket,
		FetchTimeout: c.fetchTimeout,
	})
	if err != nil {
		log.Fatal(err)
	}
}
