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

package xattr

import (
	"errors"
	iofs "io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/hash/hashers"
	"github.com/google/abfs/cas/hash/hashers/sha1"
)

func TestConsumeTapEvents_FetchFailure(t *testing.T) {
	hasher := sha1.NewHasher()
	blobHash, err := hasher.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)
	otherHash, err := hasher.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	require.NoError(t, err)

	t.Run("hash_fetch_failure_deduplicates_and_drains", func(t *testing.T) {
		ch := make(chan *fs.TapFSEntry)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer close(ch)
			ch <- &fs.TapFSEntry{Type: fs.TapFSOpenRead, Path: "/src/ok.c", Hash: otherHash}
			ch <- &fs.TapFSEntry{Type: fs.TapFSFetchFailure, Path: "/src/missing.c", Hash: blobHash}
			ch <- &fs.TapFSEntry{Type: fs.TapFSFetchFailure, Path: "/src/missing.c", Hash: blobHash}
			ch <- &fs.TapFSEntry{Type: fs.TapFSFetchFailure, Path: "/src/second.c", Hash: otherHash}
			ch <- &fs.TapFSEntry{Type: fs.TapFSOpenRead, Path: "/src/after.c", Hash: otherHash}
		}()

		var seen []string
		err := consumeTapEvents(ch, func(e *fs.TapFSEntry) {
			seen = append(seen, e.Path)
		})
		<-done

		require.Error(t, err)
		require.True(t, errors.Is(err, fs.ErrTapFetchFailure))
		var fetchErr *fs.TapFetchFailureError
		require.True(t, errors.As(err, &fetchErr))
		require.Len(t, fetchErr.Failures, 2)
		require.Contains(t, err.Error(), "cacheman failed to retrieve 2 files from remote storage:")
		require.Contains(t, err.Error(), "src/missing.c (hash "+blobHash.String()+")")
		require.Contains(t, err.Error(), "src/second.c (hash "+otherHash.String()+")")
		require.Equal(t, []string{"/src/ok.c", "/src/after.c"}, seen)
	})

	t.Run("ari_fetch_failure_reports_ari", func(t *testing.T) {
		ch := make(chan *fs.TapFSEntry, 1)
		ch <- &fs.TapFSEntry{
			Type:  fs.TapFSFetchFailure,
			IsARI: true,
			Path:  "/prebuilt/tool",
			ARI:   "rbe:deadbeef:256",
		}
		close(ch)

		called := false
		err := consumeTapEvents(ch, func(e *fs.TapFSEntry) {
			called = true
		})

		require.Error(t, err)
		require.True(t, errors.Is(err, fs.ErrTapFetchFailure))
		require.Equal(t, "cacheman failed to retrieve file from remote storage: prebuilt/tool (ari rbe:deadbeef:256)", err.Error())
		require.False(t, called)
	})

	t.Run("no_fetch_failure_succeeds", func(t *testing.T) {
		ch := make(chan *fs.TapFSEntry, 2)
		ch <- &fs.TapFSEntry{Type: fs.TapFSOpenRead, Path: "/src/a.c", Hash: blobHash}
		ch <- &fs.TapFSEntry{Type: fs.TapFSOpenWrite, Path: "/out/a.o", Hash: otherHash}
		close(ch)

		var seen []string
		err := consumeTapEvents(ch, func(e *fs.TapFSEntry) {
			seen = append(seen, e.Path)
		})

		require.NoError(t, err)
		require.Equal(t, []string{"/src/a.c", "/out/a.o"}, seen)
	})
}

type fakeBackendFS struct {
	fs.FS
	mountPath string
	stats     map[string]fs.BackendStat
}

func (f *fakeBackendFS) MountPath() string {
	return f.mountPath
}

func (f *fakeBackendFS) BackendStat(fullPath string) (*fs.BackendStat, error) {
	rel := "/" + strings.TrimPrefix(strings.TrimPrefix(fullPath, f.mountPath), "/")
	if bs, ok := f.stats[rel]; ok {
		out := bs
		return &out, nil
	}
	return nil, iofs.ErrNotExist
}

