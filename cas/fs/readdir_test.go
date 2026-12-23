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
	"encoding/hex"
	"errors"
	iofs "io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs/ioctl"
	"github.com/google/abfs/cas/hash/hashers/sha1"
)

type rawRecord struct {
	hdr  ioctl.CasfsDirEntryHeader
	name string
	ari  string
}

func encodeRecords(t *testing.T, recs []rawRecord) []byte {
	t.Helper()
	var out []byte
	for _, r := range recs {
		hdr := r.hdr
		hdr.NameLen = uint16(len(r.name))
		hdr.AriLen = uint16(len(r.ari))
		hdrBytes := unsafe.Slice((*byte)(unsafe.Pointer(&hdr)), unsafe.Sizeof(hdr))
		out = append(out, hdrBytes...)
		out = append(out, r.name...)
		out = append(out, 0)
		out = append(out, r.ari...)
		out = append(out, 0)
	}
	return out
}

func mustHex20(t *testing.T, s string) [ioctl.CasfsHashLen]byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	require.Len(t, b, ioctl.CasfsHashLen)
	var out [ioctl.CasfsHashLen]byte
	copy(out[:], b)
	return out
}

func TestScanDirPaginationAndMetadata(t *testing.T) {
	fileSha := mustHex20(t, "0123456789abcdef0123456789abcdef01234567")
	commitSha := mustHex20(t, "fedcba9876543210fedcba9876543210fedcba98")

	// Intentionally use odd name/ARI lengths so subsequent headers start at
	// unaligned byte offsets inside the batch buffer.
	batch0 := []rawRecord{
		{
			name: ".",
			hdr:  ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFDIR | 0755, Type: ioctl.CASFS_TYPE_DIR},
		},
		{
			name: "..",
			hdr:  ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFDIR | 0755, Type: ioctl.CASFS_TYPE_DIR},
		},
		{
			name: "z.txt",
			hdr: ioctl.CasfsDirEntryHeader{
				CtimeSec:    1700000001,
				CtimeNsec:   111,
				MtimeSec:    1700000002,
				MtimeNsec:   222,
				Size:        4096,
				Ino:         42,
				Dev:         7,
				Mode:        syscall.S_IFREG | 0644,
				Uid:         1000,
				Gid:         2000,
				Dirtiness:   3,
				Type:        ioctl.CASFS_TYPE_REG,
				BackendType: 0,
				Flags:       ioctl.CASFS_FLAG_LOADED | ioctl.CASFS_FLAG_DEBUG,
				Sha:         fileSha,
			},
		},
		{
			name: "a",
			ari:  "rbe:a74c3a395edd928f9e9ce31c7ad36987e79a6d10e6746d949183e89ebf0dfc05:34102",
			hdr: ioctl.CasfsDirEntryHeader{
				Size:        34102,
				Ino:         43,
				Mode:        syscall.S_IFREG | 0755,
				Type:        ioctl.CASFS_TYPE_REG_EXEC,
				BackendType: 3,
				Flags:       ioctl.CASFS_FLAG_HAS_ARI | ioctl.CASFS_FLAG_EXCLUDED,
				// Populate Sha to verify ARI entries never expose stale hashes.
				Sha: fileSha,
			},
		},
	}
	batch1 := []rawRecord{
		{
			name: "submod",
			hdr: ioctl.CasfsDirEntryHeader{
				Ino:       44,
				Mode:      syscall.S_IFDIR | 0755,
				Type:      ioctl.CASFS_TYPE_COMMIT,
				Flags:     ioctl.CASFS_FLAG_LOADED,
				CommitSha: commitSha,
			},
		},
		{
			name: "link",
			hdr: ioctl.CasfsDirEntryHeader{
				Ino:  45,
				Mode: syscall.S_IFLNK | 0777,
				Type: ioctl.CASFS_TYPE_SYMLINK,
			},
		},
	}

	batches := [][]byte{
		encodeRecords(t, batch0),
		encodeRecords(t, batch1),
	}
	counts := []uint32{uint32(len(batch0)), uint32(len(batch1))}

	var calls int
	mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
		idx := int(req.Cookie)
		require.Less(t, idx, len(batches))
		calls++

		n := copy(dst, batches[idx])
		require.Equal(t, len(batches[idx]), n)
		req.BytesWritten = uint64(n)
		req.EntriesCount = counts[idx]
		req.Cookie = uint64(idx + 1)
		if idx+1 < len(batches) {
			req.HasMore = 1
		} else {
			req.HasMore = 0
		}
		return 0
	}

	dir := t.TempDir()
	var scanned []*DirEntry
	for e, err := range scanDir(dir, mockIoctl) {
		require.NoError(t, err)
		scanned = append(scanned, e)
	}

	require.Equal(t, 2, calls)
	require.Len(t, scanned, 4)

	// Verify entry 0 ("z.txt") full metadata & io/fs conformance.
	z := scanned[0]
	require.Equal(t, "z.txt", z.Name())
	require.False(t, z.IsDir())
	require.Equal(t, iofs.FileMode(0), z.Type())
	require.Equal(t, iofs.FileMode(0644), z.Mode())
	require.Equal(t, uint32(syscall.S_IFREG|0644), z.RawMode())
	require.Equal(t, int64(4096), z.Size())
	require.Equal(t, uint64(42), z.Ino())
	require.Equal(t, uint32(7), z.Dev())
	require.Equal(t, uint32(1000), z.Uid())
	require.Equal(t, uint32(2000), z.Gid())
	require.Equal(t, time.Unix(1700000001, 111), z.ChangeTime())
	require.Equal(t, time.Unix(1700000002, 222), z.ModTime())
	require.Equal(t, int32(3), z.Dirtiness())
	require.True(t, z.Dirty())
	require.Equal(t, uint8(ioctl.CASFS_TYPE_REG), z.EntryType())
	require.Equal(t, uint8(0), z.BackendType())
	require.True(t, z.Loaded())
	require.False(t, z.Excluded())
	require.True(t, z.Debug())
	require.False(t, z.IsARI())
	require.Empty(t, z.ARI())

	expectedHash, err := sha1.NewHash("0123456789abcdef0123456789abcdef01234567")
	require.NoError(t, err)
	require.True(t, z.Hash().Equals(expectedHash))
	require.Nil(t, z.CommitHash())

	// Mutating returned Hash().Data() or Sys() must not corrupt DirEntry.
	z.Hash().Data()[0] ^= 0xff
	require.True(t, z.Hash().Equals(expectedHash))
	sysHdr, ok := z.Sys().(*ioctl.CasfsDirEntryHeader)
	require.True(t, ok)
	sysHdr.Size = 999
	require.Equal(t, int64(4096), z.Size())

	info, err := z.Info()
	require.NoError(t, err)
	require.Equal(t, "z.txt", info.Name())
	require.Equal(t, int64(4096), info.Size())
	require.Equal(t, iofs.FileMode(0644), info.Mode())
	require.Equal(t, z.ModTime(), info.ModTime())
	require.False(t, info.IsDir())

	// Verify entry 1 ("a" with ARI): ARI and Hash are mutually exclusive.
	a := scanned[1]
	require.Equal(t, "a", a.Name())
	require.True(t, a.IsARI())
	require.Equal(t, "rbe:a74c3a395edd928f9e9ce31c7ad36987e79a6d10e6746d949183e89ebf0dfc05:34102", a.ARI())
	require.Nil(t, a.Hash())
	require.Nil(t, a.CommitHash())
	require.Equal(t, uint8(3), a.BackendType())
	require.True(t, a.Excluded())
	require.False(t, a.Loaded())
	require.Equal(t, iofs.FileMode(0755), a.Mode())

	// Verify entry 2 ("submod" with CommitHash).
	sub := scanned[2]
	require.Equal(t, "submod", sub.Name())
	require.True(t, sub.IsDir())
	require.Equal(t, iofs.ModeDir, sub.Type())
	expectedCommitHash, err := sha1.NewHash("fedcba9876543210fedcba9876543210fedcba98")
	require.NoError(t, err)
	require.True(t, sub.CommitHash().Equals(expectedCommitHash))

	// Verify entry 3 ("link" symlink).
	link := scanned[3]
	require.Equal(t, "link", link.Name())
	require.False(t, link.IsDir())
	require.Equal(t, iofs.ModeSymlink, link.Type())
	require.Equal(t, uint8(ioctl.CASFS_TYPE_SYMLINK), link.EntryType())

	// Exercise readDir sorting and readDirStd adaptation directly.
	calls = 0
	sorted, err := readDir(dir, mockIoctl)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	names := make([]string, len(sorted))
	for i, e := range sorted {
		names[i] = e.Name()
	}
	require.Equal(t, []string{"a", "link", "submod", "z.txt"}, names)

	calls = 0
	stdEntries, err := readDirStd(dir, mockIoctl)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Len(t, stdEntries, 4)
	stdNames := make([]string, len(stdEntries))
	for i, e := range stdEntries {
		stdNames[i] = e.Name()
		fi, infoErr := e.Info()
		require.NoError(t, infoErr)
		require.Equal(t, e.Name(), fi.Name())
	}
	require.Equal(t, []string{"a", "link", "submod", "z.txt"}, stdNames)
}

