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
	"bytes"
	"cmp"
	"fmt"
	iofs "io/fs"
	"iter"
	"math"
	"os"
	"runtime"
	"slices"
	"syscall"
	"time"
	"unsafe"

	"github.com/google/abfs/cas/fs/ioctl"
	"github.com/google/abfs/cas/hash"
	"github.com/google/abfs/cas/hash/hashers/sha1"
)

const (
	// DefaultReadDirBufSize is the default buffer size used for batched
	// CASFS_IOC_READ_DIR_ENTRIES ioctl calls.
	DefaultReadDirBufSize = 64 * 1024

	// MaxReadDirBufSize is the upper bound on per-ioctl batch buffer sizes
	// accepted by WithReadDirBufferSize and WithReadDirBuffer, matching the
	// 1 MiB per-batch cap enforced by CASFS.
	MaxReadDirBufSize = 1 * 1024 * 1024
)

// DirEntry represents a single CASFS directory entry returned by
// CASFS_IOC_READ_DIR_ENTRIES. It implements both io/fs.DirEntry and
// io/fs.FileInfo using the metadata already returned by the ioctl, avoiding
// extra stat syscalls on Info().
type DirEntry struct {
	name string
	ari  string
	hdr  ioctl.CasfsDirEntryHeader
}

// NewDirEntry constructs a DirEntry from its name, optional ARI, and raw header.
func NewDirEntry(name, ari string, hdr ioctl.CasfsDirEntryHeader) *DirEntry {
	return &DirEntry{
		name: name,
		ari:  ari,
		hdr:  hdr,
	}
}

var (
	_ iofs.DirEntry = (*DirEntry)(nil)
	_ iofs.FileInfo = (*DirEntry)(nil)
)

// Name returns the base name of the entry.
func (e *DirEntry) Name() string {
	return e.name
}

// IsDir reports whether the entry describes a directory.
func (e *DirEntry) IsDir() bool {
	return e.Mode().IsDir()
}

// Type returns the type bits for the entry (matching io/fs.DirEntry).
func (e *DirEntry) Type() iofs.FileMode {
	return e.Mode().Type()
}

// Info returns the io/fs.FileInfo for the entry without making extra syscalls.
func (e *DirEntry) Info() (iofs.FileInfo, error) {
	return e, nil
}

// Size returns the length in bytes for regular files; system-dependent for others.
// Values exceeding math.MaxInt64 are clamped so Size never wraps negative.
func (e *DirEntry) Size() int64 {
	if e.hdr.Size > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(e.hdr.Size)
}

// Mode returns the file mode bits converted from the POSIX mode in the header.
func (e *DirEntry) Mode() iofs.FileMode {
	return OSModeToFSMode(e.hdr.Mode)
}

// ModTime returns the modification time of the entry.
func (e *DirEntry) ModTime() time.Time {
	return time.Unix(int64(e.hdr.MtimeSec), int64(e.hdr.MtimeNsec))
}

// Sys returns a pointer to a copy of the underlying CasfsDirEntryHeader.
func (e *DirEntry) Sys() any {
	hdr := e.hdr
	return &hdr
}

// String formats the directory entry consistently with io/fs.FormatDirEntry.
func (e *DirEntry) String() string {
	return iofs.FormatDirEntry(e)
}

// ChangeTime returns the inode status change time (ctime) of the entry.
func (e *DirEntry) ChangeTime() time.Time {
	return time.Unix(int64(e.hdr.CtimeSec), int64(e.hdr.CtimeNsec))
}

// RawMode returns the raw POSIX st_mode bits from the ioctl header.
func (e *DirEntry) RawMode() uint32 {
	return e.hdr.Mode
}

// Ino returns the inode number.
func (e *DirEntry) Ino() uint64 {
	return e.hdr.Ino
}

// Dev returns the device ID.
func (e *DirEntry) Dev() uint32 {
	return e.hdr.Dev
}

// Uid returns the owner user ID.
func (e *DirEntry) Uid() uint32 {
	return e.hdr.Uid
}

// Gid returns the owner group ID.
func (e *DirEntry) Gid() uint32 {
	return e.hdr.Gid
}

// EntryType returns the CASFS_TYPE_* entry type code.
func (e *DirEntry) EntryType() uint8 {
	return e.hdr.Type
}

// BackendType returns the raw backend type code from the ioctl header.
// Prefer IsARI() to distinguish ARI-backed entries from hash-backed entries,
// as raw backend type codes differ across CASFS implementations.
func (e *DirEntry) BackendType() uint8 {
	return e.hdr.BackendType
}

// Flags returns the raw CASFS_FLAG_* bitmask.
func (e *DirEntry) Flags() uint16 {
	return e.hdr.Flags
}

