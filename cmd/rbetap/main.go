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

// The rbetap command executes a subprocess under CASFS file-access tapping.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	iofs "io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/abfs/cas/fs"

	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/version"
)

// RBETapResult is the JSON output emitted by rbetap in RBE digest mode.
type RBETapResult struct {
	Reads   []filesystem.RBEPathStat `json:"reads"`
	Writes  []filesystem.RBEPathStat `json:"writes"`
	Deletes map[string]struct{}      `json:"deletes"`
	fs.TapInfo
}

// sisoTapResult is the JSON form of siso/execute/proto/tap.proto's TapResult.
type sisoTapResult struct {
	Reads    []string       `json:"reads,omitempty"`
	Writes   []string       `json:"writes,omitempty"`
	Deletes  []string       `json:"deletes,omitempty"`
	Error    string         `json:"error,omitempty"`
	Readdirs []*sisoReaddir `json:"readdirs,omitempty"`
}

type sisoReaddir struct {
	Dir     string       `json:"dir"`
	Entries []sisoDirent `json:"entries,omitempty"`
	Ignored []string     `json:"ignored,omitempty"`
}

type sisoDirent struct {
	Name string `json:"name"`
	// Type is empty for a regular file (FILE = 0 in siso's tap.proto).
	Type string `json:"type,omitempty"`
}

type postOpKind int

const (
	// postExisted indicates the entry definitely existed when the directory
	// was first listed (e.g. first post-listing event was read/stat/unlink/rename-src).
	postExisted postOpKind = iota
	// postCreated indicates the entry definitely did not exist when the
	// directory was first listed (mkdir/symlink/link fail with EEXIST).
	postCreated
	// postAmbigOpenWrite indicates the first post-listing event on the entry
	// was TapFSOpenWrite, which may either create a new regular file or open
	// an existing regular file for writing/truncation.
	postAmbigOpenWrite
	// postAmbigRenameDst indicates the first post-listing event on the entry
	// was TapFSRename into that name, which may either create a new entry or
	// replace an existing entry.
	postAmbigRenameDst
)

// postEntryOp records the first operation observed on a non-ignored child
// entry after its parent directory was first listed.
type postEntryOp struct {
	kind       postOpKind
	typ        string
	movedIsDir bool
}

// preChangeState tracks whether an entry mutated before a directory's first
// TapFSReadDir was present in CASFS's directory RB-tree at listing time.
type preChangeState struct {
	present bool
	isDir   bool
}

// dirListingState tracks a directory from its first TapFSReadDir through the
// remainder of the tap stream so its initial listing can be reconstructed from
// post-execution disk state and verified against CASFS's snapshot list hash.
type dirListingState struct {
	dir          string
	curPath      string
	deleted      bool
	snapshotHash string
	ignored      map[string]preChangeState
	firstPostOp  map[string]postEntryOp
}

// rbListItem represents an entry in a CASFS directory RB-tree for computing
// cas_dir_snapshot_list digests.
type rbListItem struct {
	name  string
	isDir bool
}

// ambigCandidate represents a child entry whose first post-listing event could
// either have created a new entry or overwritten an unseen existing entry.
type ambigCandidate struct {
	name string
	op   postEntryOp
}

// maxAmbiguousPostWrites caps mixed post-listing subset enumeration (2^12 = 4096
// masks) when neither the "none existed" nor "all existed" fast path matches.
const maxAmbiguousPostWrites = 12

// maxMixedVerifyWork caps total item comparisons ((len(base)+len(ambig)) << len(ambig))
// during mixed post-listing subset enumeration so large directories stay fast.
const maxMixedVerifyWork = 1 << 22

func cleanMountPath(p string) string {
	return path.Clean("/" + p)
}

func splitMountParent(p string) (dir, name string, ok bool) {
	if p == "/" {
		return "", "", false
	}
	return path.Dir(p), path.Base(p), true
}

func direntType(mode iofs.FileMode) string {
	switch mode.Type() {
	case 0:
		return ""
	case iofs.ModeDir:
		return "DIR"
	case iofs.ModeSymlink:
		return "SYMLINK"
	default:
		return "OTHER"
	}
}

