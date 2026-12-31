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
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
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
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
	"github.com/google/abfs/store"
)

var errTestPermissionDenied = status.Error(codes.PermissionDenied, "permission denied by ACL policy")

type aclRemoteServer struct {
	*inmemory.InMemoryServer
	remoteReadOnly bool
	mapsAllowed    bool
	refsAllowed    bool

	putObjectCount    atomic.Int64
	addMapResultCount atomic.Int64
	putRefsCount      atomic.Int64

	mu             sync.Mutex
	deniedObjects  map[entities.Hash]bool
	deniedAttempts map[entities.Hash]int
	bundledBlobs   map[entities.Hash][]remote.BundledObject
	bundledObjects map[entities.Hash][]remote.BundledObject
	bundledMaps    map[entities.Hash][]remote.BundledMapResult
}

func newACLRemoteServer(remoteReadOnly, mapsAllowed, refsAllowed bool) *aclRemoteServer {
	return &aclRemoteServer{
		InMemoryServer: inmemory.New(),
		remoteReadOnly: remoteReadOnly,
		mapsAllowed:    mapsAllowed,
		refsAllowed:    refsAllowed,
		deniedObjects:  make(map[entities.Hash]bool),
		deniedAttempts: make(map[entities.Hash]int),
		bundledBlobs:   make(map[entities.Hash][]remote.BundledObject),
		bundledObjects: make(map[entities.Hash][]remote.BundledObject),
		bundledMaps:    make(map[entities.Hash][]remote.BundledMapResult),
	}
}

func (s *aclRemoteServer) denyObject(h entities.Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deniedObjects[h] = true
}

func (s *aclRemoteServer) deniedAttemptCount(h entities.Hash) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deniedAttempts[h]
}

func (s *aclRemoteServer) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error {
	if s.remoteReadOnly {
		_ = reader.Close()
		return errTestPermissionDenied
	}
	s.mu.Lock()
	if s.deniedObjects[key] {
		s.deniedAttempts[key]++
		s.mu.Unlock()
		_ = reader.Close()
		return errTestPermissionDenied
	}
	s.mu.Unlock()
	s.putObjectCount.Add(1)
	return s.InMemoryServer.PutObject(ctx, key, reader)
}

func (s *aclRemoteServer) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	s.addMapResultCount.Add(1)
	if s.remoteReadOnly || !s.mapsAllowed {
		return errTestPermissionDenied
	}
	return s.InMemoryServer.AddMapResult(ctx, from, to)
}

func (s *aclRemoteServer) PutRefs(ctx context.Context, srv string, project string, refs []entities.RefHash) error {
	s.putRefsCount.Add(1)
	if s.remoteReadOnly || !s.refsAllowed {
		return errTestPermissionDenied
	}
	return s.InMemoryServer.PutRefs(ctx, srv, project, refs)
}

func (s *aclRemoteServer) GetObject(ctx context.Context, hash remote.Hash) (remote.ContentReadCloser, error) {
	rc, err := s.InMemoryServer.GetObject(ctx, hash)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	blobs := s.bundledBlobs[hash]
	objs := s.bundledObjects[hash]
	maps := s.bundledMaps[hash]
	s.mu.Unlock()
	if len(blobs) > 0 || len(objs) > 0 || len(maps) > 0 {
		return remote.NewBundledReader(rc, blobs, objs, maps), nil
	}
	return rc, nil
}

