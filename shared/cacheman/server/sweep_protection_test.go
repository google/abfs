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

package server

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/daemon"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
	"github.com/google/abfs/store"
	"github.com/google/abfs/workspaces"
)

type controllableRemoteServer struct {
	*inmemory.InMemoryServer
	failAll     atomic.Bool
	failHeaders atomic.Bool
	failXchg    atomic.Bool
	xchgCalls   atomic.Int32

	mu           sync.Mutex
	denied       map[entities.Hash]bool
	headerCounts map[entities.Hash]int32
}

func newControllableRemoteServer() *controllableRemoteServer {
	return &controllableRemoteServer{
		InMemoryServer: inmemory.New(),
		denied:         make(map[entities.Hash]bool),
		headerCounts:   make(map[entities.Hash]int32),
	}
}

func (s *controllableRemoteServer) hdrCount(h entities.Hash) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headerCounts[h]
}

func (s *controllableRemoteServer) deny(h entities.Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denied[h] = true
}

func (s *controllableRemoteServer) isDenied(h entities.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.denied[h]
}

func (s *controllableRemoteServer) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error {
	if s.isDenied(key) {
		_ = reader.Close()
		return status.Error(codes.PermissionDenied, "denied")
	}
	if s.failAll.Load() {
		_ = reader.Close()
		return status.Error(codes.Unavailable, "unavailable")
	}
	return s.InMemoryServer.PutObject(ctx, key, reader)
}

func (s *controllableRemoteServer) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	if s.failAll.Load() {
		return status.Error(codes.Unavailable, "unavailable")
	}
	return s.InMemoryServer.AddMapResult(ctx, from, to)
}

func (s *controllableRemoteServer) PutRefs(ctx context.Context, srv, project string, refs []entities.RefHash) error {
	if s.failAll.Load() {
		return status.Error(codes.Unavailable, "unavailable")
	}
	return s.InMemoryServer.PutRefs(ctx, srv, project, refs)
}

func (s *controllableRemoteServer) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	s.mu.Lock()
	for _, k := range keys {
		s.headerCounts[k]++
	}
	s.mu.Unlock()
	if s.failAll.Load() || s.failHeaders.Load() {
		return nil, status.Error(codes.Unavailable, "unavailable")
	}
	return s.InMemoryServer.Headers(ctx, keys)
}

func (s *controllableRemoteServer) XchgRef(ctx context.Context, srv, project, ref string, desired, current entities.Hash) error {
	s.xchgCalls.Add(1)
	if s.failAll.Load() || s.failXchg.Load() {
		return status.Error(codes.Unavailable, "unavailable")
	}
	return s.InMemoryServer.XchgRef(ctx, srv, project, ref, desired, current)
}

func (s *controllableRemoteServer) XchgRefs(ctx context.Context, srv, project string, refs []entities.RefXchg) error {
	s.xchgCalls.Add(1)
	if s.failAll.Load() || s.failXchg.Load() {
		return status.Error(codes.Unavailable, "unavailable")
	}
	return s.InMemoryServer.XchgRefs(ctx, srv, project, refs)
}

func newSweepProtectionTestCacheMan(t *testing.T, eagerPush bool) (*CacheMan, string) {
	t.Helper()
	tempDir, err := os.MkdirTemp("/tmp", "abfs-sweep-prot-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tempDir) })

	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
		EagerPush:   &eagerPush,
	}, instance.DefaultFlavor)
	t.Cleanup(func() { require.NoError(t, inst.Close()) })

	c, err := New(inst, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Stop()) })
	return c, cacheDir
}

func writeStaleLocalBlob(t *testing.T, c *CacheMan, content []byte, lastAlive time.Time) entities.Hash {
	t.Helper()
	h := objects.HashBlobBytes(content)
	require.NoError(t, c.store.WriteBlob(context.Background(), h, bytes.NewReader(content)))
	_, _, _, _, err := c.index.Put(h, &IndexEntry{
		EntryType: EntryTypeBlob, Loose: true, Local: true,
		Size: uint64(len(content)), LastAliveTime: lastAlive,
	})
	require.NoError(t, err)
	return h
}

func writeStaleLocalObject(t *testing.T, c *CacheMan, h entities.Hash, content []byte, entryType EntryType, lastAlive time.Time) entities.Hash {
	t.Helper()
	require.NoError(t, c.store.PutObject(context.Background(), h, content))
	_, _, _, _, err := c.index.Put(h, &IndexEntry{
		EntryType: entryType, Loose: true, Local: true,
		Size: uint64(len(content)), LastAliveTime: lastAlive,
	})
	require.NoError(t, err)
	return h
}

func writeStaleLocalTree(t *testing.T, c *CacheMan, entries []entities.FileEntry, lastAlive time.Time) entities.Hash {
	t.Helper()
	treeBytes, err := gitobjects.EncodeTree(entries)
	require.NoError(t, err)
	return writeStaleLocalObject(t, c, entities.Hash(sha1.Sum(treeBytes)), treeBytes, EntryTypeTree, lastAlive)
}

func encodeGitCommitObject(t *testing.T, treeHash entities.Hash, msg string) (entities.Hash, []byte) {
	t.Helper()
	body := fmt.Sprintf("tree %s\nauthor test <test@example.com> 1700000000 +0000\ncommitter test <test@example.com> 1700000000 +0000\n\n%s\n", treeHash, msg)
	var buf bytes.Buffer
	require.NoError(t, entities.WriteObject(string(gitobjects.ObjectTypeCommit), []byte(body), &buf))
	encoded := buf.Bytes()
	return entities.Hash(sha1.Sum(encoded)), encoded
}