// compareRBKey orders directory entries by CASFS's RB-tree key ("name/" for
// directories, "name" otherwise) without allocating temporary strings.
func compareRBKey(a, b rbListItem) int {
	minLen := min(len(a.name), len(b.name))
	if c := cmp.Compare(a.name[:minLen], b.name[:minLen]); c != 0 {
		return c
	}
	if len(a.name) == len(b.name) {
		if a.isDir == b.isDir {
			return 0
		}
		if a.isDir {
			return 1
		}
		return -1
	}
	if len(a.name) < len(b.name) {
		if !a.isDir {
			return -1
		}
		if c := cmp.Compare(byte('/'), b.name[len(a.name)]); c != 0 {
			return c
		}
		if len(b.name) == len(a.name)+1 && !b.isDir {
			return 0
		}
		return -1
	}
	if !b.isDir {
		return 1
	}
	if c := cmp.Compare(a.name[len(b.name)], byte('/')); c != 0 {
		return c
	}
	if len(a.name) == len(b.name)+1 && !a.isDir {
		return 0
	}
	return 1
}

func sortRBItems(items []rbListItem) []rbListItem {
	sorted := slices.Clone(items)
	slices.SortFunc(sorted, compareRBKey)
	return sorted
}

func dropCtrlDir(sorted []rbListItem) ([]rbListItem, bool) {
	out := make([]rbListItem, 0, len(sorted))
	dropped := false
	for _, it := range sorted {
		if it.isDir && it.name == bindcas.ControlDirName {
			dropped = true
			continue
		}
		out = append(out, it)
	}
	if !dropped {
		return nil, false
	}
	return out, true
}

// hashMergedRBItems computes the 20-byte SHA-1 digest of two disjoint
// compareRBKey-sorted slices, hashing each entry as "name\x00" without sorting
// or string allocations.
func hashMergedRBItems(h hash.Hash, sortedBase, sortedExtra []rbListItem, sumBuf []byte) [sha1.Size]byte {
	h.Reset()
	var zero [1]byte
	i, j := 0, 0
	for i < len(sortedBase) && j < len(sortedExtra) {
		var pick rbListItem
		if compareRBKey(sortedBase[i], sortedExtra[j]) <= 0 {
			pick = sortedBase[i]
			i++
		} else {
			pick = sortedExtra[j]
			j++
		}
		_, _ = io.WriteString(h, pick.name)
		_, _ = h.Write(zero[:])
	}
	for ; i < len(sortedBase); i++ {
		_, _ = io.WriteString(h, sortedBase[i].name)
		_, _ = h.Write(zero[:])
	}
	for ; j < len(sortedExtra); j++ {
		_, _ = io.WriteString(h, sortedExtra[j].name)
		_, _ = h.Write(zero[:])
	}
	var out [sha1.Size]byte
	copy(out[:], h.Sum(sumBuf[:0]))
	return out
}

// casDirListHash computes the hex SHA-1 digest produced by cas_dir_snapshot_list
// in casfs/dir.c: entries are ordered by RB-tree key ("name/" for directories,
// "name" otherwise) and hashed as "name\x00".
func casDirListHash(items []rbListItem) string {
	sorted := sortRBItems(items)
	var sumBuf [sha1.Size]byte
	sum := hashMergedRBItems(sha1.New(), sorted, nil, sumBuf[:])
	return hex.EncodeToString(sum[:])
}

// sisoTapBuilder accumulates chronological CASFS tap events and reconstructs
// Siso's TapResult against post-execution filesystem state.
type sisoTapBuilder struct {
	mountRoot      string
	outRoot        string
	readsSet       map[string]struct{}
	deletesSet     map[string]struct{}
	filterMap      map[string]struct{}
	tracker        *fs.TapTrack
	renamedDirs    map[string]struct{}
	createdDirs    map[string]struct{}
	changed        map[string]map[string]preChangeState
	listings       map[string]*dirListingState
	activeListings []*dirListingState
	errMsg         string
}

func newSisoTapBuilder(mountRoot, outRoot string) *sisoTapBuilder {
	return &sisoTapBuilder{
		mountRoot:   mountRoot,
		outRoot:     outRoot,
		readsSet:    make(map[string]struct{}),
		deletesSet:  make(map[string]struct{}),
		filterMap:   make(map[string]struct{}),
		tracker:     fs.NewTapTrack(),
		renamedDirs: make(map[string]struct{}),
		createdDirs: make(map[string]struct{}),
		changed:     make(map[string]map[string]preChangeState),
		listings:    make(map[string]*dirListingState),
	}
}