func requireCasfsKmod(t *testing.T) string {
	t.Helper()
	mounterBin, err := exec.LookPath("casfs-mounter")
	if err != nil {
		t.Skipf("skipping test: casfs-mounter not in PATH: %v", err)
	}

	probeDir := t.TempDir()
	mntDir := filepath.Join(probeDir, "mnt")
	cacheDir := filepath.Join(probeDir, "cache")
	require.NoError(t, os.MkdirAll(mntDir, 0700))
	require.NoError(t, os.Chmod(mntDir, 0700))
	require.NoError(t, os.MkdirAll(cacheDir, 0700))
	require.NoError(t, os.Chmod(cacheDir, 0700))

	out, err := exec.Command(mounterBin, mntDir, "--cache-dir", cacheDir, "--local").CombinedOutput()
	if err != nil {
		t.Skipf("skipping test: casfs mount unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}
	uOut, uErr := exec.Command(mounterBin, "-u", mntDir).CombinedOutput()
	require.NoError(t, uErr, "casfs-mounter -u probe failed: %s", string(uOut))
	return mounterBin
}

func mountCasfsKmod(t *testing.T, mounterBin, mntDir, cacheDir string, localOnly bool) bindcas.CASFS {
	t.Helper()

	args := []string{mntDir, "--cache-dir", cacheDir}
	if localOnly {
		args = append(args, "--local")
	}
	cmd := exec.Command(mounterBin, args...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "casfs-mounter mount failed: %s", string(out))

	t.Cleanup(func() {
		for attempt := range 10 {
			uCmd := exec.Command(mounterBin, "-u", mntDir)
			uOut, uErr := uCmd.CombinedOutput()
			if uErr == nil {
				return
			}
			if attempt == 9 {
				t.Errorf("casfs-mounter -u %s failed: %v (%s)", mntDir, uErr, string(uOut))
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	casfs := bindcas.NewExternalCASFS(mntDir)
	require.NoError(t, casfs.CreateControl(mntDir))
	return casfs
}

func writeTestBlob(t *testing.T, ctx context.Context, casStore entities.CASStore, data []byte) entities.Hash {
	t.Helper()
	h := objects.HashBlobBytes(data)
	require.NoError(t, casStore.WriteBlob(ctx, h, int64(len(data)), bytes.NewReader(data)))
	return h
}

func encodeGitTreeObject(t *testing.T, name string, mode entities.FileMode, childHash entities.Hash) (entities.Hash, []byte) {
	t.Helper()
	buf, err := gitobjects.EncodeSortedTree([]entities.FileEntry{
		{
			Name: name,
			Mode: mode,
			Hash: childHash,
		},
	})
	require.NoError(t, err)
	return objects.HashBytes(buf), buf
}

func TestLocalGCModeMatrixAndSelfHealingStress(t *testing.T) {
	mounterBin := requireCasfsKmod(t)

	type modeRow struct {
		name           string
		localOnly      bool
		remoteReadOnly bool
		eagerPush      bool
		builder        string // "ninjago" (writes maps) or "siso" (writes no maps)
		mapsAllowed    bool
		refsAllowed    bool
	}

	rows := []modeRow{
		{
			name:      "Row1_LocalOnly",
			localOnly: true,
			builder:   "ninjago",
		},
		{
			name:           "Row2_RemoteReadOnly",
			localOnly:      false,
			remoteReadOnly: true,
			eagerPush:      false,
			builder:        "ninjago",
			mapsAllowed:    false,
			refsAllowed:    false,
		},
		{
			name:           "Row3_EagerPush",
			localOnly:      false,
			remoteReadOnly: false,
			eagerPush:      true,
			builder:        "ninjago",
			mapsAllowed:    true,
			refsAllowed:    true,
		},
		{
			name:           "Row4_LazyPush_Ninjago_MapsAllowed",
			localOnly:      false,
			remoteReadOnly: false,
			eagerPush:      false,
			builder:        "ninjago",
			mapsAllowed:    true,
			refsAllowed:    true,
		},
		{
			name:           "Row5_LazyPush_Ninjago_MapsDenied",
			localOnly:      false,
			remoteReadOnly: false,
			eagerPush:      false,
			builder:        "ninjago",
			mapsAllowed:    false,
			refsAllowed:    true,
		},
		{
			name:           "Row6_LazyPush_Siso_NoMaps",
			localOnly:      false,
			remoteReadOnly: false,
			eagerPush:      false,
			builder:        "siso",
			mapsAllowed:    false,
			refsAllowed:    true,
		},
	}

	t.Run("ModeMatrixRows_1_to_6", func(t *testing.T) {
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				baseDir, err := os.MkdirTemp("/tmp", "abfs-kmod-*")
				require.NoError(t, err)
				t.Cleanup(func() {
					_ = os.RemoveAll(baseDir)
				})

				cacheDir := filepath.Join(baseDir, "cache")
				logDir := filepath.Join(baseDir, "log")
				mntDir := filepath.Join(baseDir, "mnt")

				require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0700))
				require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "status"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "status", HealthBypassFileName), []byte("1"), 0600))
				require.NoError(t, os.Chmod(cacheDir, 0700))
				require.NoError(t, os.MkdirAll(logDir, 0700))
				require.NoError(t, os.MkdirAll(mntDir, 0700))
				require.NoError(t, os.Chmod(mntDir, 0700))

				enableIdx := true
				fsyncObjs := false
				localOnlyCfg := row.localOnly
				remoteROCfg := row.remoteReadOnly
				eagerPushCfg := row.eagerPush
				evictThreshold := uint64(512 * 1024 * 1024) // 512 MiB during workspace phase
				offlineThreshold := uint64(4096)            // 4 KiB so 5 KiB test files exceed OfflineThreshold
				emptyServers := []string{}
				emptyTunnels := []int{}

				flagsConfig := &instance.ConfigOptional{
					CacheDir:         &cacheDir,
					LogDir:           &logDir,
					LocalOnly:        &localOnlyCfg,
					RemoteReadOnly:   &remoteROCfg,
					EagerPush:        &eagerPushCfg,
					EnableIndex:      &enableIdx,
					FsyncObjects:     &fsyncObjs,
					EvictThreshold:   &evictThreshold,
					OfflineThreshold: &offlineThreshold,
					RemoteServers:    &emptyServers,
					TunnelPorts:      &emptyTunnels,
				}

				inst := instance.NewInstance("default", baseDir, baseDir, "abfs", flagsConfig, instance.DefaultFlavor)
				t.Cleanup(func() {
					_ = inst.Close()
				})

				c, err := New(inst, nil)
				require.NoError(t, err)
				c.setCheckCreds(func(context.Context) error { return nil })
				c.SetLocalGCTiming(20*time.Millisecond, 2*time.Second, 5*time.Second, -120*time.Millisecond, 10*time.Millisecond)

				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(func() {
					cancel()
					_ = c.Stop()
				})

				aclRemote := newACLRemoteServer(row.remoteReadOnly, row.mapsAllowed, row.refsAllowed)
				require.NoError(t, aclRemote.InMemoryServer.PutObject(ctx, entities.EmptyDirHash, remote.NewReaderFromBytes(entities.EmptyDirContent)))

				// Pre-seed a remote blob on aclRemote for Rows 2-6 (and pre-seed in local cache as Remote=true for Row 1)
				remoteSeedContent := []byte("remote-seeded-source-file-" + row.name)
				var remoteSeedBuf bytes.Buffer
				require.NoError(t, objects.WriteHeader(&remoteSeedBuf, "blob", int64(len(remoteSeedContent))))
				remoteSeedBuf.Write(remoteSeedContent)
				remoteSeedWithHdr := remoteSeedBuf.Bytes()
				remoteSeedHash := objects.HashBytes(remoteSeedWithHdr)
				require.NoError(t, aclRemote.InMemoryServer.PutObject(ctx, remoteSeedHash, remote.NewReaderFromBytes(remoteSeedWithHdr)))

				// Pre-register ACL-denied hashes on aclRemote so PutObject rejects them with PermissionDenied
				aclDeniedSrcContent := []byte("int acl_denied_src() { return -1; }\n//" + row.name)
				aclDeniedSrcHash := objects.HashBlobBytes(aclDeniedSrcContent)
				aclRemote.denyObject(aclDeniedSrcHash)

				aclDeniedOutContent := []byte("ELF-acl-denied-build-output-" + row.name)
				aclDeniedOutHash := objects.HashBlobBytes(aclDeniedOutContent)
				aclRemote.denyObject(aclDeniedOutHash)

				if !row.localOnly {
					c.setTestABFSClient(aclRemote)
					cfg := c.updateTestConfig(func(cfg *instance.Config) {
						cfg.RemoteReadOnly = row.remoteReadOnly
						cfg.EagerPush = row.eagerPush
						cfg.OfflineThreshold = offlineThreshold
					})
					c.setupDAGSync(ctx, cfg, true)
				}
				c.appliedRemoteConfig = c.getConfig()

				go func() {
					_ = c.Serve(ctx)
				}()

				socketPath := filepath.Join(cacheDir, "socket")
				require.Eventually(t, func() bool {
					conn, dialErr := net.Dial("unix", socketPath)
					if dialErr == nil {
						_ = conn.Close()
						return true
					}
					return false
				}, 5*time.Second, 20*time.Millisecond)

				// Mount live casfs kernel module filesystem
				casfs := mountCasfsKmod(t, mounterBin, mntDir, cacheDir, row.localOnly)

				casStore, err := store.NewCASStoreWithOpts(store.CASStoreOpts{
					CacheDir:     cacheDir,
					LocalOnly:    row.localOnly,
					FetchTimeout: 5 * time.Second,
					FsyncObjects: false,
				})
				require.NoError(t, err)
				t.Cleanup(func() {
					_ = casStore.Close()
				})

				cli := casStore.CachemanClient()

				// 1. Pre-existing / Fetched Remote object (remoteSeedHash):
				// - In Row 1 (local-only=true), seed remoteSeedHash into local cache and BadgerDB as Remote=true, Local=true
				//   (simulating a pre-existing fetched object before switching to local-only=true).
				// - In Rows 2-6, materialize a lazy file backed by remoteSeedHash on the live casfs mount and read it
				//   via VFS os.ReadFile to trigger kernel module fetch_blob + notify_use over socket.
				if row.localOnly {
					require.NoError(t, c.store.WriteBlob(ctx, remoteSeedHash, bytes.NewReader(remoteSeedContent)))
					_, _, _, _, err := c.index.Put(remoteSeedHash, &IndexEntry{
						EntryType:     EntryTypeBlob,
						Loose:         true,
						Local:         true,
						Remote:        true,
						Size:          uint64(len(remoteSeedContent)),
						LastAliveTime: time.Now().Add(-3 * time.Hour),
					})
					require.NoError(t, err)
				} else {
					lazyFilePath := filepath.Join(mntDir, "remote_seeded.c")
					require.NoError(t, casfs.Mknod(lazyFilePath, entities.FileModeRegular, 0))
					require.NoError(t, casfs.SetHashSize(lazyFilePath, remoteSeedHash, int64(len(remoteSeedContent))))

					gotRemoteBytes, readErr := os.ReadFile(lazyFilePath)
					require.NoError(t, readErr, "reading lazy file through casfs kmod should fetch from remote via CacheMan")
					require.Equal(t, remoteSeedContent, gotRemoteBytes)

					require.Eventually(t, func() bool {
						ent := c.index.Get(remoteSeedHash)
						return ent != nil && ent.Remote && ent.Local
					}, 5*time.Second, 20*time.Millisecond, "remote-fetched blob must be indexed as Remote=true, Local=true")
				}

				// 2. Active working tree files, > OfflineThreshold file, ACL-denied file, & overwritten VFS file on live casfs kmod mount
				srcDir := filepath.Join(mntDir, "src")
				require.NoError(t, os.MkdirAll(srcDir, 0755))

				keptFilePath := filepath.Join(srcDir, "kept.c")
				keptFileContent := []byte("int kept_main() { return 42; }\n//" + row.name)
				require.NoError(t, os.WriteFile(keptFilePath, keptFileContent, 0644))
				keptFileHash, err := bindcas.Hash(keptFilePath)
				require.NoError(t, err)

				// Write v1 of overwritten.c, hash it via bindcas.Hash so casfs kmod commits the v1 blob to cacheDir/blobs,
				// then overwrite with v2 and re-hash so v1 becomes an unreferenced Not-Remote blob!
				overwrittenPath := filepath.Join(srcDir, "overwritten.c")
				v1Content := []byte("int old_v1() { return 1; }\n//" + row.name)
				require.NoError(t, os.WriteFile(overwrittenPath, v1Content, 0644))
				overwrittenV1Hash, err := bindcas.Hash(overwrittenPath)
				require.NoError(t, err)

				v2Content := []byte("int new_v2() { return 2; }\n//" + row.name)
				require.NoError(t, os.WriteFile(overwrittenPath, v2Content, 0644))
				overwrittenV2Hash, err := bindcas.Hash(overwrittenPath)
				require.NoError(t, err)
				require.NotEqual(t, overwrittenV1Hash, overwrittenV2Hash)

				// Source file > OfflineThreshold (5,000 bytes > 4,096 bytes)
				offlineSrcPath := filepath.Join(srcDir, "large_offline.bin")
				offlineSrcContent := append(bytes.Repeat([]byte("S"), 5000), []byte(row.name)...)
				require.NoError(t, os.WriteFile(offlineSrcPath, offlineSrcContent, 0644))
				offlineSrcHash, err := bindcas.Hash(offlineSrcPath)
				require.NoError(t, err)

				// ACL-denied source file (rejected by aclRemote.PutObject with PermissionDenied)
				aclDeniedSrcPath := filepath.Join(srcDir, "acl_denied.c")
				require.NoError(t, os.WriteFile(aclDeniedSrcPath, aclDeniedSrcContent, 0644))
				gotDeniedSrcHash, err := bindcas.Hash(aclDeniedSrcPath)
				require.NoError(t, err)
				require.Equal(t, aclDeniedSrcHash, gotDeniedSrcHash)

				// Create a transient subdirectory on the casfs kmod mount, hash it via bindcas.Hash so casfs kmod
				// commits an EntryTypeTree + .tree metadata into cacheDir/objects, then remove the directory so
				// that EntryTypeTree becomes unreferenced!
				transientSubdir := filepath.Join(mntDir, "transient_tree_dir")
				require.NoError(t, os.MkdirAll(transientSubdir, 0755))
				transientLeafPath := filepath.Join(transientSubdir, "leaf.txt")
				require.NoError(t, os.WriteFile(transientLeafPath, []byte("transient-tree-leaf-"+row.name), 0644))
				transientLeafHash, err := bindcas.Hash(transientLeafPath)
				require.NoError(t, err)
				unreferencedKmodTreeHash, err := bindcas.Hash(transientSubdir)
				require.NoError(t, err)
				require.NoError(t, os.RemoveAll(transientSubdir))

				// 3. Excluded out/ build output directory on the live casfs kmod mount:
				// - mapped_target.o (mapped by ninjago in Rows 1-5; unmapped in Row 6 siso)
				// - unmapped.ninja_deps (active unmapped build intermediate in out/)
				// - deleted.tmp (transient build intermediate unlinked before GC)
				// - large_offline.so (> OfflineThreshold build output in out/)
				// - acl_denied.o (ACL-denied build output in out/)
				outDir := filepath.Join(mntDir, "out")
				require.NoError(t, os.MkdirAll(outDir, 0755))
				require.NoError(t, bindcas.SetExcluded(outDir, true))

				mappedOutPath := filepath.Join(outDir, "mapped_target.o")
				mappedOutContent := []byte("ELF-mapped-build-output-" + row.name)
				require.NoError(t, os.WriteFile(mappedOutPath, mappedOutContent, 0644))
				mappedOutHash, err := bindcas.Hash(mappedOutPath)
				require.NoError(t, err)

				unmappedOutPath := filepath.Join(outDir, "unmapped.ninja_deps")
				unmappedOutContent := []byte("NINJA-DEPS-unmapped-intermediate-" + row.name)
				require.NoError(t, os.WriteFile(unmappedOutPath, unmappedOutContent, 0644))
				unmappedOutHash, err := bindcas.Hash(unmappedOutPath)
				require.NoError(t, err)

				deletedOutPath := filepath.Join(outDir, "deleted.tmp")
				deletedOutContent := []byte("ELF-transient-build-intermediate-" + row.name)
				require.NoError(t, os.WriteFile(deletedOutPath, deletedOutContent, 0644))
				deletedOutHash, err := bindcas.Hash(deletedOutPath)
				require.NoError(t, err)
				require.NoError(t, os.Remove(deletedOutPath))

				offlineOutPath := filepath.Join(outDir, "large_offline.so")
				offlineOutContent := append(bytes.Repeat([]byte("O"), 5000), []byte(row.name)...)
				require.NoError(t, os.WriteFile(offlineOutPath, offlineOutContent, 0644))
				offlineOutHash, err := bindcas.Hash(offlineOutPath)
				require.NoError(t, err)

				aclDeniedOutPath := filepath.Join(outDir, "acl_denied.o")
				require.NoError(t, os.WriteFile(aclDeniedOutPath, aclDeniedOutContent, 0644))
				gotDeniedOutHash, err := bindcas.Hash(aclDeniedOutPath)
				require.NoError(t, err)
				require.Equal(t, aclDeniedOutHash, gotDeniedOutHash)

				// 4. .abfs.mount-details and .abfs.ws (WSSnapshot + IndexSnapObject) on the live casfs kmod mount
				require.NoError(t, casStore.PutObject(ctx, binding.EmptyIndexSnapObject.Hash, binding.EmptyIndexSnapContent))

				mntDetailsManifestBlobHash := writeTestBlob(t, ctx, casStore, []byte("mount-details-manifest-blob-"+row.name))
				mountDetails := &binding.MountDetails{
					Version:      binding.CurrentMountDetailsVersion,
					PID:          12345,
					ManifestHash: mntDetailsManifestBlobHash,
				}
				mountDetailsBytes, err := mountDetails.EncodeBytes()
				require.NoError(t, err)
				require.NoError(t, casStore.PutObject(ctx, mountDetails.Hash, mountDetailsBytes))
				mountDetailsJSON, err := json.Marshal(mountDetails)
				require.NoError(t, err)
				mntDetailsFilePath := filepath.Join(mntDir, ".abfs.mount-details")
				require.NoError(t, os.WriteFile(mntDetailsFilePath, mountDetailsJSON, 0644))

				wsIndexBlobHash := writeTestBlob(t, ctx, casStore, []byte("ws-snapshot-index-blob-"+row.name))
				wsIndexSnapObj := &binding.IndexSnapObject{
					Version: binding.CurrentIndexSnapObjectVersion,
					Entries: []binding.IndexSnapEntry{
						{
							Name: "ws_staged.txt",
							Hash: wsIndexBlobHash,
							Size: 23,
							Mode: uint32(entities.FileModeRegular),
						},
					},
				}
				wsIndexSnapBytes, err := wsIndexSnapObj.EncodeBytes()
				require.NoError(t, err)
				require.NoError(t, casStore.PutObject(ctx, wsIndexSnapObj.Hash, wsIndexSnapBytes))

				wsRootBlobHash := writeTestBlob(t, ctx, casStore, []byte("ws-snapshot-root-blob-"+row.name))
				wsRootTreeHash, wsRootTreeBytes := encodeGitTreeObject(t, "ws_root.txt", entities.FileModeRegular, wsRootBlobHash)
				require.NoError(t, casStore.PutObject(ctx, wsRootTreeHash, wsRootTreeBytes))

				wsSnapObj := &binding.WSSnapshot{
					Version: binding.CurrentWSSnapshotVersion,
					Mounts:  []binding.WSMount{{MountDetails: mountDetails.Hash}},
					Snapshot: binding.Snapshot{
						Root: wsRootTreeHash,
						GitRepos: []binding.GitRepoSnapshot{
							{
								WorkDir:     "proj",
								GitDir:      "{workdir}/.git",
								ObjectsDir:  "{workdir}/.git/objects",
								WorkDirHash: wsRootTreeHash,
								PacksHash:   entities.EmptyDirHash,
								GitDirHash:  wsRootTreeHash,
								IndexHash:   wsIndexSnapObj.Hash,
							},
							{
								WorkDir:     "proj2",
								GitDir:      "{workdir}/.git",
								ObjectsDir:  "{workdir}/.git/objects",
								WorkDirHash: wsRootTreeHash,
								PacksHash:   entities.EmptyDirHash,
								GitDirHash:  wsRootTreeHash,
								IndexHash:   binding.EmptyIndexSnapObject.Hash,
							},
						},
					},
				}
				wsSnapBytes, err := wsSnapObj.EncodeBytes()
				require.NoError(t, err)
				require.NoError(t, casStore.PutObject(ctx, wsSnapObj.Hash, wsSnapBytes))

				wsStatusJSON, err := json.Marshal(binding.WorkspaceStatus{
					Name:         "stress-ws-" + row.name,
					Path:         mntDir,
					LastSnapshot: wsSnapObj.Hash,
				})
				require.NoError(t, err)
				wsFilePath := filepath.Join(mntDir, ".abfs.ws")
				require.NoError(t, os.WriteFile(wsFilePath, wsStatusJSON, 0644))

				// 6. Builder-specific map behavior:
				// - When builder == "ninjago" (Rows 1-5), write EnvVars, EvalRequest, and EvalResponse (whose WritePatch
				//   links to mapped_target.o in out/) and record the mapping in c.maps (and push via NewMap in Rows 3-5).
				// - When builder == "siso" (Row 6), write no maps at all.
				var envVarsObj *binding.EnvVars
				var evalReqObj *binding.EvalRequest
				var evalRespObj *binding.EvalResponse
				if row.builder == "ninjago" {
					envVarsObj = &binding.EnvVars{
						Vars: map[string]string{"TARGET_PRODUCT": "aosp_arm64", "ROW": row.name},
					}
					envVarsBytes, err := envVarsObj.EncodeBytes()
					require.NoError(t, err)
					require.NoError(t, casStore.PutObject(ctx, envVarsObj.Hash, envVarsBytes))

					evalReqObj = &binding.EvalRequest{
						Version: binding.CurrentEvalRequestVersion,
						Targets: []string{"out/mapped_target.o"},
						Command: "clang -c src/kept.c -o out/mapped_target.o",
						EnvVars: envVarsObj.Hash,
					}
					evalReqBytes, err := evalReqObj.EncodeBytes()
					require.NoError(t, err)
					require.NoError(t, casStore.PutObject(ctx, evalReqObj.Hash, evalReqBytes))

					evalRespObj = &binding.EvalResponse{
						Version:     binding.CurrentEvalResponseVersion,
						EvalRequest: evalReqObj.Hash,
						ExitCode:    0,
						WritePatch: entities.Patch{
							{
								Path:  "out/mapped_target.o",
								Mode:  entities.FileModeRegular,
								Size:  int64(len(mappedOutContent)),
								Hash:  mappedOutHash,
								State: entities.PatchEntryStateOut,
							},
						},
					}
					evalRespBytes, err := evalRespObj.EncodeBytes()
					require.NoError(t, err)
					require.NoError(t, casStore.PutObject(ctx, evalRespObj.Hash, evalRespBytes))
					require.NoError(t, c.maps.Put(evalReqObj.Hash, evalRespObj.Hash))
				}

				if row.localOnly {
					// In Row 1 (--local), casfs-mounter and CASStore do not send NewObject notifications over socket;
					// maintenanceWork reconciles on-disk objects into BadgerDB as Local=true, Remote=false.
					require.NoError(t, c.maintenanceWork())
				} else {
					// Wait for async socket NewObject notifications from casfs kmod and CASStore to be indexed
					require.Eventually(t, func() bool {
						if c.index.Get(keptFileHash) == nil ||
							c.index.Get(overwrittenV1Hash) == nil ||
							c.index.Get(overwrittenV2Hash) == nil ||
							c.index.Get(offlineSrcHash) == nil ||
							c.index.Get(aclDeniedSrcHash) == nil ||
							c.index.Get(unreferencedKmodTreeHash) == nil ||
							c.index.Get(mappedOutHash) == nil ||
							c.index.Get(unmappedOutHash) == nil ||
							c.index.Get(deletedOutHash) == nil ||
							c.index.Get(offlineOutHash) == nil ||
							c.index.Get(aclDeniedOutHash) == nil ||
							c.index.Get(wsSnapObj.Hash) == nil {
							return false
						}
						if row.builder == "ninjago" && c.index.Get(evalRespObj.Hash) == nil {
							return false
						}
						return true
					}, 5*time.Second, 20*time.Millisecond, "all kmod and store objects must be indexed via cacheman socket")

					// Exercise workspace sync (putRefs of WSSnapshot) and builder NewMap for Rows 3-6
					if !row.remoteReadOnly {
						if row.builder == "ninjago" {
							c.NewMap(evalReqObj.Hash, evalRespObj.Hash, false)
						}
						refErr := c.putRefs(context.Background(), "test-server", "test-proj", []entities.RefHash{
							{Ref: "refs/workspaces/stress-ws", Hash: wsSnapObj.Hash},
						}, true)
						require.NoError(t, refErr, "workspace sync putRefs(WSSnapshot) must succeed in Rows 3-6")
					}

					// Verify mode-specific Remote vs Not-Remote state before Mark-and-Sweep GC
					wsSyncedSubgraph := []entities.Hash{
						wsSnapObj.Hash,
						mountDetails.Hash,
						mntDetailsManifestBlobHash,
						wsRootTreeHash,
						wsRootBlobHash,
						wsIndexSnapObj.Hash,
						wsIndexBlobHash,
						binding.EmptyIndexSnapObject.Hash,
					}
					if row.eagerPush {
						// Row 3 (EagerPush=on): All allowed objects <= OfflineThreshold are pushed and promoted to Remote=true,
						// while > OfflineThreshold and ACL-denied objects remain Not-Remote (Remote=false, Local=true),
						// and ACL-denied objects fail after 1 attempt without infinite retries!
						eagerPromoted := append([]entities.Hash{
							keptFileHash,
							overwrittenV1Hash,
							overwrittenV2Hash,
							transientLeafHash,
							unreferencedKmodTreeHash,
							mappedOutHash,
							unmappedOutHash,
							deletedOutHash,
							envVarsObj.Hash,
							evalReqObj.Hash,
							evalRespObj.Hash,
						}, wsSyncedSubgraph...)
						require.Eventually(t, func() bool {
							for _, h := range eagerPromoted {
								ent := c.index.Get(h)
								if ent == nil || !ent.Remote || !ent.Local {
									return false
								}
							}
							return aclRemote.deniedAttemptCount(aclDeniedSrcHash) == 1 &&
								aclRemote.deniedAttemptCount(aclDeniedOutHash) == 1
						}, 5*time.Second, 20*time.Millisecond, "Row 3 EagerPush must promote allowed <= OfflineThreshold objects to Remote=true and fail ACL-denied objects once")

						for _, notRemHash := range []entities.Hash{offlineSrcHash, offlineOutHash, aclDeniedSrcHash, aclDeniedOutHash} {
							ent := c.index.Get(notRemHash)
							require.NotNil(t, ent)
							require.False(t, ent.Remote, "Row 3 object > OfflineThreshold or ACL-denied (%s) must remain Not-Remote", notRemHash)
							require.True(t, ent.Local)
						}
					} else if !row.remoteReadOnly {
						// Rows 4, 5, 6 (EagerPush=off):
						// - Workspace-synced WSSnapshot subgraph is promoted to Remote=true via putRefs.
						for _, h := range wsSyncedSubgraph {
							ent := c.index.Get(h)
							require.NotNil(t, ent)
							require.True(t, ent.Remote, "WSSnapshot-linked hash %s must be promoted to Remote=true via putRefs in %s", h, row.name)
						}
						if row.builder == "ninjago" && row.mapsAllowed {
							// Row 4 (ninjago, MapsAllowed=true): NewMap resolves missing links and promotes EvalResponse,
							// EvalRequest, EnvVars, and mapped_target.o in out/ to Remote=true!
							require.Eventually(t, func() bool {
								for _, h := range []entities.Hash{evalRespObj.Hash, evalReqObj.Hash, envVarsObj.Hash, mappedOutHash} {
									ent := c.index.Get(h)
									if ent == nil || !ent.Remote || !ent.Local {
										return false
									}
								}
								return true
							}, 5*time.Second, 20*time.Millisecond, "Row 4 NewMap must push and promote EvalResponse, EvalRequest, EnvVars, and mapped_target.o to Remote=true")
						} else if row.builder == "ninjago" && !row.mapsAllowed {
							// Row 5 (ninjago, MapsAllowed=false): AddMapResult is rejected with PermissionDenied on attempt 1
							// before link validation; mapped_target.o, EvalRequest, and EvalResponse stay Not-Remote!
							require.Eventually(t, func() bool {
								return aclRemote.addMapResultCount.Load() == 1
							}, 5*time.Second, 20*time.Millisecond, "Row 5 denied AddMapResult must be attempted exactly once (no retry storm)")
							for _, h := range []entities.Hash{evalRespObj.Hash, evalReqObj.Hash, envVarsObj.Hash, mappedOutHash} {
								ent := c.index.Get(h)
								require.NotNil(t, ent)
								require.False(t, ent.Remote, "Row 5 denied map must leave %s as Not-Remote", h)
							}
						} else if row.builder == "siso" {
							// Row 6 (siso): siso never calls NewMap; 100% of out/ stays Not-Remote!
							require.Equal(t, int64(0), aclRemote.addMapResultCount.Load(), "Row 6 siso must not call AddMapResult")
							entMappedOut := c.index.Get(mappedOutHash)
							require.NotNil(t, entMappedOut)
							require.False(t, entMappedOut.Remote, "Row 6 siso out/ target must stay Not-Remote")
						}
					}
				}

				// =========================================================================================
				// PHASE 1: Active Workspace & Build -> Prove Invariant A (No Premature Deletion)
				//          and Immediate Sweep of Overwritten/Deleted Intermediates
				// =========================================================================================
				phase1ActiveHashes := []entities.Hash{
					remoteSeedHash,
					keptFileHash,
					overwrittenV2Hash,
					offlineSrcHash,
					aclDeniedSrcHash,
					mappedOutHash,
					unmappedOutHash,
					offlineOutHash,
					aclDeniedOutHash,
					mntDetailsManifestBlobHash,
					mountDetails.Hash,
					wsSnapObj.Hash,
					wsIndexSnapObj.Hash,
					wsIndexBlobHash,
					wsRootTreeHash,
					wsRootBlobHash,
					binding.EmptyIndexSnapObject.Hash,
				}
				var phase1UnreferencedNotRemote []entities.Hash
				if !row.eagerPush {
					phase1UnreferencedNotRemote = []entities.Hash{
						overwrittenV1Hash,
						transientLeafHash,
						unreferencedKmodTreeHash,
						deletedOutHash,
					}
					if row.builder == "ninjago" && !row.mapsAllowed {
						// Unreferenced local EvalRequest/EvalResponse/EnvVars that were not promoted to Remote
						phase1UnreferencedNotRemote = append(phase1UnreferencedNotRemote, evalReqObj.Hash, evalRespObj.Hash, envVarsObj.Hash)
					}
				}

				for _, h := range append(append([]entities.Hash{}, phase1ActiveHashes...), phase1UnreferencedNotRemote...) {
					ent := c.index.Get(h)
					require.NotNil(t, ent, "expected hash %s to be in index before Phase 1 GC in %s", h, row.name)
				}

				if row.localOnly && row.builder == "ninjago" {
					require.Equal(t, []entities.Hash{evalRespObj.Hash}, c.MapResults(evalReqObj.Hash), "MapResults in LocalOnly mode must return EvalResponse while present on local disk")
				}

				// Wait in real wall-clock time past localGCThreshold (120ms) and keepAliveCooldown (10ms)
				// without faking LastAliveTime, then run KeepAliveScan and release the lease so
				// localGCCoordinator triggers the in-band sweep automatically upon ReleaseScanLease.
				time.Sleep(150 * time.Millisecond)

				leaseID1, err := cli.AcquireScanLeaseForMount(ctx, mntDir)
				require.NoError(t, err)
				touchedCount1, err := daemon.KeepAliveScan(ctx, mntDir, cli, casStore, leaseID1)
				require.NoError(t, err)
				require.Greater(t, touchedCount1, int64(0))
				require.NoError(t, cli.ReleaseScanLeaseWithError(leaseID1, nil))

				if row.localOnly && row.builder == "ninjago" {
					require.Empty(t, c.MapResults(evalReqObj.Hash), "MapResults in LocalOnly mode must filter out swept EvalResponse so callers treat it as a cache miss")
				}

				// Assert Invariant A (Phase 1): Every active file, Git object, out/ artifact, > OfflineThreshold blob,
				// and ACL-denied blob survives in BadgerDB and on disk, and is readable through the live casfs kmod VFS!
				for _, h := range phase1ActiveHashes {
					ent := c.index.Get(h)
					require.NotNil(t, ent, "Invariant A violated in Phase 1: active hash %s was prematurely swept in %s", h, row.name)
				}

				for filePath, expectedBytes := range map[string][]byte{
					keptFilePath:     keptFileContent,
					overwrittenPath:  v2Content,
					offlineSrcPath:   offlineSrcContent,
					aclDeniedSrcPath: aclDeniedSrcContent,
					mappedOutPath:    mappedOutContent,
					unmappedOutPath:  unmappedOutContent,
					offlineOutPath:   offlineOutContent,
					aclDeniedOutPath: aclDeniedOutContent,
				} {
					gotBytes, readErr := os.ReadFile(filePath)
					require.NoError(t, readErr, "Invariant A violated: failed reading active file %s in %s", filePath, row.name)
					require.Equal(t, expectedBytes, gotBytes)
				}

				// Assert Invariant B (Phase 1): Already-overwritten/deleted Not-Remote intermediates are swept in Phase 1!
				for _, h := range phase1UnreferencedNotRemote {
					require.Nil(t, c.index.Get(h), "Invariant B violated in Phase 1: unreferenced hash %s survived GC in %s", h, row.name)
					hasB, _ := c.store.HasBlob(ctx, h)
					hasO, _ := c.store.HasObject(ctx, h)
					require.False(t, hasB || hasO, "Invariant B violated in Phase 1: unreferenced hash %s still on disk in %s", h, row.name)
				}

				// =========================================================================================
				// PHASE 2: Post-Clean / Unreferenced Cleanup (`m clean` + removing unpushed local state)
				//          -> Prove Invariant B Across 100% of Not-Remote Objects + LRU Eviction of Remote Objects
				// =========================================================================================
				require.NoError(t, os.RemoveAll(outDir))
				require.NoError(t, os.RemoveAll(srcDir))
				require.NoError(t, os.Remove(mntDetailsFilePath))
				require.NoError(t, os.Remove(wsFilePath))

				// Collect all remaining Not-Remote hashes that were kept alive during Phase 1 and must now be swept in Phase 2
				var phase2ExpectedSwept []entities.Hash
				for _, h := range phase1ActiveHashes {
					ent := c.index.Get(h)
					require.NotNil(t, ent)
					if !ent.Remote && h != entities.EmptyFileHash && h != entities.EmptyDirHash {
						phase2ExpectedSwept = append(phase2ExpectedSwept, h)
					}
				}
				require.NotEmpty(t, phase2ExpectedSwept, "every mode row must have Not-Remote objects (e.g. > OfflineThreshold / ACL-denied / unpushed) to sweep in Phase 2")

				// Wait in real wall-clock time past localGCThreshold (120ms) and gcInterval (20ms),
				// then run KeepAliveScan and release the lease to trigger the Phase 2 in-band sweep.
				time.Sleep(150 * time.Millisecond)

				leaseID2, err := cli.AcquireScanLeaseForMount(ctx, mntDir)
				require.NoError(t, err)
				_, err = daemon.KeepAliveScan(ctx, mntDir, cli, casStore, leaseID2)
				require.NoError(t, err)
				require.NoError(t, cli.ReleaseScanLeaseWithError(leaseID2, nil))
				require.NoError(t, cli.UnregisterScanMount(mntDir))

				// Assert Invariant B (Phase 2): 100% of now-unreferenced Not-Remote objects are swept from BadgerDB and disk!
				for _, h := range phase2ExpectedSwept {
					require.Nil(t, c.index.Get(h), "Invariant B violated in Phase 2: cleaned Not-Remote hash %s survived GC in %s", h, row.name)
					hasB, _ := c.store.HasBlob(ctx, h)
					hasO, _ := c.store.HasObject(ctx, h)
					require.False(t, hasB || hasO, "Invariant B violated in Phase 2: cleaned Not-Remote hash %s still on disk in %s", h, row.name)
				}

				// Verify zero non-empty Local && !Remote entries remain in BadgerDB across all 6 rows
				remainingEntries, _, err := c.index.EntriesWithTotalSize()
				require.NoError(t, err)
				for _, e := range remainingEntries {
					if e.Key == entities.EmptyFileHash || e.Key == entities.EmptyDirHash {
						continue
					}
					require.False(t, e.Local && !e.Remote, "Invariant B violated: leaked Local && !Remote entry %s in %s", e.Key, row.name)
				}

				// Assert Invariant B (LRU Eviction): All 6 rows (including Row 1's pre-existing fetched Remote object)
				// must track Remote objects in LRUSize and evict them down to 0 when exceeding EvictThreshold!
				require.Greater(t, c.index.LRUSize(), int64(0), "Row %s must have Remote objects tracked in LRUSize", row.name)
				hEvictTrigger := hashOf("lru-evict-trigger-" + row.name)
				require.NoError(t, c.store.WriteBlob(ctx, hEvictTrigger, bytes.NewReader([]byte("trigger"))))
				_, _, _, _, err = c.index.Put(hEvictTrigger, &IndexEntry{
					EntryType: EntryTypeBlob,
					Local:     true,
					Remote:    true,
					Size:      evictThreshold,
				})
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					return c.index.EvictCount() > 0 && c.index.LRUSize() == 0
				}, 5*time.Second, 20*time.Millisecond, "Invariant B: LRU eviction must evict Remote objects when exceeding threshold in %s", row.name)
			})
		}
	})

	t.Run("SelfHealingSweptLocalMapOutputs", func(t *testing.T) {
		baseDir, err := os.MkdirTemp("/tmp", "abfs-kmod-heal-*")
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = os.RemoveAll(baseDir)
		})

		cacheDir := filepath.Join(baseDir, "cache")
		logDir := filepath.Join(baseDir, "log")
		mntDir := filepath.Join(baseDir, "mnt")

		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0700))
		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "status"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "status", HealthBypassFileName), []byte("1"), 0600))
		require.NoError(t, os.Chmod(cacheDir, 0700))
		require.NoError(t, os.MkdirAll(logDir, 0700))
		require.NoError(t, os.MkdirAll(mntDir, 0700))
		require.NoError(t, os.Chmod(mntDir, 0700))

		enableIdx := true
		fsyncObjs := false
		localOnly := false
		emptyServers := []string{}
		emptyTunnels := []int{}
		flagsConfig := &instance.ConfigOptional{
			CacheDir:      &cacheDir,
			LogDir:        &logDir,
			LocalOnly:     &localOnly,
			EnableIndex:   &enableIdx,
			FsyncObjects:  &fsyncObjs,
			RemoteServers: &emptyServers,
			TunnelPorts:   &emptyTunnels,
		}

		inst := instance.NewInstance("default", baseDir, baseDir, "abfs", flagsConfig, instance.DefaultFlavor)
		t.Cleanup(func() {
			_ = inst.Close()
		})

		c, err := New(inst, nil)
		require.NoError(t, err)
		c.setCheckCreds(func(context.Context) error { return nil })

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			cancel()
			_ = c.Stop()
		})

		aclRemote := newACLRemoteServer(false, false, false)
		c.setTestABFSClient(aclRemote)
		c.setupDAGSync(ctx, c.getConfig(), true)
		c.appliedRemoteConfig = c.getConfig()

		go func() {
			_ = c.Serve(ctx)
		}()

		socketPath := filepath.Join(cacheDir, "socket")
		require.Eventually(t, func() bool {
			conn, dialErr := net.Dial("unix", socketPath)
			if dialErr == nil {
				_ = conn.Close()
				return true
			}
			return false
		}, 5*time.Second, 20*time.Millisecond)

		_ = mountCasfsKmod(t, mounterBin, mntDir, cacheDir, false)

		casStore, err := store.NewCASStoreWithOpts(store.CASStoreOpts{
			CacheDir:     cacheDir,
			LocalOnly:    false,
			FetchTimeout: 5 * time.Second,
			FsyncObjects: false,
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = casStore.Close()
		})

		// 1. Create a directory hierarchy on the live casfs kmod mount and commit its tree via bindcas.Hash
		treeDir := filepath.Join(mntDir, "deeptree_pkg")
		require.NoError(t, os.MkdirAll(filepath.Join(treeDir, "sub"), 0755))
		filePath := filepath.Join(treeDir, "sub", "hello.c")
		fileContent := []byte("int self_heal() { return 0; }\n")
		require.NoError(t, os.WriteFile(filePath, fileContent, 0644))
		fileHash, err := bindcas.Hash(filePath)
		require.NoError(t, err)
		subTreeHash, err := bindcas.Hash(filepath.Join(treeDir, "sub"))
		require.NoError(t, err)
		rootTreeHash, err := bindcas.Hash(treeDir)
		require.NoError(t, err)

		// Compute DeepTreeObject via binding.DeepTreeForTree (maps.Map)
		dtObj1, err := binding.DeepTreeForTree(ctx, rootTreeHash, casStore)
		require.NoError(t, err)
		require.NotNil(t, dtObj1)
		dtHash := dtObj1.Hash

		hasDT, err := c.store.HasObject(ctx, dtHash)
		require.NoError(t, err)
		require.True(t, hasDT, "DeepTreeObject must exist in local store after DeepTreeForTree")

		// Verify mapping exists in c.maps
		dtReq := &objects.DeepTreeRequest{
			Version: objects.CurrentDeepTreeRequestVersion,
			Tree:    rootTreeHash,
		}
		require.NoError(t, dtReq.Encode())
		mappedHashes, err := c.maps.Get(dtReq.Hash)
		require.NoError(t, err)
		require.Contains(t, mappedHashes, dtHash)

		// 2. Simulate Mark-and-Sweep GC sweeping the unreferenced DeepTreeObject from local disk while its
		// mapping remains in c.maps!
		require.NoError(t, c.store.RemoveObject(ctx, dtHash))
		require.NoError(t, c.index.Delete(dtHash))
		hasDT, err = c.store.HasObject(ctx, dtHash)
		require.NoError(t, err)
		require.False(t, hasDT)

		// Calling binding.DeepTreeForTree must self-heal (MapExisting skips missing object -> MapExecute recomputes it)
		dtObj2, err := binding.DeepTreeForTree(ctx, rootTreeHash, casStore)
		require.NoError(t, err, "DeepTreeForTree must self-heal when mapped DeepTreeObject was swept from disk")
		require.Equal(t, dtHash, dtObj2.Hash)
		hasDT, err = c.store.HasObject(ctx, dtHash)
		require.NoError(t, err)
		require.True(t, hasDT, "DeepTreeForTree must restore swept DeepTreeObject to local store")

		// 3. Also verify CacheMan.resolveDeeptree self-healing when the mapped DeepTreeObject is swept from disk
		// Seed fileHash, subTreeHash, rootTreeHash and bundled DeepTreeObject on aclRemote so resolveDeeptree can re-fetch/compile it
		var fileBlobBuf bytes.Buffer
		require.NoError(t, objects.WriteHeader(&fileBlobBuf, "blob", int64(len(fileContent))))
		fileBlobBuf.Write(fileContent)
		require.NoError(t, aclRemote.InMemoryServer.PutObject(ctx, fileHash, remote.NewReaderFromBytes(fileBlobBuf.Bytes())))

		subTreeBytes, err := c.store.GetObject(ctx, subTreeHash)
		require.NoError(t, err)
		require.NoError(t, aclRemote.InMemoryServer.PutObject(ctx, subTreeHash, remote.NewReaderFromBytes(subTreeBytes)))

		rootTreeBytes, err := c.store.GetObject(ctx, rootTreeHash)
		require.NoError(t, err)
		require.NoError(t, aclRemote.InMemoryServer.PutObject(ctx, rootTreeHash, remote.NewReaderFromBytes(rootTreeBytes)))

		require.NoError(t, dtObj2.Encode())
		aclRemote.mu.Lock()
		aclRemote.bundledObjects[rootTreeHash] = []remote.BundledObject{
			{Hash: dtHash, Data: dtObj2.Encoded},
		}
		aclRemote.bundledMaps[rootTreeHash] = []remote.BundledMapResult{
			{From: dtReq.Hash, To: dtHash},
		}
		aclRemote.mu.Unlock()

		// Sweep dtHash from local disk again while c.maps still maps dtReq.Hash -> dtHash
		require.NoError(t, c.store.RemoveObject(ctx, dtHash))
		require.NoError(t, c.index.Delete(dtHash))

		resolvedHash, err := c.resolveDeeptree(rootTreeHash)
		require.NoError(t, err, "resolveDeeptree must self-heal when mapped DeepTreeObject is missing on disk")
		require.Equal(t, dtHash, resolvedHash)
		hasDT, err = c.store.HasObject(ctx, dtHash)
		require.NoError(t, err)
		require.True(t, hasDT, "resolveDeeptree must restore DeepTreeObject on disk")
	})
}

