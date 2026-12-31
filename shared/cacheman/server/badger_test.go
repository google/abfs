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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/store/localcache"
)

func nilIfZeroSize(e []entities.Hash) []entities.Hash {
	if len(e) == 0 {
		return nil
	}

	return e
}

func sortHashSlice(hashes []entities.Hash) {
	sort.Slice(hashes, func(i, j int) bool {
		return hashes[i].String() < hashes[j].String()
	})
}

func TestBadgerMapsStore(t *testing.T) {
	storeDir := t.TempDir()
	mapStore := NewBadgerMapStore(storeDir, nil, DefaultTTLHours)

	require.NoError(t, mapStore.Open())
	defer func() {
		require.NoError(t, mapStore.Close())
	}()

	key1 := entities.NewHash("deadbeef")
	tgt1 := entities.NewHash("facecafe")
	tgt2 := entities.NewHash("acabacab")
	require.NoError(t, mapStore.Put(key1, tgt1))
	require.NoError(t, mapStore.Put(key1, tgt2))

	got, err := mapStore.Get(key1)
	require.NoError(t, err)

	want := []entities.Hash{
		tgt1,
		tgt2,
	}
	sortHashSlice(got)
	sortHashSlice(want)
	require.Equal(t, nilIfZeroSize(want), nilIfZeroSize(got))

	// Test that restore works.
	require.NoError(t, mapStore.Close())
	require.NoError(t, mapStore.Open())

	got, err = mapStore.Get(key1)
	require.NoError(t, err)
	sortHashSlice(got)
	require.Equal(t, nilIfZeroSize(want), nilIfZeroSize(got))
}

func mapExpiries(t *testing.T, mapStore *BadgerMapsStore) []time.Time {
	var expiries []time.Time
	require.NoError(t, mapStore.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(keyOnlyIterationOpts())
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			expiries = append(expiries, time.Unix(int64(it.Item().ExpiresAt()), 0))
		}
		return nil
	}))
	return expiries
}

func TestBadgerMapsStore_ExpirySpread(t *testing.T) {
	mapStore := NewBadgerMapStore(t.TempDir(), nil, DefaultTTLHours)
	require.NoError(t, mapStore.Open())
	defer func() {
		require.NoError(t, mapStore.Close())
	}()

	const n = 1000
	start := time.Now().Truncate(time.Second)
	for i := range n {
		require.NoError(t, mapStore.Put(entities.NewHash(fmt.Sprintf("%040x", i)), entities.NewHash("facecafe")))
	}
	end := time.Now()

	expiries := mapExpiries(t, mapStore)
	require.Len(t, expiries, n)
	first, last := expiries[0], expiries[0]
	for _, e := range expiries {
		first = minTime(first, e)
		last = maxTime(last, e)
		require.False(t, e.After(end.Add(DefaultTTLHours*time.Hour)), "expiry %v is past the TTL", e)
		require.False(t, e.Before(start.Add(DefaultTTLHours*time.Hour*3/4)), "expiry %v is below the spread", e)
	}
	t.Logf("%d maps written in %v expire between %v and %v after the first write (%v apart)",
		n, end.Sub(start), first.Sub(start), last.Sub(start), last.Sub(first))
	require.Greater(t, last.Sub(first), time.Hour, "maps written together expire together")
}

func TestBadgerMapsStore_EntryTTLBounds(t *testing.T) {
	ttl := DefaultTTLHours * time.Hour
	tests := []struct {
		name string
		pick func(n int64) int64
		want time.Duration
	}{
		{"upper bound", func(int64) int64 { return 0 }, ttl},
		{"lower bound", func(n int64) int64 { return n - 1 }, ttl - ttl/mapTTLSpread},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapStore := NewBadgerMapStore(t.TempDir(), nil, DefaultTTLHours)
			mapStore.randInt64N = tt.pick
			require.Equal(t, tt.want, mapStore.entryTTL())
		})
	}
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func TestBadgerIndexStore(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    false,
		Size:      10,
	}
	entry2 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      20,
	}
	key1 := entities.NewHash("deadbeef")
	key2 := entities.NewHash("facecafe")

	sz, lruSz, _, _, err := indexStore.Put(key1, entry1)
	require.NoError(t, err)
	require.Equal(t, int64(10), sz)
	require.Equal(t, int64(0), lruSz)

	sz, lruSz, _, _, err = indexStore.Put(key2, entry2)
	require.NoError(t, err)
	require.Equal(t, int64(30), sz)
	require.Equal(t, int64(20), lruSz)

	require.Equal(t, int64(30), indexStore.TotalSize())

	gotEntries, err := indexStore.ReadAll()
	require.NoError(t, err)
	want := []*IndexKeyEntry{
		{
			Key:        key1,
			IndexEntry: entry1,
		},
		{
			Key:        key2,
			IndexEntry: entry2,
		},
	}
	require.Equal(t, want, gotEntries)

	gotDelete, sz, lruSz, err := indexStore.Delete(key1)
	require.NoError(t, err)
	require.Equal(t, int64(20), sz)
	require.Equal(t, int64(20), lruSz)
	require.Equal(t, entry1, gotDelete.IndexEntry)

	// Test that restore works
	want = []*IndexKeyEntry{
		{
			Key:        key2,
			IndexEntry: entry2,
		},
	}
	require.NoError(t, indexStore.Close())
	require.NoError(t, indexStore.Open())

	gotEntries, err = indexStore.ReadAll()
	require.NoError(t, err)
	require.Equal(t, want, gotEntries)

	// Verify lruSize restoration
	require.Equal(t, int64(20), indexStore.LRUSize())
}

