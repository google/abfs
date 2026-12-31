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
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	casdir "github.com/google/abfs/cas/fs"
	casioctl "github.com/google/abfs/cas/fs/ioctl"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/store/localcache"
)

type fakeNodeState struct {
	loaded      bool
	dirty       bool
	notExcluded bool
	hash        entities.Hash
	err         error
}

type fakeCASFS struct {
	bindcas.CASFS
	mu             sync.Mutex
	nodes          map[string]fakeNodeState
	hashedDirtyDir []string
}

func (f *fakeCASFS) Loaded(p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.nodes[p]; ok {
		if st.err != nil {
			return false, st.err
		}
		return st.loaded, nil
	}
	return true, nil
}

func (f *fakeCASFS) Excluded(p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.nodes[p]; ok {
		return !st.notExcluded, nil
	}
	return true, nil
}

func (f *fakeCASFS) Dirty(p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.nodes[p]; ok {
		if st.err != nil {
			return false, st.err
		}
		return st.dirty, nil
	}
	return false, nil
}

func (f *fakeCASFS) Hash(p string) (entities.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.nodes[p]; ok {
		if st.err != nil {
			return entities.Hash{}, st.err
		}
		if st.dirty {
			f.hashedDirtyDir = append(f.hashedDirtyDir, p)
		}
		return st.hash, nil
	}
	return entities.EmptyDirHash, nil
}

type fakeRemoteStore struct {
	entities.CASStore
	mu              sync.RWMutex
	remote          map[entities.Hash]bool
	objects         map[entities.Hash][]byte
	forbidGetObject map[entities.Hash]error
	local           *localcache.LocalCache
}

func (s *fakeRemoteStore) Local() *localcache.LocalCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.local == nil {
		dir, err := os.MkdirTemp("", "ka-localcache-*")
		if err != nil {
			panic(err)
		}
		lc, err := localcache.NewCache(dir, localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
		if err != nil {
			panic(err)
		}
		for h, data := range s.objects {
			if err := lc.PutObject(context.Background(), h, data); err != nil {
				panic(err)
			}
		}
		s.local = lc
	}
	return s.local
}

func (s *fakeRemoteStore) IsObjectLocalOnly(_ context.Context, h entities.Hash) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.forbidGetObject != nil {
		if err, bad := s.forbidGetObject[h]; bad {
			return false, err
		}
	}
	return !s.remote[h], nil
}

func (s *fakeRemoteStore) GetObject(_ context.Context, h entities.Hash) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.forbidGetObject != nil {
		if err, bad := s.forbidGetObject[h]; bad {
			return nil, err
		}
	}
	if s.objects != nil {
		if data, ok := s.objects[h]; ok {
			return data, nil
		}
	}
	return nil, os.ErrNotExist
}

func (s *fakeRemoteStore) PutObject(ctx context.Context, h entities.Hash, content []byte) error {
	lc := s.Local()
	s.mu.Lock()
	if s.objects == nil {
		s.objects = make(map[entities.Hash][]byte)
	}
	s.objects[h] = content
	s.mu.Unlock()
	return lc.PutObject(ctx, h, content)
}

func testHash(label string) entities.Hash {
	return entities.Hash(sha1.Sum([]byte(label)))
}

func startFakeCachemanServer(t *testing.T) (*client.Client, func() []entities.Hash, <-chan uint64) {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "ka-cm-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	var (
		mu       sync.Mutex
		kept     []entities.Hash
		released = make(chan uint64, 4)
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/local-gc/acquire-lease", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.ScanLeaseResp{LeaseID: 42})
	})
	mux.HandleFunc("/local-gc/release-lease", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.ScanLeaseReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(true)
		select {
		case released <- req.LeaseID:
		default:
		}
	})
	mux.HandleFunc("/keep-alive-many", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.KeepAliveManyReq
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		kept = append(kept, req.Hashes...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(true)
	})

	ln, err := net.Listen("unix", filepath.Join(sockDir, "http.socket"))
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	cli := client.NewClient(sockDir, 5*time.Second)
	t.Cleanup(func() { _ = cli.Close() })

	getKept := func() []entities.Hash {
		mu.Lock()
		defer mu.Unlock()
		out := make([]entities.Hash, len(kept))
		copy(out, kept)
		return out
	}
	return cli, getKept, released
}

