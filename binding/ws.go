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

package binding

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
)

type WorkspaceStatus struct {
	UUID            string        `json:",omitzero"`
	ClonedFrom      entities.Hash `json:",omitzero"`
	Name            string
	Path            string
	Conflicts       []string
	Mounts          []WSMount `json:",omitzero"`
	LastSyncError   string
	LastSyncStart   time.Time
	LastSyncEnd     time.Time
	LastUpdate      time.Time
	LastSnapshot    entities.Hash
	PendingSnapshot entities.Hash `json:",omitzero"`
}

func (s *WorkspaceStatus) ActiveMounts(now time.Time) []WSMount {
	return FilterActiveMounts(s.Mounts, now)
}

func (s *WorkspaceStatus) InactiveMounts(now time.Time) []WSMount {
	return FilterInactiveMounts(s.Mounts, now)
}

const (
	WSMountSyncInterval = 10 * time.Minute
	WSMountStaleTimeout = 30 * time.Minute
)

type WSMountStatus string

const (
	WSMountStatusActive   WSMountStatus = "active"
	WSMountStatusInactive WSMountStatus = "inactive"
)

type WSMountInactiveReason string

const (
	WSMountInactiveReasonUser     WSMountInactiveReason = "user"
	WSMountInactiveReasonReboot   WSMountInactiveReason = "reboot"
	WSMountInactiveReasonUpgrade  WSMountInactiveReason = "upgrade"
	WSMountInactiveReasonPurge    WSMountInactiveReason = "purge"
	WSMountInactiveReasonDetach   WSMountInactiveReason = "detach"
	WSMountInactiveReasonStale    WSMountInactiveReason = "stale"
	WSMountInactiveReasonShutdown WSMountInactiveReason = "shutdown"
)

var WSMountUnmountReasons = []string{
	string(WSMountInactiveReasonUser),
	string(WSMountInactiveReasonReboot),
	string(WSMountInactiveReasonUpgrade),
	string(WSMountInactiveReasonPurge),
}

func (r WSMountInactiveReason) IsValid() bool {
	switch r {
	case WSMountInactiveReasonUser,
		WSMountInactiveReasonReboot,
		WSMountInactiveReasonUpgrade,
		WSMountInactiveReasonPurge,
		WSMountInactiveReasonDetach,
		WSMountInactiveReasonStale,
		WSMountInactiveReasonShutdown:
		return true
	default:
		return false
	}
}

func (r WSMountInactiveReason) IsValidUnmountReason() bool {
	switch r {
	case WSMountInactiveReasonUser,
		WSMountInactiveReasonReboot,
		WSMountInactiveReasonUpgrade,
		WSMountInactiveReasonPurge:
		return true
	default:
		return false
	}
}

type WSMount struct {
	MountDetails   entities.Hash `json:",omitzero"`
	Host           string
	Path           string
	Status         WSMountStatus         `json:",omitzero"`
	InactiveReason WSMountInactiveReason `json:",omitzero"`
	InactiveTime   time.Time             `json:",omitzero"`
	LastChange     time.Time             `json:",omitzero"`
	LastSync       time.Time
}

func (m WSMount) IsActive(now time.Time) bool {
	if m.Status == WSMountStatusInactive || m.InactiveReason != "" {
		return false
	}
	if m.LastSync.IsZero() {
		return true
	}
	return now.Sub(m.LastSync) <= WSMountStaleTimeout
}

func (m WSMount) EffectiveStatus(now time.Time) WSMountStatus {
	if m.IsActive(now) {
		return WSMountStatusActive
	}
	return WSMountStatusInactive
}

func (m WSMount) EffectiveInactiveReason(now time.Time) WSMountInactiveReason {
	if m.IsActive(now) {
		return ""
	}
	if m.InactiveReason != "" {
		return m.InactiveReason
	}
	return WSMountInactiveReasonStale
}

// NormalizeAt returns a copy of m with Status, InactiveReason, and InactiveTime
// materialized for the given time (for example, marking timed-out mounts as stale).
func (m WSMount) NormalizeAt(now time.Time) WSMount {
	if m.IsActive(now) {
		if m.Status == "" {
			m.Status = WSMountStatusActive
		}
		return m
	}
	m.Status = WSMountStatusInactive
	if m.InactiveReason == "" {
		m.InactiveReason = WSMountInactiveReasonStale
	}
	if m.InactiveTime.IsZero() {
		if m.InactiveReason == WSMountInactiveReasonStale && !m.LastSync.IsZero() && !m.LastSync.Add(WSMountStaleTimeout).After(now) {
			m.InactiveTime = m.LastSync.Add(WSMountStaleTimeout)
		} else {
			m.InactiveTime = now
		}
	}
	return m
}

