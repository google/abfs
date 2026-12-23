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

package unmount

import (
	"log"

	"github.com/spf13/pflag"
	"go.coder.com/cli"

	"github.com/google/abfs/cas/cmd/fs/root"
	"github.com/google/abfs/cas/fs/casmount"
)

type cmd struct{ *root.RootCommand }

func NewCmd(r *root.RootCommand) cli.Command { return &cmd{RootCommand: r} }

func (c *cmd) Spec() cli.CommandSpec {
	return cli.CommandSpec{
		Name:    "unmount",
		Aliases: []string{"umount"},
		Usage:   "<mount-point>",
		Desc:    "Unmount a casfs filesystem and reclaim its scratch instance.",
	}
}

func (c *cmd) Run(fl *pflag.FlagSet) {
	if fl.NArg() != 1 {
		log.Fatal("Expected a single mount point")
	}
	if err := casmount.Unmount(fl.Arg(0)); err != nil {
		log.Fatal(err)
	}
}