func TestKeepAliveScan_RepoAndExcludedContainers(t *testing.T) {
	mountPoint := t.TempDir()

	mustMkdirAll := func(rel string) string {
		full := filepath.Join(mountPoint, rel)
		require.NoError(t, os.MkdirAll(full, 0755))
		return full
	}
	mustWriteFile := func(rel string) string {
		full := filepath.Join(mountPoint, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte("data"), 0644))
		return full
	}

	// 1. .repo/projects/a/b/c.git with excluded Not-Remote index file
	gitDir := mustMkdirAll(".repo/projects/a/b/c.git")
	indexFile := mustWriteFile(".repo/projects/a/b/c.git/index")

	// 2. .repo/project-objects/platform/c.git/objects/pack with a Not-Remote packfile
	dirtyPackDir := mustMkdirAll(".repo/project-objects/platform/c.git/objects/pack")
	localPackFile := mustWriteFile(".repo/project-objects/platform/c.git/objects/pack/local.pack")

	// 3. Clean remote .repo/project-objects/platform/clean.git/objects/pack and .repo/manifests
	//    which SHOULD be pruned with filepath.SkipDir.
	cleanPackDir := mustMkdirAll(".repo/project-objects/platform/clean.git/objects/pack")
	prunedPackFile := mustWriteFile(".repo/project-objects/platform/clean.git/objects/pack/remote.pack")
	manifestsDir := mustMkdirAll(".repo/manifests")
	prunedManifestFile := mustWriteFile(".repo/manifests/default.xml")

	// 4. Worktree at a/b/c whose ancestor dirs a and a/b are loaded, clean, and remote.
	worktreeDir := mustMkdirAll("a/b/c")
	worktreeLocalFile := mustWriteFile("a/b/c/local.txt")

	// 5. Chroot at mychroot with its own .repo/projects/x/y/z.git and worktree mychroot/x/y/z.
	mustMkdirAll("mychroot/.repo/projects/x/y/z.git")
	chrootWorktreeDir := mustMkdirAll("mychroot/x/y/z")
	chrootLocalFile := mustWriteFile("mychroot/x/y/z/chroot_local.txt")

	hRemoteTree := testHash("remote-tree")
	hGitIndex := testHash("git-index-blob")
	hLocalPack := testHash("local-pack-blob")
	hPrunedPack := testHash("pruned-pack-blob")
	hPrunedManifest := testHash("pruned-manifest-blob")
	hWorktreeLocal := testHash("worktree-local-blob")
	hChrootLocal := testHash("chroot-local-blob")

	nodes := map[string]fakeNodeState{
		mountPoint: {loaded: true, dirty: false, hash: hRemoteTree},
		// .repo container hierarchy: all clean + onRemote, but must NOT be skipped
		filepath.Join(mountPoint, ".repo"):              {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/projects"):     {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/projects/a"):   {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/projects/a/b"): {loaded: true, dirty: false, hash: hRemoteTree},
		gitDir:    {loaded: true, dirty: false, hash: hRemoteTree},
		indexFile: {loaded: true, dirty: false, hash: hGitIndex},
		filepath.Join(mountPoint, ".repo/project-objects"):                        {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/project-objects/platform"):               {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/project-objects/platform/c.git"):         {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/project-objects/platform/c.git/objects"): {loaded: true, dirty: false, hash: hRemoteTree},
		dirtyPackDir:  {loaded: true, dirty: true, hash: testHash("dirty-pack-dir")},
		localPackFile: {loaded: true, dirty: false, hash: hLocalPack},
		filepath.Join(mountPoint, ".repo/project-objects/platform/clean.git"):         {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/project-objects/platform/clean.git/objects"): {loaded: true, dirty: false, hash: hRemoteTree},
		cleanPackDir:       {loaded: true, dirty: false, hash: hRemoteTree},
		prunedPackFile:     {loaded: true, dirty: false, hash: hPrunedPack},
		manifestsDir:       {loaded: true, dirty: false, hash: hRemoteTree},
		prunedManifestFile: {loaded: true, dirty: false, hash: hPrunedManifest},
		// Root git project ancestor directories: clean + onRemote, must NOT be skipped
		filepath.Join(mountPoint, "a"):   {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "a/b"): {loaded: true, dirty: false, hash: hRemoteTree},
		worktreeDir:                      {loaded: true, dirty: true, hash: testHash("dirty-worktree")},
		worktreeLocalFile:                {loaded: true, dirty: false, hash: hWorktreeLocal},
		// Chroot and its git project ancestor directories: clean + onRemote, must NOT be skipped
		filepath.Join(mountPoint, "mychroot"):                          {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/.repo"):                    {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/.repo/projects"):           {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/.repo/projects/x"):         {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/.repo/projects/x/y"):       {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/.repo/projects/x/y/z.git"): {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/x"):                        {loaded: true, dirty: false, hash: hRemoteTree},
		filepath.Join(mountPoint, "mychroot/x/y"):                      {loaded: true, dirty: false, hash: hRemoteTree},
		chrootWorktreeDir: {loaded: true, dirty: true, hash: testHash("dirty-chroot-worktree")},
		chrootLocalFile:   {loaded: true, dirty: false, hash: hChrootLocal},
	}

	fakeFS := &fakeCASFS{nodes: nodes}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{
			hRemoteTree: true,
		},
	}

	cli, getKept, _ := startFakeCachemanServer(t)

	touched, err := KeepAliveScan(context.Background(), mountPoint, cli, store, 42)
	require.NoError(t, err)
	require.Equal(t, int64(4), touched)

	kept := getKept()
	require.ElementsMatch(t, []entities.Hash{
		hGitIndex,
		hLocalPack,
		hWorktreeLocal,
		hChrootLocal,
	}, kept)
	require.Empty(t, fakeFS.hashedDirtyDir, "KeepAliveScan must never call bindcas.Hash on dirty directories")
}

func TestKeepAliveTriggerEndpoint(t *testing.T) {
	mountPoint := t.TempDir()
	hLocalRoot := testHash("local-root-tree")

	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint: {loaded: true, dirty: false, hash: hLocalRoot},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{remote: map[entities.Hash]bool{}}
	cli, getKept, released := startFakeCachemanServer(t)

	c := &casfs{
		mountPoint:       mountPoint,
		cacheman:         cli,
		store:            store,
		keepAliveTrigger: make(chan struct{}, 1),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go StartKeepAliveScanAndNotifyWithTrigger(ctx, mountPoint, cli, store, false, c.keepAliveTrigger)

	req := httptest.NewRequest(http.MethodPost, "/keepalive-scan", nil)
	rec := httptest.NewRecorder()
	c.handleTriggerKeepAliveScan(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	select {
	case leaseID := <-released:
		require.Equal(t, uint64(42), leaseID)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for triggered keep-alive scan to complete")
	}

	require.ElementsMatch(t, []entities.Hash{hLocalRoot}, getKept())
}

func TestKeepAliveTriggerEndpoint_DisabledWhenDisableKeepAliveScan(t *testing.T) {
	c := &casfs{
		MountInfo:        filesystem.MountInfo{DisableKeepAliveScan: true},
		keepAliveTrigger: make(chan struct{}, 1),
	}

	req := httptest.NewRequest(http.MethodPost, "/keepalive-scan", nil)
	rec := httptest.NewRecorder()
	c.handleTriggerKeepAliveScan(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	select {
	case <-c.keepAliveTrigger:
		t.Fatal("keepAliveTrigger must remain empty when DisableKeepAliveScan is true")
	default:
	}
}

func TestKeepAliveScan_LocalGitObjectsAndMetadata(t *testing.T) {
	mountPoint := t.TempDir()

	hRemoteTree := testHash("remote-tree")
	hRemoteSubBlob := testHash("remote-sub-blob")
	hCommittedBlob1 := testHash("committed-blob-1")
	hCommittedBlob2 := testHash("committed-blob-2")
	hOrphanBlob := testHash("orphan-blob")
	hWSIndexSnapBlob := testHash("ws-index-snap-blob")

	// Remote subtree inside local worktree (must be pruned without walking hRemoteSubBlob)
	remoteSubTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "unchanged.txt", Mode: entities.FileModeRegular, Hash: hRemoteSubBlob},
	})
	require.NoError(t, err)
	hRemoteSubTree := entities.Hash(sha1.Sum(remoteSubTreeBytes))

	// Local subtree in worktree
	localSubTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "modified.txt", Mode: entities.FileModeRegular, Hash: hCommittedBlob2},
	})
	require.NoError(t, err)
	hLocalSubTree := entities.Hash(sha1.Sum(localSubTreeBytes))

	// WorkDirHash tree (contains both localSubTree and remoteSubTree)
	localRootTree2Bytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "local_dir", Mode: entities.FileModeDir, Hash: hLocalSubTree},
		{Name: "remote_dir", Mode: entities.FileModeDir, Hash: hRemoteSubTree},
	})
	require.NoError(t, err)
	hLocalRootTree2 := entities.Hash(sha1.Sum(localRootTree2Bytes))

	// GitDirHash tree
	localRootTree1Bytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "HEAD", Mode: entities.FileModeRegular, Hash: hCommittedBlob1},
	})
	require.NoError(t, err)
	hLocalRootTree1 := entities.Hash(sha1.Sum(localRootTree1Bytes))

	// Unreferenced orphan tree
	orphanTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "orphan.txt", Mode: entities.FileModeRegular, Hash: hOrphanBlob},
	})
	require.NoError(t, err)
	hOrphanTree := entities.Hash(sha1.Sum(orphanTreeBytes))

	// MountDetails and WSSnapshot + IndexSnapObject
	mdObj := &binding.MountDetails{
		Version:      binding.CurrentMountDetailsVersion,
		PID:          1234,
		ManifestHash: testHash("local-manifest-blob"),
	}
	mdEncoded, err := mdObj.EncodeBytes()
	require.NoError(t, err)

	idxSnapObj := &binding.IndexSnapObject{
		Version: binding.CurrentIndexSnapObjectVersion,
		Entries: []binding.IndexSnapEntry{
			{Name: "staged_ws.txt", Hash: hWSIndexSnapBlob, Size: 10, Mode: 0100644},
		},
	}
	idxSnapEncoded, err := idxSnapObj.EncodeBytes()
	require.NoError(t, err)

	wsSnapObj := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Mounts:  []binding.WSMount{{MountDetails: mdObj.Hash}},
		Snapshot: binding.Snapshot{
			Root: hRemoteTree,
			GitRepos: []binding.GitRepoSnapshot{
				{
					WorkDir:     "proj",
					GitDir:      ".repo/projects/proj.git",
					ObjectsDir:  ".repo/project-objects/proj.git/objects",
					WorkDirHash: hLocalRootTree2,
					PacksHash:   hRemoteTree,
					GitDirHash:  hLocalRootTree1,
					IndexHash:   idxSnapObj.Hash,
				},
			},
		},
	}
	wsSnapEncoded, err := wsSnapObj.EncodeBytes()
	require.NoError(t, err)

	// Write .abfs.mount-details and .abfs.ws at mount root
	mdBytes, err := json.Marshal(mdObj)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mountPoint, MountDetailsFileName), mdBytes, 0644))

	wsStatusBytes, err := json.Marshal(binding.WorkspaceStatus{
		Name:         "test-ws",
		Path:         mountPoint,
		LastSnapshot: wsSnapObj.Hash,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mountPoint, wsStatusFileName), wsStatusBytes, 0644))

	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint: {loaded: true, dirty: false, hash: hRemoteTree},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{
			hRemoteTree:    true,
			hRemoteSubTree: true,
		},
		objects: map[entities.Hash][]byte{
			hLocalRootTree1: localRootTree1Bytes,
			hLocalRootTree2: localRootTree2Bytes,
			hLocalSubTree:   localSubTreeBytes,
			hRemoteSubTree:  remoteSubTreeBytes,
			hOrphanTree:     orphanTreeBytes,
			mdObj.Hash:      mdEncoded,
			idxSnapObj.Hash: idxSnapEncoded,
			wsSnapObj.Hash:  wsSnapEncoded,
		},
		forbidGetObject: map[entities.Hash]error{
			mdObj.ManifestHash: fmt.Errorf("GetObject must not be called on MountDetails blob link %s", mdObj.ManifestHash),
			hWSIndexSnapBlob:   fmt.Errorf("GetObject must not be called on IndexSnapObject blob link %s", hWSIndexSnapBlob),
		},
	}

	cli, getKept, _ := startFakeCachemanServer(t)
	_, err = KeepAliveScan(context.Background(), mountPoint, cli, store, 42)
	require.NoError(t, err)

	kept := getKept()
	// All local trees, blobs, staged index blobs, and mount/ws metadata reachable via .abfs.ws / .abfs.mount-details must be kept alive:
	require.Contains(t, kept, hLocalRootTree2)
	require.Contains(t, kept, hLocalSubTree)
	require.Contains(t, kept, hLocalRootTree1)
	require.Contains(t, kept, hCommittedBlob1)
	require.Contains(t, kept, hCommittedBlob2)
	require.Contains(t, kept, mdObj.Hash)
	require.Contains(t, kept, mdObj.ManifestHash)
	require.Contains(t, kept, wsSnapObj.Hash)
	require.Contains(t, kept, idxSnapObj.Hash)
	require.Contains(t, kept, hWSIndexSnapBlob)

	// Unreferenced orphan trees/blobs and pruned remote subtrees must NOT be kept alive:
	require.NotContains(t, kept, hOrphanTree)
	require.NotContains(t, kept, hOrphanBlob)
	require.NotContains(t, kept, hRemoteSubTree)
	require.NotContains(t, kept, hRemoteSubBlob)
}

