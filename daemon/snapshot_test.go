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
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/store/localcache"
)

type fakeObjectStore struct {
	entities.CASStore
	objects    map[entities.Hash][]byte
	putCount   int
	mapResults map[entities.Hash][]entities.Hash
}

func newFakeObjectStore() *fakeObjectStore {
	return &fakeObjectStore{
		objects:    make(map[entities.Hash][]byte),
		mapResults: make(map[entities.Hash][]entities.Hash),
	}
}

func (f *fakeObjectStore) GetObject(ctx context.Context, key entities.Hash) ([]byte, error) {
	if b, ok := f.objects[key]; ok {
		return b, nil
	}
	return nil, entities.NotExistErrf("object %s not found", key)
}

func (f *fakeObjectStore) PutObject(ctx context.Context, key entities.Hash, content []byte) error {
	f.putCount++
	f.objects[key] = content
	return nil
}

func (f *fakeObjectStore) MapResults(ctx context.Context, key entities.Hash) ([]entities.Hash, error) {
	return f.mapResults[key], nil
}

func TestUpgradeSnapshot(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	gitDirHash := entities.NewHash("3333333333333333333333333333333333333333")
	refs := []entities.Hash{entities.NewHash("5555555555555555555555555555555555555555")}
	repo1 := &gitRepo{
		workDir:          "repo1",
		gitDir:           "repo1/.git",
		objectsDir:       "repo1/.git/objects",
		cachedGitDirHash: gitDirHash,
		cachedRefs:       refs,
	}

	store := newFakeObjectStore()
	svc := &SnapshotService{
		store:    store,
		gitRepos: map[string]*gitRepo{"repo1": repo1},
	}

	v1Repo := binding.GitRepoSnapshot{
		WorkDir:     "repo1",
		WorkDirHash: entities.NewHash("1111111111111111111111111111111111111111"),
		GitDir:      "{workdir}/.git", //nolint:staticcheck
		ObjectsDir:  "{workdir}/.git/objects",
		PacksHash:   entities.NewHash("2222222222222222222222222222222222222222"),
		GitDirHash:  gitDirHash,
		IndexHash:   entities.NewHash("4444444444444444444444444444444444444444"),
	}
	v2Repo := binding.GitRepoSnapshot{
		WorkDir:     "repo2",
		WorkDirHash: entities.NewHash("6666666666666666666666666666666666666666"),
		GitSnap:     entities.NewHash("7777777777777777777777777777777777777777"),
	}
	v1 := binding.Snapshot{
		Root:      entities.EmptyDirHash,
		GitRepos:  []binding.GitRepoSnapshot{v1Repo, v2Repo},
		Conflicts: []string{"a"},
	}

	v2, err := svc.UpgradeSnapshot(ctx, v1)
	require.NoError(err)
	require.Equal(v1.Root, v2.Root)
	require.Equal(v1.Conflicts, v2.Conflicts)
	require.Len(v2.GitRepos, 2)
	require.Equal(v2Repo, v2.GitRepos[1], "v2 repos are kept as is")

	got := v2.GitRepos[0]
	require.Equal(binding.GitRepoSnapshot{
		WorkDir:     v1Repo.WorkDir,
		WorkDirHash: v1Repo.WorkDirHash,
		GitSnap:     got.GitSnap,
	}, got, "legacy fields are dropped")

	gitSnap, err := got.ResolveGitSnap(ctx, store)
	require.NoError(err)
	require.Equal("{workdir}/.git", gitSnap.GitDir)
	require.Equal(v1Repo.ObjectsDir, gitSnap.ObjectsDir)
	require.Equal(v1Repo.PacksHash, gitSnap.PacksHash)
	require.Equal(v1Repo.IndexHash, gitSnap.IndexHash)
	require.Equal(v1Repo.GitDirHash, gitSnap.GitDirHash)
	require.Equal(refs, gitSnap.Refs)
	require.Equal(got.GitSnap, repo1.cachedGitSnap.Hash, "the stored GitSnap is cached for the next snapshot")
	require.Equal(1, store.putCount)

	// Re-upgrading the same state reuses cachedGitSnap without re-putting.
	v2Again, err := svc.UpgradeSnapshot(ctx, v1)
	require.NoError(err)
	require.True(v2.Equals(v2Again))
	require.Equal(1, store.putCount)

	require.False(v1.Equals(v2), "the upgraded snapshot differs so that it gets rewritten")
}