func TestSweepProtectsDAGSyncPendingAndTransitiveDAG(t *testing.T) {
	ctx := context.Background()
	c, _ := newSweepProtectionTestCacheMan(t, true)

	remoteSrv := newControllableRemoteServer()
	remoteSrv.failAll.Store(true)

	c.updateTestConfig(func(cfg *instance.Config) {
		cfg.LocalOnly = false
		cfg.EagerPush = true
		cfg.ConcurrentUploads = 4
	})
	c.swapABFSClient(remoteSrv)

	syncer := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      remoteSrv,
		Accessor:     &dagSyncObjectAccessor{cache: c.store},
		WorkersCount: 4,
		OnPush: func(hash entities.Hash, reqType string) {
			if reqType == "ref" || reqType == "map" || reqType == "phony" {
				return
			}
			_ = c.markObjectRemote(hash, reqType)
		},
	})
	syncer.FailCooldown = 50 * time.Millisecond
	syncCtx, cancelSync := context.WithCancel(ctx)
	c.cancelSync = cancelSync
	c.sync.Store(syncer)
	go syncer.Start(syncCtx)

	staleTime := time.Now().Add(-2 * time.Hour)

	// 1. Direct pending blob in dagsync.
	hPendingBlob := writeStaleLocalBlob(t, c, []byte("pending-blob"), staleTime)
	syncer.PutBlob(hPendingBlob)

	// 2. Pending AddMapResult (EvalRequest -> EnvVars + InputBlob, EvalResponse -> OutputBlob).
	hInputBlob := writeStaleLocalBlob(t, c, []byte("map-input-blob"), staleTime)
	hOutputBlob := writeStaleLocalBlob(t, c, []byte("map-output-blob"), staleTime)

	envVars := &binding.EnvVars{Vars: map[string]string{"K": "V"}}
	envVarsBytes, err := envVars.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, envVars.Hash, envVarsBytes, EntryTypeObject, staleTime)

	evalReq := &binding.EvalRequest{
		Version:    binding.CurrentEvalRequestVersion,
		Command:    "cc -c a.c",
		EnvVars:    envVars.Hash,
		InputPatch: entities.Patch{{Path: "a.c", Hash: hInputBlob, Mode: entities.FileModeRegular}},
	}
	evalReqBytes, err := evalReq.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, evalReq.Hash, evalReqBytes, EntryTypeObject, staleTime)

	evalResp := &binding.EvalResponse{
		Version:     binding.CurrentEvalResponseVersion,
		EvalRequest: evalReq.Hash,
		WritePatch:  entities.Patch{{Path: "a.o", Hash: hOutputBlob, Mode: entities.FileModeRegular}},
	}
	evalRespBytes, err := evalResp.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, evalResp.Hash, evalRespBytes, EntryTypeObject, staleTime)
	c.NewMap(evalReq.Hash, evalResp.Hash, false)

	// 3. Pending PutRefs -> Commit -> RootTree -> SubTree -> LeafBlob.
	hRefLeafBlob := writeStaleLocalBlob(t, c, []byte("putrefs-leaf-blob"), staleTime)
	hSubTree := writeStaleLocalTree(t, c, []entities.FileEntry{{Name: "leaf.txt", Mode: entities.FileModeRegular, Hash: hRefLeafBlob}}, staleTime)
	hRootTree := writeStaleLocalTree(t, c, []entities.FileEntry{{Name: "sub", Mode: entities.FileModeDir, Hash: hSubTree}}, staleTime)
	hCommit, commitBytes := encodeGitCommitObject(t, hRootTree, "pending commit")
	writeStaleLocalObject(t, c, hCommit, commitBytes, EntryTypeObject, staleTime)
	require.NoError(t, c.putRefs(ctx, "test-srv", "test-proj", []entities.RefHash{{Ref: "refs/heads/pending", Hash: hCommit}}, false))

	// 4. Pending Phony -> Tree -> PhonyBlob.
	hPhonyBlob := writeStaleLocalBlob(t, c, []byte("phony-child-blob"), staleTime)
	hPhonyTree := writeStaleLocalTree(t, c, []entities.FileEntry{{Name: "phony.txt", Mode: entities.FileModeRegular, Hash: hPhonyBlob}}, staleTime)
	c.Phony(dagsync.RequestPriority(1), []entities.Hash{hPhonyTree}, func(error) {})

	// 5. Permission-denied blob and unreferenced garbage MUST still be swept.
	hDeniedBlob := writeStaleLocalBlob(t, c, []byte("permission-denied-blob"), staleTime)
	remoteSrv.deny(hDeniedBlob)
	syncer.PutBlob(hDeniedBlob)
	hGarbageBlob := writeStaleLocalBlob(t, c, []byte("unreferenced-garbage"), staleTime)

	// Wait until dagsync has registered the pending/denied requests in d.nodes.
	require.Eventually(t, func() bool {
		stDenied, okD := syncer.State(hDeniedBlob.String())
		stPending, okP := syncer.State(hPendingBlob.String())
		stPhony, okPh := syncer.State("phony:" + hPhonyTree.String())
		stMap, okM := syncer.State(fmt.Sprintf("map:%s->%s", evalReq.Hash, evalResp.Hash))
		return okD && stDenied == dagsync.FailedState &&
			okP && stPending == dagsync.FailedState &&
			okPh && stPhony == dagsync.FailedState &&
			okM && stMap == dagsync.FailedState
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, c.runLocalGCSweep(time.Time{}))

	mustSurvive := []entities.Hash{
		hPendingBlob, hInputBlob, hOutputBlob, hRefLeafBlob, hPhonyBlob,
		envVars.Hash, evalReq.Hash, evalResp.Hash, hSubTree, hRootTree, hCommit, hPhonyTree,
	}
	for _, h := range mustSurvive {
		require.NotNilf(t, c.index.Get(h), "pending DAG hash %s must survive Sweep", h)
	}
	for _, swept := range []entities.Hash{hDeniedBlob, hGarbageBlob} {
		require.Nilf(t, c.index.Get(swept), "expected %s to be swept", swept)
	}

	// Heal remote and verify all protected objects upload cleanly without ENOENT.
	remoteSrv.failAll.Store(false)
	require.Eventually(t, func() bool {
		for _, h := range mustSurvive {
			if ent := c.index.Get(h); ent == nil || !ent.Remote {
				return false
			}
		}
		return true
	}, 5*time.Second, 20*time.Millisecond)
}

