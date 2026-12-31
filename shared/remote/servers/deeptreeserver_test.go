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

package servers_test

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/deeptree"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func putBlob(t *testing.T, srv remote.RemoteCloser, data []byte) entities.Hash {
	t.Helper()
	hash := objects.HashBlobBytes(data)
	raw := append([]byte(fmt.Sprintf("blob %d\x00", len(data))), data...)
	require.NoError(t, srv.PutObject(context.Background(), hash, remote.NewZStdContentReader(raw)))
	return hash
}

func putTree(t *testing.T, srv remote.RemoteCloser, entries []entities.FileEntry) entities.Hash {
	t.Helper()
	raw, err := gitobjects.EncodeTree(entries)
	require.NoError(t, err)
	hash := objects.HashBytes(raw)
	require.NoError(t, srv.PutObject(context.Background(), hash, remote.NewZStdContentReader(raw)))
	return hash
}

func fetchDeepTree(t *testing.T, srv remote.RemoteCloser, dtHash entities.Hash) *gitobjects.DeepTreeObject {
	t.Helper()
	rc, err := srv.GetObject(context.Background(), dtHash)
	require.NoError(t, err)
	rawRC, err := remote.DecodeToRaw(rc)
	require.NoError(t, err)
	raw, err := io.ReadAll(rawRC)
	require.NoError(t, err)
	require.NoError(t, rawRC.Close())

	dt := new(gitobjects.DeepTreeObject)
	require.NoError(t, dt.Decode(dtHash, raw))
	return dt
}

type hookServer struct {
	remote.RemoteCloser
	getObjectCalls atomic.Int64
	putObjectCalls atomic.Int64
	addMapCalls    atomic.Int64
	onGetObject    func(key remote.Hash)
}

func (h *hookServer) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	h.getObjectCalls.Add(1)
	if h.onGetObject != nil {
		h.onGetObject(key)
	}
	return h.RemoteCloser.GetObject(ctx, key)
}

func (h *hookServer) PutObject(ctx context.Context, key remote.Hash, r remote.ContentReadCloser) error {
	h.putObjectCalls.Add(1)
	return h.RemoteCloser.PutObject(ctx, key, r)
}

func (h *hookServer) AddMapResult(ctx context.Context, from, to remote.Hash) error {
	h.addMapCalls.Add(1)
	return h.RemoteCloser.AddMapResult(ctx, from, to)
}

func TestDeepTreeServer_GenerateAndCache(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	hook := &hookServer{RemoteCloser: inmem}
	srv := servers.NewDeepTreeServer(ctx, hook, 2)
	defer func() { require.NoError(t, srv.Close()) }()

	blobA := putBlob(t, inmem, []byte("hello world"))
	blobB := putBlob(t, inmem, []byte("nested content!"))
	subTree := putTree(t, inmem, []entities.FileEntry{
		{Name: "b.txt", Mode: entities.FileModeRegular, Hash: blobB},
	})
	rootTree := putTree(t, inmem, []entities.FileEntry{
		{Name: "a.txt", Mode: entities.FileModeRegular, Hash: blobA},
		{Name: "sub", Mode: entities.FileModeDir, Hash: subTree},
	})

	// 1. First call generates and stores the DeepTree, DeepTreeRequest, and map entry.
	dtHash, err := srv.DeepTree(ctx, rootTree)
	require.NoError(t, err)
	require.False(t, dtHash.IsZero())

	// Matches deterministic deeptree.Create output.
	rs := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem}))
	expected, err := deeptree.Create(ctx, rootTree, rs)
	require.NoError(t, err)
	require.NoError(t, expected.Encode())
	assert.Equal(t, expected.Hash, dtHash)

	// Verify map entry was persisted.
	req, _, err := deeptree.EncodeRequest(rootTree)
	require.NoError(t, err)
	mapped, err := inmem.MapResults(ctx, req.Hash)
	require.NoError(t, err)
	assert.Equal(t, []entities.Hash{dtHash}, mapped)

	// Verify stored DeepTree decodes with expected entries and blob sizes.
	dt := fetchDeepTree(t, inmem, dtHash)
	require.Len(t, dt.Entries, 4)
	assert.Equal(t, rootTree, dt.Entries[0].Hash)
	assert.Equal(t, entities.FileModeDir, dt.Entries[0].Mode)
	assert.Equal(t, "a.txt", dt.Entries[1].Name)
	assert.Equal(t, int64(len("hello world")), dt.Entries[1].Size)
	assert.Equal(t, "sub", dt.Entries[2].Name)
	assert.Equal(t, "b.txt", dt.Entries[3].Name)
	assert.Equal(t, int64(len("nested content!")), dt.Entries[3].Size)

	// 2. Second call hits existing map entry with zero GetObject/PutObject/AddMapResult calls.
	getsBefore := hook.getObjectCalls.Load()
	putsBefore := hook.putObjectCalls.Load()
	mapsBefore := hook.addMapCalls.Load()

	dtHash2, err := srv.DeepTree(ctx, rootTree)
	require.NoError(t, err)
	assert.Equal(t, dtHash, dtHash2)
	assert.Equal(t, getsBefore, hook.getObjectCalls.Load())
	assert.Equal(t, putsBefore, hook.putObjectCalls.Load())
	assert.Equal(t, mapsBefore, hook.addMapCalls.Load())
}