func TestUpgradeSnapshot_GitDirMismatch(t *testing.T) {
	require := require.New(t)

	svc := &SnapshotService{
		store: newFakeObjectStore(),
		gitRepos: map[string]*gitRepo{"repo1": {
			workDir:          "repo1",
			cachedGitDirHash: entities.NewHash("9999999999999999999999999999999999999999"),
		}},
	}
	v1 := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:    "repo1",
			GitDirHash: entities.NewHash("3333333333333333333333333333333333333333"),
		}},
	}
	_, err := svc.UpgradeSnapshot(context.Background(), v1)
	require.ErrorIs(err, errGitDirMismatch)
	require.ErrorContains(err, "git-dir is not at")

	v1.GitRepos[0].WorkDir = "unknown"
	_, err = svc.UpgradeSnapshot(context.Background(), v1)
	require.ErrorIs(err, errGitDirMismatch)
}

func TestResolveExistingSnapshot_ExactMatchV1(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	mountPoint := t.TempDir()
	workDirHash := entities.NewHash("1111111111111111111111111111111111111111")
	packsHash := entities.NewHash("2222222222222222222222222222222222222222")
	gitDirHash := entities.NewHash("3333333333333333333333333333333333333333")
	headTreeHash := entities.NewHash("4444444444444444444444444444444444444444")
	refs := []entities.Hash{entities.NewHash("5555555555555555555555555555555555555555")}

	store := newFakeObjectStore()
	fakeFS := &fakeSnapshotCASFS{
		hashes: map[string]entities.Hash{
			mountPoint:   entities.EmptyDirHash,
			"repo1":      workDirHash,
			"repo1/.git": gitDirHash,
			path.Join(mountPoint, "repo1/.git/objects/pack"): packsHash,
		},
	}
	svc := &SnapshotService{
		casfs:      fakeFS,
		store:      store,
		mountPoint: mountPoint,
		gitRepos: map[string]*gitRepo{
			"repo1": {
				workDir:          "repo1",
				gitDir:           "repo1/.git",
				objectsDir:       "repo1/.git/objects",
				cachedGitDirHash: gitDirHash,
				cachedHeadTree:   headTreeHash,
				cachedRefs:       refs,
				indexSnap: indexSnapCache{
					indexMTime:   time.Now(),
					headTreeHash: headTreeHash,
					snapHash:     binding.EmptyIndexSnapObject.Hash,
				},
			},
		},
	}
	c := &casfs{snapshotService: svc}

	v1Repo := binding.GitRepoSnapshot{
		WorkDir:     "repo1",
		WorkDirHash: workDirHash,
		GitDir:      "{workdir}/.git", //nolint:staticcheck
		ObjectsDir:  "{workdir}/.git/objects",
		PacksHash:   packsHash,
		GitDirHash:  gitDirHash,
		IndexHash:   binding.EmptyIndexSnapObject.Hash,
	}
	v1WS := &binding.WSSnapshot{
		Version: binding.WSSnapshotVersionV1,
		Snapshot: binding.Snapshot{
			Root:     entities.EmptyDirHash,
			GitRepos: []binding.GitRepoSnapshot{v1Repo},
		},
	}

	// Exact match against a matching v1 workspace snapshot upgrades before comparing and returns v2.
	finalSnap, err := c.resolveExistingSnapshot(ctx, "ws1", v1WS, binding.PutStrategyExactMatch)
	require.NoError(err)
	require.Len(finalSnap.GitRepos, 1)
	require.False(finalSnap.GitRepos[0].GitSnap.IsZero())
	gitSnap, err := finalSnap.GitRepos[0].ResolveGitSnap(ctx, store)
	require.NoError(err)
	require.Equal("{workdir}/.git", gitSnap.GitDir)
	require.Equal(v1Repo.ObjectsDir, gitSnap.ObjectsDir)
	require.Equal(v1Repo.PacksHash, gitSnap.PacksHash)
	require.Equal(v1Repo.IndexHash, gitSnap.IndexHash)
	require.Equal(v1Repo.GitDirHash, gitSnap.GitDirHash)
	require.Equal(refs, gitSnap.Refs)

	// Exact match against a matching v2 workspace snapshot also succeeds.
	v2WS := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		Snapshot: finalSnap,
	}
	v2Result, err := c.resolveExistingSnapshot(ctx, "ws1", v2WS, binding.PutStrategyExactMatch)
	require.NoError(err)
	require.True(finalSnap.Equals(v2Result))

	// Mismatched v1 git-dir hash reports a workdir mismatch error.
	diffGitDirWS := *v1WS
	diffGitDirWS.Snapshot = binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     v1Repo.WorkDir,
			WorkDirHash: v1Repo.WorkDirHash,
			GitDir:      "{workdir}/.git",
			ObjectsDir:  v1Repo.ObjectsDir,
			PacksHash:   v1Repo.PacksHash,
			GitDirHash:  entities.NewHash("9999999999999999999999999999999999999999"),
			IndexHash:   v1Repo.IndexHash,
		}},
	}
	_, err = c.resolveExistingSnapshot(ctx, "ws1", &diffGitDirWS, binding.PutStrategyExactMatch)
	require.ErrorContains(err, "existing workdir state does not match specified workspace ws1")

	// Missing local repo for a v1 workspace snapshot also reports a workdir mismatch error.
	missingRepoWS := *v1WS
	missingRepoWS.Snapshot = binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "missing",
			WorkDirHash: v1Repo.WorkDirHash,
			GitDir:      "{workdir}/.git",
			ObjectsDir:  v1Repo.ObjectsDir,
			PacksHash:   v1Repo.PacksHash,
			GitDirHash:  v1Repo.GitDirHash,
			IndexHash:   v1Repo.IndexHash,
		}},
	}
	_, err = c.resolveExistingSnapshot(ctx, "ws1", &missingRepoWS, binding.PutStrategyExactMatch)
	require.ErrorContains(err, "existing workdir state does not match specified workspace ws1")

	// Same git-dir hash but different packs hash reports a workdir mismatch error.
	diffPacksWS := *v1WS
	diffPacksWS.Snapshot = binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     v1Repo.WorkDir,
			WorkDirHash: v1Repo.WorkDirHash,
			GitDir:      "{workdir}/.git",
			ObjectsDir:  v1Repo.ObjectsDir,
			PacksHash:   entities.NewHash("8888888888888888888888888888888888888888"),
			GitDirHash:  v1Repo.GitDirHash,
			IndexHash:   v1Repo.IndexHash,
		}},
	}
	_, err = c.resolveExistingSnapshot(ctx, "ws1", &diffPacksWS, binding.PutStrategyExactMatch)
	require.ErrorContains(err, "existing workdir state does not match specified workspace ws1")

	// Non-mismatch upgrade errors (e.g. store failure) are surfaced as upgrade errors.
	diffGitSnap, err := diffPacksWS.Snapshot.GitRepos[0].ResolveGitSnap(ctx, store)
	require.NoError(err)
	diffGitSnap.Refs = refs
	require.NoError(diffGitSnap.Encode())
	svc.gitRepos["repo1"].cachedGitSnap = gitSnap
	svc.store = &selectivePutErrStore{
		fakeObjectStore: store,
		failHash:        diffGitSnap.Hash,
		err:             errors.New("disk full"),
	}
	_, err = c.resolveExistingSnapshot(ctx, "ws1", &diffPacksWS, binding.PutStrategyExactMatch)
	require.ErrorContains(err, "failed to upgrade workspace ws1 snapshot to v2")
	require.ErrorContains(err, "disk full")
	svc.store = store

	// LocalWin against a mismatched v1 workspace snapshot returns the current v2 snapshot.
	localWinSnap, err := c.resolveExistingSnapshot(ctx, "ws1", &diffGitDirWS, binding.PutStrategyLocalWin)
	require.NoError(err)
	require.True(finalSnap.Equals(localWinSnap))
}

