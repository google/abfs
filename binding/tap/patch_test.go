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

package tap

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/abfs/shared/entities"
)

func TestResolveTmpPath(t *testing.T) {
	tests := []struct {
		name   string
		tmpDir string
		cwd    string
		prefix string
		want   string
	}{
		{
			name:   "empty_tmpdir",
			tmpDir: "",
			cwd:    "/mnt/ws",
			want:   "",
		},
		{
			name:   "relative_tmpdir",
			tmpDir: "out/soong/.temp",
			cwd:    "/mnt/ws",
			want:   "out/soong/.temp",
		},
		{
			name:   "relative_tmpdir_cleaned",
			tmpDir: "./out/soong/.temp/",
			cwd:    "/mnt/ws",
			prefix: "chroot",
			want:   "chroot/out/soong/.temp",
		},
		{
			name:   "abs_tmpdir_under_cwd",
			tmpDir: "/mnt/ws/out/soong/.temp",
			cwd:    "/mnt/ws",
			want:   "out/soong/.temp",
		},
		{
			name:   "abs_tmpdir_under_cwd_with_chroot_prefix",
			tmpDir: "/mnt/ws/chroot/out/soong/.temp",
			cwd:    "/mnt/ws/chroot",
			prefix: "chroot",
			want:   "chroot/out/soong/.temp",
		},
		{
			name:   "abs_tmpdir_under_nsjail_src",
			tmpDir: "/src/out/soong/.temp",
			cwd:    "/src",
			prefix: "chroot",
			want:   "chroot/out/soong/.temp",
		},
		{
			name:   "abs_tmpdir_under_nsjail_src_from_subdir",
			tmpDir: "/src/out/soong/.temp",
			cwd:    "/src/sub",
			prefix: "eval-1/src",
			want:   "eval-1/src/out/soong/.temp",
		},
		{
			name:   "external_system_tmp_ignored",
			tmpDir: "/tmp",
			cwd:    "/mnt/ws",
			want:   "",
		},
		{
			name:   "parent_tmp_containing_cwd_ignored",
			tmpDir: "/tmp",
			cwd:    "/tmp/test-mnt",
			want:   "",
		},
		{
			name:   "tmpdir_equal_to_cwd_ignored",
			tmpDir: "/mnt/ws",
			cwd:    "/mnt/ws",
			want:   "",
		},
		{
			name:   "relative_parent_escape_ignored",
			tmpDir: "../outside",
			cwd:    "/mnt/ws",
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveTmpPath(tc.tmpDir, tc.cwd, tc.prefix); got != tc.want {
				t.Errorf("resolveTmpPath(%q, %q, %q) = %q, want %q", tc.tmpDir, tc.cwd, tc.prefix, got, tc.want)
			}
		})
	}
}

func TestTapsPatchUnsetTmpDirDoesNotMarkTempPath(t *testing.T) {
	t.Setenv("TMPDIR", "")

	fileHash := entities.NewHash("da39a3ee5e6b4b0d3255bfef95601890afd80709")
	snap := &snapshot{
		hashStat: func(string) (*entities.HashStat, error) {
			return &entities.HashStat{
				Hash: fileHash,
				Mode: entities.FileModeRegular,
				Size: 10,
			}, nil
		},
	}
	s := newTapsPatch(snap, true, "out", tmpDirFromCmd(exec.Command("true")))

	events := []*entities.TapFSEntry{
		{Type: entities.TapFSOpenRead, Path: "src/input.cc", Mode: 0644, Hash: fileHash, Size: 10},
		{Type: entities.TapFSOpenWrite, Path: "out/target.o", Mode: 0644},
		{Type: entities.TapFSUnlink, Path: "out/old.o", Mode: 0644},
	}
	for _, ev := range events {
		if err := s.process(ev); err != nil {
			t.Fatalf("s.process(%+v) unexpected error: %v", ev, err)
		}
	}

	res := &entities.TapCmdResult{}
	if err := updateResult(res, s, snap, 1); err != nil {
		t.Fatalf("updateResult() unexpected error: %v", err)
	}

	if len(res.ReadPatch) != 1 || res.ReadPatch[0].State != entities.PatchEntryStateUnassigned {
		t.Errorf("ReadPatch = %+v, want 1 unassigned entry", res.ReadPatch)
	}
	if len(res.WritePatch) != 1 || res.WritePatch[0].State != entities.PatchEntryStateUnassigned {
		t.Errorf("WritePatch = %+v, want 1 unassigned entry", res.WritePatch)
	}
	wantDeletes := entities.DeletePatch{"out/old.o"}
	if !slices.Equal(res.Deletes, wantDeletes) {
		t.Errorf("Deletes = %v, want %v", res.Deletes, wantDeletes)
	}
}

