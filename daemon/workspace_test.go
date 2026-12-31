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
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/workspaces"
)

type fakeWSStore struct {
	entities.CASStore
	mu      sync.Mutex
	objects map[entities.Hash][]byte
	refs    map[string]entities.Hash
}

func newFakeWSStore() *fakeWSStore {
	return &fakeWSStore{
		objects: make(map[entities.Hash][]byte),
		refs:    make(map[string]entities.Hash),
	}
}

func (f *fakeWSStore) PutObject(_ context.Context, hash entities.Hash, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[hash] = append([]byte(nil), data...)
	return nil
}

func (f *fakeWSStore) GetObject(_ context.Context, hash entities.Hash) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.objects[hash]; ok {
		return b, nil
	}
	return nil, entities.NotExistErrf("object %s not found", hash)
}

func (f *fakeWSStore) GetRefs(_ context.Context, _ string, _ string, refs []string) ([]entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]entities.Hash, len(refs))
	for i, r := range refs {
		out[i] = f.refs[r]
	}
	return out, nil
}

func (f *fakeWSStore) xchgRef(ref string, hash, prevHash entities.Hash) error {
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

func (f *fakeWSStore) forcePutWSSnapshot(t *testing.T, ctx context.Context, ref string, snap *binding.WSSnapshot) {
	t.Helper()
	encoded, err := snap.EncodeBytes()
	require.NoError(t, err)
	require.NoError(t, f.PutObject(ctx, snap.Hash, encoded))
	f.mu.Lock()
	f.refs[ref] = snap.Hash
	f.mu.Unlock()
}

func (f *fakeWSStore) deleteRef(ref string) {
	f.mu.Lock()
	delete(f.refs, ref)
	f.mu.Unlock()
}

type fakeWSSnapshotService struct {
	snap          binding.Snapshot
	mountDetails  *binding.MountDetails
	upgradeFn     func(binding.Snapshot) (binding.Snapshot, error)
	restoreCalls  int
	snapshotCalls int
	upgradeCalls  int
}

func (f *fakeWSSnapshotService) Snapshot(_ context.Context) (binding.Snapshot, error) {
	f.snapshotCalls++
	return f.snap, nil
}

func (f *fakeWSSnapshotService) HasLocalChanges(_ context.Context, last binding.Snapshot) (bool, error) {
	return !f.snap.Equals(last), nil
}

func (f *fakeWSSnapshotService) Restore(_ context.Context, snapshot binding.Snapshot) error {
	f.restoreCalls++
	f.snap = snapshot
	return nil
}

func (f *fakeWSSnapshotService) UpgradeSnapshot(_ context.Context, snapshot binding.Snapshot) (binding.Snapshot, error) {
	f.upgradeCalls++
	if f.upgradeFn != nil {
		return f.upgradeFn(snapshot)
	}
	return snapshot, nil
}

func (f *fakeWSSnapshotService) AddGitRepo(string, binding.GitRepo) {}
func (f *fakeWSSnapshotService) RemoveGitRepo(string)               {}
func (f *fakeWSSnapshotService) GetGitRepo(string) (binding.GitRepo, bool) {
	return binding.GitRepo{}, false
}
func (f *fakeWSSnapshotService) GetMountDetails() *binding.MountDetails {
	return f.mountDetails
}

type fakeAttachCASFS struct {
	bindcas.CASFS
}

func (fakeAttachCASFS) SetExcluded(_ string, _ bool) error {
	return nil
}

func newTestAttachEnv(t *testing.T, onXchg func(attempt int, ref string, hash, prevHash entities.Hash) error) (*workspaces.Workspaces, *fakeWSStore, *fakeWSSnapshotService, string) {
	t.Helper()
	store := newFakeWSStore()
	ws := &workspaces.Workspaces{
		User:  "testuser",
		Store: store,
	}
	ref := "refs/abfs/ws/user/testuser/ws1"
	var attempts int
	ws.XchgRef = func(_ context.Context, wsName string, hash, prevHash entities.Hash) error {
		attempts++
		r := "refs/abfs/ws/user/testuser/" + wsName
		if onXchg != nil {
			if err := onXchg(attempts, r, hash, prevHash); err != nil {
				return err
			}
		}
		return store.xchgRef(r, hash, prevHash)
	}

	md := &binding.MountDetails{HostName: "host-b"}
	md.Hash = entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	svc := &fakeWSSnapshotService{mountDetails: md}
	return ws, store, svc, ref
}

func findWSMount(mounts []binding.WSMount, host string) (binding.WSMount, bool) {
	for _, m := range mounts {
		if m.Host == host {
			return m, true
		}
	}
	return binding.WSMount{}, false
}

func TestAttachExistingWorkspace_MetadataOnlyRetry(t *testing.T) {
	ctx := context.Background()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	localSnap := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	origTime := time.Now().Add(-15 * time.Minute).Truncate(time.Second)
	oldSync := time.Now().Add(-11 * time.Minute).Truncate(time.Second)
	refreshedSync := time.Now().Add(-1 * time.Second).Truncate(time.Second)

	tests := []struct {
		name            string
		strategy        binding.PutStrategy
		initialLocal    binding.Snapshot
		expectedSnap    binding.Snapshot
		expectTimeBump  bool
		expectRestores  int
		expectSnapshots int
	}{
		{
			name:            "remote-wins",
			strategy:        binding.PutStrategyRemoteWin,
			initialLocal:    binding.Snapshot{},
			expectedSnap:    snap1,
			expectTimeBump:  false,
			expectRestores:  1,
			expectSnapshots: 0,
		},
		{
			name:            "exact-match",
			strategy:        binding.PutStrategyExactMatch,
			initialLocal:    snap1,
			expectedSnap:    snap1,
			expectTimeBump:  false,
			expectRestores:  0,
			expectSnapshots: 1,
		},
		{
			name:            "local-wins",
			strategy:        binding.PutStrategyLocalWin,
			initialLocal:    localSnap,
			expectedSnap:    localSnap,
			expectTimeBump:  true,
			expectRestores:  0,
			expectSnapshots: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			var store *fakeWSStore
			ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
				if attempt == 1 {
					// Simulate another mount pushing a heartbeat while we were attaching.
					heartbeat := &binding.WSSnapshot{
						Version:  binding.CurrentWSSnapshotVersion,
						UUID:     "ws-uuid-1",
						Time:     origTime,
						Snapshot: snap1,
						Mounts: []binding.WSMount{
							{
								MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
								Host:         "host-a",
								Path:         "/mnt/a",
								LastChange:   origTime,
								LastSync:     refreshedSync,
							},
						},
					}
					store.forcePutWSSnapshot(t, ctx, r, heartbeat)
				}
				return nil
			})
			store = st
			svc.snap = tc.initialLocal

			initial := &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "ws-uuid-1",
				Time:     origTime,
				Snapshot: snap1,
				Mounts: []binding.WSMount{
					{
						MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
						Host:         "host-a",
						Path:         "/mnt/a",
						LastChange:   origTime,
						LastSync:     oldSync,
					},
				},
			}
			store.forcePutWSSnapshot(t, ctx, ref, initial)

			active, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), tc.strategy, ws, svc, fakeAttachCASFS{})
			require.NoError(err)
			require.Equal("ws-uuid-1", active.UUID)
			require.Equal(tc.expectRestores, svc.restoreCalls, "metadata-only retry must not re-run Restore")
			require.Equal(tc.expectSnapshots, svc.snapshotCalls, "metadata-only retry must not re-run Snapshot")

			remote, err := ws.FetchWSSnapshot(ctx, "ws1")
			require.NoError(err)
			require.Equal(tc.expectedSnap, remote.Snapshot)
			if tc.expectTimeBump {
				require.True(remote.Time.After(origTime))
			} else {
				require.True(origTime.Equal(remote.Time))
			}
			require.Len(remote.Mounts, 2)
			mountA, ok := findWSMount(remote.Mounts, "host-a")
			require.True(ok)
			require.True(refreshedSync.Equal(mountA.LastSync), "concurrent mount heartbeat must be preserved")
			mountB, ok := findWSMount(remote.Mounts, "host-b")
			require.True(ok)
			mostRecent, ok := binding.MostRecentMount(remote.Mounts)
			require.True(ok)
			if tc.expectTimeBump {
				require.True(mountB.LastChange.After(origTime))
				require.Equal("host-b", mostRecent.Host)
			} else {
				require.True(mountB.LastChange.IsZero(), "non-mutating attach must not set LastChange")
				require.Equal("host-a", mostRecent.Host, "passive attach must not overtake original writer as most recent mount")
			}
		})
	}
}

