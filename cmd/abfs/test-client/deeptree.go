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

package testclient

import (
	"context"
	"fmt"

	"github.com/spf13/pflag"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/entities"
)

type deepTreeCmd struct {
	*testClientCmd
}

func NewDeepTreeCmd(tc *testClientCmd) *deepTreeCmd {
	return &deepTreeCmd{testClientCmd: tc}
}

func (c *deepTreeCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:    "deeptree",
		Usage:   "<tree-hash>",
		Aliases: []string{"deep-tree"},
		Desc:    `Request or generate the deeptree hash for a given tree hash on the server.`,
	}
}

func (c *deepTreeCmd) RegisterFlags(fl *pflag.FlagSet) {
}

func (c *deepTreeCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	hashHex := args.EnsureSingleArg(fl)
	hash := entities.NewHash(hashHex)
	if hash.IsZero() {
		return clierr.CLIErr("Invalid hash %q", hashHex)
	}

	dtHash, err := c.ABFSClient.DeepTree(ctx, hash)
	if err != nil {
		return fmt.Errorf("failed to exec command: %w", err)
	}

	fmt.Println(dtHash)
	return nil
}
