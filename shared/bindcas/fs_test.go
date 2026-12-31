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

package bindcas

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/instance"
)

func TestCheckMaxMounts_ConfigFiltering(t *testing.T) {
	require := require.New(t)

	// Nil config is a no-op.
	require.NoError(CheckMaxMounts(nil))

	// Non-kmod (ext) attaches to an existing mount rather than creating one.
	require.NoError(CheckMaxMounts(&instance.Config{
		FSType:    instance.CASFSTypeExt,
		CacheDir:  "/nonexistent/cache",
		MaxMounts: 1,
	}))

	// MaxMounts == 0 disables the limit.
	require.NoError(CheckMaxMounts(&instance.Config{
		FSType:    instance.CASFSTypeKmod,
		CacheDir:  "/nonexistent/cache",
		MaxMounts: 0,
	}))
}

func TestCheckMaxMounts(t *testing.T) {
	t.Run("below limit allowed", func(t *testing.T) {
		err := checkMaxMounts(
			"/cache",
			2,
			func(string) (map[string]bool, error) {
				return map[string]bool{"abfs_mnt_a": true}, nil
			},
		)
		require.NoError(t, err)
	})

	t.Run("at limit rejected", func(t *testing.T) {
		err := checkMaxMounts(
			"/cache",
			2,
			func(string) (map[string]bool, error) {
				return map[string]bool{"abfs_mnt_a": true, "abfs_mnt_b": true}, nil
			},
		)
		var ce *clierr.CLIError
		require.ErrorAs(t, err, &ce)
		require.Contains(t, err.Error(), "2/2")
	})

	t.Run("above limit rejected", func(t *testing.T) {
		err := checkMaxMounts(
			"/cache",
			1,
			func(string) (map[string]bool, error) {
				return map[string]bool{"abfs_mnt_a": true, "abfs_mnt_b": true}, nil
			},
		)
		require.ErrorContains(t, err, "2/1")
	})

	t.Run("zero maxMounts means unlimited", func(t *testing.T) {
		err := checkMaxMounts(
			"/cache",
			0,
			func(string) (map[string]bool, error) {
				t.Fatal("activeFn should not be called when maxMounts == 0")
				return nil, nil
			},
		)
		require.NoError(t, err)
	})

	t.Run("activeFn error propagated", func(t *testing.T) {
		err := checkMaxMounts(
			"/cache",
			2,
			func(string) (map[string]bool, error) {
				return nil, errors.New("mountinfo failure")
			},
		)
		require.ErrorContains(t, err, "mountinfo failure")
	})
}
