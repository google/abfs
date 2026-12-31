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

package unmount

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/workspaces"
)

func TestUnmountReasonFlag(t *testing.T) {
	t.Run("defaults to user", func(t *testing.T) {
		require := require.New(t)
		c := NewCmd(nil)
		fl := pflag.NewFlagSet("unmount", pflag.ContinueOnError)
		c.RegisterFlags(fl)
		require.NoError(fl.Parse([]string{"/mnt/src"}))
		require.Equal(binding.WSMountInactiveReasonUser, c.unmountReason())
	})

	for _, r := range binding.WSMountUnmountReasons {
		t.Run("accepts "+r, func(t *testing.T) {
			require := require.New(t)
			c := NewCmd(nil)
			fl := pflag.NewFlagSet("unmount", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			require.NoError(fl.Parse([]string{"--reason", r, "/mnt/src"}))
			require.Equal(binding.WSMountInactiveReason(r), c.unmountReason())
		})
	}

	t.Run("rejects unknown reason", func(t *testing.T) {
		require := require.New(t)
		c := NewCmd(nil)
		fl := pflag.NewFlagSet("unmount", pflag.ContinueOnError)
		c.RegisterFlags(fl)
		require.Error(fl.Parse([]string{"--reason", "bogus", "/mnt/src"}))
	})
}

func TestStopWorkspaceSendsReasonAndDoesNotWalkUp(t *testing.T) {
	require := require.New(t)

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "nested")
	require.NoError(os.MkdirAll(childDir, 0755))

	var (
		mu             sync.Mutex
		receivedMethod string
		receivedPath   string
		receivedReason string
		callCount      int
	)
	ln, err := net.Listen("unix", filepath.Join(rootDir, entities.ABFSSocketFileName))
	require.NoError(err)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			callCount++
			receivedMethod = r.Method
			receivedPath = r.URL.Path
			receivedReason = r.URL.Query().Get("reason")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// Nested directory without its own socket must NOT hit parent mount's socket.
	c := NewCmd(nil)
	c.reasonStr = string(binding.WSMountInactiveReasonReboot)
	c.stopWorkspace(context.Background(), childDir)
	mu.Lock()
	require.Equal(0, callCount)
	mu.Unlock()

	// Mount point with its own socket receives DELETE /ws?reason=reboot.
	c.stopWorkspace(context.Background(), rootDir)
	mu.Lock()
	require.Equal(1, callCount)
	require.Equal(http.MethodDelete, receivedMethod)
	require.Equal("/ws", receivedPath)
	require.Equal("reboot", receivedReason)
	mu.Unlock()
}

type fakeUnmountStore struct {
	entities.CASStore
	mu      sync.Mutex
	objects map[entities.Hash][]byte
	refs    map[string]entities.Hash
}

func (f *fakeUnmountStore) PutObject(_ context.Context, hash entities.Hash, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[hash] = append([]byte(nil), data...)
	return nil
}

func (f *fakeUnmountStore) GetObject(_ context.Context, hash entities.Hash) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.objects[hash]; ok {
		return b, nil
	}
	return nil, entities.NotExistErrf("object %s not found", hash)
}

func (f *fakeUnmountStore) GetRefs(_ context.Context, _, _ string, refs []string) ([]entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]entities.Hash, len(refs))
	for i, r := range refs {
		out[i] = f.refs[r]
	}
	return out, nil
}

func TestRemoveWorkspaceChecksUUID(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	store := &fakeUnmountStore{
		objects: make(map[entities.Hash][]byte),
		refs:    make(map[string]entities.Hash),
	}
	wss := &workspaces.Workspaces{
		User:  "testuser",
		Store: store,
	}
	wss.XchgRef = func(_ context.Context, wsName string, hash, prevHash entities.Hash) error {
		ref := "refs/abfs/ws/user/testuser/" + wsName
		store.mu.Lock()
		defer store.mu.Unlock()
		cur := store.refs[ref]
		if cur != prevHash {
			return &entities.ErrRefMismatch{Ref: ref, Current: prevHash, Actual: cur}
		}
		if hash.IsZero() {
			delete(store.refs, ref)
		} else {
			store.refs[ref] = hash
		}
		return nil
	}

	recreatedSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "uuid-recreated",
		Time:     time.Now(),
		Snapshot: binding.Snapshot{Root: entities.EmptyDirHash},
	}
	require.NoError(wss.PutWSSnapshot(ctx, "ws1", recreatedSnap, entities.ZeroHash))

	c := NewCmd(nil)
	c.force = true

	// Stale mount with old UUID must not delete the recreated workspace.
	err := c.removeWorkspace(ctx, wss, binding.WorkspaceStatus{Name: "ws1", UUID: "uuid-old"})
	require.ErrorIs(err, workspaces.ErrWorkspaceUUIDMismatch)

	h, err := wss.SnapshotHash(ctx, "ws1")
	require.NoError(err)
	require.Equal(recreatedSnap.Hash, h)

	// Matching UUID removes the workspace.
	require.NoError(c.removeWorkspace(ctx, wss, binding.WorkspaceStatus{Name: "ws1", UUID: "uuid-recreated"}))
	_, err = wss.SnapshotHash(ctx, "ws1")
	require.True(entities.IsNotExist(err))
}
