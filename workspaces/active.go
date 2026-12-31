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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem/dirsync"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

const wsFile = ".abfs.ws"

const unregisterMountRetries = 3

var unregisterMountTimeout = 5 * time.Second

type ActiveWS struct {
	workspaces *Workspaces

	Name       string
	UUID       string
	ClonedFrom entities.Hash
	Path       string
	casfs      bindcas.CASFS
	mntDaemon  binding.MountDaemon

	lifecycleLock sync.Mutex
	stopped       bool
	cancel        context.CancelFunc
	wg            sync.WaitGroup

	complexSync bool

	// statusLock protects changes to the following fields
	statusLock               sync.Mutex
	lastSyncStart            time.Time
	lastSyncEnd              time.Time
	lastSyncErr              error
	lastRemotePut            time.Time
	lastLocal                *binding.WSSnapshot
	lastRemote               *binding.WSSnapshot
	lastSeenRemote           *binding.WSSnapshot
	lastPending              *binding.WSSnapshot
	lastPendingPrev          entities.Hash
	lastPendingHeartbeat     *binding.WSSnapshot
	lastPendingHeartbeatPrev entities.Hash
}

func NewActive(wsName, path string, wsSnap *binding.WSSnapshot, ws *Workspaces, mntDaemon binding.MountDaemon, casfs bindcas.CASFS) *ActiveWS {
	var wsUUID string
	var clonedFrom entities.Hash
	if wsSnap != nil && wsSnap.UUID != "" {
		wsUUID = wsSnap.UUID
	} else {
		wsUUID = uuid.NewString()
	}
	if wsSnap != nil {
		clonedFrom = wsSnap.ClonedFrom
	}
	return &ActiveWS{
		workspaces: ws,
		Path:       path,
		Name:       wsName,
		UUID:       wsUUID,
		ClonedFrom: clonedFrom,
		mntDaemon:  mntDaemon,
		casfs:      casfs,
		lastLocal:  wsSnap,
	}
}

func (m *ActiveWS) clonedFrom(remote *binding.WSSnapshot) entities.Hash {
	if !m.ClonedFrom.IsZero() {
		return m.ClonedFrom
	}
	if remote != nil {
		return remote.ClonedFrom
	}
	return entities.ZeroHash
}

func (m *ActiveWS) Start(ctx context.Context) {
	m.lifecycleLock.Lock()
	if m.stopped || m.cancel != nil {
		m.lifecycleLock.Unlock()
		return
	}
	syncCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.wg.Add(1)
	m.lifecycleLock.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()
		m.syncLoop(syncCtx)
	}()
}

func (m *ActiveWS) Stop(reason binding.WSMountInactiveReason) {
	m.lifecycleLock.Lock()
	m.stopped = true
	cancel := m.cancel
	m.lifecycleLock.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
	m.unregisterMount(reason)
	m.RemoveStatusFile()
}

func (m *ActiveWS) mountDetailsHash() entities.Hash {
	if m.mntDaemon == nil {
		return entities.ZeroHash
	}
	if md := m.mntDaemon.GetMountDetails(); md != nil {
		return md.Hash
	}
	return entities.ZeroHash
}

func (m *ActiveWS) hostName() string {
	if m.mntDaemon != nil {
		if md := m.mntDaemon.GetMountDetails(); md != nil && md.HostName != "" {
			return md.HostName
		}
	}
	h, _ := os.Hostname()
	return h
}

func (m *ActiveWS) isSameLocation(entry binding.WSMount) bool {
	host := m.hostName()
	if host == "" && m.Path == "" {
		return false
	}
	return entry.Host == host && entry.Path == m.Path
}

func (m *ActiveWS) isSameMount(entry binding.WSMount) bool {
	mdHash := m.mountDetailsHash()
	if !mdHash.IsZero() && !entry.MountDetails.IsZero() {
		return entry.MountDetails == mdHash
	}
	return m.isSameLocation(entry)
}

func normalizeOtherMount(entry binding.WSMount, now time.Time) binding.WSMount {
	if entry.IsActive(now) {
		return entry
	}
	return entry.NormalizeAt(now)
}

func sortMounts(mounts []binding.WSMount) {
	slices.SortFunc(mounts, func(a, b binding.WSMount) int {
		if c := strings.Compare(a.Host, b.Host); c != 0 {
			return c
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.MountDetails.String(), b.MountDetails.String())
	})
}