func TestKeepAliveScan_EmbeddedGitAndSweptEmptyIndexSnap(t *testing.T) {
	mountPoint := t.TempDir()

	hRemoteTree := testHash("remote-tree")
	hCleanSubBlob := testHash("clean-sub-blob")
	hEmbeddedPack2 := testHash("embedded-pack-2")

	// 1. Clean remote project: its working tree subdirectory must be pruned by canPruneLoadedDir.
	cleanProj := filepath.Join(mountPoint, "clean_proj")
	cleanSubFile := filepath.Join(cleanProj, "sub", "clean.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(cleanSubFile), 0755))
	require.NoError(t, os.WriteFile(cleanSubFile, []byte("clean"), 0644))

	// 2. Dirty project with a clean remote .git directory containing a local packfile:
	//    canPruneLoadedDir must not prune .git or .git/objects before visiting objects/pack.
	dirtyProj := filepath.Join(mountPoint, "dirty_proj")
	dirtyProjGit := filepath.Join(dirtyProj, ".git")
	dirtyProjObjs := filepath.Join(dirtyProjGit, "objects")
	dirtyProjPackDir := filepath.Join(dirtyProjObjs, "pack")
	dirtyProjPackFile := filepath.Join(dirtyProjPackDir, "local2.pack")
	require.NoError(t, os.MkdirAll(dirtyProjPackDir, 0755))
	require.NoError(t, os.WriteFile(dirtyProjPackFile, []byte("pack2"), 0644))

	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint:                      {loaded: true, dirty: false, hash: hRemoteTree},
			cleanProj:                       {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(cleanProj, "sub"): {loaded: true, dirty: false, hash: hRemoteTree},
			cleanSubFile:                    {loaded: true, dirty: false, hash: hCleanSubBlob},
			dirtyProj:                       {loaded: true, dirty: true, hash: testHash("dirty-proj")},
			dirtyProjGit:                    {loaded: true, dirty: false, hash: hRemoteTree},
			dirtyProjObjs:                   {loaded: true, dirty: false, hash: hRemoteTree},
			dirtyProjPackDir:                {loaded: true, dirty: true, hash: testHash("dirty-pack2")},
			dirtyProjPackFile:               {loaded: true, dirty: false, hash: hEmbeddedPack2},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{
			hRemoteTree: true,
		},
		objects: map[entities.Hash][]byte{},
	}

	cli, getKept, _ := startFakeCachemanServer(t)
	_, err := KeepAliveScan(context.Background(), mountPoint, cli, store, 42)
	require.NoError(t, err)

	kept := getKept()
	require.Contains(t, kept, hEmbeddedPack2)
	require.NotContains(t, kept, hCleanSubBlob)

	// Verify SnapIndex re-puts EmptyIndexSnapObject if it was swept from store while cached.
	svc := &SnapshotService{
		mountPoint: mountPoint,
		store:      store,
		localCache: store.Local(),
	}
	repo := &gitRepo{
		workDir:        "clean_proj",
		gitDir:         "clean_proj/.git",
		cachedHeadTree: hRemoteTree,
		indexSnap: indexSnapCache{
			indexMTime:   time.Now().Add(1 * time.Minute),
			headTreeHash: hRemoteTree,
			snapHash:     binding.EmptyIndexSnapObject.Hash,
		},
	}
	snapHash, err := svc.SnapIndex(context.Background(), repo)
	require.NoError(t, err)
	require.Equal(t, binding.EmptyIndexSnapObject.Hash, snapHash)
	_, err = store.GetObject(context.Background(), binding.EmptyIndexSnapObject.Hash)
	require.NoError(t, err)
}

func TestKeepAliveScanConcurrentMutationStress(t *testing.T) {
	mountPoint := t.TempDir()

	hRemoteTree := testHash("stress-remote-tree")

	hBlobLeft := testHash("stress-blob-left")
	hBlobRight := testHash("stress-blob-right")
	hBlobMerge := testHash("stress-blob-merge")
	hBlobWSIndex := testHash("stress-blob-ws-index")

	treeLeftBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "left.c", Mode: entities.FileModeRegular, Hash: hBlobLeft},
	})
	require.NoError(t, err)
	hTreeLeft := entities.Hash(sha1.Sum(treeLeftBytes))

	treeRightBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "right.c", Mode: entities.FileModeRegular, Hash: hBlobRight},
	})
	require.NoError(t, err)
	hTreeRight := entities.Hash(sha1.Sum(treeRightBytes))

	treeMergeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "left_sub", Mode: entities.FileModeDir, Hash: hTreeLeft},
		{Name: "right_sub", Mode: entities.FileModeDir, Hash: hTreeRight},
		{Name: "merge.c", Mode: entities.FileModeRegular, Hash: hBlobMerge},
	})
	require.NoError(t, err)
	hTreeMerge := entities.Hash(sha1.Sum(treeMergeBytes))

	// MountDetails & WSSnapshot
	mdObj := &binding.MountDetails{
		Version:      binding.CurrentMountDetailsVersion,
		PID:          9999,
		ManifestHash: testHash("stress-manifest-blob"),
	}
	mdEncoded, err := mdObj.EncodeBytes()
	require.NoError(t, err)

	idxSnapObj := &binding.IndexSnapObject{
		Version: binding.CurrentIndexSnapObjectVersion,
		Entries: []binding.IndexSnapEntry{
			{Name: "ws_staged.c", Hash: hBlobWSIndex, Size: 32, Mode: 0100644},
		},
	}
	idxSnapEncoded, err := idxSnapObj.EncodeBytes()
	require.NoError(t, err)

	wsSnapObj := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Mounts:  []binding.WSMount{{MountDetails: mdObj.Hash}},
		Snapshot: binding.Snapshot{
			Root: hRemoteTree,
			GitRepos: []binding.GitRepoSnapshot{
				{
					WorkDir:     "proj",
					GitDir:      ".repo/projects/proj.git",
					ObjectsDir:  ".repo/project-objects/proj.git/objects",
					WorkDirHash: hTreeMerge,
					PacksHash:   hRemoteTree,
					GitDirHash:  hRemoteTree,
					IndexHash:   idxSnapObj.Hash,
				},
			},
		},
	}
	wsSnapEncoded, err := wsSnapObj.EncodeBytes()
	require.NoError(t, err)

	gitDir := filepath.Join(mountPoint, ".repo/projects/proj.git")
	refsHeadsDir := filepath.Join(gitDir, "refs/heads")
	require.NoError(t, os.MkdirAll(refsHeadsDir, 0755))

	mdBytes, err := json.Marshal(mdObj)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mountPoint, MountDetailsFileName), mdBytes, 0644))

	wsBytes, err := json.Marshal(binding.WorkspaceStatus{
		Name:         "stress-ws",
		Path:         mountPoint,
		LastSnapshot: wsSnapObj.Hash,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mountPoint, wsStatusFileName), wsBytes, 0644))

	// Static + transient excluded out/ directories and dirty working tree directories
	outDir := filepath.Join(mountPoint, "out")
	outStaticDir := filepath.Join(outDir, "static")
	outTransientDir := filepath.Join(outDir, "transient")
	dirtySrcDir := filepath.Join(mountPoint, "proj", "dirty_src")
	require.NoError(t, os.MkdirAll(outStaticDir, 0755))
	require.NoError(t, os.MkdirAll(outTransientDir, 0755))
	require.NoError(t, os.MkdirAll(dirtySrcDir, 0755))

	nodes := map[string]fakeNodeState{
		mountPoint:                                  {loaded: true, dirty: false, notExcluded: true, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo"):          {loaded: true, dirty: false, notExcluded: true, hash: hRemoteTree},
		filepath.Join(mountPoint, ".repo/projects"): {loaded: true, dirty: false, notExcluded: true, hash: hRemoteTree},
		gitDir:                            {loaded: true, dirty: false, notExcluded: true, hash: hRemoteTree},
		outDir:                            {loaded: true, dirty: false, notExcluded: false, hash: entities.ZeroHash}, // Excluded directory (out/)
		filepath.Join(mountPoint, "proj"): {loaded: true, dirty: true, notExcluded: true, hash: testHash("dirty-proj")},
		dirtySrcDir:                       {loaded: true, dirty: true, notExcluded: true, hash: testHash("dirty-src")},
	}

	const numStaticOut = 20
	staticOutHashes := make([]entities.Hash, numStaticOut)
	for i := range numStaticOut {
		p := filepath.Join(outStaticDir, fmt.Sprintf("artifact-%d.o", i))
		require.NoError(t, os.WriteFile(p, []byte("artifact"), 0644))
		h := testHash(fmt.Sprintf("static-out-artifact-%d", i))
		staticOutHashes[i] = h
		nodes[p] = fakeNodeState{loaded: true, dirty: false, notExcluded: false, hash: h}
	}

	const numStaticDirtySrc = 10
	staticDirtyHashes := make([]entities.Hash, numStaticDirtySrc)
	for i := range numStaticDirtySrc {
		p := filepath.Join(dirtySrcDir, fmt.Sprintf("local_edit_%d.c", i))
		require.NoError(t, os.WriteFile(p, []byte("edit"), 0644))
		h := testHash(fmt.Sprintf("static-dirty-src-%d", i))
		staticDirtyHashes[i] = h
		nodes[p] = fakeNodeState{loaded: true, dirty: false, notExcluded: true, hash: h}
	}

	fakeFS := &fakeCASFS{nodes: nodes}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{
			hRemoteTree: true,
		},
		objects: map[entities.Hash][]byte{
			hTreeLeft:       treeLeftBytes,
			hTreeRight:      treeRightBytes,
			hTreeMerge:      treeMergeBytes,
			mdObj.Hash:      mdEncoded,
			idxSnapObj.Hash: idxSnapEncoded,
			wsSnapObj.Hash:  wsSnapEncoded,
		},
	}

	// Background mutators churning out/transient, proj/dirty_src, and .git/refs/heads/volatile-*
	// to provoke ENOENT races during concurrent KeepAliveScan directory walks.
	stopMutators := make(chan struct{})
	var stopOnce sync.Once
	var mutWg sync.WaitGroup
	stopAllMutators := func() {
		stopOnce.Do(func() {
			close(stopMutators)
			mutWg.Wait()
		})
	}
	t.Cleanup(stopAllMutators)
	for w := range 4 {
		mutWg.Add(1)
		go func(workerID int) {
			defer mutWg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopMutators:
					return
				default:
					tmpOut := filepath.Join(outTransientDir, fmt.Sprintf("w%d-tmp-%d.o", workerID, i%8))
					tmpSrc := filepath.Join(dirtySrcDir, fmt.Sprintf(".w%d-swap-%d.swp", workerID, i%8))
					tmpRef := filepath.Join(refsHeadsDir, fmt.Sprintf("volatile-%d-%d", workerID, i%4))

					hTmpOut := testHash(fmt.Sprintf("tmp-out-%d-%d", workerID, i))
					hTmpSrc := testHash(fmt.Sprintf("tmp-src-%d-%d", workerID, i))

					fakeFS.mu.Lock()
					fakeFS.nodes[tmpOut] = fakeNodeState{loaded: true, dirty: false, notExcluded: false, hash: hTmpOut}
					fakeFS.nodes[tmpSrc] = fakeNodeState{loaded: true, dirty: false, notExcluded: true, hash: hTmpSrc}
					fakeFS.mu.Unlock()

					_ = os.WriteFile(tmpOut, []byte("transient"), 0644)
					_ = os.WriteFile(tmpSrc, []byte("swap"), 0644)
					_ = os.WriteFile(tmpRef, []byte(hTreeLeft.String()+"\n"), 0644)

					_ = os.Remove(tmpOut)
					_ = os.Remove(tmpSrc)
					_ = os.Remove(tmpRef)

					fakeFS.mu.Lock()
					delete(fakeFS.nodes, tmpOut)
					delete(fakeFS.nodes, tmpSrc)
					fakeFS.mu.Unlock()
				}
			}
		}(w)
	}

	mustSurvive := []entities.Hash{
		hTreeMerge, hTreeLeft, hTreeRight,
		hBlobMerge, hBlobLeft, hBlobRight,
		hBlobWSIndex,
		mdObj.Hash, mdObj.ManifestHash, wsSnapObj.Hash, idxSnapObj.Hash,
	}
	mustSurvive = append(mustSurvive, staticOutHashes...)
	mustSurvive = append(mustSurvive, staticDirtyHashes...)

	for scanPass := range 15 {
		cli, getKept, _ := startFakeCachemanServer(t)
		touched, err := KeepAliveScan(context.Background(), mountPoint, cli, store, uint64(100+scanPass))
		require.NoErrorf(t, err, "KeepAliveScan pass %d failed under concurrent filesystem churn", scanPass)
		require.GreaterOrEqual(t, touched, int64(len(mustSurvive)))

		keptSet := make(map[entities.Hash]struct{})
		for _, h := range getKept() {
			keptSet[h] = struct{}{}
		}
		for _, expected := range mustSurvive {
			_, ok := keptSet[expected]
			require.Truef(t, ok, "Pass %d missed pinned hash %s (Invariant A violation!)", scanPass, expected)
		}
	}

	stopAllMutators()

	fakeFS.mu.Lock()
	require.Empty(t, fakeFS.hashedDirtyDir, "KeepAliveScan must never call bindcas.Hash on dirty directories")
	fakeFS.mu.Unlock()
}