func (m WSMount) HostPath() string {
	switch {
	case m.Host != "" && m.Path != "":
		return fmt.Sprintf("%s:%s", m.Host, m.Path)
	case m.Path != "":
		return m.Path
	case m.Host != "":
		return m.Host
	default:
		return m.MountDetails.String()
	}
}

func FilterActiveMounts(mounts []WSMount, now time.Time) []WSMount {
	actives := make([]WSMount, 0, len(mounts))
	for _, m := range mounts {
		if m.IsActive(now) {
			actives = append(actives, m)
		}
	}
	return actives
}

func FilterInactiveMounts(mounts []WSMount, now time.Time) []WSMount {
	var inactives []WSMount
	for _, m := range mounts {
		if !m.IsActive(now) {
			inactives = append(inactives, m.NormalizeAt(now))
		}
	}
	return inactives
}

// MostRecentMount returns the mount with the latest LastChange (tie-broken by LastSync) from mounts.
func MostRecentMount(mounts []WSMount) (WSMount, bool) {
	if len(mounts) == 0 {
		return WSMount{}, false
	}
	best := mounts[0]
	for _, m := range mounts[1:] {
		if m.LastChange.After(best.LastChange) || (m.LastChange.Equal(best.LastChange) && m.LastSync.After(best.LastSync)) {
			best = m
		}
	}
	return best, true
}

// GitSnap is a CAS object capturing the git state of a repository: everything
// except its work tree.
type GitSnap struct {
	JSONBaseObject
	Version    string
	GitDir     string
	ObjectsDir string
	PacksHash  entities.Hash
	IndexHash  entities.Hash
	GitDirHash entities.Hash
	// Refs are the sorted, de-duplicated object hashes pointed to by HEAD,
	// loose refs and packed-refs of the git-dir. They are linked so the
	// referenced objects are kept alive.
	Refs []entities.Hash
}

const (
	CurrentGitSnapVersion                     = "0.1"
	ObjectTypeGitSnap     entities.ObjectType = "git-snap"
)

func init() {
	objects.Factory.Register(ObjectTypeGitSnap, func() Object {
		return new(GitSnap)
	})
}

func (s *GitSnap) EncodeBytes() ([]byte, error) {
	s.Hash = Hash{}
	return ObjectJSONEncodeBytes(s, ObjectTypeGitSnap)
}

func (s *GitSnap) Encode() error {
	return ObjectJSONEncode(s, ObjectTypeGitSnap)
}

func (s *GitSnap) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(s, ObjectTypeGitSnap, hash, content)
}

func (s *GitSnap) Links() []Hash {
	links := make([]Hash, 0, 3+len(s.Refs))
	links = append(links, s.PacksHash, s.GitDirHash, s.IndexHash)
	return append(links, s.Refs...)
}

// SameState reports whether s and other describe the same git state.
// Refs is not compared as it is derived from the git-dir contents.
func (s *GitSnap) SameState(other *GitSnap) bool {
	return s.GitDir == other.GitDir &&
		s.ObjectsDir == other.ObjectsDir &&
		s.PacksHash == other.PacksHash &&
		s.IndexHash == other.IndexHash &&
		s.GitDirHash == other.GitDirHash
}

type GitRepoSnapshot struct {
	WorkDir     string
	WorkDirHash entities.Hash
	GitSnap     entities.Hash

	// Deprecated: the fields below are only set in snapshots created before
	// GitSnap existed. They are never written anymore; use ResolveGitSnap.
	GitDir     string        `json:",omitzero"`
	ObjectsDir string        `json:",omitzero"`
	PacksHash  entities.Hash `json:",omitzero"`
	GitDirHash entities.Hash `json:",omitzero"`
	IndexHash  entities.Hash `json:",omitzero"`
}

func (g GitRepoSnapshot) ResolveGitSnap(ctx context.Context, store entities.CASStore) (*GitSnap, error) {
	if !g.GitSnap.IsZero() {
		gitSnap, err := FetchObject[GitSnap](ctx, store, g.GitSnap)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch git snap %s of %q: %w", g.GitSnap, g.WorkDir, err)
		}
		return gitSnap, nil
	}
	return &GitSnap{
		Version:    CurrentGitSnapVersion,
		GitDir:     g.GitDir,
		ObjectsDir: g.ObjectsDir,
		PacksHash:  g.PacksHash,
		IndexHash:  g.IndexHash,
		GitDirHash: g.GitDirHash,
	}, nil
}

type Snapshot struct {
	Root      entities.Hash
	GitRepos  []GitRepoSnapshot
	Conflicts []string
}

func (s Snapshot) Equals(snapshot Snapshot) bool {
	return s.Root == snapshot.Root &&
		slices.Equal(s.GitRepos, snapshot.GitRepos) &&
		slices.Equal(s.Conflicts, snapshot.Conflicts)
}