func (m *ActiveWS) UpsertMount(mounts []binding.WSMount, now time.Time, changed bool) []binding.WSMount {
	result := make([]binding.WSMount, 0, len(mounts)+1)
	var prevEntry *binding.WSMount
	for _, entry := range mounts {
		sameInstance := m.isSameMount(entry)
		sameLocation := m.isSameLocation(entry)
		if sameInstance || sameLocation {
			if sameInstance || prevEntry == nil {
				e := entry
				prevEntry = &e
			}
			continue
		}
		result = append(result, normalizeOtherMount(entry, now))
	}

	var lastChange time.Time
	if changed {
		lastChange = now
	} else if prevEntry != nil && m.isSameMount(*prevEntry) {
		if prevEntry.Status != binding.WSMountStatusInactive || prevEntry.InactiveReason == binding.WSMountInactiveReasonStale {
			lastChange = prevEntry.LastChange
		}
	}

	result = append(result, binding.WSMount{
		MountDetails: m.mountDetailsHash(),
		Host:         m.hostName(),
		Path:         m.Path,
		Status:       binding.WSMountStatusActive,
		LastChange:   lastChange,
		LastSync:     now,
	})
	sortMounts(result)
	return result
}

func (m *ActiveWS) markMountInactive(mounts []binding.WSMount, now time.Time, reason binding.WSMountInactiveReason) ([]binding.WSMount, bool) {
	if reason == "" {
		reason = binding.WSMountInactiveReasonShutdown
	}
	result := make([]binding.WSMount, 0, len(mounts))
	ownChanged := false
	for _, entry := range mounts {
		if m.isSameMount(entry) {
			if entry.Status != binding.WSMountStatusInactive || entry.InactiveReason != reason {
				entry.Status = binding.WSMountStatusInactive
				entry.InactiveReason = reason
				entry.InactiveTime = now
				ownChanged = true
			}
			result = append(result, entry)
			continue
		}
		result = append(result, normalizeOtherMount(entry, now))
	}
	if !ownChanged {
		return mounts, false
	}
	sortMounts(result)
	return result, true
}

func (m *ActiveWS) needsMountSyncUpdate(remote *binding.WSSnapshot, now time.Time) bool {
	if remote == nil {
		return true
	}
	for _, entry := range remote.Mounts {
		if m.isSameMount(entry) {
			if !entry.IsActive(now) {
				return true
			}
			return entry.LastSync.IsZero() || now.Sub(entry.LastSync) >= binding.WSMountSyncInterval
		}
	}
	return true
}

func (m *ActiveWS) unregisterMount(reason binding.WSMountInactiveReason) {
	if m.workspaces == nil || m.workspaces.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), unregisterMountTimeout)
	defer cancel()

	var lastErr error
	for range unregisterMountRetries {
		if ctx.Err() != nil {
			log.Printf("Timed out marking mount inactive for workspace %s: %v", m.Name, ctx.Err())
			return
		}
		curRemote, err := m.fetchRemote(ctx)
		if err != nil {
			if !entities.IsNotExist(err) {
				log.Printf("Failed to fetch workspace %s while marking mount inactive: %v", m.Name, err)
			}
			return
		}
		if curRemote.UUID != "" && m.UUID != "" && curRemote.UUID != m.UUID {
			return
		}
		now := time.Now()
		updated, changed := m.markMountInactive(curRemote.Mounts, now, reason)
		if !changed {
			return
		}
		version := curRemote.Version
		if version == "" {
			version = binding.CurrentWSSnapshotVersion
		}
		wsUUID := curRemote.UUID
		if wsUUID == "" {
			wsUUID = m.UUID
		}
		newSnap := &binding.WSSnapshot{
			Version:    version,
			UUID:       wsUUID,
			ClonedFrom: m.clonedFrom(curRemote),
			Time:       curRemote.Time,
			Mounts:     updated,
			Snapshot:   curRemote.Snapshot,
		}
		err = m.workspaces.PutWSSnapshot(ctx, m.Name, newSnap, curRemote.Hash)
		if err == nil {
			m.statusLock.Lock()
			m.lastSeenRemote = newSnap
			m.statusLock.Unlock()
			return
		}
		var mismatchErr *entities.ErrRefMismatch
		if !errors.As(err, &mismatchErr) {
			log.Printf("Failed to mark mount inactive for workspace %s: %v", m.Name, err)
			return
		}
		lastErr = err
	}
	if lastErr != nil {
		log.Printf("Failed to mark mount inactive for workspace %s after %d attempts: %v", m.Name, unregisterMountRetries, lastErr)
	}
}

func (m *ActiveWS) GetStatus() *binding.WorkspaceStatus {
	m.statusLock.Lock()
	defer m.statusLock.Unlock()

	var lastSyncErr string
	if m.lastSyncErr != nil {
		lastSyncErr = m.lastSyncErr.Error()
	}
	var conflicts []string
	var mounts []binding.WSMount
	var lastSnapshot entities.Hash
	var pendingSnapshot entities.Hash
	if m.lastLocal != nil {
		conflicts = slices.Clone(m.lastLocal.Snapshot.Conflicts)
		mounts = slices.Clone(m.lastLocal.Mounts)
		lastSnapshot = m.lastLocal.Hash
	}
	if m.lastPending != nil {
		pendingSnapshot = m.lastPending.Hash
	}
	if m.lastSeenRemote != nil {
		mounts = slices.Clone(m.lastSeenRemote.Mounts)
	}
	return &binding.WorkspaceStatus{
		Name:            m.Name,
		UUID:            m.UUID,
		ClonedFrom:      m.clonedFrom(m.lastSeenRemote),
		Path:            m.Path,
		Conflicts:       conflicts,
		Mounts:          mounts,
		LastSyncError:   lastSyncErr,
		LastSyncStart:   m.lastSyncStart,
		LastSyncEnd:     m.lastSyncEnd,
		LastSnapshot:    lastSnapshot,
		PendingSnapshot: pendingSnapshot,
		LastUpdate:      m.lastRemotePut,
	}
}

