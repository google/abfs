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

package completion

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd"
)

type flagsCmd struct{}

func (flagsCmd) Spec() cmd.CmdSpec { return cmd.CmdSpec{Name: "flags"} }

func (flagsCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.StringP("shown", "s", "", "")
	fl.StringP("hidden", "x", "", "")
	if err := fl.MarkHidden("hidden"); err != nil {
		panic(err)
	}
}

func (flagsCmd) Exec(context.Context, *pflag.FlagSet) error { return nil }

// Completion offers no hidden flag, as it offers no hidden subcommand, and
// still knows a hidden flag that was typed.
func TestAutoComplete_HiddenFlags(t *testing.T) {
	words, _, err := autoComplete(flagsCmd{}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"--help", "--shown", "-s"}, words)
	require.NotNil(t, lookup(flagsCmd{}, "--hidden"))
}