func (b *sisoTapBuilder) setErr(format string, args ...any) {
	if b.errMsg == "" {
		b.errMsg = fmt.Sprintf(format, args...)
	}
}

func (b *sisoTapBuilder) updateRead(p string) {
	if _, filtered := b.filterMap[p]; filtered {
		return
	}
	b.readsSet[p] = struct{}{}
}

func (b *sisoTapBuilder) updateWrite(p string, mode iofs.FileMode) {
	if p == "/" {
		b.setErr("invalid tap write event for mount root")
		return
	}
	b.filterMap[p] = struct{}{}
	b.tracker.Add(p, mode)
}

func (b *sisoTapBuilder) recordPostOp(p string, op postEntryOp) {
	parent, name, ok := splitMountParent(p)
	if !ok {
		return
	}
	for _, l := range b.activeListings {
		if l.deleted || l.curPath != parent {
			continue
		}
		if _, ign := l.ignored[name]; ign {
			continue
		}
		if _, seen := l.firstPostOp[name]; !seen {
			l.firstPostOp[name] = op
		}
	}
}

func (b *sisoTapBuilder) markPreChange(p string, st preChangeState) {
	parent, name, ok := splitMountParent(p)
	if !ok {
		return
	}
	if b.changed[parent] == nil {
		b.changed[parent] = make(map[string]preChangeState)
	}
	b.changed[parent][name] = st
}

func (b *sisoTapBuilder) isUnderCreatedDir(p string) bool {
	for cur := p; ; cur = path.Dir(cur) {
		if _, ok := b.createdDirs[cur]; ok {
			return true
		}
		if cur == "/" {
			return false
		}
	}
}