func TestBadgerIndexStoreUseSafety(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	// entry1 is Local but NOT Remote
	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Local:     true,
		Remote:    false,
		Size:      10,
	}
	// entry2 is Local AND Remote
	entry2 := &IndexEntry{
		EntryType: EntryTypeObject,
		Local:     true,
		Remote:    true,
		Size:      20,
	}
	key1 := entities.NewHash("deadbeef")
	key2 := entities.NewHash("facecafe")

	_, lruSz, _, _, err := indexStore.Put(key1, entry1)
	require.NoError(t, err)
	require.Equal(t, int64(0), lruSz, "Local-only entry should not be in LRU")

	_, lruSz, _, _, err = indexStore.Put(key2, entry2)
	require.NoError(t, err)
	require.Equal(t, int64(20), lruSz, "Remote entry should be in LRU")

	// Use key1 (Local-only)
	err = indexStore.Use(key1)
	require.NoError(t, err)
	require.Equal(t, int64(20), indexStore.LRUSize(), "Using Local-only entry should NOT add it to LRU")

	// Use key2 (Remote)
	err = indexStore.Use(key2)
	require.NoError(t, err)
	require.Equal(t, int64(20), indexStore.LRUSize(), "Using Remote entry should maintain its LRU status")

	// Verify LRU list only contains key2
	lru, err := indexStore.ReadLRU()
	require.NoError(t, err)
	require.Equal(t, 1, len(lru))
	require.Equal(t, key2, lru[0].Key)

	// Mark key1 (Local-only) as Remote
	require.NoError(t, indexStore.MarkObjectRemote(key1))
	require.Equal(t, int64(30), indexStore.LRUSize(), "LRUSize should increase after marking remote")

	lru, err = indexStore.ReadLRU()
	require.NoError(t, err)
	require.Equal(t, 2, len(lru))
}

func TestBadgerIndexStoreMarkCandidate(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	// Put EmptyFileHash as a local-only object
	key := entities.EmptyFileHash
	entry := &IndexEntry{
		EntryType: EntryTypeBlob,
		Local:     true,
		Remote:    false,
		Size:      0,
	}
	_, lruSz, _, _, err := indexStore.Put(key, entry)
	require.NoError(t, err)
	require.Equal(t, int64(0), lruSz)

	// Mark it Remote. Since it's not an LRU candidate (empty hash), it should NOT be added to LRU.
	require.NoError(t, indexStore.MarkObjectRemote(key))
	require.Equal(t, int64(0), indexStore.LRUSize(), "EmptyFileHash should NOT be in LRU even if Remote")

	lru, err := indexStore.ReadLRU()
	require.NoError(t, err)
	require.Equal(t, 0, len(lru), "LRU list should be empty for non-candidate hashes")
}

func TestBadgerIndexStoreMigration(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())

	key1 := entities.NewHash("deadbeef")
	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Local:     true,
		Remote:    false,
		Size:      10,
	}
	// Manually put it in the index without LRU (normal behavior now)
	_, _, _, _, err := indexStore.Put(key1, entry1)
	require.NoError(t, err)
	require.Equal(t, int64(0), indexStore.LRUSize())

	// Simulation of legacy state: Manually add a lru:: key for a non-remote object (key1)
	// and for a non-candidate but remote object (key2 - empty hash)
	key2 := entities.EmptyFileHash
	entry2 := &IndexEntry{
		EntryType: EntryTypeBlob,
		Local:     true,
		Remote:    true,
		Size:      0,
	}
	_, _, _, _, err = indexStore.Put(key2, entry2)
	require.NoError(t, err)

	err = indexStore.db.Update(func(txn *badger.Txn) error {
		now := time.Now().Unix()
		if err := txn.Set(lruKey(now, key1), nil); err != nil {
			return err
		}
		return txn.Set(lruKey(now, key2), nil)
	})
	require.NoError(t, err)

	require.NoError(t, indexStore.Close())

	// Re-open: restoreLRU should detect that:
	// 1. key1 is NOT Remote and delete it from LRU
	// 2. key2 is NOT an LRU candidate and delete it from LRU
	indexStore = NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)
	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	require.Equal(t, int64(0), indexStore.LRUSize(), "LRUSize should be 0 after migration cleans up invalid entries")

	lru, err := indexStore.ReadLRU()
	require.NoError(t, err)
	require.Equal(t, 0, len(lru), "LRU list should be empty after migration")
}