func TestLocalGCMultiMountCrossingStress(t *testing.T) {
	mounterBin := requireCasfsKmod(t)

	baseDir, err := os.MkdirTemp("/tmp", "abfs-kmod-multimnt-*")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.RemoveAll(baseDir)
	})

	cacheDir := filepath.Join(baseDir, "cache")
	logDir := filepath.Join(baseDir, "log")
	mnt1Dir := filepath.Join(baseDir, "mnt1")
	mnt2Dir := filepath.Join(baseDir, "mnt2")
	mnt3Dir := filepath.Join(baseDir, "mnt3")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "status"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "status", HealthBypassFileName), []byte("1"), 0600))
	require.NoError(t, os.Chmod(cacheDir, 0700))
	require.NoError(t, os.MkdirAll(logDir, 0700))
	for _, d := range []string{mnt1Dir, mnt2Dir, mnt3Dir} {
		require.NoError(t, os.MkdirAll(d, 0700))
		require.NoError(t, os.Chmod(d, 0700))
	}

	enableIdx := true
	fsyncObjs := false
	localOnlyCfg := false
	remoteROCfg := false
	eagerPushCfg := false
	evictThreshold := uint64(512 * 1024 * 1024)
	offlineThreshold := uint64(4096)
	emptyServers := []string{}
	emptyTunnels := []int{}

	flagsConfig := &instance.ConfigOptional{
		CacheDir:         &cacheDir,
		LogDir:           &logDir,
		LocalOnly:        &localOnlyCfg,
		RemoteReadOnly:   &remoteROCfg,
		EagerPush:        &eagerPushCfg,
		EnableIndex:      &enableIdx,
		FsyncObjects:     &fsyncObjs,
		EvictThreshold:   &evictThreshold,
		OfflineThreshold: &offlineThreshold,
		RemoteServers:    &emptyServers,
		TunnelPorts:      &emptyTunnels,
	}

	inst := instance.NewInstance("default", baseDir, baseDir, "abfs", flagsConfig, instance.DefaultFlavor)
	t.Cleanup(func() {
		_ = inst.Close()
	})

	c, err := New(inst, nil)
	require.NoError(t, err)
	c.setCheckCreds(func(context.Context) error { return nil })

	// Configure real millisecond timings:
	// - gcInterval = 25ms
	// - leaseTTL = 250ms
	// - mountActiveTTL = 350ms
	// - localGCThreshold = -90ms
	// - keepAliveCooldown = 20ms
	c.SetLocalGCTiming(25*time.Millisecond, 250*time.Millisecond, 350*time.Millisecond, -90*time.Millisecond, 20*time.Millisecond)
	daemon.SetKeepAliveIntervals(30*time.Millisecond, 15*time.Millisecond)
	t.Cleanup(func() {
		daemon.SetKeepAliveIntervals(0, 0)
	})

	ctx, cancel := context.WithCancel(context.Background())
	stopped := false
	t.Cleanup(func() {
		cancel()
		if !stopped {
			_ = c.Stop()
		}
	})

	aclRemote := newACLRemoteServer(false, true, true)
	require.NoError(t, aclRemote.InMemoryServer.PutObject(ctx, entities.EmptyDirHash, remote.NewReaderFromBytes(entities.EmptyDirContent)))

	c.setTestABFSClient(aclRemote)
	cfg := c.updateTestConfig(func(cfg *instance.Config) {
		cfg.RemoteReadOnly = false
		cfg.EagerPush = false
		cfg.OfflineThreshold = offlineThreshold
	})
	c.setupDAGSync(ctx, cfg, true)
	c.appliedRemoteConfig = cfg

	go func() {
		_ = c.Serve(ctx)
	}()

	socketPath := filepath.Join(cacheDir, "socket")
	require.Eventually(t, func() bool {
		conn, dialErr := net.Dial("unix", socketPath)
		if dialErr == nil {
			_ = conn.Close()
			return true
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)

	// Mount 3 simultaneous live casfs kernel module mounts sharing cacheDir!
	_ = mountCasfsKmod(t, mounterBin, mnt1Dir, cacheDir, false)
	_ = mountCasfsKmod(t, mounterBin, mnt2Dir, cacheDir, false)
	_ = mountCasfsKmod(t, mounterBin, mnt3Dir, cacheDir, false)

	casStore, err := store.NewCASStoreWithOpts(store.CASStoreOpts{
		CacheDir:     cacheDir,
		LocalOnly:    false,
		FetchTimeout: 5 * time.Second,
		FsyncObjects: false,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = casStore.Close()
	})

	cli := casStore.CachemanClient()
	require.NoError(t, casStore.PutObject(ctx, binding.EmptyIndexSnapObject.Hash, binding.EmptyIndexSnapContent))

	// Populate Mount 2 (static active mount with working tree, excluded out/, .abfs.mount-details, and .abfs.ws)
	require.NoError(t, os.MkdirAll(filepath.Join(mnt2Dir, "src"), 0755))
	mnt2SrcPath := filepath.Join(mnt2Dir, "src", "mnt2_static.c")
	mnt2SrcBytes := []byte("int mnt2_static() { return 202; }\n")
	require.NoError(t, os.WriteFile(mnt2SrcPath, mnt2SrcBytes, 0644))
	mnt2SrcHash, err := bindcas.Hash(mnt2SrcPath)
	require.NoError(t, err)

	mnt2OutDir := filepath.Join(mnt2Dir, "out")
	require.NoError(t, os.MkdirAll(mnt2OutDir, 0755))
	require.NoError(t, bindcas.SetExcluded(mnt2OutDir, true))
	mnt2OutPath := filepath.Join(mnt2OutDir, "mnt2_target.o")
	mnt2OutBytes := []byte("ELF-mnt2-static-build-output")
	require.NoError(t, os.WriteFile(mnt2OutPath, mnt2OutBytes, 0644))
	mnt2OutHash, err := bindcas.Hash(mnt2OutPath)
	require.NoError(t, err)

	mnt2ManifestHash := writeTestBlob(t, ctx, casStore, []byte("mnt2-manifest-blob"))
	mnt2Details := &binding.MountDetails{
		Version:      binding.CurrentMountDetailsVersion,
		PID:          22222,
		ManifestHash: mnt2ManifestHash,
	}
	mnt2DetailsBytes, err := mnt2Details.EncodeBytes()
	require.NoError(t, err)
	require.NoError(t, casStore.PutObject(ctx, mnt2Details.Hash, mnt2DetailsBytes))
	mnt2DetailsJSON, err := json.Marshal(mnt2Details)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mnt2Dir, ".abfs.mount-details"), mnt2DetailsJSON, 0644))

	mnt2WSBlobHash := writeTestBlob(t, ctx, casStore, []byte("mnt2-ws-root-blob"))
	mnt2WSTreeHash, mnt2WSTreeBytes := encodeGitTreeObject(t, "mnt2_ws.txt", entities.FileModeRegular, mnt2WSBlobHash)
	require.NoError(t, casStore.PutObject(ctx, mnt2WSTreeHash, mnt2WSTreeBytes))
	mnt2WSSnap := &binding.WSSnapshot{
		Version: binding.CurrentWSSnapshotVersion,
		Mounts:  []binding.WSMount{{MountDetails: mnt2Details.Hash}},
		Snapshot: binding.Snapshot{
			Root: mnt2WSTreeHash,
		},
	}
	mnt2WSSnapBytes, err := mnt2WSSnap.EncodeBytes()
	require.NoError(t, err)
	require.NoError(t, casStore.PutObject(ctx, mnt2WSSnap.Hash, mnt2WSSnapBytes))
	mnt2WSStatusJSON, err := json.Marshal(&binding.WorkspaceStatus{
		Name:         "mnt2-ws",
		Path:         mnt2Dir,
		LastSnapshot: mnt2WSSnap.Hash,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mnt2Dir, ".abfs.ws"), mnt2WSStatusJSON, 0644))

	// Populate Mount 1 initial state (working tree + excluded out/ + .git repo)
	require.NoError(t, os.MkdirAll(filepath.Join(mnt1Dir, "src"), 0755))
	mnt1PinnedPath := filepath.Join(mnt1Dir, "src", "mnt1_pinned.c")
	mnt1PinnedBytes := []byte("int mnt1_pinned() { return 101; }\n")
	require.NoError(t, os.WriteFile(mnt1PinnedPath, mnt1PinnedBytes, 0644))
	mnt1PinnedHash, err := bindcas.Hash(mnt1PinnedPath)
	require.NoError(t, err)

	mnt1OutDir := filepath.Join(mnt1Dir, "out")
	require.NoError(t, os.MkdirAll(mnt1OutDir, 0755))
	require.NoError(t, bindcas.SetExcluded(mnt1OutDir, true))

	// Populate Mount 3 (ephemeral mount that will later unmount mid-test)
	mnt3FilePath := filepath.Join(mnt3Dir, "mnt3_ephemeral.c")
	mnt3FileBytes := []byte("int mnt3_ephemeral() { return 303; }\n")
	require.NoError(t, os.WriteFile(mnt3FilePath, mnt3FileBytes, 0644))
	mnt3FileHash, err := bindcas.Hash(mnt3FilePath)
	require.NoError(t, err)

	mnt3OutDir := filepath.Join(mnt3Dir, "out")
	require.NoError(t, os.MkdirAll(mnt3OutDir, 0755))
	require.NoError(t, bindcas.SetExcluded(mnt3OutDir, true))
	mnt3OutPath := filepath.Join(mnt3OutDir, "mnt3_ephemeral.o")
	mnt3OutBytes := []byte("ELF-mnt3-ephemeral-build-output")
	require.NoError(t, os.WriteFile(mnt3OutPath, mnt3OutBytes, 0644))
	mnt3OutHash, err := bindcas.Hash(mnt3OutPath)
	require.NoError(t, err)

	// Simulate Mount 4 (a crashed/SIGKILLed mount that scans once, creates an unreferenced blob, and dies without UnregisterScanMount)
	crashedMountBlobHash := writeTestBlob(t, ctx, casStore, []byte("crashed-mount-4-orphan-blob"))
	require.Eventually(t, func() bool {
		return c.index.Get(crashedMountBlobHash) != nil
	}, 2*time.Second, 5*time.Millisecond)
	lCrash, err := cli.AcquireScanLeaseForMount(ctx, "ghost-crashed-mount-4")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lCrash, []entities.Hash{crashedMountBlobHash}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lCrash, nil))

	// Wait for initial indexing of all 3 mounts' objects
	allInitialLive := []entities.Hash{
		mnt2SrcHash, mnt2OutHash, mnt2ManifestHash, mnt2Details.Hash, mnt2WSBlobHash, mnt2WSTreeHash, mnt2WSSnap.Hash,
		mnt1PinnedHash,
		mnt3FileHash, mnt3OutHash,
	}
	require.Eventually(t, func() bool {
		for _, h := range allInitialLive {
			if c.index.Get(h) == nil {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)

	// Start real background StartKeepAliveScanAndNotifyWithTrigger loops for mnt1, mnt2, and mnt3!
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	trigger1 := make(chan struct{}, 1)
	var mntWg sync.WaitGroup
	mntWg.Add(1)
	go func() {
		defer mntWg.Done()
		daemon.StartKeepAliveScanAndNotifyWithTrigger(ctx1, mnt1Dir, cli, casStore, true, trigger1)
	}()

	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	trigger2 := make(chan struct{}, 1)
	mntWg.Add(1)
	go func() {
		defer mntWg.Done()
		daemon.StartKeepAliveScanAndNotifyWithTrigger(ctx2, mnt2Dir, cli, casStore, true, trigger2)
	}()

	ctx3, cancel3 := context.WithCancel(ctx)
	defer cancel3()
	trigger3 := make(chan struct{}, 1)
	var mnt3Wg sync.WaitGroup
	mnt3Wg.Add(1)
	go func() {
		defer mnt3Wg.Done()
		daemon.StartKeepAliveScanAndNotifyWithTrigger(ctx3, mnt3Dir, cli, casStore, true, trigger3)
	}()

	// Concurrent crossing workload on mnt1:
	// - Overwrite mutating.c across 8 versions (v0..v7), keeping only v7 at the end.
	// - Create and delete 8 transient build intermediates in mnt1/out/ (tmp_0.o .. tmp_7.o).
	// - Create and promote 8 local blobs to Remote via markObjectRemote concurrently with scans & sweeps.
	// - Fire trigger1 repeatedly so mnt1 hammers the scan queue while mnt2 and mnt3 are in their scan intervals.
	var overwrittenGarbageHashes []entities.Hash
	var deletedBuildGarbageHashes []entities.Hash
	var promotedRemoteHashes []entities.Hash
	var latestMutatingHash entities.Hash
	var latestMutatingBytes []byte
	mutatingPath := filepath.Join(mnt1Dir, "src", "mutating.c")

	for step := range 8 {
		vBytes := []byte(fmt.Sprintf("int mutating_step() { return %d; }\n", step))
		require.NoError(t, os.WriteFile(mutatingPath, vBytes, 0644))
		vHash, err := bindcas.Hash(mutatingPath)
		require.NoError(t, err)
		if step < 7 {
			overwrittenGarbageHashes = append(overwrittenGarbageHashes, vHash)
		} else {
			latestMutatingHash = vHash
			latestMutatingBytes = vBytes
		}

		tmpOutPath := filepath.Join(mnt1OutDir, fmt.Sprintf("transient_%d.o", step))
		tmpOutBytes := []byte(fmt.Sprintf("ELF-mnt1-transient-%d", step))
		require.NoError(t, os.WriteFile(tmpOutPath, tmpOutBytes, 0644))
		tmpOutHash, err := bindcas.Hash(tmpOutPath)
		require.NoError(t, err)
		require.NoError(t, os.Remove(tmpOutPath))
		deletedBuildGarbageHashes = append(deletedBuildGarbageHashes, tmpOutHash)

		promHash := writeTestBlob(t, ctx, casStore, []byte(fmt.Sprintf("mnt1-promoted-remote-blob-%d", step)))
		require.Eventually(t, func() bool {
			return c.index.Get(promHash) != nil
		}, 2*time.Second, 5*time.Millisecond)
		require.NoError(t, c.index.markObjectRemote(promHash))
		promotedRemoteHashes = append(promotedRemoteHashes, promHash)

		select {
		case trigger1 <- struct{}{}:
		default:
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Phase 1 check (after ~200ms > 2x localGCThreshold=90ms):
	// All 3 mounts (mnt1, mnt2, mnt3) are still active, so mnt3's files and mnt2's static files MUST still be alive!
	for _, h := range []entities.Hash{
		mnt2SrcHash, mnt2OutHash, mnt2ManifestHash, mnt2Details.Hash, mnt2WSBlobHash, mnt2WSTreeHash, mnt2WSSnap.Hash,
		mnt1PinnedHash, latestMutatingHash,
		mnt3FileHash, mnt3OutHash,
	} {
		require.NotNilf(t, c.index.Get(h), "active mount object %s was prematurely swept during Phase 1!", h)
	}

	// Phase 2: Unmount/stop mnt3 (cancel3() triggers defer cacheman.UnregisterScanMount(mnt3Dir))
	cancel3()
	mnt3Wg.Wait()

	// Wait 420ms (> mountActiveTTL=350ms and > localGCThreshold=90ms) while mnt1 and mnt2 continue scanning and sweeping!
	// During this window:
	// - ghost-crashed-mount-4 exceeds mountActiveTTL (350ms) and is pruned by pruneStaleMountsLocked.
	// - mnt3 is unregistered.
	// - mnt1 and mnt2 complete multiple mark-and-sweep cycles and advance safeWatermark past all garbage timestamps.
	for range 10 {
		select {
		case trigger1 <- struct{}{}:
		default:
		}
		select {
		case trigger2 <- struct{}{}:
		default:
		}
		time.Sleep(45 * time.Millisecond)
	}
	require.NoError(t, cli.StartGC())

	// Stop mnt1 and mnt2 keepalive loops before final invariant assertions
	cancel1()
	cancel2()
	mntWg.Wait()

	// INVARIANT A CHECK: 100% of live objects on mnt1 and mnt2 + promoted Remote objects must survive!
	liveMustSurvive := []entities.Hash{
		mnt2SrcHash, mnt2OutHash, mnt2ManifestHash, mnt2Details.Hash, mnt2WSBlobHash, mnt2WSTreeHash, mnt2WSSnap.Hash,
		mnt1PinnedHash, latestMutatingHash,
	}
	for _, h := range liveMustSurvive {
		ent := c.index.Get(h)
		require.NotNilf(t, ent, "live object %s on active mount was prematurely swept!", h)
		require.True(t, ent.Local)
		require.False(t, ent.Remote)
	}
	for _, h := range promotedRemoteHashes {
		ent := c.index.Get(h)
		require.NotNilf(t, ent, "promoted Remote object %s was swept!", h)
		require.True(t, ent.Remote)
		require.True(t, ent.Local)
	}

	// Verify VFS reads through live casfs kmod mounts mnt1 and mnt2 succeed with exact bytes
	gotMnt1Pinned, err := os.ReadFile(mnt1PinnedPath)
	require.NoError(t, err)
	require.Equal(t, mnt1PinnedBytes, gotMnt1Pinned)

	gotMnt1Mutating, err := os.ReadFile(mutatingPath)
	require.NoError(t, err)
	require.Equal(t, latestMutatingBytes, gotMnt1Mutating)

	gotMnt2Src, err := os.ReadFile(mnt2SrcPath)
	require.NoError(t, err)
	require.Equal(t, mnt2SrcBytes, gotMnt2Src)

	gotMnt2Out, err := os.ReadFile(mnt2OutPath)
	require.NoError(t, err)
	require.Equal(t, mnt2OutBytes, gotMnt2Out)

	// INVARIANT B CHECK: 100% of overwritten v0..v6 blobs on mnt1, deleted out/transient_*.o blobs on mnt1,
	// unmounted mnt3's objects, and crashed mount 4's orphan blob MUST be swept from BadgerDB and localcache!
	var allExpectedGarbage []entities.Hash
	allExpectedGarbage = append(allExpectedGarbage, overwrittenGarbageHashes...)
	allExpectedGarbage = append(allExpectedGarbage, deletedBuildGarbageHashes...)
	allExpectedGarbage = append(allExpectedGarbage, mnt3FileHash, mnt3OutHash, crashedMountBlobHash)

	for _, h := range allExpectedGarbage {
		require.Nilf(t, c.index.Get(h), "unreferenced garbage object %s leaked in BadgerDB index!", h)
		hasBlob, err := c.store.HasBlob(ctx, h)
		require.NoError(t, err)
		require.Falsef(t, hasBlob, "unreferenced garbage blob %s leaked on disk!", h)
	}

	// Verify BadgerDB TotalSize and LRUSize have zero drift after reopening
	totalBefore := c.index.TotalSize()
	lruBefore := c.index.LRUSize()
	require.Greater(t, totalBefore, uint64(lruBefore))

	stopped = true
	require.NoError(t, c.Stop())

	cReopened, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		_ = cReopened.Stop()
	}()
	require.Equal(t, totalBefore, cReopened.index.TotalSize(), "Reopened BadgerIndex TotalSize must have zero drift")
	require.Equal(t, lruBefore, cReopened.index.LRUSize(), "Reopened BadgerIndex LRUSize must have zero drift")
}
