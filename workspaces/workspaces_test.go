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

package workspaces

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

type fakeCASStore struct {
	entities.CASStore
	mu      sync.Mutex
	objects map[entities.Hash][]byte
	refs    map[string]entities.Hash
}

func newFakeCASStore() *fakeCASStore {
	return &fakeCASStore{
		objects: make(map[entities.Hash][]byte),
		refs:    make(map[string]entities.Hash),
	}
}

func (f *fakeCASStore) PutObject(_ context.Context, hash entities.Hash, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[hash] = append([]byte(nil), data...)
	return nil
}

func (f *fakeCASStore) GetObject(_ context.Context, hash entities.Hash) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.objects[hash]; ok {
		return b, nil
	}
	return nil, entities.NotExistErrf("object %s not found", hash)
}

func (f *fakeCASStore) GetRefs(_ context.Context, _ string, _ string, refs []string) ([]entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]entities.Hash, len(refs))
	for i, r := range refs {
		out[i] = f.refs[r]
	}
	return out, nil
}

func (f *fakeCASStore) SearchRefs(_ context.Context, _ string, _ string, prefix string, _ int) ([]entities.ProjectRefHash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []entities.ProjectRefHash
	for r, h := range f.refs {
		if !h.IsZero() && strings.HasPrefix(r, prefix) {
			out = append(out, entities.ProjectRefHash{Ref: r, Hash: h})
		}
	}
	return out, nil
}

func (f *fakeCASStore) xchgRef(ref string, hash, prevHash entities.Hash) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.refs[ref]
	if cur != prevHash {
		return &entities.ErrRefMismatch{
			Ref:     ref,
			Current: prevHash,
			Actual:  cur,
		}
	}
	if hash.IsZero() {
		delete(f.refs, ref)
	} else {
		f.refs[ref] = hash
	}
	return nil
}

type fakeMountDaemon struct {
	snap          binding.Snapshot
	mountDetails  *binding.MountDetails
	repos         map[string]binding.GitRepo
	snapshotCalls int
	changeChecks  int
	forceChanged  bool
}

func (d *fakeMountDaemon) Snapshot(_ context.Context) (binding.Snapshot, error) {
	d.snapshotCalls++
	return d.snap, nil
}

func (d *fakeMountDaemon) HasLocalChanges(_ context.Context, last binding.Snapshot) (bool, error) {
	d.changeChecks++
	if d.forceChanged {
		return true, nil
	}
	return !d.snap.Equals(last), nil
}

func (d *fakeMountDaemon) Restore(_ context.Context, snap binding.Snapshot) error {
	d.snap = snap
	return nil
}

func (d *fakeMountDaemon) GetMountDetails() *binding.MountDetails {
	return d.mountDetails
}

func (d *fakeMountDaemon) AddGitRepo(workDir string, repo binding.GitRepo) {
	if d.repos == nil {
		d.repos = make(map[string]binding.GitRepo)
	}
	d.repos[workDir] = repo
}

func (d *fakeMountDaemon) GetGitRepo(workDir string) (binding.GitRepo, bool) {
	r, ok := d.repos[workDir]
	return r, ok
}

func (d *fakeMountDaemon) RemoveGitRepo(workDir string) {
	delete(d.repos, workDir)
}

type fakeCASFS struct {
	bindcas.CASFS
}

func (fakeCASFS) SetExcluded(_ string, _ bool) error {
	return nil
}

func newTestWorkspaces() (*Workspaces, *fakeCASStore) {
	store := newFakeCASStore()
	ws := &Workspaces{
		User:  "testuser",
		Store: store,
	}
	ws.XchgRef = func(_ context.Context, wsName string, hash, prevHash entities.Hash) error {
		return store.xchgRef(ws.wsRef(wsName), hash, prevHash)
	}
	return ws, store
}

func TestWorkspaceMountsLifecycleAndClone(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	mountDir := t.TempDir()
	mdHash := entities.NewHash("1111111111111111111111111111111111111111")
	md := &binding.MountDetails{HostName: "host-a"}
	md.Hash = mdHash
	daemon := &fakeMountDaemon{
		snap:         binding.Snapshot{Root: entities.EmptyDirHash},
		mountDetails: md,
	}

	active := NewActive("ws1", mountDir, nil, ws, daemon, fakeCASFS{})
	require.NotEmpty(active.UUID)

	// Initial sync creates the workspace snapshot with UUID and mount entry.
	require.NoError(active.initSync(ctx))

	remoteSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(active.UUID, remoteSnap.UUID)
	require.Len(remoteSnap.Mounts, 1)
	require.Equal("host-a", remoteSnap.Mounts[0].Host)
	require.Equal(mountDir, remoteSnap.Mounts[0].Path)
	require.Equal(mdHash, remoteSnap.Mounts[0].MountDetails)
	require.False(remoteSnap.Mounts[0].LastChange.IsZero())
	require.False(remoteSnap.Mounts[0].LastSync.IsZero())

	initialHash := remoteSnap.Hash

	// Immediate doSync with no changes does NOT push a new snapshot (since < 10m elapsed).
	require.NoError(active.doSync(ctx))
	remoteAfterIdle, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(initialHash, remoteAfterIdle.Hash)

	// Simulate LastSync older than WSMountSyncInterval (10m) while idle:
	// doSync should push an updated LastSync while preserving LastChange.
	oldChangeTime := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	oldSyncTime := time.Now().Add(-11 * time.Minute).Truncate(time.Second)
	agedSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		UUID:    active.UUID,
		Time:    oldChangeTime,
		Mounts: []binding.WSMount{
			{
				MountDetails: mdHash,
				Host:         "host-a",
				Path:         mountDir,
				LastChange:   oldChangeTime,
				LastSync:     oldSyncTime,
			},
		},
		Snapshot: daemon.snap,
	}
	require.NoError(active.PutWSSnapshot(ctx, agedSnap, initialHash))
	require.NoError(active.doSync(ctx))

	refreshedSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.NotEqual(agedSnap.Hash, refreshedSnap.Hash)
	require.Len(refreshedSnap.Mounts, 1)
	require.True(oldChangeTime.Equal(refreshedSnap.Mounts[0].LastChange))
	require.True(refreshedSnap.Mounts[0].LastSync.After(oldSyncTime))

	// Local change updates both LastChange and LastSync.
	daemon.snap = binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	require.NoError(active.doSync(ctx))
	changedSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Len(changedSnap.Mounts, 1)
	require.True(changedSnap.Mounts[0].LastChange.After(oldChangeTime))
	require.True(changedSnap.Mounts[0].LastChange.Equal(changedSnap.Mounts[0].LastSync))

	// Cloning a workspace generates a new UUID, records ClonedFrom, and clears Mounts.
	require.True(changedSnap.ClonedFrom.IsZero())
	require.NoError(ws.Clone(ctx, "ws1", "ws2"))
	clonedSnap, err := ws.FetchWSSnapshot(ctx, "ws2")
	require.NoError(err)
	require.NotEmpty(clonedSnap.UUID)
	require.NotEqual(changedSnap.UUID, clonedSnap.UUID)
	require.Equal(changedSnap.Hash, clonedSnap.ClonedFrom)
	require.Empty(clonedSnap.Mounts)
	require.Equal(changedSnap.Snapshot, clonedSnap.Snapshot)

	// Mounting, editing, heartbeating, and unmounting the cloned workspace preserves ClonedFrom.
	activeClone, daemonClone := newTestMount(t, ws, "ws2", "host-clone", "cccccccccccccccccccccccccccccccccccccccc", clonedSnap.Snapshot, clonedSnap)
	require.Equal(changedSnap.Hash, activeClone.ClonedFrom)
	require.Equal(changedSnap.Hash, activeClone.GetStatus().ClonedFrom)
	// First doSync registers mount heartbeat without content edits.
	require.NoError(activeClone.doSync(ctx))
	afterCloneAttach, err := ws.FetchWSSnapshot(ctx, "ws2")
	require.NoError(err)
	require.Equal(changedSnap.Hash, afterCloneAttach.ClonedFrom)
	// Local edit on cloned workspace preserves ClonedFrom.
	daemonClone.snap = binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}
	require.NoError(activeClone.doSync(ctx))
	afterCloneEdit, err := ws.FetchWSSnapshot(ctx, "ws2")
	require.NoError(err)
	require.Equal(changedSnap.Hash, afterCloneEdit.ClonedFrom)
	// Unmounting the cloned workspace preserves ClonedFrom.
	activeClone.Stop(binding.WSMountInactiveReasonUser)
	afterCloneStop, err := ws.FetchWSSnapshot(ctx, "ws2")
	require.NoError(err)
	require.Equal(changedSnap.Hash, afterCloneStop.ClonedFrom)

	// Removing ws1 while it has an active mount fails unless forced.
	err = ws.Remove(ctx, "ws1", entities.ZeroHash, false)
	require.ErrorIs(err, ErrWorkspaceHasActiveMounts)

	// Stopping the active mount marks its mount entry inactive (kept in Mounts), allowing removal.
	active.Stop(binding.WSMountInactiveReasonUser)
	unmountedSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Len(unmountedSnap.Mounts, 1)
	require.Equal(binding.WSMountStatusInactive, unmountedSnap.Mounts[0].Status)
	require.Equal(binding.WSMountInactiveReasonUser, unmountedSnap.Mounts[0].InactiveReason)
	require.False(unmountedSnap.Mounts[0].InactiveTime.IsZero())
	require.Empty(unmountedSnap.ActiveMounts(time.Now()))

	require.NoError(ws.Remove(ctx, "ws1", entities.ZeroHash, false))
	_, err = ws.SnapshotHash(ctx, "ws1")
	require.True(entities.IsNotExist(err))
}