func (m *ActiveWS) PutWSSnapshot(ctx context.Context, wsSnap *binding.WSSnapshot, prevHash entities.Hash) error {
	if wsSnap.UUID == "" && m.UUID != "" {
		wsSnap.UUID = m.UUID
	} else if m.UUID != "" && wsSnap.UUID != m.UUID {
		return fmt.Errorf("%w: workspace %s mount has %q, snapshot has %q", ErrWorkspaceUUIDMismatch, m.Name, m.UUID, wsSnap.UUID)
	}
	if wsSnap.ClonedFrom.IsZero() && !m.ClonedFrom.IsZero() {
		wsSnap.ClonedFrom = m.ClonedFrom
	}

	if !prevHash.IsZero() {
		prevSnap := m.cachedSnapshot(prevHash)
		if prevSnap == nil && m.workspaces != nil && m.workspaces.Store != nil {
			var err error
			prevSnap, err = m.fetchSnapshotBounded(ctx, prevHash)
			if err != nil {
				return err
			}
		}
		if prevSnap != nil && prevSnap.UUID != "" && prevSnap.UUID != m.UUID {
			return fmt.Errorf("%w: workspace %s mount has %q, remote has %q", ErrWorkspaceUUIDMismatch, m.Name, m.UUID, prevSnap.UUID)
		}
	}

	snapToPut := *wsSnap
	encoded, err := snapToPut.EncodeBytes()
	if err != nil {
		return err
	}
	if wsSnap.Hash.IsZero() {
		wsSnap.Hash = snapToPut.Hash
	}

	m.statusLock.Lock()
	m.lastPending = wsSnap
	m.lastPendingPrev = prevHash
	m.statusLock.Unlock()

	if err := m.workspaces.putEncodedWSSnapshot(ctx, m.Name, snapToPut.Hash, encoded, prevHash); err != nil {
		var mismatchErr *entities.ErrRefMismatch
		if !errors.As(err, &mismatchErr) {
			return err
		}
		// If our desired push didn't already land on the server, clear pending and fail.
		if wsSnap.Hash.IsZero() || mismatchErr.Actual != wsSnap.Hash {
			m.statusLock.Lock()
			if m.lastPending == wsSnap {
				m.lastPending = nil
				m.lastPendingPrev = entities.ZeroHash
			}
			m.statusLock.Unlock()
			return err
		}
	}

	m.statusLock.Lock()
	m.lastLocal = wsSnap
	m.lastRemote = wsSnap
	m.lastSeenRemote = wsSnap
	m.lastPending = nil
	m.lastPendingPrev = entities.ZeroHash
	m.lastPendingHeartbeat = nil
	m.lastPendingHeartbeatPrev = entities.ZeroHash
	m.lastRemotePut = time.Now()
	m.statusLock.Unlock()
	return nil
}

func (m *ActiveWS) heartbeatSnapshot(curRemote *binding.WSSnapshot, now time.Time) *binding.WSSnapshot {
	version := curRemote.Version
	if version == "" {
		version = binding.CurrentWSSnapshotVersion
	}
	return &binding.WSSnapshot{
		Version:    version,
		UUID:       m.UUID,
		ClonedFrom: m.clonedFrom(curRemote),
		Time:       curRemote.Time,
		Mounts:     m.UpsertMount(curRemote.Mounts, now, false),
		Snapshot:   curRemote.Snapshot,
	}
}

func (m *ActiveWS) putHeartbeatSnapshot(ctx context.Context, wsSnap *binding.WSSnapshot, prevHash entities.Hash) error {
	if wsSnap.UUID == "" {
		wsSnap.UUID = m.UUID
	} else if m.UUID != "" && wsSnap.UUID != m.UUID {
		return fmt.Errorf("%w: workspace %s mount has %q, snapshot has %q", ErrWorkspaceUUIDMismatch, m.Name, m.UUID, wsSnap.UUID)
	}
	if wsSnap.ClonedFrom.IsZero() && !m.ClonedFrom.IsZero() {
		wsSnap.ClonedFrom = m.ClonedFrom
	}

	m.statusLock.Lock()
	m.lastPendingHeartbeat = wsSnap
	m.lastPendingHeartbeatPrev = prevHash
	m.statusLock.Unlock()

	if err := m.workspaces.PutWSSnapshot(ctx, m.Name, wsSnap, prevHash); err != nil {
		var mismatchErr *entities.ErrRefMismatch
		if !errors.As(err, &mismatchErr) {
			return err
		}
		if wsSnap.Hash.IsZero() || mismatchErr.Actual != wsSnap.Hash {
			m.statusLock.Lock()
			if m.lastPendingHeartbeat == wsSnap {
				m.lastPendingHeartbeat = nil
				m.lastPendingHeartbeatPrev = entities.ZeroHash
			}
			m.statusLock.Unlock()
			return err
		}
	}

	m.statusLock.Lock()
	m.lastSeenRemote = wsSnap
	if m.lastPendingHeartbeat == wsSnap {
		m.lastPendingHeartbeat = nil
		m.lastPendingHeartbeatPrev = entities.ZeroHash
	}
	m.statusLock.Unlock()
	return nil
}

