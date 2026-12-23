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

package dirscan

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/fs/ioctl"
)

func mustHex20(t *testing.T, s string) [ioctl.CasfsHashLen]byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	var out [ioctl.CasfsHashLen]byte
	copy(out[:], b)
	return out
}

func TestPrintEntriesWithARI(t *testing.T) {
	fileSha := "0123456789abcdef0123456789abcdef01234567"
	commitSha := "fedcba9876543210fedcba9876543210fedcba98"
	ariStr := "rbe:a74c3a395edd928f9e9ce31c7ad36987e79a6d10e6746d949183e89ebf0dfc05:34102"

	entries := []*fs.DirEntry{
		fs.NewDirEntry("foo.txt", "", ioctl.CasfsDirEntryHeader{
			Type:      ioctl.CASFS_TYPE_REG,
			Mode:      syscall.S_IFREG | 0644,
			Size:      123,
			Ino:       10,
			Dirtiness: 1525548,
			Flags:     ioctl.CASFS_FLAG_LOADED | ioctl.CASFS_FLAG_DEBUG,
			Sha:       mustHex20(t, fileSha),
		}),
		fs.NewDirEntry("blob.bin", ariStr, ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  34102,
			Ino:   11,
			Flags: ioctl.CASFS_FLAG_HAS_ARI | ioctl.CASFS_FLAG_EXCLUDED,
		}),
		fs.NewDirEntry("submod", "", ioctl.CasfsDirEntryHeader{
			Type:      ioctl.CASFS_TYPE_COMMIT,
			Mode:      syscall.S_IFDIR | 0755,
			Ino:       12,
			CommitSha: mustHex20(t, commitSha),
		}),
	}

	var buf bytes.Buffer
	printEntries(&buf, entries, true)
	out := buf.String()

	require.Contains(t, out, "HASH / ARI")
	require.Contains(t, out, fileSha)
	require.Contains(t, out, "ari:"+ariStr)
	require.Contains(t, out, commitSha)
	// ARI entry must not print a bogus zero hash.
	require.NotContains(t, out, strings.Repeat("0", 40))

	// Verify FLAGS and NAME columns stay aligned across hash, ARI, and commit rows.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 5)
	flagsCol := strings.Index(lines[0], "FLAGS")
	nameCol := strings.Index(lines[0], "NAME")
	require.Greater(t, flagsCol, 0)
	require.Greater(t, nameCol, flagsCol)

	require.Equal(t, flagsCol, strings.Index(lines[2], "LD"))
	require.Equal(t, flagsCol, strings.Index(lines[3], "E "))
	require.Equal(t, nameCol, strings.Index(lines[2], "foo.txt"))
	require.Equal(t, nameCol, strings.Index(lines[3], "blob.bin"))
	require.Equal(t, nameCol, strings.Index(lines[4], "submod"))
}

func TestPrintEntriesNonVerbose(t *testing.T) {
	fileSha := "0123456789abcdef0123456789abcdef01234567"
	ariStr := "rbe:a74c3a395edd928f9e9ce31c7ad36987e79a6d10e6746d949183e89ebf0dfc05:34102"

	entries := []*fs.DirEntry{
		fs.NewDirEntry("foo.txt", "", ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  123,
			Ino:   10,
			Flags: ioctl.CASFS_FLAG_LOADED,
			Sha:   mustHex20(t, fileSha),
		}),
		fs.NewDirEntry("blob.bin", ariStr, ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  34102,
			Ino:   11,
			Flags: ioctl.CASFS_FLAG_HAS_ARI,
		}),
	}

	var buf bytes.Buffer
	printEntries(&buf, entries, false)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)

	// Non-verbose prints only aligned HASH/ARI and NAME without headers or inode metadata.
	require.NotContains(t, buf.String(), "TYPE")
	require.NotContains(t, buf.String(), "100644")
	nameCol := strings.Index(lines[0], "foo.txt")
	require.Equal(t, len("ari:"+ariStr)+1, nameCol)
	require.Equal(t, nameCol, strings.Index(lines[1], "blob.bin"))
	require.True(t, strings.HasPrefix(lines[0], fileSha))
	require.True(t, strings.HasPrefix(lines[1], "ari:"+ariStr))
}