func TestTapsPatchTempPathWithChrootAndOperations(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Chdir(tmpRoot)
	t.Setenv("TMPDIR", filepath.Join(tmpRoot, "out/soong/.temp"))

	fileHash := entities.NewHash("da39a3ee5e6b4b0d3255bfef95601890afd80709")
	snap := &snapshot{
		prefix: "chroot",
		hashStat: func(string) (*entities.HashStat, error) {
			return &entities.HashStat{
				Hash: fileHash,
				Mode: entities.FileModeRegular,
				Size: 42,
			}, nil
		},
	}
	s := newTapsPatch(snap, true, "out", tmpDirFromCmd(exec.Command("true")))

	events := []*entities.TapFSEntry{
		// Exact temp directory read.
		{Type: entities.TapFSReadDir, Path: "chroot/out/soong/.temp", Mode: fs.ModeDir | 0755},
		// Dirty read inside TMPDIR under strict mode succeeds and is marked temp-path.
		{Type: entities.TapFSOpenRead, Path: "chroot/out/soong/.temp/preexisting.tmp", Mode: 0644, Dirty: true},
		// Stat inside TMPDIR is marked temp-path.
		{Type: entities.TapFSStat, Path: "chroot/out/soong/.temp/sbox", Mode: fs.ModeDir | 0755},
		// Sibling directory sharing string prefix is NOT treated as temp-path.
		{Type: entities.TapFSOpenRead, Path: "chroot/out/soong/.temp_other/input.txt", Mode: 0644, Hash: fileHash, Size: 5},
		// Ephemeral temp file created and unlinked is omitted from Deletes and WritePatch.
		{Type: entities.TapFSOpenWrite, Path: "chroot/out/soong/.temp/ephemeral.tmp", Mode: 0644},
		{Type: entities.TapFSUnlink, Path: "chroot/out/soong/.temp/ephemeral.tmp", Mode: 0644},
		// Atomic write-temp-then-rename to final target omits temp AuxPath from Deletes.
		{Type: entities.TapFSOpenWrite, Path: "chroot/out/soong/.temp/staging.tmp", Mode: 0644},
		{Type: entities.TapFSRename, AuxPath: "chroot/out/soong/.temp/staging.tmp", Path: "chroot/out/target.o", Mode: 0644},
		// Surviving temp directory and file in WritePatch get PatchEntryInfoTempPath.
		{Type: entities.TapFSMkdir, Path: "chroot/out/soong/.temp/leftover_dir", Mode: fs.ModeDir | 0755},
		{Type: entities.TapFSOpenWrite, Path: "chroot/out/soong/.temp/leftover_dir/file.tmp", Mode: 0644},
		// Non-temp delete is still recorded.
		{Type: entities.TapFSUnlink, Path: "chroot/out/stale.o", Mode: 0644},
	}

	for _, ev := range events {
		if err := s.process(ev); err != nil {
			t.Fatalf("s.process(%+v) unexpected error: %v", ev, err)
		}
	}

	res := &entities.TapCmdResult{}
	if err := updateResult(res, s, snap, 2); err != nil {
		t.Fatalf("updateResult() unexpected error: %v", err)
	}

	gotReads := make(map[string]entities.PatchEntryState, len(res.ReadPatch))
	for _, pe := range res.ReadPatch {
		gotReads[pe.Path] = pe.State
	}
	wantReads := map[string]entities.PatchEntryState{
		"chroot/out/soong/.temp":                 entities.PatchEntryInfoTempPath,
		"chroot/out/soong/.temp/preexisting.tmp": entities.PatchEntryInfoTempPath,
		"chroot/out/soong/.temp/sbox":            entities.PatchEntryInfoTempPath,
		"chroot/out/soong/.temp_other/input.txt": entities.PatchEntryStateUnassigned,
	}
	if len(gotReads) != len(wantReads) {
		t.Fatalf("ReadPatch states = %v, want %v", gotReads, wantReads)
	}
	for path, wantState := range wantReads {
		if gotState, ok := gotReads[path]; !ok || gotState != wantState {
			t.Errorf("ReadPatch[%q] state = %v (present=%v), want %v", path, gotState, ok, wantState)
		}
	}

	gotWrites := make(map[string]entities.PatchEntryState, len(res.WritePatch))
	for _, pe := range res.WritePatch {
		gotWrites[pe.Path] = pe.State
	}
	wantWrites := map[string]entities.PatchEntryState{
		"/chroot/out/target.o":                          entities.PatchEntryStateUnassigned,
		"/chroot/out/soong/.temp/leftover_dir":          entities.PatchEntryInfoTempPath,
		"/chroot/out/soong/.temp/leftover_dir/file.tmp": entities.PatchEntryInfoTempPath,
	}
	if len(gotWrites) != len(wantWrites) {
		t.Fatalf("WritePatch states = %v, want %v", gotWrites, wantWrites)
	}
	for path, wantState := range wantWrites {
		if gotState, ok := gotWrites[path]; !ok || gotState != wantState {
			t.Errorf("WritePatch[%q] state = %v (present=%v), want %v", path, gotState, ok, wantState)
		}
	}

	wantDeletes := entities.DeletePatch{"chroot/out/stale.o"}
	if !slices.Equal(res.Deletes, wantDeletes) {
		t.Errorf("Deletes = %v, want %v", res.Deletes, wantDeletes)
	}
}