func TestDeepTreeServer_ReturnsExistingMapEntry(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	hook := &hookServer{RemoteCloser: inmem}
	srv := servers.NewDeepTreeServer(ctx, hook, 2)
	defer func() { require.NoError(t, srv.Close()) }()

	blob := putBlob(t, inmem, []byte("x"))
	tree := putTree(t, inmem, []entities.FileEntry{
		{Name: "x", Mode: entities.FileModeRegular, Hash: blob},
	})

	req, reqBytes, err := deeptree.EncodeRequest(tree)
	require.NoError(t, err)
	require.NoError(t, inmem.PutObject(ctx, req.Hash, remote.NewZStdContentReader(reqBytes)))
	// Map request to an existing object hash.
	require.NoError(t, inmem.AddMapResult(ctx, req.Hash, blob))

	dtHash, err := srv.DeepTree(ctx, tree)
	require.NoError(t, err)
	assert.Equal(t, blob, dtHash)
	assert.Equal(t, int64(0), hook.getObjectCalls.Load())
	assert.Equal(t, int64(0), hook.putObjectCalls.Load())
}

func TestDeepTreeServer_ThresholdSplitSubDeepTree(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	srv := servers.NewDeepTreeServer(ctx, inmem, 2)
	defer func() { require.NoError(t, srv.Close()) }()

	blob := putBlob(t, inmem, []byte("payload"))
	subEntries := make([]entities.FileEntry, deeptree.Threshold+5)
	for i := range subEntries {
		subEntries[i] = entities.FileEntry{
			Name: fmt.Sprintf("f%04d", i),
			Mode: entities.FileModeRegular,
			Hash: blob,
		}
	}
	largeSubTree := putTree(t, inmem, subEntries)
	rootTree := putTree(t, inmem, []entities.FileEntry{
		{Name: "bigdir", Mode: entities.FileModeDir, Hash: largeSubTree},
	})

	dtHash, err := srv.DeepTree(ctx, rootTree)
	require.NoError(t, err)

	rootDT := fetchDeepTree(t, inmem, dtHash)
	require.Len(t, rootDT.Entries, 2)
	assert.Equal(t, "bigdir", rootDT.Entries[1].Name)
	assert.Equal(t, entities.FileModeDeepTree, rootDT.Entries[1].Mode)

	// Nested sub-DeepTree must also be stored on the server and decodable.
	subDT := fetchDeepTree(t, inmem, rootDT.Entries[1].Hash)
	assert.Equal(t, largeSubTree, subDT.Entries[0].Hash)
	assert.Len(t, subDT.Entries, deeptree.Threshold+6)
}

