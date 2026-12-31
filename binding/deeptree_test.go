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

package binding_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/deeptree"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func seedTestTree(t *testing.T, srv remote.RemoteCloser) entities.Hash {
	t.Helper()
	ctx := context.Background()
	blobData := []byte("hello deeptree")
	blobHash := objects.HashBlobBytes(blobData)
	rawBlob := append([]byte(fmt.Sprintf("blob %d\x00", len(blobData))), blobData...)
	require.NoError(t, srv.PutObject(ctx, blobHash, remote.NewZStdContentReader(rawBlob)))

	rawTree, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "hello.txt", Mode: entities.FileModeRegular, Hash: blobHash},
	})
	require.NoError(t, err)
	treeHash := objects.HashBytes(rawTree)
	require.NoError(t, srv.PutObject(ctx, treeHash, remote.NewZStdContentReader(rawTree)))
	return treeHash
}

type spyDeepTreeStore struct {
	*remote.RemoteStore
	dtErr       error
	dtCalls     atomic.Int32
	addMapCalls atomic.Int32
}

func (s *spyDeepTreeStore) DeepTree(ctx context.Context, tree entities.Hash) (entities.Hash, error) {
	s.dtCalls.Add(1)
	if s.dtErr != nil {
		return entities.ZeroHash, s.dtErr
	}
	return s.RemoteStore.DeepTree(ctx, tree)
}

func (s *spyDeepTreeStore) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	s.addMapCalls.Add(1)
	return s.RemoteStore.AddMapResult(ctx, from, to)
}

func TestDeepTreeForTree_UsesServerWhenSupported(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	treeHash := seedTestTree(t, inmem)

	dtSrv := servers.NewDeepTreeServer(ctx, inmem, 2)
	defer func() { require.NoError(t, dtSrv.Close()) }()
	store := &spyDeepTreeStore{
		RemoteStore: remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: dtSrv})),
	}

	dt, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.NoError(t, err)
	assert.Equal(t, int32(1), store.dtCalls.Load(), "should invoke server-side DeepTree RPC")
	assert.Equal(t, int32(0), store.addMapCalls.Load(), "should not fall back to client-side map creation")
	require.Len(t, dt.Entries, 2)
	assert.Equal(t, treeHash, dt.Entries[0].Hash)
	assert.Equal(t, "hello.txt", dt.Entries[1].Name)

	// Verify map was stored on server so a subsequent call hits the map without calling DeepTree again.
	dt2, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.NoError(t, err)
	assert.Equal(t, dt.Hash, dt2.Hash)
	assert.Equal(t, int32(1), store.dtCalls.Load())
	assert.Equal(t, int32(0), store.addMapCalls.Load())
}

func TestDeepTreeForTree_FallsBackToClientOnUnimplementedAndNotFound(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "unimplemented", err: remote.ErrUnimplemented},
		{name: "local_only_not_found", err: entities.NotExistErrf("not on server")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inmem := inmemory.New()
			treeHash := seedTestTree(t, inmem)

			baseStore := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem}))
			store := &spyDeepTreeStore{RemoteStore: baseStore, dtErr: tc.err}

			dt, err := binding.DeepTreeForTree(ctx, treeHash, store)
			require.NoError(t, err)
			assert.Equal(t, int32(1), store.dtCalls.Load())
			assert.Equal(t, int32(1), store.addMapCalls.Load(), "should fall back to client generation")
			require.Len(t, dt.Entries, 2)
			assert.Equal(t, treeHash, dt.Entries[0].Hash)

			// Second call hits the map populated by client fallback.
			dt2, err := binding.DeepTreeForTree(ctx, treeHash, store)
			require.NoError(t, err)
			assert.Equal(t, dt.Hash, dt2.Hash)
			assert.Equal(t, int32(1), store.dtCalls.Load())
			assert.Equal(t, int32(1), store.addMapCalls.Load())
		})
	}
}

func TestDeepTreeForTree_DoesNotFallbackOnCanceledContext(t *testing.T) {
	inmem := inmemory.New()
	treeHash := seedTestTree(t, inmem)

	baseStore := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem}))
	store := &spyDeepTreeStore{RemoteStore: baseStore, dtErr: context.Canceled}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.Error(t, err)
	assert.Equal(t, int32(0), store.addMapCalls.Load())
}

// localMapSpyStore models CASStore's split between local MapResults and remote
// RefreshMapResults, keeping its own in-memory local map separate from the
// underlying RemoteStore.
type localMapSpyStore struct {
	*remote.RemoteStore
	localMaps    map[entities.Hash][]entities.Hash
	dtErr        error
	dtCalls      atomic.Int32
	refreshCalls atomic.Int32
	addMapCalls  atomic.Int32
}

func (s *localMapSpyStore) MapResults(ctx context.Context, id entities.Hash) ([]entities.Hash, error) {
	return s.localMaps[id], nil
}

func (s *localMapSpyStore) RefreshMapResults(ctx context.Context, id entities.Hash) error {
	s.refreshCalls.Add(1)
	res, err := s.RemoteStore.MapResults(ctx, id)
	if err != nil {
		return err
	}
	s.localMaps[id] = res
	return nil
}