func TestKeepAliveScan_UnloadedNotRemoteDir(t *testing.T) {
	mountPoint := t.TempDir()

	hRemoteTree := testHash("remote-tree-root")
	hUnloadedRootBlob := testHash("unloaded-root-blob")
	hUnloadedChildBlob := testHash("unloaded-child-blob")
	hRemoteChildBlob := testHash("remote-child-blob")
	hHydratedSentinel := testHash("hydrated-sentinel-blob")
	hUnloadedGitSentinel := testHash("unloaded-git-sentinel-commit")
	hUnloadedEmbeddedGitSentinel := testHash("unloaded-embedded-git-sentinel-index")

	// Build a Not-Remote child tree and a Remote child tree inside an unloaded Not-Remote directory.
	unloadedChildTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "child_local.txt", Mode: entities.FileModeRegular, Hash: hUnloadedChildBlob},
	})
	require.NoError(t, err)
	hUnloadedChildTree := entities.Hash(sha1.Sum(unloadedChildTreeBytes))

	remoteChildTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "child_remote.txt", Mode: entities.FileModeRegular, Hash: hRemoteChildBlob},
	})
	require.NoError(t, err)
	hRemoteChildTree := entities.Hash(sha1.Sum(remoteChildTreeBytes))

	unloadedRootTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "root_local.txt", Mode: entities.FileModeRegular, Hash: hUnloadedRootBlob},
		{Name: "local_sub", Mode: entities.FileModeDir, Hash: hUnloadedChildTree},
		{Name: "remote_sub", Mode: entities.FileModeDir, Hash: hRemoteChildTree},
	})
	require.NoError(t, err)
	hUnloadedRootTree := entities.Hash(sha1.Sum(unloadedRootTreeBytes))

	// 1. Unloaded Not-Remote directory: KeepAliveScan must walk hUnloadedRootTree in store
	//    and return filepath.SkipDir without descending into unloadedDir on the VFS (so
	//    sentinel_if_hydrated.txt is never visited).
	unloadedDir := filepath.Join(mountPoint, "restored_unloaded_dir")
	sentinelFile := filepath.Join(unloadedDir, "sentinel_if_hydrated.txt")
	require.NoError(t, os.MkdirAll(unloadedDir, 0755))
	require.NoError(t, os.WriteFile(sentinelFile, []byte("sentinel"), 0644))

	// 1b. Unloaded Remote directory with an embedded .git and an unloaded *.git directory:
	//     KeepAliveScan must NOT probe fullPath/.git or call scanGitDir on unloaded directories
	//     (which would trigger kernel hydration on a live CASFS mount).
	unloadedRemoteDir := filepath.Join(mountPoint, "unloaded_remote_dir")
	unloadedEmbeddedGitIdx := filepath.Join(unloadedRemoteDir, ".git", "index")
	require.NoError(t, os.MkdirAll(filepath.Dir(unloadedEmbeddedGitIdx), 0755))
	require.NoError(t, os.WriteFile(unloadedEmbeddedGitIdx, []byte("idx"), 0644))

	unloadedGitDir := filepath.Join(mountPoint, "unloaded_proj.git")
	require.NoError(t, os.MkdirAll(unloadedGitDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(unloadedGitDir, "HEAD"), []byte(hUnloadedGitSentinel.String()+"\n"), 0644))

	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint:                           {loaded: true, dirty: false, hash: hRemoteTree},
			unloadedDir:                          {loaded: false, dirty: false, hash: hUnloadedRootTree},
			sentinelFile:                         {loaded: true, dirty: false, hash: hHydratedSentinel},
			unloadedRemoteDir:                    {loaded: false, dirty: false, hash: hRemoteTree},
			filepath.Dir(unloadedEmbeddedGitIdx): {loaded: true, dirty: false, hash: hRemoteTree},
			unloadedEmbeddedGitIdx:               {loaded: true, dirty: false, hash: hUnloadedEmbeddedGitSentinel},
			unloadedGitDir:                       {loaded: false, dirty: false, hash: hRemoteTree},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{
			hRemoteTree:      true,
			hRemoteChildTree: true,
		},
		objects: map[entities.Hash][]byte{
			hUnloadedRootTree:    unloadedRootTreeBytes,
			hUnloadedChildTree:   unloadedChildTreeBytes,
			hRemoteChildTree:     remoteChildTreeBytes,
			hUnloadedGitSentinel: []byte("tree " + hRemoteTree.String() + "\n\nmsg\n"),
		},
	}

	cli, getKept, _ := startFakeCachemanServer(t)
	_, err = KeepAliveScan(context.Background(), mountPoint, cli, store, 42)
	require.NoError(t, err)

	kept := getKept()
	// Unloaded Not-Remote directory's tree and reachable Not-Remote subtree/blobs are kept alive:
	require.Contains(t, kept, hUnloadedRootTree)
	require.Contains(t, kept, hUnloadedRootBlob)
	require.Contains(t, kept, hUnloadedChildTree)
	require.Contains(t, kept, hUnloadedChildBlob)
	// Remote child subtree inside unloaded Not-Remote directory is pruned:
	require.NotContains(t, kept, hRemoteChildTree)
	require.NotContains(t, kept, hRemoteChildBlob)
	// VFS directories were skipped with filepath.SkipDir without kernel hydration or .git probing:
	require.NotContains(t, kept, hHydratedSentinel)
	require.NotContains(t, kept, hUnloadedGitSentinel)
	require.NotContains(t, kept, hUnloadedEmbeddedGitSentinel)
}

