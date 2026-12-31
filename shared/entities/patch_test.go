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

package entities

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func SlowPathDiff(a, b string) string {
	if a == "" {
		return b
	}
	r, err := filepath.Rel(path.Join(a, ".."), b)
	if err != nil || len(r) > len(b) {
		return "/" + strings.TrimPrefix(b, "/")
	}
	return r
}

func SlowPathApply(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	if b[0] == '/' {
		return b[1:]
	}
	return path.Join(a, "..", b)
}

func TestPathDiff(t *testing.T) {
	tests := []struct {
		name     string
		a        string
		b        string
		expected string
	}{
		{"empty a and b", "", "", ""},
		{"empty a", "", "x/y", "x/y"},
		{"empty b", "x/y", "", "/"},
		{"sibling", "a/b/c/d", "a/b/c/e", "e"},
		{"parent dir", "a/b/c/d", "a/b/e/f", "../e/f"},
		{"child dir", "a/b/c/d", "a/b/c/d/e", "d/e"},
		{"shorter absolute", "a/b/c/d/e/f", "a/g", "/a/g"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, SlowPathDiff(tc.a, tc.b))
			assert.Equal(t, tc.expected, PathDiff(tc.a, tc.b))
		})
	}
}

func TestPathApply(t *testing.T) {
	tests := []struct {
		name     string
		a        string
		b        string
		expected string
	}{
		{"empty a and b", "", "", ""},
		{"empty a", "", "x/y", "x/y"},
		{"sibling", "a/b/c/d", "e", "a/b/c/e"},
		{"child dir", "a/b/c/d", "d/e", "a/b/c/d/e"},
		{"parent dirs", "a/b/c", "../../e", "e"},
		{"absolute path", "a/b/c/d", "/d/e", "d/e"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, SlowPathApply(tc.a, tc.b))
			assert.Equal(t, tc.expected, PathApply(tc.a, tc.b))
		})
	}
}

func TestPatchMarshal(t *testing.T) {
	patch := Patch{
		{
			Path:  "out/abc",
			Mode:  FileModeRegular,
			Hash:  NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"),
			Size:  0,
			State: PatchEntryStateDep,
		},
		{
			Path:  "out/def",
			Mode:  FileModeExecutable,
			Hash:  NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"),
			Size:  1234,
			State: PatchEntryStateIn,
		},
	}

	result, err := json.Marshal(patch)
	require.NoError(t, err)
	assert.Equal(t, `[["out/abc","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","4"],["def","x","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","1234","3"]]`, string(result))
}

func TestPatchUnmarshal(t *testing.T) {
	var patch Patch
	err := json.Unmarshal(
		[]byte(`[["out/abc","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","4"],["def","x","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","1234","3"]]`),
		&patch,
	)
	require.NoError(t, err)
	assert.Equal(t, Patch{
		{
			Path:  "out/abc",
			Mode:  FileModeRegular,
			Hash:  NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"),
			Size:  0,
			State: PatchEntryStateDep,
		},
		{
			Path:  "out/def",
			Mode:  FileModeExecutable,
			Hash:  NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"),
			Size:  1234,
			State: PatchEntryStateIn,
		},
	}, patch)
}

func TestDeletePatchMarshal(t *testing.T) {
	patch := DeletePatch{
		"",
		"a/b/c/d",
		"a/b/c/d/e",
		"a/b/c/d/f",
		"g",
		"g/h/i",
	}

	result, err := json.Marshal(patch)
	require.NoError(t, err)
	assert.Equal(t, `["","a/b/c/d","d/e","f","/g","g/h/i"]`, string(result))
}

func TestDeletePatchUnmarshal(t *testing.T) {
	var patch DeletePatch
	err := json.Unmarshal(
		[]byte(`["", "a/b/c/d","d/e","f","/g","g/h/i"]`),
		&patch,
	)
	require.NoError(t, err)

	assert.Equal(t, DeletePatch{
		"",
		"a/b/c/d",
		"a/b/c/d/e",
		"a/b/c/d/f",
		"g",
		"g/h/i",
	}, patch)
}