func TestBadgerIndexStoreMerge(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Offline:   true,
		Remote:    true,
		Size:      10,
	}
	key1 := entities.NewHash("deadbeef")
	_, _, _, _, err := indexStore.Put(key1, entry1)
	require.NoError(t, err)

	// Write with remote set to false and ensure it doesn't get cleared
	entry2 := *entry1
	entry2.Remote = false
	_, _, _, _, err = indexStore.Put(key1, &entry2)
	require.NoError(t, err)

	got := indexStore.Get(key1)
	require.Equal(t, entry1, got)

	// Write with offline set to false and ensure it doesn't get cleared
	entry3 := *entry1
	entry3.Offline = false
	_, _, _, _, err = indexStore.Put(key1, &entry3)
	require.NoError(t, err)

	got = indexStore.Get(key1)
	require.Equal(t, entry1, got)
}

func TestBadgerIndexStoreMark(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Remote:    false,
		Offline:   false,
		Size:      10,
	}
	key1 := entities.NewHash("deadbeef")
	_, _, _, _, err := indexStore.Put(key1, entry1)
	require.NoError(t, err)

	got := indexStore.Get(key1)
	require.Equal(t, entry1, got)

	require.NoError(t, indexStore.MarkObjectOffline(key1))
	got = indexStore.Get(key1)
	entry1.Offline = true
	require.Equal(t, entry1, got)

	require.NoError(t, indexStore.MarkObjectRemote(key1))
	got = indexStore.Get(key1)
	entry1.Remote = true
	require.Equal(t, entry1, got)
}

func TestBadgerIndexLRU(t *testing.T) {
	storeDir := t.TempDir()
	evictBatchSz := 1
	indexStore := NewBadgerIndexStore(storeDir, nil, uint(evictBatchSz), true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    false,
		Size:      10,
	}
	entry2 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      20,
	}
	key1 := entities.NewHash("deadbeef")
	key2 := entities.NewHash("facecafe")

	_, lruSz, _, _, err := indexStore.Put(key1, entry1)
	require.Equal(t, int64(0), lruSz)
	require.NoError(t, err)
	_, lruSz, _, _, err = indexStore.Put(key2, entry2)
	require.Equal(t, int64(20), lruSz)
	require.NoError(t, err)

	require.Equal(t, int64(2), indexStore.LocalCount())

	lru, err := indexStore.ReadLRU()
	require.NoError(t, err)
	wantKeys := []entities.Hash{key2}
	var gotKeys []entities.Hash
	for _, kt := range lru {
		gotKeys = append(gotKeys, kt.Key)
	}
	require.Equal(t, wantKeys, gotKeys)

	victims, sz, lruSz, err := indexStore.Evict()
	require.NoError(t, err)
	require.Equal(t, evictBatchSz, len(victims))
	require.Equal(t, int64(10), sz)
	require.Equal(t, int64(0), lruSz)
	require.Equal(t, int64(1), indexStore.LocalCount())
	entry2.Local = false
	require.Equal(t, entry2, victims[0].IndexEntry)

	lru, err = indexStore.ReadLRU()
	require.NoError(t, err)
	wantKeys = []entities.Hash{}
	gotKeys = []entities.Hash{}
	for _, kt := range lru {
		gotKeys = append(gotKeys, kt.Key)
	}
	require.Equal(t, wantKeys, gotKeys)
}