func TestWorkspaceUUIDMismatchBlocksUpdate(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	mountDir := t.TempDir()
	mdHash := entities.NewHash("1111111111111111111111111111111111111111")
	md := &binding.MountDetails{HostName: "host-a"}
	md.Hash = mdHash
	daemon := &fakeMountDaemon{
		snap:         binding.Snapshot{Root: entities.EmptyDirHash},
		mountDetails: md,
	}

	active := NewActive("ws1", mountDir, nil, ws, daemon, fakeCASFS{})
	require.NoError(active.initSync(ctx))

	// Replace ws1 on remote with a new workspace that has a different UUID.
	otherSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "different-uuid",
		Time:     time.Now(),
		Snapshot: daemon.snap,
	}
	curHash, err := ws.SnapshotHash(ctx, "ws1")
	require.NoError(err)
	require.NoError(ws.PutWSSnapshot(ctx, "ws1", otherSnap, curHash))

	// Both doSync and PutWSSnapshot from the old mount must fail with ErrWorkspaceUUIDMismatch.
	err = active.doSync(ctx)
	require.ErrorIs(err, ErrWorkspaceUUIDMismatch)

	attemptSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     active.UUID,
		Time:     time.Now(),
		Snapshot: daemon.snap,
	}
	err = active.PutWSSnapshot(ctx, attemptSnap, otherSnap.Hash)
	require.ErrorIs(err, ErrWorkspaceUUIDMismatch)

	// Remote snapshot remains untouched.
	remoteSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal("different-uuid", remoteSnap.UUID)
	require.Equal(otherSnap.Hash, remoteSnap.Hash)
}

func TestWorkspaceRemoveStaleMountAndForce(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	staleTime := time.Now().Add(-(binding.WSMountStaleTimeout + time.Minute))
	staleSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		UUID:    "ws-stale-uuid",
		Time:    staleTime,
		Mounts: []binding.WSMount{
			{
				Host:       "dead-host",
				Path:       "/mnt/dead",
				LastChange: staleTime,
				LastSync:   staleTime,
			},
		},
		Snapshot: binding.Snapshot{Root: entities.EmptyDirHash},
	}
	require.NoError(ws.PutWSSnapshot(ctx, "stale-ws", staleSnap, entities.ZeroHash))

	// Stale mount (> 30m since LastSync) does not block removal.
	require.NoError(ws.Remove(ctx, "stale-ws", entities.ZeroHash, false))

	// Active mount blocks normal removal, but succeeds with force=true.
	now := time.Now()
	activeSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		UUID:    "ws-active-uuid",
		Time:    now,
		Mounts: []binding.WSMount{
			{
				Host:       "live-host",
				Path:       "/mnt/live",
				LastChange: now,
				LastSync:   now,
			},
		},
		Snapshot: binding.Snapshot{Root: entities.EmptyDirHash},
	}
	require.NoError(ws.PutWSSnapshot(ctx, "live-ws", activeSnap, entities.ZeroHash))
	require.ErrorIs(ws.Remove(ctx, "live-ws", entities.ZeroHash, false), ErrWorkspaceHasActiveMounts)
	require.NoError(ws.Remove(ctx, "live-ws", entities.ZeroHash, true))
}