// We shouldn't be able to override a state set by tap.
func TestPatchStateOverrideTapState(t *testing.T) {
	tests := []struct {
		name         string
		initialState PatchEntryState
		newState     PatchEntryState
		wantState    PatchEntryState
	}{
		{
			name:         "auto_snapshot_not_overridden_by_in",
			initialState: PatchEntryInfoAutoSnapshot,
			newState:     PatchEntryStateIn,
			wantState:    PatchEntryInfoAutoSnapshot,
		},
		{
			name:         "temp_path_not_overridden_by_in",
			initialState: PatchEntryInfoTempPath,
			newState:     PatchEntryStateIn,
			wantState:    PatchEntryInfoTempPath,
		},
		{
			name:         "temp_path_not_overridden_by_out",
			initialState: PatchEntryInfoTempPath,
			newState:     PatchEntryStateOut,
			wantState:    PatchEntryInfoTempPath,
		},
		{
			name:         "temp_path_not_overridden_by_dir",
			initialState: PatchEntryInfoTempPath,
			newState:     PatchEntryStateDir,
			wantState:    PatchEntryInfoTempPath,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.initialState.IsStateSetByTap() {
				t.Errorf("(%v).IsStateSetByTap() = false, want true", tc.initialState)
			}
			pe := &PatchEntry{State: tc.initialState}
			pe.SetState(tc.newState)
			if pe.State != tc.wantState {
				t.Errorf("PatchEntry{State: %v}.SetState(%v) resulted in State = %v, want %v", tc.initialState, tc.newState, pe.State, tc.wantState)
			}
		})
	}
}

func TestPatchEntryStateTempPathNamingAndJSON(t *testing.T) {
	if got, want := PatchEntryInfoTempPath.String(), "temp-path"; got != want {
		t.Errorf("PatchEntryInfoTempPath.String() = %q, want %q", got, want)
	}

	gotState, err := PatchEntryStateByName("temp-path")
	if err != nil {
		t.Errorf("PatchEntryStateByName(%q) unexpected error: %v", "temp-path", err)
	} else if gotState != PatchEntryInfoTempPath {
		t.Errorf("PatchEntryStateByName(%q) = %v, want %v", "temp-path", gotState, PatchEntryInfoTempPath)
	}

	if PatchEntryStateIn.IsStateSetByTap() {
		t.Errorf("PatchEntryStateIn.IsStateSetByTap() = true, want false")
	}

	wantPatch := Patch{
		{
			Path:  "out/soong/.temp/foo.tmp",
			Mode:  FileModeRegular,
			Hash:  NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"),
			Size:  16,
			State: PatchEntryInfoTempPath,
		},
	}
	data, err := json.Marshal(wantPatch)
	if err != nil {
		t.Fatalf("json.Marshal(%v) unexpected error: %v", wantPatch, err)
	}
	wantJSON := `[["out/soong/.temp/foo.tmp","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","16","23"]]`
	if string(data) != wantJSON {
		t.Errorf("json.Marshal(%v) = %s, want %s", wantPatch, data, wantJSON)
	}

	var gotPatch Patch
	if err := json.Unmarshal(data, &gotPatch); err != nil {
		t.Fatalf("json.Unmarshal(%s) unexpected error: %v", data, err)
	}
	if len(gotPatch) != 1 || *gotPatch[0] != *wantPatch[0] {
		t.Errorf("json.Unmarshal(%s) = %+v, want %+v", data, gotPatch, wantPatch)
	}
}

// We should be able to override a state that is found to be different later
// Use case is that eval response post processing might mark something as an extra read/write
// but then find it in a symlink, depfile, etc. and change the state.
func TestPatchStateOverrideExtraRead(t *testing.T) {
	pe := &PatchEntry{
		State: PatchEntryStateExtraRead,
	}
	pe.SetState(PatchEntryStateDep)
	assert.Equal(t, PatchEntryStateDep, pe.State)
}

func TestChrootTransform(t *testing.T) {
	assert.Equal(t, "chroot", ChrootTransform("/chroot", ""))
	assert.Equal(t, "", ChrootTransform("/chroot/", "chroot"))
	assert.Equal(t, "", ChrootTransform("/chroot", "chroot"))
	assert.Equal(t, "../chroot_file", ChrootTransform("/chroot_file", "chroot"))
	assert.Equal(t, "../chroot_file", ChrootTransform("chroot_file", "chroot"))
	assert.Equal(t, "a/b/c", ChrootTransform("/chroot/a/b/c", "chroot"))
	assert.Equal(t, "a/b/c", ChrootTransform("chroot/a/b/c", "chroot"))
	assert.Equal(t, "../a/b/c", ChrootTransform("/a/b/c", "chroot"))
	assert.Equal(t, "../a/b/c", ChrootTransform("a/b/c", "chroot"))
}

func TestPatchUnmarshalEmptyAndNull(t *testing.T) {
	var patch Patch
	err := json.Unmarshal([]byte("[]"), &patch)
	require.NoError(t, err)
	assert.Empty(t, patch)

	patch = Patch{{Path: "foo"}}
	err = json.Unmarshal([]byte("null"), &patch)
	require.NoError(t, err)
	assert.Nil(t, patch)
}

