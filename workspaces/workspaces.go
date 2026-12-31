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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/user"
)

var (
	ErrWorkspaceUUIDMismatch    = errors.New("workspace UUID mismatch")
	ErrWorkspaceHasActiveMounts = errors.New("workspace has active mounts")
)

type Workspaces struct {
	User     string
	Store    entities.CASStore
	Cacheman *client.Client
	XchgRef  func(ctx context.Context, wsName string, hash, prevHash entities.Hash) error
}

func userName() string {
	currUser, err := user.CurrentUser()
	if err != nil {
		panic(fmt.Errorf("failed to get the current user: %w", err))
	}
	return currUser.Username
}

func NewWorkspaces(store entities.CASStore, cacheman *client.Client) *Workspaces {
	return &Workspaces{
		User:     userName(),
		Store:    store,
		Cacheman: cacheman,
	}
}

func (s *Workspaces) StatusFromPath(path string) (binding.WorkspaceStatus, error) {
	root, err := binding.FindRootForSocket(path, entities.ABFSSocketFileName)
	if err != nil {
		return binding.WorkspaceStatus{}, err
	}

	return ReadStatus(root)
}

func (s *Workspaces) wsRef(wsName string) string {
	return fmt.Sprintf("refs/abfs/ws/user/%s/%s", s.User, wsName)
}

func (s *Workspaces) List() (map[string]entities.Hash, error) {
	prefix := s.wsRef("")
	refs, err := s.Store.SearchRefs(context.Background(), entities.ABFSMetaServer, entities.ABFSMetaProject, prefix, 0)
	if err != nil {
		return nil, err
	}

	result := make(map[string]entities.Hash, len(refs))
	for _, r := range refs {
		wsName := strings.TrimPrefix(r.Ref, prefix)
		result[wsName] = r.Hash
	}
	return result, nil
}

func (s *Workspaces) SnapshotHash(ctx context.Context, wsName string) (entities.Hash, error) {
	if err := ctx.Err(); err != nil {
		return entities.Hash{}, err
	}
	ref := s.wsRef(wsName)
	refs, err := s.Store.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{ref})
	if err != nil {
		return entities.Hash{}, fmt.Errorf("failed to get workspace %s: %w", wsName, err)
	}
	if len(refs) == 0 || refs[0].IsZero() {
		return entities.Hash{}, entities.NotExistErrf("workspace %s does not exist", wsName)
	}
	return refs[0], nil
}

func (s *Workspaces) PutSnapshotHash(ctx context.Context, wsName string, hash, prevHash entities.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.XchgRef != nil {
		return s.XchgRef(ctx, wsName, hash, prevHash)
	}
	return s.Cacheman.XchgRef(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, s.wsRef(wsName), hash, prevHash, true)
}

func (s *Workspaces) PutWSSnapshot(ctx context.Context, wsName string, wsSnap *binding.WSSnapshot, prevHash entities.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := wsSnap.EncodeBytes()
	if err != nil {
		return err
	}

	return s.putEncodedWSSnapshot(ctx, wsName, wsSnap.Hash, encoded, prevHash)
}

func (s *Workspaces) putEncodedWSSnapshot(ctx context.Context, wsName string, hash entities.Hash, encoded []byte, prevHash entities.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := s.Store.PutObject(ctx, hash, encoded); err != nil {
		return err
	}

	if err := s.PutSnapshotHash(ctx, wsName, hash, prevHash); err != nil {
		return err
	}

	return nil
}

func (s *Workspaces) FetchWSSnapshot(ctx context.Context, wsName string) (*binding.WSSnapshot, error) {
	hash, err := s.SnapshotHash(ctx, wsName)
	if err != nil {
		return nil, err
	}
	snap, err := s.FetchSnapshotByHash(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("workspace %q: %w", wsName, err)
	}
	return snap, nil
}

func (s *Workspaces) FetchSnapshotByHash(ctx context.Context, hash entities.Hash) (*binding.WSSnapshot, error) {
	snap, err := binding.FetchObject[binding.WSSnapshot](ctx, s.Store, hash)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch snapshot %s: %w", hash, err)
	}
	return snap, nil
}

func FormatActiveMountsError(wsName string, mounts []binding.WSMount) error {
	desc := make([]string, 0, len(mounts))
	for _, m := range mounts {
		desc = append(desc, m.HostPath())
	}
	return fmt.Errorf("%w: workspace %s is currently mounted at %s", ErrWorkspaceHasActiveMounts, wsName, strings.Join(desc, ", "))
}

func (s *Workspaces) Remove(ctx context.Context, wsName string, prevHash entities.Hash, force bool) error {
	return s.RemoveWithUUID(ctx, wsName, "", prevHash, force)
}

func (s *Workspaces) RemoveWithUUID(ctx context.Context, wsName, expectedUUID string, prevHash entities.Hash, force bool) error {
	if prevHash.IsZero() {
		h, err := s.SnapshotHash(ctx, wsName)
		if err != nil {
			if entities.IsNotExist(err) {
				return nil
			}
			return err
		}
		prevHash = h
	}
	if !force || expectedUUID != "" {
		wsSnap, err := s.FetchSnapshotByHash(ctx, prevHash)
		if err != nil {
			if !force || !entities.IsNotExist(err) {
				return err
			}
		} else {
			if expectedUUID != "" && wsSnap.UUID != "" && wsSnap.UUID != expectedUUID {
				return fmt.Errorf("%w: workspace %s mount has %q, remote has %q", ErrWorkspaceUUIDMismatch, wsName, expectedUUID, wsSnap.UUID)
			}
			if !force {
				if active := wsSnap.ActiveMounts(time.Now()); len(active) > 0 {
					return FormatActiveMountsError(wsName, active)
				}
			}
		}
	}
	return s.PutSnapshotHash(ctx, wsName, entities.ZeroHash, prevHash)
}

func (s *Workspaces) Resolve(paths []string) error {
	panic("unimplemented")
}

func (s *Workspaces) Clone(ctx context.Context, name string, newWS string) error {
	hash, err := s.SnapshotHash(ctx, name)
	if err != nil {
		if entities.IsNotExist(err) {
			return clierr.CLIErr("Workspace %s does not exist.", name)
		}
		return err
	}
	wsSnap, err := s.FetchSnapshotByHash(ctx, hash)
	if err != nil {
		return fmt.Errorf("workspace %q: %w", name, err)
	}

	if _, err := s.SnapshotHash(ctx, newWS); err != nil {
		if !entities.IsNotExist(err) {
			return err
		}
	} else {
		return clierr.CLIErr("Workspace %s already exists.", newWS)
	}

	version := wsSnap.Version
	if version == "" {
		version = binding.CurrentWSSnapshotVersion
	}
	clonedSnap := &binding.WSSnapshot{
		Version:    version,
		UUID:       uuid.NewString(),
		ClonedFrom: wsSnap.Hash,
		Time:       time.Now(),
		Snapshot:   wsSnap.Snapshot,
	}
	return s.PutWSSnapshot(ctx, newWS, clonedSnap, entities.ZeroHash)
}