func TestWorkspaceRemoveMissingSnapshotObject(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, store := newTestWorkspaces()
	danglingHash := entities.NewHash("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	store.mu.Lock()
	store.refs[ws.wsRef("dangling-ws")] = danglingHash
	store.refs[ws.wsRef("dangling-uuid-ws")] = danglingHash
	store.mu.Unlock()

	// Without force, missing snapshot object must return an error instead of
	// silently succeeding while leaving the ref behind.
	err := ws.Remove(ctx, "dangling-ws", entities.ZeroHash, false)
	require.Error(err)
	require.True(entities.IsNotExist(err))
	h, err := ws.SnapshotHash(ctx, "dangling-ws")
	require.NoError(err)
	require.Equal(danglingHash, h)

	// Force removal deletes the dangling ref.
	require.NoError(ws.Remove(ctx, "dangling-ws", entities.ZeroHash, true))
	_, err = ws.SnapshotHash(ctx, "dangling-ws")
	require.True(entities.IsNotExist(err))

	// Force removal with expectedUUID also deletes a dangling ref whose snapshot object is missing.
	require.NoError(ws.RemoveWithUUID(ctx, "dangling-uuid-ws", "uuid-1", entities.ZeroHash, true))
	_, err = ws.SnapshotHash(ctx, "dangling-uuid-ws")
	require.True(entities.IsNotExist(err))
}

func TestWorkspaceRemoveWithUUID(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	newSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "uuid-new",
		Time:     time.Now(),
		Snapshot: binding.Snapshot{Root: entities.EmptyDirHash},
	}
	require.NoError(ws.PutWSSnapshot(ctx, "ws1", newSnap, entities.ZeroHash))

	// Mismatched UUID blocks removal even with force=true so stale mounts cannot delete a recreated workspace.
	require.ErrorIs(ws.RemoveWithUUID(ctx, "ws1", "uuid-old", entities.ZeroHash, false), ErrWorkspaceUUIDMismatch)
	require.ErrorIs(ws.RemoveWithUUID(ctx, "ws1", "uuid-old", entities.ZeroHash, true), ErrWorkspaceUUIDMismatch)

	// Remote workspace remains intact.
	h, err := ws.SnapshotHash(ctx, "ws1")
	require.NoError(err)
	require.Equal(newSnap.Hash, h)

	// Matching UUID removes the workspace.
	require.NoError(ws.RemoveWithUUID(ctx, "ws1", "uuid-new", entities.ZeroHash, false))
	_, err = ws.SnapshotHash(ctx, "ws1")
	require.True(entities.IsNotExist(err))

	// Legacy workspace without UUID can still be removed when expectedUUID is set.
	legacySnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		Time:     time.Now(),
		Snapshot: binding.Snapshot{Root: entities.EmptyDirHash},
	}
	require.NoError(ws.PutWSSnapshot(ctx, "legacy-ws", legacySnap, entities.ZeroHash))
	require.NoError(ws.RemoveWithUUID(ctx, "legacy-ws", "uuid-any", entities.ZeroHash, false))
	_, err = ws.SnapshotHash(ctx, "legacy-ws")
	require.True(entities.IsNotExist(err))
}

func newTestMount(t *testing.T, ws *Workspaces, wsName, host, mdHex string, snap binding.Snapshot, existing *binding.WSSnapshot) (*ActiveWS, *fakeMountDaemon) {
	t.Helper()
	md := &binding.MountDetails{HostName: host}
	md.Hash = entities.NewHash(mdHex)
	daemon := &fakeMountDaemon{
		snap:         snap,
		mountDetails: md,
	}
	active := NewActive(wsName, t.TempDir(), existing, ws, daemon, fakeCASFS{})
	return active, daemon
}

func findMountEntry(mounts []binding.WSMount, host string) (binding.WSMount, bool) {
	for _, m := range mounts {
		if m.Host == host {
			return m, true
		}
	}
	return binding.WSMount{}, false
}

func TestWorkspaceMetadataOnlyRemoteUpdateDoesNotWedgeLocalEdits(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	activeA, daemonA := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(activeA.initSync(ctx))

	// 1. Another mount B attaches (metadata-only remote update) while mount A has local edits.
	remoteSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	attachSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     remoteSnap.UUID,
		Time:     remoteSnap.Time,
		Snapshot: remoteSnap.Snapshot,
	}
	activeB, daemonB := newTestMount(t, ws, "ws1", "host-b", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", snap1, attachSnap)
	attachSnap.Mounts = activeB.UpsertMount(remoteSnap.Mounts, time.Now(), false)
	require.NoError(activeB.PutWSSnapshot(ctx, attachSnap, remoteSnap.Hash))

	entryBAttached, ok := findMountEntry(attachSnap.Mounts, "host-b")
	require.True(ok)
	require.True(entryBAttached.LastChange.IsZero(), "passive attach must leave LastChange zero")
	mostRecent, ok := binding.MostRecentMount(attachSnap.Mounts)
	require.True(ok)
	require.Equal("host-a", mostRecent.Host)

	snapA1 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	daemonA.snap = snapA1
	require.NoError(activeA.doSync(ctx))

	afterAttach, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snapA1, afterAttach.Snapshot)
	require.Len(afterAttach.Mounts, 2)
	_, ok = findMountEntry(afterAttach.Mounts, "host-b")
	require.True(ok)

	// Sync mount B to snapA1.
	require.NoError(activeB.doSync(ctx))
	require.Equal(snapA1, daemonB.snap)

	// 2. Mount B pushes a 10m heartbeat (metadata-only remote update) while mount A has local edits.
	oldSync := time.Now().Add(-11 * time.Minute).Truncate(time.Second)
	agedSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     afterAttach.UUID,
		Time:     afterAttach.Time,
		Snapshot: snapA1,
		Mounts:   make([]binding.WSMount, len(afterAttach.Mounts)),
	}
	copy(agedSnap.Mounts, afterAttach.Mounts)
	for i := range agedSnap.Mounts {
		if agedSnap.Mounts[i].Host == "host-b" {
			agedSnap.Mounts[i].LastSync = oldSync
		}
	}
	require.NoError(activeB.PutWSSnapshot(ctx, agedSnap, afterAttach.Hash))
	require.NoError(activeB.doSync(ctx))

	afterHeartbeatB, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	entryBHeartbeat, ok := findMountEntry(afterHeartbeatB.Mounts, "host-b")
	require.True(ok)
	require.True(entryBHeartbeat.LastSync.After(oldSync))
	require.True(entryBHeartbeat.LastChange.IsZero(), "heartbeat on passive mount must keep LastChange zero")

	snapA2 := binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}
	daemonA.snap = snapA2
	require.NoError(activeA.doSync(ctx))

	afterEdit2, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snapA2, afterEdit2.Snapshot)
	entryBAfterA2, ok := findMountEntry(afterEdit2.Mounts, "host-b")
	require.True(ok)
	require.True(entryBAfterA2.LastSync.Equal(entryBHeartbeat.LastSync))

	// Sync mount B to snapA2, then unmount B (metadata-only remote update) while mount A has local edits.
	require.NoError(activeB.doSync(ctx))
	activeB.Stop(binding.WSMountInactiveReasonReboot)

	snapA3 := binding.Snapshot{Root: entities.NewHash("4444444444444444444444444444444444444444")}
	daemonA.snap = snapA3
	require.NoError(activeA.doSync(ctx))

	afterUnmountB, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snapA3, afterUnmountB.Snapshot)
	require.Len(afterUnmountB.Mounts, 2)
	entryA, ok := findMountEntry(afterUnmountB.Mounts, "host-a")
	require.True(ok)
	require.Equal(binding.WSMountStatusActive, entryA.Status)
	entryB, ok := findMountEntry(afterUnmountB.Mounts, "host-b")
	require.True(ok)
	require.Equal(binding.WSMountStatusInactive, entryB.Status)
	require.Equal(binding.WSMountInactiveReasonReboot, entryB.InactiveReason)
	require.False(entryB.InactiveTime.IsZero())
	activeMounts := afterUnmountB.ActiveMounts(time.Now())
	require.Len(activeMounts, 1)
	require.Equal("host-a", activeMounts[0].Host)
}