func (m *ActiveWS) refreshMountSync(ctx context.Context, curRemote *binding.WSSnapshot, now time.Time) error {
	if !m.needsMountSyncUpdate(curRemote, now) {
		return nil
	}
	return m.putHeartbeatSnapshot(ctx, m.heartbeatSnapshot(curRemote, now), curRemote.Hash)
}

func ReadStatus(root string) (binding.WorkspaceStatus, error) {
	filePath := path.Join(root, wsFile)
	b, err := os.ReadFile(filePath)
	if err != nil {
		return binding.WorkspaceStatus{}, err
	}
	var status binding.WorkspaceStatus
	if err := json.Unmarshal(b, &status); err != nil {
		log.Printf("Could not unmarshal workspace status: %v", err)
		return binding.WorkspaceStatus{}, fs.ErrNotExist
	}
	return status, nil
}

func (m *ActiveWS) WriteStatus() error {
	filePath := path.Join(m.Path, wsFile)
	status := m.GetStatus()
	b, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	if err := m.writeFileAtomic(filePath, b, 0644, true); err != nil {
		return err
	}
	return m.casfs.SetExcluded(filePath, true)
}

func (m *ActiveWS) writeFileAtomic(filePath string, data []byte, perm os.FileMode, excluded bool) error {
	tmpFile, err := os.CreateTemp(filepath.Dir(filePath), filepath.Base(filePath)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	if excluded {
		if err := m.casfs.SetExcluded(tmpPath, true); err != nil {
			return err
		}
	}
	if _, err := tmpFile.Write(data); err != nil {
		return err
	}
	if err := tmpFile.Chmod(perm); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, filePath)
}

func (m *ActiveWS) Sync(ctx context.Context) {
	m.lifecycleLock.Lock()
	if m.stopped || m.cancel != nil {
		m.lifecycleLock.Unlock()
		return
	}
	syncCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.wg.Add(1)
	m.lifecycleLock.Unlock()

	defer m.wg.Done()
	defer cancel()
	m.syncLoop(syncCtx)
}

func (m *ActiveWS) syncLoop(ctx context.Context) {
	m.statusLock.Lock()
	needsInit := m.lastLocal == nil
	m.statusLock.Unlock()

	for needsInit {
		if ctx.Err() != nil {
			return
		}
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Println("Recovered from panic in initSync:", r)
					debug.PrintStack()
					err = fmt.Errorf("panic in initSync: %v", r)
				}
			}()
			err = m.initSync(ctx)
		}()
		if err == nil {
			break
		}
		log.Println("Initial sync failed:", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}

		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Println("Recovered from panic in doSync:", r)
					debug.PrintStack()
				}
			}()
			err := m.doSync(ctx)
			if err != nil {
				log.Println("Sync failed:", err)
			}
		}()

	}
}

func (m *ActiveWS) initSync(ctx context.Context) (retErr error) {
	m.statusLock.Lock()
	m.lastSyncStart = time.Now()
	m.statusLock.Unlock()

	defer func() {
		m.statusLock.Lock()
		m.lastSyncEnd = time.Now()
		m.lastSyncErr = retErr
		m.statusLock.Unlock()

		if err := m.WriteStatus(); err != nil {
			retErr = err
		}
	}()

	curSnap, err := m.mntDaemon.Snapshot(ctx)
	if err != nil {
		return err
	}
	if m.lastPending != nil && curSnap.Equals(m.lastPending.Snapshot) {
		return m.PutWSSnapshot(ctx, m.lastPending, m.lastPendingPrev)
	}
	now := time.Now()
	wsSnap := &binding.WSSnapshot{
		Version:    binding.CurrentWSSnapshotVersion,
		UUID:       m.UUID,
		ClonedFrom: m.clonedFrom(nil),
		Time:       now,
		Mounts:     m.UpsertMount(nil, now, true),
		Snapshot:   curSnap,
	}
	return m.PutWSSnapshot(ctx, wsSnap, entities.ZeroHash)
}

func (m *ActiveWS) RemoveStatusFile() {
	filePath := path.Join(m.Path, wsFile)
	_ = os.Remove(filePath)
}

type indexDiff struct {
	WorkDir string
	GitDir  string
	OldHash binding.Hash
	NewHash binding.Hash
}

type SnapDiff struct {
	dirDiffs   map[string][]dirsync.DiffAction
	indexDiffs map[string]indexDiff
}

