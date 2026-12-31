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

package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/hash/hashers"
)

func dirSnapHash(t testing.TB, items ...rbListItem) fs.Hash {
	t.Helper()
	hasher := hashers.CreateHasher(hashers.HasherTypeSHA1)
	hexDigest := casDirListHash(items)
	h, err := hasher.NewHash(hexDigest)
	if err != nil {
		t.Fatalf("NewHash(%q) failed: %v", hexDigest, err)
	}
	return h
}

func mustMkdirAll(t testing.TB, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0755); err != nil {
		t.Fatalf("MkdirAll(%q) failed: %v", p, err)
	}
}

func mustWriteFile(t testing.TB, p string, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile(%q) failed: %v", p, err)
	}
}

func TestBuildSisoTapResult_Empty(t *testing.T) {
	tmpDir := t.TempDir()
	got := buildSisoTapResult(nil, tmpDir)
	if !reflect.DeepEqual(got, sisoTapResult{}) {
		t.Errorf("buildSisoTapResult(nil, %q) = %+v, want empty sisoTapResult", tmpDir, got)
	}

	data, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(%+v) failed: %v", got, err)
	}
	if string(data) != "{}" {
		t.Errorf("json.Marshal(buildSisoTapResult(nil, %q)) = %q, want %q", tmpDir, string(data), "{}")
	}
}

func TestBuildSisoTapResult_ReadsWritesDeletesAndRename(t *testing.T) {
	tmpDir := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmpDir, "out/final_dir/sub"))
	mustWriteFile(t, filepath.Join(tmpDir, "out/final_dir/sub/carried.o"), "x")

	entries := []*fs.TapFSEntry{
		nil,
		{Type: fs.TapFSOpenRead, Path: "/src/a.c", Mode: 0644},
		{Type: fs.TapFSStat, Path: "/include/a.h", Mode: 0644},
		{Type: fs.TapFSSymlinkRead, Path: "/lib/libfoo.so", Mode: iofs.ModeSymlink | 0777},
		{Type: fs.TapFSMkdir, Path: "/out/tmp_dir", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSOpenWrite, Path: "/out/tmp_dir/gen.o", Mode: 0644},
		// Reading a written output must not record it in Reads.
		{Type: fs.TapFSOpenRead, Path: "/out/tmp_dir/gen.o", Mode: 0644},
		// Hardlink records AuxPath as read and Path as write.
		{Type: fs.TapFSLink, AuxPath: "/src/orig.dat", Path: "/out/linked.dat", Mode: 0644},
		// Temp file created and deleted in the same step is omitted from Writes.
		{Type: fs.TapFSOpenWrite, Path: "/out/scratch.tmp", Mode: 0644},
		{Type: fs.TapFSUnlink, Path: "/out/scratch.tmp", Mode: 0644},
		// Rename directory moves tracked writes and walks existing subtree on disk.
		{Type: fs.TapFSRename, AuxPath: "/out/tmp_dir", Path: "/out/final_dir", Mode: iofs.ModeDir | 0755},
		// Attribute change on an untouched file resolves to Write only; directory AttrChange is ignored.
		{Type: fs.TapFSAttrChange, Path: "/src/chmod_me.sh", Mode: 0755},
		{Type: fs.TapFSAttrChange, Path: "/src/dir_attr", Mode: iofs.ModeDir | 0755},
	}

	got := buildSisoTapResult(entries, tmpDir)
	want := sisoTapResult{
		Reads: []string{
			filepath.Join(tmpDir, "include/a.h"),
			filepath.Join(tmpDir, "lib/libfoo.so"),
			filepath.Join(tmpDir, "src/a.c"),
			filepath.Join(tmpDir, "src/orig.dat"),
		},
		Writes: []string{
			filepath.Join(tmpDir, "out/final_dir"),
			filepath.Join(tmpDir, "out/final_dir/gen.o"),
			filepath.Join(tmpDir, "out/final_dir/sub"),
			filepath.Join(tmpDir, "out/final_dir/sub/carried.o"),
			filepath.Join(tmpDir, "out/linked.dat"),
			filepath.Join(tmpDir, "src/chmod_me.sh"),
		},
		Deletes: []string{
			filepath.Join(tmpDir, "out/scratch.tmp"),
			filepath.Join(tmpDir, "out/tmp_dir"),
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildSisoTapResult(entries, %q) = %+v, want %+v", tmpDir, got, want)
	}
}