func TestKeepAliveScanSkipsSingleEntryErrorsAndMarksRest(t *testing.T) {
	mountPoint := t.TempDir()

	goodDir := filepath.Join(mountPoint, "zzz_good_dir")
	goodFile := filepath.Join(goodDir, "good.txt")
	badXattrFile := filepath.Join(mountPoint, "aaa_bad_xattr.txt")
	badXattrDir := filepath.Join(mountPoint, "bbb_bad_xattr_dir")
	unreadableDir := filepath.Join(mountPoint, "ccc_unreadable_dir")

	require.NoError(t, os.MkdirAll(goodDir, 0755))
	require.NoError(t, os.WriteFile(goodFile, []byte("good"), 0644))
	require.NoError(t, os.WriteFile(badXattrFile, []byte("bad-xattr"), 0644))
	require.NoError(t, os.MkdirAll(badXattrDir, 0755))
	require.NoError(t, os.MkdirAll(unreadableDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(unreadableDir, "secret.txt"), []byte("secret"), 0644))
	require.NoError(t, os.Chmod(unreadableDir, 0000))
	t.Cleanup(func() {
		_ = os.Chmod(unreadableDir, 0755)
	})

	hGoodBlob := testHash("good-blob-after-errors")
	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint:   {loaded: true, dirty: true},
			goodDir:      {loaded: true, dirty: true},
			goodFile:     {loaded: true, dirty: false, hash: hGoodBlob},
			badXattrFile: {loaded: true, dirty: false, err: fmt.Errorf("simulated xattr error")},
			badXattrDir:  {loaded: true, dirty: false, err: fmt.Errorf("simulated dir xattr error")},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{remote: map[entities.Hash]bool{}}
	cli, getKept, _ := startFakeCachemanServer(t)

	_, err := KeepAliveScan(context.Background(), mountPoint, cli, store, 99)
	require.NoError(t, err, "single-entry walk or xattr errors on non-root paths must be skipped without failing the scan")
	require.Contains(t, getKept(), hGoodBlob, "healthy files visited after skipped errors must still be marked")
}