func (b *sisoTapBuilder) recordEntry(raw *fs.TapFSEntry) {
	if raw == nil {
		return
	}
	p := cleanMountPath(raw.Path)
	var aux string
	if raw.AuxPath != "" {
		aux = cleanMountPath(raw.AuxPath)
	}
	switch raw.Type {
	case fs.TapFSOpenRead, fs.TapFSStat, fs.TapFSSymlinkRead:
		b.updateRead(p)
		b.recordPostOp(p, postEntryOp{kind: postExisted, typ: direntType(raw.Mode)})

	case fs.TapFSReadDir:
		b.updateRead(p)
		b.recordPostOp(p, postEntryOp{kind: postExisted, typ: direntType(raw.Mode)})
		if _, seen := b.listings[p]; !seen {
			if b.isUnderCreatedDir(p) {
				b.listings[p] = nil
			} else {
				var snap string
				if raw.Hash != nil && !raw.Hash.IsZero() {
					snap = raw.Hash.String()
				}
				st := &dirListingState{
					dir:          p,
					curPath:      p,
					snapshotHash: snap,
					ignored:      maps.Clone(b.changed[p]),
					firstPostOp:  make(map[string]postEntryOp),
				}
				b.listings[p] = st
				b.activeListings = append(b.activeListings, st)
			}
		}

	case fs.TapFSMkdir:
		b.updateWrite(p, raw.Mode)
		b.recordPostOp(p, postEntryOp{kind: postCreated})
		b.markPreChange(p, preChangeState{present: true, isDir: true})
		b.createdDirs[p] = struct{}{}

	case fs.TapFSSymlink:
		b.updateWrite(p, raw.Mode)
		b.recordPostOp(p, postEntryOp{kind: postCreated})
		b.markPreChange(p, preChangeState{present: true, isDir: false})

	case fs.TapFSOpenWrite:
		b.updateWrite(p, raw.Mode)
		// O_CREAT only creates regular files; a non-regular mode (e.g. FIFO)
		// means the entry already existed when the parent directory was listed.
		op := postEntryOp{kind: postAmbigOpenWrite}
		if raw.Mode.Type() != 0 {
			op = postEntryOp{kind: postExisted, typ: direntType(raw.Mode)}
		}
		b.recordPostOp(p, op)
		b.markPreChange(p, preChangeState{present: true, isDir: false})

	case fs.TapFSLink:
		if aux != "" {
			b.updateRead(aux)
			b.recordPostOp(aux, postEntryOp{kind: postExisted, typ: direntType(raw.Mode)})
		}
		b.updateWrite(p, raw.Mode)
		b.recordPostOp(p, postEntryOp{kind: postCreated})
		b.markPreChange(p, preChangeState{present: true, isDir: false})

	case fs.TapFSUnlink:
		if p == "/" {
			b.setErr("invalid tap unlink event for mount root")
			return
		}
		b.tracker.Remove(p)
		delete(b.renamedDirs, p)
		b.filterMap[p] = struct{}{}
		b.deletesSet[p] = struct{}{}
		for _, l := range b.activeListings {
			if !l.deleted && (l.curPath == p || strings.HasPrefix(l.curPath, p+"/")) {
				l.deleted = true
				l.curPath = ""
			}
		}
		b.recordPostOp(p, postEntryOp{kind: postExisted, typ: direntType(raw.Mode)})
		b.markPreChange(p, preChangeState{present: false})

	case fs.TapFSRename:
		oldPath := aux
		newPath := p
		if oldPath == "" || oldPath == "/" || newPath == "/" {
			b.setErr("invalid tap rename event: %q -> %q", raw.AuxPath, raw.Path)
			return
		}
		b.tracker.Rename(oldPath, newPath, raw.Mode)
		if _, ok := b.renamedDirs[oldPath]; ok || raw.Mode.IsDir() {
			delete(b.renamedDirs, oldPath)
			b.renamedDirs[newPath] = struct{}{}
		}
		b.filterMap[oldPath] = struct{}{}
		b.filterMap[newPath] = struct{}{}
		b.deletesSet[oldPath] = struct{}{}
		if oldPath != newPath {
			b.recordPostOp(oldPath, postEntryOp{kind: postExisted, typ: direntType(raw.Mode)})
			b.recordPostOp(newPath, postEntryOp{kind: postAmbigRenameDst, movedIsDir: raw.Mode.IsDir()})
			for _, l := range b.activeListings {
				if l.deleted {
					continue
				}
				if l.curPath == newPath || strings.HasPrefix(l.curPath, newPath+"/") {
					l.deleted = true
					l.curPath = ""
				} else if l.curPath == oldPath {
					l.curPath = newPath
				} else if strings.HasPrefix(l.curPath, oldPath+"/") {
					l.curPath = newPath + strings.TrimPrefix(l.curPath, oldPath)
				}
			}
			b.markPreChange(oldPath, preChangeState{present: false})
			b.markPreChange(newPath, preChangeState{present: true, isDir: raw.Mode.IsDir()})
			if _, wasCreated := b.createdDirs[oldPath]; wasCreated || raw.Mode.IsDir() {
				b.createdDirs[newPath] = struct{}{}
			}
		}

	case fs.TapFSAttrChange:
		if raw.Mode.IsDir() {
			return
		}
		b.updateWrite(p, raw.Mode)
		b.recordPostOp(p, postEntryOp{kind: postExisted, typ: direntType(raw.Mode)})
		b.markPreChange(p, preChangeState{present: true, isDir: false})
	}
}

func (b *sisoTapBuilder) collectWrites() map[string]struct{} {
	writesSet := make(map[string]struct{})
	_ = b.tracker.Walk(func(p string, _ iofs.FileMode) error {
		writesSet[cleanMountPath(p)] = struct{}{}
		return nil
	})
	for _, dir := range slices.Sorted(maps.Keys(b.renamedDirs)) {
		fullDir := filepath.Join(b.mountRoot, dir)
		fi, err := os.Lstat(fullDir)
		if err != nil {
			if !os.IsNotExist(err) {
				b.setErr("stat renamed dir %q: %v", fullDir, err)
			}
			continue
		}
		if !fi.IsDir() {
			continue
		}
		err = filepath.WalkDir(fullDir, func(p string, _ iofs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, relErr := filepath.Rel(b.mountRoot, p)
			if relErr == nil {
				writesSet[cleanMountPath(filepath.ToSlash(rel))] = struct{}{}
			}
			return nil
		})
		if err != nil {
			b.setErr("walk renamed dir %q: %v", fullDir, err)
		}
	}
	return writesSet
}