func TestPrintEntriesHashOnlyStaysCompact(t *testing.T) {
	fileSha := "0123456789abcdef0123456789abcdef01234567"
	entries := []*fs.DirEntry{
		fs.NewDirEntry("foo.txt", "", ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  123,
			Ino:   10,
			Flags: ioctl.CASFS_FLAG_LOADED,
			Sha:   mustHex20(t, fileSha),
		}),
	}

	var buf bytes.Buffer
	printEntries(&buf, entries, true)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 3)

	// With no ARI entries, HASH / ARI stays at 40 chars (1 space before NAME).
	hashCol := strings.Index(lines[0], "HASH / ARI")
	nameCol := strings.Index(lines[0], "NAME")
	require.Equal(t, 41, nameCol-hashCol)
	require.Equal(t, nameCol, strings.Index(lines[2], "foo.txt"))
}

func TestSanitizeOutput(t *testing.T) {
	require.Equal(t, "normal-file_1.txt", sanitizeOutput("normal-file_1.txt"))
	require.Equal(t, "café.txt", sanitizeOutput("café.txt"))
	require.Equal(t, `bad\x1b[31mred\x1b[0m\x0d\x0afake`, sanitizeOutput("bad\x1b[31mred\x1b[0m\r\nfake"))
	require.Equal(t, `osc\x1b]52;c;abc\x07`, sanitizeOutput("osc\x1b]52;c;abc\x07"))
	require.Equal(t, `del\x7fc1\u009braw\x9bsep\u2028`, sanitizeOutput("del\x7fc1\u009braw\x9bsep\u2028"))
	// Valid U+0080..U+00FF non-printable runes never collide with raw invalid UTF-8 bytes.
	require.NotEqual(t, sanitizeOutput("\u009b"), sanitizeOutput("\x9b"))
	require.NotEqual(t, sanitizeOutput("\u00a0"), sanitizeOutput("\xa0"))
	// BiDi overrides/isolates, invisible Cf runes, non-ASCII spaces, and Unicode tags.
	require.Equal(t, `bidi\u202e\u2066zw\u200b\ufeffnbsp\u00a0tag\U000e0001`,
		sanitizeOutput("bidi\u202e\u2066zw\u200b\ufeffnbsp\u00a0tag\U000e0001"))
	// Literal backslashes are escaped so literal "\x0a" never collides with a newline.
	require.Equal(t, `foo\\x0abar`, sanitizeOutput(`foo\x0abar`))
	require.NotEqual(t, sanitizeOutput(`foo\x0abar`), sanitizeOutput("foo\nbar"))
}

func TestRunDirsErrorSanitizationAndMultiDirHeaders(t *testing.T) {
	fileSha := "0123456789abcdef0123456789abcdef01234567"
	entry := fs.NewDirEntry("ok.txt", "", ioctl.CasfsDirEntryHeader{
		Type:  ioctl.CASFS_TYPE_REG,
		Mode:  syscall.S_IFREG | 0644,
		Size:  5,
		Ino:   1,
		Flags: ioctl.CASFS_FLAG_LOADED,
		Sha:   mustHex20(t, fileSha),
	})

	badPath := "evil\x1b]52;c;xx\x07\r\n\u202edir"
	mockReadDir := func(dir string, _ ...fs.ReadDirOption) ([]*fs.DirEntry, error) {
		switch dir {
		case badPath:
			return nil, &os.PathError{Op: "open", Path: dir, Err: syscall.ENOTDIR}
		case "missing":
			return nil, &os.PathError{Op: "open", Path: dir, Err: os.ErrNotExist}
		default:
			return []*fs.DirEntry{entry}, nil
		}
	}

	c := &cmd{bufSize: fs.DefaultReadDirBufSize}
	var out bytes.Buffer
	var errLogs []string
	failed := c.runDirs(&out, func(msg string) { errLogs = append(errLogs, msg) }, mockReadDir,
		[]string{badPath, "good1", "missing", "good2"})

	require.True(t, failed)
	require.Len(t, errLogs, 2)
	require.NotContains(t, errLogs[0], "\x1b")
	require.NotContains(t, errLogs[0], "\r")
	require.NotContains(t, errLogs[0], "\n")
	require.NotContains(t, errLogs[0], "\u202e")
	require.Contains(t, errLogs[0], `evil\x1b]52;c;xx\x07\x0d\x0a\u202edir`)

	// Stdout must not include headers for failed dirs or a leading blank line before good1.
	expectedStdout := "good1:\n" + fileSha + " ok.txt\n\ngood2:\n" + fileSha + " ok.txt\n"
	require.Equal(t, expectedStdout, out.String())

	// Single directory omits header.
	out.Reset()
	errLogs = nil
	failed = c.runDirs(&out, func(msg string) { errLogs = append(errLogs, msg) }, mockReadDir, []string{"good1"})
	require.False(t, failed)
	require.Empty(t, errLogs)
	require.Equal(t, fileSha+" ok.txt\n", out.String())
}