func (s *localMapSpyStore) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	s.addMapCalls.Add(1)
	s.localMaps[from] = append(s.localMaps[from], to)
	return s.RemoteStore.AddMapResult(ctx, from, to)
}

func (s *localMapSpyStore) DeepTree(ctx context.Context, tree entities.Hash) (entities.Hash, error) {
	s.dtCalls.Add(1)
	if s.dtErr != nil {
		return entities.ZeroHash, s.dtErr
	}
	dtHash, err := s.RemoteStore.DeepTree(ctx, tree)
	if err != nil {
		return entities.ZeroHash, err
	}
	// Mirror CacheMan.handleDeepTree caching the resulting map entry locally.
	if req, _, encErr := deeptree.EncodeRequest(tree); encErr == nil {
		s.localMaps[req.Hash] = []entities.Hash{dtHash}
	}
	return dtHash, nil
}

func TestDeepTreeForTree_SkipsRemoteMapRefreshOnLocalMiss(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	treeHash := seedTestTree(t, inmem)

	dtSrv := servers.NewDeepTreeServer(ctx, inmem, 2)
	defer func() { require.NoError(t, dtSrv.Close()) }()
	store := &localMapSpyStore{
		RemoteStore: remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: dtSrv})),
		localMaps:   make(map[entities.Hash][]entities.Hash),
	}

	// 1. Missing both locally and remotely: calls DeepTree directly without RefreshMapResults.
	dt, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.NoError(t, err)
	assert.Equal(t, int32(0), store.refreshCalls.Load())
	assert.Equal(t, int32(1), store.dtCalls.Load())
	assert.Equal(t, int32(0), store.addMapCalls.Load())

	// 2. Present locally: hits local map with neither RefreshMapResults nor DeepTree.
	dt2, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.NoError(t, err)
	assert.Equal(t, dt.Hash, dt2.Hash)
	assert.Equal(t, int32(0), store.refreshCalls.Load())
	assert.Equal(t, int32(1), store.dtCalls.Load())

	// 3. Clear local map while server already has it: still skips RefreshMapResults and hits DeepTree once.
	store.localMaps = make(map[entities.Hash][]entities.Hash)
	dt3, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.NoError(t, err)
	assert.Equal(t, dt.Hash, dt3.Hash)
	assert.Equal(t, int32(0), store.refreshCalls.Load())
	assert.Equal(t, int32(2), store.dtCalls.Load())
}

func TestDeepTreeForTree_RefreshesRemoteMapOnlyWhenUnsupportedOrError(t *testing.T) {
	ctx := context.Background()

	t.Run("unsupported_uses_remote_map", func(t *testing.T) {
		inmem := inmemory.New()
		treeHash := seedTestTree(t, inmem)

		// Pre-populate the server map (simulating an older server with an existing mapping).
		dtSrv := servers.NewDeepTreeServer(ctx, inmem, 2)
		defer func() { require.NoError(t, dtSrv.Close()) }()
		wantHash, err := dtSrv.DeepTree(ctx, treeHash)
		require.NoError(t, err)

		store := &localMapSpyStore{
			RemoteStore: remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem})),
			localMaps:   make(map[entities.Hash][]entities.Hash),
			dtErr:       remote.ErrUnimplemented,
		}

		dt, err := binding.DeepTreeForTree(ctx, treeHash, store)
		require.NoError(t, err)
		assert.Equal(t, wantHash, dt.Hash)
		assert.Equal(t, int32(1), store.dtCalls.Load())
		assert.Equal(t, int32(1), store.refreshCalls.Load())
		assert.Equal(t, int32(0), store.addMapCalls.Load(), "should reuse remote map instead of regenerating")
	})

	t.Run("not_found_skips_remote_map_refresh", func(t *testing.T) {
		inmem := inmemory.New()
		treeHash := seedTestTree(t, inmem)

		store := &localMapSpyStore{
			RemoteStore: remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem})),
			localMaps:   make(map[entities.Hash][]entities.Hash),
			dtErr:       entities.NotExistErrf("not on server"),
		}

		_, err := binding.DeepTreeForTree(ctx, treeHash, store)
		require.NoError(t, err)
		assert.Equal(t, int32(1), store.dtCalls.Load())
		assert.Equal(t, int32(0), store.refreshCalls.Load())
		assert.Equal(t, int32(1), store.addMapCalls.Load())
	})
}

func TestDeepTreeForTree_SelfHealsSweptMappedObject(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	treeHash := seedTestTree(t, inmem)

	req, _, err := deeptree.EncodeRequest(treeHash)
	require.NoError(t, err)

	// Simulate a dangling local map entry whose target DeepTree object was swept by GC.
	missingDTHash := entities.NewHash("1111111111111111111111111111111111111111")
	store := &localMapSpyStore{
		RemoteStore: remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem})),
		localMaps: map[entities.Hash][]entities.Hash{
			req.Hash: {missingDTHash},
		},
		dtErr: remote.ErrUnimplemented,
	}

	dt, err := binding.DeepTreeForTree(ctx, treeHash, store)
	require.NoError(t, err)
	assert.Equal(t, treeHash, dt.Entries[0].Hash)
	assert.Equal(t, int32(1), store.addMapCalls.Load(), "should regenerate when mapped DeepTree object is missing")
}