func (d SnapDiff) Count() int64 {
	count := int64(len(d.indexDiffs))
	for _, actions := range d.dirDiffs {
		count += int64(len(actions))
	}
	return count
}

func (m *ActiveWS) diffFromSnapshot(ctx context.Context, oldSnap, curSnap binding.Snapshot) (SnapDiff, error) {
	snapDiffs := SnapDiff{
		dirDiffs:   make(map[string][]dirsync.DiffAction),
		indexDiffs: make(map[string]indexDiff),
	}

	grp, ctx := errgroup.WithContext(ctx)
	var lock sync.Mutex
	diff := func(dir string, oldHash, curHash entities.Hash) error {
		if oldHash.IsZero() {
			oldHash = entities.EmptyDirHash
		}
		if curHash.IsZero() {
			curHash = entities.EmptyDirHash
		}
		diff, err := dirsync.DirDiffList(ctx, m.workspaces.Store, oldHash, curHash, true)
		if err != nil {
			return fmt.Errorf("failed to calculate diff for dir %s (%s -> %s): %w", dir, oldHash, curHash, err)
		}
		if len(diff) > 0 {
			lock.Lock()
			snapDiffs.dirDiffs[dir] = diff
			lock.Unlock()
		}
		return nil
	}

	grp.SetLimit(runtime.NumCPU())
	grp.Go(func() error {
		return diff(".", oldSnap.Root, curSnap.Root)
	})

	oldRepos := make(map[string]binding.GitRepoSnapshot)
	for _, repo := range oldSnap.GitRepos {
		oldRepos[repo.WorkDir] = repo
	}

	curRepos := make(map[string]binding.GitRepoSnapshot)
	for _, repo := range curSnap.GitRepos {
		curRepos[repo.WorkDir] = repo
	}

	workDirs := make(map[string]bool)
	for wd := range oldRepos {
		workDirs[wd] = true
	}
	for wd := range curRepos {
		workDirs[wd] = true
	}

	diffRepo := func(oldRepo, curRepo binding.GitRepoSnapshot) error {
		if oldRepo == curRepo {
			return nil
		}
		oldGit, err := oldRepo.ResolveGitSnap(ctx, m.workspaces.Store)
		if err != nil {
			return err
		}
		curGit, err := curRepo.ResolveGitSnap(ctx, m.workspaces.Store)
		if err != nil {
			return err
		}

		workDir := curRepo.WorkDir
		if workDir == "" {
			workDir = oldRepo.WorkDir
		}
		gitDir := curGit.GitDir
		if gitDir == "" {
			gitDir = oldGit.GitDir
		}
		objectsDir := curGit.ObjectsDir
		if objectsDir == "" {
			objectsDir = oldGit.ObjectsDir
		}

		gitDir = strings.Replace(gitDir, "{workdir}", workDir, 1)
		objectsDir = strings.Replace(objectsDir, "{workdir}", workDir, 1)

		if err := diff(workDir, oldRepo.WorkDirHash, curRepo.WorkDirHash); err != nil {
			return err
		}

		if err := diff(gitDir, oldGit.GitDirHash, curGit.GitDirHash); err != nil {
			return err
		}

		if err := diff(path.Join(objectsDir, "pack"), oldGit.PacksHash, curGit.PacksHash); err != nil {
			return err
		}

		if oldGit.IndexHash != curGit.IndexHash || oldGit.GitDirHash != curGit.GitDirHash {
			lock.Lock()
			snapDiffs.indexDiffs[workDir] = indexDiff{
				WorkDir: workDir,
				GitDir:  gitDir,
				OldHash: oldGit.IndexHash,
				NewHash: curGit.IndexHash,
			}
			lock.Unlock()
		}

		return nil
	}

	for wd := range workDirs {
		grp.Go(func() error {
			defer func() {
				if r := recover(); r != nil {
					log.Println("Recovered from panic in diffRepo:", r)
					debug.PrintStack()
				}
			}()
			return diffRepo(oldRepos[wd], curRepos[wd])
		})
	}

	if err := grp.Wait(); err != nil {
		return snapDiffs, err
	}
	return snapDiffs, nil
}

func (m *ActiveWS) cachedSnapshot(hash entities.Hash) *binding.WSSnapshot {
	m.statusLock.Lock()
	defer m.statusLock.Unlock()
	if m.lastRemote != nil && m.lastRemote.Hash == hash {
		return m.lastRemote
	}
	if m.lastSeenRemote != nil && m.lastSeenRemote.Hash == hash {
		return m.lastSeenRemote
	}
	if m.lastLocal != nil && m.lastLocal.Hash == hash {
		return m.lastLocal
	}
	if m.lastPending != nil && m.lastPending.Hash == hash {
		return m.lastPending
	}
	if m.lastPendingHeartbeat != nil && m.lastPendingHeartbeat.Hash == hash {
		return m.lastPendingHeartbeat
	}
	return nil
}

