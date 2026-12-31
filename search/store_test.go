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

package search

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestSplitMountQualifier(t *testing.T) {
	t.Parallel()
	tree := entities.NewHash("0123456789abcdef0123456789abcdef01234567")

	tests := []struct {
		name      string
		qual      string
		wantMount string
		wantHash  entities.Hash
		wantOK    bool
	}{
		{name: "empty", qual: "", wantOK: false},
		{name: "bare_mount", qual: "bare/mount", wantOK: false},
		{name: "empty_mount", qual: "@" + tree.String(), wantOK: false},
		{name: "uppercase_hex", qual: "m@" + strings.Repeat("A", entities.HashHexSize), wantOK: false},
		{name: "short_hex_39", qual: "m@" + strings.Repeat("a", entities.HashHexSize-1), wantOK: false},
		{name: "long_hex_41", qual: "m@" + strings.Repeat("a", entities.HashHexSize+1), wantOK: false},
		{name: "non_hex", qual: "m@" + strings.Repeat("g", entities.HashHexSize), wantOK: false},
		{name: "zero_hash_splits", qual: "m@" + entities.ZeroHash.String(), wantMount: "m", wantHash: entities.ZeroHash, wantOK: true},
		{name: "canonical", qual: "frameworks/base@" + tree.String(), wantMount: "frameworks/base", wantHash: tree, wantOK: true},
		{name: "embedded_at_in_mount", qual: "vendor/pkg@1.0@" + tree.String(), wantMount: "vendor/pkg@1.0", wantHash: tree, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotMount, gotHash, gotOK := SplitMountQualifier(tc.qual)
			require.Equal(t, tc.wantOK, gotOK, "SplitMountQualifier(%q)", tc.qual)
			require.Equal(t, tc.wantMount, gotMount, "SplitMountQualifier(%q)", tc.qual)
			require.Equal(t, tc.wantHash, gotHash, "SplitMountQualifier(%q)", tc.qual)
		})
	}
}

func TestValidateMountPathAndPrefixMatching(t *testing.T) {
	t.Parallel()
	tree := entities.NewHash("1111111111111111111111111111111111111111")

	validPaths := []string{"art", "frameworks/base", "vendor/pkg@1.0"}
	for _, mp := range validPaths {
		require.NoError(t, validateMountPath(mp), "validateMountPath(%q)", mp)
	}

	invalidPaths := []string{
		"",
		"/",
		"/frameworks/base",
		"frameworks/base/",
		"frameworks//base",
		".",
		"..",
		"../frameworks",
		"frameworks/../base",
		VersionedMountQualifier("m", tree),
	}
	for _, mp := range invalidPaths {
		require.ErrorIs(t, validateMountPath(mp), ErrInvalidIndexInput, "validateMountPath(%q)", mp)
	}

	prefixTests := []struct {
		name      string
		prefix    string
		mountPath string
		wantMatch bool
		wantErr   bool
	}{
		{name: "empty_matches_all", prefix: "", mountPath: "art", wantMatch: true},
		{name: "exact_no_slash", prefix: "frameworks/base", mountPath: "frameworks/base", wantMatch: true},
		{name: "exact_trailing_slash", prefix: "frameworks/base/", mountPath: "frameworks/base", wantMatch: true},
		{name: "child_with_slash", prefix: "device/", mountPath: "device/generic/goldfish", wantMatch: true},
		{name: "child_without_slash", prefix: "device", mountPath: "device/generic/goldfish", wantMatch: true},
		{name: "sibling_boundary_rejected", prefix: "art", mountPath: "art-tools", wantMatch: false},
		{name: "sibling_boundary_rejected_slash", prefix: "art/", mountPath: "art-tools", wantMatch: false},
		{name: "at_prefix_no_match", prefix: "vendor/pkg@a", mountPath: "vendor/pkg", wantMatch: false},
		{name: "at_prefix_exact_match", prefix: "vendor/pkg@1.0", mountPath: "vendor/pkg@1.0", wantMatch: true},
		{name: "root_slash_invalid", prefix: "/", wantErr: true},
		{name: "leading_slash_invalid", prefix: "/device", wantErr: true},
		{name: "dotdot_invalid", prefix: "../device", wantErr: true},
		{name: "double_slash_invalid", prefix: "device//generic", wantErr: true},
	}
	for _, tc := range prefixTests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			norm, err := normalizeMountPathPrefix(tc.prefix)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidIndexInput)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantMatch, matchMountPathPrefix(tc.mountPath, norm))
		})
	}
}