func TestAttachExistingWorkspace_RemoteWinContentChangeRetriesWithRestore(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	t1 := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	t2 := time.Now().Add(-1 * time.Second).Truncate(time.Second)

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			// Another mount pushes a content update S2 while we were restoring S1.
			updated := &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "ws-uuid-1",
				Time:     t2,
				Snapshot: snap2,
				Mounts: []binding.WSMount{
					{
						MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
						Host:         "host-a",
						Path:         "/mnt/a",
						LastChange:   t2,
						LastSync:     t2,
					},
				},
			}
			store.forcePutWSSnapshot(t, ctx, r, updated)
		}
		return nil
	})
	store = st

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "ws-uuid-1",
		Time:     t1,
		Snapshot: snap1,
	})

	active, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
	require.NoError(err)
	require.Equal("ws-uuid-1", active.UUID)
	require.Equal(2, svc.restoreCalls, "content change must re-run Restore with latest remote snapshot")
	require.Equal(snap2, svc.snap, "local workdir must be restored to S2")

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snap2, remote.Snapshot, "remote S2 must not be reverted to S1")
	require.True(t2.Equal(remote.Time))
	require.Len(remote.Mounts, 2)
}

func TestAttachExistingWorkspace_ExactMatchFailsOnContentChange(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			store.forcePutWSSnapshot(t, ctx, r, &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "ws-uuid-1",
				Time:     time.Now(),
				Snapshot: snap2,
			})
		}
		return nil
	})
	store = st
	svc.snap = snap1

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "ws-uuid-1",
		Time:     time.Now(),
		Snapshot: snap1,
	})

	_, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyExactMatch, ws, svc, fakeAttachCASFS{})
	require.ErrorContains(err, "existing workdir state does not match specified workspace ws1")

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(snap2, remote.Snapshot, "remote S2 must remain untouched")
}