func TestBuildSisoTapResult_MutuallyExclusiveSets(t *testing.T) {
	tests := []struct {
		name    string
		absDir  func(tmpDir string) string
		setup   func(t *testing.T, tmpDir string)
		entries func(t *testing.T) []*fs.TapFSEntry
		want    func(tmpDir string) sisoTapResult
	}{
		{
			name: "unlink then write keeps only write",
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSUnlink, Path: "/out/super_empty.img", Mode: 0644},
					{Type: fs.TapFSOpenWrite, Path: "/out/super_empty.img", Mode: 0644},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Writes: []string{filepath.Join(tmpDir, "out/super_empty.img")},
				}
			},
		},
		{
			name: "rm rf and recreate enforces writes over deletes over reads",
			setup: func(t *testing.T, tmpDir string) {
				mustMkdirAll(t, filepath.Join(tmpDir, "out/apex_extracted"))
				mustWriteFile(t, filepath.Join(tmpDir, "out/apex_extracted/a.txt"), "new")
			},
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSOpenRead, Path: "/frameworks/in.txt", Mode: 0644},
					{
						Type: fs.TapFSReadDir,
						Path: "/out/apex_extracted",
						Mode: iofs.ModeDir | 0755,
						Hash: dirSnapHash(t, rbListItem{name: "a.txt"}, rbListItem{name: "old.txt"}),
					},
					{Type: fs.TapFSStat, Path: "/out/apex_extracted/a.txt", Mode: 0644},
					{Type: fs.TapFSStat, Path: "/out/apex_extracted/old.txt", Mode: 0644},
					{Type: fs.TapFSUnlink, Path: "/out/apex_extracted/a.txt", Mode: 0644},
					{Type: fs.TapFSUnlink, Path: "/out/apex_extracted/old.txt", Mode: 0644},
					{Type: fs.TapFSUnlink, Path: "/out/apex_extracted", Mode: iofs.ModeDir | 0755},
					{Type: fs.TapFSMkdir, Path: "/out/apex_extracted", Mode: iofs.ModeDir | 0755},
					{Type: fs.TapFSOpenWrite, Path: "/out/apex_extracted/a.txt", Mode: 0644},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Reads: []string{filepath.Join(tmpDir, "frameworks/in.txt")},
					Writes: []string{
						filepath.Join(tmpDir, "out/apex_extracted"),
						filepath.Join(tmpDir, "out/apex_extracted/a.txt"),
					},
					Deletes: []string{filepath.Join(tmpDir, "out/apex_extracted/old.txt")},
					Readdirs: []*sisoReaddir{
						{
							Dir: filepath.Join(tmpDir, "out/apex_extracted"),
							Entries: []sisoDirent{
								{Name: "a.txt"},
								{Name: "old.txt"},
							},
						},
					},
				}
			},
		},
		{
			name: "read then delete keeps only delete",
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSStat, Path: "/out/stale.txt", Mode: 0644},
					{Type: fs.TapFSUnlink, Path: "/out/stale.txt", Mode: 0644},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Deletes: []string{filepath.Join(tmpDir, "out/stale.txt")},
				}
			},
		},
		{
			name: "read then write keeps only write",
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSOpenRead, Path: "/out/run.sh", Mode: 0644},
					{Type: fs.TapFSOpenWrite, Path: "/out/run.sh", Mode: 0644},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Writes: []string{filepath.Join(tmpDir, "out/run.sh")},
				}
			},
		},
		{
			name: "stat unlink temp write and rename keeps target in writes and temp in deletes",
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSStat, Path: "/out/libfoo.a", Mode: 0644},
					{Type: fs.TapFSUnlink, Path: "/out/libfoo.a", Mode: 0644},
					{Type: fs.TapFSOpenWrite, Path: "/out/libfoo.a.tmp", Mode: 0644},
					{Type: fs.TapFSRename, AuxPath: "/out/libfoo.a.tmp", Path: "/out/libfoo.a", Mode: 0644},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Writes:  []string{filepath.Join(tmpDir, "out/libfoo.a")},
					Deletes: []string{filepath.Join(tmpDir, "out/libfoo.a.tmp")},
				}
			},
		},
		{
			name: "normalizes equivalent paths before deduplicating",
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSStat, Path: "/out/dir/", Mode: iofs.ModeDir | 0755},
					{Type: fs.TapFSStat, Path: "/out//keep", Mode: 0644},
					{Type: fs.TapFSStat, Path: "out/keep", Mode: 0644},
					{Type: fs.TapFSStat, Path: "/out/removed", Mode: 0644},
					{Type: fs.TapFSUnlink, Path: "out/dir/", Mode: iofs.ModeDir | 0755},
					{Type: fs.TapFSUnlink, Path: "out/removed/", Mode: 0644},
					{Type: fs.TapFSMkdir, Path: "/out/dir", Mode: iofs.ModeDir | 0755},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Reads:   []string{filepath.Join(tmpDir, "out/keep")},
					Writes:  []string{filepath.Join(tmpDir, "out/dir")},
					Deletes: []string{filepath.Join(tmpDir, "out/removed")},
				}
			},
		},
		{
			name: "trailing slash absDir and root paths deduplicate",
			absDir: func(tmpDir string) string {
				return tmpDir + "/"
			},
			entries: func(t *testing.T) []*fs.TapFSEntry {
				return []*fs.TapFSEntry{
					{Type: fs.TapFSStat, Path: "/", Mode: iofs.ModeDir | 0755},
					{Type: fs.TapFSStat, Path: "", Mode: iofs.ModeDir | 0755},
				}
			},
			want: func(tmpDir string) sisoTapResult {
				return sisoTapResult{
					Reads: []string{filepath.Clean(tmpDir)},
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			if tc.setup != nil {
				tc.setup(t, tmpDir)
			}
			absDir := tmpDir
			if tc.absDir != nil {
				absDir = tc.absDir(tmpDir)
			}
			got := buildSisoTapResult(tc.entries(t), absDir)
			want := tc.want(tmpDir)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("buildSisoTapResult(...) = %+v, want %+v", got, want)
			}
		})
	}
}

func TestBuildSisoTapResult_Readdirs(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. listed: a.txt (file), link (symlink), sub (dir), fifo (named pipe -> OTHER).
	mustMkdirAll(t, filepath.Join(tmpDir, "listed/sub"))
	mustWriteFile(t, filepath.Join(tmpDir, "listed/a.txt"), "a")
	if err := os.Symlink("a.txt", filepath.Join(tmpDir, "listed/link")); err != nil {
		t.Fatalf("Symlink failed: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(tmpDir, "listed/fifo"), 0644); err != nil {
		t.Fatalf("Mkfifo failed: %v", err)
	}

	// 2. created: mkdir("created"), write("created/x"), listdir("created") -> omitted from Readdirs.
	mustMkdirAll(t, filepath.Join(tmpDir, "created"))
	mustWriteFile(t, filepath.Join(tmpDir, "created/x"), "x")

	// 3. mixed: before listdir, created "new.txt" and unlinked "gone.txt"; after listdir, unlinked "new.txt".
	mustMkdirAll(t, filepath.Join(tmpDir, "mixed"))
	mustWriteFile(t, filepath.Join(tmpDir, "mixed/old.txt"), "old")

	// 4. prune: listed first when "a.txt" and "sub" existed, then unlinked both and created "after.txt".
	mustMkdirAll(t, filepath.Join(tmpDir, "prune"))
	mustWriteFile(t, filepath.Join(tmpDir, "prune/after.txt"), "after")

	// 5. type_swap: listed when "entry" was a regular file, then unlinked and replaced with a directory.
	mustMkdirAll(t, filepath.Join(tmpDir, "type_swap/entry"))

	// 6. existing: os.makedirs("existing", exist_ok=True) does not emit TapFSMkdir in CASFS.
	mustMkdirAll(t, filepath.Join(tmpDir, "existing"))
	mustWriteFile(t, filepath.Join(tmpDir, "existing/e.txt"), "e")

	entries := []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/listed",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t,
				rbListItem{name: "a.txt"},
				rbListItem{name: "fifo"},
				rbListItem{name: "link"},
				rbListItem{name: "sub", isDir: true},
			),
		},
		{Type: fs.TapFSMkdir, Path: "/created", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSOpenWrite, Path: "/created/x", Mode: 0644},
		{Type: fs.TapFSReadDir, Path: "/created", Mode: iofs.ModeDir | 0755},

		{Type: fs.TapFSOpenWrite, Path: "/mixed/new.txt", Mode: 0644},
		{Type: fs.TapFSUnlink, Path: "/mixed/gone.txt", Mode: 0644},
		{
			Type: fs.TapFSReadDir,
			Path: "/mixed",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t,
				rbListItem{name: "new.txt"},
				rbListItem{name: "old.txt"},
			),
		},
		// Unlinking pre-listing "new.txt" after ReadDir must not invalidate mixed's snapshot check.
		{Type: fs.TapFSUnlink, Path: "/mixed/new.txt", Mode: 0644},

		{
			Type: fs.TapFSReadDir,
			Path: "/prune",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t,
				rbListItem{name: "a.txt"},
				rbListItem{name: "sub", isDir: true},
			),
		},
		{Type: fs.TapFSUnlink, Path: "/prune/a.txt", Mode: 0644},
		{Type: fs.TapFSUnlink, Path: "/prune/sub", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSOpenWrite, Path: "/prune/after.txt", Mode: 0644},

		// Second ReadDir on /listed is ignored.
		{Type: fs.TapFSReadDir, Path: "/listed", Mode: iofs.ModeDir | 0755},

		{
			Type: fs.TapFSReadDir,
			Path: "/type_swap",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "entry"}),
		},
		{Type: fs.TapFSUnlink, Path: "/type_swap/entry", Mode: 0644},
		{Type: fs.TapFSMkdir, Path: "/type_swap/entry", Mode: iofs.ModeDir | 0755},

		{
			Type: fs.TapFSReadDir,
			Path: "/existing",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "e.txt"}),
		},
	}

	got := buildSisoTapResult(entries, tmpDir)
	if got.Error != "" {
		t.Fatalf("buildSisoTapResult(entries, %q) unexpected Error = %q", tmpDir, got.Error)
	}

	want := []*sisoReaddir{
		{
			Dir:     filepath.Join(tmpDir, "existing"),
			Entries: []sisoDirent{{Name: "e.txt"}},
		},
		{
			Dir: filepath.Join(tmpDir, "listed"),
			Entries: []sisoDirent{
				{Name: "a.txt"},
				{Name: "fifo", Type: "OTHER"},
				{Name: "link", Type: "SYMLINK"},
				{Name: "sub", Type: "DIR"},
			},
		},
		{
			Dir:     filepath.Join(tmpDir, "mixed"),
			Entries: []sisoDirent{{Name: "old.txt"}},
			Ignored: []string{"gone.txt", "new.txt"},
		},
		{
			Dir: filepath.Join(tmpDir, "prune"),
			Entries: []sisoDirent{
				{Name: "a.txt"},
				{Name: "sub", Type: "DIR"},
			},
		},
		{
			Dir:     filepath.Join(tmpDir, "type_swap"),
			Entries: []sisoDirent{{Name: "entry"}},
		},
	}
	if !reflect.DeepEqual(got.Readdirs, want) {
		t.Errorf("buildSisoTapResult(entries, %q).Readdirs = %+v, want %+v", tmpDir, got.Readdirs, want)
	}
}