func TestSweepProtectsRefsAllPendingWithoutDAGSync(t *testing.T) {
	c, _ := newSweepProtectionTestCacheMan(t, false)
	require.Nil(t, c.getSync())
	require.NotNil(t, c.refs)

	staleTime := time.Now().Add(-2 * time.Hour)

	// Include an already-Remote evicted subtree to confirm DAG expansion prunes at remote nodes.
	hEvictedRemoteSubtree := hashOf("already-remote-evicted-subtree")
	_, _, _, _, err := c.index.Put(hEvictedRemoteSubtree, &IndexEntry{
		EntryType: EntryTypeTree, Loose: true, Local: false, Remote: true, Size: 128,
	})
	require.NoError(t, err)

	hManifestBlob := writeStaleLocalBlob(t, c, []byte("refs-manifest-blob"), staleTime)
	md := &binding.MountDetails{Version: binding.CurrentMountDetailsVersion, ManifestHash: hManifestBlob}
	mdBytes, err := md.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, md.Hash, mdBytes, EntryTypeObject, staleTime)

	hRootBlob := writeStaleLocalBlob(t, c, []byte("refs-root-blob"), staleTime)
	hRootTree := writeStaleLocalTree(t, c, []entities.FileEntry{
		{Name: "root.txt", Mode: entities.FileModeRegular, Hash: hRootBlob},
		{Name: "remote_sub", Mode: entities.FileModeDir, Hash: hEvictedRemoteSubtree},
	}, staleTime)

	hStagedBlob := writeStaleLocalBlob(t, c, []byte("refs-staged-blob"), staleTime)
	idxSnap := &binding.IndexSnapObject{
		Version: binding.CurrentIndexSnapObjectVersion,
		Entries: []binding.IndexSnapEntry{{Name: "staged.go", Hash: hStagedBlob}},
	}
	idxSnapBytes, err := idxSnap.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, idxSnap.Hash, idxSnapBytes, EntryTypeObject, staleTime)

	hCommitBlob := writeStaleLocalBlob(t, c, []byte("refs-commit-blob"), staleTime)
	hCommitTree := writeStaleLocalTree(t, c, []entities.FileEntry{{Name: "c.go", Mode: entities.FileModeRegular, Hash: hCommitBlob}}, staleTime)
	hCommit, commitBytes := encodeGitCommitObject(t, hCommitTree, "ws git ref commit")
	writeStaleLocalObject(t, c, hCommit, commitBytes, EntryTypeObject, staleTime)

	gitSnap := &binding.GitSnap{
		Version:    binding.CurrentGitSnapVersion,
		GitDir:     ".git",
		ObjectsDir: ".git/objects",
		IndexHash:  idxSnap.Hash,
		Refs:       []entities.Hash{hCommit},
	}
	gitSnapBytes, err := gitSnap.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, gitSnap.Hash, gitSnapBytes, EntryTypeObject, staleTime)

	wsSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Mounts:  []binding.WSMount{{MountDetails: md.Hash}},
		Snapshot: binding.Snapshot{
			Root:     hRootTree,
			GitRepos: []binding.GitRepoSnapshot{{WorkDir: "proj", GitSnap: gitSnap.Hash}},
		},
	}
	wsSnapBytes, err := wsSnap.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, wsSnap.Hash, wsSnapBytes, EntryTypeObject, staleTime)

	refXchg := []entities.RefXchg{{Ref: "refs/abfs/ws/user/alice/myws", Desired: wsSnap.Hash}}
	require.NoError(t, c.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, refXchg))
	hGarbage := writeStaleLocalBlob(t, c, []byte("refs-test-garbage"), staleTime)

	require.NoError(t, c.runLocalGCSweep(time.Time{}))

	allProtected := []entities.Hash{
		wsSnap.Hash, md.Hash, hManifestBlob,
		hRootTree, hRootBlob,
		gitSnap.Hash, idxSnap.Hash, hStagedBlob,
		hCommit, hCommitTree, hCommitBlob,
	}
	for _, h := range allProtected {
		require.NotNilf(t, c.index.Get(h), "pending ref DAG hash %s must survive Sweep", h)
	}
	require.Nil(t, c.index.Get(hGarbage))

	// Once the pending ref is discarded, Sweep reclaims the DAG.
	require.NoError(t, c.refs.Discard(entities.ABFSMetaServer, entities.ABFSMetaProject, refXchg))
	require.NoError(t, c.runLocalGCSweep(time.Time{}))
	for _, h := range allProtected {
		require.Nilf(t, c.index.Get(h), "hash %s must be swept after pending ref is discarded", h)
	}
}

func TestXchgRefDiscardsPendingRefOnLinkBuildFailed(t *testing.T) {
	ctx := context.Background()
	c, _ := newSweepProtectionTestCacheMan(t, true)
	remoteSrv := inmemory.New()

	c.updateTestConfig(func(cfg *instance.Config) {
		cfg.LocalOnly = false
		cfg.ConcurrentUploads = 2
	})
	c.swapABFSClient(remoteSrv)

	syncer := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      remoteSrv,
		Accessor:     &dagSyncObjectAccessor{cache: c.store},
		WorkersCount: 2,
	})
	syncer.FailCooldown = 5 * time.Millisecond
	syncer.MaxLinkBuildRetries = 1
	syncer.HoldMissingLinkDuration = time.Hour
	syncCtx, cancelSync := context.WithCancel(ctx)
	c.cancelSync = cancelSync
	c.sync.Store(syncer)
	go syncer.Start(syncCtx)

	staleTime := time.Now().Add(-2 * time.Hour)
	missingBlob := objects.HashBlobBytes([]byte("never-written-blob"))
	brokenTree := writeStaleLocalTree(t, c, []entities.FileEntry{
		{Name: "missing.txt", Mode: entities.FileModeRegular, Hash: missingBlob},
	}, staleTime)

	const refName = "refs/abfs/ws/user/alice/broken-ws"
	err := c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: entities.ZeroHash, Desired: brokenTree},
	}, true)
	require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)

	// Persistent outbox entry must be discarded so subsequent XchgRefs from the same base
	// succeed and Sweep can reclaim the unuploadable tree.
	pending, err := c.refs.AllPending()
	require.NoError(t, err)
	require.Empty(t, pending)

	require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: entities.ZeroHash, Desired: entities.EmptyDirHash},
	}, true))

	require.NoError(t, c.runLocalGCSweep(time.Time{}))
	require.Nil(t, c.index.Get(brokenTree))
}