func (b *sisoTapBuilder) buildDirListing(l *dirListingState) (*sisoReaddir, bool) {
	fullDir := filepath.Join(b.outRoot, l.dir)
	if !utf8.ValidString(fullDir) {
		b.setErr("non-UTF-8 directory path %q", fullDir)
		return nil, false
	}
	rd := &sisoReaddir{Dir: fullDir}
	if len(l.ignored) > 0 {
		rd.Ignored = make([]string, 0, len(l.ignored))
		for name := range l.ignored {
			if !utf8.ValidString(name) {
				b.setErr("non-UTF-8 name %q in listing of %q", name, fullDir)
				return nil, false
			}
			rd.Ignored = append(rd.Ignored, name)
		}
		slices.Sort(rd.Ignored)
	}

	entriesByName := make(map[string]sisoDirent)
	if !l.deleted {
		readPath := filepath.Join(b.mountRoot, l.curPath)
		dents, err := os.ReadDir(readPath)
		if err != nil {
			if readPath != fullDir {
				b.setErr("list %q (at %q): %v", fullDir, readPath, err)
			} else {
				b.setErr("list %q: %v", fullDir, err)
			}
			return nil, false
		}
		for _, e := range dents {
			name := e.Name()
			if _, ign := l.ignored[name]; ign {
				continue
			}
			if _, post := l.firstPostOp[name]; post {
				continue
			}
			entriesByName[name] = sisoDirent{
				Name: name,
				Type: direntType(e.Type()),
			}
		}
	}

	var ambig []ambigCandidate
	for name, post := range l.firstPostOp {
		switch post.kind {
		case postExisted:
			entriesByName[name] = sisoDirent{Name: name, Type: post.typ}
		case postCreated:
		case postAmbigOpenWrite, postAmbigRenameDst:
			ambig = append(ambig, ambigCandidate{name: name, op: post})
		}
	}
	slices.SortFunc(ambig, func(a, c ambigCandidate) int {
		aItem := rbListItem{name: a.name, isDir: a.op.kind == postAmbigRenameDst && a.op.movedIsDir}
		cItem := rbListItem{name: c.name, isDir: c.op.kind == postAmbigRenameDst && c.op.movedIsDir}
		return compareRBKey(aItem, cItem)
	})

	if !b.resolveAndVerifySnapshot(l, fullDir, entriesByName, ambig) {
		return nil, false
	}

	if len(entriesByName) > 0 {
		rd.Entries = make([]sisoDirent, 0, len(entriesByName))
		for _, de := range entriesByName {
			if !utf8.ValidString(de.Name) {
				b.setErr("non-UTF-8 name %q in listing of %q", de.Name, fullDir)
				return nil, false
			}
			rd.Entries = append(rd.Entries, de)
		}
		slices.SortFunc(rd.Entries, func(a, c sisoDirent) int {
			return cmp.Compare(a.Name, c.Name)
		})
	}
	return rd, true
}

type snapshotBase struct {
	items    []rbListItem
	dropCtrl bool
}