func TestBuildSisoTapResult_PostListingOverwrites(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. ow_exist: "f.txt" existed at ReadDir time and was then truncated via OpenWrite without prior Stat/Read.
	mustMkdirAll(t, filepath.Join(tmpDir, "ow_exist"))
	mustWriteFile(t, filepath.Join(tmpDir, "ow_exist/f.txt"), "overwritten")

	// 2. ow_mixed: "keep_ow.txt" existed at ReadDir time and was overwritten via OpenWrite,
	// while "new_ow.txt" did not exist at ReadDir time and was created via OpenWrite.
	mustMkdirAll(t, filepath.Join(tmpDir, "ow_mixed"))
	mustWriteFile(t, filepath.Join(tmpDir, "ow_mixed/keep_ow.txt"), "overwritten")
	mustWriteFile(t, filepath.Join(tmpDir, "ow_mixed/new_ow.txt"), "created")

	// 3. ow_many_new: > maxAmbiguousPostWrites new files created after ReadDir (exercises Fast Path 1).
	mustMkdirAll(t, filepath.Join(tmpDir, "ow_many_new"))
	mustWriteFile(t, filepath.Join(tmpDir, "ow_many_new/seed.txt"), "seed")

	// 4. ow_many_exist: > maxAmbiguousPostWrites existing files overwritten after ReadDir (exercises Fast Path 2).
	mustMkdirAll(t, filepath.Join(tmpDir, "ow_many_exist"))

	// 5. ren_new: atomic temp-file rename "a.tmp -> a.out" after ReadDir where "a.out" did not exist.
	mustMkdirAll(t, filepath.Join(tmpDir, "ren_new"))
	mustWriteFile(t, filepath.Join(tmpDir, "ren_new/keep.txt"), "k")
	mustWriteFile(t, filepath.Join(tmpDir, "ren_new/a.out"), "atomic")

	// 6. ren_dir: directory renamed over an existing empty directory "target_dir" after ReadDir.
	mustMkdirAll(t, filepath.Join(tmpDir, "ren_dir/target_dir"))

	const bulkCount = maxAmbiguousPostWrites + 4
	manyExistSnapItems := make([]rbListItem, 0, bulkCount)
	manyExistWant := make([]sisoDirent, 0, bulkCount)
	for i := range bulkCount {
		name := fmt.Sprintf("f_%02d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir, "ow_many_new", name), "new")
		mustWriteFile(t, filepath.Join(tmpDir, "ow_many_exist", name), "updated")
		manyExistSnapItems = append(manyExistSnapItems, rbListItem{name: name})
		manyExistWant = append(manyExistWant, sisoDirent{Name: name})
	}

	entries := []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/ow_exist",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "f.txt"}),
		},
		{Type: fs.TapFSOpenWrite, Path: "/ow_exist/f.txt", Mode: 0644},

		{
			Type: fs.TapFSReadDir,
			Path: "/ow_mixed",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "keep_ow.txt"}),
		},
		{Type: fs.TapFSOpenWrite, Path: "/ow_mixed/keep_ow.txt", Mode: 0644},
		{Type: fs.TapFSOpenWrite, Path: "/ow_mixed/new_ow.txt", Mode: 0644},

		{
			Type: fs.TapFSReadDir,
			Path: "/ow_many_new",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "seed.txt"}),
		},
		{
			Type: fs.TapFSReadDir,
			Path: "/ow_many_exist",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, manyExistSnapItems...),
		},

		{
			Type: fs.TapFSReadDir,
			Path: "/ren_new",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "keep.txt"}),
		},
		{Type: fs.TapFSOpenWrite, Path: "/ren_new/a.tmp", Mode: 0644},
		{Type: fs.TapFSRename, AuxPath: "/ren_new/a.tmp", Path: "/ren_new/a.out", Mode: 0644},

		{
			Type: fs.TapFSReadDir,
			Path: "/ren_dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "target_dir", isDir: true}),
		},
		{Type: fs.TapFSMkdir, Path: "/tmp_src_dir", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSRename, AuxPath: "/tmp_src_dir", Path: "/ren_dir/target_dir", Mode: iofs.ModeDir | 0755},
	}
	for i := range bulkCount {
		name := fmt.Sprintf("f_%02d.txt", i)
		entries = append(entries,
			&fs.TapFSEntry{Type: fs.TapFSOpenWrite, Path: "/ow_many_new/" + name, Mode: 0644},
			&fs.TapFSEntry{Type: fs.TapFSOpenWrite, Path: "/ow_many_exist/" + name, Mode: 0644},
		)
	}

	got := buildSisoTapResult(entries, tmpDir)
	if got.Error != "" {
		t.Fatalf("buildSisoTapResult(entries, %q) unexpected Error = %q", tmpDir, got.Error)
	}

	want := []*sisoReaddir{
		{
			Dir:     filepath.Join(tmpDir, "ow_exist"),
			Entries: []sisoDirent{{Name: "f.txt"}},
		},
		{
			Dir:     filepath.Join(tmpDir, "ow_many_exist"),
			Entries: manyExistWant,
		},
		{
			Dir:     filepath.Join(tmpDir, "ow_many_new"),
			Entries: []sisoDirent{{Name: "seed.txt"}},
		},
		{
			Dir:     filepath.Join(tmpDir, "ow_mixed"),
			Entries: []sisoDirent{{Name: "keep_ow.txt"}},
		},
		{
			Dir:     filepath.Join(tmpDir, "ren_dir"),
			Entries: []sisoDirent{{Name: "target_dir", Type: "DIR"}},
		},
		{
			Dir:     filepath.Join(tmpDir, "ren_new"),
			Entries: []sisoDirent{{Name: "keep.txt"}},
		},
	}
	if !reflect.DeepEqual(got.Readdirs, want) {
		t.Errorf("buildSisoTapResult(entries, %q).Readdirs = %+v, want %+v", tmpDir, got.Readdirs, want)
	}
}