func TestWorkspaceDivergedMountRefreshesLastSync(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	activeA, daemonA := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(activeA.initSync(ctx))

	snap1Remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)

	// Attach mount B on snap1.
	attachSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     snap1Remote.UUID,
		Time:     snap1Remote.Time,
		Snapshot: snap1,
	}
	activeB, daemonB := newTestMount(t, ws, "ws1", "host-b", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", snap1, attachSnap)
	attachSnap.Mounts = activeB.UpsertMount(snap1Remote.Mounts, time.Now(), false)
	require.NoError(activeB.PutWSSnapshot(ctx, attachSnap, snap1Remote.Hash))
	// Sync mount A so both start clean on snap1 (metadata-only update refreshes status without pushing).
	require.NoError(activeA.doSync(ctx))
	snap1Hash := activeA.GetStatus().LastSnapshot
	require.Equal(attachSnap.Hash, snap1Hash)
	require.Len(activeA.GetStatus().Mounts, 2)

	// Mount B pushes snap2 with an aged LastSync (> 10m) for mount A, then B unmounts.
	oldChangeA := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	oldSyncA := time.Now().Add(-11 * time.Minute).Truncate(time.Second)
	remoteChangeTime := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	remoteSnap2 := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     activeA.UUID,
		Time:     remoteChangeTime,
		Snapshot: snap2,
		Mounts: []binding.WSMount{
			{
				MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
				Host:         "host-a",
				Path:         activeA.Path,
				LastChange:   oldChangeA,
				LastSync:     oldSyncA,
			},
			{
				MountDetails: entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
				Host:         "host-b",
				Path:         activeB.Path,
				LastChange:   remoteChangeTime,
				LastSync:     remoteChangeTime,
			},
		},
	}
	daemonB.snap = snap2
	require.NoError(activeB.PutWSSnapshot(ctx, remoteSnap2, attachSnap.Hash))

	// Mount A makes a conflicting local edit (diverged from snap2).
	snapA := binding.Snapshot{Root: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}
	daemonA.snap = snapA

	err = activeA.doSync(ctx)
	require.ErrorContains(err, "both local and remote have changed")

	// Remote snapshot content and Time must remain snap2, while mount A's LastSync is refreshed.
	afterDiverged1, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snap2, afterDiverged1.Snapshot)
	require.True(remoteChangeTime.Equal(afterDiverged1.Time))
	entryA, ok := findMountEntry(afterDiverged1.Mounts, "host-a")
	require.True(ok)
	require.True(oldChangeA.Equal(entryA.LastChange))
	require.True(entryA.LastSync.After(oldSyncA))

	// Local status preserves the divergence error and lastLocal hash while exposing refreshed Mounts.
	statusA := activeA.GetStatus()
	require.Contains(statusA.LastSyncError, "both local and remote have changed")
	require.Equal(snap1Hash, statusA.LastSnapshot)
	statusEntryA, ok := findMountEntry(statusA.Mounts, "host-a")
	require.True(ok)
	require.True(statusEntryA.LastSync.Equal(entryA.LastSync))

	// A second tick while still diverged must stay diverged, must NOT clobber snap2, and must NOT re-push.
	err = activeA.doSync(ctx)
	require.ErrorContains(err, "both local and remote have changed")
	afterDiverged2, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(afterDiverged1.Hash, afterDiverged2.Hash)
	require.Equal(snap2, afterDiverged2.Snapshot)

	// Even after mount B pushes snap3 and unmounts, mount A stays active and blocks ws.Remove without -f.
	snap3 := binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}
	daemonB.snap = snap3
	require.NoError(activeB.doSync(ctx))
	activeB.Stop(binding.WSMountInactiveReasonUser)

	require.ErrorIs(ws.Remove(ctx, "ws1", entities.ZeroHash, false), ErrWorkspaceHasActiveMounts)

	// If mount A later reverts local edits back to snap1, it cleanly restores snap3 and recovers.
	daemonA.snap = snap1
	require.NoError(activeA.doSync(ctx))
	require.Equal(snap3, daemonA.snap)
	require.Empty(activeA.GetStatus().LastSyncError)
}

func TestWorkspaceDivergedPendingHeartbeatRetry(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, store := newTestWorkspaces()
	var failOnce bool
	var outboxHash entities.Hash
	ws.XchgRef = func(_ context.Context, wsName string, hash, prevHash entities.Hash) error {
		ref := ws.wsRef(wsName)
		if failOnce {
			failOnce = false
			// Simulate cacheman outbox: ref overlay returns hash locally even though RPC failed transiently.
			outboxHash = hash
			return errors.New("transient network error")
		}
		if !outboxHash.IsZero() && hash == outboxHash {
			outboxHash = entities.ZeroHash
		}
		return store.xchgRef(ref, hash, prevHash)
	}
	origStore := store
	overlayStore := &outboxOverlayStore{
		fakeCASStore: origStore,
		wsRef:        ws.wsRef("ws1"),
		outboxHash:   &outboxHash,
	}
	ws.Store = overlayStore

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	activeA, daemonA := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(activeA.initSync(ctx))

	curHash, err := ws.SnapshotHash(ctx, "ws1")
	require.NoError(err)

	// Remote moves to snap2 while mount A's LastSync is > 10m old.
	oldSync := time.Now().Add(-11 * time.Minute).Truncate(time.Second)
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	remoteSnap2 := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     activeA.UUID,
		Time:     time.Now().Add(-5 * time.Minute).Truncate(time.Second),
		Snapshot: snap2,
		Mounts: []binding.WSMount{
			{
				MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
				Host:         "host-a",
				Path:         activeA.Path,
				LastChange:   oldSync,
				LastSync:     oldSync,
			},
		},
	}
	require.NoError(ws.PutWSSnapshot(ctx, "ws1", remoteSnap2, curHash))

	// Local diverges and heartbeat hits a transient failure (leaving entry in outbox).
	snapA := binding.Snapshot{Root: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}
	daemonA.snap = snapA
	failOnce = true

	err = activeA.doSync(ctx)
	require.ErrorContains(err, "both local and remote have changed")
	require.False(outboxHash.IsZero())

	// Next tick retries and flushes the pending heartbeat to the server without clobbering snap2.
	err = activeA.doSync(ctx)
	require.ErrorContains(err, "both local and remote have changed")
	require.True(outboxHash.IsZero())

	confirmed, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snap2, confirmed.Snapshot)
	entryA, ok := findMountEntry(confirmed.Mounts, "host-a")
	require.True(ok)
	require.True(entryA.LastSync.After(oldSync))
}

type outboxOverlayStore struct {
	*fakeCASStore
	wsRef      string
	outboxHash *entities.Hash
}

func (s *outboxOverlayStore) GetRefs(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error) {
	out, err := s.fakeCASStore.GetRefs(ctx, server, project, refs)
	if err != nil {
		return nil, err
	}
	if !s.outboxHash.IsZero() {
		for i, r := range refs {
			if r == s.wsRef {
				out[i] = *s.outboxHash
			}
		}
	}
	return out, nil
}

