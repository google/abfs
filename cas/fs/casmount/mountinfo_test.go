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

package casmount

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMountinfo(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		target      string
		wantCache   string
		wantScratch string
		wantErr     bool
	}{
		{
			name: "basic",
			input: `36 25 0:32 / /mnt/casfs rw,relatime shared:18 - casfs none ` +
				`rw,instance=0,cache=/abfs/default/cache,scratch=inst_3k7f9x2,socket=/abfs/default/cache/socket`,
			target:      "/mnt/casfs",
			wantCache:   "/abfs/default/cache",
			wantScratch: "inst_3k7f9x2",
		},
		{
			// Optional fields are absent here; splitting at a fixed index breaks.
			name: "no optional fields",
			input: `36 25 0:32 / /mnt/casfs rw,relatime - casfs none ` +
				`rw,cache=/c,scratch=inst_a`,
			target:      "/mnt/casfs",
			wantCache:   "/c",
			wantScratch: "inst_a",
		},
		{
			name: "multiple optional fields",
			input: `36 25 0:32 / /mnt/casfs rw,relatime shared:18 master:7 propagate_from:2 - casfs none ` +
				`rw,cache=/c,scratch=inst_a`,
			target:      "/mnt/casfs",
			wantCache:   "/c",
			wantScratch: "inst_a",
		},
		{
			// The escaping cas_show_options() now emits for cache= and scratch=.
			name: "escaped space and comma in cache path",
			input: `36 25 0:32 / /mnt/casfs rw,relatime - casfs none ` +
				`rw,cache=/tmp/my\040cache\054x,scratch=inst_a`,
			target:      "/mnt/casfs",
			wantCache:   "/tmp/my cache,x",
			wantScratch: "inst_a",
		},
		{
			name: "escaped mount point",
			input: `36 25 0:32 / /mnt/my\040mount rw,relatime - casfs none ` +
				`rw,cache=/c,scratch=inst_a`,
			target:      "/mnt/my mount",
			wantCache:   "/c",
			wantScratch: "inst_a",
		},
		{
			name: "picks correct mount among several",
			input: `30 25 0:29 / /other rw - ext4 /dev/sda1 rw` + "\n" +
				`36 25 0:32 / /mnt/a rw - casfs none rw,cache=/ca,scratch=inst_a` + "\n" +
				`37 25 0:33 / /mnt/b rw - casfs none rw,cache=/cb,scratch=inst_b`,
			target:      "/mnt/b",
			wantCache:   "/cb",
			wantScratch: "inst_b",
		},
		{
			// A shadowed mount point lists the visible mount last.
			name: "shadowed mount takes last entry",
			input: `36 25 0:32 / /mnt/casfs rw - casfs none rw,cache=/old,scratch=inst_old` + "\n" +
				`37 25 0:33 / /mnt/casfs rw - casfs none rw,cache=/new,scratch=inst_new`,
			target:      "/mnt/casfs",
			wantCache:   "/new",
			wantScratch: "inst_new",
		},
		{
			name:    "wrong filesystem type",
			input:   `36 25 0:32 / /mnt/casfs rw - ext4 /dev/sda1 rw,cache=/c,scratch=inst_a`,
			target:  "/mnt/casfs",
			wantErr: true,
		},
		{
			name:    "target not present",
			input:   `36 25 0:32 / /mnt/casfs rw - casfs none rw,cache=/c,scratch=inst_a`,
			target:  "/mnt/other",
			wantErr: true,
		},
		{
			// An old kernel that does not emit scratch= must not silently
			// yield an empty instance name.
			name:    "missing scratch option",
			input:   `36 25 0:32 / /mnt/casfs rw - casfs none rw,cache=/c`,
			target:  "/mnt/casfs",
			wantErr: true,
		},
		{
			name:    "empty input",
			input:   "",
			target:  "/mnt/casfs",
			wantErr: true,
		},
		{
			name:    "malformed line without separator",
			input:   `36 25 0:32 / /mnt/casfs rw,relatime casfs none rw,cache=/c`,
			target:  "/mnt/casfs",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, scratch, err := parseMountinfo(strings.NewReader(tt.input), tt.target)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got cache=%q scratch=%q", cache, scratch)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cache != tt.wantCache {
				t.Errorf("cache = %q, want %q", cache, tt.wantCache)
			}
			if scratch != tt.wantScratch {
				t.Errorf("scratch = %q, want %q", scratch, tt.wantScratch)
			}
		})
	}
}

func TestUnescape(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"/plain/path", "/plain/path"},
		{`/with\040space`, "/with space"},
		{`/with\054comma`, "/with,comma"},
		{`/with\011tab`, "/with\ttab"},
		{`/with\012newline`, "/with\nnewline"},
		{`/with\134backslash`, `/with\backslash`},
		{`/a\040b\054c`, "/a b,c"},
	} {
		if got := unescape(tt.in); got != tt.want {
			t.Errorf("unescape(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseActiveScratches(t *testing.T) {
	cacheDir := "/home/user/.abfs/default/cache"
	mountinfo := strings.Join([]string{
		"100 29 0:55 / /mnt/ws1 rw,relatime shared:50 - casfs none rw,instance=0,cache=/home/user/.abfs/default/cache,scratch=abfs_mnt_a,local",
		"101 29 0:56 / /mnt/ws2 rw,relatime - casfs none rw,instance=1,cache=/home/user/.abfs/default/cache/,scratch=abfs_mnt_c",
		"102 29 0:57 / /mnt/other rw,relatime - casfs none rw,instance=2,cache=/home/user/.abfs/other/cache,scratch=abfs_mnt_b",
		"103 29 8:1 / / ext4 rw,relatime - ext4 /dev/sda1 rw",
	}, "\n")

	active, err := parseActiveScratches(strings.NewReader(mountinfo), cacheDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(active) != 2 || !active["abfs_mnt_a"] || !active["abfs_mnt_c"] {
		t.Errorf("active = %v, want {abfs_mnt_a, abfs_mnt_c}", active)
	}

	t.Run("symlinks", func(t *testing.T) {
		tmp := t.TempDir()
		realCache := filepath.Join(tmp, "real_cache")
		linkCache := filepath.Join(tmp, "link_cache")
		if err := os.Mkdir(realCache, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realCache, linkCache); err != nil {
			t.Fatal(err)
		}

		symlinkInput := strings.Join([]string{
			fmt.Sprintf("100 29 0:55 / /mnt/ws1 rw - casfs none rw,cache=%s,scratch=abfs_mnt_a", realCache),
			fmt.Sprintf("101 29 0:56 / /mnt/ws2 rw - casfs none rw,cache=%s,scratch=abfs_mnt_b", linkCache),
		}, "\n")

		// Querying via symlink or real path should match both mounts.
		for _, queryDir := range []string{realCache, linkCache} {
			got, err := parseActiveScratches(strings.NewReader(symlinkInput), queryDir)
			if err != nil {
				t.Fatalf("parseActiveScratches(%q): %v", queryDir, err)
			}
			if len(got) != 2 || !got["abfs_mnt_a"] || !got["abfs_mnt_b"] {
				t.Errorf("parseActiveScratches(%q) = %v, want {abfs_mnt_a, abfs_mnt_b}", queryDir, got)
			}
		}
	})
}