func TestBuildSisoTapResult_PostListingRenameOverwriteNonDirSetsError(t *testing.T) {
	tmpDir := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmpDir, "ren_overwrite"))
	mustWriteFile(t, filepath.Join(tmpDir, "ren_overwrite/target"), "replaced")

	entries := []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/ren_overwrite",
			Mode: iofs.ModeDir | 0755,
			// "target" existed at ReadDir time as an unseen non-dir (could have been FILE or SYMLINK).
			Hash: dirSnapHash(t, rbListItem{name: "target"}),
		},
		{Type: fs.TapFSOpenWrite, Path: "/tmp.out", Mode: 0644},
		{Type: fs.TapFSRename, AuxPath: "/tmp.out", Path: "/ren_overwrite/target", Mode: 0644},
	}

	got := buildSisoTapResult(entries, tmpDir)
	if !strings.Contains(got.Error, "ambiguous rename overwrite") {
		t.Errorf("buildSisoTapResult(entries, %q).Error = %q, want substring %q", tmpDir, got.Error, "ambiguous rename overwrite")
	}
	if len(got.Readdirs) != 0 {
		t.Errorf("buildSisoTapResult(entries, %q).Readdirs = %+v, want empty", tmpDir, got.Readdirs)
	}
}

func TestBuildSisoTapResult_ReaddirRelocationsAndCtrlEntries(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Ancestor directory rename: /anc/sub listed with keep.txt and gone.txt, then /anc renamed to /moved_anc,
	// then /moved_anc/sub/gone.txt unlinked, while a fresh /anc/sub is created.
	mustMkdirAll(t, filepath.Join(tmpDir, "moved_anc/sub"))
	mustWriteFile(t, filepath.Join(tmpDir, "moved_anc/sub/keep.txt"), "k")
	mustMkdirAll(t, filepath.Join(tmpDir, "anc/sub"))
	mustWriteFile(t, filepath.Join(tmpDir, "anc/sub/unrelated.txt"), "u")

	// 2. Empty listed directory "/victim" overwritten by renaming "/replacement" onto "/victim".
	mustMkdirAll(t, filepath.Join(tmpDir, "victim"))
	mustWriteFile(t, filepath.Join(tmpDir, "victim/from_replacement.txt"), "r")

	// 3. Listed directory "/removed_dir" emptied, rmdir'd, recreated, and listed a second time.
	mustMkdirAll(t, filepath.Join(tmpDir, "removed_dir"))
	mustWriteFile(t, filepath.Join(tmpDir, "removed_dir/fresh.txt"), "f")

	// 4. Post-listing hardlink and chmod inside "/links_and_attrs", plus dcache-only ".ctrl"
	// directory inside "/out_with_ctrl" (absent from CASFS's RB-tree snapshot hash).
	mustMkdirAll(t, filepath.Join(tmpDir, "out_with_ctrl/.ctrl"))
	mustWriteFile(t, filepath.Join(tmpDir, "out_with_ctrl/build.ninja"), "rule r\n")
	mustMkdirAll(t, filepath.Join(tmpDir, "links_and_attrs"))
	mustWriteFile(t, filepath.Join(tmpDir, "links_and_attrs/orig.txt"), "o")
	mustWriteFile(t, filepath.Join(tmpDir, "links_and_attrs/hardlink.txt"), "o")
	mustWriteFile(t, filepath.Join(tmpDir, "links_and_attrs/script.sh"), "s")

	entries := []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/anc/sub",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "gone.txt"}, rbListItem{name: "keep.txt"}),
		},
		{Type: fs.TapFSRename, AuxPath: "/anc", Path: "/moved_anc", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSUnlink, Path: "/moved_anc/sub/gone.txt", Mode: 0644},
		{Type: fs.TapFSMkdir, Path: "/anc", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSMkdir, Path: "/anc/sub", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSOpenWrite, Path: "/anc/sub/unrelated.txt", Mode: 0644},

		{
			Type: fs.TapFSReadDir,
			Path: "/victim",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t),
		},
		{Type: fs.TapFSRename, AuxPath: "/replacement", Path: "/victim", Mode: iofs.ModeDir | 0755},

		{
			Type: fs.TapFSReadDir,
			Path: "/removed_dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "only.txt"}),
		},
		{Type: fs.TapFSUnlink, Path: "/removed_dir/only.txt", Mode: 0644},
		{Type: fs.TapFSUnlink, Path: "/removed_dir", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSMkdir, Path: "/removed_dir", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSOpenWrite, Path: "/removed_dir/fresh.txt", Mode: 0644},
		{Type: fs.TapFSReadDir, Path: "/removed_dir", Mode: iofs.ModeDir | 0755},

		{
			Type: fs.TapFSReadDir,
			Path: "/links_and_attrs",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "orig.txt"}, rbListItem{name: "script.sh"}),
		},
		{Type: fs.TapFSLink, AuxPath: "/links_and_attrs/orig.txt", Path: "/links_and_attrs/hardlink.txt", Mode: 0644},
		{Type: fs.TapFSAttrChange, Path: "/links_and_attrs/script.sh", Mode: 0755},

		{
			Type: fs.TapFSReadDir,
			Path: "/out_with_ctrl",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "build.ninja"}),
		},
	}

	got := buildSisoTapResult(entries, tmpDir)
	if got.Error != "" {
		t.Fatalf("buildSisoTapResult(entries, %q) unexpected Error = %q", tmpDir, got.Error)
	}

	want := []*sisoReaddir{
		{
			Dir: filepath.Join(tmpDir, "anc/sub"),
			Entries: []sisoDirent{
				{Name: "gone.txt"},
				{Name: "keep.txt"},
			},
		},
		{
			Dir: filepath.Join(tmpDir, "links_and_attrs"),
			Entries: []sisoDirent{
				{Name: "orig.txt"},
				{Name: "script.sh"},
			},
		},
		{
			Dir: filepath.Join(tmpDir, "out_with_ctrl"),
			Entries: []sisoDirent{
				{Name: "build.ninja"},
			},
		},
		{
			Dir:     filepath.Join(tmpDir, "removed_dir"),
			Entries: []sisoDirent{{Name: "only.txt"}},
		},
		{
			Dir: filepath.Join(tmpDir, "victim"),
		},
	}
	if !reflect.DeepEqual(got.Readdirs, want) {
		t.Errorf("buildSisoTapResult(entries, %q).Readdirs = %+v, want %+v", tmpDir, got.Readdirs, want)
	}
}