func TestWorkspaceRestoreRefreshesStaleMountSync(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	activeA, daemonA := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(activeA.initSync(ctx))

	curHash, err := ws.SnapshotHash(ctx, "ws1")
	require.NoError(err)

	oldChange := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	oldSync := time.Now().Add(-11 * time.Minute).Truncate(time.Second)
	remoteTime := time.Now().Add(-1 * time.Minute).Truncate(time.Second)
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	remoteSnap2 := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     activeA.UUID,
		Time:     remoteTime,
		Snapshot: snap2,
		Mounts: []binding.WSMount{
			{
				MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
				Host:         "host-a",
				Path:         activeA.Path,
				LastChange:   oldChange,
				LastSync:     oldSync,
			},
		},
	}
	require.NoError(ws.PutWSSnapshot(ctx, "ws1", remoteSnap2, curHash))

	// Idle mount A restores snap2 and refreshes its stale LastSync in the same sync.
	require.NoError(activeA.doSync(ctx))
	require.Equal(snap2, daemonA.snap)

	afterRestore, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snap2, afterRestore.Snapshot)
	require.True(remoteTime.Equal(afterRestore.Time))
	entryA, ok := findMountEntry(afterRestore.Mounts, "host-a")
	require.True(ok)
	require.True(oldChange.Equal(entryA.LastChange))
	require.True(entryA.LastSync.After(oldSync))
}

func TestWorkspaceInactiveMountRetentionRemountAndStaleTransition(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	activeA1, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(activeA1.initSync(ctx))

	// Unmount A1 for reboot; entry stays in Mounts as inactive with reason "reboot".
	activeA1.Stop(binding.WSMountInactiveReasonReboot)
	afterStop1, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Len(afterStop1.Mounts, 1)
	require.Equal(binding.WSMountStatusInactive, afterStop1.Mounts[0].Status)
	require.Equal(binding.WSMountInactiveReasonReboot, afterStop1.Mounts[0].InactiveReason)
	require.False(afterStop1.Mounts[0].InactiveTime.IsZero())
	require.Empty(afterStop1.ActiveMounts(time.Now()))

	// Calling Stop again with the same reason is idempotent (no new snapshot).
	activeA1.Stop(binding.WSMountInactiveReasonReboot)
	afterStopAgain, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(afterStop1.Hash, afterStopAgain.Hash)

	// Remounting the same (Host, Path) with a new MountDetails hash replaces/reactivates the entry in place.
	mdA2 := &binding.MountDetails{HostName: "host-a"}
	mdA2.Hash = entities.NewHash("cccccccccccccccccccccccccccccccccccccccc")
	daemonA2 := &fakeMountDaemon{snap: snap1, mountDetails: mdA2}
	remountSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     afterStop1.UUID,
		Time:     afterStop1.Time,
		Snapshot: snap1,
	}
	activeA2 := NewActive("ws1", activeA1.Path, remountSnap, ws, daemonA2, fakeCASFS{})
	remountSnap.Mounts = activeA2.UpsertMount(afterStop1.Mounts, time.Now(), false)
	require.NoError(activeA2.PutWSSnapshot(ctx, remountSnap, afterStop1.Hash))

	afterRemount, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Len(afterRemount.Mounts, 1, "remounting the same host:path must deduplicate in place")
	require.Equal(mdA2.Hash, afterRemount.Mounts[0].MountDetails)
	require.Equal(binding.WSMountStatusActive, afterRemount.Mounts[0].Status)
	require.Empty(afterRemount.Mounts[0].InactiveReason)
	require.True(afterRemount.Mounts[0].InactiveTime.IsZero())
	require.True(afterRemount.Mounts[0].LastChange.IsZero())

	// A delayed Stop from the old mount instance A1 must NOT mark the newer active mount A2 inactive.
	activeA1.Stop(binding.WSMountInactiveReasonShutdown)
	afterStaleStop, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(afterRemount.Hash, afterStaleStop.Hash)
	require.Equal(binding.WSMountStatusActive, afterStaleStop.Mounts[0].Status)

	// Simulate host-c going stale (>30m since LastSync) alongside host-a.
	mountDirC := t.TempDir()
	staleSync := time.Now().Add(-(binding.WSMountStaleTimeout + 5*time.Minute)).Truncate(time.Second)
	withStale := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     afterRemount.UUID,
		Time:     afterRemount.Time,
		Snapshot: snap1,
		Mounts: append(afterRemount.Mounts, binding.WSMount{
			MountDetails: entities.NewHash("dddddddddddddddddddddddddddddddddddddddd"),
			Host:         "host-c",
			Path:         mountDirC,
			Status:       binding.WSMountStatusActive,
			LastChange:   staleSync,
			LastSync:     staleSync,
		}),
	}
	require.NoError(ws.PutWSSnapshot(ctx, "ws1", withStale, afterRemount.Hash))

	// When host-a pushes a change, host-c is preserved and transitioned to inactive with reason "stale".
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	daemonA2.snap = snap2
	require.NoError(activeA2.doSync(ctx))

	afterStaleTransition, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Len(afterStaleTransition.Mounts, 2)
	entryC, ok := findMountEntry(afterStaleTransition.Mounts, "host-c")
	require.True(ok)
	require.Equal(binding.WSMountStatusInactive, entryC.Status)
	require.Equal(binding.WSMountInactiveReasonStale, entryC.InactiveReason)
	require.True(staleSync.Add(binding.WSMountStaleTimeout).Equal(entryC.InactiveTime))

	// If host-c comes back online (same MountDetails), its next sync reactivates it while preserving LastChange.
	mdC := &binding.MountDetails{HostName: "host-c"}
	mdC.Hash = entities.NewHash("dddddddddddddddddddddddddddddddddddddddd")
	daemonC := &fakeMountDaemon{snap: snap1, mountDetails: mdC}
	activeC := NewActive("ws1", mountDirC, withStale, ws, daemonC, fakeCASFS{})
	require.NoError(activeC.doSync(ctx))

	afterCRecover, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	entryC, ok = findMountEntry(afterCRecover.Mounts, "host-c")
	require.True(ok)
	require.Equal(binding.WSMountStatusActive, entryC.Status)
	require.Empty(entryC.InactiveReason)
	require.True(entryC.InactiveTime.IsZero())
	require.True(staleSync.Equal(entryC.LastChange))
	require.True(entryC.LastSync.After(staleSync))

	// Unmounting host-a with empty reason defaults to "shutdown".
	activeA2.Stop("")
	afterDefaultStop, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	entryA, ok := findMountEntry(afterDefaultStop.Mounts, "host-a")
	require.True(ok)
	require.Equal(binding.WSMountStatusInactive, entryA.Status)
	require.Equal(binding.WSMountInactiveReasonShutdown, entryA.InactiveReason)
}

type blockingRefStore struct {
	*fakeCASStore
	getRefs   func(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error)
	getObject func(ctx context.Context, hash entities.Hash) ([]byte, error)
}

func (s *blockingRefStore) GetRefs(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error) {
	if s.getRefs != nil {
		return s.getRefs(ctx, server, project, refs)
	}
	return s.fakeCASStore.GetRefs(ctx, server, project, refs)
}