func TestBadgerIndexStoreInMemoryFields(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    false,
		Size:      10,
	}
	entry2 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      20,
	}
	key1 := entities.NewHash("deadbeef")
	key2 := entities.NewHash("facecafe")

	// Initial state
	require.Equal(t, int64(0), indexStore.TotalSize())
	require.Equal(t, int64(0), indexStore.LocalCount())
	require.Equal(t, int64(0), indexStore.LRUSize())
	require.Equal(t, int64(0), indexStore.IndexCount())

	// Put entry1 (Local, not Remote)
	_, _, _, _, err := indexStore.Put(key1, entry1)
	require.NoError(t, err)

	require.Equal(t, int64(10), indexStore.TotalSize())
	require.Equal(t, int64(1), indexStore.LocalCount())
	require.Equal(t, int64(0), indexStore.LRUSize())
	require.Equal(t, int64(1), indexStore.IndexCount())

	// Put entry2 (Local, Remote)
	_, _, _, _, err = indexStore.Put(key2, entry2)
	require.NoError(t, err)

	require.Equal(t, int64(30), indexStore.TotalSize())
	require.Equal(t, int64(2), indexStore.LocalCount())
	require.Equal(t, int64(20), indexStore.LRUSize())
	require.Equal(t, int64(2), indexStore.IndexCount())

	// Check timestamps
	shard1 := shardForHash(key1)
	shard2 := shardForHash(key2)

	// key1 is not remote, so it shouldn't have a timestamp
	require.Zero(t, indexStore.timestamps[shard1][key1])

	// key2 is remote, so it should have a timestamp
	require.NotZero(t, indexStore.timestamps[shard2][key2])

	// Delete key1
	_, _, _, err = indexStore.Delete(key1)
	require.NoError(t, err)

	require.Equal(t, int64(20), indexStore.TotalSize())
	require.Equal(t, int64(1), indexStore.LocalCount())
	require.Equal(t, int64(20), indexStore.LRUSize())
	require.Equal(t, int64(1), indexStore.IndexCount())
	require.Zero(t, indexStore.timestamps[shard1][key1])

	// Delete key2
	_, _, _, err = indexStore.Delete(key2)
	require.NoError(t, err)

	require.Equal(t, int64(0), indexStore.TotalSize())
	require.Equal(t, int64(0), indexStore.LocalCount())
	require.Equal(t, int64(0), indexStore.LRUSize())
	require.Equal(t, int64(0), indexStore.IndexCount())
	require.Zero(t, indexStore.timestamps[shard2][key2])
}

func TestBadgerIndexStoreRestoreFields(t *testing.T) {
	storeDir := t.TempDir()

	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    false,
		Size:      10,
	}
	entry2 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      20,
	}
	key1 := entities.NewHash("deadbeef")
	key2 := entities.NewHash("facecafe")

	var timestamp2 int64

	// Step 1: Create and populate the first store
	{
		store := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)
		require.NoError(t, store.Open())

		_, _, _, _, err := store.Put(key1, entry1)
		require.NoError(t, err)

		_, _, _, _, err = store.Put(key2, entry2)
		require.NoError(t, err)

		// Capture timestamp for key2
		shard2 := shardForHash(key2)
		timestamp2 = store.timestamps[shard2][key2]
		require.NotZero(t, timestamp2)

		require.NoError(t, store.Close())
	}

	// Step 2: Create a new store instance pointing to the same directory
	{
		store := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)
		require.NoError(t, store.Open())
		defer func() {
			require.NoError(t, store.Close())
		}()

		// Check fields
		require.Equal(t, int64(30), store.TotalSize())
		require.Equal(t, int64(2), store.LocalCount())
		require.Equal(t, int64(20), store.LRUSize())
		require.Equal(t, int64(2), store.IndexCount())

		// Check timestamps
		shard1 := shardForHash(key1)
		shard2 := shardForHash(key2)

		require.Zero(t, store.timestamps[shard1][key1])
		require.Equal(t, timestamp2, store.timestamps[shard2][key2])
	}
}

func TestBadgerIndexStoreRestoreWithTTLEviction(t *testing.T) {
	storeDir := t.TempDir()
	evictBatchSz := 1
	indexStore := NewBadgerIndexStore(storeDir, nil, uint(evictBatchSz), true)

	require.NoError(t, indexStore.Open())

	entry := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      20,
	}
	key := entities.NewHash("facecafe")

	_, _, _, _, err := indexStore.Put(key, entry)
	require.NoError(t, err)

	require.Equal(t, int64(20), indexStore.TotalSize())
	require.Equal(t, int64(1), indexStore.LocalCount())
	require.Equal(t, int64(20), indexStore.LRUSize())
	require.Equal(t, int64(1), indexStore.IndexCount())

	// Evict the entry. It should be set with TTL and marked non-local.
	victims, sz, lruSz, err := indexStore.Evict()
	require.NoError(t, err)
	require.Equal(t, 1, len(victims))
	require.Equal(t, int64(0), sz)
	require.Equal(t, int64(0), lruSz)
	require.Equal(t, int64(0), indexStore.TotalSize())
	require.Equal(t, int64(0), indexStore.LocalCount())
	require.Equal(t, int64(0), indexStore.LRUSize())
	require.Equal(t, int64(0), indexStore.IndexCount())

	require.NoError(t, indexStore.Close())

	// Re-open the store before TTL expires
	indexStore = NewBadgerIndexStore(storeDir, nil, uint(evictBatchSz), true)
	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	// Check counts on restart
	require.Equal(t, int64(0), indexStore.TotalSize())
	require.Equal(t, int64(0), indexStore.LocalCount())
	require.Equal(t, int64(0), indexStore.LRUSize())
	require.Equal(t, int64(0), indexStore.IndexCount(), "IndexCount should still be 0 on restart")
}