func TestAttachExistingWorkspace_LocalWinOverwritesOnContentChange(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}
	localSnap := binding.Snapshot{Root: entities.NewHash("3333333333333333333333333333333333333333")}

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			now := time.Now()
			store.forcePutWSSnapshot(t, ctx, r, &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "ws-uuid-1",
				Time:     now,
				Snapshot: snap2,
				Mounts: []binding.WSMount{
					{
						MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
						Host:         "host-a",
						Path:         "/mnt/a",
						LastChange:   now,
						LastSync:     now,
					},
				},
			})
		}
		return nil
	})
	store = st
	svc.snap = localSnap

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "ws-uuid-1",
		Time:     time.Now().Add(-time.Minute),
		Snapshot: snap1,
	})

	_, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyLocalWin, ws, svc, fakeAttachCASFS{})
	require.NoError(err)

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(localSnap, remote.Snapshot)
	require.Len(remote.Mounts, 2)
}

func TestAttachExistingWorkspace_ConcurrentV1UpgradeSkipsReResolve(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	v1Snap := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: entities.NewHash("1111111111111111111111111111111111111111"),
			GitDir:      "{workdir}/.git",
			ObjectsDir:  "{workdir}/.git/objects",
			PacksHash:   entities.NewHash("2222222222222222222222222222222222222222"),
			GitDirHash:  entities.NewHash("3333333333333333333333333333333333333333"),
			IndexHash:   entities.NewHash("4444444444444444444444444444444444444444"),
		}},
	}
	v2Snap := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: entities.NewHash("1111111111111111111111111111111111111111"),
			GitSnap:     entities.NewHash("5555555555555555555555555555555555555555"),
		}},
	}

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			now := time.Now()
			store.forcePutWSSnapshot(t, ctx, r, &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "winner-uuid",
				Time:     now,
				Snapshot: v2Snap,
				Mounts: []binding.WSMount{
					{
						MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
						Host:         "host-a",
						Path:         "/mnt/a",
						LastChange:   now,
						LastSync:     now,
					},
				},
			})
		}
		return nil
	})
	store = st
	svc.upgradeFn = func(binding.Snapshot) (binding.Snapshot, error) {
		return v2Snap, nil
	}

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.WSSnapshotVersionV1,
		Time:     time.Now().Add(-time.Hour),
		Snapshot: v1Snap,
	})

	active, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
	require.NoError(err)
	require.Equal("winner-uuid", active.UUID)
	require.Equal(1, svc.restoreCalls, "concurrent identical v1->v2 upgrade must not re-run Restore")
	require.Equal(1, svc.upgradeCalls, "concurrent identical v1->v2 upgrade must not re-run UpgradeSnapshot")

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal("winner-uuid", remote.UUID)
	require.Equal(v2Snap, remote.Snapshot)
	require.Len(remote.Mounts, 2)
}