func TestKeepAliveRetryAndErrorReportingOnFailureAndRecovery(t *testing.T) {
	mountPoint := t.TempDir()
	goodFile := filepath.Join(mountPoint, "file.txt")
	require.NoError(t, os.WriteFile(goodFile, []byte("hello"), 0644))

	hBlob := testHash("fence-test-blob")
	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint: {loaded: true, dirty: false, err: fmt.Errorf("root xattr failure")},
			goodFile:   {loaded: true, dirty: false, hash: hBlob},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	cacheDir := t.TempDir()
	var (
		mu          sync.Mutex
		releaseReqs []protocol.ScanLeaseReq
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/local-gc/acquire-lease", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.ScanLeaseResp{LeaseID: 7})
	})
	mux.HandleFunc("/local-gc/release-lease", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.ScanLeaseReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		releaseReqs = append(releaseReqs, req)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(true)
	})
	mux.HandleFunc("/local-gc/unregister-mount", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(true)
	})
	mux.HandleFunc("/keep-alive-many", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(true)
	})

	sockPath := filepath.Join(cacheDir, "http.socket")
	l, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = l.Close()
	})

	cli := client.NewClient(cacheDir, time.Second)
	t.Cleanup(func() { _ = cli.Close() })
	store := &fakeRemoteStore{remote: map[entities.Hash]bool{}}

	SetKeepAliveIntervals(10*time.Hour, 30*time.Second)
	t.Cleanup(func() { SetKeepAliveIntervals(0, 0) })

	trigger := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go StartKeepAliveScanAndNotifyWithTrigger(ctx, mountPoint, cli, store, false, trigger)

	// Trigger 3 failing scans and verify each reports ScanError on lease release.
	for i := 1; i <= 3; i++ {
		trigger <- struct{}{}
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(releaseReqs) == i
		}, 2*time.Second, 5*time.Millisecond)
	}

	mu.Lock()
	for _, req := range releaseReqs {
		require.Contains(t, req.ScanError, "root xattr failure")
	}
	mu.Unlock()

	// Fix the root node error and trigger a scan; verify it succeeds with empty ScanError.
	fakeFS.mu.Lock()
	fakeFS.nodes[mountPoint] = fakeNodeState{loaded: true, dirty: true}
	fakeFS.mu.Unlock()

	trigger <- struct{}{}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(releaseReqs) == 4 && releaseReqs[3].ScanError == ""
	}, 2*time.Second, 5*time.Millisecond)
}

type cancelOnLoadedCASFS struct {
	*fakeCASFS
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelOnLoadedCASFS) Loaded(p string) (bool, error) {
	c.once.Do(c.cancel)
	return false, context.Canceled
}

func TestStartKeepAliveScanAndNotify_ContextCanceledMidScanMarksLeaseCanceled(t *testing.T) {
	mountPoint := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(mountPoint, "file.txt"), []byte("hello"), 0644))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakeFS := &cancelOnLoadedCASFS{
		fakeCASFS: &fakeCASFS{nodes: map[string]fakeNodeState{}},
		cancel:    cancel,
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	cacheDir := t.TempDir()
	var (
		mu             sync.Mutex
		releaseReqs    []protocol.ScanLeaseReq
		unregisterReqs []protocol.ScanLeaseReq
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/local-gc/acquire-lease", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.ScanLeaseResp{LeaseID: 11})
	})
	mux.HandleFunc("/local-gc/release-lease", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.ScanLeaseReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		releaseReqs = append(releaseReqs, req)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(true)
	})
	mux.HandleFunc("/local-gc/unregister-mount", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.ScanLeaseReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		unregisterReqs = append(unregisterReqs, req)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(true)
	})

	sockPath := filepath.Join(cacheDir, "http.socket")
	l, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = l.Close()
	})

	cli := client.NewClient(cacheDir, time.Second)
	t.Cleanup(func() { _ = cli.Close() })
	store := &fakeRemoteStore{remote: map[entities.Hash]bool{}}

	StartKeepAliveScanAndNotifyWithTrigger(ctx, mountPoint, cli, store, true, nil)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, releaseReqs, 1)
	require.Equal(t, uint64(11), releaseReqs[0].LeaseID)
	require.True(t, releaseReqs[0].Canceled, "mid-scan context cancellation must mark lease release as Canceled")
	require.Empty(t, releaseReqs[0].ScanError, "mid-scan context cancellation must not report a scan failure string")
	require.Len(t, unregisterReqs, 1)
	require.Equal(t, mountPoint, unregisterReqs[0].MountID)
}

func TestKeepAliveScan_CleanStandaloneAndNestedGitRepos(t *testing.T) {
	mountPoint := t.TempDir()

	hRemoteTree := testHash("clean-git-remote-tree")
	hRootIndex := testHash("clean-git-root-index")
	hRootPack := testHash("clean-git-root-pack")
	hRootSrcBlob := testHash("clean-git-root-src-blob")
	hNestedIndex := testHash("clean-git-nested-index")
	hNestedLibBlob := testHash("clean-git-nested-lib-blob")
	hSubmodIndex := testHash("clean-git-submod-index")
	hSubmodPack := testHash("clean-git-submod-pack")
	hExtObjectsPack := testHash("clean-git-ext-objects-pack")
	hSymlinkSrcBlob := testHash("clean-git-symlink-src-blob")

	mustWriteFile := func(rel string) string {
		full := filepath.Join(mountPoint, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte("data"), 0644))
		return full
	}

	// Clean standalone git repo (e.g. root repo without .repo/).
	rootIndex := mustWriteFile("root_repo/.git/index")
	rootPack := mustWriteFile("root_repo/.git/objects/pack/local.pack")
	rootSrc := mustWriteFile("root_repo/src/clean.rs")

	// Clean nested git repo under a clean parent directory.
	nestedIndex := mustWriteFile("root_repo/third_party/cobalt/.git/index")
	nestedLib := mustWriteFile("root_repo/third_party/cobalt/lib/clean.cc")

	// Clean submodule whose gitDir lives under .git/modules/...
	submodIndex := mustWriteFile("root_repo/.git/modules/third_party/sub/index")
	submodPack := mustWriteFile("root_repo/.git/modules/third_party/sub/objects/pack/sub.pack")

	// Clean repo with a separate external objectsDir outside .repo/.
	extObjectsPack := mustWriteFile("shared_objects/ext.git/objects/pack/ext.pack")

	// Clean nested Android repo-style project where .git is a symlink (must still be pruned).
	symlinkSrc := mustWriteFile("packages/repo_proj/src/clean.java")
	require.NoError(t, os.Symlink("../../.repo/projects/packages/repo_proj.git", filepath.Join(mountPoint, "packages/repo_proj/.git")))

	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint:                                  {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo"):      {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/.git"): {loaded: true, dirty: false, hash: hRemoteTree},
			rootIndex: {loaded: true, dirty: false, hash: hRootIndex},
			filepath.Join(mountPoint, "root_repo/.git/objects"):      {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/.git/objects/pack"): {loaded: true, dirty: true, hash: testHash("dirty-root-pack-dir")},
			rootPack: {loaded: true, dirty: false, hash: hRootPack},
			filepath.Join(mountPoint, "root_repo/src"): {loaded: true, dirty: false, hash: hRemoteTree},
			rootSrc: {loaded: true, dirty: false, hash: hRootSrcBlob},
			filepath.Join(mountPoint, "root_repo/third_party"):             {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/third_party/cobalt"):      {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/third_party/cobalt/.git"): {loaded: true, dirty: false, hash: hRemoteTree},
			nestedIndex: {loaded: true, dirty: false, hash: hNestedIndex},
			filepath.Join(mountPoint, "root_repo/third_party/cobalt/lib"): {loaded: true, dirty: false, hash: hRemoteTree},
			nestedLib: {loaded: true, dirty: false, hash: hNestedLibBlob},
			filepath.Join(mountPoint, "root_repo/.git/modules"):                 {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/.git/modules/third_party"):     {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/.git/modules/third_party/sub"): {loaded: true, dirty: false, hash: hRemoteTree},
			submodIndex: {loaded: true, dirty: false, hash: hSubmodIndex},
			filepath.Join(mountPoint, "root_repo/.git/modules/third_party/sub/objects"):      {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "root_repo/.git/modules/third_party/sub/objects/pack"): {loaded: true, dirty: true, hash: testHash("dirty-submod-pack-dir")},
			submodPack: {loaded: true, dirty: false, hash: hSubmodPack},
			filepath.Join(mountPoint, "shared_objects"):                      {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "shared_objects/ext.git"):              {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "shared_objects/ext.git/objects"):      {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "shared_objects/ext.git/objects/pack"): {loaded: true, dirty: true, hash: testHash("dirty-ext-pack-dir")},
			extObjectsPack:                                      {loaded: true, dirty: false, hash: hExtObjectsPack},
			filepath.Join(mountPoint, "packages"):               {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "packages/repo_proj"):     {loaded: true, dirty: false, hash: hRemoteTree},
			filepath.Join(mountPoint, "packages/repo_proj/src"): {loaded: true, dirty: false, hash: hRemoteTree},
			symlinkSrc: {loaded: true, dirty: false, hash: hSymlinkSrcBlob},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() {
		bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS(""))
	})

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{
			hRemoteTree: true,
		},
		objects: map[entities.Hash][]byte{},
	}

	var nilSvc *SnapshotService
	require.Nil(t, nilSvc.KeepAliveGitRepos())

	cli, getKept, _ := startFakeCachemanServer(t)
	_, err := KeepAliveScan(context.Background(), mountPoint, cli, store, 42)
	require.NoError(t, err)

	kept := getKept()
	require.Contains(t, kept, hRootIndex, "clean standalone repo .git/index must be kept alive")
	require.Contains(t, kept, hRootPack, "clean standalone repo .git/objects/pack must be kept alive")
	require.NotContains(t, kept, hNestedIndex, "unregistered nested repo under clean parent is not discovered without gitRepos")
	require.NotContains(t, kept, hRootSrcBlob, "clean remote source subtree inside standalone repo should still be pruned")
	require.NotContains(t, kept, hSymlinkSrcBlob, "clean repo-style symlink .git project should still be pruned")

	// With registered gitRepos (casfs-mount), nested repos, submodule gitDirs
	// under .git/modules/..., and external objectsDirs must all be kept alive
	// while clean source subtrees and symlink worktrees remain pruned.
	svc := &SnapshotService{
		mountPoint: mountPoint,
		gitRepos: map[string]*gitRepo{
			"root_repo":                    {workDir: "root_repo", gitDir: "root_repo/.git", objectsDir: "root_repo/.git/objects"},
			"root_repo/third_party/cobalt": {workDir: "root_repo/third_party/cobalt", gitDir: "root_repo/third_party/cobalt/.git", objectsDir: "root_repo/third_party/cobalt/.git/objects"},
			"root_repo/third_party/sub":    {workDir: "root_repo/third_party/sub", gitDir: "root_repo/.git/modules/third_party/sub", objectsDir: "root_repo/.git/modules/third_party/sub/objects"},
			"ext_repo":                     {workDir: "ext_repo", gitDir: "shared_objects/ext.git", objectsDir: "shared_objects/ext.git/objects"},
			"packages/repo_proj":           {workDir: "packages/repo_proj", gitDir: ".repo/projects/packages/repo_proj.git", objectsDir: ".repo/project-objects/packages/repo_proj.git/objects"},
		},
	}
	cli2, getKept2, _ := startFakeCachemanServer(t)
	_, err = keepAliveScanWithGitRepos(context.Background(), mountPoint, cli2, store, 43, svc.KeepAliveGitRepos())
	require.NoError(t, err)

	kept2 := getKept2()
	require.Contains(t, kept2, hRootIndex, "registered root repo .git/index must be kept alive")
	require.Contains(t, kept2, hRootPack, "registered root repo .git/objects/pack must be kept alive")
	require.Contains(t, kept2, hNestedIndex, "registered nested repo .git/index must be kept alive")
	require.Contains(t, kept2, hSubmodIndex, "registered submodule .git/modules/.../index must be kept alive")
	require.Contains(t, kept2, hSubmodPack, "registered submodule .git/modules/.../objects/pack must be kept alive")
	require.Contains(t, kept2, hExtObjectsPack, "registered external objectsDir pack must be kept alive")
	require.NotContains(t, kept2, hRootSrcBlob, "clean remote source subtree inside root repo should still be pruned")
	require.NotContains(t, kept2, hNestedLibBlob, "clean remote source subtree inside nested repo should still be pruned")
	require.NotContains(t, kept2, hSymlinkSrcBlob, "registered repo-style symlink .git project should still be pruned")
}