func TestPatchUnmarshalEscapes(t *testing.T) {
	data := []byte(`[["out/\u0061bc\nfile","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","100","4"]]`)
	var patch Patch
	err := json.Unmarshal(data, &patch)
	require.NoError(t, err)
	require.Len(t, patch, 1)
	assert.Equal(t, "out/abc\nfile", patch[0].Path)
	assert.Equal(t, FileModeRegular, patch[0].Mode)
	assert.Equal(t, int64(100), patch[0].Size)
	assert.Equal(t, PatchEntryStateDep, patch[0].State)
}

func TestPatchUnmarshalErrors(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{"empty input", ""},
		{"not json", "abc"},
		{"not array", `{"a":1}`},
		{"entry not array", `["not an array"]`},
		{"entry too few fields", `[["a","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0"]]`},
		{"entry zero fields", `[[]]`},
		{"entry too many fields", `[["a","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","0","extra"]]`},
		{"non-string field", `[["a",123,"e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","0"]]`},
		{"invalid mode", `[["a","invalid","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","0"]]`},
		{"invalid hash length", `[["a","f","short","0","0"]]`},
		{"invalid hash hex", `[["a","f","g69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","0"]]`},
		{"invalid size", `[["a","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","notanumber","0"]]`},
		{"invalid state", `[["a","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","notanumber"]]`},
		{"trailing data", `[["a","f","e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","0","0"]] 123`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var patch Patch
			err := json.Unmarshal([]byte(tc.json), &patch)
			assert.Error(t, err)
		})
	}
}

func BenchmarkPatchUnmarshal(b *testing.B) {
	const n = 1000
	p := make(Patch, n)
	h := NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	for i := 0; i < n; i++ {
		p[i] = &PatchEntry{
			Path:  fmt.Sprintf("out/dir%d/file%d.o", i%20, i),
			Mode:  FileModeRegular,
			Hash:  h,
			Size:  int64(i * 100),
			State: PatchEntryState(i % 15),
		}
	}
	data, err := json.Marshal(p)
	require.NoError(b, err)

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		var res Patch
		if err := json.Unmarshal(data, &res); err != nil {
			b.Fatal(err)
		}
	}
}

func TestPatchMarshalEmptyAndNil(t *testing.T) {
	var pNil Patch
	data, err := json.Marshal(pNil)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(data))

	pEmpty := Patch{}
	data, err = json.Marshal(pEmpty)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(data))
}

func TestPatchMarshalSpecialCharacters(t *testing.T) {
	patch := Patch{
		{
			Path:  "out/path with spaces/and\nnewline/and\"quotes\"",
			Mode:  FileModeRegular,
			Hash:  NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"),
			Size:  42,
			State: PatchEntryStateIn,
		},
	}
	data, err := json.Marshal(patch)
	require.NoError(t, err)

	var recovered Patch
	err = json.Unmarshal(data, &recovered)
	require.NoError(t, err)
	require.Len(t, recovered, 1)
	assert.Equal(t, patch[0].Path, recovered[0].Path)
	assert.Equal(t, patch[0].Mode, recovered[0].Mode)
	assert.Equal(t, patch[0].Hash, recovered[0].Hash)
	assert.Equal(t, patch[0].Size, recovered[0].Size)
	assert.Equal(t, patch[0].State, recovered[0].State)
}

func TestPatchMarshalRoundTrip(t *testing.T) {
	const n = 50
	p := make(Patch, n)
	h := NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	for i := 0; i < n; i++ {
		p[i] = &PatchEntry{
			Path:  fmt.Sprintf("out/dir%d/file%d.o", i%5, i),
			Mode:  FileModeRegular,
			Hash:  h,
			Size:  int64(i * 100),
			State: PatchEntryState(i % 15),
		}
	}

	data, err := json.Marshal(p)
	require.NoError(t, err)

	var recovered Patch
	err = json.Unmarshal(data, &recovered)
	require.NoError(t, err)

	// Since Marshal sorts the patch, sort the original before comparing
	p.sort()
	assert.Equal(t, p, recovered)
}

func BenchmarkPatchMarshal(b *testing.B) {
	const n = 1000
	p := make(Patch, n)
	h := NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	for i := 0; i < n; i++ {
		p[i] = &PatchEntry{
			Path:  fmt.Sprintf("out/dir%d/file%d.o", i%20, i),
			Mode:  FileModeRegular,
			Hash:  h,
			Size:  int64(i * 100),
			State: PatchEntryState(i % 15),
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		_, err := json.Marshal(p)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPatchMarshalDirect(b *testing.B) {
	const n = 1000
	p := make(Patch, n)
	h := NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	for i := 0; i < n; i++ {
		p[i] = &PatchEntry{
			Path:  fmt.Sprintf("out/dir%d/file%d.o", i%20, i),
			Mode:  FileModeRegular,
			Hash:  h,
			Size:  int64(i * 100),
			State: PatchEntryState(i % 15),
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		_, err := p.MarshalJSON()
		if err != nil {
			b.Fatal(err)
		}
	}
}