func TestAttachExistingWorkspace_LegacyPreUUIDAdoptsWinnerUUID(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			now := time.Now()
			store.forcePutWSSnapshot(t, ctx, r, &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "winner-uuid",
				Time:     now,
				Snapshot: snap1,
				Mounts: []binding.WSMount{
					{
						MountDetails: entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
						Host:         "host-a",
						Path:         "/mnt/a",
						LastChange:   now,
						LastSync:     now,
					},
				},
			})
		}
		return nil
	})
	store = st

	// Legacy workspace with no UUID.
	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		Time:     time.Now().Add(-time.Hour),
		Snapshot: snap1,
	})

	active, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
	require.NoError(err)
	require.Equal("winner-uuid", active.UUID)
	require.Equal(1, svc.restoreCalls)

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal("winner-uuid", remote.UUID)
	require.Len(remote.Mounts, 2)
}

func TestAttachExistingWorkspace_UUIDMismatchStopsRetrying(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	snap2 := binding.Snapshot{Root: entities.NewHash("2222222222222222222222222222222222222222")}

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			// Workspace deleted and recreated with a different UUID.
			store.forcePutWSSnapshot(t, ctx, r, &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "recreated-uuid",
				Time:     time.Now(),
				Snapshot: snap2,
			})
		}
		return nil
	})
	store = st

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "orig-uuid",
		Time:     time.Now().Add(-time.Minute),
		Snapshot: snap1,
	})

	_, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
	require.ErrorIs(err, workspaces.ErrWorkspaceUUIDMismatch)
	require.Equal(1, svc.restoreCalls, "must fail before re-restoring a replaced workspace")

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal("recreated-uuid", remote.UUID)
	require.Equal(snap2, remote.Snapshot)
}

func TestAttachExistingWorkspace_DeletedWorkspaceStopsRetrying(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	var store *fakeWSStore
	ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
		if attempt == 1 {
			store.deleteRef(r)
		}
		return nil
	})
	store = st

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		UUID:     "ws-uuid-1",
		Time:     time.Now(),
		Snapshot: snap1,
	})

	_, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
	require.ErrorContains(err, "workspace ws1 does not exist")
}

func TestAttachExistingWorkspace_RetryExhaustionAndNonMismatchError(t *testing.T) {
	ctx := context.Background()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	t.Run("exhausts retries on persistent mismatch", func(t *testing.T) {
		require := require.New(t)
		var store *fakeWSStore
		var xchgCalls int
		ws, st, svc, ref := newTestAttachEnv(t, func(attempt int, r string, _, _ entities.Hash) error {
			xchgCalls++
			// Advance the ref on every attempt.
			store.forcePutWSSnapshot(t, ctx, r, &binding.WSSnapshot{
				Version:  binding.CurrentWSSnapshotVersion,
				UUID:     "ws-uuid-1",
				Time:     time.Now().Add(time.Duration(attempt) * time.Second),
				Snapshot: snap1,
			})
			return nil
		})
		store = st

		store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
			Version:  binding.CurrentWSSnapshotVersion,
			UUID:     "ws-uuid-1",
			Time:     time.Now(),
			Snapshot: snap1,
		})

		_, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
		var mismatchErr *entities.ErrRefMismatch
		require.ErrorAs(err, &mismatchErr)
		require.Equal(maxAttachRetries, xchgCalls)
		require.Equal(1, svc.restoreCalls)
	})

	t.Run("does not retry non-mismatch error", func(t *testing.T) {
		require := require.New(t)
		var xchgCalls int
		ws, store, svc, ref := newTestAttachEnv(t, func(int, string, entities.Hash, entities.Hash) error {
			xchgCalls++
			return errors.New("network unavailable")
		})

		store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
			Version:  binding.CurrentWSSnapshotVersion,
			UUID:     "ws-uuid-1",
			Time:     time.Now(),
			Snapshot: snap1,
		})

		_, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
		require.ErrorContains(err, "network unavailable")
		require.Equal(1, xchgCalls)
	})
}