func TestExistingSnapshotChanged(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	store := newFakeObjectStore()
	workDirHash := entities.NewHash("1111111111111111111111111111111111111111")
	packsHash := entities.NewHash("2222222222222222222222222222222222222222")
	gitDirHash := entities.NewHash("3333333333333333333333333333333333333333")
	refs := []entities.Hash{entities.NewHash("5555555555555555555555555555555555555555")}

	gitSnap := &binding.GitSnap{
		Version:    binding.CurrentGitSnapVersion,
		GitDir:     "{workdir}/.git",
		ObjectsDir: "{workdir}/.git/objects",
		PacksHash:  packsHash,
		IndexHash:  binding.EmptyIndexSnapObject.Hash,
		GitDirHash: gitDirHash,
		Refs:       refs,
	}
	gitSnapBytes, err := gitSnap.EncodeBytes()
	require.NoError(err)
	require.NoError(store.PutObject(ctx, gitSnap.Hash, gitSnapBytes))

	diffGitSnap := &binding.GitSnap{
		Version:    binding.CurrentGitSnapVersion,
		GitDir:     "{workdir}/.git",
		ObjectsDir: "{workdir}/.git/objects",
		PacksHash:  entities.NewHash("8888888888888888888888888888888888888888"),
		IndexHash:  binding.EmptyIndexSnapObject.Hash,
		GitDirHash: gitDirHash,
		Refs:       refs,
	}
	diffGitSnapBytes, err := diffGitSnap.EncodeBytes()
	require.NoError(err)
	require.NoError(store.PutObject(ctx, diffGitSnap.Hash, diffGitSnapBytes))

	v1WS := &binding.WSSnapshot{
		Version: binding.WSSnapshotVersionV1,
		Snapshot: binding.Snapshot{
			Root: entities.EmptyDirHash,
			GitRepos: []binding.GitRepoSnapshot{{
				WorkDir:     "repo1",
				WorkDirHash: workDirHash,
				GitDir:      "{workdir}/.git",
				ObjectsDir:  "{workdir}/.git/objects",
				PacksHash:   packsHash,
				GitDirHash:  gitDirHash,
				IndexHash:   binding.EmptyIndexSnapObject.Hash,
			}},
		},
	}
	v2Snap := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: workDirHash,
			GitSnap:     gitSnap.Hash,
		}},
	}
	v2WS := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		Snapshot: v2Snap,
	}

	diffRootSnap := v2Snap
	diffRootSnap.Root = entities.NewHash("9999999999999999999999999999999999999999")

	diffWorkDirSnap := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: entities.NewHash("7777777777777777777777777777777777777777"),
			GitSnap:     gitSnap.Hash,
		}},
	}
	diffGitStateSnap := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: workDirHash,
			GitSnap:     diffGitSnap.Hash,
		}},
	}
	diffConflictsSnap := v2Snap
	diffConflictsSnap.Conflicts = []string{"file.txt"}

	// Non-LocalWin strategies never change snapshot content, including v1->v2 upgrades.
	require.False(existingSnapshotChanged(ctx, store, v1WS, v2Snap, binding.PutStrategyRemoteWin))
	require.False(existingSnapshotChanged(ctx, store, v2WS, v2Snap, binding.PutStrategyRemoteWin))
	require.False(existingSnapshotChanged(ctx, store, v1WS, v2Snap, binding.PutStrategyExactMatch))
	require.False(existingSnapshotChanged(ctx, store, v2WS, v2Snap, binding.PutStrategyExactMatch))

	// LocalWin against v2 reports changes only when the snapshot differs.
	require.False(existingSnapshotChanged(ctx, store, v2WS, v2Snap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, store, v2WS, diffRootSnap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, store, v2WS, diffGitStateSnap, binding.PutStrategyLocalWin))

	// LocalWin against v1 compares logical content so a pure v1->v2 upgrade does not count as changed.
	require.False(existingSnapshotChanged(ctx, store, v1WS, v2Snap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, store, v1WS, diffRootSnap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, store, v1WS, diffWorkDirSnap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, store, v1WS, diffGitStateSnap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, store, v1WS, diffConflictsSnap, binding.PutStrategyLocalWin))
	require.True(existingSnapshotChanged(ctx, nil, v1WS, v2Snap, binding.PutStrategyLocalWin))
}