func (b *sisoTapBuilder) resolveAndVerifySnapshot(l *dirListingState, fullDir string, entriesByName map[string]sisoDirent, ambig []ambigCandidate) bool {
	if l.snapshotHash == "" {
		if len(ambig) > 0 {
			b.setErr("ambiguous post-listing write in %q without snapshot hash", fullDir)
			return false
		}
		return true
	}

	var wantBytes [sha1.Size]byte
	if decoded, err := hex.Decode(wantBytes[:], []byte(l.snapshotHash)); err != nil || decoded != sha1.Size {
		b.setErr("invalid kernel snapshot hash %q for %q", l.snapshotHash, fullDir)
		return false
	}

	rawBase := make([]rbListItem, 0, len(entriesByName)+len(l.ignored))
	for _, de := range entriesByName {
		rawBase = append(rawBase, rbListItem{name: de.Name, isDir: de.Type == "DIR"})
	}
	for name, pre := range l.ignored {
		if pre.present {
			rawBase = append(rawBase, rbListItem{name: name, isDir: pre.isDir})
		}
	}
	sortedBase := sortRBItems(rawBase)
	bases := []snapshotBase{{items: sortedBase}}
	// CASFS emits dcache-only ".ctrl" control dirs from readdir but omits them
	// from cas_dir_snapshot_list, whereas a real user ".ctrl" entry is included.
	if de, ok := entriesByName[bindcas.ControlDirName]; ok && de.Type == "DIR" {
		if withoutCtrl, ok := dropCtrlDir(sortedBase); ok {
			bases = append(bases, snapshotBase{items: withoutCtrl, dropCtrl: true})
		}
	}

	h := sha1.New()
	var sumBuf [sha1.Size]byte
	var firstSum [sha1.Size]byte
	for i, base := range bases {
		sum := hashMergedRBItems(h, base.items, nil, sumBuf[:])
		if i == 0 {
			firstSum = sum
		}
		if sum == wantBytes {
			if base.dropCtrl {
				delete(entriesByName, bindcas.ControlDirName)
			}
			return true
		}
	}
	if len(ambig) == 0 {
		b.setErr("listing snapshot mismatch for %q: reconstructed %x != kernel %s", fullDir, firstSum, l.snapshotHash)
		return false
	}

	// Fast path: all ambiguous post-listing writes existed at listing time.
	// Because ambig is already ordered by compareRBKey, allExtra and any ordered
	// subsequence of it remain sorted without re-sorting.
	allExtra := make([]rbListItem, len(ambig))
	for i, cand := range ambig {
		allExtra[i] = rbListItem{
			name:  cand.name,
			isDir: cand.op.kind == postAmbigRenameDst && cand.op.movedIsDir,
		}
	}
	for _, base := range bases {
		if hashMergedRBItems(h, base.items, allExtra, sumBuf[:]) == wantBytes {
			if base.dropCtrl {
				delete(entriesByName, bindcas.ControlDirName)
			}
			return b.applyAllAmbig(fullDir, entriesByName, ambig)
		}
	}

	if len(ambig) == 1 {
		b.setErr("listing snapshot mismatch for %q after post-listing writes", fullDir)
		return false
	}
	if len(ambig) > maxAmbiguousPostWrites || len(bases)*(len(sortedBase)+len(ambig))<<len(ambig) > maxMixedVerifyWork {
		b.setErr("too many mixed post-listing writes (%d in %d-entry dir) in %q", len(ambig), len(sortedBase), fullDir)
		return false
	}

	fullMask := (uint(1) << len(ambig)) - 1
	subExtra := make([]rbListItem, 0, len(ambig))
	for mask := uint(1); mask < fullMask; mask++ {
		subExtra = subExtra[:0]
		for i, item := range allExtra {
			if mask&(1<<i) != 0 {
				subExtra = append(subExtra, item)
			}
		}
		// Candidate names are distinct POSIX dirent names (containing no NUL bytes),
		// so distinct subsets map injectively to distinct "name\x00" byte streams.
		for _, base := range bases {
			if hashMergedRBItems(h, base.items, subExtra, sumBuf[:]) == wantBytes {
				if base.dropCtrl {
					delete(entriesByName, bindcas.ControlDirName)
				}
				return b.applyAmbigMask(fullDir, entriesByName, ambig, mask)
			}
		}
	}
	b.setErr("listing snapshot mismatch for %q after post-listing writes", fullDir)
	return false
}

func (b *sisoTapBuilder) applyAllAmbig(fullDir string, entriesByName map[string]sisoDirent, ambig []ambigCandidate) bool {
	for _, cand := range ambig {
		if !b.applyAmbigCandidate(fullDir, entriesByName, cand) {
			return false
		}
	}
	return true
}

func (b *sisoTapBuilder) applyAmbigMask(fullDir string, entriesByName map[string]sisoDirent, ambig []ambigCandidate, mask uint) bool {
	for i, cand := range ambig {
		if mask&(uint(1)<<i) == 0 {
			continue
		}
		if !b.applyAmbigCandidate(fullDir, entriesByName, cand) {
			return false
		}
	}
	return true
}