func TestHandleDeleteWorkspace_Reasons(t *testing.T) {
	ctx := context.Background()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	setupDaemon := func(t *testing.T) (*casfs, *workspaces.Workspaces, string) {
		t.Helper()
		ws, store, svc, ref := newTestAttachEnv(t, nil)
		mountDir := t.TempDir()
		store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
			Version:  binding.CurrentWSSnapshotVersion,
			UUID:     "ws-uuid-1",
			Time:     time.Now().Add(-time.Minute),
			Snapshot: snap1,
		})
		active, err := attachExistingWorkspace(ctx, "ws1", mountDir, binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
		require.NoError(t, err)
		return &casfs{activeWS: active}, ws, mountDir
	}

	t.Run("default empty reason marks detach", func(t *testing.T) {
		require := require.New(t)
		d, ws, _ := setupDaemon(t)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/ws", nil)
		d.handleDeleteWorkspace(rec, req)
		require.Equal(http.StatusOK, rec.Code)
		require.Nil(d.activeWS)

		remote, err := ws.FetchWSSnapshot(ctx, "ws1")
		require.NoError(err)
		require.Len(remote.Mounts, 1)
		require.Equal(binding.WSMountStatusInactive, remote.Mounts[0].Status)
		require.Equal(binding.WSMountInactiveReasonDetach, remote.Mounts[0].InactiveReason)
		require.False(remote.Mounts[0].InactiveTime.IsZero())
	})

	t.Run("explicit reboot reason", func(t *testing.T) {
		require := require.New(t)
		d, ws, _ := setupDaemon(t)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/ws?reason=reboot", nil)
		d.handleDeleteWorkspace(rec, req)
		require.Equal(http.StatusOK, rec.Code)
		require.Nil(d.activeWS)

		remote, err := ws.FetchWSSnapshot(ctx, "ws1")
		require.NoError(err)
		require.Len(remote.Mounts, 1)
		require.Equal(binding.WSMountStatusInactive, remote.Mounts[0].Status)
		require.Equal(binding.WSMountInactiveReasonReboot, remote.Mounts[0].InactiveReason)
	})

	t.Run("invalid reason returns 400 and keeps workspace active", func(t *testing.T) {
		require := require.New(t)
		d, ws, _ := setupDaemon(t)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/ws?reason=not-a-reason", nil)
		d.handleDeleteWorkspace(rec, req)
		require.Equal(http.StatusBadRequest, rec.Code)
		require.NotNil(d.activeWS)

		remote, err := ws.FetchWSSnapshot(ctx, "ws1")
		require.NoError(err)
		require.Len(remote.Mounts, 1)
		require.Equal(binding.WSMountStatusActive, remote.Mounts[0].Status)
	})

	t.Run("remounting same host and path reactivates in place", func(t *testing.T) {
		require := require.New(t)
		ws, store, svc1, ref := newTestAttachEnv(t, nil)
		mountDir := t.TempDir()
		unmountTime := time.Now().Add(-5 * time.Minute).Truncate(time.Second)

		store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
			Version:  binding.CurrentWSSnapshotVersion,
			UUID:     "ws-uuid-1",
			Time:     unmountTime,
			Snapshot: snap1,
			Mounts: []binding.WSMount{
				{
					MountDetails:   entities.NewHash("1111111111111111111111111111111111111111"),
					Host:           "host-b",
					Path:           mountDir,
					Status:         binding.WSMountStatusInactive,
					InactiveReason: binding.WSMountInactiveReasonReboot,
					InactiveTime:   unmountTime,
					LastChange:     unmountTime,
					LastSync:       unmountTime,
				},
				{
					MountDetails:   entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
					Host:           "host-a",
					Path:           "/mnt/other",
					Status:         binding.WSMountStatusInactive,
					InactiveReason: binding.WSMountInactiveReasonUser,
					InactiveTime:   unmountTime,
					LastChange:     unmountTime,
					LastSync:       unmountTime,
				},
			},
		})

		_, err := attachExistingWorkspace(ctx, "ws1", mountDir, binding.PutStrategyRemoteWin, ws, svc1, fakeAttachCASFS{})
		require.NoError(err)

		remote, err := ws.FetchWSSnapshot(ctx, "ws1")
		require.NoError(err)
		require.Len(remote.Mounts, 2)

		mountB, ok := findWSMount(remote.Mounts, "host-b")
		require.True(ok)
		require.Equal(binding.WSMountStatusActive, mountB.Status)
		require.Empty(mountB.InactiveReason)
		require.True(mountB.InactiveTime.IsZero())
		require.True(mountB.LastChange.IsZero())
		require.Equal(svc1.GetMountDetails().Hash, mountB.MountDetails)

		mountA, ok := findWSMount(remote.Mounts, "host-a")
		require.True(ok)
		require.Equal(binding.WSMountStatusInactive, mountA.Status)
		require.Equal(binding.WSMountInactiveReasonUser, mountA.InactiveReason)
	})
}