func TestTapsPatchSymlinkedOutAndWorkspace(t *testing.T) {
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() unexpected error: %v", err)
	}

	// Real workspace at baseDir/real_ws, accessed via symlink baseDir/ws_link -> real_ws.
	// Inside real_ws, out -> out_target, and out_target/soong/.temp exists on disk.
	realWS := filepath.Join(baseDir, "real_ws")
	realTmp := filepath.Join(realWS, "out_target/soong/.temp")
	if err := os.MkdirAll(realTmp, 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) unexpected error: %v", realTmp, err)
	}
	if err := os.Symlink("out_target", filepath.Join(realWS, "out")); err != nil {
		t.Fatalf("os.Symlink(out) unexpected error: %v", err)
	}
	wsLink := filepath.Join(baseDir, "ws_link")
	if err := os.Symlink(realWS, wsLink); err != nil {
		t.Fatalf("os.Symlink(ws_link) unexpected error: %v", err)
	}

	// Set CWD to realWS while TMPDIR uses the symlinked workspace AND symlinked out dir.
	t.Chdir(realWS)
	t.Setenv("TMPDIR", filepath.Join(wsLink, "out/soong/.temp"))

	fileHash := entities.NewHash("da39a3ee5e6b4b0d3255bfef95601890afd80709")
	snap := &snapshot{
		prefix: "chroot",
		hashStat: func(string) (*entities.HashStat, error) {
			return &entities.HashStat{
				Hash: fileHash,
				Mode: entities.FileModeRegular,
				Size: 8,
			}, nil
		},
	}
	s := newTapsPatch(snap, true, "out", tmpDirFromCmd(exec.Command("true")))

	events := []*entities.TapFSEntry{
		// Resolved target directory operations from CASFS.
		{Type: entities.TapFSOpenRead, Path: "chroot/out_target/soong/.temp/read.tmp", Mode: 0644, Hash: fileHash, Size: 8},
		{Type: entities.TapFSOpenWrite, Path: "chroot/out_target/soong/.temp/ephemeral.tmp", Mode: 0644},
		{Type: entities.TapFSUnlink, Path: "chroot/out_target/soong/.temp/ephemeral.tmp", Mode: 0644},
		{Type: entities.TapFSOpenWrite, Path: "chroot/out_target/soong/.temp/kept.tmp", Mode: 0644},
		// Non-temp build output under out_target.
		{Type: entities.TapFSOpenWrite, Path: "chroot/out_target/obj/foo.o", Mode: 0644},
	}
	for _, ev := range events {
		if err := s.process(ev); err != nil {
			t.Fatalf("s.process(%+v) unexpected error: %v", ev, err)
		}
	}

	res := &entities.TapCmdResult{}
	if err := updateResult(res, s, snap, 1); err != nil {
		t.Fatalf("updateResult() unexpected error: %v", err)
	}

	if len(res.ReadPatch) != 1 || res.ReadPatch[0].State != entities.PatchEntryInfoTempPath {
		t.Errorf("ReadPatch = %+v, want 1 temp-path entry", res.ReadPatch)
	}
	if len(res.Deletes) != 0 {
		t.Errorf("Deletes = %v, want empty", res.Deletes)
	}

	gotWrites := make(map[string]entities.PatchEntryState, len(res.WritePatch))
	for _, pe := range res.WritePatch {
		gotWrites[pe.Path] = pe.State
	}
	wantWrites := map[string]entities.PatchEntryState{
		"/chroot/out_target/soong/.temp/kept.tmp": entities.PatchEntryInfoTempPath,
		"/chroot/out_target/obj/foo.o":            entities.PatchEntryStateUnassigned,
	}
	if len(gotWrites) != len(wantWrites) {
		t.Fatalf("WritePatch states = %v, want %v", gotWrites, wantWrites)
	}
	for path, wantState := range wantWrites {
		if gotState, ok := gotWrites[path]; !ok || gotState != wantState {
			t.Errorf("WritePatch[%q] state = %v (present=%v), want %v", path, gotState, ok, wantState)
		}
	}
}