func TestBadgerIndexStorePutMany(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	key1 := entities.NewHash("deadbeef01")
	entry1 := &IndexEntry{
		EntryType: EntryTypeBlob,
		Loose:     true,
		Local:     true,
		Remote:    false,
		Size:      100,
	}

	key2 := entities.NewHash("deadbeef02")
	entry2 := &IndexEntry{
		EntryType: EntryTypeTree,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      200,
	}

	key3 := entities.NewHash("deadbeef03")
	entry3 := &IndexEntry{
		EntryType: EntryTypeObject,
		Loose:     true,
		Local:     true,
		Remote:    true,
		Size:      300,
	}

	entries := []*IndexKeyEntry{
		{Key: key1, IndexEntry: entry1},
		{Key: key2, IndexEntry: entry2},
		{Key: key3, IndexEntry: entry3},
	}

	newSize, newLRUSize, err := indexStore.PutMany(entries)
	require.NoError(t, err)
	require.Equal(t, int64(600), newSize)
	require.Equal(t, int64(500), newLRUSize) // key2 (200) + key3 (300), key1 is not remote

	require.Equal(t, int64(600), indexStore.TotalSize())
	require.Equal(t, int64(500), indexStore.LRUSize())
	require.Equal(t, int64(3), indexStore.LocalCount())
	require.Equal(t, int64(3), indexStore.IndexCount())

	// Read all entries and verify
	all, err := indexStore.ReadAll()
	require.NoError(t, err)
	require.Equal(t, 3, len(all))

	// Verify LRU list only contains key2 and key3
	lru, err := indexStore.ReadLRU()
	require.NoError(t, err)
	require.Equal(t, 2, len(lru))
	var lruKeys []entities.Hash
	for _, kt := range lru {
		lruKeys = append(lruKeys, kt.Key)
	}
	sortHashSlice(lruKeys)
	wantLRU := []entities.Hash{key2, key3}
	sortHashSlice(wantLRU)
	require.Equal(t, wantLRU, lruKeys)
}

func TestBadgerIndexStorePutManyDeduplicateAndMerge(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	key1 := entities.NewHash("deadbeef01")
	entry1a := &IndexEntry{
		EntryType: EntryTypeTree,
		Local:     true,
		Remote:    false,
		Offline:   false,
		Size:      100,
	}
	entry1b := &IndexEntry{
		EntryType: EntryTypeTree,
		Local:     true,
		Remote:    true,
		Offline:   false,
		Size:      100,
	}

	// Batch contains duplicate key1 with first Remote=false and second Remote=true
	entries := []*IndexKeyEntry{
		{Key: key1, IndexEntry: entry1a},
		{Key: key1, IndexEntry: entry1b},
	}

	newSize, newLRUSize, err := indexStore.PutMany(entries)
	require.NoError(t, err)
	require.Equal(t, int64(100), newSize)
	require.Equal(t, int64(100), newLRUSize) // merged Remote=true
	require.Equal(t, int64(1), indexStore.IndexCount())
	require.Equal(t, int64(1), indexStore.LocalCount())

	got := indexStore.Get(key1)
	require.NotNil(t, got)
	require.True(t, got.Remote)

	// Now update with Remote=false in a new PutMany, Remote state should persist (merged)
	entry1c := &IndexEntry{
		EntryType: EntryTypeTree,
		Local:     true,
		Remote:    false,
		Offline:   true,
		Size:      150,
	}
	newSize, newLRUSize, err = indexStore.PutMany([]*IndexKeyEntry{{Key: key1, IndexEntry: entry1c}})
	require.NoError(t, err)
	require.Equal(t, int64(150), newSize)
	require.Equal(t, int64(150), newLRUSize)
	require.Equal(t, int64(1), indexStore.IndexCount())

	got = indexStore.Get(key1)
	require.NotNil(t, got)
	require.True(t, got.Remote, "Remote state must persist across PutMany merge")
	require.True(t, got.Offline, "Offline state must merge")
	require.Equal(t, uint64(150), got.Size)
}

func TestBadgerIndexStorePutManyEmptyAndNil(t *testing.T) {
	storeDir := t.TempDir()
	indexStore := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)

	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	// nil slice
	sz, lruSz, err := indexStore.PutMany(nil)
	require.NoError(t, err)
	require.Equal(t, int64(0), sz)
	require.Equal(t, int64(0), lruSz)

	// empty slice
	sz, lruSz, err = indexStore.PutMany([]*IndexKeyEntry{})
	require.NoError(t, err)
	require.Equal(t, int64(0), sz)
	require.Equal(t, int64(0), lruSz)

	// slice with nil entry
	sz, lruSz, err = indexStore.PutMany([]*IndexKeyEntry{nil, {Key: entities.NewHash("deadbeef"), IndexEntry: nil}})
	require.NoError(t, err)
	require.Equal(t, int64(0), sz)
	require.Equal(t, int64(0), lruSz)
}