func (b *sisoTapBuilder) applyAmbigCandidate(fullDir string, entriesByName map[string]sisoDirent, cand ambigCandidate) bool {
	switch {
	case cand.op.kind == postAmbigOpenWrite:
		entriesByName[cand.name] = sisoDirent{Name: cand.name}
	case cand.op.kind == postAmbigRenameDst && cand.op.movedIsDir:
		entriesByName[cand.name] = sisoDirent{Name: cand.name, Type: "DIR"}
	default:
		// Conservatively fail tap canonicalization (skipping 2PC caching for this
		// step) rather than guessing FILE when a non-directory rename replaced an
		// unseen non-directory entry whose original type (FILE vs SYMLINK vs OTHER)
		// was never observed in the tap stream.
		b.setErr("ambiguous rename overwrite of %q in listed dir %q", cand.name, fullDir)
		return false
	}
	return true
}

func (b *sisoTapBuilder) formatPaths(set map[string]struct{}, seen map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		full := filepath.Join(b.outRoot, p)
		if _, ok := seen[full]; ok {
			continue
		}
		seen[full] = struct{}{}
		if !utf8.ValidString(full) {
			b.setErr("non-UTF-8 path %q", full)
		}
		out = append(out, full)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func (b *sisoTapBuilder) result() sisoTapResult {
	writesSet := b.collectWrites()
	seen := make(map[string]struct{}, len(writesSet)+len(b.deletesSet)+len(b.readsSet))
	var res sisoTapResult
	res.Writes = b.formatPaths(writesSet, seen)
	res.Deletes = b.formatPaths(b.deletesSet, seen)
	res.Reads = b.formatPaths(b.readsSet, seen)

	for _, dirKey := range slices.Sorted(maps.Keys(b.listings)) {
		l := b.listings[dirKey]
		if l == nil {
			continue
		}
		if rd, ok := b.buildDirListing(l); ok {
			res.Readdirs = append(res.Readdirs, rd)
		}
	}
	res.Error = b.errMsg
	return res
}

// buildSisoTapResult constructs Siso's TapResult from chronological CASFS tap
// events and post-execution directory entries rooted at absDir.
func buildSisoTapResult(tapEntries []*fs.TapFSEntry, absDir string) sisoTapResult {
	b := newSisoTapBuilder(absDir, absDir)
	for _, raw := range tapEntries {
		b.recordEntry(raw)
	}
	return b.result()
}

func fatalTapError(op, mountPoint, outDir string, err error) {
	var fetchErr *fs.TapFetchFailureError
	if errors.As(err, &fetchErr) {
		fmt.Fprintf(os.Stderr, "ABFS error: %s\n", fetchErr)
		os.Exit(1)
	}
	log.Fatalf("Failed to run %s mountPoint=%q outDir=%q: %v\n", op, mountPoint, outDir, err)
}

func sendRBETapDigest(client *http.Client, url string, input filesystem.RBETapDigestInput) (*filesystem.RBETapDigestResponse, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal digest request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request to mount failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		return nil, fmt.Errorf("mount endpoint returned status %d: %s", resp.StatusCode, buf.String())
	}

	var digestResp filesystem.RBETapDigestResponse
	if err := json.NewDecoder(resp.Body).Decode(&digestResp); err != nil {
		return nil, fmt.Errorf("failed to decode digest response: %w", err)
	}

	return &digestResp, nil
}