func TestRunDirsInvalidBufSizeFailsFast(t *testing.T) {
	for _, badSize := range []int{-1, 0, fs.MaxReadDirBufSize + 1} {
		calls := 0
		mockReadDir := func(string, ...fs.ReadDirOption) ([]*fs.DirEntry, error) {
			calls++
			return nil, nil
		}

		c := &cmd{bufSize: badSize}
		var out bytes.Buffer
		var errLogs []string
		failed := c.runDirs(&out, func(msg string) { errLogs = append(errLogs, msg) }, mockReadDir, []string{"dir1", "dir2"})

		require.True(t, failed, "expected failure for bufSize=%d", badSize)
		require.Zero(t, calls, "readDir should not be called for bufSize=%d", badSize)
		require.Empty(t, out.String())
		require.Len(t, errLogs, 1)
		require.Contains(t, errLogs[0], "invalid --buf-size")
	}
}

func TestPrintEntriesSanitizesControlChars(t *testing.T) {
	entries := []*fs.DirEntry{
		fs.NewDirEntry("evil\x1b[2J\nforged_row", "rbe:abc\x1b]52;c;xx\x07\rspoof", ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  10,
			Ino:   1,
			Flags: ioctl.CASFS_FLAG_HAS_ARI,
		}),
	}

	for _, verbose := range []bool{false, true} {
		var buf bytes.Buffer
		printEntries(&buf, entries, verbose)
		out := buf.String()
		require.NotContains(t, out, "\x1b")
		require.NotContains(t, out, "\r")
		require.NotContains(t, out, "\x07")
		require.Contains(t, out, `evil\x1b[2J\x0aforged_row`)
		require.Contains(t, out, `ari:rbe:abc\x1b]52;c;xx\x07\x0dspoof`)

		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		if verbose {
			require.Len(t, lines, 3)
		} else {
			require.Len(t, lines, 1)
		}
	}
}

func TestPrintEntriesCapsBackendWidth(t *testing.T) {
	fileSha := "0123456789abcdef0123456789abcdef01234567"
	longARI := "rbe:" + strings.Repeat("a", 500)
	entries := []*fs.DirEntry{
		fs.NewDirEntry("normal.txt", "", ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  12,
			Ino:   1,
			Flags: ioctl.CASFS_FLAG_LOADED,
			Sha:   mustHex20(t, fileSha),
		}),
		fs.NewDirEntry("long.bin", longARI, ioctl.CasfsDirEntryHeader{
			Type:  ioctl.CASFS_TYPE_REG,
			Mode:  syscall.S_IFREG | 0644,
			Size:  34,
			Ino:   2,
			Flags: ioctl.CASFS_FLAG_HAS_ARI,
		}),
	}

	var nonVerbose bytes.Buffer
	printEntries(&nonVerbose, entries, false)
	nvLines := strings.Split(strings.TrimRight(nonVerbose.String(), "\n"), "\n")
	require.Len(t, nvLines, 2)
	// Normal row is padded only up to maxBackendWidth, not len("ari:"+longARI).
	require.Equal(t, maxBackendWidth+1, strings.Index(nvLines[0], "normal.txt"))
	// Long ARI is still printed in full without truncation.
	require.Contains(t, nvLines[1], "ari:"+longARI+" long.bin")

	var verbose bytes.Buffer
	printEntries(&verbose, entries, true)
	vLines := strings.Split(strings.TrimRight(verbose.String(), "\n"), "\n")
	require.Len(t, vLines, 4)
	hashCol := strings.Index(vLines[0], "HASH / ARI")
	nameCol := strings.Index(vLines[0], "NAME")
	require.Equal(t, maxBackendWidth+1, nameCol-hashCol)
	require.Equal(t, nameCol, strings.Index(vLines[2], "normal.txt"))
	require.Contains(t, vLines[3], "ari:"+longARI+" long.bin")
	require.Less(t, len(vLines[1]), len(longARI))
}