func (m *ActiveWS) fetchSnapshotBounded(ctx context.Context, hash entities.Hash) (*binding.WSSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		snap *binding.WSSnapshot
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		snap, err := m.workspaces.FetchSnapshotByHash(ctx, hash)
		ch <- result{snap: snap, err: err}
	}()
	select {
	case r := <-ch:
		return r.snap, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *ActiveWS) fetchRemote(ctx context.Context) (*binding.WSSnapshot, error) {
	remoteHash, err := m.workspaces.SnapshotHash(ctx, m.Name)
	if err != nil {
		return nil, err
	}
	if cached := m.cachedSnapshot(remoteHash); cached != nil {
		return cached, nil
	}
	return m.fetchSnapshotBounded(ctx, remoteHash)
}

func (m *ActiveWS) applyDiff(ctx context.Context, snapDiff SnapDiff) error {
	grp, ctx := errgroup.WithContext(ctx)
	grp.SetLimit(runtime.NumCPU())
	for dir, diff := range snapDiff.dirDiffs {
		grp.Go(func() error {
			return dirsync.DirSyncDiff(ctx, m.workspaces.Store, path.Join(m.Path, dir), diff)
		})
	}
	return grp.Wait()
}

func (m *ActiveWS) excludeConflicts(diff SnapDiff, conflicts []string) map[string]dirsync.DiffAction {
	conflictMap := make(map[string]struct{})
	for _, conflict := range conflicts {
		conflictMap[conflict] = struct{}{}
	}
	result := make(map[string]dirsync.DiffAction)
	for dir, actions := range diff.dirDiffs {
		for _, action := range actions {
			p := path.Join(dir, action.Path)
			if _, ok := conflictMap[p]; !ok {
				result[p] = action
			}
		}
	}
	return result
}