func TestTapResolver(t *testing.T) {
	hasher := hashers.CreateHasher(hashers.HasherTypeSHA1)
	fileStat := fs.BackendStat{
		Hash: hasher.EmptyFileHash(),
		Mode: 0644,
		Size: 42,
	}

	tests := []struct {
		name        string
		events      []*fs.TapFSEntry
		diskFiles   map[string]fs.BackendStat
		wantReads   []string
		wantWrites  []string
		wantDeletes []string
	}{
		{
			name: "hardlink records source as read and target as write",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSLink, AuxPath: "/src/orig.bin", Path: "/out/linked.bin", Hash: hasher.EmptyFileHash(), Mode: 0644, Size: 42},
			},
			diskFiles: map[string]fs.BackendStat{
				"/out/linked.bin": fileStat,
			},
			wantReads:   []string{"/src/orig.bin"},
			wantWrites:  []string{"/out/linked.bin"},
			wantDeletes: nil,
		},
		{
			name: "hardlink from file written in same command skips source read",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSOpenWrite, Path: "/out/gen.bin", Mode: 0644},
				{Type: fs.TapFSLink, AuxPath: "/out/gen.bin", Path: "/out/linked.bin", Hash: hasher.EmptyFileHash(), Mode: 0644, Size: 42},
			},
			diskFiles: map[string]fs.BackendStat{
				"/out/gen.bin":    fileStat,
				"/out/linked.bin": fileStat,
			},
			wantReads:   nil,
			wantWrites:  []string{"/out/gen.bin", "/out/linked.bin"},
			wantDeletes: nil,
		},
		{
			name: "file attr change records read and write",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSAttrChange, Path: "/out/run.sh", Hash: hasher.EmptyFileHash(), Mode: 0755},
			},
			diskFiles: map[string]fs.BackendStat{
				"/out/run.sh": {Hash: hasher.EmptyFileHash(), Mode: 0755, Size: 42},
			},
			wantReads:   []string{"/out/run.sh"},
			wantWrites:  []string{"/out/run.sh"},
			wantDeletes: nil,
		},
		{
			name: "directory attr change after cp -a preserves copied children",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSMkdir, Path: "/out/dst", Mode: iofs.ModeDir | 0755},
				{Type: fs.TapFSOpenWrite, Path: "/out/dst/file.txt", Mode: 0644},
				{Type: fs.TapFSMkdir, Path: "/out/dst/sub", Mode: iofs.ModeDir | 0755},
				{Type: fs.TapFSOpenWrite, Path: "/out/dst/sub/nested.txt", Mode: 0644},
				{Type: fs.TapFSAttrChange, Path: "/out/dst/sub", Mode: iofs.ModeDir | 0755},
				{Type: fs.TapFSAttrChange, Path: "/out/dst", Mode: iofs.ModeDir | 0755},
			},
			diskFiles: map[string]fs.BackendStat{
				"/out/dst/file.txt":       fileStat,
				"/out/dst/sub/nested.txt": fileStat,
			},
			wantReads:   nil,
			wantWrites:  []string{"/out/dst", "/out/dst/file.txt", "/out/dst/sub", "/out/dst/sub/nested.txt"},
			wantDeletes: nil,
		},
		{
			name: "attr change on untouched directory is ignored",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSAttrChange, Path: "/out/existing_dir", Mode: iofs.ModeDir | 0755},
			},
			wantReads:   nil,
			wantWrites:  nil,
			wantDeletes: nil,
		},
		{
			name: "pre-write reads and deletes are preserved while post-write reads are filtered",
			events: []*fs.TapFSEntry{
				{Type: fs.TapFSStat, Path: "/out/libfoo.a", Hash: hasher.EmptyFileHash(), Mode: 0644},
				{Type: fs.TapFSUnlink, Path: "/out/libfoo.a", Mode: 0644},
				{Type: fs.TapFSOpenWrite, Path: "/out/libfoo.a.tmp", Mode: 0644},
				{Type: fs.TapFSRename, AuxPath: "/out/libfoo.a.tmp", Path: "/out/libfoo.a", Mode: 0644},
				{Type: fs.TapFSOpenRead, Path: "/out/libfoo.a", Hash: hasher.EmptyFileHash(), Mode: 0644},
			},
			diskFiles: map[string]fs.BackendStat{
				"/out/libfoo.a": fileStat,
			},
			wantReads:   []string{"/out/libfoo.a"},
			wantWrites:  []string{"/out/libfoo.a"},
			wantDeletes: []string{"/out/libfoo.a", "/out/libfoo.a.tmp"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newTapResolver()
			for _, ev := range tc.events {
				r.handleEvent(ev)
			}
			fakeFS := &fakeBackendFS{
				mountPath: "/mnt",
				stats:     tc.diskFiles,
			}
			got, err := r.finalize(fakeFS, hasher)
			require.NoError(t, err)

			assertKeysMatch(t, got.Reads, tc.wantReads, "Reads")
			assertKeysMatch(t, got.Writes, tc.wantWrites, "Writes")
			assertKeysMatch(t, got.Deletes, tc.wantDeletes, "Deletes")
		})
	}
}

func assertKeysMatch[V any](t *testing.T, m map[string]V, want []string, label string) {
	t.Helper()
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	if len(want) == 0 {
		require.Empty(t, got, "unexpected %s keys", label)
		return
	}
	require.ElementsMatch(t, want, got, "mismatch in %s keys", label)
}
