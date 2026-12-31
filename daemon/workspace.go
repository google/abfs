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

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/workspaces"
)

const maxAttachRetries = 3

type wsSnapshotService interface {
	binding.MountDaemon
	UpgradeSnapshot(ctx context.Context, snapshot binding.Snapshot) (binding.Snapshot, error)
}

func (c *casfs) putWorkspace(wsName string, isNew bool, strategy binding.PutStrategy) error {
	c.wsLock.Lock()
	defer c.wsLock.Unlock()

	if c.activeWS != nil {
		return errors.New("an active workspace already exists")
	}

	ctx := context.Background()
	active, err := activateWorkspace(ctx, wsName, isNew, strategy, c.mountPoint, c.workspaces, c.snapshotService, c.mnt.CASFS())
	if err != nil {
		return err
	}

	c.activeWS = active
	active.Start(ctx)
	// New workspaces already scan after repo sync and stamp new snapshot objects on write.
	if !isNew {
		c.triggerKeepAliveScan()
	}

	return nil
}

func activateWorkspace(
	ctx context.Context,
	wsName string,
	isNew bool,
	strategy binding.PutStrategy,
	mountPoint string,
	ws *workspaces.Workspaces,
	snapSvc wsSnapshotService,
	casFS bindcas.CASFS,
) (*workspaces.ActiveWS, error) {
	var active *workspaces.ActiveWS
	if isNew {
		wsHash, err := ws.SnapshotHash(ctx, wsName)
		if err != nil {
			if !entities.IsNotExist(err) {
				return nil, err
			}
		} else if !wsHash.IsZero() {
			return nil, fmt.Errorf("workspace %s already exists", wsName)
		}
		active = workspaces.NewActive(wsName, mountPoint, nil, ws, snapSvc, casFS)
	} else {
		var err error
		active, err = attachExistingWorkspace(ctx, wsName, mountPoint, strategy, ws, snapSvc, casFS)
		if err != nil {
			return nil, err
		}
	}

	if err := active.WriteStatus(); err != nil {
		if !isNew {
			active.Stop(binding.WSMountInactiveReasonShutdown)
		} else {
			active.RemoveStatusFile()
		}
		return nil, err
	}

	return active, nil
}

func attachExistingWorkspace(
	ctx context.Context,
	wsName string,
	mountPoint string,
	strategy binding.PutStrategy,
	ws *workspaces.Workspaces,
	snapSvc wsSnapshotService,
	casFS bindcas.CASFS,
) (*workspaces.ActiveWS, error) {
	var (
		initialUUID  string
		resolved     bool
		resolvedFrom *binding.WSSnapshot
		finalSnap    binding.Snapshot
		lastErr      error
	)

	for attempt := range maxAttachRetries {
		wsHash, err := ws.SnapshotHash(ctx, wsName)
		if err != nil {
			if entities.IsNotExist(err) {
				return nil, fmt.Errorf("workspace %s does not exist", wsName)
			}
			return nil, err
		}
		wsSnap, err := ws.FetchSnapshotByHash(ctx, wsHash)
		if err != nil {
			return nil, fmt.Errorf("failed to get workspace snapshot: %w", err)
		}

		if initialUUID != "" && wsSnap.UUID != "" && wsSnap.UUID != initialUUID {
			return nil, fmt.Errorf("%w: workspace %s had %q, remote now has %q", workspaces.ErrWorkspaceUUIDMismatch, wsName, initialUUID, wsSnap.UUID)
		}
		if initialUUID == "" {
			initialUUID = wsSnap.UUID
		}

		snapshotUnchanged := resolved && (wsSnap.Snapshot.Equals(resolvedFrom.Snapshot) || (!wsSnap.IsV1() && wsSnap.Snapshot.Equals(finalSnap)))
		if !snapshotUnchanged {
			finalSnap, err = resolveExistingSnapshot(ctx, snapSvc, wsName, wsSnap, strategy)
			if err != nil {
				return nil, err
			}
			if wsSnap.IsV1() {
				log.Printf("Upgrading workspace %s snapshot %s (version %s) to version %s", wsName, wsSnap.Hash, wsSnap.Version, binding.CurrentWSSnapshotVersion)
			}
			resolved = true
			resolvedFrom = wsSnap
		}

		now := time.Now()
		changed := existingSnapshotChanged(ctx, ws.Store, wsSnap, finalSnap, strategy)
		snapTime := wsSnap.Time
		if changed || snapTime.IsZero() {
			snapTime = now
		}

		newSnap := &binding.WSSnapshot{
			Version:    binding.CurrentWSSnapshotVersion,
			UUID:       initialUUID,
			ClonedFrom: wsSnap.ClonedFrom,
			Time:       snapTime,
			Snapshot:   finalSnap,
		}

		active := workspaces.NewActive(wsName, mountPoint, newSnap, ws, snapSvc, casFS)
		newSnap.UUID = active.UUID
		newSnap.Mounts = active.UpsertMount(wsSnap.Mounts, now, changed)

		err = active.PutWSSnapshot(ctx, newSnap, wsSnap.Hash)
		if err == nil {
			return active, nil
		}
		if _, ok := errors.AsType[*entities.ErrRefMismatch](err); !ok {
			return nil, err
		}
		lastErr = err
		if attempt+1 < maxAttachRetries {
			log.Printf("Workspace %s ref changed during attach (attempt %d/%d), retrying: %v", wsName, attempt+1, maxAttachRetries, err)
		}
	}

	return nil, lastErr
}