func (s *blockingRefStore) GetObject(ctx context.Context, hash entities.Hash) ([]byte, error) {
	if s.getObject != nil {
		return s.getObject(ctx, hash)
	}
	return s.fakeCASStore.GetObject(ctx, hash)
}

func TestUnregisterMountRespectsTimeout(t *testing.T) {
	origTimeout := unregisterMountTimeout
	unregisterMountTimeout = 100 * time.Millisecond
	t.Cleanup(func() { unregisterMountTimeout = origTimeout })

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	t.Run("GetRefs honors timeout", func(t *testing.T) {
		require := require.New(t)
		ctx := context.Background()
		ws, baseStore := newTestWorkspaces()
		blocking := &blockingRefStore{fakeCASStore: baseStore}
		ws.Store = blocking

		active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
		require.NoError(active.initSync(ctx))

		var sawDeadline bool
		var gotCtxErr error
		blocking.getRefs = func(reqCtx context.Context, _, _ string, _ []string) ([]entities.Hash, error) {
			_, sawDeadline = reqCtx.Deadline()
			<-reqCtx.Done()
			gotCtxErr = reqCtx.Err()
			return nil, gotCtxErr
		}

		start := time.Now()
		active.Stop(binding.WSMountInactiveReasonUser)
		elapsed := time.Since(start)

		require.True(sawDeadline, "GetRefs must receive a context with a deadline")
		require.ErrorIs(gotCtxErr, context.DeadlineExceeded)
		require.Less(elapsed, 2*time.Second)
	})

	t.Run("XchgRef honors timeout", func(t *testing.T) {
		require := require.New(t)
		ctx := context.Background()
		ws, _ := newTestWorkspaces()

		active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
		require.NoError(active.initSync(ctx))

		var sawDeadline bool
		var gotCtxErr error
		ws.XchgRef = func(reqCtx context.Context, _ string, _, _ entities.Hash) error {
			_, sawDeadline = reqCtx.Deadline()
			<-reqCtx.Done()
			gotCtxErr = reqCtx.Err()
			return gotCtxErr
		}

		start := time.Now()
		active.Stop(binding.WSMountInactiveReasonUser)
		elapsed := time.Since(start)

		require.True(sawDeadline, "XchgRef must receive a context with a deadline")
		require.ErrorIs(gotCtxErr, context.DeadlineExceeded)
		require.Less(elapsed, 2*time.Second)
	})

	t.Run("uncached GetObject ignoring ctx still bounded by timeout", func(t *testing.T) {
		require := require.New(t)
		ctx := context.Background()
		ws, baseStore := newTestWorkspaces()
		blocking := &blockingRefStore{fakeCASStore: baseStore}
		ws.Store = blocking

		active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
		require.NoError(active.initSync(ctx))

		// Point remote ref to a hash not cached in memory on active.
		unseenHash := entities.NewHash("9999999999999999999999999999999999999999")
		releaseGetObj := make(chan struct{})
		t.Cleanup(func() { close(releaseGetObj) })

		blocking.getRefs = func(_ context.Context, _, _ string, _ []string) ([]entities.Hash, error) {
			return []entities.Hash{unseenHash}, nil
		}
		blocking.getObject = func(_ context.Context, _ entities.Hash) ([]byte, error) {
			// Simulate Provider.FetchObject ignoring ctx.
			<-releaseGetObj
			return nil, errors.New("unreachable")
		}

		start := time.Now()
		active.Stop(binding.WSMountInactiveReasonUser)
		elapsed := time.Since(start)

		require.Less(elapsed, 2*time.Second)
	})

	t.Run("Stop cancels in-flight doSync GetRefs", func(t *testing.T) {
		require := require.New(t)
		ctx := context.Background()
		ws, baseStore := newTestWorkspaces()
		blocking := &blockingRefStore{fakeCASStore: baseStore}
		ws.Store = blocking

		active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
		require.NoError(active.initSync(ctx))

		entered := make(chan struct{}, 1)
		canceled := make(chan error, 1)
		blocking.getRefs = func(reqCtx context.Context, _, _ string, _ []string) ([]entities.Hash, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-reqCtx.Done()
			select {
			case canceled <- reqCtx.Err():
			default:
			}
			return nil, reqCtx.Err()
		}

		syncCtx, syncCancel := context.WithCancel(ctx)
		defer syncCancel()
		go active.Sync(syncCtx)

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Sync to enter GetRefs")
		}

		start := time.Now()
		active.Stop(binding.WSMountInactiveReasonShutdown)
		elapsed := time.Since(start)

		require.ErrorIs(<-canceled, context.Canceled)
		require.Less(elapsed, 2*time.Second)
	})
}

func TestActiveWSStartStopNoRace(t *testing.T) {
	ctx := context.Background()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	t.Run("Start followed immediately by Stop", func(t *testing.T) {
		require := require.New(t)
		for range 20 {
			ws, _ := newTestWorkspaces()
			active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
			require.NoError(active.initSync(ctx))

			active.Start(ctx)
			active.Stop(binding.WSMountInactiveReasonUser)

			remote, err := ws.FetchWSSnapshot(ctx, "ws1")
			require.NoError(err)
			require.Empty(remote.ActiveMounts(time.Now()))
			require.Len(remote.Mounts, 1)
			require.Equal(binding.WSMountStatusInactive, remote.Mounts[0].Status)
			require.Equal(binding.WSMountInactiveReasonUser, remote.Mounts[0].InactiveReason)
		}
	})

	t.Run("concurrent Sync and Stop never races or re-activates after Stop", func(t *testing.T) {
		require := require.New(t)
		for range 20 {
			ws, _ := newTestWorkspaces()
			active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
			require.NoError(active.initSync(ctx))

			done := make(chan struct{})
			go func() {
				defer close(done)
				active.Sync(ctx)
			}()
			active.Stop(binding.WSMountInactiveReasonUser)
			<-done

			remote, err := ws.FetchWSSnapshot(ctx, "ws1")
			require.NoError(err)
			require.Empty(remote.ActiveMounts(time.Now()))
			require.Len(remote.Mounts, 1)
			require.Equal(binding.WSMountStatusInactive, remote.Mounts[0].Status)
			require.Equal(binding.WSMountInactiveReasonUser, remote.Mounts[0].InactiveReason)
		}
	})
}