type selectivePutErrStore struct {
	*fakeObjectStore
	failHash entities.Hash
	err      error
}

func (s *selectivePutErrStore) PutObject(ctx context.Context, key entities.Hash, content []byte) error {
	if key == s.failHash {
		return s.err
	}
	return s.fakeObjectStore.PutObject(ctx, key, content)
}

type countingLocalCacheStore struct {
	entities.CASStore
	lc       *localcache.LocalCache
	mu       sync.Mutex
	putCount map[entities.Hash]int
}

func (s *countingLocalCacheStore) GetObject(ctx context.Context, key entities.Hash) ([]byte, error) {
	return s.lc.GetObject(ctx, key)
}

func (s *countingLocalCacheStore) PutObject(ctx context.Context, key entities.Hash, content []byte) error {
	s.mu.Lock()
	s.putCount[key]++
	s.mu.Unlock()
	return s.lc.PutObject(ctx, key, content)
}

func TestSnapshot_RestoresEvictedGitSnap(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	lc, err := localcache.NewCache(t.TempDir(), localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
	require.NoError(err)
	defer func() { _ = lc.Close() }()

	store := &countingLocalCacheStore{
		lc:       lc,
		putCount: make(map[entities.Hash]int),
	}

	mountPoint := t.TempDir()
	workDirHash := entities.NewHash("1111111111111111111111111111111111111111")
	packsHash := entities.NewHash("2222222222222222222222222222222222222222")
	gitDirHash := entities.NewHash("3333333333333333333333333333333333333333")
	headTreeHash := entities.NewHash("4444444444444444444444444444444444444444")
	refs := []entities.Hash{entities.NewHash("5555555555555555555555555555555555555555")}

	fakeFS := &fakeSnapshotCASFS{
		hashes: map[string]entities.Hash{
			mountPoint:   entities.EmptyDirHash,
			"repo1":      workDirHash,
			"repo1/.git": gitDirHash,
			path.Join(mountPoint, "repo1/.git/objects/pack"): packsHash,
		},
	}
	svc := &SnapshotService{
		casfs:      fakeFS,
		store:      store,
		localCache: lc,
		mountPoint: mountPoint,
		gitRepos: map[string]*gitRepo{
			"repo1": {
				workDir:          "repo1",
				gitDir:           "repo1/.git",
				objectsDir:       "repo1/.git/objects",
				cachedGitDirHash: gitDirHash,
				cachedHeadTree:   headTreeHash,
				cachedRefs:       refs,
				indexSnap: indexSnapCache{
					indexMTime:   time.Now(),
					headTreeHash: headTreeHash,
					snapHash:     binding.EmptyIndexSnapObject.Hash,
				},
			},
		},
	}

	// First snapshot stores GitSnap in localCache.
	snap1, err := svc.Snapshot(ctx)
	require.NoError(err)
	require.Len(snap1.GitRepos, 1)
	gitSnapHash := snap1.GitRepos[0].GitSnap
	require.Equal(1, store.putCount[gitSnapHash])
	has, err := lc.HasObject(ctx, gitSnapHash)
	require.NoError(err)
	require.True(has)

	// Second snapshot with GitSnap still in localCache reuses cachedGitSnap without re-putting.
	snap2, err := svc.Snapshot(ctx)
	require.NoError(err)
	require.True(snap1.Equals(snap2))
	require.Equal(1, store.putCount[gitSnapHash])

	// Simulate local GC sweeping / evicting the GitSnap object.
	require.NoError(lc.RemoveObject(ctx, gitSnapHash))
	has, err = lc.HasObject(ctx, gitSnapHash)
	require.NoError(err)
	require.False(has)

	// Next snapshot detects the missing local object and re-stores GitSnap.
	snap3, err := svc.Snapshot(ctx)
	require.NoError(err)
	require.True(snap1.Equals(snap3))
	require.Equal(2, store.putCount[gitSnapHash])
	has, err = lc.HasObject(ctx, gitSnapHash)
	require.NoError(err)
	require.True(has)

	// Evict again and verify UpgradeSnapshot also re-stores the missing GitSnap.
	require.NoError(lc.RemoveObject(ctx, gitSnapHash))
	v1 := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: workDirHash,
			GitDir:      "{workdir}/.git",
			ObjectsDir:  "{workdir}/.git/objects",
			PacksHash:   packsHash,
			GitDirHash:  gitDirHash,
			IndexHash:   binding.EmptyIndexSnapObject.Hash,
		}},
	}
	upgraded, err := svc.UpgradeSnapshot(ctx, v1)
	require.NoError(err)
	require.True(snap1.Equals(upgraded))
	require.Equal(3, store.putCount[gitSnapHash])
	has, err = lc.HasObject(ctx, gitSnapHash)
	require.NoError(err)
	require.True(has)
}