func TestDeepTreeServer_SingleflightAndConcurrencyCap(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()

	blob := putBlob(t, inmem, []byte("shared"))
	rootTree := putTree(t, inmem, []entities.FileEntry{
		{Name: "file", Mode: entities.FileModeRegular, Hash: blob},
	})

	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	hook := &hookServer{
		RemoteCloser: inmem,
		onGetObject: func(key remote.Hash) {
			if key == rootTree {
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
			}
		},
	}
	srv := servers.NewDeepTreeServer(ctx, hook, 2)
	defer func() { require.NoError(t, srv.Close()) }()

	// Launch 8 concurrent callers for the same tree; cancel one mid-flight.
	const callers = 8
	results := make([]entities.Hash, callers)
	errs := make([]error, callers)
	cancelCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := ctx
			if idx == 0 {
				c = cancelCtx
			}
			results[idx], errs[idx] = srv.DeepTree(c, rootTree)
		}(i)
	}

	// Wait until the single flight enters GetObject, cancel caller 0, then release gate.
	<-started
	cancel()
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	// Caller 0 observed its own cancellation, while all others succeeded from one generation.
	assert.ErrorIs(t, errs[0], context.Canceled)
	assert.Equal(t, int64(1), hook.getObjectCalls.Load(), "singleflight should fetch root tree only once")
	assert.Equal(t, int64(1), hook.addMapCalls.Load())
	for i := 1; i < callers; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, results[1], results[i])
		assert.False(t, results[i].IsZero())
	}

	// Concurrency cap: 6 distinct trees with maxConcurrency=2 must never exceed 2 active generations.
	const maxConc = 2
	const distinctTrees = 6
	trees := make([]entities.Hash, distinctTrees)
	for i := 0; i < distinctTrees; i++ {
		b := putBlob(t, inmem, []byte(fmt.Sprintf("blob-%d", i)))
		trees[i] = putTree(t, inmem, []entities.FileEntry{
			{Name: "f", Mode: entities.FileModeRegular, Hash: b},
		})
	}

	var active, peak atomic.Int32
	capHook := &hookServer{
		RemoteCloser: inmem,
		onGetObject: func(key remote.Hash) {
			cur := active.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			active.Add(-1)
		},
	}
	cappedSrv := servers.NewDeepTreeServer(ctx, capHook, maxConc)
	defer func() { require.NoError(t, cappedSrv.Close()) }()

	var capWG sync.WaitGroup
	for i := 0; i < distinctTrees; i++ {
		capWG.Add(1)
		go func(tree entities.Hash) {
			defer capWG.Done()
			h, err := cappedSrv.DeepTree(ctx, tree)
			assert.NoError(t, err)
			assert.False(t, h.IsZero())
		}(trees[i])
	}
	capWG.Wait()
	assert.LessOrEqual(t, peak.Load(), int32(maxConc), "active DeepTree generations must not exceed maxConcurrency")
}

func TestDeepTreeServer_Errors(t *testing.T) {
	ctx := context.Background()
	inmem := inmemory.New()
	srv := servers.NewDeepTreeServer(ctx, inmem, 2)
	defer func() { require.NoError(t, srv.Close()) }()

	// Zero hash.
	_, err := srv.DeepTree(ctx, entities.ZeroHash)
	assert.True(t, entities.IsNotExist(err))

	// Unknown tree hash.
	_, err = srv.DeepTree(ctx, entities.NewHash("1111111111111111111111111111111111111111"))
	assert.True(t, entities.IsNotExist(err))

	// Non-tree (blob) hash.
	blob := putBlob(t, inmem, []byte("not a tree"))
	_, err = srv.DeepTree(ctx, blob)
	assert.ErrorIs(t, err, remote.ErrInvalidArgument)
}

func TestDeepTreeServer_WorksUnderReadOnlyACLServer(t *testing.T) {
	ctx := remote.NewContextWithUser(context.Background(), remote.User{Email: "reader@example.com"})
	inmem := inmemory.New()
	store := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: inmem}))

	blob := putBlob(t, inmem, []byte("readonly-file"))
	tree := putTree(t, inmem, []entities.FileEntry{
		{Name: "f.txt", Mode: entities.FileModeRegular, Hash: blob},
	})

	dtSrv := servers.NewDeepTreeServer(context.Background(), inmem, 2)
	defer func() { require.NoError(t, dtSrv.Close()) }()
	// With no map-write ACLs granted, EvaluateMapACLs denies AddMapResult for reader@example.com.
	aclSrv := servers.NewACLServer(dtSrv, remote.NewACLEvaluator(store))

	// Direct AddMapResult is denied for reader@example.com.
	req, reqBytes, err := deeptree.EncodeRequest(tree)
	require.NoError(t, err)
	require.NoError(t, inmem.PutObject(ctx, req.Hash, remote.NewZStdContentReader(reqBytes)))
	var permErr *remote.ErrPermissionDenied
	require.ErrorAs(t, aclSrv.AddMapResult(ctx, req.Hash, blob), &permErr)

	// Server-side DeepTree generation still succeeds for read-only users.
	dtHash, err := aclSrv.DeepTree(ctx, tree)
	require.NoError(t, err)
	assert.False(t, dtHash.IsZero())
	dt := fetchDeepTree(t, inmem, dtHash)
	assert.Equal(t, tree, dt.Entries[0].Hash)
}
