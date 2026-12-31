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
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/workspaces"
)

type fakeListStore struct {
	entities.CASStore
	objects map[entities.Hash][]byte
	errs    map[entities.Hash]error
	refs    map[string]entities.Hash
}

func (f *fakeListStore) GetObject(ctx context.Context, hash entities.Hash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err, ok := f.errs[hash]; ok {
		return nil, err
	}
	if b, ok := f.objects[hash]; ok {
		return b, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeListStore) GetRefs(_ context.Context, _, _ string, refs []string) ([]entities.Hash, error) {
	out := make([]entities.Hash, len(refs))
	for i, r := range refs {
		out[i] = f.refs[r]
	}
	return out, nil
}

func (f *fakeListStore) SearchRefs(_ context.Context, _, _, prefix string, _ int) ([]entities.ProjectRefHash, error) {
	var out []entities.ProjectRefHash
	for r, h := range f.refs {
		if !h.IsZero() && strings.HasPrefix(r, prefix) {
			out = append(out, entities.ProjectRefHash{Ref: r, Hash: h})
		}
	}
	return out, nil
}

func encodeSnap(t *testing.T, snap *binding.WSSnapshot) (entities.Hash, []byte) {
	t.Helper()
	b, err := snap.EncodeBytes()
	require.NoError(t, err)
	return snap.Hash, b
}

func runList(store entities.CASStore, ctx context.Context, long bool) (string, string, error) {
	return runListWithMounts(store, ctx, long, nil, nil)
}

func runListWithMounts(
	store entities.CASStore,
	ctx context.Context,
	long bool,
	mounts []string,
	statuses map[string]binding.WorkspaceStatus,
) (string, string, error) {
	var stdout, stderr bytes.Buffer
	cmd := &listCmd{
		wsCmd:         &wsCmd{workspaces: &workspaces.Workspaces{User: "alice", Store: store}},
		long:          long,
		out:           &stdout,
		errOut:        &stderr,
		localMountsFn: func() []string { return mounts },
		readStatusFn: func(mnt string) (binding.WorkspaceStatus, error) {
			st, ok := statuses[mnt]
			if !ok {
				return binding.WorkspaceStatus{}, os.ErrPermission
			}
			return st, nil
		},
	}
	err := cmd.exec(ctx)
	return stdout.String(), stderr.String(), err
}

func TestListCmd(t *testing.T) {
	now := time.Now()
	olderHash, olderBytes := encodeSnap(t, &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Time:    now.Add(-2 * time.Hour),
	})
	newerHash, newerBytes := encodeSnap(t, &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Time:    now.Add(-10 * time.Minute),
		Mounts:  []binding.WSMount{{Host: "host-a", Path: "/src/newer", Status: binding.WSMountStatusActive, LastSync: now}},
	})

	t.Run("HealthySortedByTime", func(t *testing.T) {
		store := &fakeListStore{
			objects: map[entities.Hash][]byte{olderHash: olderBytes, newerHash: newerBytes},
			refs: map[string]entities.Hash{
				"refs/abfs/ws/user/alice/older": olderHash,
				"refs/abfs/ws/user/alice/newer": newerHash,
			},
		}
		out, errOut, err := runList(store, context.Background(), true)
		require.NoError(t, err)
		require.Empty(t, errOut)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.Len(t, lines, 2)
		require.Contains(t, lines[0], "newer")
		require.Contains(t, lines[0], "1 mount (host-a:/src/newer)")
		require.Contains(t, lines[1], "older")
	})

	t.Run("MissingSnapshotAlertsWithoutHidingHealthy", func(t *testing.T) {
		missingHash := entities.NewHash("6abfa421046d4ea0b4315527d2fd22404f782d94")
		errHash := entities.NewHash("1111111111111111111111111111111111111111")
		store := &fakeListStore{
			objects: map[entities.Hash][]byte{newerHash: newerBytes},
			errs:    map[entities.Hash]error{errHash: errors.New("connection reset by peer")},
			refs: map[string]entities.Hash{
				"refs/abfs/ws/user/alice/healthy-ws":     newerHash,
				"refs/abfs/ws/user/alice/usb_wake_lease": missingHash,
				"refs/abfs/ws/user/alice/rpc_broken_ws":  errHash,
			},
		}
		for _, long := range []bool{false, true} {
			out, errOut, err := runList(store, context.Background(), long)
			require.ErrorContains(t, err, "failed to read 2 workspace snapshot(s)")
			require.Contains(t, out, "healthy-ws")
			require.NotContains(t, out, "usb_wake_lease")
			require.Contains(t, errOut, `WARNING: workspace "usb_wake_lease" (`+missingHash.String()+`): snapshot object missing (ref may not have persisted or CAS object lost)`)
			require.Contains(t, errOut, `WARNING: workspace "rpc_broken_ws": failed to fetch snapshot `+errHash.String()+`: connection reset by peer`)
		}
	})

	t.Run("LocalMountSyncErrorWarnsOnStderr", func(t *testing.T) {
		srcHash, srcBytes := encodeSnap(t, &binding.WSSnapshot{
			Version: binding.CurrentWSSnapshotVersion,
			UUID:    "uuid-src",
			Time:    now,
			Mounts:  []binding.WSMount{{Host: "host-a", Path: "/src", Status: binding.WSMountStatusActive, LastSync: now}},
		})
		store := &fakeListStore{
			objects: map[entities.Hash][]byte{srcHash: srcBytes},
			refs:    map[string]entities.Hash{"refs/abfs/ws/user/alice/src": srcHash},
		}
		mounts := []string{"/src", "/other/src", "/unlisted", "/unreadable"}
		statuses := map[string]binding.WorkspaceStatus{
			"/src":       {Name: "src", UUID: "uuid-src", LastSyncError: "link build failed: missing blob"},
			"/other/src": {Name: "src", UUID: "uuid-other", LastSyncError: "different user workspace"},
			"/unlisted":  {Name: "not-mine", UUID: "uuid-x", LastSyncError: "unrelated mount"},
		}
		for _, long := range []bool{false, true} {
			out, errOut, err := runListWithMounts(store, context.Background(), long, mounts, statuses)
			require.NoError(t, err)
			require.Contains(t, out, "src")
			require.Equal(t, "WARNING: workspace \"src\" (/src): sync error: link build failed: missing blob\n", errOut)
		}
	})

	t.Run("LocalMountSyncErrorWithoutUUIDRequiresMatchingHash", func(t *testing.T) {
		missingHash := entities.NewHash("6abfa421046d4ea0b4315527d2fd22404f782d94")
		otherHash := entities.NewHash("2222222222222222222222222222222222222222")
		legacyHash, legacyBytes := encodeSnap(t, &binding.WSSnapshot{
			Version: binding.WSSnapshotVersionV1,
			Time:    now,
		})
		store := &fakeListStore{
			objects: map[entities.Hash][]byte{legacyHash: legacyBytes},
			refs: map[string]entities.Hash{
				"refs/abfs/ws/user/alice/broken": missingHash,
				"refs/abfs/ws/user/alice/legacy": legacyHash,
			},
		}
		mounts := []string{"/broken-own", "/broken-other", "/legacy-own", "/legacy-other"}
		statuses := map[string]binding.WorkspaceStatus{
			"/broken-own":   {Name: "broken", UUID: "uuid-1", PendingSnapshot: missingHash, LastSyncError: "own broken error"},
			"/broken-other": {Name: "broken", UUID: "uuid-2", LastSnapshot: otherHash, LastSyncError: "other instance error"},
			"/legacy-own":   {Name: "legacy", LastSnapshot: legacyHash, LastSyncError: "own legacy error"},
			"/legacy-other": {Name: "legacy", LastSnapshot: otherHash, LastSyncError: "other legacy error"},
		}
		_, errOut, err := runListWithMounts(store, context.Background(), false, mounts, statuses)
		require.ErrorContains(t, err, "failed to read 1 workspace snapshot(s)")
		require.Contains(t, errOut, "WARNING: workspace \"broken\" (/broken-own): sync error: own broken error\n")
		require.Contains(t, errOut, "WARNING: workspace \"legacy\" (/legacy-own): sync error: own legacy error\n")
		require.NotContains(t, errOut, "other instance error")
		require.NotContains(t, errOut, "other legacy error")
	})

	t.Run("HungLocalMountDoesNotBlockList", func(t *testing.T) {
		srcHash, srcBytes := encodeSnap(t, &binding.WSSnapshot{
			Version: binding.CurrentWSSnapshotVersion,
			UUID:    "uuid-src",
			Time:    now,
		})
		store := &fakeListStore{
			objects: map[entities.Hash][]byte{srcHash: srcBytes},
			refs:    map[string]entities.Hash{"refs/abfs/ws/user/alice/src": srcHash},
		}
		unblock := make(chan struct{})
		t.Cleanup(func() { close(unblock) })

		var stdout, stderr bytes.Buffer
		cmd := &listCmd{
			wsCmd:         &wsCmd{workspaces: &workspaces.Workspaces{User: "alice", Store: store}},
			out:           &stdout,
			errOut:        &stderr,
			localMountsFn: func() []string { return []string{"/hung", "/src"} },
			readTimeout:   200 * time.Millisecond,
			readStatusFn: func(mnt string) (binding.WorkspaceStatus, error) {
				if mnt == "/hung" {
					<-unblock
					return binding.WorkspaceStatus{}, nil
				}
				return binding.WorkspaceStatus{Name: "src", UUID: "uuid-src", LastSyncError: "sync boom"}, nil
			},
		}
		require.NoError(t, cmd.exec(context.Background()))
		require.Equal(t, "src\n", stdout.String())
		require.Equal(t, "WARNING: workspace \"src\" (/src): sync error: sync boom\n", stderr.String())
	})

	t.Run("ContextCanceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		store := &fakeListStore{
			refs: map[string]entities.Hash{"refs/abfs/ws/user/alice/ws1": entities.NewHash("6abfa421046d4ea0b4315527d2fd22404f782d94")},
		}
		out, errOut, err := runList(store, ctx, false)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, out)
		require.Empty(t, errOut)
	})
}