func TestXchgRefOutageDuringMissingLinkProbe(t *testing.T) {
	for _, tc := range []struct {
		name         string
		seedRemotely bool
	}{
		{name: "recovers_when_child_exists_remotely", seedRemotely: true},
		{name: "discards_and_sweeps_when_confirmed_absent", seedRemotely: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, _ := newSweepProtectionTestCacheMan(t, true)
			remoteSrv := newControllableRemoteServer()

			c.updateTestConfig(func(cfg *instance.Config) {
				cfg.LocalOnly = false
				cfg.ConcurrentUploads = 2
			})
			c.swapABFSClient(remoteSrv)

			syncer := dagsync.New(&dagsync.DagSyncOpts{
				Updater:      remoteSrv,
				Accessor:     &dagSyncObjectAccessor{cache: c.store},
				WorkersCount: 2,
			})
			syncer.FailCooldown = 10 * time.Millisecond
			syncer.MaxLinkBuildRetries = 1
			syncer.HoldMissingLinkDuration = time.Hour
			syncCtx, cancelSync := context.WithCancel(ctx)
			c.cancelSync = cancelSync
			c.sync.Store(syncer)
			go syncer.Start(syncCtx)

			staleTime := time.Now().Add(-2 * time.Hour)
			childData := []byte("remote-only-or-missing-child")
			childHash := objects.HashBlobBytes(childData)
			treeHash := writeStaleLocalTree(t, c, []entities.FileEntry{
				{Name: "child.txt", Mode: entities.FileModeRegular, Hash: childHash},
			}, staleTime)

			// Block Headers probes from the start so the final retry cannot race past
			// before failAll is enabled, then flip the entire remote offline once
			// childHash enters FailedLinkBuildState.
			remoteSrv.failHeaders.Store(true)
			const refName = "refs/abfs/ws/user/alice/outage-ws"
			errC := make(chan error, 1)
			go func() {
				errC <- c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
					{Ref: refName, Current: entities.ZeroHash, Desired: treeHash},
				}, true)
			}()

			require.Eventually(t, func() bool {
				st, ok := syncer.State(childHash.String())
				return ok && st == dagsync.FailedLinkBuildState
			}, 5*time.Second, time.Millisecond)
			remoteSrv.failAll.Store(true)
			remoteSrv.failHeaders.Store(false)
			beforeHdr := remoteSrv.hdrCount(childHash)

			// Wait for at least 3 failed Headers probes during the outage: c.refs must NOT
			// be discarded and Sweep must NOT evict treeHash while reachability is unknown.
			require.Eventually(t, func() bool {
				return remoteSrv.hdrCount(childHash) >= beforeHdr+3
			}, 5*time.Second, 2*time.Millisecond)
			select {
			case err := <-errC:
				t.Fatalf("xchgRefs returned early during outage: %v", err)
			default:
			}
			pending, err := c.refs.AllPending()
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.NoError(t, c.runLocalGCSweep(time.Time{}))
			require.NotNil(t, c.index.Get(treeHash))

			if tc.seedRemotely {
				require.NoError(t, remoteSrv.InMemoryServer.PutObject(
					ctx, childHash, remote.NewBlobReader(io.NopCloser(bytes.NewReader(childData)), int64(len(childData))),
				))
			}
			remoteSrv.failAll.Store(false)

			select {
			case err := <-errC:
				if tc.seedRemotely {
					require.NoError(t, err)
					refs, gErr := remoteSrv.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{refName})
					require.NoError(t, gErr)
					require.Equal(t, []entities.Hash{treeHash}, refs)
				} else {
					require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)
					require.NoError(t, c.runLocalGCSweep(time.Time{}))
					require.Nil(t, c.index.Get(treeHash))
					// Subsequent healthy ref update succeeds cleanly.
					require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
						{Ref: refName, Current: entities.ZeroHash, Desired: entities.EmptyDirHash},
					}, true))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for xchgRefs after remote recovered")
			}

			pending, err = c.refs.AllPending()
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestBadgerRefsDiscardChainAware(t *testing.T) {
	c, _ := newSweepProtectionTestCacheMan(t, false)
	const refName = "refs/abfs/ws/user/alice/discard-guard"
	h1 := objects.HashBlobBytes([]byte("desired-1"))
	h2 := objects.HashBlobBytes([]byte("desired-2"))

	// Uncollapsed chain: ZeroHash -> h1, then h1 -> h2.
	require.NoError(t, c.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: entities.ZeroHash, Desired: h1},
	}))
	require.NoError(t, c.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: h1, Desired: h2},
	}))

	// Discarding a failed tail (h1 -> h2) preserves the still-in-flight head (ZeroHash -> h1).
	require.NoError(t, c.refs.Discard(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: h1, Desired: h2},
	}))
	pending, err := c.refs.AllPending()
	require.NoError(t, err)
	require.Equal(t, []PendingRef{{
		Server:  entities.ABFSMetaServer,
		Project: entities.ABFSMetaProject,
		Ref:     refName,
		Current: entities.ZeroHash,
		Desired: h1,
	}}, pending)

	// Re-append h1 -> h2; discarding the failed head (ZeroHash -> h1) truncates the invalidated tail too.
	require.NoError(t, c.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: h1, Desired: h2},
	}))
	require.NoError(t, c.refs.Discard(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: entities.ZeroHash, Desired: h1},
	}))
	pending, err = c.refs.AllPending()
	require.NoError(t, err)
	require.Empty(t, pending)

	// Stale discard for an older transition does not remove a newer unrelated update.
	require.NoError(t, c.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: entities.ZeroHash, Desired: h2},
	}))
	require.NoError(t, c.refs.Discard(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refName, Current: entities.ZeroHash, Desired: h1},
	}))
	pending, err = c.refs.AllPending()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, h2, pending[0].Desired)
}