func TestBadgerIndexStorePutManyRestore(t *testing.T) {
	storeDir := t.TempDir()

	key1 := entities.NewHash("deadbeef01")
	entry1 := &IndexEntry{
		EntryType: EntryTypeBlob,
		Local:     true,
		Remote:    false,
		Size:      100,
	}

	key2 := entities.NewHash("deadbeef02")
	entry2 := &IndexEntry{
		EntryType: EntryTypeTree,
		Local:     true,
		Remote:    true,
		Size:      200,
	}

	// Step 1: PutMany and close
	{
		store := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)
		require.NoError(t, store.Open())

		_, _, err := store.PutMany([]*IndexKeyEntry{
			{Key: key1, IndexEntry: entry1},
			{Key: key2, IndexEntry: entry2},
		})
		require.NoError(t, err)
		require.NoError(t, store.Close())
	}

	// Step 2: Re-open and verify derived fields
	{
		store := NewBadgerIndexStore(storeDir, nil, MaxEvictBatchSize, true)
		require.NoError(t, store.Open())
		defer func() {
			require.NoError(t, store.Close())
		}()

		require.Equal(t, int64(300), store.TotalSize())
		require.Equal(t, int64(200), store.LRUSize())
		require.Equal(t, int64(2), store.LocalCount())
		require.Equal(t, int64(2), store.IndexCount())

		lru, err := store.ReadLRU()
		require.NoError(t, err)
		require.Equal(t, 1, len(lru))
		require.Equal(t, key2, lru[0].Key)
	}
}

func TestBadgerIndexPutManyEvictionThreshold(t *testing.T) {
	storeDir := t.TempDir()
	evictBatchSz := 2
	indexStore := NewBadgerIndexStore(storeDir, nil, uint(evictBatchSz), true)

	cacheDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	cache, err := localcache.NewCache(cacheDir, localcache.BypassCompatCheckOpt(), localcache.ExclusiveLockOpt())
	require.NoError(t, err)

	opts := &IndexOptions{
		IndexStore:     indexStore,
		Cache:          cache,
		EvictThreshold: 250, // threshold is 250 bytes
	}

	idx, err := NewIndex(opts)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, idx.Close())
	}()

	key1 := entities.NewHash("deadbeef01")
	entry1 := &IndexEntry{
		EntryType: EntryTypeObject,
		Local:     true,
		Remote:    true,
		Size:      100,
	}
	key2 := entities.NewHash("deadbeef02")
	entry2 := &IndexEntry{
		EntryType: EntryTypeObject,
		Local:     true,
		Remote:    true,
		Size:      100,
	}
	key3 := entities.NewHash("deadbeef03")
	entry3 := &IndexEntry{
		EntryType: EntryTypeObject,
		Local:     true,
		Remote:    true,
		Size:      100,
	}

	// PutMany 300 bytes total (exceeds threshold 250)
	_, _, err = idx.PutMany([]*IndexKeyEntry{
		{Key: key1, IndexEntry: entry1},
		{Key: key2, IndexEntry: entry2},
		{Key: key3, IndexEntry: entry3},
	})
	require.NoError(t, err)

	// Since eviction triggers when exceeding threshold, evictions should occur
	require.Eventually(t, func() bool {
		return idx.EvictCount() >= 1
	}, 3*time.Second, 50*time.Millisecond)
}