func TestBuildSisoTapResult_ErrorConditions(t *testing.T) {
	emptyOverflowHash := dirSnapHash(t)
	singleMismatchHash := dirSnapHash(t, rbListItem{name: "phantom.txt"})
	var tooManyMixedFiles []string
	tooManyMixedEntries := []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/too_many_mixed",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "m_00.txt"}),
		},
	}
	for i := range maxAmbiguousPostWrites + 1 {
		name := fmt.Sprintf("m_%02d.txt", i)
		tooManyMixedFiles = append(tooManyMixedFiles, "too_many_mixed/"+name)
		tooManyMixedEntries = append(tooManyMixedEntries, &fs.TapFSEntry{
			Type: fs.TapFSOpenWrite,
			Path: "/too_many_mixed/" + name,
			Mode: 0644,
		})
	}

	tests := []struct {
		name      string
		diskDirs  []string
		diskFiles []string
		entries   []*fs.TapFSEntry
		wantErr   string
	}{
		{
			name: "missing_listed_dir",
			entries: []*fs.TapFSEntry{
				{Type: fs.TapFSReadDir, Path: "/missing_without_unlink", Mode: iofs.ModeDir | 0755},
			},
			wantErr: "missing_without_unlink",
		},
		{
			name:      "snapshot_mismatch_from_dropped_event",
			diskDirs:  []string{"overflow_dir"},
			diskFiles: []string{"overflow_dir/untracked.txt"},
			entries: []*fs.TapFSEntry{
				{
					Type: fs.TapFSReadDir,
					Path: "/overflow_dir",
					Mode: iofs.ModeDir | 0755,
					Hash: emptyOverflowHash,
				},
			},
			wantErr: "listing snapshot mismatch",
		},
		{
			name:      "single_ambiguous_candidate_mismatch",
			diskDirs:  []string{"single_mismatch"},
			diskFiles: []string{"single_mismatch/f.txt"},
			entries: []*fs.TapFSEntry{
				{
					Type: fs.TapFSReadDir,
					Path: "/single_mismatch",
					Mode: iofs.ModeDir | 0755,
					Hash: singleMismatchHash,
				},
				{Type: fs.TapFSOpenWrite, Path: "/single_mismatch/f.txt", Mode: 0644},
			},
			wantErr: "listing snapshot mismatch",
		},
		{
			name:      "too_many_mixed_post_listing_writes",
			diskDirs:  []string{"too_many_mixed"},
			diskFiles: tooManyMixedFiles,
			entries:   tooManyMixedEntries,
			wantErr:   "too many mixed post-listing writes",
		},
		{
			name:      "ambiguous_write_without_snapshot_hash",
			diskDirs:  []string{"no_hash"},
			diskFiles: []string{"no_hash/f.txt"},
			entries: []*fs.TapFSEntry{
				{Type: fs.TapFSReadDir, Path: "/no_hash", Mode: iofs.ModeDir | 0755},
				{Type: fs.TapFSOpenWrite, Path: "/no_hash/f.txt", Mode: 0644},
			},
			wantErr: "without snapshot hash",
		},
		{
			name: "non_utf8_path",
			entries: []*fs.TapFSEntry{
				{Type: fs.TapFSOpenWrite, Path: "/\xff", Mode: 0644},
			},
			wantErr: "non-UTF-8",
		},
	}

	for _, tc := range tests {
		tmpDir := t.TempDir()
		for _, d := range tc.diskDirs {
			mustMkdirAll(t, filepath.Join(tmpDir, d))
		}
		for _, f := range tc.diskFiles {
			mustWriteFile(t, filepath.Join(tmpDir, f), "x")
		}
		got := buildSisoTapResult(tc.entries, tmpDir)
		if !strings.Contains(got.Error, tc.wantErr) {
			t.Errorf("buildSisoTapResult(%s).Error = %q, want substring %q", tc.name, got.Error, tc.wantErr)
			continue
		}
		data, err := json.Marshal(got)
		if err != nil {
			t.Errorf("json.Marshal(buildSisoTapResult(%s)) failed: %v", tc.name, err)
			continue
		}
		var parsed sisoTapResult
		if err := json.Unmarshal(data, &parsed); err != nil {
			t.Errorf("json.Unmarshal(%q) for %s failed: %v", string(data), tc.name, err)
			continue
		}
		if !strings.Contains(parsed.Error, tc.wantErr) {
			t.Errorf("buildSisoTapResult(%s) JSON round-trip Error = %q, want substring %q", tc.name, parsed.Error, tc.wantErr)
		}
	}
}

func TestCompareRBKey(t *testing.T) {
	names := []string{"", "a", "a-", "a.", "a/", "a0", "ab", "b"}
	var items []rbListItem
	for _, n := range names {
		items = append(items, rbListItem{name: n, isDir: false}, rbListItem{name: n, isDir: true})
	}
	naiveKey := func(it rbListItem) string {
		if it.isDir {
			return it.name + "/"
		}
		return it.name
	}
	for _, a := range items {
		for _, b := range items {
			got := compareRBKey(a, b)
			want := cmp.Compare(naiveKey(a), naiveKey(b))
			if got != want {
				t.Errorf("compareRBKey(%+v, %+v) = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestBuildSisoTapResult_OpenWriteFIFOAndRenamedCreatedSubdir(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. FIFO opened for writing after ReadDir must retain Type "OTHER" (O_CREAT only creates regular files).
	mustMkdirAll(t, filepath.Join(tmpDir, "fifo_dir"))
	if err := syscall.Mkfifo(filepath.Join(tmpDir, "fifo_dir/pipe"), 0644); err != nil {
		t.Fatalf("Mkfifo failed: %v", err)
	}

	// 2. Subdirectory inside a directory created and renamed during the step must be omitted from Readdirs.
	mustMkdirAll(t, filepath.Join(tmpDir, "final_dir/sub"))
	mustWriteFile(t, filepath.Join(tmpDir, "final_dir/sub/x.txt"), "x")

	entries := []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/fifo_dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "pipe"}),
		},
		{Type: fs.TapFSOpenWrite, Path: "/fifo_dir/pipe", Mode: iofs.ModeNamedPipe | 0644},

		{Type: fs.TapFSMkdir, Path: "/tmp_dir", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSMkdir, Path: "/tmp_dir/sub", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSOpenWrite, Path: "/tmp_dir/sub/x.txt", Mode: 0644},
		{Type: fs.TapFSRename, AuxPath: "/tmp_dir", Path: "/final_dir", Mode: iofs.ModeDir | 0755},
		{
			Type: fs.TapFSReadDir,
			Path: "/final_dir/sub",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "x.txt"}),
		},
	}

	got := buildSisoTapResult(entries, tmpDir)
	if got.Error != "" {
		t.Fatalf("buildSisoTapResult(entries, %q) unexpected Error = %q", tmpDir, got.Error)
	}
	want := []*sisoReaddir{
		{
			Dir:     filepath.Join(tmpDir, "fifo_dir"),
			Entries: []sisoDirent{{Name: "pipe", Type: "OTHER"}},
		},
	}
	if !reflect.DeepEqual(got.Readdirs, want) {
		t.Errorf("buildSisoTapResult(entries, %q).Readdirs = %+v, want %+v", tmpDir, got.Readdirs, want)
	}
}