func TestAttachExistingWorkspace_PreservesClonedFrom(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	ws, store, svc, ref := newTestAttachEnv(t, nil)
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}
	clonedFrom := entities.NewHash("9999999999999999999999999999999999999999")

	store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
		Version:    binding.CurrentWSSnapshotVersion,
		UUID:       "clone-uuid",
		ClonedFrom: clonedFrom,
		Time:       time.Now().Add(-time.Minute),
		Snapshot:   snap1,
	})

	active, err := attachExistingWorkspace(ctx, "ws1", t.TempDir(), binding.PutStrategyRemoteWin, ws, svc, fakeAttachCASFS{})
	require.NoError(err)
	require.Equal(clonedFrom, active.ClonedFrom)
	require.Equal(clonedFrom, active.GetStatus().ClonedFrom)

	remote, err := ws.FetchWSSnapshot(ctx, "ws1")
	require.NoError(err)
	require.Equal(clonedFrom, remote.ClonedFrom)
}

type failingAttachCASFS struct {
	bindcas.CASFS
	err error
}

func (f failingAttachCASFS) SetExcluded(_ string, _ bool) error {
	return f.err
}

func TestActivateWorkspace_WriteStatusFailureCleansUp(t *testing.T) {
	ctx := context.Background()
	snap1 := binding.Snapshot{Root: entities.NewHash("1111111111111111111111111111111111111111")}

	t.Run("existing workspace marks remote mount inactive and removes status file", func(t *testing.T) {
		require := require.New(t)
		ws, store, svc, ref := newTestAttachEnv(t, nil)
		mountDir := t.TempDir()

		store.forcePutWSSnapshot(t, ctx, ref, &binding.WSSnapshot{
			Version:  binding.CurrentWSSnapshotVersion,
			UUID:     "ws-uuid-1",
			Time:     time.Now().Add(-time.Minute),
			Snapshot: snap1,
		})

		_, err := activateWorkspace(ctx, "ws1", false, binding.PutStrategyRemoteWin, mountDir, ws, svc, failingAttachCASFS{err: errors.New("set excluded failed")})
		require.ErrorContains(err, "set excluded failed")

		// Status file must be cleaned up.
		_, statErr := os.Stat(filepath.Join(mountDir, ".abfs.ws"))
		require.ErrorIs(statErr, os.ErrNotExist)

		// Remote mount must be marked inactive so it does not block workspace removal.
		remote, err := ws.FetchWSSnapshot(ctx, "ws1")
		require.NoError(err)
		require.Empty(remote.ActiveMounts(time.Now()))
		mountB, ok := findWSMount(remote.Mounts, "host-b")
		require.True(ok)
		require.Equal(binding.WSMountStatusInactive, mountB.Status)
		require.Equal(binding.WSMountInactiveReasonShutdown, mountB.InactiveReason)
		require.NoError(ws.Remove(ctx, "ws1", entities.ZeroHash, false))
	})

	t.Run("new workspace removes partial status file without creating remote snapshot", func(t *testing.T) {
		require := require.New(t)
		ws, _, svc, _ := newTestAttachEnv(t, nil)
		mountDir := t.TempDir()

		_, err := activateWorkspace(ctx, "ws-new", true, binding.PutStrategyExactMatch, mountDir, ws, svc, failingAttachCASFS{err: errors.New("set excluded failed")})
		require.ErrorContains(err, "set excluded failed")

		_, statErr := os.Stat(filepath.Join(mountDir, ".abfs.ws"))
		require.ErrorIs(statErr, os.ErrNotExist)

		_, err = ws.SnapshotHash(ctx, "ws-new")
		require.True(entities.IsNotExist(err))
	})
}