// Loaded reports whether the entry has been fetched locally to the filesystem.
func (e *DirEntry) Loaded() bool {
	return e.hdr.Flags&ioctl.CASFS_FLAG_LOADED != 0
}

// Excluded reports whether the entry is excluded from parent hash calculation.
func (e *DirEntry) Excluded() bool {
	return e.hdr.Flags&ioctl.CASFS_FLAG_EXCLUDED != 0
}

// Debug reports whether dynamic debug is enabled for the entry.
func (e *DirEntry) Debug() bool {
	return e.hdr.Flags&ioctl.CASFS_FLAG_DEBUG != 0
}

// IsARI reports whether the entry is backed by an ARI reference rather than a
// content hash (ARI and Hash are mutually exclusive).
func (e *DirEntry) IsARI() bool {
	return e.hdr.Flags&ioctl.CASFS_FLAG_HAS_ARI != 0 || e.ari != ""
}

// Dirty reports whether the entry has uncommitted local modifications.
func (e *DirEntry) Dirty() bool {
	return e.hdr.Dirtiness != 0
}

// Dirtiness returns the raw dirtiness counter for the entry.
func (e *DirEntry) Dirtiness() int32 {
	return e.hdr.Dirtiness
}

// Hash returns the in-memory content/tree hash from the ioctl header, or nil
// if the entry is ARI-backed (ARI and Hash are mutually exclusive). Unlike
// FS.Hash, this does not trigger a snapshot, so the hash may be stale or zero
// when Dirty() is true or for unhashed/special entries.
func (e *DirEntry) Hash() hash.Hash {
	if e.IsARI() {
		return nil
	}
	h := sha1.Sha1Hash(e.hdr.Sha)
	return &h
}

// CommitHash returns the commit hash for CASFS_TYPE_COMMIT entries, or nil for
// non-commit or ARI-backed entries.
func (e *DirEntry) CommitHash() hash.Hash {
	if e.IsARI() || e.hdr.Type != ioctl.CASFS_TYPE_COMMIT {
		return nil
	}
	h := sha1.Sha1Hash(e.hdr.CommitSha)
	return &h
}

// ARI returns the ARI string if the entry is ARI-backed, or empty string
// otherwise (ARI and Hash are mutually exclusive).
func (e *DirEntry) ARI() string {
	if !e.IsARI() {
		return ""
	}
	return e.ari
}

// Header returns a copy of the raw CasfsDirEntryHeader.
func (e *DirEntry) Header() ioctl.CasfsDirEntryHeader {
	return e.hdr
}

// ReadDirOption configures ReadDir and ScanDir behavior.
type ReadDirOption func(*readDirConfig)

type readDirConfig struct {
	bufSize  int
	buf      []byte
	hasBuf   bool
	noFollow bool
}

// WithReadDirBufferSize sets the per-ioctl batch buffer size in bytes
// (must be between 1 and MaxReadDirBufSize). Ignored if WithReadDirBuffer is
// also supplied.
func WithReadDirBufferSize(size int) ReadDirOption {
	return func(c *readDirConfig) {
		c.bufSize = size
	}
}

// WithReadDirBuffer supplies a caller-owned buffer for ioctl batches, avoiding
// per-directory allocations when scanning many directories. The buffer length
// must be between 1 and MaxReadDirBufSize; nil or empty slices fail with
// syscall.EINVAL.
//
// The caller must not reuse or mutate buf concurrently or while an enclosing
// ScanDir iteration using buf is still active: ScanDir yields entries before
// decoding the rest of the current batch from buf. Recursive directory walks
// must finish ReadDir before descending or use a separate buffer per recursion
// depth.
func WithReadDirBuffer(buf []byte) ReadDirOption {
	return func(c *readDirConfig) {
		c.buf = buf
		c.hasBuf = true
	}
}

// WithReadDirNoFollow adds syscall.O_NOFOLLOW when opening the target directory.
func WithReadDirNoFollow() ReadDirOption {
	return func(c *readDirConfig) {
		c.noFollow = true
	}
}

// ReadDir reads the named CASFS directory using CASFS_IOC_READ_DIR_ENTRIES,
// returning all its directory entries sorted by filename (matching os.ReadDir
// semantics, excluding "." and ".."). It fails if the directory is not on a
// CASFS filesystem supporting the ioctl.
func ReadDir(path string, opts ...ReadDirOption) ([]*DirEntry, error) {
	return readDir(path, casfsReadDirIoctl, opts...)
}

func readDir(path string, doIoctl readDirIoctlFunc, opts ...ReadDirOption) ([]*DirEntry, error) {
	var entries []*DirEntry
	for entry, err := range scanDir(path, doIoctl, opts...) {
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b *DirEntry) int {
		return cmp.Compare(a.name, b.name)
	})
	return entries, nil
}