func TestBuildSisoTapResult_MixedVerifyWorkBudget(t *testing.T) {
	tmpDir := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmpDir, "at_budget_dir"))
	mustMkdirAll(t, filepath.Join(tmpDir, "over_budget_dir"))

	// 1. at_budget_dir: 1,012 base entries + 12 mixed post-listing OpenWrites hits the exact
	// maxMixedVerifyWork ceiling ((1012+12)<<12 == 4,194,304 == maxMixedVerifyWork) and succeeds.
	const atBudgetBase = (maxMixedVerifyWork >> maxAmbiguousPostWrites) - maxAmbiguousPostWrites
	var atSnap []rbListItem
	var atWant []sisoDirent
	for i := range atBudgetBase {
		name := fmt.Sprintf("base_%04d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir, "at_budget_dir", name), "b")
		atSnap = append(atSnap, rbListItem{name: name})
		atWant = append(atWant, sisoDirent{Name: name})
	}
	var atAmbigEntries []*fs.TapFSEntry
	for i := range maxAmbiguousPostWrites {
		name := fmt.Sprintf("zz_ambig_%02d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir, "at_budget_dir", name), "w")
		if i == 0 || i == 2 {
			atSnap = append(atSnap, rbListItem{name: name})
			atWant = append(atWant, sisoDirent{Name: name})
		}
		atAmbigEntries = append(atAmbigEntries, &fs.TapFSEntry{
			Type: fs.TapFSOpenWrite,
			Path: "/at_budget_dir/" + name,
			Mode: 0644,
		})
	}

	atEntries := append([]*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/at_budget_dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, atSnap...),
		},
	}, atAmbigEntries...)

	gotAt := buildSisoTapResult(atEntries, tmpDir)
	if gotAt.Error != "" {
		t.Fatalf("buildSisoTapResult(at_budget_dir) unexpected Error = %q", gotAt.Error)
	}
	if len(gotAt.Readdirs) != 1 || !reflect.DeepEqual(gotAt.Readdirs[0].Entries, atWant) {
		t.Errorf("buildSisoTapResult(at_budget_dir) entries len = %d, want %d", len(gotAt.Readdirs[0].Entries), len(atWant))
	}

	// 2. over_budget_dir: 1,013 base entries + 12 mixed post-listing OpenWrites exceeds maxMixedVerifyWork
	// ((1013+12)<<12 == 4,198,400 > 4,194,304) and returns an error immediately instead of stalling.
	const overBudgetBase = atBudgetBase + 1
	var overSnap []rbListItem
	for i := range overBudgetBase {
		name := fmt.Sprintf("h_%04d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir, "over_budget_dir", name), "b")
		overSnap = append(overSnap, rbListItem{name: name})
	}
	var overEntries []*fs.TapFSEntry
	for i := range maxAmbiguousPostWrites {
		name := fmt.Sprintf("zz_ambig_%02d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir, "over_budget_dir", name), "w")
		if i == 0 {
			overSnap = append(overSnap, rbListItem{name: name})
		}
		overEntries = append(overEntries, &fs.TapFSEntry{
			Type: fs.TapFSOpenWrite,
			Path: "/over_budget_dir/" + name,
			Mode: 0644,
		})
	}
	overEntries = append([]*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/over_budget_dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, overSnap...),
		},
	}, overEntries...)

	gotOver := buildSisoTapResult(overEntries, tmpDir)
	if !strings.Contains(gotOver.Error, "too many mixed post-listing writes") {
		t.Errorf("buildSisoTapResult(over_budget_dir).Error = %q, want substring %q", gotOver.Error, "too many mixed post-listing writes")
	}
}

func BenchmarkBuildSisoTapResult_MixedVerify(b *testing.B) {
	tmpDir := b.TempDir()
	mustMkdirAll(b, filepath.Join(tmpDir, "medium_dir"))

	const mediumBase = 500
	var mediumSnap []rbListItem
	for i := range mediumBase {
		name := fmt.Sprintf("base_%04d.txt", i)
		mustWriteFile(b, filepath.Join(tmpDir, "medium_dir", name), "b")
		mediumSnap = append(mediumSnap, rbListItem{name: name})
	}
	var ambigEntries []*fs.TapFSEntry
	for i := range maxAmbiguousPostWrites {
		name := fmt.Sprintf("zz_ambig_%02d.txt", i)
		mustWriteFile(b, filepath.Join(tmpDir, "medium_dir", name), "w")
		if i%2 == 0 {
			mediumSnap = append(mediumSnap, rbListItem{name: name})
		}
		ambigEntries = append(ambigEntries, &fs.TapFSEntry{
			Type: fs.TapFSOpenWrite,
			Path: "/medium_dir/" + name,
			Mode: 0644,
		})
	}
	entries := append([]*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/medium_dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(b, mediumSnap...),
		},
	}, ambigEntries...)

	b.ResetTimer()
	for range b.N {
		got := buildSisoTapResult(entries, tmpDir)
		if got.Error != "" {
			b.Fatalf("buildSisoTapResult(medium_dir) unexpected Error = %q", got.Error)
		}
	}
}

