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

package cacheman

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestCleanCmd_RegisterFlagsAndRunAris(t *testing.T) {
	c, cacheDir := setupTestCachemanCmd(t)
	clean := NewCleanCmd(c)
	clean.Config = c.Instance.Config

	fl := pflag.NewFlagSet("clean", pflag.ContinueOnError)
	clean.RegisterFlags(fl)
	require.NoError(t, fl.Parse([]string{"--aris", "-f", "-n", "2"}))
	require.True(t, clean.cleanAris)
	require.True(t, clean.force)

	// Populate aris directory with a regular file inside a shard directory.
	ariShard := filepath.Join(cacheDir, "aris", "123")
	require.NoError(t, os.MkdirAll(ariShard, 0755))
	ariFile := filepath.Join(ariShard, "4567890abcdef1234567890abcdef12345678")
	require.NoError(t, os.WriteFile(ariFile, []byte("ari-data"), 0644))

	require.NoError(t, clean.run(context.Background()))

	_, err := os.Stat(ariFile)
	require.True(t, entities.IsNotExist(err), "cleanCmd.run with --aris must delete regular files in aris/")
	_, err = os.Stat(ariShard)
	require.NoError(t, err, "cleanCmd.run must preserve aris shard directories")
}

func TestCleanCmd_RunHashesRemovesAris(t *testing.T) {
	c, cacheDir := setupTestCachemanCmd(t)
	clean := NewCleanCmd(c)
	clean.Config = c.Instance.Config
	clean.workers = 2
	hashStr := "1234567890abcdef1234567890abcdef12345678"
	clean.hashes = []string{hashStr}

	ariShard := filepath.Join(cacheDir, "aris", hashStr[:3])
	require.NoError(t, os.MkdirAll(ariShard, 0755))
	ariFile := filepath.Join(ariShard, hashStr[3:])
	require.NoError(t, os.WriteFile(ariFile, []byte("ari-hash-data"), 0644))

	require.NoError(t, clean.run(context.Background()))

	_, err := os.Stat(ariFile)
	require.True(t, entities.IsNotExist(err), "cleanCmd.run with --hash must delete corresponding file in aris/")
}