// ReadDirStd adapts ReadDir to the exact os.ReadDir / io/fs.ReadDirFS return
// type for drop-in standard library compatibility.
func ReadDirStd(path string, opts ...ReadDirOption) ([]iofs.DirEntry, error) {
	return readDirStd(path, casfsReadDirIoctl, opts...)
}

func readDirStd(path string, doIoctl readDirIoctlFunc, opts ...ReadDirOption) ([]iofs.DirEntry, error) {
	entries, err := readDir(path, doIoctl, opts...)
	if err != nil {
		return nil, err
	}
	out := make([]iofs.DirEntry, len(entries))
	for i, e := range entries {
		out[i] = e
	}
	return out, nil
}

// ScanDir streams directory entries from the named CASFS directory using
// CASFS_IOC_READ_DIR_ENTRIES without buffering the entire directory in memory.
// Entries "." and ".." are skipped. Iteration stops on the first error or when
// the caller breaks out of the range loop.
//
// When using WithReadDirBuffer, the supplied buffer remains in use until the
// iteration finishes and must not be reused concurrently or by nested scans
// inside the loop body.
func ScanDir(path string, opts ...ReadDirOption) iter.Seq2[*DirEntry, error] {
	return scanDir(path, casfsReadDirIoctl, opts...)
}

func scanDir(path string, doIoctl readDirIoctlFunc, opts ...ReadDirOption) iter.Seq2[*DirEntry, error] {
	cfg := applyReadDirOptions(opts)
	return func(yield func(*DirEntry, error) bool) {
		buf, err := resolveReadDirBuf(path, cfg)
		if err != nil {
			yield(nil, err)
			return
		}

		openFlags := os.O_RDONLY | syscall.O_DIRECTORY
		if cfg.noFollow {
			openFlags |= syscall.O_NOFOLLOW
		}
		f, err := os.OpenFile(path, openFlags, 0)
		if err != nil {
			yield(nil, err)
			return
		}
		defer f.Close()

		scanDirWithIoctl(path, f.Fd(), buf, doIoctl, yield)
		runtime.KeepAlive(f)
	}
}

func applyReadDirOptions(opts []ReadDirOption) readDirConfig {
	cfg := readDirConfig{
		bufSize: DefaultReadDirBufSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func resolveReadDirBuf(path string, cfg readDirConfig) ([]byte, error) {
	if cfg.hasBuf {
		if len(cfg.buf) == 0 || len(cfg.buf) > MaxReadDirBufSize {
			return nil, &os.PathError{Op: "readdir", Path: path, Err: syscall.EINVAL}
		}
		return cfg.buf, nil
	}
	if cfg.bufSize <= 0 || cfg.bufSize > MaxReadDirBufSize {
		return nil, &os.PathError{Op: "readdir", Path: path, Err: syscall.EINVAL}
	}
	return make([]byte, cfg.bufSize), nil
}

type readDirIoctlFunc func(fd uintptr, buf []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno

func casfsReadDirIoctl(fd uintptr, buf []byte, req *ioctl.CasfsReadDirArgs) syscall.Errno {
	var pinner runtime.Pinner
	pinner.Pin(&buf[0])
	defer pinner.Unpin()

	ioc := ioctl.CasfsIocReadDirEntries()
	req.BufPtr = uint64(uintptr(unsafe.Pointer(&buf[0])))
	req.BufSize = uint64(len(buf))
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		fd,
		ioc,
		uintptr(unsafe.Pointer(req)),
	)
	req.BufPtr = 0
	return errno
}

func scanDirWithIoctl(
	path string,
	fd uintptr,
	buf []byte,
	doIoctl readDirIoctlFunc,
	yield func(*DirEntry, error) bool,
) {
	var cookie uint64
	var seenCookies map[uint64]struct{}
	for {
		req := ioctl.CasfsReadDirArgs{
			BufSize: uint64(len(buf)),
			Cookie:  cookie,
		}

		errno := doIoctl(fd, buf, &req)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			yield(nil, &os.PathError{Op: "ioctl", Path: path, Err: errno})
			return
		}

		cont, err := decodeBatch(path, buf, req.BytesWritten, req.EntriesCount, yield)
		if err != nil {
			yield(nil, err)
			return
		}
		if !cont {
			return
		}

		if req.HasMore == 0 {
			return
		}
		if req.BytesWritten == 0 {
			yield(nil, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("ioctl made no progress with has_more set at cookie %d", cookie),
			})
			return
		}
		if req.Cookie == cookie {
			yield(nil, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("ioctl cookie did not advance with has_more set at cookie %d", cookie),
			})
			return
		}
		if seenCookies == nil {
			seenCookies = map[uint64]struct{}{cookie: {}}
		}
		if _, seen := seenCookies[req.Cookie]; seen {
			yield(nil, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("ioctl returned repeated cookie %d with has_more set", req.Cookie),
			})
			return
		}
		seenCookies[req.Cookie] = struct{}{}
		cookie = req.Cookie
	}
}