func TestBuildSisoTapResult_FastPath2Over64AmbiguousCandidates(t *testing.T) {
	// 1. 70 pre-existing files all opened for writing after ReadDir (> 64-bit uint width):
	// Fast Path 2 must retain all 70 entries in Readdir.Entries without bitmask wrap/truncation.
	tmpDir := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmpDir, "many_ow"))
	const count = 70
	var snap []rbListItem
	var want []sisoDirent
	var owEntries []*fs.TapFSEntry
	for i := range count {
		name := fmt.Sprintf("f_%03d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir, "many_ow", name), "x")
		snap = append(snap, rbListItem{name: name})
		want = append(want, sisoDirent{Name: name})
		owEntries = append(owEntries, &fs.TapFSEntry{
			Type: fs.TapFSOpenWrite,
			Path: "/many_ow/" + name,
			Mode: 0644,
		})
	}
	entries := append([]*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/many_ow",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, snap...),
		},
	}, owEntries...)

	got := buildSisoTapResult(entries, tmpDir)
	if got.Error != "" {
		t.Fatalf("buildSisoTapResult(many_ow) unexpected Error = %q", got.Error)
	}
	if len(got.Readdirs) != 1 || !reflect.DeepEqual(got.Readdirs[0].Entries, want) {
		t.Errorf("buildSisoTapResult(many_ow) entries len = %d, want %d", len(got.Readdirs[0].Entries), len(want))
	}

	// 2. If candidate #68 (>= 64) is an unseen non-directory rename overwrite, Fast Path 2
	// must still detect it and populate TapResult.Error rather than skipping indices >= 64.
	tmpDir2 := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmpDir2, "many_ren"))
	var snap2 []rbListItem
	var renEntries []*fs.TapFSEntry
	for i := range count {
		name := fmt.Sprintf("f_%03d.txt", i)
		mustWriteFile(t, filepath.Join(tmpDir2, "many_ren", name), "x")
		snap2 = append(snap2, rbListItem{name: name})
		if i == 68 {
			renEntries = append(renEntries,
				&fs.TapFSEntry{Type: fs.TapFSOpenWrite, Path: "/tmp_src.txt", Mode: 0644},
				&fs.TapFSEntry{Type: fs.TapFSRename, AuxPath: "/tmp_src.txt", Path: "/many_ren/" + name, Mode: 0644},
			)
		} else {
			renEntries = append(renEntries, &fs.TapFSEntry{
				Type: fs.TapFSOpenWrite,
				Path: "/many_ren/" + name,
				Mode: 0644,
			})
		}
	}
	entries2 := append([]*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/many_ren",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, snap2...),
		},
	}, renEntries...)

	got2 := buildSisoTapResult(entries2, tmpDir2)
	if !strings.Contains(got2.Error, "ambiguous rename overwrite") {
		t.Errorf("buildSisoTapResult(many_ren).Error = %q, want substring %q", got2.Error, "ambiguous rename overwrite")
	}
}

func TestBuildSisoTapResult_WalkRenamedDirErrorSetsTapError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block directory reads as root")
	}
	tmpDir := t.TempDir()
	unreadable := filepath.Join(tmpDir, "renamed_out", "locked_sub")
	mustMkdirAll(t, unreadable)
	mustWriteFile(t, filepath.Join(unreadable, "secret.txt"), "s")
	if err := os.Chmod(unreadable, 0000); err != nil {
		t.Fatalf("Chmod failed: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0755) })

	entries := []*fs.TapFSEntry{
		{Type: fs.TapFSRename, AuxPath: "/stage_out", Path: "/renamed_out", Mode: iofs.ModeDir | 0755},
	}
	got := buildSisoTapResult(entries, tmpDir)
	if !strings.Contains(got.Error, "walk renamed dir") {
		t.Errorf("buildSisoTapResult(renamed_out).Error = %q, want substring %q", got.Error, "walk renamed dir")
	}

	b := newSisoTapBuilder(tmpDir, tmpDir)
	rd, ok := b.buildDirListing(&dirListingState{dir: "/bad_\xff_dir", deleted: true})
	if ok || rd != nil {
		t.Errorf("buildDirListing(non-UTF-8 dir) = (%+v, %v), want (nil, false)", rd, ok)
	}
	if !strings.Contains(b.errMsg, "non-UTF-8 directory path") {
		t.Errorf("buildDirListing(non-UTF-8 dir) errMsg = %q, want substring %q", b.errMsg, "non-UTF-8 directory path")
	}
}

func TestBuildSisoTapResult_CtrlEntries(t *testing.T) {
	t.Run("real_ctrl_file_and_post_listing_overwrite", func(t *testing.T) {
		tmpDir := t.TempDir()
		mustMkdirAll(t, filepath.Join(tmpDir, "dir"))
		mustWriteFile(t, filepath.Join(tmpDir, "dir/.ctrl"), "updated")
		mustWriteFile(t, filepath.Join(tmpDir, "dir/keep.txt"), "k")

		entries := []*fs.TapFSEntry{
			{
				Type: fs.TapFSReadDir,
				Path: "/dir",
				Mode: iofs.ModeDir | 0755,
				Hash: dirSnapHash(t, rbListItem{name: ".ctrl"}, rbListItem{name: "keep.txt"}),
			},
			{Type: fs.TapFSOpenWrite, Path: "/dir/.ctrl", Mode: 0644},
		}
		got := buildSisoTapResult(entries, tmpDir)
		if got.Error != "" {
			t.Fatalf("buildSisoTapResult().Error = %q, want empty", got.Error)
		}
		want := []*sisoReaddir{
			{
				Dir: filepath.Join(tmpDir, "dir"),
				Entries: []sisoDirent{
					{Name: ".ctrl"},
					{Name: "keep.txt"},
				},
			},
		}
		if !reflect.DeepEqual(got.Readdirs, want) {
			t.Errorf("buildSisoTapResult().Readdirs = %+v, want %+v", got.Readdirs, want)
		}
	})

	t.Run("real_ctrl_dir_included_in_snapshot_hash", func(t *testing.T) {
		tmpDir := t.TempDir()
		mustMkdirAll(t, filepath.Join(tmpDir, "dir/.ctrl"))
		mustWriteFile(t, filepath.Join(tmpDir, "dir/a.txt"), "a")

		entries := []*fs.TapFSEntry{
			{
				Type: fs.TapFSReadDir,
				Path: "/dir",
				Mode: iofs.ModeDir | 0755,
				Hash: dirSnapHash(t, rbListItem{name: ".ctrl", isDir: true}, rbListItem{name: "a.txt"}),
			},
		}
		got := buildSisoTapResult(entries, tmpDir)
		if got.Error != "" {
			t.Fatalf("buildSisoTapResult().Error = %q, want empty", got.Error)
		}
		want := []*sisoReaddir{
			{
				Dir: filepath.Join(tmpDir, "dir"),
				Entries: []sisoDirent{
					{Name: ".ctrl", Type: "DIR"},
					{Name: "a.txt"},
				},
			},
		}
		if !reflect.DeepEqual(got.Readdirs, want) {
			t.Errorf("buildSisoTapResult().Readdirs = %+v, want %+v", got.Readdirs, want)
		}
	})

	t.Run("dcache_ctrl_dir_fast_path_over_max_ambiguous_writes", func(t *testing.T) {
		tmpDir := t.TempDir()
		mustMkdirAll(t, filepath.Join(tmpDir, "out/.ctrl"))
		mustWriteFile(t, filepath.Join(tmpDir, "out/seed.txt"), "s")

		entries := []*fs.TapFSEntry{
			{
				Type: fs.TapFSReadDir,
				Path: "/out",
				Mode: iofs.ModeDir | 0755,
				Hash: dirSnapHash(t, rbListItem{name: "seed.txt"}),
			},
		}
		for i := range maxAmbiguousPostWrites + 3 {
			name := fmt.Sprintf("new_%02d.txt", i)
			mustWriteFile(t, filepath.Join(tmpDir, "out", name), "n")
			entries = append(entries, &fs.TapFSEntry{
				Type: fs.TapFSOpenWrite,
				Path: "/out/" + name,
				Mode: 0644,
			})
		}

		got := buildSisoTapResult(entries, tmpDir)
		if got.Error != "" {
			t.Fatalf("buildSisoTapResult().Error = %q, want empty", got.Error)
		}
		want := []*sisoReaddir{
			{
				Dir: filepath.Join(tmpDir, "out"),
				Entries: []sisoDirent{
					{Name: "seed.txt"},
				},
			},
		}
		if !reflect.DeepEqual(got.Readdirs, want) {
			t.Errorf("buildSisoTapResult().Readdirs = %+v, want %+v", got.Readdirs, want)
		}
	})

	t.Run("dcache_ctrl_dir_with_mixed_post_listing_writes", func(t *testing.T) {
		tmpDir := t.TempDir()
		mustMkdirAll(t, filepath.Join(tmpDir, "out/.ctrl"))
		mustWriteFile(t, filepath.Join(tmpDir, "out/existing.txt"), "updated")
		mustWriteFile(t, filepath.Join(tmpDir, "out/new.txt"), "n")
		mustWriteFile(t, filepath.Join(tmpDir, "out/stay.txt"), "s")

		entries := []*fs.TapFSEntry{
			{
				Type: fs.TapFSReadDir,
				Path: "/out",
				Mode: iofs.ModeDir | 0755,
				Hash: dirSnapHash(t, rbListItem{name: "existing.txt"}, rbListItem{name: "stay.txt"}),
			},
			{Type: fs.TapFSOpenWrite, Path: "/out/existing.txt", Mode: 0644},
			{Type: fs.TapFSOpenWrite, Path: "/out/new.txt", Mode: 0644},
		}

		got := buildSisoTapResult(entries, tmpDir)
		if got.Error != "" {
			t.Fatalf("buildSisoTapResult().Error = %q, want empty", got.Error)
		}
		want := []*sisoReaddir{
			{
				Dir: filepath.Join(tmpDir, "out"),
				Entries: []sisoDirent{
					{Name: "existing.txt"},
					{Name: "stay.txt"},
				},
			},
		}
		if !reflect.DeepEqual(got.Readdirs, want) {
			t.Errorf("buildSisoTapResult().Readdirs = %+v, want %+v", got.Readdirs, want)
		}
	})
}

func TestBuildSisoTapResult_InvalidRootAndRenameEvents(t *testing.T) {
	tests := []struct {
		name  string
		entry *fs.TapFSEntry
	}{
		{
			name:  "rename_empty_aux",
			entry: &fs.TapFSEntry{Type: fs.TapFSRename, Path: "/out/dst", Mode: 0644},
		},
		{
			name:  "rename_root_src",
			entry: &fs.TapFSEntry{Type: fs.TapFSRename, AuxPath: "/", Path: "/out/dst", Mode: iofs.ModeDir | 0755},
		},
		{
			name:  "rename_root_dst",
			entry: &fs.TapFSEntry{Type: fs.TapFSRename, AuxPath: "/out/src", Path: "/", Mode: iofs.ModeDir | 0755},
		},
		{
			name:  "write_root",
			entry: &fs.TapFSEntry{Type: fs.TapFSOpenWrite, Path: "/", Mode: 0644},
		},
		{
			name:  "unlink_root",
			entry: &fs.TapFSEntry{Type: fs.TapFSUnlink, Path: "/", Mode: iofs.ModeDir | 0755},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildSisoTapResult([]*fs.TapFSEntry{tc.entry}, t.TempDir())
			if got.Error == "" {
				t.Errorf("buildSisoTapResult(%+v).Error = empty, want non-empty error", tc.entry)
			}
		})
	}
}

