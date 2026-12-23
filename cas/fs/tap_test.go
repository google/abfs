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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/hash/hashers/sha1"
)

func TestTapFetchFailure_String(t *testing.T) {
	hasher := sha1.NewHasher()
	h, err := hasher.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)

	tests := []struct {
		name    string
		failure TapFetchFailure
		want    string
	}{
		{
			name: "hash_failure",
			failure: TapFetchFailure{
				Path: "src/missing.c",
				Hash: h,
			},
			want: "src/missing.c (hash aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa)",
		},
		{
			name: "ari_failure",
			failure: TapFetchFailure{
				Path:  "prebuilt/tool",
				IsARI: true,
				ARI:   "rbe:deadbeef:256",
			},
			want: "prebuilt/tool (ari rbe:deadbeef:256)",
		},
		{
			name: "nil_hash_failure",
			failure: TapFetchFailure{
				Path: "src/unknown.c",
			},
			want: "src/unknown.c (hash unknown)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.failure.String())
		})
	}
}

func TestTapFetchFailureError_Error(t *testing.T) {
	hasher := sha1.NewHasher()
	h, err := hasher.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	require.NoError(t, err)

	makeFailures := func(n int) []TapFetchFailure {
		failures := make([]TapFetchFailure, n)
		for i := range n {
			failures[i] = TapFetchFailure{
				Path: fmt.Sprintf("src/file%d.c", i),
				Hash: h,
			}
		}
		return failures
	}

	t.Run("zero_failures", func(t *testing.T) {
		err := &TapFetchFailureError{}
		require.Equal(t, ErrTapFetchFailure.Error(), err.Error())
		require.True(t, errors.Is(err, ErrTapFetchFailure))
	})

	t.Run("single_failure", func(t *testing.T) {
		err := &TapFetchFailureError{Failures: makeFailures(1)}
		require.Equal(
			t,
			"cacheman failed to retrieve file from remote storage: src/file0.c (hash bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb)",
			err.Error(),
		)
		require.True(t, errors.Is(err, ErrTapFetchFailure))
	})

	t.Run("exact_display_limit_no_truncation", func(t *testing.T) {
		failures := makeFailures(maxDisplayedFetchFailures)
		err := &TapFetchFailureError{Failures: failures}

		var want strings.Builder
		fmt.Fprintf(&want, "cacheman failed to retrieve %d files from remote storage:", maxDisplayedFetchFailures)
		for _, f := range failures {
			fmt.Fprintf(&want, "\n  - %s", f)
		}

		got := err.Error()
		require.Equal(t, want.String(), got)
		require.NotContains(t, got, "... and")
	})

	t.Run("exceeds_display_limit_truncates", func(t *testing.T) {
		extra := 3
		total := maxDisplayedFetchFailures + extra
		failures := makeFailures(total)
		err := &TapFetchFailureError{Failures: failures}

		var want strings.Builder
		fmt.Fprintf(&want, "cacheman failed to retrieve %d files from remote storage:", total)
		for _, f := range failures[:maxDisplayedFetchFailures] {
			fmt.Fprintf(&want, "\n  - %s", f)
		}
		fmt.Fprintf(&want, "\n  ... and %d more", extra)

		got := err.Error()
		require.Equal(t, want.String(), got)
		require.NotContains(t, got, fmt.Sprintf("src/file%d.c", maxDisplayedFetchFailures))
	})
}