func TestBranchIndexCheckpoints(t *testing.T) {
	t.Parallel()
	tree := entities.NewHash("1111111111111111111111111111111111111111")
	other := entities.NewHash("2222222222222222222222222222222222222222")
	hist := entities.NewHash("3333333333333333333333333333333333333333")
	doubleVer := VersionedMountQualifier(VersionedMountQualifier("m", tree), other)

	bi := newBranchIndex()
	require.ErrorIs(t, bi.addCheckpointCell("m", []byte("{corrupt")), ErrCorruptIndex)
	require.ErrorIs(t, bi.addCheckpointCell("__sync_trigrams_v2__", []byte("1")), ErrCorruptIndex)
	require.ErrorIs(t, bi.addCheckpointCell("m", []byte("null")), ErrCorruptIndex)
	require.ErrorIs(t, bi.add(doubleVer, IndexedProjectMeta{MountPath: VersionedMountQualifier("m", tree), TreeHash: other}), ErrCorruptIndex)
	require.ErrorIs(t, bi.add(VersionedMountQualifier("m", other), IndexedProjectMeta{MountPath: "m", TreeHash: tree}), ErrCorruptIndex)
	require.ErrorIs(t, bi.add(VersionedMountQualifier("other", tree), IndexedProjectMeta{MountPath: "m", TreeHash: tree}), ErrCorruptIndex)
	require.ErrorIs(t, bi.add("other", IndexedProjectMeta{MountPath: "m", TreeHash: tree}), ErrCorruptIndex)
	require.ErrorIs(t, bi.add("m", IndexedProjectMeta{MountPath: "m"}), ErrCorruptIndex)
	require.ErrorIs(t, bi.add("m/", IndexedProjectMeta{MountPath: "m/", TreeHash: tree}), ErrCorruptIndex)
	require.Empty(t, bi.Heads)
	require.Empty(t, bi.Trees)

	headMeta := IndexedProjectMeta{Project: "p1", MountPath: "m", TreeHash: tree, FileCount: 2}
	headBytes, err := json.Marshal(headMeta)
	require.NoError(t, err)
	require.NoError(t, bi.addCheckpointCell("m", headBytes))
	require.NoError(t, bi.addCheckpointCell(VersionedMountQualifier("m", tree), headBytes))

	// A second tree on the same mount deduplicates in ProjectCount.
	olderMeta := IndexedProjectMeta{Project: "p1", MountPath: "m", TreeHash: other, FileCount: 1}
	olderBytes, err := json.Marshal(olderMeta)
	require.NoError(t, err)
	require.NoError(t, bi.addCheckpointCell(VersionedMountQualifier("m", other), olderBytes))

	// A HistoricalOnly mount present only in Trees counts as a distinct project.
	histMeta := IndexedProjectMeta{Project: "p2", MountPath: "hist/only", TreeHash: hist, FileCount: 1, HistoricalOnly: true}
	histBytes, err := json.Marshal(histMeta)
	require.NoError(t, err)
	require.NoError(t, bi.addCheckpointCell(VersionedMountQualifier("hist/only", hist), histBytes))

	gotHead, ok := bi.Head("m")
	require.True(t, ok)
	require.Equal(t, headMeta, gotHead)
	_, ok = bi.Head("hist/only")
	require.False(t, ok)

	gotTree, ok := bi.Tree("hist/only", hist)
	require.True(t, ok)
	require.Equal(t, histMeta, gotTree)
	_, ok = bi.Tree("m", hist)
	require.False(t, ok)

	require.Equal(t, 2, bi.ProjectCount())
}

func TestFlatDeepTreeJSONSchemaOmitsFullPath(t *testing.T) {
	t.Parallel()
	tree := entities.NewHash("1111111111111111111111111111111111111111")
	deep := entities.NewHash("2222222222222222222222222222222222222222")
	blob := entities.NewHash("3333333333333333333333333333333333333333")

	flat := FlatDeepTree{
		TreeHash:     tree,
		DeepTreeHash: deep,
		Files: []FlatFileEntry{{
			Ordinal:  0,
			RelPath:  "Android.bp",
			FullPath: "device/generic/goldfish/Android.bp",
			BlobHash: blob,
			Mode:     entities.FileModeRegular,
			Size:     128,
		}},
	}
	raw, err := json.Marshal(flat)
	require.NoError(t, err)
	jsonStr := string(raw)
	require.Contains(t, jsonStr, `"tree_hash"`)
	require.Contains(t, jsonStr, `"deeptree_hash"`)
	require.Contains(t, jsonStr, `"rel_path"`)
	require.Contains(t, jsonStr, `"blob_hash"`)
	require.NotContains(t, jsonStr, "FullPath")
	require.NotContains(t, jsonStr, "device/generic/goldfish/Android.bp")

	var decoded FlatDeepTree
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, tree, decoded.TreeHash)
	require.Equal(t, deep, decoded.DeepTreeHash)
	require.Len(t, decoded.Files, 1)
	require.Equal(t, "Android.bp", decoded.Files[0].RelPath)
	require.Empty(t, decoded.Files[0].FullPath)
	require.Equal(t, blob, decoded.Files[0].BlobHash)
}