func TestUnregisterMountLegacyUUIDAndRetryExhaustion(t *testing.T) {
	ctx := context.Background()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	t.Run("stamps active UUID on legacy pre-UUID snapshot", func(t *testing.T) {
		require := require.New(t)
		ws, _ := newTestWorkspaces()
		active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
		require.NotEmpty(active.UUID)

		legacyRemote := &binding.WSSnapshot{
			Version: binding.CurrentWSSnapshotVersion,
			Time:    time.Now(),
			Mounts: []binding.WSMount{
				{
					MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
					Host:         "host-a",
					Path:         active.Path,
					Status:       binding.WSMountStatusActive,
					LastSync:     time.Now(),
				},
			},
			Snapshot: snap1,
		}
		require.NoError(ws.PutWSSnapshot(ctx, "ws1", legacyRemote, entities.ZeroHash))

		active.Stop(binding.WSMountInactiveReasonUser)

		updated, err := ws.FetchWSSnapshot(ctx, "ws1")
		require.NoError(err)
		require.Equal(active.UUID, updated.UUID)
		require.Len(updated.Mounts, 1)
		require.Equal(binding.WSMountStatusInactive, updated.Mounts[0].Status)
		require.Equal(binding.WSMountInactiveReasonUser, updated.Mounts[0].InactiveReason)
	})

	t.Run("logs when all retries hit ErrRefMismatch", func(t *testing.T) {
		require := require.New(t)
		ws, _ := newTestWorkspaces()
		active, _ := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
		require.NoError(active.initSync(ctx))

		var attempts int
		ws.XchgRef = func(_ context.Context, wsName string, hash, prevHash entities.Hash) error {
			attempts++
			return &entities.ErrRefMismatch{
				Ref:     ws.wsRef(wsName),
				Current: prevHash,
				Actual:  entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
			}
		}

		var logBuf bytes.Buffer
		origWriter := log.Writer()
		log.SetOutput(&logBuf)
		t.Cleanup(func() { log.SetOutput(origWriter) })

		active.Stop(binding.WSMountInactiveReasonUser)

		require.Equal(unregisterMountRetries, attempts)
		require.Contains(logBuf.String(), "Failed to mark mount inactive for workspace ws1 after 3 attempts")
	})
}

func TestActiveWS_DoSyncSkipsSnapshotWhenDirHashesUnchanged(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	active, daemon := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(active.initSync(ctx))
	require.Equal(1, daemon.snapshotCalls)
	require.Equal(0, daemon.changeChecks)

	initialRemote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)

	// Idle sync checks dir hashes only and does NOT call Snapshot.
	require.NoError(active.doSync(ctx))
	require.Equal(1, daemon.snapshotCalls)
	require.Equal(1, daemon.changeChecks)

	// Remote update while locally idle restores without calling Snapshot.
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	remoteSnap2 := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     active.UUID,
		Time:     time.Now(),
		Mounts:   initialRemote.Mounts,
		Snapshot: snap2,
	}
	require.NoError(ws.PutWSSnapshot(ctx, "ws1", remoteSnap2, initialRemote.Hash))

	require.NoError(active.doSync(ctx))
	require.Equal(1, daemon.snapshotCalls)
	require.Equal(2, daemon.changeChecks)
	require.Equal(snap2, daemon.snap)

	// Local dir hash change triggers a full Snapshot and pushes it.
	snap3 := binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}
	daemon.snap = snap3
	require.NoError(active.doSync(ctx))
	require.Equal(2, daemon.snapshotCalls)
	require.Equal(3, daemon.changeChecks)

	afterLocalEdit, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snap3, afterLocalEdit.Snapshot)

	// If dir hashes report a change (e.g. index rewritten without staged diff)
	// and the resulting Snapshot equals lastLocal, doSync does not push.
	daemon.forceChanged = true
	require.NoError(active.doSync(ctx))
	daemon.forceChanged = false
	require.Equal(3, daemon.snapshotCalls)
	require.Equal(4, daemon.changeChecks)

	afterNoOpChange, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(afterLocalEdit.Hash, afterNoOpChange.Hash)
}

type failingSetExcludedCASFS struct {
	fakeCASFS
	fail atomic.Bool
}

func (f *failingSetExcludedCASFS) SetExcluded(_ string, _ bool) error {
	if f.fail.Load() {
		return errors.New("set excluded failed")
	}
	return nil
}

func TestActiveWS_WriteStatusAtomic(t *testing.T) {
	require := require.New(t)
	mountDir := t.TempDir()
	cas := &failingSetExcludedCASFS{}

	active := NewActive("ws-atomic", mountDir, nil, nil, nil, cas)
	snap := &binding.WSSnapshot{
		Hash: entities.NewHash("1111111111111111111111111111111111111111"),
	}
	active.statusLock.Lock()
	active.lastLocal = snap
	active.statusLock.Unlock()

	require.NoError(active.WriteStatus())

	info, err := os.Stat(filepath.Join(mountDir, wsFile))
	require.NoError(err)
	require.Equal(os.FileMode(0644), info.Mode().Perm())

	// Concurrent reads during continuous WriteStatus calls must never observe an
	// empty or partially written .abfs.ws file.
	stopWriters := make(chan struct{})
	var writerWG sync.WaitGroup
	var writeErr atomic.Value
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for {
			select {
			case <-stopWriters:
				return
			default:
				if err := active.WriteStatus(); err != nil {
					writeErr.CompareAndSwap(nil, err)
					return
				}
			}
		}
	}()

	for range 2000 {
		st, err := ReadStatus(mountDir)
		require.NoError(err)
		require.Equal("ws-atomic", st.Name)
		require.Equal(snap.Hash, st.LastSnapshot)
	}
	close(stopWriters)
	writerWG.Wait()
	require.Nil(writeErr.Load())

	// No stray temp files left behind.
	entries, err := os.ReadDir(mountDir)
	require.NoError(err)
	require.Len(entries, 1)
	require.Equal(wsFile, entries[0].Name())

	// A failed SetExcluded cleans up the temp file and leaves the existing
	// .abfs.ws file intact.
	cas.fail.Store(true)
	require.ErrorContains(active.WriteStatus(), "set excluded failed")
	entries, err = os.ReadDir(mountDir)
	require.NoError(err)
	require.Len(entries, 1)
	require.Equal(wsFile, entries[0].Name())
	st, err := ReadStatus(mountDir)
	require.NoError(err)
	require.Equal(snap.Hash, st.LastSnapshot)
}

func TestActiveWS_PendingSnapshotStatus(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	active, daemon := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(active.initSync(ctx))
	require.True(active.GetStatus().PendingSnapshot.IsZero())

	initialRemote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)

	origXchg := ws.XchgRef
	transientErr := errors.New("remote unavailable")
	var failTransient atomic.Bool
	failTransient.Store(true)
	ws.XchgRef = func(ctx context.Context, wsName string, hash, prevHash entities.Hash) error {
		if failTransient.Load() {
			return transientErr
		}
		return origXchg(ctx, wsName, hash, prevHash)
	}

	// Transient XchgRef failure keeps PendingSnapshot in status and persists it to .abfs.ws.
	daemon.snap = binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	require.ErrorIs(active.doSync(ctx), transientErr)

	status := active.GetStatus()
	require.Equal(initialRemote.Hash, status.LastSnapshot)
	require.False(status.PendingSnapshot.IsZero())
	require.NotEqual(status.LastSnapshot, status.PendingSnapshot)

	diskStatus, err := ReadStatus(active.Path)
	require.NoError(err)
	require.Equal(status.PendingSnapshot, diskStatus.PendingSnapshot)

	// Concurrent GetStatus() while retrying PutWSSnapshot must not race on wsSnap.Hash.
	stopReaders := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				_ = active.GetStatus()
			}
		}
	}()
	for range 5 {
		_ = active.doSync(ctx)
	}
	close(stopReaders)
	wg.Wait()

	// Recovery clears PendingSnapshot and advances LastSnapshot.
	failTransient.Store(false)
	require.NoError(active.doSync(ctx))
	require.True(active.GetStatus().PendingSnapshot.IsZero())

	diskStatus, err = ReadStatus(active.Path)
	require.NoError(err)
	require.True(diskStatus.PendingSnapshot.IsZero())
	require.Equal(active.GetStatus().LastSnapshot, diskStatus.LastSnapshot)

	// ErrRefMismatch clears PendingSnapshot.
	ws.XchgRef = func(ctx context.Context, wsName string, hash, prevHash entities.Hash) error {
		return &entities.ErrRefMismatch{
			Ref:     ws.wsRef(wsName),
			Current: prevHash,
			Actual:  entities.NewHash("9999999999999999999999999999999999999999"),
		}
	}
	daemon.snap = binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}
	require.Error(active.doSync(ctx))
	require.True(active.GetStatus().PendingSnapshot.IsZero())
}