func (c *casfs) resolveExistingSnapshot(ctx context.Context, wsName string, wsSnap *binding.WSSnapshot, strategy binding.PutStrategy) (binding.Snapshot, error) {
	return resolveExistingSnapshot(ctx, c.snapshotService, wsName, wsSnap, strategy)
}

func resolveExistingSnapshot(ctx context.Context, snapSvc wsSnapshotService, wsName string, wsSnap *binding.WSSnapshot, strategy binding.PutStrategy) (binding.Snapshot, error) {
	if strategy == binding.PutStrategyRemoteWin {
		if err := snapSvc.Restore(ctx, wsSnap.Snapshot); err != nil {
			return binding.Snapshot{}, err
		}
		finalSnap := wsSnap.Snapshot
		if wsSnap.IsV1() {
			// The git-dirs now match the snapshot, so its refs can be read.
			var err error
			finalSnap, err = snapSvc.UpgradeSnapshot(ctx, finalSnap)
			if err != nil {
				return binding.Snapshot{}, fmt.Errorf("failed to upgrade workspace %s snapshot to v2: %w", wsName, err)
			}
		}
		return finalSnap, nil
	}

	currSnap, err := snapSvc.Snapshot(ctx)
	if err != nil {
		return binding.Snapshot{}, fmt.Errorf("failed to get workspace snapshot: %w", err)
	}
	if strategy == binding.PutStrategyExactMatch {
		expectedSnap := wsSnap.Snapshot
		if wsSnap.IsV1() {
			expectedSnap, err = snapSvc.UpgradeSnapshot(ctx, expectedSnap)
			if err != nil {
				if errors.Is(err, errGitDirMismatch) {
					return binding.Snapshot{}, fmt.Errorf("existing workdir state does not match specified workspace %s", wsName)
				}
				return binding.Snapshot{}, fmt.Errorf("failed to upgrade workspace %s snapshot to v2: %w", wsName, err)
			}
		}
		if !currSnap.Equals(expectedSnap) {
			return binding.Snapshot{}, fmt.Errorf("existing workdir state does not match specified workspace %s", wsName)
		}
	}
	return currSnap, nil
}

func existingSnapshotChanged(ctx context.Context, store entities.CASStore, wsSnap *binding.WSSnapshot, finalSnap binding.Snapshot, strategy binding.PutStrategy) bool {
	if strategy != binding.PutStrategyLocalWin {
		return false
	}
	if !wsSnap.IsV1() {
		return !finalSnap.Equals(wsSnap.Snapshot)
	}
	orig := wsSnap.Snapshot
	if orig.Root != finalSnap.Root ||
		len(orig.GitRepos) != len(finalSnap.GitRepos) ||
		!slices.Equal(orig.Conflicts, finalSnap.Conflicts) {
		return true
	}
	for i := range orig.GitRepos {
		if orig.GitRepos[i].WorkDir != finalSnap.GitRepos[i].WorkDir ||
			orig.GitRepos[i].WorkDirHash != finalSnap.GitRepos[i].WorkDirHash {
			return true
		}
		if store == nil && (!orig.GitRepos[i].GitSnap.IsZero() || !finalSnap.GitRepos[i].GitSnap.IsZero()) {
			return true
		}
		origGit, err := orig.GitRepos[i].ResolveGitSnap(ctx, store)
		if err != nil {
			return true
		}
		finalGit, err := finalSnap.GitRepos[i].ResolveGitSnap(ctx, store)
		if err != nil {
			return true
		}
		if !origGit.SameState(finalGit) {
			return true
		}
	}
	return false
}

func (c *casfs) getWorkspaceStatus() (*binding.WorkspaceStatus, error) {
	c.wsLock.Lock()
	defer c.wsLock.Unlock()

	if c.activeWS == nil {
		return nil, nil
	}

	status := c.activeWS.GetStatus()
	if status == nil {
		return nil, nil
	}

	return status, nil
}

func (c *casfs) handleGetWorkspace(w http.ResponseWriter, r *http.Request) {
	status, err := c.getWorkspaceStatus()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	_ = json.NewEncoder(w).Encode(status)
}

func (c *casfs) handlePostWorkspace(w http.ResponseWriter, r *http.Request) {
	var req binding.PutWSRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !req.Strategy.IsValid() {
		http.Error(w, fmt.Sprintf("invalid strategy %q", req.Strategy), http.StatusBadRequest)
		return
	}
	if err := c.putWorkspace(req.WS, req.IsNew, req.Strategy); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *casfs) removeWorkspace(reason binding.WSMountInactiveReason) error {
	c.wsLock.Lock()
	defer c.wsLock.Unlock()

	if c.activeWS == nil {
		return nil
	}

	c.activeWS.Stop(reason)
	c.activeWS = nil

	return nil
}

func (c *casfs) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	reason := binding.WSMountInactiveReason(r.URL.Query().Get("reason"))
	if reason == "" {
		reason = binding.WSMountInactiveReasonDetach
	} else if !reason.IsValid() {
		http.Error(w, fmt.Sprintf("invalid inactive reason %q", reason), http.StatusBadRequest)
		return
	}
	err := c.removeWorkspace(reason)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}
