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

package ws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/repo"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/store"
)

type manifestHashesSetter interface {
	SetManifestHashes(manifest, pinned entities.Hash)
}

// setPinnedManifest gives the mount the hash of its pinned manifest, so the
// mount details link it, when gc-keepalive is on and the mount uses a server.
// A manifest file is stored first, because the mount details are pushed before
// the file is written into the mount. Only a manifest file that cannot be read or
// stored fails the mount.
func (c *mountRepoCmd) setPinnedManifest(ctx context.Context, m manifestHashesSetter) error {
	if c.Store == nil || c.ConfigProvider == nil || c.Config == nil || !c.Config.GCKeepAlive || c.Config.LocalOnly {
		return nil
	}
	if c.IsSnapshot {
		if err := carrySnapshotPin(ctx, c.Store, c.ManifestHash, m); err != nil {
			log.Printf("Warning: the mount of snapshot %s has no pinned manifest for the server GC: %v", c.ManifestHash, err)
		}
		return nil
	}
	h := c.ManifestHash
	if h.IsZero() && c.ManifestFile != "" {
		content, err := os.ReadFile(c.ManifestFile)
		if err != nil {
			return fmt.Errorf("failed to read manifest %s: %w", c.ManifestFile, err)
		}
		if h, _, err = store.StoreBlob(ctx, c.Store, content); err != nil {
			return fmt.Errorf("failed to store manifest %s: %w", c.ManifestFile, err)
		}
	}
	if !h.IsZero() {
		m.SetManifestHashes(h, h)
		return nil
	}
	// Smart sync and smart tag check out the revisions of the manifest server, not the branch.
	if c.Branch == "" || c.SmartSync || c.SmartTag != "" {
		return nil
	}
	if err := c.pinBranch(ctx, m); err != nil {
		log.Printf("Warning: the mount of branch %s has no pinned manifest for the server GC: %v", c.Branch, err)
	}
	return nil
}

// pinBranch pins the manifest of the branch to the commits it names now, so the
// mount keeps them after the branch moves.
func (c *mountRepoCmd) pinBranch(ctx context.Context, m manifestHashesSetter) error {
	start := time.Now()
	r := repo.New(c.Store, casgit.New(c.Store), c.Config.ManifestServer, c.Config.ManifestProjectName, c.Config.ManifestScheme, "", false)
	if err := r.ManifestFromBranch(ctx, c.Branch, c.Config.ManifestProjectName, "default.xml"); err != nil {
		return err
	}
	pinned := r.PinnedManifest()
	content, err := xml.MarshalIndent(pinned, "", " ")
	if err != nil {
		return fmt.Errorf("failed to encode the pinned manifest: %w", err)
	}
	h, _, err := store.StoreBlob(ctx, c.Store, content)
	if err != nil {
		return fmt.Errorf("failed to store the pinned manifest: %w", err)
	}
	m.SetManifestHashes(h, h)
	log.Printf("Pinned the manifest of branch %s: %d projects in %s", c.Branch, len(pinned.Project), time.Since(start))
	return nil
}

// setSnapshotPin passes the pin of the workspace's last snapshot on to the
// mount. It never fails the mount.
func (c *mountCmd) setSnapshotPin(ctx context.Context, m manifestHashesSetter) {
	if c.workspaces == nil || c.ConfigProvider == nil || c.Config == nil || !c.Config.GCKeepAlive || c.Config.LocalOnly {
		return
	}
	h, err := c.workspaces.SnapshotHash(c.WSName)
	if err == nil {
		err = carrySnapshotPin(ctx, c.workspaces.Store, h, m)
	}
	if err != nil {
		log.Printf("Warning: the mount of workspace %s has no pinned manifest for the server GC: %v", c.WSName, err)
	}
}

// carrySnapshotPin gives the mount the manifest hashes of the mount a
// workspace snapshot was taken from.
func carrySnapshotPin(ctx context.Context, s entities.CASStore, snapshot entities.Hash, m manifestHashesSetter) error {
	ws, err := binding.FetchObject[binding.WSSnapshot](ctx, s, snapshot)
	if err != nil {
		return fmt.Errorf("failed to fetch workspace snapshot %s: %w", snapshot, err)
	}
	if ws.MountDetails.IsZero() {
		return errors.New("the snapshot names no mount details")
	}
	md, err := binding.FetchObject[binding.MountDetails](ctx, s, ws.MountDetails)
	if err != nil {
		return fmt.Errorf("failed to fetch mount details %s: %w", ws.MountDetails, err)
	}
	if md.PinnedManifestHash.IsZero() {
		return fmt.Errorf("mount details %s name no pinned manifest", ws.MountDetails)
	}
	m.SetManifestHashes(md.ManifestHash, md.PinnedManifestHash)
	return nil
}