func TestBuildSisoTapResult_SeparateMountPointAndDir(t *testing.T) {
	mountRoot := t.TempDir()
	outRoot := filepath.Join(t.TempDir(), "ns_src")

	mustMkdirAll(t, filepath.Join(mountRoot, "src"))
	mustMkdirAll(t, filepath.Join(mountRoot, "out/moved/sub"))
	mustWriteFile(t, filepath.Join(mountRoot, "src/a.txt"), "a")
	mustWriteFile(t, filepath.Join(mountRoot, "out/moved/sub/out.txt"), "out")

	b := newSisoTapBuilder(mountRoot, outRoot)
	for _, entry := range []*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/src",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "a.txt"}),
		},
		{Type: fs.TapFSOpenRead, Path: "/src/a.txt", Mode: 0644},
		{Type: fs.TapFSMkdir, Path: "/out/stage", Mode: iofs.ModeDir | 0755},
		{Type: fs.TapFSRename, AuxPath: "/out/stage", Path: "/out/moved", Mode: iofs.ModeDir | 0755},
	} {
		b.recordEntry(entry)
	}
	got := b.result()
	if got.Error != "" {
		t.Fatalf("result().Error = %q, want empty", got.Error)
	}
	wantReads := []string{
		filepath.Join(outRoot, "src"),
		filepath.Join(outRoot, "src/a.txt"),
	}
	if !reflect.DeepEqual(got.Reads, wantReads) {
		t.Errorf("result().Reads = %v, want %v", got.Reads, wantReads)
	}
	wantWrites := []string{
		filepath.Join(outRoot, "out/moved"),
		filepath.Join(outRoot, "out/moved/sub"),
		filepath.Join(outRoot, "out/moved/sub/out.txt"),
	}
	if !reflect.DeepEqual(got.Writes, wantWrites) {
		t.Errorf("result().Writes = %v, want %v", got.Writes, wantWrites)
	}
	wantReaddirs := []*sisoReaddir{
		{
			Dir:     filepath.Join(outRoot, "src"),
			Entries: []sisoDirent{{Name: "a.txt"}},
		},
	}
	if !reflect.DeepEqual(got.Readdirs, wantReaddirs) {
		t.Errorf("result().Readdirs = %+v, want %+v", got.Readdirs, wantReaddirs)
	}
}

func TestBuildSisoTapResult_InvalidUTF8ListingOmitted(t *testing.T) {
	tmpDir := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmpDir, "dir"))
	mustWriteFile(t, filepath.Join(tmpDir, "dir/good.txt"), "g")
	mustWriteFile(t, filepath.Join(tmpDir, "dir/bad_\xff.txt"), "b")

	got := buildSisoTapResult([]*fs.TapFSEntry{
		{
			Type: fs.TapFSReadDir,
			Path: "/dir",
			Mode: iofs.ModeDir | 0755,
			Hash: dirSnapHash(t, rbListItem{name: "bad_\xff.txt"}, rbListItem{name: "good.txt"}),
		},
	}, tmpDir)
	if !strings.Contains(got.Error, "non-UTF-8 name") {
		t.Errorf("Error = %q, want substring %q", got.Error, "non-UTF-8 name")
	}
	if len(got.Readdirs) != 0 {
		t.Errorf("Readdirs = %+v, want empty when listing has non-UTF-8 name", got.Readdirs)
	}
}