func TestReadDirBufferOptionsAndEmptyDir(t *testing.T) {
	dir := t.TempDir()
	raw := encodeRecords(t, []rawRecord{
		{name: "b.txt", hdr: ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFREG | 0644}},
		{name: "a.txt", hdr: ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFREG | 0644}},
	})

	t.Run("WithReadDirBufferSize", func(t *testing.T) {
		var gotBufLen int
		var gotReqSize uint64
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			gotBufLen = len(dst)
			gotReqSize = req.BufSize
			n := copy(dst, raw)
			req.BytesWritten = uint64(n)
			req.EntriesCount = 2
			req.HasMore = 0
			return 0
		}
		entries, err := readDir(dir, mockIoctl, WithReadDirBufferSize(2048))
		require.NoError(t, err)
		require.Equal(t, 2048, gotBufLen)
		require.Equal(t, uint64(2048), gotReqSize)
		require.Len(t, entries, 2)
		require.Equal(t, "a.txt", entries[0].Name())
		require.Equal(t, "b.txt", entries[1].Name())
	})

	t.Run("WithReadDirBuffer reuse", func(t *testing.T) {
		callerBuf := make([]byte, 1024)
		var seenPtrs []uintptr
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			seenPtrs = append(seenPtrs, uintptr(unsafe.Pointer(&dst[0])))
			require.Equal(t, len(callerBuf), len(dst))
			n := copy(dst, raw)
			req.BytesWritten = uint64(n)
			req.EntriesCount = 2
			req.HasMore = 0
			return 0
		}

		for range 2 {
			entries, err := readDir(dir, mockIoctl, WithReadDirBuffer(callerBuf))
			require.NoError(t, err)
			require.Len(t, entries, 2)
		}
		require.Len(t, seenPtrs, 2)
		expectedPtr := uintptr(unsafe.Pointer(&callerBuf[0]))
		require.Equal(t, expectedPtr, seenPtrs[0])
		require.Equal(t, expectedPtr, seenPtrs[1])
	})

	t.Run("empty directory", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = 0
			req.EntriesCount = 0
			req.HasMore = 0
			return 0
		}
		entries, err := readDir(dir, mockIoctl)
		require.NoError(t, err)
		require.Empty(t, entries)
	})
}

