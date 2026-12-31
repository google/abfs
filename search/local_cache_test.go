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

package search

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestLocalCacheFlatDeepTreeLifecycleAndErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Empty dir is rejected so production configs cannot silently fall back to RAM.
	badCache, err := NewLocalCache("")
	require.ErrorIs(t, err, ErrInvalidIndexInput)
	require.Nil(t, badCache)

	dir := filepath.Join(t.TempDir(), "local-cache")
	tree := entities.NewHash("1111111111111111111111111111111111111111")
	other := entities.NewHash("2222222222222222222222222222222222222222")

	cache, err := NewLocalCache(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), info.Mode().Perm())

	require.ErrorIs(t, cache.PutFlatDeepTree(ctx, nil), ErrInvalidIndexInput)
	require.ErrorIs(t, cache.PutFlatDeepTree(ctx, &FlatDeepTree{}), ErrInvalidIndexInput)
	_, _, err = cache.FlatDeepTree(ctx, entities.ZeroHash)
	require.ErrorIs(t, err, ErrInvalidIndexInput)

	_, found, err := cache.FlatDeepTree(ctx, tree)
	require.NoError(t, err)
	require.False(t, found)

	flat := &FlatDeepTree{
		TreeHash: tree,
		Files:    []FlatFileEntry{{Ordinal: 0, RelPath: "Android.bp", FullPath: "device/generic/goldfish/Android.bp"}},
	}
	require.NoError(t, cache.PutFlatDeepTree(ctx, flat))
	require.NoError(t, cache.Close())

	// Persists across reopen without leaking mount-specific FullPath.
	reopened, err := NewLocalCache(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	got, found, err := reopened.FlatDeepTree(ctx, tree)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, &FlatDeepTree{
		TreeHash: tree,
		Files:    []FlatFileEntry{{Ordinal: 0, RelPath: "Android.bp"}},
	}, got)

	// A cached file list stored under the wrong key is corruption, not a cache hit.
	wrongTree, err := json.Marshal(FlatDeepTree{TreeHash: tree})
	require.NoError(t, err)
	require.NoError(t, reopened.db.Update(func(txn *badger.Txn) error {
		return txn.Set(flatDeepTreeKey(other), wrongTree)
	}))
	_, _, err = reopened.FlatDeepTree(ctx, other)
	require.ErrorIs(t, err, ErrCorruptIndex)

	// Corrupt JSON under d# fails fast.
	badJSONTree := entities.NewHash("3333333333333333333333333333333333333333")
	require.NoError(t, reopened.db.Update(func(txn *badger.Txn) error {
		return txn.Set(flatDeepTreeKey(badJSONTree), []byte("{corrupt"))
	}))
	_, _, err = reopened.FlatDeepTree(ctx, badJSONTree)
	require.ErrorIs(t, err, ErrCorruptIndex)

	// Canceled context propagates cleanly.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = reopened.FlatDeepTree(canceled, tree)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, reopened.PutFlatDeepTree(canceled, flat), context.Canceled)

	// Closed LocalCache is idempotent and returns ErrStoreClosed.
	require.NoError(t, reopened.Close())
	require.NoError(t, reopened.Close())
	_, _, err = reopened.FlatDeepTree(ctx, tree)
	require.ErrorIs(t, err, ErrStoreClosed)
	require.ErrorIs(t, reopened.PutFlatDeepTree(ctx, flat), ErrStoreClosed)
}

func TestLocalCacheConcurrentClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cache, err := NewInMemoryLocalCache()
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	tree := entities.NewHash("1111111111111111111111111111111111111111")
	flat := &FlatDeepTree{TreeHash: tree, Files: []FlatFileEntry{{Ordinal: 0, RelPath: "a.go"}}}
	require.NoError(t, cache.PutFlatDeepTree(ctx, flat))

	var ready, wg sync.WaitGroup
	for i := range 8 {
		ready.Add(1)
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			signaled := false
			defer func() {
				if !signaled {
					ready.Done()
				}
			}()
			for iter := range 50 {
				var opName string
				var opErr error
				if id%2 == 0 {
					opName = "FlatDeepTree"
					var found bool
					_, found, opErr = cache.FlatDeepTree(ctx, tree)
					if opErr == nil && !found {
						opErr = errors.New("expected cached FlatDeepTree hit")
					}
				} else {
					opName = "PutFlatDeepTree"
					opErr = cache.PutFlatDeepTree(ctx, flat)
				}
				if iter == 0 {
					signaled = true
					ready.Done()
				}
				if opErr != nil && !errors.Is(opErr, ErrStoreClosed) {
					t.Errorf("worker %d iter %d: cache.%s(%s) failed: %v", id, iter, opName, tree, opErr)
					return
				}
			}
		}(i)
	}

	ready.Wait()
	var closeWg sync.WaitGroup
	for range 4 {
		closeWg.Add(1)
		go func() {
			defer closeWg.Done()
			if closeErr := cache.Close(); closeErr != nil {
				t.Errorf("Close() failed: %v", closeErr)
			}
		}()
	}
	closeWg.Wait()
	wg.Wait()
}
