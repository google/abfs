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

package server

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/root"
)

func TestGCPServerFlagDefaultsAndOverrides(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		fl := pflag.NewFlagSet("test", pflag.ContinueOnError)
		cmd := NewStandaloneGCPServerCmd(root.NewRootCommand())
		cmd.RegisterFlags(fl)

		require.NoError(t, fl.Parse(nil))
		assert.False(t, cmd.gcpCmd.eagerWriteChunks, "default must validate before writing chunks")
		assert.False(t, cmd.gcpCmd.noHeaderMissCoalescing, "default must coalesce header misses")
	})

	t.Run("overrides", func(t *testing.T) {
		fl := pflag.NewFlagSet("test", pflag.ContinueOnError)
		cmd := NewStandaloneGCPServerCmd(root.NewRootCommand())
		cmd.RegisterFlags(fl)

		require.NoError(t, fl.Parse([]string{"--eager-write-chunks", "--no-header-miss-coalescing"}))
		assert.True(t, cmd.gcpCmd.eagerWriteChunks)
		assert.True(t, cmd.gcpCmd.noHeaderMissCoalescing)
	})
}

func TestGCPCmd_RequiredFlags(t *testing.T) {
	c := &gcpCmd{serverCmd: &serverCmd{}}
	err := c.run(t.Context())
	require.Error(t, err)
	assert.Equal(t, "missing required flag(s): --project, --instance, --bucket", err.Error())

	c.project = "p"
	assert.EqualError(t, c.validate(), "missing required flag(s): --instance, --bucket")

	c.instance = "i"
	c.bucket = "b"
	assert.NoError(t, c.validate())
}