func TestResolveTmpPathSymlinkTarget(t *testing.T) {
	wsDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() unexpected error: %v", err)
	}

	// Create out/soong/.real_temp and symlink out/soong/.temp -> .real_temp inside the mount.
	realTmp := filepath.Join(wsDir, "out/soong/.real_temp")
	if err := os.MkdirAll(realTmp, 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) unexpected error: %v", realTmp, err)
	}
	linkTmp := filepath.Join(wsDir, "out/soong/.temp")
	if err := os.Symlink(".real_temp", linkTmp); err != nil {
		t.Fatalf("os.Symlink(%q) unexpected error: %v", linkTmp, err)
	}

	if got, want := resolveTmpPath(linkTmp, wsDir, "chroot"), "chroot/out/soong/.real_temp"; got != want {
		t.Errorf("resolveTmpPath(%q, %q, %q) = %q, want %q", linkTmp, wsDir, "chroot", got, want)
	}

	// Symlink inside workspace pointing to an external temp directory outside workspace.
	extDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() unexpected error: %v", err)
	}
	extLink := filepath.Join(wsDir, "out/ext_tmp")
	if err := os.Symlink(extDir, extLink); err != nil {
		t.Fatalf("os.Symlink(%q) unexpected error: %v", extLink, err)
	}

	if got := resolveTmpPath(extLink, wsDir, ""); got != "" {
		t.Errorf("resolveTmpPath(%q, %q, %q) = %q, want empty", extLink, wsDir, "", got)
	}
}