type fakeRestoreMount struct {
	filesystem.HTTPMount
	mu          sync.Mutex
	loadedTrees []entities.Hash
}

func (f *fakeRestoreMount) LoadTreeDigestMap(ctx context.Context, tree entities.Hash) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadedTrees = append(f.loadedTrees, tree)
	return nil
}

type fakeRestoreCASFS struct {
	bindcas.CASFS
	mu     sync.Mutex
	hashes map[string]entities.Hash
}

func (f *fakeRestoreCASFS) Hash(p string) (entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h, ok := f.hashes[p]; ok {
		return h, nil
	}
	return entities.EmptyDirHash, nil
}

func (f *fakeRestoreCASFS) SetHash(p string, h entities.Hash) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hashes[p] = h
	return nil
}

func (f *fakeRestoreCASFS) SetDeepTree(p string, h entities.Hash) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hashes[p] = h
	return nil
}

func TestRestore_LoadsTreeDigestMap(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	mountPoint := t.TempDir()
	t.Chdir(mountPoint)

	fakeFS := &fakeRestoreCASFS{hashes: make(map[string]entities.Hash)}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := newFakeObjectStore()

	workDirHash := entities.NewHash("1111111111111111111111111111111111111111")
	headTreeHash := entities.NewHash("2222222222222222222222222222222222222222")
	commitHash := entities.NewHash("3333333333333333333333333333333333333333")
	gitDirHash := entities.NewHash("4444444444444444444444444444444444444444")
	packsHash := entities.NewHash("5555555555555555555555555555555555555555")

	commitBody := fmt.Sprintf("tree %s\nauthor A <a@b.c> 1 +0000\ncommitter A <a@b.c> 1 +0000\n\nmsg\n", headTreeHash)
	commitEncoded := fmt.Sprintf("commit %d\x00%s", len(commitBody), commitBody)
	require.NoError(store.PutObject(ctx, commitHash, []byte(commitEncoded)))

	for _, treeHash := range []entities.Hash{workDirHash, headTreeHash} {
		dt := &gitobjects.DeepTreeObject{
			DeepTree: entities.DeepTree{
				Entries: []*entities.DeepEntry{{
					Mode: entities.FileModeDir,
					Hash: treeHash,
					Size: 1,
				}},
			},
		}
		require.NoError(dt.Encode())
		require.NoError(store.PutObject(ctx, dt.Hash, dt.Encoded))

		req := &binding.DeepTreeRequest{
			Version: binding.CurrentDeepTreeRequestVersion,
			Tree:    treeHash,
		}
		require.NoError(req.Encode())
		store.mapResults[req.Hash] = []entities.Hash{dt.Hash}
	}

	require.NoError(store.PutObject(ctx, binding.EmptyIndexSnapObject.Hash, binding.EmptyIndexSnapContent))

	gitSnap := &binding.GitSnap{
		Version:    binding.CurrentGitSnapVersion,
		GitDir:     "{workdir}/.git",
		ObjectsDir: "{workdir}/.git/objects",
		PacksHash:  packsHash,
		GitDirHash: gitDirHash,
		IndexHash:  binding.EmptyIndexSnapObject.Hash,
		Refs:       []entities.Hash{commitHash},
	}
	gitSnapBytes, err := gitSnap.EncodeBytes()
	require.NoError(err)
	require.NoError(store.PutObject(ctx, gitSnap.Hash, gitSnapBytes))

	gitDirAbs := filepath.Join(mountPoint, "repo1", ".git")
	require.NoError(os.MkdirAll(gitDirAbs, 0755))
	require.NoError(os.WriteFile(filepath.Join(gitDirAbs, "HEAD"), []byte(commitHash.String()+"\n"), 0644))

	mnt := &fakeRestoreMount{}
	svc := &SnapshotService{
		mnt:          mnt,
		casfs:        fakeFS,
		store:        store,
		git:          casgit.New(store),
		mountPoint:   mountPoint,
		mountDetails: &binding.MountDetails{Config: &instance.Config{}},
		gitRepos: map[string]*gitRepo{
			"repo1": {
				workDir:    "repo1",
				gitDir:     "repo1/.git",
				objectsDir: "repo1/.git/objects",
				indexSnap: indexSnapCache{
					headTreeHash: headTreeHash,
					snapHash:     binding.EmptyIndexSnapObject.Hash,
				},
			},
		},
	}

	require.NoError(os.MkdirAll(filepath.Join(mountPoint, "repo1", ".git", "objects", "pack"), 0755))

	snap := binding.Snapshot{
		Root: entities.EmptyDirHash,
		GitRepos: []binding.GitRepoSnapshot{{
			WorkDir:     "repo1",
			WorkDirHash: workDirHash,
			GitSnap:     gitSnap.Hash,
		}},
	}

	require.NoError(svc.Restore(ctx, snap))
	require.Equal([]entities.Hash{headTreeHash}, mnt.loadedTrees)
}

