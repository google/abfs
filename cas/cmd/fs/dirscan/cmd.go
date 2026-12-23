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
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/pflag"
	"go.coder.com/cli"

	"github.com/google/abfs/cas/cmd/args"
	"github.com/google/abfs/cas/cmd/fs/root"
	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/fs/ioctl"
)

type cmd struct {
	rootCmd *root.RootCommand
	bufSize int
	verbose bool
}

func NewCmd(rootCmd *root.RootCommand) *cmd {
	return &cmd{
		rootCmd: rootCmd,
		bufSize: fs.DefaultReadDirBufSize,
	}
}

func (c *cmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.IntVarP(&c.bufSize, "buf-size", "b", fs.DefaultReadDirBufSize,
		fmt.Sprintf("User-space buffer size for the ioctl batch in bytes (1..%d)", fs.MaxReadDirBufSize))
	fl.BoolVarP(&c.verbose, "verbose", "v", false, "Print full table with type, mode, size, inode, dirtiness, and flags (L=loaded, E=excluded, D=debug)")
}

func (c *cmd) Spec() cli.CommandSpec {
	return cli.CommandSpec{
		Name:  "dirscan",
		Usage: "[-v] [-b BUF_SIZE] [DIR]...",
		Desc: `Scan and print CASFS directory entries via CASFS_IOC_READ_DIR_ENTRIES (the current directory by default).

By default, prints each entry's hash or ARI and name. Use -v/--verbose to print
full inode state, mode, size, dirtiness, and flags (L=loaded, E=excluded, D=debug).
`,
	}
}

func (c *cmd) runDirs(
	out io.Writer,
	logErr func(string),
	readDir func(string, ...fs.ReadDirOption) ([]*fs.DirEntry, error),
	dirs []string,
) bool {
	if c.bufSize <= 0 || c.bufSize > fs.MaxReadDirBufSize {
		logErr(fmt.Sprintf("invalid --buf-size %d: must be between 1 and %d", c.bufSize, fs.MaxReadDirBufSize))
		return true
	}

	failed := false
	printed := false
	for _, dir := range dirs {
		entries, err := readDir(dir, fs.WithReadDirBufferSize(c.bufSize))
		if err != nil {
			logErr(sanitizeOutput(err.Error()))
			failed = true
			continue
		}
		if len(dirs) > 1 {
			if printed {
				fmt.Fprintln(out)
			}
			fmt.Fprintf(out, "%s:\n", sanitizeOutput(dir))
		}
		printEntries(out, entries, c.verbose)
		printed = true
	}
	return failed
}

func (c *cmd) Run(fl *pflag.FlagSet) {
	dirs := args.ArgsWithCWDDefault(fl)
	if c.runDirs(os.Stdout, func(msg string) { log.Println(msg) }, c.rootCmd.FS().ReadDir, dirs) {
		os.Exit(1)
	}
}

func formatFlags(e *fs.DirEntry) string {
	var b strings.Builder
	if e.Loaded() {
		b.WriteByte('L')
	}
	if e.Excluded() {
		b.WriteByte('E')
	}
	if e.Debug() {
		b.WriteByte('D')
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

func formatBackend(e *fs.DirEntry) string {
	if e.IsARI() {
		return "ari:" + e.ARI()
	}
	if ch := e.CommitHash(); ch != nil && !ch.IsZero() {
		return ch.String()
	}
	if h := e.Hash(); h != nil {
		return h.String()
	}
	return "-"
}

const (
	minBackendWidth = 40
	maxBackendWidth = 128
)

// sanitizeOutput escapes non-printable runes (per strconv.IsPrint, rejecting
// C0/C1 controls, BiDi/invisible format characters, line/paragraph separators,
// and non-ASCII spaces), invalid UTF-8 bytes, and backslashes so untrusted
// entry names, ARIs, paths, and error messages cannot inject terminal escape
// sequences, spoof output via BiDi overrides or newlines, or collide with
// escaped representations.
func sanitizeOutput(s string) string {
	needsEscape := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || r == '\\' || !strconv.IsPrint(r) {
			needsEscape = true
			break
		}
		i += size
	}
	if !needsEscape {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "\\x%02x", s[i])
		case r == '\\':
			b.WriteString(`\\`)
		case !strconv.IsPrint(r):
			switch {
			case r < utf8.RuneSelf:
				fmt.Fprintf(&b, "\\x%02x", r)
			case r <= 0xffff:
				fmt.Fprintf(&b, "\\u%04x", r)
			default:
				fmt.Fprintf(&b, "\\U%08x", r)
			}
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func printEntries(w io.Writer, entries []*fs.DirEntry, verbose bool) {
	backendWidth := minBackendWidth
	backends := make([]string, len(entries))
	for i, e := range entries {
		backends[i] = sanitizeOutput(formatBackend(e))
		if width := utf8.RuneCountInString(backends[i]); width > backendWidth {
			backendWidth = min(width, maxBackendWidth)
		}
	}

	if !verbose {
		for i, e := range entries {
			fmt.Fprintf(w, "%-*s %s\n", backendWidth, backends[i], sanitizeOutput(e.Name()))
		}
		return
	}

	fmt.Fprintf(w, "%-8s %-7s %-10s %-10s %-10s %-6s %-*s %s\n",
		"TYPE", "MODE", "SIZE", "INODE", "DIRTY", "FLAGS", backendWidth, "HASH / ARI", "NAME")
	fmt.Fprintln(w, strings.Repeat("-", 8+1+7+1+10+1+10+1+10+1+6+1+backendWidth+1+20))

	for i, e := range entries {
		fmt.Fprintf(w, "%-8s %06o  %-10d %-10d %-10d %-6s %-*s %s\n",
			ioctl.TypeString(e.EntryType()),
			e.RawMode(),
			e.Size(),
			e.Ino(),
			e.Dirtiness(),
			formatFlags(e),
			backendWidth,
			backends[i],
			sanitizeOutput(e.Name()),
		)
	}
}