func TestKeepAliveScan_ProtectsPendingWorkspaceSnapshot(t *testing.T) {
	ctx := context.Background()
	mountPoint := t.TempDir()

	hConfirmedBlob := testHash("confirmed-ws-blob")
	confirmedTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "a.txt", Mode: entities.FileModeRegular, Hash: hConfirmedBlob},
	})
	require.NoError(t, err)
	hConfirmedTree := entities.Hash(sha1.Sum(confirmedTreeBytes))
	confirmedSnap := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		Snapshot: binding.Snapshot{Root: hConfirmedTree},
	}
	confirmedSnapBytes, err := confirmedSnap.EncodeBytes()
	require.NoError(t, err)

	hPendingManifestBlob := testHash("pending-manifest-blob")
	pendingMD := &binding.MountDetails{Version: binding.CurrentMountDetailsVersion, ManifestHash: hPendingManifestBlob}
	pendingMDBytes, err := pendingMD.EncodeBytes()
	require.NoError(t, err)

	hPendingStagedBlob := testHash("pending-staged-blob")
	pendingIdxSnap := &binding.IndexSnapObject{
		Version: binding.CurrentIndexSnapObjectVersion,
		Entries: []binding.IndexSnapEntry{{Name: "staged.c", Hash: hPendingStagedBlob}},
	}
	pendingIdxSnapBytes, err := pendingIdxSnap.EncodeBytes()
	require.NoError(t, err)

	pendingGitSnap := &binding.GitSnap{
		Version:    binding.CurrentGitSnapVersion,
		GitDir:     ".git",
		ObjectsDir: ".git/objects",
		IndexHash:  pendingIdxSnap.Hash,
	}
	pendingGitSnapBytes, err := pendingGitSnap.EncodeBytes()
	require.NoError(t, err)

	hPendingRootBlob := testHash("pending-root-blob")
	pendingRootTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "root.txt", Mode: entities.FileModeRegular, Hash: hPendingRootBlob},
	})
	require.NoError(t, err)
	hPendingRootTree := entities.Hash(sha1.Sum(pendingRootTreeBytes))

	pendingSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Mounts:  []binding.WSMount{{MountDetails: pendingMD.Hash}},
		Snapshot: binding.Snapshot{
			Root:     hPendingRootTree,
			GitRepos: []binding.GitRepoSnapshot{{WorkDir: "proj", GitSnap: pendingGitSnap.Hash}},
		},
	}
	pendingSnapBytes, err := pendingSnap.EncodeBytes()
	require.NoError(t, err)

	wsFilePath := filepath.Join(mountPoint, wsStatusFileName)
	wsStatusBytes, err := json.Marshal(binding.WorkspaceStatus{
		Name:            "ws-pending-test",
		Path:            mountPoint,
		LastSnapshot:    confirmedSnap.Hash,
		PendingSnapshot: pendingSnap.Hash,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(wsFilePath, wsStatusBytes, 0644))

	hRemoteRoot := testHash("remote-mount-root")
	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint: {loaded: true, dirty: false, hash: hRemoteRoot},
			wsFilePath: {loaded: true, dirty: true},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() { bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS("")) })

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{hRemoteRoot: true},
		objects: map[entities.Hash][]byte{
			hConfirmedTree:      confirmedTreeBytes,
			confirmedSnap.Hash:  confirmedSnapBytes,
			pendingMD.Hash:      pendingMDBytes,
			pendingIdxSnap.Hash: pendingIdxSnapBytes,
			pendingGitSnap.Hash: pendingGitSnapBytes,
			hPendingRootTree:    pendingRootTreeBytes,
			pendingSnap.Hash:    pendingSnapBytes,
		},
	}

	cli, getKept, _ := startFakeCachemanServer(t)
	_, err = KeepAliveScan(ctx, mountPoint, cli, store, 55)
	require.NoError(t, err)

	kept := getKept()
	for _, want := range []entities.Hash{
		confirmedSnap.Hash, hConfirmedTree, hConfirmedBlob,
		pendingSnap.Hash, pendingMD.Hash, hPendingManifestBlob,
		hPendingRootTree, hPendingRootBlob,
		pendingGitSnap.Hash, pendingIdxSnap.Hash, hPendingStagedBlob,
	} {
		require.Containsf(t, kept, want, "KeepAliveScan must keep pending snapshot hash %s alive", want)
	}
}