type errInjectCASFS struct {
	*fakeSnapshotCASFS
	errs map[string]error
}

func (f *errInjectCASFS) Hash(p string) (entities.Hash, error) {
	if err, ok := f.errs[p]; ok {
		return entities.Hash{}, err
	}
	return f.fakeSnapshotCASFS.Hash(p)
}

func TestSnapshotService_HasLocalChanges(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	lc, err := localcache.NewCache(t.TempDir(), localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
	require.NoError(err)
	defer func() { _ = lc.Close() }()

	store := &countingLocalCacheStore{
		lc:       lc,
		putCount: make(map[entities.Hash]int),
	}

	mountPoint := t.TempDir()
	rootHash := entities.NewHash("0000000000000000000000000000000000000001")
	r1Work := entities.NewHash("1111111111111111111111111111111111111111")
	r1Packs := entities.NewHash("2222222222222222222222222222222222222222")
	r1GitDir := entities.NewHash("3333333333333333333333333333333333333333")
	r1Head := entities.NewHash("4444444444444444444444444444444444444444")
	r2Work := entities.NewHash("5555555555555555555555555555555555555555")
	r2Packs := entities.NewHash("6666666666666666666666666666666666666666")
	r2GitDir := entities.NewHash("7777777777777777777777777777777777777777")
	r2Head := entities.NewHash("8888888888888888888888888888888888888888")
	otherHash := entities.NewHash("9999999999999999999999999999999999999999")

	r1PacksPath := path.Join(mountPoint, "repo1/.git/objects/pack")
	r2PacksPath := path.Join(mountPoint, "repo2/.git/objects/pack")
	fakeFS := &errInjectCASFS{
		fakeSnapshotCASFS: &fakeSnapshotCASFS{
			hashes: map[string]entities.Hash{
				mountPoint:   rootHash,
				"repo1":      r1Work,
				"repo1/.git": r1GitDir,
				r1PacksPath:  r1Packs,
				"repo2":      r2Work,
				"repo2/.git": r2GitDir,
				r2PacksPath:  r2Packs,
			},
		},
		errs: make(map[string]error),
	}

	svc := &SnapshotService{
		casfs:      fakeFS,
		store:      store,
		localCache: lc,
		mountPoint: mountPoint,
		gitRepos: map[string]*gitRepo{
			"repo1": {
				workDir:          "repo1",
				gitDir:           "repo1/.git",
				objectsDir:       "repo1/.git/objects",
				packsDir:         r1PacksPath,
				cachedGitDirHash: r1GitDir,
				cachedHeadTree:   r1Head,
				indexSnap: indexSnapCache{
					indexMTime:   time.Now(),
					headTreeHash: r1Head,
					snapHash:     binding.EmptyIndexSnapObject.Hash,
				},
			},
			"repo2": {
				workDir:          "repo2",
				gitDir:           "repo2/.git",
				objectsDir:       "repo2/.git/objects",
				packsDir:         r2PacksPath,
				cachedGitDirHash: r2GitDir,
				cachedHeadTree:   r2Head,
				indexSnap: indexSnapCache{
					indexMTime:   time.Now(),
					headTreeHash: r2Head,
					snapHash:     binding.EmptyIndexSnapObject.Hash,
				},
			},
		},
	}

	snap, err := svc.Snapshot(ctx)
	require.NoError(err)
	require.Len(snap.GitRepos, 2)

	// Unchanged dir hashes report no local changes and do not write objects.
	changed, err := svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.False(changed)
	require.Equal(1, store.putCount[snap.GitRepos[0].GitSnap])
	require.Equal(1, store.putCount[snap.GitRepos[1].GitSnap])

	// Root dir hash change is detected.
	fakeFS.hashes[mountPoint] = otherHash
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.True(changed)
	fakeFS.hashes[mountPoint] = rootHash

	// Workdir hash change is detected.
	fakeFS.hashes["repo2"] = otherHash
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.True(changed)
	fakeFS.hashes["repo2"] = r2Work

	// Packs dir hash change is detected.
	fakeFS.hashes[r1PacksPath] = otherHash
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.True(changed)
	fakeFS.hashes[r1PacksPath] = r1Packs

	// Git-dir hash change is detected.
	fakeFS.hashes["repo1/.git"] = otherHash
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.True(changed)
	fakeFS.hashes["repo1/.git"] = r1GitDir

	// Repo removed on disk (ENOENT) triggers full snapshot fallback.
	delete(fakeFS.hashes, "repo2")
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.True(changed)
	fakeFS.hashes["repo2"] = r2Work

	// Non-ENOENT error from Hash propagates instead of reporting no change.
	ioErr := errors.New("xattr io error")
	fakeFS.errs["repo2"] = ioErr
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.ErrorIs(err, ioErr)
	require.False(changed)
	delete(fakeFS.errs, "repo2")

	// Existing conflicts alone do not count as a local dir change.
	withConflicts := snap
	withConflicts.Conflicts = []string{"a.txt"}
	changed, err = svc.HasLocalChanges(ctx, withConflicts)
	require.NoError(err)
	require.False(changed)

	// Mismatched/v1 GitSnap fall back to full snapshot.

	v1Snap := binding.Snapshot{
		Root: snap.Root,
		GitRepos: []binding.GitRepoSnapshot{
			{WorkDir: "repo1", WorkDirHash: r1Work},
			{WorkDir: "repo2", WorkDirHash: r2Work},
		},
	}
	changed, err = svc.HasLocalChanges(ctx, v1Snap)
	require.NoError(err)
	require.True(changed)

	staleGitSnap := binding.Snapshot{
		Root: snap.Root,
		GitRepos: []binding.GitRepoSnapshot{
			{WorkDir: "repo1", WorkDirHash: r1Work, GitSnap: otherHash},
			snap.GitRepos[1],
		},
	}
	changed, err = svc.HasLocalChanges(ctx, staleGitSnap)
	require.NoError(err)
	require.True(changed)

	// Unsorted / duplicate last.GitRepos falls back to full snapshot.
	unsorted := binding.Snapshot{
		Root:     snap.Root,
		GitRepos: []binding.GitRepoSnapshot{snap.GitRepos[1], snap.GitRepos[0]},
	}
	changed, err = svc.HasLocalChanges(ctx, unsorted)
	require.NoError(err)
	require.True(changed)

	// Adding or removing a repo is detected.
	svc.AddGitRepo("repo3", binding.GitRepo{GitDir: "repo3/.git", ObjectsDir: "repo3/.git/objects"})
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.True(changed)
	svc.RemoveGitRepo("repo3")

	// Back to matching state.
	changed, err = svc.HasLocalChanges(ctx, snap)
	require.NoError(err)
	require.False(changed)

	// Canceled context returns context error.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	changed, err = svc.HasLocalChanges(canceledCtx, snap)
	require.ErrorIs(err, context.Canceled)
	require.False(changed)
}