func TestWorkspaces_FetchSnapshotErrorContext(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, store := newTestWorkspaces()

	// Missing workspace ref still reports workspace does not exist.
	_, err := ws.FetchWSSnapshot(ctx, "no-such-ws")
	require.Error(err)
	require.True(entities.IsNotExist(err))
	require.Contains(err.Error(), "workspace no-such-ws does not exist")

	// Ref pointing to missing snapshot object wraps workspace name and snapshot hash while preserving IsNotExist.
	missingHash := entities.NewHash("6abfa421046d4ea0b4315527d2fd22404f782d94")
	store.mu.Lock()
	store.refs[ws.wsRef("broken-ws")] = missingHash
	store.mu.Unlock()

	_, err = ws.FetchSnapshotByHash(ctx, missingHash)
	require.Error(err)
	require.True(entities.IsNotExist(err))
	require.Contains(err.Error(), missingHash.String())

	_, err = ws.FetchWSSnapshot(ctx, "broken-ws")
	require.Error(err)
	require.True(entities.IsNotExist(err))
	require.Contains(err.Error(), `"broken-ws"`)
	require.Contains(err.Error(), missingHash.String())

	// Clone reports "does not exist" when the ref is absent, but surfaces the
	// missing snapshot hash when the ref exists and its snapshot object is missing.
	err = ws.Clone(ctx, "no-such-ws", "clone-dst")
	require.ErrorContains(err, "Workspace no-such-ws does not exist.")

	err = ws.Clone(ctx, "broken-ws", "clone-dst")
	require.Error(err)
	require.NotContains(err.Error(), "does not exist.")
	require.Contains(err.Error(), `"broken-ws"`)
	require.Contains(err.Error(), missingHash.String())
}

func TestActiveWS_DoSyncReusesPendingSnapshotAfterRefDiscard(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	active, daemon := newTestMount(t, ws, "ws1", "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snap1, nil)
	require.NoError(active.initSync(ctx))

	origXchg := ws.XchgRef
	linkErr := errors.New("link build failed: missing blob")
	var seenHashes []entities.Hash
	fail := true
	ws.XchgRef = func(ctx context.Context, wsName string, hash, prevHash entities.Hash) error {
		seenHashes = append(seenHashes, hash)
		if fail {
			return linkErr
		}
		return origXchg(ctx, wsName, hash, prevHash)
	}

	// Simulate local edit whose XchgRef fails and is discarded from c.refs (remote stays at snap1).
	daemon.snap = binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	require.ErrorIs(active.doSync(ctx), linkErr)
	firstPending := active.GetStatus().PendingSnapshot
	require.False(firstPending.IsZero())

	// Subsequent ticks with unchanged tree must reuse the same WSSnapshot hash instead of minting new ones.
	require.ErrorIs(active.doSync(ctx), linkErr)
	require.ErrorIs(active.doSync(ctx), linkErr)
	require.Len(seenHashes, 3)
	require.Equal(firstPending, seenHashes[1])
	require.Equal(firstPending, seenHashes[2])

	// Once the local tree changes, doSync mints a fresh WSSnapshot and succeeds.
	fail = false
	daemon.snap = binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}
	require.NoError(active.doSync(ctx))
	require.Len(seenHashes, 4)
	require.NotEqual(firstPending, seenHashes[3])
	require.True(active.GetStatus().PendingSnapshot.IsZero())
}

func TestActiveWS_DoSyncReusesPendingHeartbeatAfterRefDiscard(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, _ := newTestWorkspaces()
	mdHex := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mdHash := entities.NewHash(mdHex)
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	active, daemon := newTestMount(t, ws, "ws1", "host-a", mdHex, snap1, nil)
	require.NoError(active.initSync(ctx))

	pushAged := func(prev entities.Hash) {
		t.Helper()
		oldTime := time.Now().Add(-(binding.WSMountSyncInterval + time.Minute)).Truncate(time.Second)
		aged := &binding.WSSnapshot{
			Version: binding.CurrentWSSnapshotVersion,
			UUID:    active.UUID,
			Time:    oldTime,
			Mounts: []binding.WSMount{{
				MountDetails: mdHash,
				Host:         "host-a",
				Path:         active.Path,
				Status:       binding.WSMountStatusActive,
				LastChange:   oldTime,
				LastSync:     oldTime,
			}},
			Snapshot: snap1,
		}
		require.NoError(active.PutWSSnapshot(ctx, aged, prev))
	}
	pushAged(active.GetStatus().LastSnapshot)

	origXchg := ws.XchgRef
	linkErr := errors.New("link build failed: missing mount details")
	var seenHashes []entities.Hash
	fail := true
	ws.XchgRef = func(ctx context.Context, wsName string, hash, prevHash entities.Hash) error {
		seenHashes = append(seenHashes, hash)
		if fail {
			return linkErr
		}
		return origXchg(ctx, wsName, hash, prevHash)
	}

	// Idle heartbeat whose XchgRef fails and is discarded must reuse the same hash on subsequent ticks.
	require.ErrorIs(active.doSync(ctx), linkErr)
	firstHB := active.GetStatus().PendingSnapshot
	require.False(firstHB.IsZero())

	require.ErrorIs(active.doSync(ctx), linkErr)
	require.ErrorIs(active.doSync(ctx), linkErr)
	require.Len(seenHashes, 3)
	require.Equal(firstHB, seenHashes[1])
	require.Equal(firstHB, seenHashes[2])

	fail = false
	require.NoError(active.doSync(ctx))
	require.Len(seenHashes, 4)
	require.Equal(firstHB, seenHashes[3])
	require.True(active.GetStatus().PendingSnapshot.IsZero())

	// A failed local edit that is later reverted must not be reused as a heartbeat.
	pushAged(active.GetStatus().LastSnapshot)
	fail = true
	daemon.snap = binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	require.ErrorIs(active.doSync(ctx), linkErr)
	editPending := active.GetStatus().PendingSnapshot

	fail = false
	daemon.snap = snap1
	require.NoError(active.doSync(ctx))
	require.NotEqual(editPending, active.GetStatus().LastSnapshot)
	remoteSnap, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.True(remoteSnap.Snapshot.Equals(snap1))
}