func TestTryAddPendingRefsRehydrationDuringOutage(t *testing.T) {
	ctx := context.Background()
	tempDir, err := os.MkdirTemp("/tmp", "abfs-rehydrate-outage-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tempDir) })

	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
		EagerPush:   &trueVal,
	}, instance.DefaultFlavor)
	t.Cleanup(func() { require.NoError(t, inst.Close()) })

	c1, err := New(inst, nil)
	require.NoError(t, err)

	staleTime := time.Now().Add(-2 * time.Hour)
	remoteChildData := []byte("rehydrate-remote-child")
	remoteChild := objects.HashBlobBytes(remoteChildData)
	absentChild := objects.HashBlobBytes([]byte("rehydrate-absent-child"))
	treeRemote := writeStaleLocalTree(t, c1, []entities.FileEntry{
		{Name: "remote.txt", Mode: entities.FileModeRegular, Hash: remoteChild},
	}, staleTime)
	treeAbsent := writeStaleLocalTree(t, c1, []entities.FileEntry{
		{Name: "absent.txt", Mode: entities.FileModeRegular, Hash: absentChild},
	}, staleTime)

	const refRecover = "refs/abfs/ws/user/alice/rehydrate-recover"
	const refAbsent = "refs/abfs/ws/user/alice/rehydrate-absent"
	require.NoError(t, c1.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
		{Ref: refRecover, Current: entities.ZeroHash, Desired: treeRemote},
		{Ref: refAbsent, Current: entities.ZeroHash, Desired: treeAbsent},
	}))
	require.NoError(t, c1.Stop())

	// Restart CacheMan and rehydrate pending refs while remote is initially down.
	c2, err := New(inst, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c2.Stop()) })

	remoteSrv := newControllableRemoteServer()
	remoteSrv.failAll.Store(true)
	c2.updateTestConfig(func(cfg *instance.Config) {
		cfg.LocalOnly = false
		cfg.ConcurrentUploads = 2
	})
	c2.swapABFSClient(remoteSrv)

	syncer := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      remoteSrv,
		Accessor:     &dagSyncObjectAccessor{cache: c2.store},
		WorkersCount: 2,
	})
	syncer.FailCooldown = 5 * time.Millisecond
	syncer.MaxLinkBuildRetries = 1
	syncer.HoldMissingLinkDuration = time.Hour
	syncCtx, cancelSync := context.WithCancel(ctx)
	c2.cancelSync = cancelSync
	c2.sync.Store(syncer)
	go syncer.Start(syncCtx)

	c2.tryAddPendingRefs()

	// Wait until both rehydrated refs have entered FailedState while remote is down,
	// then allow XchgRef to discover the missing children while holding Headers probes down.
	recTag := fmt.Sprintf("xchg-refs:%s,%s:%s:%s->%s", entities.ABFSMetaServer, entities.ABFSMetaProject, refRecover, entities.ZeroHash, treeRemote)
	absTag := fmt.Sprintf("xchg-refs:%s,%s:%s:%s->%s", entities.ABFSMetaServer, entities.ABFSMetaProject, refAbsent, entities.ZeroHash, treeAbsent)
	require.Eventually(t, func() bool {
		stR, okR := syncer.State(recTag)
		stA, okA := syncer.State(absTag)
		return okR && stR == dagsync.FailedState && okA && stA == dagsync.FailedState && remoteSrv.xchgCalls.Load() >= 2
	}, 5*time.Second, 2*time.Millisecond)
	pending, err := c2.refs.AllPending()
	require.NoError(t, err)
	require.Len(t, pending, 2)

	remoteSrv.failHeaders.Store(true)
	remoteSrv.failAll.Store(false)
	require.Eventually(t, func() bool {
		stR, okR := syncer.State(remoteChild.String())
		stA, okA := syncer.State(absentChild.String())
		return okR && stR == dagsync.FailedLinkBuildState && okA && stA == dagsync.FailedLinkBuildState
	}, 5*time.Second, time.Millisecond)

	// Drop the remote again and wait for at least 2 failed Headers probes per child:
	// both refs and trees must remain protected.
	remoteSrv.failAll.Store(true)
	remoteSrv.failHeaders.Store(false)
	beforeRemote := remoteSrv.hdrCount(remoteChild)
	beforeAbsent := remoteSrv.hdrCount(absentChild)
	require.Eventually(t, func() bool {
		return remoteSrv.hdrCount(remoteChild) >= beforeRemote+2 &&
			remoteSrv.hdrCount(absentChild) >= beforeAbsent+2
	}, 5*time.Second, 2*time.Millisecond)
	pending, err = c2.refs.AllPending()
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.NoError(t, c2.runLocalGCSweep(time.Time{}))
	require.NotNil(t, c2.index.Get(treeRemote))
	require.NotNil(t, c2.index.Get(treeAbsent))

	// Seed only remoteChild and restore reachability.
	require.NoError(t, remoteSrv.InMemoryServer.PutObject(
		ctx, remoteChild, remote.NewBlobReader(io.NopCloser(bytes.NewReader(remoteChildData)), int64(len(remoteChildData))),
	))
	remoteSrv.failAll.Store(false)

	require.Eventually(t, func() bool {
		p, pErr := c2.refs.AllPending()
		return pErr == nil && len(p) == 0
	}, 5*time.Second, 10*time.Millisecond)

	refs, err := remoteSrv.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{refRecover, refAbsent})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{treeRemote, entities.ZeroHash}, refs)

	require.NoError(t, c2.runLocalGCSweep(time.Time{}))
	require.Nil(t, c2.index.Get(treeAbsent))
}