func TestTmpDirFromCmd(t *testing.T) {
	t.Setenv("TMPDIR", "/env/tmp")

	tests := []struct {
		name string
		cmd  *exec.Cmd
		want string
	}{
		{
			name: "nil_cmd_falls_back_to_os_env",
			cmd:  nil,
			want: "/env/tmp",
		},
		{
			name: "nil_cmd_env_falls_back_to_os_env",
			cmd:  &exec.Cmd{},
			want: "/env/tmp",
		},
		{
			name: "cmd_env_overrides_os_env",
			cmd:  &exec.Cmd{Env: []string{"PATH=/usr/bin", "TMPDIR=/cmd/tmp"}},
			want: "/cmd/tmp",
		},
		{
			name: "cmd_env_duplicate_uses_last_entry",
			cmd:  &exec.Cmd{Env: []string{"TMPDIR=/first", "TMPDIR=/second"}},
			want: "/second",
		},
		{
			name: "non_nil_cmd_env_without_tmpdir_returns_empty",
			cmd:  &exec.Cmd{Env: []string{"PATH=/usr/bin"}},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tmpDirFromCmd(tc.cmd); got != tc.want {
				t.Errorf("tmpDirFromCmd(%+v) = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestTapsPatchFetchFailure(t *testing.T) {
	blobHash := entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	okHash := entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	t.Run("process_hash_fetch_failure_strips_prefix", func(t *testing.T) {
		s := newTapsPatch(&snapshot{prefix: "chroot"}, true, "out", "")
		err := s.process(&entities.TapFSEntry{
			Type: entities.TapFSFetchFailure,
			Path: "/chroot/external/gwp_asan/gwp_asan/common.h",
			Hash: blobHash,
			Mode: 0644,
			Size: 128,
		})
		if err == nil {
			t.Fatal("s.process() expected error, got nil")
		}
		if !errors.Is(err, entities.ErrTapFetchFailure) {
			t.Errorf("errors.Is(%v, ErrTapFetchFailure) = false, want true", err)
		}
		want := fmt.Sprintf("cacheman failed to retrieve file from remote storage: external/gwp_asan/gwp_asan/common.h (hash %s)", blobHash)
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
		if got := s.tapCounts[entities.TapFSFetchFailure]; got != 1 {
			t.Errorf("tapCounts[TapFSFetchFailure] = %d, want 1", got)
		}
		if len(s.reads) != 0 {
			t.Errorf("reads = %v, want empty", s.reads)
		}
	})

	t.Run("process_ari_fetch_failure_precedes_generic_ari_error", func(t *testing.T) {
		s := newTapsPatch(nil, true, "out", "")
		err := s.process(&entities.TapFSEntry{
			Type:  entities.TapFSFetchFailure,
			IsARI: true,
			Path:  "/prebuilt/tool",
			ARI:   "rbe:deadbeef:256",
			Mode:  0755,
			Size:  256,
		})
		if err == nil {
			t.Fatal("s.process() expected error, got nil")
		}
		if !errors.Is(err, entities.ErrTapFetchFailure) {
			t.Errorf("errors.Is(%v, ErrTapFetchFailure) = false, want true", err)
		}
		want := "cacheman failed to retrieve file from remote storage: prebuilt/tool (ari rbe:deadbeef:256)"
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
		if got := s.tapCounts[entities.TapFSFetchFailure]; got != 1 {
			t.Errorf("tapCounts[TapFSFetchFailure] = %d, want 1", got)
		}
	})

	t.Run("update_drains_deduplicates_and_avoids_raw_struct_dump", func(t *testing.T) {
		s := newTapsPatch(nil, true, "out", "")
		ch := make(chan *entities.TapFSEntry)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer close(ch)
			ch <- &entities.TapFSEntry{Type: entities.TapFSOpenRead, Path: "/src/ok.c", Hash: okHash, Mode: 0644, Size: 10}
			ch <- &entities.TapFSEntry{Type: entities.TapFSFetchFailure, Path: "/src/missing.c", Hash: blobHash, Mode: 0644, Size: 128}
			// Duplicate failure for the same path+hash should be deduplicated in the error report.
			ch <- &entities.TapFSEntry{Type: entities.TapFSFetchFailure, Path: "/src/missing.c", Hash: blobHash, Mode: 0644, Size: 128}
			ch <- &entities.TapFSEntry{Type: entities.TapFSFetchFailure, IsARI: true, Path: "/prebuilt/tool", ARI: "rbe:deadbeef:256", Mode: 0755, Size: 256}
			ch <- &entities.TapFSEntry{Type: entities.TapFSOpenRead, Path: "/src/after.c", Hash: okHash, Mode: 0644, Size: 20}
		}()

		err := s.update(false, ch)
		<-done

		if err == nil {
			t.Fatal("s.update() expected error, got nil")
		}
		if !errors.Is(err, entities.ErrTapFetchFailure) {
			t.Errorf("errors.Is(%v, ErrTapFetchFailure) = false, want true", err)
		}
		var fetchErr *entities.TapFetchFailureError
		if !errors.As(err, &fetchErr) {
			t.Fatalf("errors.As(%v, &TapFetchFailureError) = false, want true", err)
		}
		if len(fetchErr.Failures) != 2 {
			t.Fatalf("len(fetchErr.Failures) = %d, want 2: %+v", len(fetchErr.Failures), fetchErr.Failures)
		}
		if strings.Contains(err.Error(), "failed to add tap") {
			t.Errorf("error = %q, should not contain raw tap wrapper", err.Error())
		}
		for _, want := range []string{
			"cacheman failed to retrieve 2 files from remote storage:",
			"src/missing.c (hash " + blobHash.String() + ")",
			"prebuilt/tool (ari rbe:deadbeef:256)",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		}
		if got := s.tapCounts[entities.TapFSFetchFailure]; got != 3 {
			t.Errorf("tapCounts[TapFSFetchFailure] = %d, want 3", got)
		}
		if got := s.tapCounts[entities.TapFSOpenRead]; got != 2 {
			t.Errorf("tapCounts[TapFSOpenRead] = %d, want 2", got)
		}
	})

	t.Run("fetch_failure_error_truncates_large_lists", func(t *testing.T) {
		var failures []entities.TapFetchFailure
		for i := 0; i < 12; i++ {
			failures = append(failures, entities.TapFetchFailure{
				Path: fmt.Sprintf("src/file_%d.c", i),
				Hash: blobHash,
			})
		}
		err := &entities.TapFetchFailureError{Failures: failures}
		msg := err.Error()
		if !strings.Contains(msg, "cacheman failed to retrieve 12 files from remote storage:") {
			t.Errorf("error = %q, missing total count", msg)
		}
		if !strings.Contains(msg, "... and 2 more") {
			t.Errorf("error = %q, missing truncation summary", msg)
		}
		if strings.Contains(msg, "src/file_10.c") {
			t.Errorf("error = %q, should not include items beyond display cap", msg)
		}
	})
}
