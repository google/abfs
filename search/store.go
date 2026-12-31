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

package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/abfs/shared/entities"
)

var (
	// ErrInvalidIndexInput reports an invalid branch, mount path, prefix filter,
	// tree hash, store option, or nil payload passed to an IndexStore or
	// LocalCache operation.
	ErrInvalidIndexInput = errors.New("invalid index input")

	// ErrCorruptIndex reports a stored checkpoint or cached DeepTree entry that
	// fails decoding or violates its key/payload invariant.
	ErrCorruptIndex = errors.New("corrupt index entry")

	// ErrStoreClosed reports an operation attempted after Close has been called.
	ErrStoreClosed = errors.New("index store closed")
)

// FlatFileEntry represents a single file inside a flattened DeepTree. Because
// FlatDeepTree is cached by content-addressed TreeHash, FullPath is excluded
// from serialized cache payloads and callers must rebind it from RelPath.
type FlatFileEntry struct {
	Ordinal  uint32            `json:"ordinal"`
	RelPath  string            `json:"rel_path"`
	FullPath string            `json:"-"`
	BlobHash entities.Hash     `json:"blob_hash"`
	Mode     entities.FileMode `json:"mode"`
	Size     int64             `json:"size"`
}

// FlatDeepTree caches the flattened file list of a project's TreeHash.
type FlatDeepTree struct {
	TreeHash     entities.Hash   `json:"tree_hash"`
	DeepTreeHash entities.Hash   `json:"deeptree_hash"`
	Files        []FlatFileEntry `json:"files"`
}

// IndexedProjectMeta stores the indexed state of a single immutable project
// tree on a branch.
type IndexedProjectMeta struct {
	Project      string        `json:"project"`
	MountPath    string        `json:"mount_path"`
	CommitHash   entities.Hash `json:"commit_hash"`
	TreeHash     entities.Hash `json:"tree_hash"`
	DeepTreeHash entities.Hash `json:"deeptree_hash"`
	FileCount    int           `json:"file_count"`
	UpdatedAt    time.Time     `json:"updated_at"`
	// HistoricalOnly marks a tree indexed for a non-HEAD scope (such as a
	// snapshot or workspace). When true, WriteProjectIndex records the
	// versioned tree checkpoint without advancing the branch HEAD pointer.
	HistoricalOnly bool `json:"historical_only,omitempty"`
}

// PostingList holds the TreeHash and sorted file ordinals for a single
// (gram/token, mountPath@treeHash) cell.
type PostingList struct {
	TreeHash entities.Hash
	Ordinals []uint32
}

// PostingFilter narrows LookupTrigram and LookupToken results to a subset of
// versioned "<mountPath>@<treeHash>" columns. The zero value returns every
// posting cell in the row.
//
// Each non-empty field narrows the result (logical AND): Qualifiers restricts
// matches to exact "<mountPath>@<treeHash>" columns (and allows cached rows to
// be served without refetching when unrelated projects change), while
// MountPathPrefix restricts matches to cells whose mount path equals or is a
// path-segment descendant of MountPathPrefix.
type PostingFilter struct {
	Qualifiers      map[string]struct{}
	MountPathPrefix string
}

// VersionedMountQualifier returns the "<mountPath>@<40-hex-treeHash>" column
// qualifier that identifies one immutable project tree. All posting cells and
// tree checkpoints are keyed by this qualifier.
func VersionedMountQualifier(mountPath string, treeHash entities.Hash) string {
	return mountPath + "@" + treeHash.String()
}

// SplitMountQualifier splits a canonical "<mountPath>@<40-hex-treeHash>"
// qualifier into (mountPath, treeHash, true). It returns ("", entities.ZeroHash,
// false) for bare mount paths, empty mount paths, uppercase hex, or malformed
// hashes. An all-zero 40-hex hash still splits as true; callers that disallow
// zero hashes must check treeHash.IsZero().
func SplitMountQualifier(qualifier string) (string, entities.Hash, bool) {
	const suffixLen = entities.HashHexSize + 1
	if len(qualifier) <= suffixLen {
		return "", entities.ZeroHash, false
	}
	sep := len(qualifier) - suffixLen
	if qualifier[sep] != '@' {
		return "", entities.ZeroHash, false
	}
	hexPart := qualifier[sep+1:]
	var h entities.Hash
	for i := range entities.HashSize {
		hi, ok1 := fromLowerHexNibble(hexPart[2*i])
		lo, ok2 := fromLowerHexNibble(hexPart[2*i+1])
		if !ok1 || !ok2 {
			return "", entities.ZeroHash, false
		}
		h[i] = hi<<4 | lo
	}
	return qualifier[:sep], h, true
}

func fromLowerHexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	default:
		return 0, false
	}
}

// BranchIndex is a branch's index checkpoint state:
//   - Heads maps each project's bare mount path ("<mountPath>") to its last
//     indexed HEAD tree on the branch.
//   - Trees holds every indexed immutable tree ("<mountPath>@<treeHash>"),
//     keyed by VersionedMountQualifier. Any query scope (branch HEAD, snapshot,
//     or workspace) can reuse these trees.
type BranchIndex struct {
	Heads map[string]IndexedProjectMeta
	Trees map[string]IndexedProjectMeta
}

func newBranchIndex() BranchIndex {
	return BranchIndex{
		Heads: make(map[string]IndexedProjectMeta),
		Trees: make(map[string]IndexedProjectMeta),
	}
}

// Head returns the last indexed tree of mountPath at branch HEAD.
func (b BranchIndex) Head(mountPath string) (IndexedProjectMeta, bool) {
	meta, ok := b.Heads[mountPath]
	return meta, ok
}

// Tree returns the checkpoint of the immutable tree (mountPath, treeHash) if
// it is fully indexed.
func (b BranchIndex) Tree(mountPath string, treeHash entities.Hash) (IndexedProjectMeta, bool) {
	meta, ok := b.Trees[VersionedMountQualifier(mountPath, treeHash)]
	return meta, ok
}

// ProjectCount returns the number of distinct mount paths that have at least
// one indexed tree or HEAD pointer in b.
func (b BranchIndex) ProjectCount() int {
	mounts := make(map[string]struct{}, len(b.Heads))
	for m := range b.Heads {
		mounts[m] = struct{}{}
	}
	for _, meta := range b.Trees {
		mounts[meta.MountPath] = struct{}{}
	}
	return len(mounts)
}

// addCheckpointCell unmarshals and records a serialized checkpoint cell stored
// under column qualifier qual.
func (b BranchIndex) addCheckpointCell(qual string, val []byte) error {
	var meta IndexedProjectMeta
	if err := json.Unmarshal(val, &meta); err != nil {
		return fmt.Errorf("%w: checkpoint %q: %v", ErrCorruptIndex, qual, err)
	}
	return b.add(qual, meta)
}

// add records a checkpoint read from status qualifier qual, enforcing that tree
// checkpoints are keyed by their own "<mountPath>@<treeHash>" and HEAD pointers
// by their bare mount path.
func (b BranchIndex) add(qual string, meta IndexedProjectMeta) error {
	if meta.TreeHash.IsZero() {
		return fmt.Errorf("%w: checkpoint %q has zero tree hash", ErrCorruptIndex, qual)
	}
	if err := validateMountPath(meta.MountPath); err != nil {
		return fmt.Errorf("%w: checkpoint %q has invalid mount path %q", ErrCorruptIndex, qual, meta.MountPath)
	}
	if mountPath, treeHash, isTree := SplitMountQualifier(qual); isTree {
		if mountPath != meta.MountPath || treeHash != meta.TreeHash {
			return fmt.Errorf("%w: checkpoint %q does not match %s@%s", ErrCorruptIndex, qual, meta.MountPath, meta.TreeHash)
		}
		b.Trees[qual] = meta
		return nil
	}
	if qual != meta.MountPath {
		return fmt.Errorf("%w: HEAD checkpoint %q does not match mount path %s", ErrCorruptIndex, qual, meta.MountPath)
	}
	b.Heads[qual] = meta
	return nil
}

func validateMountPath(mountPath string) error {
	if mountPath == "" {
		return fmt.Errorf("%w: mount path must be non-empty", ErrInvalidIndexInput)
	}
	if strings.HasPrefix(mountPath, "/") || path.Clean(mountPath) != mountPath || mountPath == "." || mountPath == ".." || strings.HasPrefix(mountPath, "../") {
		return fmt.Errorf("%w: mount path %q must be a clean relative path", ErrInvalidIndexInput, mountPath)
	}
	if _, _, isVersioned := SplitMountQualifier(mountPath); isVersioned {
		return fmt.Errorf("%w: mount path %q must not end with @<40-hex-hash>", ErrInvalidIndexInput, mountPath)
	}
	return nil
}