type MountDaemon interface {
	Snapshot(ctx context.Context) (Snapshot, error)
	HasLocalChanges(ctx context.Context, last Snapshot) (bool, error)
	Restore(ctx context.Context, snapshot Snapshot) error
	AddGitRepo(workTree string, repo GitRepo)
	RemoveGitRepo(workTree string)
	GetGitRepo(workTree string) (GitRepo, bool)
	GetMountDetails() *MountDetails
}

type WSSnapshot struct {
	JSONBaseObject
	Version    string
	UUID       string        `json:",omitzero"`
	ClonedFrom entities.Hash `json:",omitzero"`
	Time       time.Time
	Snapshot   Snapshot
	Mounts     []WSMount

	// Deprecated: use Mounts instead.
	MountDetails entities.Hash `json:",omitzero"`
}

func (s *WSSnapshot) ActiveMounts(now time.Time) []WSMount {
	return FilterActiveMounts(s.Mounts, now)
}

func (s *WSSnapshot) InactiveMounts(now time.Time) []WSMount {
	return FilterInactiveMounts(s.Mounts, now)
}

const (
	// WSSnapshotVersionV1 snapshots keep the git state of each repository inline in GitRepoSnapshot.
	WSSnapshotVersionV1                          = "0.1"
	CurrentWSSnapshotVersion                     = "0.2"
	ObjectTypeWSSnapshot     entities.ObjectType = "ws-snapshot"
)

func init() {
	objects.Factory.Register(ObjectTypeWSSnapshot, func() Object {
		return new(WSSnapshot)
	})
}

func (s *WSSnapshot) EncodeBytes() ([]byte, error) {
	s.Hash = Hash{}
	return ObjectJSONEncodeBytes(s, ObjectTypeWSSnapshot)
}

func (s *WSSnapshot) Encode() error {
	return ObjectJSONEncode(s, ObjectTypeWSSnapshot)
}

func (s *WSSnapshot) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(s, ObjectTypeWSSnapshot, hash, content)
}

func (s *WSSnapshot) IsV1() bool {
	return s.Version == WSSnapshotVersionV1
}

func (s *WSSnapshot) Links() []Hash {
	links := make([]Hash, 0, 3+len(s.Mounts)+2*len(s.Snapshot.GitRepos))

	if !s.MountDetails.IsZero() {
		links = append(links, s.MountDetails)
	}
	for _, m := range s.Mounts {
		if !m.MountDetails.IsZero() && m.MountDetails != s.MountDetails {
			links = append(links, m.MountDetails)
		}
	}
	if !s.ClonedFrom.IsZero() {
		links = append(links, s.ClonedFrom)
	}

	links = append(links, s.Snapshot.Root)

	for _, g := range s.Snapshot.GitRepos {
		links = append(links, g.WorkDirHash)
		if !g.GitSnap.IsZero() {
			links = append(links, g.GitSnap)
		} else {
			// Snapshot created before GitSnap existed: the git state is inline.
			links = append(links, g.PacksHash, g.GitDirHash, g.IndexHash)
		}
	}

	return links
}

type IndexSnapEntry struct {
	Name string
	Hash entities.Hash
	Size int64
	Mode uint32
}

type IndexSnapObject struct {
	JSONBaseObject
	Version string
	Entries []IndexSnapEntry
}

var (
	EmptyIndexSnapObject = &IndexSnapObject{
		Version: CurrentIndexSnapObjectVersion,
	}
	EmptyIndexSnapContent []byte
)

func init() {
	var err error
	EmptyIndexSnapContent, err = EmptyIndexSnapObject.EncodeBytes()
	if err != nil {
		panic(err)
	}
}

const (
	CurrentIndexSnapObjectVersion                     = "0.1"
	ObjectTypeIndexSnapObject     entities.ObjectType = "index-snap-object"
)

func init() {
	objects.Factory.Register(ObjectTypeIndexSnapObject, func() Object {
		return new(IndexSnapObject)
	})
}

func (s *IndexSnapObject) EncodeBytes() ([]byte, error) {
	s.Hash = Hash{}
	return ObjectJSONEncodeBytes(s, ObjectTypeIndexSnapObject)
}

func (s *IndexSnapObject) Encode() error {
	return ObjectJSONEncode(s, ObjectTypeIndexSnapObject)
}

func (s *IndexSnapObject) Decode(hash Hash, content []byte) error {
	return ObjectJSONDecode(s, ObjectTypeIndexSnapObject, hash, content)
}

func (s *IndexSnapObject) Links() []Hash {
	result := make([]Hash, len(s.Entries))
	for i, e := range s.Entries {
		result[i] = e.Hash
	}
	return result
}
