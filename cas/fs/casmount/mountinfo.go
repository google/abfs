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
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Lookup returns the cache= and scratch= options of the casfs mount at
// mntPoint. It must be called before umount(2): the options disappear with the
// superblock.
func Lookup(mntPoint string) (cache, scratch string, err error) {
	target, err := filepath.EvalSymlinks(mntPoint)
	if err != nil {
		target = mntPoint
	}

	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	return parseMountinfo(f, target)
}

// ActiveScratches reads /proc/self/mountinfo and returns the set of scratch=
// instance names currently mounted for cacheDir.
func ActiveScratches(cacheDir string) (map[string]bool, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return parseActiveScratches(f, cacheDir)
}

func parseCasfsRecord(line string) (mntPoint, cache, scratch string, ok bool) {
	// Per proc(5), optional fields (shared:, master:, propagate_from:) vary in
	// count and are terminated by the standard " - " separator sentinel, so
	// split on that sentinel rather than at fixed field indices.
	left, right, ok := strings.Cut(line, " - ")
	if !ok {
		return "", "", "", false
	}
	lf := strings.Fields(left)
	if len(lf) < 5 {
		return "", "", "", false
	}
	rf := strings.Fields(right)
	if len(rf) < 3 || rf[0] != "casfs" {
		return "", "", "", false
	}
	mntPoint = unescape(lf[4])
	for _, opt := range strings.Split(rf[2], ",") {
		k, v, ok := strings.Cut(opt, "=")
		if !ok {
			continue
		}
		switch k {
		case "cache":
			cache = unescape(v)
		case "scratch":
			scratch = unescape(v)
		}
	}
	return mntPoint, cache, scratch, true
}

// parseMountinfo scans mountinfo-formatted records for the casfs mount at
// target and returns its cache= and scratch= super options.
//
// Split out from Lookup so the parsing can be tested without a live mount.
func parseMountinfo(r io.Reader, target string) (cache, scratch string, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for sc.Scan() {
		mntPoint, c, s, ok := parseCasfsRecord(sc.Text())
		if !ok || mntPoint != target {
			continue
		}
		// Last match wins: a shadowed mount point lists the visible mount last.
		cache, scratch = c, s
	}
	if err := sc.Err(); err != nil {
		return "", "", err
	}
	if cache == "" || scratch == "" {
		return "", "", fmt.Errorf("no casfs mount with cache=/scratch= at %s", target)
	}
	return cache, scratch, nil
}

// parseActiveScratches scans mountinfo-formatted records for casfs mounts
// backed by cacheDir and returns the set of active scratch= instance names.
func parseActiveScratches(r io.Reader, cacheDir string) (map[string]bool, error) {
	cleanCache := filepath.Clean(cacheDir)
	resolvedCache := cleanCache
	if p, err := filepath.EvalSymlinks(cleanCache); err == nil {
		resolvedCache = p
	}

	active := make(map[string]bool)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for sc.Scan() {
		_, mntCache, mntScratch, ok := parseCasfsRecord(sc.Text())
		if !ok || mntCache == "" || mntScratch == "" {
			continue
		}
		cleanMntCache := filepath.Clean(mntCache)
		if cleanMntCache != cleanCache && cleanMntCache != resolvedCache {
			if p, err := filepath.EvalSymlinks(cleanMntCache); err != nil || p != resolvedCache {
				continue
			}
		}
		active[mntScratch] = true
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return active, nil
}

// unescape reverses the kernel's octal escaping in mountinfo fields.
var unescaper = strings.NewReplacer(
	`\040`, " ", `\011`, "\t", `\012`, "\n", `\054`, ",", `\134`, `\`)

func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	return unescaper.Replace(s)
}