func makeDirEntry(name string, flags uint16, dirtiness int32, hash entities.Hash) *casdir.DirEntry {
	return casdir.NewDirEntry(name, "", casioctl.CasfsDirEntryHeader{
		Mode:      syscall.S_IFDIR | 0755,
		Type:      casioctl.CASFS_TYPE_DIR,
		Flags:     flags,
		Dirtiness: dirtiness,
		Sha:       hash,
	})
}

func makeFileEntry(name string, flags uint16, dirtiness int32, hash entities.Hash) *casdir.DirEntry {
	return casdir.NewDirEntry(name, "", casioctl.CasfsDirEntryHeader{
		Mode:      syscall.S_IFREG | 0644,
		Type:      casioctl.CASFS_TYPE_REG,
		Flags:     flags,
		Dirtiness: dirtiness,
		Sha:       hash,
	})
}

func TestKeepAliveScan_IoctlHeuristicPruning(t *testing.T) {
	ctx := context.Background()
	mountPoint := t.TempDir()

	// Real dirs needed so canPruneLoadedDir's Lstat(.git) sees standalone/.git as a directory.
	standaloneDir := filepath.Join(mountPoint, "standalone")
	standaloneGit := filepath.Join(standaloneDir, ".git")
	require.NoError(t, os.MkdirAll(standaloneGit, 0755))

	hRemoteTree := testHash("legacy-ioctl-remote-tree")
	hGitIndex := testHash("legacy-ioctl-git-index")

	tree := map[string][]*casdir.DirEntry{
		mountPoint: {
			makeDirEntry("standalone", casioctl.CASFS_FLAG_LOADED, 0, hRemoteTree),
			makeDirEntry("clean_remote", casioctl.CASFS_FLAG_LOADED, 0, hRemoteTree),
		},
		standaloneDir: {
			makeDirEntry(".git", casioctl.CASFS_FLAG_LOADED|casioctl.CASFS_FLAG_EXCLUDED, 0, hRemoteTree),
			makeDirEntry("src", casioctl.CASFS_FLAG_LOADED, 0, hRemoteTree),
		},
		standaloneGit: {
			makeFileEntry("index", casioctl.CASFS_FLAG_LOADED|casioctl.CASFS_FLAG_EXCLUDED, 0, hGitIndex),
		},
	}

	var (
		scanMu      sync.Mutex
		scannedDirs = map[string]int{}
	)
	origScanDir := keepAliveScanDirFn
	keepAliveScanDirFn = func(path string, _ ...casdir.ReadDirOption) iter.Seq2[*casdir.DirEntry, error] {
		return func(yield func(*casdir.DirEntry, error) bool) {
			scanMu.Lock()
			scannedDirs[path]++
			scanMu.Unlock()
			for _, e := range tree[path] {
				if !yield(e, nil) {
					return
				}
			}
		}
	}
	t.Cleanup(func() {
		keepAliveScanDirFn = origScanDir
	})

	fakeFS := &fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint: {loaded: true, dirty: false, hash: hRemoteTree},
		},
	}
	bindcas.SetGlobalCASFS(fakeFS)
	t.Cleanup(func() { bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS("")) })

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{hRemoteTree: true},
	}
	cli, getKept, _ := startFakeCachemanServer(t)
	_, err := KeepAliveScan(ctx, mountPoint, cli, store, 88)
	require.NoError(t, err)

	require.Contains(t, getKept(), hGitIndex, "ioctl heuristic pruning must keep standalone .git/index alive")
	require.Zero(t, scannedDirs[filepath.Join(mountPoint, "clean_remote")])
	require.Zero(t, scannedDirs[filepath.Join(standaloneDir, "src")])
}

func TestKeepAliveScan_IoctlExcludedOnlyEdgeCases(t *testing.T) {
	ctx := context.Background()
	mountPoint := t.TempDir()

	// Real .git dir keeps standalone open under canPruneLoadedDir (entering excludedOnly=true).
	standaloneDir := filepath.Join(mountPoint, "standalone")
	require.NoError(t, os.MkdirAll(filepath.Join(standaloneDir, ".git"), 0755))
	unloadedExcludedDir := filepath.Join(standaloneDir, "unloaded_excluded")
	unloadedIncludedDir := filepath.Join(standaloneDir, "unloaded_included")
	emptyHolderDir := filepath.Join(standaloneDir, "empty_holder")

	hRemoteTree := testHash("excluded-only-remote-tree")
	hUnloadedExcludedBlob := testHash("unloaded-excluded-blob")
	hUnloadedIncludedTree := testHash("unloaded-included-tree")
	hEmptyHolderExcluded := testHash("empty-holder-excluded-blob")

	unloadedExcludedTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "file.txt", Mode: entities.FileModeRegular, Hash: hUnloadedExcludedBlob},
	})
	require.NoError(t, err)
	hUnloadedExcludedTree := entities.Hash(sha1.Sum(unloadedExcludedTreeBytes))

	tree := map[string][]*casdir.DirEntry{
		mountPoint: {
			makeDirEntry("standalone", casioctl.CASFS_FLAG_LOADED, 0, hRemoteTree),
		},
		standaloneDir: {
			makeDirEntry("unloaded_excluded", casioctl.CASFS_FLAG_EXCLUDED, 0, hUnloadedExcludedTree),
			makeDirEntry("unloaded_included", 0, 0, hUnloadedIncludedTree),
			makeDirEntry("empty_holder", casioctl.CASFS_FLAG_LOADED, 0, entities.EmptyDirHash),
		},
		emptyHolderDir: {
			makeFileEntry("excluded.bin", casioctl.CASFS_FLAG_LOADED|casioctl.CASFS_FLAG_EXCLUDED, 0, hEmptyHolderExcluded),
		},
	}

	var (
		scanMu      sync.Mutex
		scannedDirs = map[string]int{}
	)
	origScanDir := keepAliveScanDirFn
	keepAliveScanDirFn = func(path string, _ ...casdir.ReadDirOption) iter.Seq2[*casdir.DirEntry, error] {
		return func(yield func(*casdir.DirEntry, error) bool) {
			scanMu.Lock()
			scannedDirs[path]++
			scanMu.Unlock()
			for _, e := range tree[path] {
				if !yield(e, nil) {
					return
				}
			}
		}
	}
	t.Cleanup(func() { keepAliveScanDirFn = origScanDir })

	bindcas.SetGlobalCASFS(&fakeCASFS{
		nodes: map[string]fakeNodeState{
			mountPoint: {loaded: true, dirty: false, hash: hRemoteTree},
		},
	})
	t.Cleanup(func() { bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS("")) })

	store := &fakeRemoteStore{
		remote: map[entities.Hash]bool{hRemoteTree: true},
		objects: map[entities.Hash][]byte{
			hUnloadedExcludedTree: unloadedExcludedTreeBytes,
		},
		forbidGetObject: map[entities.Hash]error{
			hUnloadedIncludedTree: fmt.Errorf("non-excluded unloaded dir under clean remote ancestor should be skipped"),
		},
	}
	cli, getKept, _ := startFakeCachemanServer(t)
	_, err = KeepAliveScan(ctx, mountPoint, cli, store, 89)
	require.NoError(t, err)

	kept := getKept()
	require.Contains(t, kept, hUnloadedExcludedTree)
	require.Contains(t, kept, hUnloadedExcludedBlob)
	require.Contains(t, kept, hEmptyHolderExcluded)
	require.Zero(t, scannedDirs[unloadedExcludedDir])
	require.Zero(t, scannedDirs[unloadedIncludedDir])
	require.Equal(t, 1, scannedDirs[emptyHolderDir])
}