func TestXchgRefChainedThroughCacheMan(t *testing.T) {
	t.Run("broken_head_drops_invalidated_tail", func(t *testing.T) {
		ctx := context.Background()
		c, _ := newSweepProtectionTestCacheMan(t, true)
		remoteSrv := newControllableRemoteServer()
		remoteSrv.failHeaders.Store(true)

		c.updateTestConfig(func(cfg *instance.Config) {
			cfg.LocalOnly = false
			cfg.ConcurrentUploads = 2
		})
		c.swapABFSClient(remoteSrv)

		syncer := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      remoteSrv,
			Accessor:     &dagSyncObjectAccessor{cache: c.store},
			WorkersCount: 2,
		})
		syncer.FailCooldown = 5 * time.Millisecond
		syncer.MaxLinkBuildRetries = 1
		syncer.HoldMissingLinkDuration = time.Hour
		syncCtx, cancelSync := context.WithCancel(ctx)
		c.cancelSync = cancelSync
		c.sync.Store(syncer)
		go syncer.Start(syncCtx)

		staleTime := time.Now().Add(-2 * time.Hour)
		missingChild := objects.HashBlobBytes([]byte("chained-missing-child"))
		brokenTree := writeStaleLocalTree(t, c, []entities.FileEntry{
			{Name: "missing.txt", Mode: entities.FileModeRegular, Hash: missingChild},
		}, staleTime)

		const refName = "refs/abfs/ws/user/alice/chained-ws"
		// R1: ZeroHash -> brokenTree (stays blocked while failHeaders holds the probe).
		require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
			{Ref: refName, Current: entities.ZeroHash, Desired: brokenTree},
		}, false))
		require.Eventually(t, func() bool {
			st, ok := syncer.State(missingChild.String())
			return ok && st == dagsync.FailedLinkBuildState
		}, 5*time.Second, time.Millisecond)

		// R2: brokenTree -> EmptyDirHash chains behind R1 in both dagsync and c.refs.
		require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
			{Ref: refName, Current: brokenTree, Desired: entities.EmptyDirHash},
		}, false))
		r2Tag := fmt.Sprintf("xchg-refs:%s,%s:%s:%s->%s", entities.ABFSMetaServer, entities.ABFSMetaProject, refName, brokenTree, entities.EmptyDirHash)
		require.Eventually(t, func() bool {
			st, ok := syncer.State(r2Tag)
			return ok && st == dagsync.BlockedState
		}, 5*time.Second, time.Millisecond)

		// Once Headers confirms missingChild absent, R1 fails with ErrLinkBuildFailed and
		// truncates [ZeroHash, brokenTree, EmptyDirHash] from c.refs; R2 hits remote ErrRefMismatch.
		remoteSrv.failHeaders.Store(false)
		require.Eventually(t, func() bool {
			p, pErr := c.refs.AllPending()
			_, r2Exists := syncer.State(r2Tag)
			return pErr == nil && len(p) == 0 && !r2Exists
		}, 5*time.Second, 10*time.Millisecond)

		// Remote must remain unchanged at ZeroHash and Sweep can reclaim brokenTree.
		refs, err := remoteSrv.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{refName})
		require.NoError(t, err)
		require.Equal(t, []entities.Hash{entities.ZeroHash}, refs)

		require.NoError(t, c.runLocalGCSweep(time.Time{}))
		require.Nil(t, c.index.Get(brokenTree))

		require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
			{Ref: refName, Current: entities.ZeroHash, Desired: entities.EmptyDirHash},
		}, true))
	})

	t.Run("broken_tail_preserves_in_flight_head", func(t *testing.T) {
		ctx := context.Background()
		c, _ := newSweepProtectionTestCacheMan(t, true)
		remoteSrv := newControllableRemoteServer()
		remoteSrv.failXchg.Store(true)

		c.updateTestConfig(func(cfg *instance.Config) {
			cfg.LocalOnly = false
			cfg.ConcurrentUploads = 2
		})
		c.swapABFSClient(remoteSrv)

		syncer := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      remoteSrv,
			Accessor:     &dagSyncObjectAccessor{cache: c.store},
			WorkersCount: 2,
		})
		syncer.FailCooldown = 5 * time.Millisecond
		syncer.MaxLinkBuildRetries = 1
		syncer.HoldMissingLinkDuration = time.Hour
		syncCtx, cancelSync := context.WithCancel(ctx)
		c.cancelSync = cancelSync
		c.sync.Store(syncer)
		go syncer.Start(syncCtx)

		staleTime := time.Now().Add(-2 * time.Hour)
		goodBlob := writeStaleLocalBlob(t, c, []byte("chained-good-blob"), staleTime)
		goodTree := writeStaleLocalTree(t, c, []entities.FileEntry{
			{Name: "good.txt", Mode: entities.FileModeRegular, Hash: goodBlob},
		}, staleTime)
		missingChild := objects.HashBlobBytes([]byte("chained-tail-missing"))
		brokenTree := writeStaleLocalTree(t, c, []entities.FileEntry{
			{Name: "missing.txt", Mode: entities.FileModeRegular, Hash: missingChild},
		}, staleTime)

		const refName = "refs/abfs/ws/user/alice/chained-tail-fail"
		// R1: ZeroHash -> goodTree stays in flight while failXchg holds XchgRef.
		require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
			{Ref: refName, Current: entities.ZeroHash, Desired: goodTree},
		}, false))
		r1Tag := fmt.Sprintf("xchg-refs:%s,%s:%s:%s->%s", entities.ABFSMetaServer, entities.ABFSMetaProject, refName, entities.ZeroHash, goodTree)
		require.Eventually(t, func() bool {
			st, ok := syncer.State(r1Tag)
			return ok && st == dagsync.FailedState
		}, 5*time.Second, 2*time.Millisecond)

		// R2: goodTree -> brokenTree fails ErrLinkBuildFailed while R1 is still in flight.
		// Pre-push brokenTree so missingChild is discovered and fails R2 even while R1 blocks R2's Execute.
		syncer.PutObject(brokenTree)
		require.NoError(t, c.xchgRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
			{Ref: refName, Current: goodTree, Desired: brokenTree},
		}, false))
		r2Tag := fmt.Sprintf("xchg-refs:%s,%s:%s:%s->%s", entities.ABFSMetaServer, entities.ABFSMetaProject, refName, goodTree, brokenTree)
		require.Eventually(t, func() bool {
			stM, okM := syncer.State(missingChild.String())
			_, r2Exists := syncer.State(r2Tag)
			pending, pErr := c.refs.AllPending()
			return okM && stM == dagsync.FailedState && !r2Exists && pErr == nil && len(pending) == 1
		}, 5*time.Second, 5*time.Millisecond)

		// R2's Discard must preserve R1 (ZeroHash -> goodTree) in c.refs and local Get.
		pending, err := c.refs.AllPending()
		require.NoError(t, err)
		require.Equal(t, []PendingRef{{
			Server:  entities.ABFSMetaServer,
			Project: entities.ABFSMetaProject,
			Ref:     refName,
			Current: entities.ZeroHash,
			Desired: goodTree,
		}}, pending)
		gotLocal, foundLocal, err := c.refs.Get(entities.ABFSMetaServer, entities.ABFSMetaProject, []string{refName})
		require.NoError(t, err)
		require.Equal(t, []bool{true}, foundLocal)
		require.Equal(t, []entities.Hash{goodTree}, gotLocal)

		// Sweep must still protect goodTree while reclaiming brokenTree.
		require.NoError(t, c.runLocalGCSweep(time.Time{}))
		require.NotNil(t, c.index.Get(goodTree))
		require.Nil(t, c.index.Get(brokenTree))

		// Once XchgRef succeeds, R1 updates remote to goodTree and drains c.refs.
		remoteSrv.failXchg.Store(false)
		require.Eventually(t, func() bool {
			p, pErr := c.refs.AllPending()
			return pErr == nil && len(p) == 0
		}, 5*time.Second, 10*time.Millisecond)
		refs, err := remoteSrv.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{refName})
		require.NoError(t, err)
		require.Equal(t, []entities.Hash{goodTree}, refs)
	})

	t.Run("coalesces_chain_once_on_restart", func(t *testing.T) {
		ctx := context.Background()
		tempDir, err := os.MkdirTemp("/tmp", "abfs-coalesce-restart-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(tempDir) })

		cacheDir := filepath.Join(tempDir, "cache")
		logDir := filepath.Join(tempDir, "log")
		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
		require.NoError(t, os.MkdirAll(logDir, 0755))

		trueVal := true
		inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
			CacheDir:    &cacheDir,
			LogDir:      &logDir,
			LocalOnly:   &trueVal,
			EnableIndex: &trueVal,
			EagerPush:   &trueVal,
		}, instance.DefaultFlavor)
		t.Cleanup(func() { require.NoError(t, inst.Close()) })

		c1, err := New(inst, nil)
		require.NoError(t, err)

		staleTime := time.Now().Add(-2 * time.Hour)
		b1 := writeStaleLocalBlob(t, c1, []byte("restart-b1"), staleTime)
		t1 := writeStaleLocalTree(t, c1, []entities.FileEntry{{Name: "1", Mode: entities.FileModeRegular, Hash: b1}}, staleTime)
		b2 := writeStaleLocalBlob(t, c1, []byte("restart-b2"), staleTime)
		t2 := writeStaleLocalTree(t, c1, []entities.FileEntry{{Name: "2", Mode: entities.FileModeRegular, Hash: b2}}, staleTime)

		const refName = "refs/abfs/ws/user/alice/coalesce-restart"
		require.NoError(t, c1.refs.Put(entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefXchg{
			{Ref: refName, Current: entities.ZeroHash, Desired: t1},
			{Ref: refName, Current: t1, Desired: t2},
		}))
		// Before restart, both transitions remain uncollapsed in c1.refs.
		pending, err := c1.refs.AllPending()
		require.NoError(t, err)
		require.Len(t, pending, 2)
		require.NoError(t, c1.Stop())

		// Restart CacheMan and rehydrate via tryAddPendingRefs: collapses ZeroHash -> t1 -> t2 into ZeroHash -> t2.
		c2, err := New(inst, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c2.Stop()) })

		remoteSrv := newControllableRemoteServer()
		c2.updateTestConfig(func(cfg *instance.Config) {
			cfg.LocalOnly = false
			cfg.ConcurrentUploads = 2
		})
		c2.swapABFSClient(remoteSrv)

		syncer := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      remoteSrv,
			Accessor:     &dagSyncObjectAccessor{cache: c2.store},
			WorkersCount: 2,
		})
		syncer.FailCooldown = 5 * time.Millisecond
		syncCtx, cancelSync := context.WithCancel(ctx)
		c2.cancelSync = cancelSync
		c2.sync.Store(syncer)
		go syncer.Start(syncCtx)

		c2.tryAddPendingRefs()

		require.Eventually(t, func() bool {
			p, pErr := c2.refs.AllPending()
			return pErr == nil && len(p) == 0
		}, 5*time.Second, 10*time.Millisecond)
		refs, err := remoteSrv.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{refName})
		require.NoError(t, err)
		require.Equal(t, []entities.Hash{t2}, refs)
		// Only one XchgRef (ZeroHash -> t2) was replayed after coalescing (plus at most one initial ErrObjectLinkValidation retry).
		hdrs, err := remoteSrv.InMemoryServer.Headers(ctx, []remote.Hash{t1, t2})
		require.NoError(t, err)
		require.True(t, hdrs[0].IsEmpty(), "intermediate t1 should be skipped after restart coalesce")
		require.False(t, hdrs[1].IsEmpty(), "final t2 must be uploaded")
	})
}