func TestScanDirEINTRRetry(t *testing.T) {
	batch0 := encodeRecords(t, []rawRecord{
		{name: "b", hdr: ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFREG | 0644}},
	})
	batch1 := encodeRecords(t, []rawRecord{
		{name: "a", hdr: ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFREG | 0644}},
	})

	eintrRemaining := map[uint64]int{0: 2, 1: 1}
	var calls int
	mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
		calls++
		if eintrRemaining[req.Cookie] > 0 {
			eintrRemaining[req.Cookie]--
			return syscall.EINTR
		}
		switch req.Cookie {
		case 0:
			req.BytesWritten = uint64(copy(dst, batch0))
			req.EntriesCount = 1
			req.HasMore = 1
			req.Cookie = 1
		case 1:
			req.BytesWritten = uint64(copy(dst, batch1))
			req.EntriesCount = 1
			req.HasMore = 0
			req.Cookie = 2
		default:
			t.Fatalf("unexpected cookie %d", req.Cookie)
		}
		return 0
	}

	entries, err := readDir(t.TempDir(), mockIoctl)
	require.NoError(t, err)
	require.Equal(t, 5, calls) // 2 EINTR + 1 success for batch0, 1 EINTR + 1 success for batch1
	require.Len(t, entries, 2)
	require.Equal(t, "a", entries[0].Name())
	require.Equal(t, "b", entries[1].Name())
}