func decodeBatch(
	path string,
	buf []byte,
	bytesWritten uint64,
	entriesCount uint32,
	yield func(*DirEntry, error) bool,
) (bool, error) {
	if bytesWritten > uint64(len(buf)) {
		return false, &os.PathError{
			Op:   "readdir",
			Path: path,
			Err:  fmt.Errorf("bytes_written %d exceeds buffer size %d", bytesWritten, len(buf)),
		}
	}
	if bytesWritten == 0 && entriesCount != 0 {
		return false, &os.PathError{
			Op:   "readdir",
			Path: path,
			Err:  fmt.Errorf("ioctl returned 0 bytes with entries_count=%d", entriesCount),
		}
	}
	if bytesWritten > 0 && entriesCount == 0 {
		return false, &os.PathError{
			Op:   "readdir",
			Path: path,
			Err:  fmt.Errorf("ioctl returned %d bytes with entries_count=0", bytesWritten),
		}
	}

	const hdrSize = uint64(ioctl.SizeOfCasfsDirEntryHeader)
	var offset uint64
	var decodedCount uint64
	for offset < bytesWritten {
		if bytesWritten-offset < hdrSize {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("truncated entry header at offset %d (bytes_written=%d)", offset, bytesWritten),
			}
		}

		// Copy into an aligned struct to avoid unaligned pointer conversions
		// on variable-length records (required for -race / checkptr).
		var hdr ioctl.CasfsDirEntryHeader
		copy(
			unsafe.Slice((*byte)(unsafe.Pointer(&hdr)), unsafe.Sizeof(hdr)),
			buf[offset:offset+hdrSize],
		)

		// Record layout: header + name (NameLen) + '\0' + ari (AriLen) + '\0'.
		recLen := hdrSize + uint64(hdr.NameLen) + 1 + uint64(hdr.AriLen) + 1
		if recLen > bytesWritten-offset {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("entry record at offset %d overflows buffer (recLen=%d, remaining=%d)", offset, recLen, bytesWritten-offset),
			}
		}

		if hdr.Size > math.MaxInt64 {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("invalid entry size %d at offset %d", hdr.Size, offset),
			}
		}

		if hdr.NameLen == 0 {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("empty entry name at offset %d", offset),
			}
		}

		nameStart := offset + hdrSize
		nameEnd := nameStart + uint64(hdr.NameLen)
		if buf[nameEnd] != 0 {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("entry name at offset %d is not NUL-terminated", offset),
			}
		}
		nameBytes := buf[nameStart:nameEnd]
		if bytes.IndexByte(nameBytes, 0) >= 0 || bytes.IndexByte(nameBytes, '/') >= 0 {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("invalid entry name at offset %d: contains path separator or NUL byte", offset),
			}
		}

		ariStart := nameEnd + 1
		ariEnd := ariStart + uint64(hdr.AriLen)
		if buf[ariEnd] != 0 {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("entry ARI at offset %d is not NUL-terminated", offset),
			}
		}
		var ari string
		if hdr.AriLen > 0 {
			ariBytes := buf[ariStart:ariEnd]
			if bytes.IndexByte(ariBytes, 0) >= 0 {
				return false, &os.PathError{
					Op:   "readdir",
					Path: path,
					Err:  fmt.Errorf("invalid entry ARI at offset %d: contains NUL byte", offset),
				}
			}
			ari = string(ariBytes)
		}

		name := string(nameBytes)
		offset += recLen
		decodedCount++
		if decodedCount > uint64(entriesCount) {
			return false, &os.PathError{
				Op:   "readdir",
				Path: path,
				Err:  fmt.Errorf("ioctl entries_count mismatch: decoded more than %d entries", entriesCount),
			}
		}

		if name == "." || name == ".." {
			continue
		}

		entry := &DirEntry{
			name: name,
			ari:  ari,
			hdr:  hdr,
		}
		if !yield(entry, nil) {
			return false, nil
		}
	}

	if decodedCount != uint64(entriesCount) {
		return false, &os.PathError{
			Op:   "readdir",
			Path: path,
			Err:  fmt.Errorf("ioctl entries_count mismatch: reported %d, decoded %d", entriesCount, decodedCount),
		}
	}

	return true, nil
}