func TestBadgerRefsStore(t *testing.T) {
	storeDir := t.TempDir()
	refsStore := NewBadgerRefsStore(storeDir, nil)

	require.NoError(t, refsStore.Open())

	h1 := entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	h2 := entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	h3 := entities.NewHash("cccccccccccccccccccccccccccccccccccccccc")

	// Put refs (including chained update on ws2 within a single batch: ZeroHash -> h1 -> h2)
	require.NoError(t, refsStore.Put("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: entities.ZeroHash, Desired: h1},
		{Ref: "refs/abfs/ws/user/alice/ws2", Current: entities.ZeroHash, Desired: h1},
		{Ref: "refs/abfs/ws/user/alice/ws2", Current: h1, Desired: h2},
	}))
	require.NoError(t, refsStore.Put("server1", "project2", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/bob/ws3", Current: entities.ZeroHash, Desired: h3},
	}))

	// Unchained duplicate in a single batch fails with ErrRefMismatch
	var batchMismatchErr *entities.ErrRefMismatch
	require.ErrorAs(t, refsStore.Put("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws4", Current: entities.ZeroHash, Desired: h1},
		{Ref: "refs/abfs/ws/user/alice/ws4", Current: entities.ZeroHash, Desired: h2},
	}), &batchMismatchErr)

	// Append chained local update: ws1 stores [ZeroHash, h1, h2] when Current == h1
	require.NoError(t, refsStore.Put("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: h1, Desired: h2},
	}))

	// Idempotent retry of the latest transition (h1 -> h2) succeeds
	require.NoError(t, refsStore.Put("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: h1, Desired: h2},
	}))

	// Mismatched local updates on pending ref (stale ZeroHash or wrong desired) should return ErrRefMismatch
	var mismatchErr *entities.ErrRefMismatch
	require.ErrorAs(t, refsStore.Put("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: entities.ZeroHash, Desired: h3},
	}), &mismatchErr)
	require.ErrorAs(t, refsStore.Put("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: h1, Desired: h3},
	}), &mismatchErr)

	// Get refs (returns latest desired hash in each chain)
	hashes, found, err := refsStore.Get("server1", "project1", []string{
		"refs/abfs/ws/user/alice/ws1",
		"refs/abfs/ws/user/alice/ws2",
		"refs/abfs/ws/user/alice/nonexistent",
	})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{h2, h2, {}}, hashes)
	require.Equal(t, []bool{true, true, false}, found)

	// Search refs
	searchResults, err := refsStore.Search("server1", "project1", "refs/abfs/ws/user/alice", 0)
	require.NoError(t, err)
	require.Len(t, searchResults, 2)

	// Cross-project search (empty project)
	allSearchResults, err := refsStore.Search("server1", "", "refs/abfs/ws/user", 0)
	require.NoError(t, err)
	require.Len(t, allSearchResults, 3)

	// AllPending returns each uncollapsed transition in order (2 for ws1, 2 for ws2, 1 for ws3)
	pending, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Len(t, pending, 5)

	// Close and reopen to verify persistence
	require.NoError(t, refsStore.Close())
	refsStore = NewBadgerRefsStore(storeDir, nil)
	require.NoError(t, refsStore.Open())
	defer func() {
		require.NoError(t, refsStore.Close())
	}()

	pendingAfterReopen, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Len(t, pendingAfterReopen, 5)

	hashesAfterReopen, foundAfterReopen, err := refsStore.Get("server1", "project1", []string{"refs/abfs/ws/user/alice/ws1"})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{h2}, hashesAfterReopen)
	require.Equal(t, []bool{true}, foundAfterReopen)

	// Partial Delete: completing ZeroHash -> h1 advances ws1 to [h1, h2].
	require.NoError(t, refsStore.Delete("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: entities.ZeroHash, Desired: h1},
	}))
	pendingAfterPartial, err := refsStore.AllPending()
	require.NoError(t, err)
	var ws1Pending []PendingRef
	for _, p := range pendingAfterPartial {
		if p.Ref == "refs/abfs/ws/user/alice/ws1" {
			ws1Pending = append(ws1Pending, p)
		}
	}
	require.Equal(t, []PendingRef{{
		Server:  "server1",
		Project: "project1",
		Ref:     "refs/abfs/ws/user/alice/ws1",
		Current: h1,
		Desired: h2,
	}}, ws1Pending)

	// Delete final transition removes ws1 completely.
	require.NoError(t, refsStore.Delete("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws1", Current: h1, Desired: h2},
	}))

	hashesAfterDelete, foundAfterDelete, err := refsStore.Get("server1", "project1", []string{"refs/abfs/ws/user/alice/ws1"})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{{}}, hashesAfterDelete)
	require.Equal(t, []bool{false}, foundAfterDelete)

	pendingAfterDelete, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Len(t, pendingAfterDelete, 3)

	// CoalescePending collapses ws2 ([ZeroHash, h1, h2] -> [ZeroHash, h2]) in place.
	coalesced, err := refsStore.CoalescePending()
	require.NoError(t, err)
	require.Len(t, coalesced, 2)
	for _, p := range coalesced {
		if p.Ref == "refs/abfs/ws/user/alice/ws2" {
			require.Equal(t, entities.ZeroHash, p.Current)
			require.Equal(t, h2, p.Desired)
		}
	}
	// AllPending now reflects the collapsed single transition for ws2.
	pendingAfterCoalesce, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Len(t, pendingAfterCoalesce, 2)

	// Discard ref on remote conflict
	require.NoError(t, refsStore.Discard("server1", "project2", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/bob/ws3", Current: entities.ZeroHash, Desired: h3},
	}))
	pendingAfterDiscard, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Len(t, pendingAfterDiscard, 1)

	// Deleting the coalesced transition removes ws2.
	require.NoError(t, refsStore.Delete("server1", "project1", []entities.RefXchg{
		{Ref: "refs/abfs/ws/user/alice/ws2", Current: entities.ZeroHash, Desired: h2},
	}))
	pendingFinal, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Empty(t, pendingFinal)
}