func TestScanDirEarlyBreakStopsPagination(t *testing.T) {
	batch0 := encodeRecords(t, []rawRecord{
		{name: "first", hdr: ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFREG | 0644}},
		{name: "second", hdr: ioctl.CasfsDirEntryHeader{Mode: syscall.S_IFREG | 0644}},
	})

	calls := 0
	mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
		calls++
		n := copy(dst, batch0)
		req.BytesWritten = uint64(n)
		req.EntriesCount = 2
		req.HasMore = 1
		req.Cookie = 2
		return 0
	}

	buf := make([]byte, 4096)
	var seen []string
	scanDirWithIoctl("/fake/dir", 0, buf, mockIoctl, func(e *DirEntry, err error) bool {
		require.NoError(t, err)
		seen = append(seen, e.Name())
		return false // stop after first entry
	})

	require.Equal(t, 1, calls)
	require.Equal(t, []string{"first"}, seen)
}

func TestScanDirErrorCases(t *testing.T) {
	t.Run("ioctl errno", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, _ *ioctl.CasfsReadDirArgs) syscall.Errno {
			return syscall.ENOTTY
		}
		buf := make([]byte, 1024)
		var gotErr error
		scanDirWithIoctl("/non/casfs", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.True(t, errors.Is(gotErr, syscall.ENOTTY))
	})

	t.Run("bytes_written exceeds buffer", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = req.BufSize + 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "exceeds buffer size")
	})

	t.Run("truncated header", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(ioctl.SizeOfCasfsDirEntryHeader) - 1
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "truncated entry header")
	})

	t.Run("record overflows bytes_written", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: "hello.txt"}})
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			copy(dst, raw)
			req.BytesWritten = uint64(len(raw) - 1)
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "overflows buffer")
	})

	t.Run("no progress with has_more set", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = 0
			req.EntriesCount = 0
			req.HasMore = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "no progress")
	})

	t.Run("zero bytes with entries_count nonzero and has_more set", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = 0
			req.EntriesCount = 2
			req.HasMore = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "entries_count=2")
	})

	t.Run("zero bytes with entries_count nonzero and has_more clear", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = 0
			req.EntriesCount = 1
			req.HasMore = 0
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "entries_count=1")
	})

	t.Run("nonzero bytes with entries_count zero", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: "a.txt"}})
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 0
			req.HasMore = 0
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "entries_count=0")
	})

	t.Run("entries_count mismatch", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: "a.txt"}, {name: "b.txt"}})
		for _, badCount := range []uint32{1, 3} {
			mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
				req.BytesWritten = uint64(copy(dst, raw))
				req.EntriesCount = badCount
				req.HasMore = 0
				return 0
			}
			buf := make([]byte, 512)
			var gotErr error
			scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
				gotErr = err
				return true
			})
			require.Error(t, gotErr)
			require.Contains(t, gotErr.Error(), "entries_count mismatch")
		}
	})

	t.Run("zero bytes with advancing cookie and has_more set", func(t *testing.T) {
		mockIoctl := func(_ uintptr, _ []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = 0
			req.EntriesCount = 0
			req.HasMore = 1
			req.Cookie++
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "no progress")
	})

	t.Run("unchanged cookie with bytes_written nonzero and has_more set", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: "a.txt"}})
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			req.HasMore = 1
			// req.Cookie deliberately left equal to input cookie
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "cookie did not advance")
	})

	t.Run("cyclic cookie with bytes_written nonzero and has_more set", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: "a.txt"}})
		nextCookies := []uint64{1, 2, 1}
		step := 0
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			require.Less(t, step, len(nextCookies))
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			req.HasMore = 1
			req.Cookie = nextCookies[step]
			step++
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "repeated cookie")
	})

	t.Run("empty entry name", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: ""}})
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "empty entry name")
	})

	t.Run("invalid entry names with separator or embedded NUL", func(t *testing.T) {
		for _, badName := range []string{"../escape", "a/b", "/etc/passwd", "foo\x00bar"} {
			raw := encodeRecords(t, []rawRecord{{name: badName}})
			mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
				req.BytesWritten = uint64(copy(dst, raw))
				req.EntriesCount = 1
				return 0
			}
			buf := make([]byte, 512)
			var gotErr error
			scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
				gotErr = err
				return true
			})
			require.Error(t, gotErr, "expected error for name %q", badName)
			require.Contains(t, gotErr.Error(), "invalid entry name")
		}
	})

	t.Run("embedded NUL in ARI", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{
			name: "blob.bin",
			ari:  "rbe:abc\x00def",
			hdr:  ioctl.CasfsDirEntryHeader{Flags: ioctl.CASFS_FLAG_HAS_ARI},
		}})
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "invalid entry ARI")
	})

	t.Run("non-zero name terminator", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{name: "hello.txt"}})
		nameTermIdx := int(ioctl.SizeOfCasfsDirEntryHeader) + len("hello.txt")
		raw[nameTermIdx] = 'X'
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "not NUL-terminated")
	})

	t.Run("non-zero ARI terminator", func(t *testing.T) {
		raw := encodeRecords(t, []rawRecord{{
			name: "blob.bin",
			ari:  "rbe:abc:123",
			hdr:  ioctl.CasfsDirEntryHeader{Flags: ioctl.CASFS_FLAG_HAS_ARI},
		}})
		raw[len(raw)-1] = 'X'
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "not NUL-terminated")
	})

	t.Run("size exceeding MaxInt64 rejected and DirEntry.Size clamped", func(t *testing.T) {
		oversized := uint64(math.MaxInt64) + 1
		raw := encodeRecords(t, []rawRecord{{
			name: "huge.bin",
			hdr:  ioctl.CasfsDirEntryHeader{Size: oversized, Mode: syscall.S_IFREG | 0644},
		}})
		mockIoctl := func(_ uintptr, dst []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
			req.BytesWritten = uint64(copy(dst, raw))
			req.EntriesCount = 1
			return 0
		}
		buf := make([]byte, 512)
		var gotErr error
		scanDirWithIoctl("/fake", 0, buf, mockIoctl, func(_ *DirEntry, err error) bool {
			gotErr = err
			return true
		})
		require.Error(t, gotErr)
		require.Contains(t, gotErr.Error(), "invalid entry size")

		clamped := NewDirEntry("huge.bin", "", ioctl.CasfsDirEntryHeader{Size: oversized})
		require.Equal(t, int64(math.MaxInt64), clamped.Size())
		clampedMax := NewDirEntry("max.bin", "", ioctl.CasfsDirEntryHeader{Size: math.MaxUint64})
		require.Equal(t, int64(math.MaxInt64), clampedMax.Size())
	})
}

