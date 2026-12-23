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

package fs

import (
	iofs "io/fs"
	"testing"

	"github.com/stretchr/testify/require"
)

func collectTapTrack(t *testing.T, tr *TapTrack) map[string]iofs.FileMode {
	t.Helper()
	got := make(map[string]iofs.FileMode)
	err := tr.Walk(func(path string, mode iofs.FileMode) error {
		got[path] = mode
		return nil
	})
	require.NoError(t, err)
	return got
}

func TestTapTrack(t *testing.T) {
	t.Run("add-dir-preserves-children", func(t *testing.T) {
		tr := NewTapTrack()
		tr.Add("/a/b", iofs.ModeDir|0755)
		tr.Add("/a/b/c", 0644)
		tr.Add("/a/b", iofs.ModeDir|0700)

		want := map[string]iofs.FileMode{
			"/a/b":   iofs.ModeDir | 0700,
			"/a/b/c": 0644,
		}
		require.Equal(t, want, collectTapTrack(t, tr))
	})

	t.Run("add-explicit-dir-over-auto-parent-preserves-children", func(t *testing.T) {
		tr := NewTapTrack()
		tr.Add("/a/b/c", 0644)
		tr.Add("/a/b", iofs.ModeDir|0755)

		want := map[string]iofs.FileMode{
			"/a/b":   iofs.ModeDir | 0755,
			"/a/b/c": 0644,
		}
		require.Equal(t, want, collectTapTrack(t, tr))
	})
}