func TestBadgerRefsStoreChainDiscardAndOutOfOrderDelete(t *testing.T) {
	storeDir := t.TempDir()
	refsStore := NewBadgerRefsStore(storeDir, nil)
	require.NoError(t, refsStore.Open())
	defer func() {
		require.NoError(t, refsStore.Close())
	}()

	h1 := entities.NewHash("1111111111111111111111111111111111111111")
	h2 := entities.NewHash("2222222222222222222222222222222222222222")
	h3 := entities.NewHash("3333333333333333333333333333333333333333")
	const ref = "refs/abfs/ws/user/alice/chain"

	// 1. Tail discard preserves earlier in-flight updates.
	require.NoError(t, refsStore.Put("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: entities.ZeroHash, Desired: h1},
		{Ref: ref, Current: h1, Desired: h2},
		{Ref: ref, Current: h2, Desired: h3},
	}))
	require.NoError(t, refsStore.Discard("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: h1, Desired: h2},
	}))
	// Middle discard (h1 -> h2) drops h1 -> h2 and h2 -> h3, preserving ZeroHash -> h1.
	pending, err := refsStore.AllPending()
	require.NoError(t, err)
	require.Equal(t, []PendingRef{{
		Server: "srv", Project: "prj", Ref: ref, Current: entities.ZeroHash, Desired: h1,
	}}, pending)
	hashes, found, err := refsStore.Get("srv", "prj", []string{ref})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{h1}, hashes)
	require.Equal(t, []bool{true}, found)

	// 2. Stale discard for an unrelated transition is ignored.
	require.NoError(t, refsStore.Discard("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: h2, Desired: h3},
	}))
	pending, err = refsStore.AllPending()
	require.NoError(t, err)
	require.Len(t, pending, 1)

	// 3. Head discard drops the head and any chained successors.
	require.NoError(t, refsStore.Put("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: h1, Desired: h2},
	}))
	require.NoError(t, refsStore.Discard("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: entities.ZeroHash, Desired: h1},
	}))
	pending, err = refsStore.AllPending()
	require.NoError(t, err)
	require.Empty(t, pending)

	// 4. Out-of-order Delete for a later transition clears earlier confirmed steps.
	require.NoError(t, refsStore.Put("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: entities.ZeroHash, Desired: h1},
		{Ref: ref, Current: h1, Desired: h2},
	}))
	require.NoError(t, refsStore.Delete("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: h1, Desired: h2},
	}))
	pending, err = refsStore.AllPending()
	require.NoError(t, err)
	require.Empty(t, pending)
	// Late Delete for ZeroHash -> h1 is a no-op.
	require.NoError(t, refsStore.Delete("srv", "prj", []entities.RefXchg{
		{Ref: ref, Current: entities.ZeroHash, Desired: h1},
	}))
}

func TestBadgerRefsStoreConcurrentChainUpdates(t *testing.T) {
	storeDir := t.TempDir()
	refsStore := NewBadgerRefsStore(storeDir, nil)
	require.NoError(t, refsStore.Open())
	defer func() {
		require.NoError(t, refsStore.Close())
	}()

	h1 := entities.NewHash("1111111111111111111111111111111111111111")
	h2 := entities.NewHash("2222222222222222222222222222222222222222")
	const ref = "refs/abfs/ws/user/alice/concurrent"

	// Exercise concurrent Discard/Discard, Delete/Discard, and Delete/Delete on the same ref key
	// alongside lockless readers to ensure badger.ErrConflict cannot drop a cleanup.
	for i := range 50 {
		require.NoError(t, refsStore.Put("srv", "prj", []entities.RefXchg{
			{Ref: ref, Current: entities.ZeroHash, Desired: h1},
			{Ref: ref, Current: h1, Desired: h2},
		}))

		start := make(chan struct{})
		errCh := make(chan error, 3)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			if i%3 == 0 {
				errCh <- refsStore.Discard("srv", "prj", []entities.RefXchg{{Ref: ref, Current: entities.ZeroHash, Desired: h1}})
			} else {
				errCh <- refsStore.Delete("srv", "prj", []entities.RefXchg{{Ref: ref, Current: entities.ZeroHash, Desired: h1}})
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if i%3 == 2 {
				errCh <- refsStore.Delete("srv", "prj", []entities.RefXchg{{Ref: ref, Current: h1, Desired: h2}})
			} else {
				errCh <- refsStore.Discard("srv", "prj", []entities.RefXchg{{Ref: ref, Current: h1, Desired: h2}})
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _, err := refsStore.Get("srv", "prj", []string{ref})
			errCh <- err
		}()
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err, "iter %d", i)
		}

		pending, err := refsStore.AllPending()
		require.NoError(t, err)
		require.Empty(t, pending, "iter %d: chain entry left behind after concurrent cleanup", i)
	}
}