func (m *ActiveWS) doSync(ctx context.Context) (retErr error) {
	m.statusLock.Lock()
	m.lastSyncStart = time.Now()
	m.statusLock.Unlock()

	defer func() {
		m.statusLock.Lock()
		m.lastSyncEnd = time.Now()
		m.lastSyncErr = retErr
		m.statusLock.Unlock()

		if err := m.WriteStatus(); err != nil {
			retErr = err
		}
	}()

	var curSnap binding.Snapshot
	var localChanged bool
	if m.lastLocal == nil {
		var err error
		curSnap, err = m.mntDaemon.Snapshot(ctx)
		if err != nil {
			return err
		}
		localChanged = true
	} else {
		hasChanges, err := m.mntDaemon.HasLocalChanges(ctx, m.lastLocal.Snapshot)
		if err != nil {
			return err
		}
		if hasChanges {
			curSnap, err = m.mntDaemon.Snapshot(ctx)
			if err != nil {
				return err
			}
			localChanged = !curSnap.Equals(m.lastLocal.Snapshot)
		} else {
			curSnap = m.lastLocal.Snapshot
		}
	}

	curRemote, err := m.fetchRemote(ctx)
	if err != nil {
		return err
	}
	if curRemote.UUID != "" && curRemote.UUID != m.UUID {
		return fmt.Errorf("%w: workspace %s mount has %q, remote has %q", ErrWorkspaceUUIDMismatch, m.Name, m.UUID, curRemote.UUID)
	}
	if m.lastPendingHeartbeat != nil {
		if curRemote.Hash == m.lastPendingHeartbeat.Hash {
			if err := m.putHeartbeatSnapshot(ctx, m.lastPendingHeartbeat, m.lastPendingHeartbeatPrev); err != nil {
				return err
			}
		} else {
			m.statusLock.Lock()
			m.lastPendingHeartbeat = nil
			m.lastPendingHeartbeatPrev = entities.ZeroHash
			m.statusLock.Unlock()
		}
	}
	isLocalPending := m.lastPending != nil && curRemote.Hash == m.lastPending.Hash
	if !isLocalPending {
		m.statusLock.Lock()
		m.lastSeenRemote = curRemote
		m.statusLock.Unlock()
	}
	remoteChanged := !isLocalPending && (m.lastRemote == nil || !curRemote.Snapshot.Equals(m.lastRemote.Snapshot))

	if !remoteChanged {
		now := time.Now()
		if !localChanged && !isLocalPending {
			needHeartbeat := m.needsMountSyncUpdate(curRemote, now)
			var pendingHeartbeat *binding.WSSnapshot
			var pendingHeartbeatPrev entities.Hash
			m.statusLock.Lock()
			m.lastLocal = curRemote
			m.lastRemote = curRemote
			if needHeartbeat && m.lastPending != nil && curRemote.Hash == m.lastPendingPrev && curRemote.Snapshot.Equals(m.lastPending.Snapshot) {
				pendingHeartbeat = m.lastPending
				pendingHeartbeatPrev = m.lastPendingPrev
			} else {
				m.lastPending = nil
				m.lastPendingPrev = entities.ZeroHash
			}
			m.statusLock.Unlock()
			if needHeartbeat {
				if pendingHeartbeat != nil {
					return m.PutWSSnapshot(ctx, pendingHeartbeat, pendingHeartbeatPrev)
				}
				return m.PutWSSnapshot(ctx, m.heartbeatSnapshot(curRemote, now), curRemote.Hash)
			}
			return nil
		}

		if m.lastPending != nil && (isLocalPending || curRemote.Hash == m.lastPendingPrev) && curSnap.Equals(m.lastPending.Snapshot) {
			return m.PutWSSnapshot(ctx, m.lastPending, m.lastPendingPrev)
		}

		wsSnap := &binding.WSSnapshot{
			Version:    binding.CurrentWSSnapshotVersion,
			UUID:       m.UUID,
			ClonedFrom: m.clonedFrom(curRemote),
			Time:       now,
			Mounts:     m.UpsertMount(curRemote.Mounts, now, true),
			Snapshot:   curSnap,
		}
		return m.PutWSSnapshot(ctx, wsSnap, curRemote.Hash)
	}

	if (!localChanged || curSnap.Equals(curRemote.Snapshot)) && len(curSnap.Conflicts) == 0 && len(curRemote.Snapshot.Conflicts) == 0 {
		if !curSnap.Equals(curRemote.Snapshot) {
			if err := m.mntDaemon.Restore(ctx, curRemote.Snapshot); err != nil {
				return err
			}
		}
		m.statusLock.Lock()
		m.lastLocal = curRemote
		m.lastRemote = curRemote
		m.lastPending = nil
		m.lastPendingPrev = entities.ZeroHash
		m.statusLock.Unlock()
		now := time.Now()
		if m.needsMountSyncUpdate(curRemote, now) {
			return m.PutWSSnapshot(ctx, m.heartbeatSnapshot(curRemote, now), curRemote.Hash)
		}
		return nil
	}

	if !m.complexSync {
		if err := m.refreshMountSync(ctx, curRemote, time.Now()); err != nil {
			log.Printf("Failed to refresh mount heartbeat for diverged workspace %s: %v", m.Name, err)
		}
		return fmt.Errorf("both local and remote have changed and it requires a complex sync process")
	}

	localDiff, err := m.diffFromSnapshot(ctx, m.lastLocal.Snapshot, curSnap)
	if err != nil {
		return fmt.Errorf("failed to calculate local diff from the previous snapshot (%s): %w", m.lastLocal.Hash, err)
	}
	localMap := m.excludeConflicts(localDiff, curSnap.Conflicts)

	var lastRemoteHash entities.Hash
	var lastRemoteSnap binding.Snapshot
	if m.lastRemote != nil {
		lastRemoteSnap = m.lastRemote.Snapshot
		lastRemoteHash = m.lastRemote.Hash
	}
	remoteDiff, err := m.diffFromSnapshot(ctx, lastRemoteSnap, curRemote.Snapshot)
	if err != nil {
		return fmt.Errorf("failed to calculate remote diff from the previous snapshot (%s) to current (%s): %w", lastRemoteHash, curRemote.Hash, err)
	}
	remoteMap := m.excludeConflicts(remoteDiff, curRemote.Snapshot.Conflicts)

	newConflicts := m.newConflicts(localMap, remoteMap)
	conflicts := append(m.lastLocal.Snapshot.Conflicts, curSnap.Conflicts...)

	if len(localDiff.indexDiffs) == 0 && len(localMap) == 0 && len(remoteDiff.indexDiffs) == 0 && len(remoteMap) == 0 && len(newConflicts) == 0 {
		return nil
	}

	if len(conflicts) > 0 {
		localMap = m.excludeConflicts(localDiff, conflicts)
	}

	curRemoteRepos := make(map[string]binding.GitRepoSnapshot, len(curRemote.Snapshot.GitRepos))
	for _, p := range curRemote.Snapshot.GitRepos {
		curRemoteRepos[p.WorkDir] = p
	}

	var curRemoteObjDirs map[string]struct{}
	for _, p := range lastRemoteSnap.GitRepos {
		if _, ok := curRemoteRepos[p.WorkDir]; !ok {
			if curRemoteObjDirs == nil {
				curRemoteObjDirs = make(map[string]struct{}, len(curRemote.Snapshot.GitRepos))
				for _, rp := range curRemote.Snapshot.GitRepos {
					rpSnap, err := rp.ResolveGitSnap(ctx, m.workspaces.Store)
					if err != nil {
						return err
					}
					objDir := strings.Replace(rpSnap.ObjectsDir, "{workdir}", rp.WorkDir, 1)
					curRemoteObjDirs[filepath.Clean(objDir)] = struct{}{}
				}
			}
			gitSnap, err := p.ResolveGitSnap(ctx, m.workspaces.Store)
			if err != nil {
				return err
			}
			gitDir := strings.Replace(gitSnap.GitDir, "{workdir}", p.WorkDir, 1)
			objectsDir := strings.Replace(gitSnap.ObjectsDir, "{workdir}", p.WorkDir, 1)
			m.mntDaemon.RemoveGitRepo(p.WorkDir)
			_ = os.RemoveAll(filepath.Join(m.Path, p.WorkDir))
			_ = os.RemoveAll(filepath.Join(m.Path, gitDir))
			if _, inUse := curRemoteObjDirs[filepath.Clean(objectsDir)]; !inUse {
				_ = os.RemoveAll(filepath.Join(m.Path, objectsDir))
			}
			delete(remoteDiff.dirDiffs, p.WorkDir)
			delete(remoteDiff.dirDiffs, gitDir)
			delete(remoteDiff.dirDiffs, path.Join(objectsDir, "pack"))
		}
	}

	for _, p := range curRemote.Snapshot.GitRepos {
		if _, ok := m.mntDaemon.GetGitRepo(p.WorkDir); !ok {
			gitSnap, err := p.ResolveGitSnap(ctx, m.workspaces.Store)
			if err != nil {
				return err
			}
			gitDir := strings.Replace(gitSnap.GitDir, "{workdir}", p.WorkDir, 1)
			objectsDir := strings.Replace(gitSnap.ObjectsDir, "{workdir}", p.WorkDir, 1)
			if err := SetupEmptyGitRepos(m.casfs, m.Path, p.WorkDir, gitDir, objectsDir); err != nil {
				return fmt.Errorf("failed to setup empty git repo for %s: %w", p.WorkDir, err)
			}
			m.mntDaemon.AddGitRepo(p.WorkDir, binding.GitRepo{
				GitDir:       gitDir,
				ObjectsDir:   objectsDir,
				HeadTreeHash: p.WorkDirHash,
			})
		}
	}

	if err := m.applyDiff(ctx, remoteDiff); err != nil {
		return fmt.Errorf("failed to apply remote diff: %w", err)
	}

	newSnap, err := m.mntDaemon.Snapshot(ctx)
	if err != nil {
		return err
	}
	newSnap.Conflicts = conflicts
	now := time.Now()
	wsSnap := &binding.WSSnapshot{
		Version:    binding.CurrentWSSnapshotVersion,
		UUID:       m.UUID,
		ClonedFrom: m.clonedFrom(curRemote),
		Time:       now,
		Mounts:     m.UpsertMount(curRemote.Mounts, now, true),
		Snapshot:   newSnap,
	}
	if len(localMap) > 0 || len(localDiff.indexDiffs) > 0 || len(newConflicts) > 0 {
		if err := m.PutWSSnapshot(ctx, wsSnap, m.lastRemote.Hash); err != nil {
			return fmt.Errorf("failed to put new snapshot: %w", err)
		}
	}

	return nil
}