// normalizeMountPathPrefix validates an optional MountPathPrefix filter and
// returns its canonical form without a trailing slash.
func normalizeMountPathPrefix(prefix string) (string, error) {
	if prefix == "" {
		return "", nil
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || path.Clean(trimmed) != trimmed || trimmed == "." || trimmed == ".." || strings.HasPrefix(trimmed, "../") {
		return "", fmt.Errorf("%w: mount path prefix %q must be a clean relative path", ErrInvalidIndexInput, prefix)
	}
	return trimmed, nil
}

// matchMountPathPrefix reports whether mountPath equals or is a path-segment
// descendant of normalizedPrefix (as returned by normalizeMountPathPrefix).
func matchMountPathPrefix(mountPath, normalizedPrefix string) bool {
	if normalizedPrefix == "" {
		return true
	}
	if mountPath == normalizedPrefix {
		return true
	}
	return len(mountPath) > len(normalizedPrefix) && mountPath[len(normalizedPrefix)] == '/' && strings.HasPrefix(mountPath, normalizedPrefix)
}

// FlatDeepTreeCache caches flattened project file lists keyed by content-
// addressed TreeHash. Implementations must be safe for concurrent use.
type FlatDeepTreeCache interface {
	// FlatDeepTree returns the cached flattened file list for treeHash, or
	// (nil, false, nil) on a cache miss. Returns ErrInvalidIndexInput for a
	// zero treeHash, ErrCorruptIndex for malformed entries, and ErrStoreClosed
	// after Close.
	FlatDeepTree(ctx context.Context, treeHash entities.Hash) (*FlatDeepTree, bool, error)

	// PutFlatDeepTree stores flat keyed by flat.TreeHash. Returns
	// ErrInvalidIndexInput if flat is nil or has a zero TreeHash, and
	// ErrStoreClosed after Close.
	PutFlatDeepTree(ctx context.Context, flat *FlatDeepTree) error
}

// IndexStore abstracts shared search index storage plus optional node-local
// DeepTree caching. Raw source code is never stored in IndexStore—only compact
// file ordinal postings and TreeHash metadata. Implementations must be safe for
// concurrent use.
type IndexStore interface {
	// ListIndexedProjects returns the branch's HEAD pointers and indexed
	// immutable tree checkpoints. Callers querying a branch on a store backed
	// by an in-memory posting cache must call ListIndexedProjects to observe
	// trees written by other workers. Returns ErrInvalidIndexInput for an
	// invalid branch, ErrCorruptIndex for malformed checkpoints, and
	// ErrStoreClosed after Close.
	ListIndexedProjects(ctx context.Context, branch string) (BranchIndex, error)

	// WriteProjectIndex writes all non-empty trigram and token postings for one
	// immutable project tree before recording its versioned tree checkpoint
	// (and, unless meta.HistoricalOnly is true, advancing the branch HEAD
	// pointer) so no checkpoint is visible before its postings. Returns
	// ErrInvalidIndexInput for invalid inputs and ErrStoreClosed after Close.
	WriteProjectIndex(ctx context.Context, branch string, meta IndexedProjectMeta, trigrams map[[3]byte][]uint32, tokens map[uint64][]uint32) error

	// LookupTrigram returns caller-owned posting lists keyed by
	// "<mountPath>@<treeHash>" matching filter. A tree whose write was
	// interrupted can have posting cells without a checkpoint, so callers must
	// only use trees present in BranchIndex.Trees. Returns ErrInvalidIndexInput
	// for an invalid branch or filter, ErrCorruptPosting for corrupt cells, and
	// ErrStoreClosed after Close.
	LookupTrigram(ctx context.Context, branch string, tri [3]byte, filter PostingFilter) (map[string]PostingList, error)

	// LookupToken returns caller-owned posting lists keyed by
	// "<mountPath>@<treeHash>" matching filter, with the same guarantees and
	// error semantics as LookupTrigram.
	LookupToken(ctx context.Context, branch string, tok uint64, filter PostingFilter) (map[string]PostingList, error)

	FlatDeepTreeCache

	// Close drains in-flight operations and releases store resources. Close is
	// idempotent and safe to call multiple times.
	Close() error
}