func main() {
	var (
		mountPoint string
		dir        string
		outDir     string
		tapOutput  string
		pretty     bool
		stdin      bool
		showVer    bool
	)

	flag.StringVar(&mountPoint, "mountPoint", "", "Path to the ABFS/CASFS mount point")
	// siso expects absolute path in current namespace (in nsjail),
	// resolvedTapResult would contain path in mount point
	// e.g. "/out/soong/...", but siso expects "/src/out/soong/...".
	// "." will be resolved to "/src" in the namespace.
	flag.StringVar(&dir, "dir", ".", "Current directory relative to mount point in the current namespace")
	flag.StringVar(&outDir, "outdir", entities.OutDir, "The path to the output directory")
	flag.StringVar(&tapOutput, "tap_output", "", "Output path for tap result JSON (SISO_TAP_COMMAND interface)")
	flag.BoolVar(&pretty, "pretty", false, "Pretty print JSON output")
	flag.BoolVar(&stdin, "stdin", false, "Pass stdin to the underlying command process")
	flag.BoolVar(&showVer, "version", false, "Print application version")
	flag.Parse()

	if showVer {
		fmt.Println(version.Version())
		return
	}
	if tapOutput != "" && mountPoint == "" {
		mountPoint = dir
	}
	// 1. Require --mountPoint explicitly
	if mountPoint == "" {
		log.Fatalf("Error: --mountPoint is required\n")
	}

	absMountPoint, err := filepath.Abs(mountPoint)
	if err != nil {
		log.Fatalf("Error: invalid mount point path %q: %v\n", mountPoint, err)
	}

	if _, err := os.Stat(absMountPoint); err != nil {
		log.Fatalf("Error: mount point directory %q does not exist: %v\n", absMountPoint, err)
	}

	// 2. Validate abfs.sock at mount root
	socketPath := filepath.Join(absMountPoint, entities.ABFSSocketFileName)
	if _, err := os.Stat(socketPath); err != nil {
		log.Fatalf("Error: unix socket %q not found at mount root: %v\n", socketPath, err)
	}

	if len(flag.Args()) == 0 {
		log.Fatalf("Error: No command provided to tap\n")
	}

	cmd := exec.Command(flag.Args()[0], flag.Args()[1:]...)
	if stdin {
		cmd.Stdin = os.Stdin
	}
	cas := bindcas.NewExternalCASFS(absMountPoint)
	cas.SetTap(outDir)

	// SISO_TAP_COMMAND interface mode when --tap_output is specified
	if tapOutput != "" {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			log.Fatalf("Error: invalid dir %q: %v\n", dir, err)
		}
		builder := newSisoTapBuilder(absMountPoint, absDir)
		tapInfo, err := cas.TapStream(cmd, builder.recordEntry)
		if err != nil {
			fatalTapError("bindcas.TapStream", mountPoint, outDir, err)
		}
		if tapInfo.Stdout != "" {
			_, _ = os.Stdout.WriteString(tapInfo.Stdout)
		}
		if tapInfo.Stderr != "" {
			_, _ = os.Stderr.WriteString(tapInfo.Stderr)
		}

		tapData := builder.result()
		var buf []byte
		var berr error
		if pretty {
			buf, berr = json.MarshalIndent(tapData, "", "  ")
		} else {
			buf, berr = json.Marshal(tapData)
		}
		if berr != nil {
			log.Fatalf("Failed to marshal tap data: %v\n", berr)
		}
		if err := os.WriteFile(tapOutput, buf, 0644); err != nil {
			log.Fatalf("Failed to save tap output %q: %v\n", tapOutput, err)
		}

		if tapInfo.ExitCode != 0 {
			os.Exit(tapInfo.ExitCode)
		}
		return
	}

	// 3. Run local filesystem tap via bindcas.TapResolved
	resolvedTapResult, err := cas.TapResolved(cmd)
	if err != nil {
		fatalTapError("bindcas.TapResolved", mountPoint, outDir, err)
	}

	// Original RBE digest resolution mode (when --tap_output is not specified)
	// 4. Create HTTP client configured for Unix domain socket
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return net.Dial("unix", socketPath)
			},
		},
	}

	digestInput := filesystem.RBETapDigestInput{
		Reads:  resolvedTapResult.Reads,
		Writes: resolvedTapResult.Writes,
	}

	endpointURL := "http://unix/mnt/get-rbe-tap-digest"

	// 5. Post to HTTP mount endpoint to convert Reads/Writes to SHA-256
	digestResp, err := sendRBETapDigest(client, endpointURL, digestInput)
	if err != nil {
		log.Fatalf("Failed to resolve RBE tap digest via mount: %v\n", err)
	}

	// 6. Stitch output together: SHA-256 Reads/Writes + Deletes + TapInfo
	output := RBETapResult{
		Reads:   digestResp.Reads,
		Writes:  digestResp.Writes,
		Deletes: resolvedTapResult.Deletes,
		TapInfo: resolvedTapResult.TapInfo,
	}

	// 7. Encode final JSON output
	enc := json.NewEncoder(os.Stdout)
	if pretty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(output); err != nil {
		log.Fatalf("JSON encoding failure: %v\n", err)
	}
}