func TestSweepAbortsOnProtectedProviderError(t *testing.T) {
	c, _ := newSweepProtectionTestCacheMan(t, false)
	hBlob := writeStaleLocalBlob(t, c, []byte("survive-on-error"), time.Now().Add(-2*time.Hour))

	deleted, err := c.index.Sweep(time.Now().Add(-1*time.Hour).UnixNano(), func() (map[entities.Hash]struct{}, error) {
		return nil, errors.New("pending refs read failed")
	})
	require.Error(t, err)
	require.Zero(t, deleted)
	require.NotNil(t, c.index.Get(hBlob))
}

type mockKeepAliveCASFS struct{ bindcas.CASFS }

func (mockKeepAliveCASFS) SetExcluded(string, bool) error     { return nil }
func (mockKeepAliveCASFS) Loaded(string) (bool, error)        { return true, nil }
func (mockKeepAliveCASFS) Dirty(string) (bool, error)         { return true, nil }
func (mockKeepAliveCASFS) Hash(string) (entities.Hash, error) { return entities.EmptyDirHash, nil }

func TestSweepProtectsActiveWSLastPendingEndToEnd(t *testing.T) {
	ctx := context.Background()
	c, cacheDir := newSweepProtectionTestCacheMan(t, false)
	c.localGCThresholdNs.Store(int64(-100 * time.Millisecond))
	c.localGC.gcInterval = 10 * time.Millisecond
	c.localGC.lastSweepTime = time.Now().Add(-1 * time.Hour)
	if bi, ok := c.index.(*badgerIndex); ok {
		if bis, ok := bi.indexStore.(*BadgerIndexStore); ok {
			bis.keepAliveCooldownNs.Store(int64(5 * time.Millisecond))
		}
	}

	serveCtx, cancelServe := context.WithCancel(ctx)
	t.Cleanup(cancelServe)
	go func() { _ = c.Serve(serveCtx) }()
	for _, sockName := range []string{"socket", "http.socket"} {
		sockPath := filepath.Join(cacheDir, sockName)
		require.Eventually(t, func() bool {
			conn, err := net.Dial("unix", sockPath)
			if err == nil {
				_ = conn.Close()
				return true
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
	}

	casStore, err := store.NewCASStoreWithOpts(store.CASStoreOpts{
		CacheDir: cacheDir, LocalOnly: false, FetchTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = casStore.Close() })
	cli := casStore.CachemanClient()

	bindcas.SetGlobalCASFS(mockKeepAliveCASFS{})
	t.Cleanup(func() { bindcas.SetGlobalCASFS(bindcas.NewExternalCASFS("")) })

	mountDir := t.TempDir()
	staleTime := time.Now().Add(-2 * time.Hour)

	hRootBlob := writeStaleLocalBlob(t, c, []byte("activews-pending-root-blob"), staleTime)
	hRootTree := writeStaleLocalTree(t, c, []entities.FileEntry{{Name: "f.txt", Mode: entities.FileModeRegular, Hash: hRootBlob}}, staleTime)

	hStagedBlob := writeStaleLocalBlob(t, c, []byte("activews-pending-staged-blob"), staleTime)
	idxSnap := &binding.IndexSnapObject{
		Version: binding.CurrentIndexSnapObjectVersion,
		Entries: []binding.IndexSnapEntry{{Name: "a.go", Hash: hStagedBlob}},
	}
	idxSnapBytes, err := idxSnap.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, idxSnap.Hash, idxSnapBytes, EntryTypeObject, staleTime)

	gitSnap := &binding.GitSnap{
		Version: binding.CurrentGitSnapVersion, GitDir: ".git", ObjectsDir: ".git/objects", IndexHash: idxSnap.Hash,
	}
	gitSnapBytes, err := gitSnap.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, gitSnap.Hash, gitSnapBytes, EntryTypeObject, staleTime)

	hGarbage := writeStaleLocalBlob(t, c, []byte("activews-garbage"), staleTime)

	ws := &workspaces.Workspaces{
		User: "alice", Store: casStore, Cacheman: cli,
		XchgRef: func(context.Context, string, entities.Hash, entities.Hash) error {
			return errors.New("sync client not initialized")
		},
	}
	active := workspaces.NewActive("ws1", mountDir, nil, ws, nil, mockKeepAliveCASFS{})
	wsSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		UUID:    active.UUID,
		Time:    time.Now(),
		Snapshot: binding.Snapshot{
			Root:     hRootTree,
			GitRepos: []binding.GitRepoSnapshot{{WorkDir: "proj", GitSnap: gitSnap.Hash}},
		},
	}
	require.Error(t, active.PutWSSnapshot(ctx, wsSnap, entities.ZeroHash))
	require.NoError(t, active.WriteStatus())

	require.Eventually(t, func() bool { return c.index.Get(wsSnap.Hash) != nil }, 2*time.Second, 5*time.Millisecond)
	cp := *wsSnap
	wsSnapBytes, err := cp.EncodeBytes()
	require.NoError(t, err)
	writeStaleLocalObject(t, c, wsSnap.Hash, wsSnapBytes, EntryTypeObject, staleTime)

	leaseID, err := cli.AcquireScanLeaseForMount(ctx, mountDir)
	require.NoError(t, err)
	_, err = daemon.KeepAliveScan(ctx, mountDir, cli, casStore, leaseID)
	require.NoError(t, err)
	require.NoError(t, cli.ReleaseScanLeaseWithError(leaseID, nil))

	for _, h := range []entities.Hash{wsSnap.Hash, hRootTree, hRootBlob, gitSnap.Hash, idxSnap.Hash, hStagedBlob} {
		require.NotNilf(t, c.index.Get(h), "ActiveWS.lastPending hash %s must survive Sweep", h)
	}
	require.Nil(t, c.index.Get(hGarbage))
}