func (m *ActiveWS) newConflicts(localMap map[string]dirsync.DiffAction, remoteMap map[string]dirsync.DiffAction) []string {
	var conflicts []string
	for p, l := range localMap {
		if r, ok := remoteMap[p]; ok {
			if l.HashB != r.HashB || l.ModeB != r.ModeB {
				conflicts = append(conflicts, p)
			}
		}
	}
	return conflicts
}

func SetupEmptyGitRepos(casfs bindcas.CASFS, root, workDir, gitDir, objectsDir string) error {
	workDirAbs := filepath.Join(root, workDir)
	gitDirAbs := filepath.Join(root, gitDir)
	objectsDirAbs := filepath.Join(root, objectsDir)
	if err := os.MkdirAll(workDirAbs, 0755); err != nil {
		return err
	}
	if err := casfs.SetExcluded(workDirAbs, true); err != nil {
		return err
	}

	if err := os.MkdirAll(gitDirAbs, 0755); err != nil {
		return err
	}
	if err := casfs.SetExcluded(gitDirAbs, true); err != nil {
		return err
	}
	workDirGit := filepath.Join(workDir, ".git")
	if gitDir != workDirGit {
		rel, err := filepath.Rel(workDir, gitDir)
		if err != nil {
			return err
		}
		if err := os.Symlink(rel, workDirGit); err != nil {
			return err
		}
		if err := casfs.SetExcluded(workDirGit, true); err != nil {
			return err
		}
	}

	if err := casfs.CreateGitObjects(path.Dir(objectsDirAbs), path.Base(objectsDir)); err != nil {
		return err
	}
	if err := os.MkdirAll(path.Join(objectsDirAbs, "pack"), 0755); err != nil {
		return err
	}

	gitDirObjects := path.Join(gitDir, "objects")
	gitDirObjectsAbs := path.Join(root, gitDirObjects)
	if objectsDir != gitDirObjects {
		rel, err := filepath.Rel(gitDir, objectsDir)
		if err != nil {
			return err
		}
		if err := os.Symlink(rel, gitDirObjectsAbs); err != nil {
			return err
		}
		if err := casfs.SetExcluded(gitDirObjectsAbs, true); err != nil {
			return err
		}
	}

	if err := os.WriteFile(filepath.Join(gitDirAbs, ".abfs_initialized"), []byte("true\n"), 0644); err != nil {
		return err
	}

	return nil
}