func TestReadDirOSFailuresNoFallback(t *testing.T) {
	dir := t.TempDir()

	// Non-CASFS directory must fail (no fallback to os.ReadDir).
	_, err := ReadDir(dir)
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.ENOTTY), "expected ENOTTY on non-CASFS dir, got: %v", err)

	// ReadDirStd propagates the same failure.
	_, err = ReadDirStd(dir)
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.ENOTTY))

	// Non-existent path.
	_, err = ReadDir(filepath.Join(dir, "missing"))
	require.Error(t, err)
	require.True(t, errors.Is(err, os.ErrNotExist))

	// Regular file returns ENOTDIR (because O_DIRECTORY is used).
	regPath := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(regPath, []byte("hi"), 0644))
	_, err = ReadDir(regPath)
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.ENOTDIR), "expected ENOTDIR on file, got: %v", err)

	// Symlink to directory with WithReadDirNoFollow fails with ELOOP or ENOTDIR
	// (Linux open(2) may return either when O_DIRECTORY|O_NOFOLLOW is set).
	subDir := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(subDir, 0755))
	linkPath := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(subDir, linkPath))
	_, err = ReadDir(linkPath, WithReadDirNoFollow())
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR),
		"expected ELOOP or ENOTDIR with WithReadDirNoFollow, got: %v", err)

	// Invalid buffer options.
	_, err = ReadDir(dir, WithReadDirBufferSize(0))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))

	_, err = ReadDir(dir, WithReadDirBufferSize(-1))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))

	_, err = ReadDir(dir, WithReadDirBufferSize(MaxReadDirBufSize+1))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))

	_, err = ReadDir(dir, WithReadDirBuffer([]byte{}))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))

	_, err = ReadDir(dir, WithReadDirBuffer(nil))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))

	// WithReadDirBuffer(nil) still overrides WithReadDirBufferSize and fails with EINVAL.
	_, err = ReadDir(dir, WithReadDirBufferSize(4096), WithReadDirBuffer(nil))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))

	_, err = ReadDir(dir, WithReadDirBuffer(make([]byte, MaxReadDirBufSize+1)))
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EINVAL))
}
