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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/store/localcache"
)

func hashOf(s string) entities.Hash {
	return entities.Hash(sha1.Sum([]byte(s)))
}

func TestBackgroundEvictionThreshold(t *testing.T) {
	tmpDir := t.TempDir()
	indexDir := t.TempDir()

	cache, err := localcache.NewCache(tmpDir, localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
	require.NoError(t, err)

	indexStore := NewBadgerIndexStore(indexDir, nil, MaxEvictBatchSize, true)
	const threshold = 1000 // 1000 bytes threshold
	bgTrigger := int64(float64(threshold) * evictBackgroundTrigger)
	targetSize := int64(float64(threshold) * (1.0 - evictHeadroom))

	idx, err := NewIndex(&IndexOptions{
		IndexStore:     indexStore,
		Cache:          cache,
		EvictThreshold: threshold,
	})
	require.NoError(t, err)

	ctx := context.Background()

	// 1. Add objects up to bgTrigger threshold
	const itemSize = 100
	numItemsAtTrigger := int(bgTrigger / itemSize)
	for i := 0; i < numItemsAtTrigger; i++ {
		h := hashOf(fmt.Sprintf("obj-%d", i))
		data := bytes.Repeat([]byte{byte(i)}, itemSize)
		require.NoError(t, cache.WriteBlob(ctx, h, bytes.NewReader(data)))

		_, _, _, _, err := idx.Put(h, &IndexEntry{
			EntryType: EntryTypeBlob,
			Local:     true,
			Remote:    true,
			Size:      itemSize,
		})
		require.NoError(t, err)
	}

	require.Equal(t, int64(numItemsAtTrigger*itemSize), indexStore.LRUSize())
	require.Equal(t, int64(0), idx.EvictCount())

	// 2. Add an additional object to exceed bgTrigger
	hTrigger := hashOf("obj-trigger")
	dataTrigger := bytes.Repeat([]byte{0xff}, itemSize)
	require.NoError(t, cache.WriteBlob(ctx, hTrigger, bytes.NewReader(dataTrigger)))

	_, _, _, _, err = idx.Put(hTrigger, &IndexEntry{
		EntryType: EntryTypeBlob,
		Local:     true,
		Remote:    true,
		Size:      itemSize,
	})
	require.NoError(t, err)

	// Wait for background eviction to complete (target <= targetSize)
	require.Eventually(t, func() bool {
		return indexStore.LRUSize() <= targetSize && idx.EvictCount() > 0
	}, 3*time.Second, 50*time.Millisecond)

	// 3. Add multiple items quickly to trigger subsequent background eviction
	for i := 10; i < 15; i++ {
		h := hashOf(fmt.Sprintf("burst-obj-%d", i))
		data := bytes.Repeat([]byte{byte(i)}, itemSize)
		require.NoError(t, cache.WriteBlob(ctx, h, bytes.NewReader(data)))

		_, _, _, _, err := idx.Put(h, &IndexEntry{
			EntryType: EntryTypeBlob,
			Local:     true,
			Remote:    true,
			Size:      itemSize,
		})
		require.NoError(t, err)
	}

	// Background eviction guarantees size drops to <= targetSize
	require.Eventually(t, func() bool {
		return indexStore.LRUSize() <= targetSize
	}, 3*time.Second, 50*time.Millisecond)
}

func TestBackgroundEvictionThresholdPutMany(t *testing.T) {
	tmpDir := t.TempDir()
	indexDir := t.TempDir()

	cache, err := localcache.NewCache(tmpDir, localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
	require.NoError(t, err)

	indexStore := NewBadgerIndexStore(indexDir, nil, MaxEvictBatchSize, true)
	const threshold = 1000 // 1000 bytes threshold
	bgTrigger := int64(float64(threshold) * evictBackgroundTrigger)
	targetSize := int64(float64(threshold) * (1.0 - evictHeadroom))

	idx, err := NewIndex(&IndexOptions{
		IndexStore:     indexStore,
		Cache:          cache,
		EvictThreshold: threshold,
	})
	require.NoError(t, err)

	ctx := context.Background()

	// 1. Add objects using PutMany to exceed bgTrigger
	const itemSize = 100
	numItems := int(bgTrigger/itemSize) + 2
	var entries []*IndexKeyEntry
	for i := 0; i < numItems; i++ {
		h := hashOf(fmt.Sprintf("putmany-obj-%d", i))
		data := bytes.Repeat([]byte{byte(i)}, itemSize)
		require.NoError(t, cache.WriteBlob(ctx, h, bytes.NewReader(data)))

		entries = append(entries, &IndexKeyEntry{
			Key: h,
			IndexEntry: &IndexEntry{
				EntryType: EntryTypeBlob,
				Local:     true,
				Remote:    true,
				Size:      itemSize,
			},
		})
	}

	_, _, err = idx.PutMany(entries)
	require.NoError(t, err)

	// Wait for background eviction to complete
	require.Eventually(t, func() bool {
		return indexStore.LRUSize() <= targetSize && idx.EvictCount() > 0
	}, 3*time.Second, 50*time.Millisecond)
}

func TestIndexReqQueue(t *testing.T) {
	q := NewIndexReqQueue()

	h1 := hashOf("h1")
	h2 := hashOf("h2")

	q.Push(IndexReq{Hash: h1, EntryType: EntryTypeBlob})
	q.Push(IndexReq{Hash: h2, EntryType: EntryTypeTree})

	req1, ok := q.Pop()
	require.True(t, ok)
	require.Equal(t, h1, req1.Hash)
	require.Equal(t, EntryTypeBlob, req1.EntryType)

	q.Close()

	// Can still pop remaining item after close
	req2, ok := q.Pop()
	require.True(t, ok)
	require.Equal(t, h2, req2.Hash)
	require.Equal(t, EntryTypeTree, req2.EntryType)

	// Queue is now empty and closed
	_, ok = q.Pop()
	require.False(t, ok)
}

func TestNewObjectReqQueue(t *testing.T) {
	q := NewNewObjectReqQueue()

	h1 := hashOf("new-h1")
	h2 := hashOf("new-h2")

	q.Push(NewObjectReq{Hash: h1})
	q.Push(NewObjectReq{Hash: h1}) // Duplicate should be dropped
	q.Push(NewObjectReq{Hash: h2})
	require.Equal(t, 2, q.Len())

	req1, ok := q.Pop()
	require.True(t, ok)
	require.Equal(t, h1, req1.Hash)

	q.Close()

	// Drain remaining
	req2, ok := q.Pop()
	require.True(t, ok)
	require.Equal(t, h2, req2.Hash)

	_, ok = q.Pop()
	require.False(t, ok)
}

func TestNotifyUseAggregator(t *testing.T) {
	agg := NewNotifyUseAggregator()

	require.Nil(t, agg.Flush())

	h1 := hashOf("use-h1")
	h2 := hashOf("use-h2")

	agg.Add(h1)
	agg.Add(h2)
	agg.Add(h1) // duplicate touch

	flushed := agg.Flush()
	require.Len(t, flushed, 2)
	require.Contains(t, flushed, h1)
	require.Contains(t, flushed, h2)

	// Second flush is empty
	require.Nil(t, agg.Flush())
}

func TestPendingAddTracker(t *testing.T) {
	tracker := NewPendingAddTracker()

	h1 := hashOf("h1")
	h2 := hashOf("h2")

	require.False(t, tracker.Has(h1))
	require.False(t, tracker.Has(h2))

	// Single add
	tracker.Add(h1)
	require.True(t, tracker.Has(h1))
	require.False(t, tracker.Has(h2))

	// Duplicate add (ref counting)
	tracker.Add(h1)
	require.True(t, tracker.Has(h1))

	// First remove leaves count at 1
	tracker.Remove(h1)
	require.True(t, tracker.Has(h1))

	// Second remove deletes the entry
	tracker.Remove(h1)
	require.False(t, tracker.Has(h1))

	// Redundant remove doesn't panic
	tracker.Remove(h1)
	require.False(t, tracker.Has(h1))
}

func TestRecentEvictionLog(t *testing.T) {
	tmpDir := t.TempDir()
	logDir := t.TempDir()
	indexDir := t.TempDir()

	cache, err := localcache.NewCache(tmpDir, localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
	require.NoError(t, err)

	indexStore := NewBadgerIndexStore(indexDir, nil, MaxEvictBatchSize, true)
	const threshold = 1000 // 1000 bytes threshold
	bgTrigger := int64(float64(threshold) * evictBackgroundTrigger)

	idx, err := NewIndex(&IndexOptions{
		IndexStore:     indexStore,
		Cache:          cache,
		EvictThreshold: threshold,
		LogDir:         logDir,
	})
	require.NoError(t, err)

	ctx := context.Background()

	// 1. Add objects to exceed the background eviction trigger threshold
	const itemSize = 100
	numItems := int(bgTrigger/itemSize) + 1
	for i := 0; i < numItems; i++ {
		h := hashOf(fmt.Sprintf("log-test-obj-%d", i))
		data := bytes.Repeat([]byte{byte(i)}, itemSize)
		require.NoError(t, cache.WriteBlob(ctx, h, bytes.NewReader(data)))

		_, _, _, _, err := idx.Put(h, &IndexEntry{
			EntryType: EntryTypeBlob,
			Local:     true,
			Remote:    true,
			Size:      itemSize,
		})
		require.NoError(t, err)
	}

	// 2. Wait for background eviction to run and complete
	require.Eventually(t, func() bool {
		return idx.EvictCount() > 0
	}, 3*time.Second, 50*time.Millisecond)

	// 3. Verify that recent_eviction.log exists in logDir
	evictLogPath := filepath.Join(logDir, "recent_eviction.log")
	require.Eventually(t, func() bool {
		_, err := os.Stat(evictLogPath)
		return err == nil
	}, 3*time.Second, 50*time.Millisecond)

	content, err := os.ReadFile(evictLogPath)
	require.NoError(t, err)
	logStr := string(content)

	require.Contains(t, logStr, "# Eviction Run Summary")
	require.Contains(t, logStr, "Start: ")
	require.Contains(t, logStr, "End: ")
	require.Contains(t, logStr, "Duration: ")
	require.Contains(t, logStr, "StartingLRUSize: ")
	require.Contains(t, logStr, "EndingLRUSize: ")
	require.Contains(t, logStr, "TotalEvicted: ")
	require.Contains(t, logStr, "# Format: <hash> <type> <size_bytes>")
	require.Contains(t, logStr, "blob 100")
}

func TestKeepAliveManyAndSweep(t *testing.T) {
	tmpDir := t.TempDir()
	indexDir := t.TempDir()

	cache, err := localcache.NewCache(tmpDir, localcache.CreateIfNotExistOpt(), localcache.BypassCompatCheckOpt())
	require.NoError(t, err)

	indexStore := NewBadgerIndexStore(indexDir, nil, MaxEvictBatchSize, true)
	idx, err := NewIndex(&IndexOptions{
		IndexStore:     indexStore,
		Cache:          cache,
		EvictThreshold: 10 * 1024 * 1024,
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, idx.Close())
	}()

	ctx := context.Background()
	oldTime := time.Now().Add(-2 * time.Hour)

	// 1. Stale local-only blob (should be swept)
	hStaleBlob := hashOf("stale-local-blob")
	require.NoError(t, cache.WriteBlob(ctx, hStaleBlob, bytes.NewReader([]byte("stale-blob"))))
	_, _, _, _, err = idx.Put(hStaleBlob, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        false,
		Size:          10,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// 2. Stale local-only tree (should be swept)
	hStaleTree := hashOf("stale-local-tree")
	require.NoError(t, cache.PutTree(ctx, hStaleTree, []byte("stale-tree"), entities.TreeMeta{}))
	_, _, _, _, err = idx.Put(hStaleTree, &IndexEntry{
		EntryType:     EntryTypeTree,
		Local:         true,
		Remote:        false,
		Size:          10,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// 3. Kept-alive local-only blob (should NOT be swept)
	hAliveBlob := hashOf("alive-local-blob")
	require.NoError(t, cache.WriteBlob(ctx, hAliveBlob, bytes.NewReader([]byte("alive-blob"))))
	_, _, _, _, err = idx.Put(hAliveBlob, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        false,
		Size:          10,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// 4. Kept-alive local-only tree (should NOT be swept)
	hAliveTree := hashOf("alive-local-tree")
	require.NoError(t, cache.PutTree(ctx, hAliveTree, []byte("alive-tree"), entities.TreeMeta{}))
	_, _, _, _, err = idx.Put(hAliveTree, &IndexEntry{
		EntryType:     EntryTypeTree,
		Local:         true,
		Remote:        false,
		Size:          10,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// 4b. Stale local-only object (e.g. Git commit, should be swept) and kept-alive local-only object (should NOT be swept)
	hStaleObj := hashOf("stale-local-commit")
	require.NoError(t, cache.PutObject(ctx, hStaleObj, []byte("commit 10\x00stale-body")))
	_, _, _, _, err = idx.Put(hStaleObj, &IndexEntry{
		EntryType:     EntryTypeObject,
		Local:         true,
		Remote:        false,
		Size:          20,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	hAliveObj := hashOf("alive-local-commit")
	require.NoError(t, cache.PutObject(ctx, hAliveObj, []byte("commit 10\x00alive-body")))
	_, _, _, _, err = idx.Put(hAliveObj, &IndexEntry{
		EntryType:     EntryTypeObject,
		Local:         true,
		Remote:        false,
		Size:          20,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// 5. Remote blob with old LastAliveTime (should NOT be swept, nor updated by KeepAliveMany)
	hRemoteBlob := hashOf("remote-blob")
	require.NoError(t, cache.WriteBlob(ctx, hRemoteBlob, bytes.NewReader([]byte("remote-blob"))))
	_, _, _, _, err = idx.Put(hRemoteBlob, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        true,
		Size:          11,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// Mark hAliveBlob, hAliveTree, hAliveObj, and hRemoteBlob via KeepAliveMany
	require.NoError(t, idx.KeepAliveMany([]entities.Hash{hAliveBlob, hAliveTree, hAliveObj, hRemoteBlob, hAliveBlob}))

	// Verify hRemoteBlob LastAliveTime was not modified by KeepAliveMany
	remoteEntry := idx.Get(hRemoteBlob)
	require.NotNil(t, remoteEntry)
	require.Equal(t, oldTime.Unix(), remoteEntry.LastAliveTime.Unix())

	// Verify cooldown prevents immediate rewrite on second KeepAliveMany call
	firstAliveTime := idx.Get(hAliveBlob).LastAliveTime
	require.Greater(t, firstAliveTime.Unix(), oldTime.Unix())
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, idx.KeepAliveMany([]entities.Hash{hAliveBlob}))
	require.Equal(t, firstAliveTime.UnixNano(), idx.Get(hAliveBlob).LastAliveTime.UnixNano())

	// Run Sweep with cutoff 1 hour ago
	cutoff := time.Now().Add(-1 * time.Hour).UnixNano()
	deletedCount, err := idx.Sweep(cutoff, nil)
	require.NoError(t, err)
	require.Equal(t, 3, deletedCount)

	// Stale local blob, tree, and object must be removed from both index and localcache
	require.Nil(t, idx.Get(hStaleBlob))
	require.Nil(t, idx.Get(hStaleTree))
	require.Nil(t, idx.Get(hStaleObj))
	_, err = cache.OpenBlob(ctx, hStaleBlob)
	require.True(t, entities.IsNotExist(err))
	_, _, err = cache.GetTree(ctx, hStaleTree)
	require.True(t, entities.IsNotExist(err))
	_, err = cache.GetObject(ctx, hStaleObj)
	require.True(t, entities.IsNotExist(err))

	// Kept-alive local blob/tree/object and remote blob must still exist
	require.NotNil(t, idx.Get(hAliveBlob))
	require.NotNil(t, idx.Get(hAliveTree))
	require.NotNil(t, idx.Get(hAliveObj))
	require.NotNil(t, idx.Get(hRemoteBlob))
}

func TestSweepCandidatesSkipsConcurrentRemoteTransitionAndRefresh(t *testing.T) {
	indexDir := t.TempDir()
	indexStore := NewBadgerIndexStore(indexDir, nil, MaxEvictBatchSize, true)
	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	oldTime := time.Now().Add(-2 * time.Hour)
	hTransitioned := hashOf("transitioned-to-remote")
	hRefreshed := hashOf("refreshed-alive")
	hStale := hashOf("still-stale")

	for _, h := range []entities.Hash{hTransitioned, hRefreshed, hStale} {
		_, _, _, _, err := indexStore.Put(h, &IndexEntry{
			EntryType:     EntryTypeBlob,
			Local:         true,
			Remote:        false,
			Size:          50,
			LastAliveTime: oldTime,
		})
		require.NoError(t, err)
	}

	// Simulate concurrent transition to Remote=true (e.g. dagsync upload completed after ForEach)
	_, _, _, _, err := indexStore.Put(hTransitioned, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        true,
		Size:          50,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// Simulate concurrent KeepAliveMany refresh after ForEach
	require.NoError(t, indexStore.KeepAliveMany([]entities.Hash{hRefreshed}))

	cutoff := time.Now().Add(-1 * time.Hour).UnixNano()
	swept, err := indexStore.SweepCandidates([]entities.Hash{hTransitioned, hRefreshed, hStale}, cutoff)
	require.NoError(t, err)
	require.Len(t, swept, 1)
	require.Equal(t, hStale, swept[0].Key)

	// Verify hTransitioned is still in index and in LRU
	gotTransitioned := indexStore.Get(hTransitioned)
	require.NotNil(t, gotTransitioned)
	require.True(t, gotTransitioned.Remote)
	require.Equal(t, int64(50), indexStore.LRUSize())

	// Verify hRefreshed is still in index
	require.NotNil(t, indexStore.Get(hRefreshed))
	// Verify hStale was deleted
	require.Nil(t, indexStore.Get(hStale))
}

func TestLocalGCCoordinator(t *testing.T) {
	var sweptCycleStarts []time.Time
	coord := newLocalGCCoordinator(func(cycleStart time.Time) error {
		sweptCycleStarts = append(sweptCycleStarts, cycleStart)
		return nil
	})
	coord.leaseTTL = 10 * time.Second
	coord.gcInterval = 10 * time.Minute

	stopCh := make(chan struct{})
	defer close(stopCh)

	ctx := context.Background()

	// 1. Mount 1 acquires lease immediately; Mount 2 queues behind Mount 1
	lease1, err := coord.AcquireLeaseForMount(ctx, "mount-1", stopCh)
	require.NoError(t, err)
	require.NotZero(t, lease1)

	lease2Ch := make(chan uint64, 1)
	go func() {
		l2, err := coord.AcquireLeaseForMount(ctx, "mount-2", stopCh)
		require.NoError(t, err)
		lease2Ch <- l2
	}()

	require.Eventually(t, func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return len(coord.queue) == 1
	}, time.Second, 2*time.Millisecond)

	select {
	case <-lease2Ch:
		t.Fatal("Mount 2 should wait while Mount 1 holds the lease")
	case <-time.After(20 * time.Millisecond):
	}

	// Release Mount 1 lease -> Mount 2 acquires lease immediately
	require.NoError(t, coord.ReleaseLease(lease1))
	var lease2 uint64
	select {
	case lease2 = <-lease2Ch:
		require.NotZero(t, lease2)
	case <-time.After(time.Second):
		t.Fatal("Mount 2 did not acquire lease after Mount 1 released")
	}

	// 2. Test inactivity TTL expiration when Mount 2 does not release.
	// Shorten only lease2's timer so active leases in subsequent steps never flake under CI load.
	coord.mu.Lock()
	if coord.activeLeaseID == lease2 && coord.leaseTimer != nil {
		coord.leaseTimer.Reset(50 * time.Millisecond)
	}
	coord.mu.Unlock()

	lease3Ch := make(chan uint64, 1)
	go func() {
		l3, err := coord.AcquireLeaseForMount(ctx, "mount-1", stopCh)
		require.NoError(t, err)
		lease3Ch <- l3
	}()

	// Wait for lease2 TTL to expire
	var lease3 uint64
	select {
	case lease3 = <-lease3Ch:
		require.NotZero(t, lease3)
	case <-time.After(time.Second):
		t.Fatal("Mount 1 did not acquire lease after Mount 2 lease TTL expired")
	}

	// 3. Test starvation-free SWEEP ordering and safe cycleStartTime propagation
	// Backdate cycleStartTime and mount-1's scan timestamps to simulate a cycle that started 2 hours ago
	coord.mu.Lock()
	simulatedCycleStart := time.Now().Add(-2 * time.Hour)
	coord.cycleStartTime = simulatedCycleStart
	coord.mounts["mount-1"].lastCompletedScanStart = simulatedCycleStart
	coord.mounts["mount-1"].activeScanStart = simulatedCycleStart
	coord.lastSweepTime = time.Now().Add(-1 * time.Hour)
	coord.mu.Unlock()

	// Releasing a stale lease ID must not trigger a sweep or advance the queue
	require.NoError(t, coord.ReleaseLease(lease1))
	coord.mu.Lock()
	require.Equal(t, lease3, coord.activeLeaseID)
	require.Empty(t, sweptCycleStarts)
	coord.mu.Unlock()

	// Enqueue SWEEP while lease3 (mount-1) is active; then enqueue another mount-1 scan behind SWEEP
	sweepErrCh := make(chan error, 1)
	go func() {
		sweepErrCh <- coord.TriggerSweep()
	}()
	require.Eventually(t, func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return coord.sweepQueued
	}, time.Second, 2*time.Millisecond)

	lease4AcquiredAfterSweep := make(chan bool, 1)
	go func() {
		l4, err := coord.AcquireLeaseForMount(ctx, "mount-1", stopCh)
		require.NoError(t, err)
		coord.mu.Lock()
		sweptCount := len(sweptCycleStarts)
		coord.mu.Unlock()
		_ = coord.ReleaseLease(l4)
		lease4AcquiredAfterSweep <- (sweptCount == 1)
	}()

	// Wait for mount-1's second request to enqueue behind SWEEP
	require.Eventually(t, func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return len(coord.queue) == 2
	}, time.Second, 2*time.Millisecond)

	// Releasing lease3 should run SWEEP first, then grant lease4
	require.NoError(t, coord.ReleaseLease(lease3))
	require.NoError(t, <-sweepErrCh)

	select {
	case ranAfterSweep := <-lease4AcquiredAfterSweep:
		require.True(t, ranAfterSweep, "SWEEP must execute before Mount 4 acquires lease")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SWEEP and Mount 4")
	}

	require.Len(t, sweptCycleStarts, 1)
	require.Equal(t, simulatedCycleStart.UnixNano(), sweptCycleStarts[0].UnixNano())

	// Once Mount 4 released its lease without a sweep (since lastSweepTime was just updated),
	// the queue is completely idle and cycleStartTime must be reset to zero.
	coord.mu.Lock()
	require.True(t, coord.cycleStartTime.IsZero(), "cycleStartTime should reset when coordinator becomes idle")
	coord.mu.Unlock()

	// 4. Verify that when gcInterval has elapsed and Mount A holds the lease, unscanned Mount B queuing
	// via AcquireLeaseForMount is placed AHEAD of SWEEP ([Mount_B, SWEEP]), while already-scanned Mount A
	// queuing again after releasing is placed BEHIND SWEEP ([Mount_B, SWEEP, Mount_A]).
	// Unregister mount-1 from Steps 1-3 so only mount-a and mount-b are active in Steps 4 & 5.
	coord.UnregisterMount("mount-1")
	coord.mu.Lock()
	coord.lastSweepTime = time.Now().Add(-1 * time.Hour)
	coord.mu.Unlock()

	leaseA, err := coord.AcquireLeaseForMount(ctx, "mount-a", stopCh)
	require.NoError(t, err)

	leaseBCh := make(chan uint64, 1)
	go func() {
		lB, err := coord.AcquireLeaseForMount(ctx, "mount-b", stopCh)
		require.NoError(t, err)
		leaseBCh <- lB
	}()
	require.Eventually(t, func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return len(coord.queue) == 1
	}, time.Second, 2*time.Millisecond)

	// Releasing leaseA should grant leaseB first and enqueue SWEEP behind leaseB (not run SWEEP before leaseB).
	require.NoError(t, coord.ReleaseLease(leaseA))
	var leaseB uint64
	select {
	case leaseB = <-leaseBCh:
		require.NotZero(t, leaseB)
	case <-time.After(time.Second):
		t.Fatal("Mount B did not acquire lease after Mount A released")
	}
	coord.mu.Lock()
	require.Len(t, sweptCycleStarts, 1, "SWEEP must not run before Mount B finishes its scan")
	require.True(t, coord.sweepQueued, "SWEEP should be queued behind Mount B")
	coord.mu.Unlock()

	// Mount A (which already scanned in this cycle) requests a second lease while Mount B is scanning,
	// so Mount A queues in Tier 3 behind SWEEP.
	leaseCAcquiredAfterSecondSweep := make(chan bool, 1)
	go func() {
		lC, err := coord.AcquireLeaseForMount(ctx, "mount-a", stopCh)
		require.NoError(t, err)
		coord.mu.Lock()
		sweptCount := len(sweptCycleStarts)
		coord.mu.Unlock()
		_ = coord.ReleaseLease(lC)
		leaseCAcquiredAfterSecondSweep <- (sweptCount == 2)
	}()
	require.Eventually(t, func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return len(coord.queue) == 2
	}, time.Second, 2*time.Millisecond)

	require.NoError(t, coord.ReleaseLease(leaseB))
	select {
	case ranAfterSweep := <-leaseCAcquiredAfterSecondSweep:
		require.True(t, ranAfterSweep, "SWEEP must run after Mount B and before Mount A's second scan")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second SWEEP and Mount A")
	}

	// 5. Verify TriggerSweepIfDue only runs when idle, gcInterval has elapsed, and active mounts have scanned.
	coord.UnregisterMount("mount-b")
	require.NoError(t, coord.TriggerSweepIfDue())
	require.Len(t, sweptCycleStarts, 2, "TriggerSweepIfDue should be a no-op before gcInterval elapses")

	coord.mu.Lock()
	coord.lastSweepTime = time.Now().Add(-1 * time.Hour)
	coord.mounts["mount-a"].lastCompletedScanEnd = time.Now()
	coord.mu.Unlock()
	require.NoError(t, coord.TriggerSweepIfDue())
	require.Len(t, sweptCycleStarts, 3, "TriggerSweepIfDue should run sweep when idle and gcInterval has elapsed")
}

func TestCachemanLocalGCEndToEnd(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
		EagerPush:   &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	srv := &http.Server{Handler: c.httpHandler()}
	go func() {
		_ = srv.Serve(c.httpSocket)
	}()

	cli := client.NewClient(cacheDir, 5*time.Second)

	ctx := context.Background()
	oldTime := time.Now().Add(-2 * time.Hour)

	hStale := hashOf("e2e-stale-blob")
	require.NoError(t, c.store.WriteBlob(ctx, hStale, bytes.NewReader([]byte("stale"))))
	_, _, _, _, err = c.index.Put(hStale, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        false,
		Size:          5,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	hAlive := hashOf("e2e-alive-blob")
	require.NoError(t, c.store.WriteBlob(ctx, hAlive, bytes.NewReader([]byte("alive"))))
	_, _, _, _, err = c.index.Put(hAlive, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        false,
		Size:          5,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	hRemote := hashOf("e2e-remote-tree")
	require.NoError(t, c.store.PutTree(ctx, hRemote, []byte("remote-tree"), entities.TreeMeta{}))
	_, _, _, _, err = c.index.Put(hRemote, &IndexEntry{
		EntryType:     EntryTypeTree,
		Local:         true,
		Remote:        true,
		Size:          11,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	// 1. Verify IsObjectLocalOnly checks local index and local store only (no remote RPCs)
	isLocalOnly, err := cli.IsObjectLocalOnly(hRemote)
	require.NoError(t, err)
	require.False(t, isLocalOnly)

	isLocalOnly, err = cli.IsObjectLocalOnly(hAlive)
	require.NoError(t, err)
	require.True(t, isLocalOnly)

	hUnindexedLocal := hashOf("e2e-unindexed-local-tree")
	require.NoError(t, c.store.PutTree(ctx, hUnindexedLocal, []byte("unindexed-local"), entities.TreeMeta{}))
	isLocalOnly, err = cli.IsObjectLocalOnly(hUnindexedLocal)
	require.NoError(t, err)
	require.True(t, isLocalOnly, "unindexed object present on local disk must be treated as local-only")

	isLocalOnly, err = cli.IsObjectLocalOnly(hashOf("unfetched-or-deeptree-remote-dir"))
	require.NoError(t, err)
	require.False(t, isLocalOnly, "hash absent from both local index and local disk store (e.g. SetDeepTree or unloaded remote dir) is not local-only")

	// 2. Verify reconcileDiskObject when EagerPush=false or EagerPush=true does not clobber LastAliveTime
	c.reconcileDiskObject(hStale, protocol.TypeBlob, nil)
	require.Equal(t, oldTime.Unix(), c.index.Get(hStale).LastAliveTime.Unix())

	c.updateTestConfig(func(cfg *instance.Config) { cfg.EagerPush = true })
	c.reconcileDiskObject(hStale, protocol.TypeBlob, nil)
	require.Equal(t, oldTime.Unix(), c.index.Get(hStale).LastAliveTime.Unix())
	c.updateTestConfig(func(cfg *instance.Config) { cfg.EagerPush = false })

	// 2b. Verify loose Git tree written via PutObject (without .tree meta) referencing a local-only blob
	// and notified as protocol.TypeObject is promoted to EntryTypeTree and indexed properly.
	looseTreeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "alive.txt", Mode: entities.FileModeRegular, Hash: hAlive},
	})
	require.NoError(t, err)
	hLooseGitTree := entities.Hash(sha1.Sum(looseTreeBytes))
	require.NoError(t, c.store.PutObject(ctx, hLooseGitTree, looseTreeBytes))
	c.NewObject(hLooseGitTree, protocol.TypeObject)
	looseTreeEntry := c.index.Get(hLooseGitTree)
	require.NotNil(t, looseTreeEntry, "loose Git tree referencing local blob must be indexed")
	require.Equal(t, EntryTypeTree, looseTreeEntry.EntryType)
	// Backdate LastAliveTime so it will be swept unless kept alive.
	looseTreeEntry.LastAliveTime = oldTime
	_, _, _, _, err = c.index.Put(hLooseGitTree, looseTreeEntry)
	require.NoError(t, err)

	// 3. Acquire scan lease, test empty-slice lease renewal heartbeat, mark hAlive via KeepAliveMany, release scan lease, and run GC
	c.localGC.leaseTTL = 10 * time.Second
	leaseID, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/heartbeat")
	require.NoError(t, err)
	require.NotZero(t, leaseID)

	var beforeHeartbeat time.Time
	c.localGC.mu.Lock()
	if m := c.localGC.mounts["/mnt/heartbeat"]; m != nil {
		m.lastContact = time.Now().Add(-time.Second)
		beforeHeartbeat = m.lastContact
	}
	c.localGC.mu.Unlock()

	require.NoError(t, cli.KeepAliveMany(leaseID, nil))
	c.localGC.mu.Lock()
	require.Equal(t, leaseID, c.localGC.activeLeaseID, "empty-batch KeepAliveMany should keep scan lease active")
	require.True(t, c.localGC.mounts["/mnt/heartbeat"].lastContact.After(beforeHeartbeat), "empty-batch KeepAliveMany should renew scan lease")
	c.localGC.mu.Unlock()

	require.NoError(t, cli.KeepAliveMany(leaseID, []entities.Hash{hAlive}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(leaseID, nil))
	require.NoError(t, cli.StartGC())

	require.Nil(t, c.index.Get(hStale))
	require.Nil(t, c.index.Get(hLooseGitTree))
	require.NotNil(t, c.index.Get(hAlive))
	require.NotNil(t, c.index.Get(hRemote))

	stats, err := cli.Stats()
	require.NoError(t, err)
	require.True(t, stats.SweepStart.After(time.Unix(0, 0)))
	require.False(t, stats.SweepStart.After(stats.SweepEnd))
}

func TestIndexAndCachemanConcurrentStress(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	evictThreshold := uint64(100 * 1024 * 1024) // 100 MB initial so background eviction doesn't interfere until triggered
	flagsConfig := &instance.ConfigOptional{
		CacheDir:       &cacheDir,
		LogDir:         &logDir,
		LocalOnly:      &trueVal,
		EnableIndex:    &trueVal,
		FsyncObjects:   &falseVal,
		EvictThreshold: &evictThreshold,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	stopped := false
	defer func() {
		if !stopped {
			require.NoError(t, c.Stop())
		}
	}()

	ctx := context.Background()
	oldTime := time.Now().Add(-3 * time.Hour)
	cutoff := time.Now().Add(-1 * time.Hour)

	writeTypedObject := func(i int, prefix string, eType EntryType) (entities.Hash, uint64) {
		payload := []byte(fmt.Sprintf("%s-payload-%d", prefix, i))
		switch eType {
		case EntryTypeBlob:
			h := objects.HashBlobBytes(payload)
			require.NoError(t, c.store.WriteBlob(ctx, h, bytes.NewReader(payload)))
			return h, uint64(len(payload))
		case EntryTypeTree:
			treeBytes, err := gitobjects.EncodeTree([]entities.FileEntry{
				{Name: fmt.Sprintf("f-%d.txt", i), Mode: entities.FileModeRegular, Hash: objects.HashBlobBytes(payload)},
			})
			require.NoError(t, err)
			h := objects.HashBytes(treeBytes)
			require.NoError(t, c.store.PutTree(ctx, h, treeBytes, entities.TreeMeta{Sizes: []int64{int64(len(payload))}}))
			return h, uint64(len(treeBytes))
		default:
			var buf bytes.Buffer
			require.NoError(t, objects.WriteHeader(&buf, "commit", int64(len(payload))))
			buf.Write(payload)
			raw := buf.Bytes()
			h := objects.HashBytes(raw)
			require.NoError(t, c.store.PutObject(ctx, h, raw))
			return h, uint64(len(raw))
		}
	}

	// Class 1: 1,500 pinned Not-Remote objects (> 1,000 batch size limit to stress multi-batch KeepAliveMany).
	const numPinned = 1500
	pinnedHashes := make([]entities.Hash, numPinned)
	pinnedTypes := make([]EntryType, numPinned)
	for i := range numPinned {
		eType := EntryType((i % 3) + 1) // Blob (1), Tree (2), Object (3)
		h, sz := writeTypedObject(i, "pinned-local", eType)
		pinnedHashes[i] = h
		pinnedTypes[i] = eType
		_, _, _, _, err := c.index.Put(h, &IndexEntry{
			EntryType:     eType,
			Loose:         true,
			Local:         true,
			Remote:        false,
			Size:          sz,
			LastAliveTime: oldTime,
		})
		require.NoError(t, err)
	}

	// Class 2: 200 Not-Remote objects with old LastAliveTime that get promoted to Remote concurrently.
	const numPromoted = 200
	promotedHashes := make([]entities.Hash, numPromoted)
	for i := range numPromoted {
		eType := EntryType((i % 3) + 1)
		h, sz := writeTypedObject(i, "promoted-to-remote", eType)
		promotedHashes[i] = h
		_, _, _, _, err := c.index.Put(h, &IndexEntry{
			EntryType:     eType,
			Loose:         true,
			Local:         true,
			Remote:        false,
			Size:          sz,
			LastAliveTime: oldTime,
		})
		require.NoError(t, err)
	}

	// Class 3: 600 unreferenced expired Not-Remote objects (blobs, trees, objects) that MUST be swept.
	const numGarbage = 600
	var garbageMu sync.Mutex
	garbageHashes := make([]entities.Hash, 0, numGarbage*2)
	for i := range numGarbage {
		eType := EntryType((i % 3) + 1)
		h, sz := writeTypedObject(i, "initial-garbage", eType)
		garbageHashes = append(garbageHashes, h)
		_, _, _, _, err := c.index.Put(h, &IndexEntry{
			EntryType:     eType,
			Loose:         true,
			Local:         true,
			Remote:        false,
			Size:          sz,
			LastAliveTime: oldTime,
		})
		require.NoError(t, err)
	}

	// Class 4: 300 Remote objects subject to concurrent Use/UseMany and LRU Evict.
	const numRemoteLRU = 300
	remoteLRUHashes := make([]entities.Hash, numRemoteLRU)
	for i := range numRemoteLRU {
		eType := EntryType((i % 3) + 1)
		h, sz := writeTypedObject(i, "remote-lru", eType)
		remoteLRUHashes[i] = h
		_, _, _, _, err := c.index.Put(h, &IndexEntry{
			EntryType:     eType,
			Loose:         true,
			Local:         true,
			Remote:        true,
			Size:          sz,
			LastAliveTime: oldTime,
		})
		require.NoError(t, err)
	}

	// Pre-mark Class 1 once before launching concurrent Sweep workers so Class 1 is live from t=0,
	// and pre-promote the first half of Class 2 while promoting the rest concurrently with Sweep.
	require.NoError(t, c.index.KeepAliveMany(pinnedHashes))
	for i := 0; i < numPromoted/2; i++ {
		require.NoError(t, c.index.markObjectRemote(promotedHashes[i]))
	}

	var wg sync.WaitGroup
	stopWorkers := make(chan struct{})

	// Worker group A: 4 concurrent KeepAliveMany walkers hammering overlapping slices of pinnedHashes.
	for w := range 4 {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for {
				select {
				case <-stopWorkers:
					return
				default:
					// Exercise full 1,500-key multi-batch KeepAliveMany concurrently.
					_ = c.index.KeepAliveMany(pinnedHashes)
				}
			}
		}(w)
	}

	// Worker group B: Promote second half of Class 2 to Remote while also refreshing their LastAliveTime first
	// so they don't get swept before markObjectRemote runs, then call markObjectRemote concurrently with Sweep.
	require.NoError(t, c.index.KeepAliveMany(promotedHashes[numPromoted/2:]))
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := numPromoted / 2; i < numPromoted; i++ {
			_ = c.index.markObjectRemote(promotedHashes[i])
		}
	}()

	// Worker group C: Dynamic writer creating both fresh live Not-Remote objects and expired garbage objects.
	const numDynamicLive = 150
	dynamicLiveHashes := make([]entities.Hash, numDynamicLive)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range numDynamicLive {
			eType := EntryType((i % 3) + 1)
			hLive, szLive := writeTypedObject(i, "dynamic-live", eType)
			dynamicLiveHashes[i] = hLive
			_, _, _, _, err := c.index.Put(hLive, &IndexEntry{
				EntryType:     eType,
				Loose:         true,
				Local:         true,
				Remote:        false,
				Size:          szLive,
				LastAliveTime: time.Now(), // >= cutoff, must survive Sweep!
			})
			require.NoError(t, err)

			hDead, szDead := writeTypedObject(i, "dynamic-garbage", eType)
			_, _, _, _, err = c.index.Put(hDead, &IndexEntry{
				EntryType:     eType,
				Loose:         true,
				Local:         true,
				Remote:        false,
				Size:          szDead,
				LastAliveTime: oldTime, // < cutoff, must be swept!
			})
			require.NoError(t, err)
			garbageMu.Lock()
			garbageHashes = append(garbageHashes, hDead)
			garbageMu.Unlock()
		}
	}()

	// Worker group D: Concurrent Use & UseMany on Remote objects.
	for w := range 2 {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopWorkers:
					return
				default:
					idx := (workerID*37 + i) % len(remoteLRUHashes)
					_ = c.index.Use(remoteLRUHashes[idx])
					if i%10 == 0 {
						_ = c.index.UseMany(remoteLRUHashes[:20])
					}
				}
			}
		}(w)
	}

	// Worker group E: Periodic Sweep + reconcileDiskObject under maintenanceLock & LockEviction.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 8 {
			select {
			case <-stopWorkers:
				return
			default:
				_, _ = c.index.Sweep(cutoff.UnixNano(), c.collectSweepProtectedHashes)
				c.maintenanceLock.Lock()
				unlock := c.index.LockEviction()
				for j := range 20 {
					c.reconcileDiskObject(pinnedHashes[j], protocol.TypeBlob, nil)
				}
				unlock()
				c.maintenanceLock.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()

	// Wait for dynamic writers and promoters to finish, then stop continuous loops.
	time.Sleep(150 * time.Millisecond)
	close(stopWorkers)
	wg.Wait()

	// Run one final Sweep(cutoff) to guarantee all dynamically added expired garbage is collected.
	_, err = c.index.Sweep(cutoff.UnixNano(), c.collectSweepProtectedHashes)
	require.NoError(t, err)

	// INVARIANT A CHECK 1: 100% of Class 1 (1,500 pinned Not-Remote objects) must survive on disk and in BadgerDB.
	for i, h := range pinnedHashes {
		ent := c.index.Get(h)
		require.NotNilf(t, ent, "Pinned Not-Remote object %d (%s) was prematurely swept from index!", i, h)
		require.True(t, ent.Local)
		require.False(t, ent.Remote)
		switch pinnedTypes[i] {
		case EntryTypeBlob:
			has, err := c.store.HasBlob(ctx, h)
			require.NoError(t, err)
			require.Truef(t, has, "Pinned blob %d (%s) missing from disk!", i, h)
		default:
			has, err := c.store.HasObject(ctx, h)
			require.NoError(t, err)
			require.Truef(t, has, "Pinned tree/object %d (%s) missing from disk!", i, h)
		}
	}

	// INVARIANT A CHECK 2: 100% of dynamically created live Not-Remote objects (LastAliveTime >= cutoff) must survive.
	for i, h := range dynamicLiveHashes {
		ent := c.index.Get(h)
		require.NotNilf(t, ent, "Dynamic live Not-Remote object %d (%s) was prematurely swept!", i, h)
		require.True(t, ent.Local)
		require.False(t, ent.Remote)
	}

	// INVARIANT A CHECK 3: 100% of Class 2 (200 promoted Remote objects) must survive Sweep with Remote=true, Local=true.
	for i, h := range promotedHashes {
		ent := c.index.Get(h)
		require.NotNilf(t, ent, "Promoted Remote object %d (%s) was swept!", i, h)
		require.Truef(t, ent.Remote, "Promoted object %d (%s) should have Remote=true", i, h)
		require.Truef(t, ent.Local, "Promoted object %d (%s) should have Local=true before LRU eviction", i, h)
	}

	// INVARIANT B CHECK 1: 100% of Class 3 (750 unreferenced expired Not-Remote objects) must be swept from index & disk.
	garbageMu.Lock()
	allGarbage := append([]entities.Hash(nil), garbageHashes...)
	garbageMu.Unlock()
	require.Equal(t, numGarbage+numDynamicLive, len(allGarbage))
	for i, h := range allGarbage {
		require.Nilf(t, c.index.Get(h), "Unreferenced expired Not-Remote object %d (%s) leaked in index!", i, h)
		hasBlob, err := c.store.HasBlob(ctx, h)
		require.NoError(t, err)
		require.Falsef(t, hasBlob, "Unreferenced expired blob %d (%s) leaked on disk!", i, h)
		hasObj, err := c.store.HasObject(ctx, h)
		require.NoError(t, err)
		require.Falsef(t, hasObj, "Unreferenced expired tree/object %d (%s) leaked on disk!", i, h)
	}

	// INVARIANT B CHECK 2: Trigger LRU Evict to cap Remote objects to 4,000 bytes and verify LRUSize is bounded
	// while Not-Remote objects remain untouched.
	const lruTarget = uint64(4000)
	require.Greater(t, c.index.LRUSize(), int64(lruTarget))
	bi := c.index.(*badgerIndex)
	bi.evictThreshold = lruTarget
	require.NoError(t, bi.evictIndexAndCache())
	require.LessOrEqual(t, c.index.LRUSize(), int64(lruTarget), "LRUSize must be bounded at or below Evict target")

	// Verify pinned Not-Remote objects were completely unaffected by LRU Evict.
	for i := 0; i < 50; i++ {
		ent := c.index.Get(pinnedHashes[i])
		require.NotNil(t, ent)
		require.True(t, ent.Local)
		require.False(t, ent.Remote)
	}

	// INVARIANT A & B CHECK 3: Verify exact TotalSize and LRUSize counter consistency upon BadgerDB reopen.
	totalBefore := c.index.TotalSize()
	lruBefore := c.index.LRUSize()
	require.Greater(t, totalBefore, uint64(lruBefore), "TotalSize must include live Not-Remote objects in addition to Remote LRU objects")

	stopped = true
	require.NoError(t, c.Stop())

	cReopened, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cReopened.Stop())
	}()

	require.Equal(t, totalBefore, cReopened.index.TotalSize(), "Reopened BadgerIndex TotalSize must match in-memory counter exactly (zero drift)")
	require.Equal(t, lruBefore, cReopened.index.LRUSize(), "Reopened BadgerIndex LRUSize must match in-memory counter exactly (zero drift)")
}

func TestLocalGCCoordinatorMultiMountChaos(t *testing.T) {
	var sweepCount atomic.Int32
	var activeLeaseHolders atomic.Int32
	var overlapViolations atomic.Int32

	coord := newLocalGCCoordinator(func(cycleStart time.Time) error {
		// Note: TriggerSweepIfDue when zero mounts scanned since last sweep can have IsZero() cycleStart,
		// which runLocalGCSweep handles by falling back to time.Now().
		sweepCount.Add(1)
		return nil
	})
	coord.gcInterval = 10 * time.Millisecond
	coord.leaseTTL = 10 * time.Second

	closeChan := make(chan struct{})
	defer close(closeChan)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup

	// 12 healthy mount workers that each complete 5 full scan cycles.
	const healthyMounts = 12
	const roundsPerMount = 5
	for m := range healthyMounts {
		wg.Add(1)
		go func(mountID int) {
			defer wg.Done()
			mName := fmt.Sprintf("healthy-mount-%d", mountID)
			for r := range roundsPerMount {
				leaseID, err := coord.AcquireLeaseForMount(ctx, mName, closeChan)
				if !assert.NoError(t, err, "healthy mount %d round %d failed to acquire lease", mountID, r) {
					return
				}

				func() {
					cur := activeLeaseHolders.Add(1)
					defer activeLeaseHolders.Add(-1)
					if cur > 1 {
						overlapViolations.Add(1)
					}

					// Perform 2 heartbeats well within leaseTTL.
					for hb := range 2 {
						time.Sleep(3 * time.Millisecond)
						coord.RenewLease(leaseID)
						coord.mu.Lock()
						stillActive := coord.activeLeaseID == leaseID
						coord.mu.Unlock()
						assert.True(t, stillActive, "healthy mount %d round %d heartbeat %d lost lease unexpectedly", mountID, r, hb)
					}
				}()

				assert.NoError(t, coord.ReleaseLease(leaseID), "healthy mount %d round %d failed ReleaseLease", mountID, r)
			}
			coord.UnregisterMount(mName)
		}(m)
	}

	// 3 wedged mount workers that acquire a lease and stall past leaseTTL without heartbeating.
	for w := range 3 {
		wg.Add(1)
		go func(wedgedID int) {
			defer wg.Done()
			mName := fmt.Sprintf("wedged-mount-%d", wedgedID)
			leaseID, err := coord.AcquireLeaseForMount(ctx, mName, closeChan)
			if err != nil {
				return
			}
			// Shorten this wedged mount's timer so onLeaseExpired fires via time.AfterFunc
			// without needing a tiny global leaseTTL that flakes healthy mounts under CI load.
			coord.mu.Lock()
			if coord.activeLeaseID == leaseID && coord.leaseTimer != nil {
				coord.leaseTimer.Reset(5 * time.Millisecond)
			}
			coord.mu.Unlock()
			assert.Eventually(t, func() bool {
				coord.mu.Lock()
				defer coord.mu.Unlock()
				return coord.activeLeaseID != leaseID
			}, 2*time.Second, 2*time.Millisecond, "wedged mount lease should expire")
			// Verify stale lease is ignored by RenewLease and ReleaseLease without clobbering current holder.
			coord.RenewLease(leaseID)
			coord.mu.Lock()
			stillOurs := coord.activeLeaseID == leaseID
			coord.mu.Unlock()
			assert.False(t, stillOurs, "expired wedged lease must not remain active or be resurrected by RenewLease")
			assert.NoError(t, coord.ReleaseLease(leaseID))
		}(w)
	}

	// 4 impatient mount workers that cancel their context while waiting in the queue.
	for cIdx := range 4 {
		wg.Add(1)
		go func(cancelID int) {
			defer wg.Done()
			mName := fmt.Sprintf("impatient-mount-%d", cancelID)
			for range 4 {
				shortCtx, shortCancel := context.WithTimeout(ctx, 2*time.Millisecond)
				leaseID, err := coord.AcquireLeaseForMount(shortCtx, mName, closeChan)
				shortCancel()
				if err == nil {
					_ = coord.ReleaseLease(leaseID)
				}
				time.Sleep(5 * time.Millisecond)
			}
			coord.UnregisterMount(mName)
		}(cIdx)
	}

	// Background sweep trigger worker.
	stopTriggers := make(chan struct{})
	var triggerWg sync.WaitGroup
	triggerWg.Add(1)
	go func() {
		defer triggerWg.Done()
		for {
			select {
			case <-stopTriggers:
				return
			default:
				_ = coord.TriggerSweepIfDue()
				time.Sleep(12 * time.Millisecond)
			}
		}
	}()

	wg.Wait()
	close(stopTriggers)
	triggerWg.Wait()

	// Force one final sweep after all mounts have finished.
	require.NoError(t, coord.TriggerSweep())

	require.Equal(t, int32(0), overlapViolations.Load(), "healthy mounts must never hold overlapping active leases")
	require.Greater(t, sweepCount.Load(), int32(0), "at least one sweep must have executed")

	coord.mu.Lock()
	require.Equal(t, uint64(0), coord.activeLeaseID, "no lease should remain active after all workers finish")
	require.Empty(t, coord.queue, "queue must be empty after all workers finish")
	require.True(t, coord.cycleStartTime.IsZero(), "cycleStartTime must be reset after TriggerSweep")
	coord.mu.Unlock()
}

func TestUseNonRemoteDoesNotCorruptLRUSizeOnSweepOrDelete(t *testing.T) {
	indexDir := t.TempDir()
	indexStore := NewBadgerIndexStore(indexDir, nil, MaxEvictBatchSize, true)
	require.NoError(t, indexStore.Open())
	defer func() {
		require.NoError(t, indexStore.Close())
	}()

	oldTime := time.Now().Add(-2 * time.Hour)
	hLocalSweep := hashOf("local-only-used-then-swept")
	hLocalDelete := hashOf("local-only-used-then-deleted")
	hUnindexed := hashOf("unindexed-used")
	hRemote := hashOf("remote-lru-entry")

	for _, h := range []entities.Hash{hLocalSweep, hLocalDelete} {
		_, _, _, _, err := indexStore.Put(h, &IndexEntry{
			EntryType:     EntryTypeBlob,
			Local:         true,
			Remote:        false,
			Size:          4096,
			LastAliveTime: oldTime,
		})
		require.NoError(t, err)
	}
	_, _, _, _, err := indexStore.Put(hRemote, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Local:         true,
		Remote:        true,
		Size:          8192,
		LastAliveTime: oldTime,
	})
	require.NoError(t, err)

	require.Equal(t, int64(8192), indexStore.LRUSize())

	// Calling Use/UseMany on Not-Remote or unindexed entries (e.g. via casfs NotifyUse when reading a local file)
	// must NOT record an in-memory LRU timestamp for them, and must NOT subtract their size from LRUSize when
	// they are later swept by Local GC or deleted.
	require.NoError(t, indexStore.Use(hLocalSweep))
	require.NoError(t, indexStore.UseMany([]entities.Hash{hLocalDelete, hUnindexed, hRemote}))

	require.Equal(t, int64(8192), indexStore.LRUSize())

	swept, err := indexStore.SweepCandidates([]entities.Hash{hLocalSweep}, time.Now().Add(-1*time.Hour).UnixNano())
	require.NoError(t, err)
	require.Len(t, swept, 1)
	require.Equal(t, hLocalSweep, swept[0].Key)
	require.Equal(t, int64(8192), indexStore.LRUSize(), "Sweeping a Not-Remote entry after Use() must not decrement LRUSize")

	_, _, _, err = indexStore.Delete(hLocalDelete)
	require.NoError(t, err)
	require.Equal(t, int64(8192), indexStore.LRUSize(), "Deleting a Not-Remote entry after UseMany() must not decrement LRUSize")
}

func (c *localGCCoordinator) ReleaseLease(leaseID uint64) error {
	return c.ReleaseLeaseWithError(leaseID, "")
}

func (b *BadgerIndexStore) SetKeepAliveCooldown(d time.Duration) {
	b.keepAliveCooldownNs.Store(int64(d))
}

func (c *CacheMan) SetLocalGCTiming(gcInterval, leaseTTL, mountActiveTTL, gcThreshold, cooldown time.Duration) {
	if gcThreshold != 0 {
		if gcThreshold > 0 {
			gcThreshold = -gcThreshold
		}
		c.localGCThresholdNs.Store(int64(gcThreshold))
	}
	if bi, ok := c.index.(*badgerIndex); ok {
		if bis, ok := bi.indexStore.(*BadgerIndexStore); ok && cooldown >= 0 {
			bis.SetKeepAliveCooldown(cooldown)
		}
	}
	c.localGC.mu.Lock()
	if gcInterval >= 0 {
		c.localGC.gcInterval = gcInterval
	}
	if leaseTTL > 0 {
		c.localGC.leaseTTL = leaseTTL
	}
	if mountActiveTTL >= 0 {
		c.localGC.mountActiveTTL = mountActiveTTL
	}
	c.localGC.mu.Unlock()
}

func TestMultiMountMarkBeforeSweepProtection(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
		EagerPush:   &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// Use a wide leaseTTL (10s), mountActiveTTL (10s), and keepAliveCooldown (5s) so upper-bound
	// windows never flake under CI CPU contention, while backdating timestamps to target specific windows:
	// - gcInterval = 20ms
	// - leaseTTL = 10s
	// - mountActiveTTL = 10s
	// - localGCThreshold = -80ms
	// - keepAliveCooldown = 5s
	c.SetLocalGCTiming(20*time.Millisecond, 10*time.Second, 10*time.Second, -80*time.Millisecond, 5*time.Second)

	srv := &http.Server{Handler: c.httpHandler()}
	go func() {
		_ = srv.Serve(c.httpSocket)
	}()

	cli := client.NewClient(cacheDir, 5*time.Second)
	ctx := context.Background()

	writeLocalBlob := func(name string) entities.Hash {
		data := []byte("multi-mount-blob-" + name)
		h := objects.HashBlobBytes(data)
		require.NoError(t, c.store.WriteBlob(ctx, h, bytes.NewReader(data)))
		c.NewObject(h, protocol.TypeBlob)
		require.NotNil(t, c.index.Get(h))
		return h
	}

	// 1. Sub-scenario 1: keepAliveCooldown vs slow scan cycle (> localGCThreshold).
	// Create hUnref1 and backdate its LastAliveTime to 10s ago (before safeWatermark - keepAliveCooldown).
	hUnref1 := writeLocalBlob("unref-1")
	unrefEnt := c.index.Get(hUnref1)
	require.NotNil(t, unrefEnt)
	unrefEnt.LastAliveTime = time.Now().Add(-10 * time.Second)
	_, _, _, _, err = c.index.Put(hUnref1, unrefEnt)
	require.NoError(t, err)

	// Create hMount1 with LastAliveTime 100ms before scan start (< cycleStartTime, and well within keepAliveCooldown=5s),
	// so KeepAliveMany(hMount1) skips updating hMount1.LastAliveTime.
	hMount1 := writeLocalBlob("mount-1-live")
	m1Ent := c.index.Get(hMount1)
	require.NotNil(t, m1Ent)
	m1Ent.LastAliveTime = time.Now().Add(-100 * time.Millisecond)
	_, _, _, _, err = c.index.Put(hMount1, m1Ent)
	require.NoError(t, err)

	l1, err := cli.AcquireScanLeaseForMount(ctx, "mount-1")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(l1, []entities.Hash{hMount1}))
	// Simulate a slow scan cycle that takes 90ms (> localGCThreshold=80ms) before releasing the lease.
	time.Sleep(90 * time.Millisecond)
	require.NoError(t, cli.ReleaseScanLeaseWithError(l1, nil))

	// ReleaseScanLeaseWithError triggered an in-band sweep:
	// - hUnref1 (never kept alive, older than safeWatermark - keepAliveCooldown) must be swept.
	// - hMount1 (skipped by keepAliveCooldown, followed by 90ms scan > 80ms threshold) MUST SURVIVE
	//   because runLocalGCSweep caps cutoff at (safeWatermark - keepAliveCooldown)!
	require.Nil(t, c.index.Get(hUnref1), "unreferenced blob hUnref1 must be swept")
	require.NotNil(t, c.index.Get(hMount1), "active blob hMount1 skipped by keepAliveCooldown must survive slow scan cycle")

	// Disable keepAliveCooldown for Sub-scenarios 2 & 3 so subsequent KeepAliveMany calls always stamp now.
	// Hold gcInterval and localGCThreshold at 10s while registering mount-2 and mount-3 in Cycle 1 so
	// mount-1's release cannot trigger a premature in-band sweep before mount-2 and mount-3 are registered.
	c.SetLocalGCTiming(10*time.Second, 10*time.Second, 10*time.Second, -10*time.Second, 0)

	// 2. Sub-scenario 2: Multi-mount protection when Mount 3 is sleeping between scans or queued while SWEEP is pending.
	hMount2 := writeLocalBlob("mount-2-live")
	hMount3 := writeLocalBlob("mount-3-live")

	// Mounts 1, 2, and 3 all complete a scan in Cycle 1.
	for _, m := range []struct {
		id string
		h  entities.Hash
	}{
		{"mount-1", hMount1},
		{"mount-2", hMount2},
		{"mount-3", hMount3},
	} {
		lid, err := cli.AcquireScanLeaseForMount(ctx, m.id)
		require.NoError(t, err)
		require.NoError(t, cli.KeepAliveMany(lid, []entities.Hash{m.h}))
		require.NoError(t, cli.ReleaseScanLeaseWithError(lid, nil))
	}

	c.SetLocalGCTiming(20*time.Millisecond, 10*time.Second, 10*time.Second, -80*time.Millisecond, 0)
	c.localGC.mu.Lock()
	c.localGC.lastSweepTime = time.Now()
	c.localGC.mu.Unlock()

	// Wait 100ms (> localGCThreshold=80ms and > gcInterval=20ms) while Mount 3 is sleeping between scans (KeepAliveInterval).
	// Now Mount 1 runs a fast scan and releases its lease while Mount 2 and Mount 3 have NOT yet scanned in this cycle!
	time.Sleep(100 * time.Millisecond)

	l1Fast, err := cli.AcquireScanLeaseForMount(ctx, "mount-1")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(l1Fast, []entities.Hash{hMount1}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(l1Fast, nil))

	// Even if StartGC (TriggerSweep) is explicitly called right now while Mount 2 and Mount 3 are still sleeping
	// between scans (> 100ms after they marked hMount2 and hMount3!), safeWatermark caps cutoff at the oldest
	// active mount's lastCompletedScanStart - keepAliveCooldown, so hMount2 and hMount3 MUST NOT be swept!
	require.NoError(t, cli.StartGC())
	require.NotNil(t, c.index.Get(hMount1), "hMount1 must survive")
	require.NotNil(t, c.index.Get(hMount2), "hMount2 must survive while mount-2 is an active mount between scans")
	require.NotNil(t, c.index.Get(hMount3), "hMount3 must survive while mount-3 is an active mount between scans")

	// Now verify queue ordering: while Mount 2 holds the lease and a SWEEP is queued behind Mount 2,
	// Mount 3 (which has not yet scanned since the last sweep) requests a lease AND Mount 1 (which already
	// scanned in this cycle) requests a second lease.
	// Mount 3 MUST be inserted AHEAD of SWEEP, while Mount 1 MUST be placed BEHIND SWEEP!
	l2Hold, err := cli.AcquireScanLeaseForMount(ctx, "mount-2")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(l2Hold, []entities.Hash{hMount2}))

	sweepDone := make(chan error, 1)
	go func() {
		sweepDone <- cli.StartGC()
	}()
	require.Eventually(t, func() bool {
		c.localGC.mu.Lock()
		defer c.localGC.mu.Unlock()
		return c.localGC.sweepQueued
	}, time.Second, 2*time.Millisecond)

	// Mark mount-1 as having already completed a scan after lastSweepTime so mount-1 goes behind SWEEP,
	// whereas mount-3 has lastCompletedScanEnd < lastSweepTime so mount-3 goes ahead of SWEEP.
	c.localGC.mu.Lock()
	c.localGC.mounts["mount-1"].lastCompletedScanEnd = time.Now()
	c.localGC.mu.Unlock()

	var orderMu sync.Mutex
	var executionOrder []string
	origSweepFn := c.localGC.sweepFn
	c.localGC.mu.Lock()
	c.localGC.sweepFn = func(cycleStart time.Time) error {
		orderMu.Lock()
		executionOrder = append(executionOrder, "sweep")
		orderMu.Unlock()
		return origSweepFn(cycleStart)
	}
	c.localGC.mu.Unlock()

	m1Done := make(chan struct{})
	go func() {
		defer close(m1Done)
		lid, err := cli.AcquireScanLeaseForMount(ctx, "mount-1")
		require.NoError(t, err)
		orderMu.Lock()
		executionOrder = append(executionOrder, "mount-1")
		orderMu.Unlock()
		require.NoError(t, cli.KeepAliveMany(lid, []entities.Hash{hMount1}))
		require.NoError(t, cli.ReleaseScanLeaseWithError(lid, nil))
	}()

	m3Done := make(chan struct{})
	go func() {
		defer close(m3Done)
		lid, err := cli.AcquireScanLeaseForMount(ctx, "mount-3")
		require.NoError(t, err)
		orderMu.Lock()
		executionOrder = append(executionOrder, "mount-3")
		orderMu.Unlock()
		require.NoError(t, cli.KeepAliveMany(lid, []entities.Hash{hMount3}))
		require.NoError(t, cli.ReleaseScanLeaseWithError(lid, nil))
	}()

	require.Eventually(t, func() bool {
		c.localGC.mu.Lock()
		defer c.localGC.mu.Unlock()
		return len(c.localGC.queue) == 3
	}, time.Second, 2*time.Millisecond)

	// Release Mount 2's lease: Mount 3 must run BEFORE SWEEP, and Mount 1 must run AFTER SWEEP!
	require.NoError(t, cli.ReleaseScanLeaseWithError(l2Hold, nil))
	require.NoError(t, <-sweepDone)
	<-m3Done
	<-m1Done

	orderMu.Lock()
	require.Equal(t, []string{"mount-3", "sweep", "mount-1"}, executionOrder,
		"unscanned active mount-3 must execute ahead of SWEEP, while already-scanned mount-1 executes behind SWEEP")
	orderMu.Unlock()
	c.localGC.mu.Lock()
	c.localGC.sweepFn = origSweepFn
	c.localGC.mu.Unlock()

	// 3. Sub-scenario 3: Unregister mount-3 (simulating unmount). After localGCThreshold (80ms) elapses
	// and mount-1 + mount-2 complete their next scan cycle, hMount3 must be swept while hMount1 and hMount2 survive!
	require.NoError(t, cli.UnregisterScanMount("mount-3"))
	time.Sleep(100 * time.Millisecond)

	for _, m := range []struct {
		id string
		h  entities.Hash
	}{
		{"mount-1", hMount1},
		{"mount-2", hMount2},
	} {
		lid, err := cli.AcquireScanLeaseForMount(ctx, m.id)
		require.NoError(t, err)
		require.NoError(t, cli.KeepAliveMany(lid, []entities.Hash{m.h}))
		require.NoError(t, cli.ReleaseScanLeaseWithError(lid, nil))
	}

	require.Nil(t, c.index.Get(hMount3), "unmounted mount-3's unreferenced blob hMount3 must be swept after mount-1 and mount-2 advance watermark")
	require.NotNil(t, c.index.Get(hMount1), "active mount-1 blob hMount1 must survive")
	require.NotNil(t, c.index.Get(hMount2), "active mount-2 blob hMount2 must survive")
}

func TestLocalGCCoordinatorFailedScanGraceAndSweepUnblock(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "logs")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))
	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
		EagerPush:   &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// Use a wide mountActiveTTL (10s) and leaseTTL (10s) so Step 1 ("within grace") never flakes on CI,
	// then backdate /mnt/b's lastHealthy in Step 2 to test expiring past mountActiveTTL.
	// Hold gcInterval and localGCThreshold at 10s during initial mount registration so /mnt/a's first
	// release cannot sweep hMountB before /mnt/b registers.
	c.SetLocalGCTiming(10*time.Second, 10*time.Second, 10*time.Second, -10*time.Second, 0)

	srv := &http.Server{Handler: c.httpHandler()}
	go func() {
		_ = srv.Serve(c.httpSocket)
	}()

	cli := client.NewClient(cacheDir, 5*time.Second)
	t.Cleanup(func() { _ = cli.Close() })
	ctx := context.Background()

	writeLocalBlob := func(name string) entities.Hash {
		data := []byte("failed-scan-grace-" + name)
		h := objects.HashBlobBytes(data)
		require.NoError(t, c.store.WriteBlob(ctx, h, bytes.NewReader(data)))
		c.NewObject(h, protocol.TypeBlob)
		require.NotNil(t, c.index.Get(h))
		return h
	}

	hMountA := writeLocalBlob("mount-a-live-blob")
	hMountB := writeLocalBlob("mount-b-live-blob")
	hDead := writeLocalBlob("unreferenced-dead-blob")

	// Initial registration & scan for both mounts.
	lA, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lA, []entities.Hash{hMountA}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lA, nil))

	lB, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lB, []entities.Hash{hMountB}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lB, nil))

	require.NoError(t, c.RunLocalGC())
	c.SetLocalGCTiming(20*time.Millisecond, 10*time.Second, 10*time.Second, -60*time.Millisecond, 0)
	time.Sleep(70 * time.Millisecond)

	// Next cycle: Mount A scans and marks hMountA, but Mount B fails its scan before marking hMountB.
	lA2, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lA2, []entities.Hash{hMountA}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lA2, nil))

	lB2, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
	require.NoError(t, err)
	require.NoError(t, cli.ReleaseScanLeaseWithError(lB2, fmt.Errorf("simulated mount B scan failure")))

	// 1. Mount B's failure must be surfaced in Stats().MountScanIssues, and because Mount B is still
	//    within mountActiveTTL (120ms), Sweep must NOT have run yet (protecting hMountB on transient failure).
	stats, err := cli.Stats()
	require.NoError(t, err)
	require.Len(t, stats.MountScanIssues, 1)
	require.Equal(t, "/mnt/b", stats.MountScanIssues[0].MountID)
	require.Equal(t, 1, stats.MountScanIssues[0].ConsecutiveFailures)
	require.Contains(t, stats.MountScanIssues[0].LastError, "simulated mount B scan failure")
	require.Len(t, stats.MountScans, 2)
	require.Equal(t, "/mnt/a", stats.MountScans[0].MountID)
	require.Equal(t, protocol.MountScanStateIdle, stats.MountScans[0].State)
	require.True(t, stats.MountScans[0].ScannedInEpoch)
	require.True(t, stats.MountScans[0].WithinGrace)
	require.Equal(t, 0, stats.MountScans[0].ConsecutiveFailures)
	require.Equal(t, "/mnt/b", stats.MountScans[1].MountID)
	require.Equal(t, protocol.MountScanStateIdle, stats.MountScans[1].State)
	require.False(t, stats.MountScans[1].ScannedInEpoch)
	require.True(t, stats.MountScans[1].WithinGrace)
	require.Equal(t, 1, stats.MountScans[1].ConsecutiveFailures)
	require.NotNil(t, c.index.Get(hMountB), "transiently failed Mount B's object must not be swept while within mountActiveTTL")
	require.NotNil(t, c.index.Get(hDead), "Sweep must wait while Mount B is within its mountActiveTTL grace window")

	// 2. If Mount B continues failing past mountActiveTTL (10s) even while still acquiring leases,
	//    it must NOT block Sweep indefinitely, while still remaining visible in MountScanIssues.
	c.localGC.mu.Lock()
	c.localGC.mounts["/mnt/b"].lastHealthy = time.Now().Add(-11 * time.Second)
	c.localGC.mu.Unlock()
	lB3, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
	require.NoError(t, err)
	require.NoError(t, cli.ReleaseScanLeaseWithError(lB3, fmt.Errorf("persistent mount B scan failure")))

	lA3, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lA3, []entities.Hash{hMountA}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lA3, nil))

	require.Nil(t, c.index.Get(hDead), "chronically failing Mount B must not block Sweep past mountActiveTTL")
	require.NotNil(t, c.index.Get(hMountA), "healthy Mount A's object must survive")

	stats, err = cli.Stats()
	require.NoError(t, err)
	require.Len(t, stats.MountScanIssues, 1)
	require.Equal(t, 2, stats.MountScanIssues[0].ConsecutiveFailures)

	// 3. When Mount B recovers and completes a clean scan, MountScanIssues is cleared.
	lB4, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
	require.NoError(t, err)
	require.NoError(t, cli.ReleaseScanLeaseWithError(lB4, nil))

	stats, err = cli.Stats()
	require.NoError(t, err)
	require.Empty(t, stats.MountScanIssues)
}

func TestLocalGCCoordinatorCanceledScanIdleWakeupAndUnregisterCleanup(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "logs")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))
	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
		EagerPush:   &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// Use a wide mountActiveTTL (10s) and leaseTTL (10s) so Sub-scenario 1 ("within grace") never flakes on CI,
	// then backdate /mnt/b's lastHealthy and lastContact in Sub-scenario 2 to test waking after > mountActiveTTL.
	// Hold gcInterval and localGCThreshold at 10s during initial mount registration so /mnt/a's first
	// release cannot sweep hMountB before /mnt/b registers.
	c.SetLocalGCTiming(10*time.Second, 10*time.Second, 10*time.Second, -10*time.Second, 0)

	srv := &http.Server{Handler: c.httpHandler()}
	go func() {
		_ = srv.Serve(c.httpSocket)
	}()

	cli := client.NewClient(cacheDir, 5*time.Second)
	t.Cleanup(func() { _ = cli.Close() })
	ctx := context.Background()

	writeLocalBlob := func(name string) entities.Hash {
		data := []byte("coord-edge-case-" + name)
		h := objects.HashBlobBytes(data)
		require.NoError(t, c.store.WriteBlob(ctx, h, bytes.NewReader(data)))
		c.NewObject(h, protocol.TypeBlob)
		require.NotNil(t, c.index.Get(h))
		return h
	}

	hMountA := writeLocalBlob("mount-a-blob")
	hMountB := writeLocalBlob("mount-b-blob")

	// 1. Sub-scenario 1: Canceled scan must NOT be treated as a completed full scan.
	// Both Mount A and Mount B complete an initial scan at t0.
	lA1, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lA1, []entities.Hash{hMountA}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lA1, nil))

	lB1, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lB1, []entities.Hash{hMountB}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lB1, nil))

	require.NoError(t, c.RunLocalGC())
	c.SetLocalGCTiming(20*time.Millisecond, 10*time.Second, 10*time.Second, -60*time.Millisecond, 0)

	// Wait 70ms (> localGCThreshold=60ms, < mountActiveTTL=100ms).
	time.Sleep(70 * time.Millisecond)

	// Mount A completes its scan and marks hMountA.
	lA2, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lA2, []entities.Hash{hMountA}))
	require.NoError(t, cli.ReleaseScanLeaseWithError(lA2, nil))

	// Mount B acquires a lease and cancels mid-scan BEFORE marking hMountB.
	lB2, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
	require.NoError(t, err)
	require.NoError(t, cli.ReleaseScanLeaseWithError(lB2, context.Canceled))

	// Canceled scan must NOT record a MountScanIssue, must NOT advance Mount B's lastCompletedScanStart,
	// and must NOT trigger a Sweep that deletes hMountB!
	stats, err := cli.Stats()
	require.NoError(t, err)
	require.Empty(t, stats.MountScanIssues, "canceled scan must not record a scan failure")
	require.NotNil(t, c.index.Get(hMountB), "canceled scan must not trigger Sweep or advance watermark past hMountB")

	// Even an explicit StartGC right now must cap safeWatermark at Mount B's previous completed scan (t0),
	// sparing hMountB.
	require.NoError(t, cli.StartGC())
	require.NotNil(t, c.index.Get(hMountB), "safeWatermark must remain at Mount B's prior completed scan after canceled scan")

	// 2. Sub-scenario 2: Healthy mount waking up after > mountActiveTTL (10s) idle gap
	// must refresh lastContact on AcquireLeaseForMount and remain in Tier 1 ahead of SWEEP.
	c.localGC.mu.Lock()
	c.localGC.mounts["/mnt/b"].lastHealthy = time.Now().Add(-11 * time.Second)
	c.localGC.mounts["/mnt/b"].lastContact = time.Now().Add(-11 * time.Second)
	c.localGC.mu.Unlock()

	// Mount A acquires the lease first; while Mount A holds it, queue a SWEEP, then have Mount B
	// (waking up after > mountActiveTTL) request a lease alongside an already-scanned Mount A request.
	lAHold, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)
	require.NoError(t, cli.KeepAliveMany(lAHold, []entities.Hash{hMountA}))

	sweepDone := make(chan error, 1)
	go func() {
		sweepDone <- cli.StartGC()
	}()
	require.Eventually(t, func() bool {
		c.localGC.mu.Lock()
		defer c.localGC.mu.Unlock()
		return c.localGC.sweepQueued
	}, time.Second, 2*time.Millisecond)

	// Queue Mount B (which woke up after > mountActiveTTL): it must be placed in Tier 1 ahead of SWEEP
	// and mark hMountB before SWEEP executes!
	bDone := make(chan error, 1)
	go func() {
		lB, acqErr := cli.AcquireScanLeaseForMount(ctx, "/mnt/b")
		if acqErr != nil {
			bDone <- acqErr
			return
		}
		if kaErr := cli.KeepAliveMany(lB, []entities.Hash{hMountB}); kaErr != nil {
			bDone <- kaErr
			return
		}
		bDone <- cli.ReleaseScanLeaseWithError(lB, nil)
	}()

	require.Eventually(t, func() bool {
		c.localGC.mu.Lock()
		defer c.localGC.mu.Unlock()
		return len(c.localGC.queue) == 2 && c.localGC.queue[0].mountID == "/mnt/b" && c.localGC.queue[0].isTier1
	}, time.Second, 2*time.Millisecond, "healthy Mount B waking after > mountActiveTTL must queue in Tier 1 ahead of SWEEP")

	liveStats, err := cli.Stats()
	require.NoError(t, err)
	require.True(t, liveStats.SweepQueued)
	require.Len(t, liveStats.MountScans, 2)
	require.Equal(t, "/mnt/a", liveStats.MountScans[0].MountID)
	require.Equal(t, protocol.MountScanStateScanning, liveStats.MountScans[0].State)
	require.Equal(t, "/mnt/b", liveStats.MountScans[1].MountID)
	require.Equal(t, protocol.MountScanStateQueuedTier1, liveStats.MountScans[1].State)

	require.NoError(t, cli.ReleaseScanLeaseWithError(lAHold, nil))
	require.NoError(t, <-bDone)
	require.NoError(t, <-sweepDone)
	require.NotNil(t, c.index.Get(hMountB), "hMountB must survive because Mount B ran in Tier 1 before SWEEP")

	// 3. Sub-scenario 3: UnregisterMount while a mount has a queued waiter or holds the active lease
	// must cancel queued waiters, release any active lease held by that mount, and never resurrect the mount.
	lAHold2, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
	require.NoError(t, err)

	cQueuedErr := make(chan error, 1)
	go func() {
		_, acqErr := cli.AcquireScanLeaseForMount(ctx, "/mnt/c")
		cQueuedErr <- acqErr
	}()
	require.Eventually(t, func() bool {
		c.localGC.mu.Lock()
		defer c.localGC.mu.Unlock()
		return len(c.localGC.queue) == 1 && c.localGC.queue[0].mountID == "/mnt/c"
	}, time.Second, 2*time.Millisecond)

	// Unregister /mnt/c while it is still waiting in c.localGC.queue.
	require.NoError(t, cli.UnregisterScanMount("/mnt/c"))
	require.Error(t, <-cQueuedErr, "queued AcquireScanLeaseForMount must fail immediately when mount is unregistered")

	// Release /mnt/a's lease and verify /mnt/c was not resurrected in c.localGC.mounts.
	require.NoError(t, cli.ReleaseScanLeaseWithError(lAHold2, nil))
	c.localGC.mu.Lock()
	_, cExists := c.localGC.mounts["/mnt/c"]
	c.localGC.mu.Unlock()
	require.False(t, cExists, "unregistered mount /mnt/c must not be resurrected in mounts map")

	// Now acquire lease for /mnt/d, queue /mnt/a behind it, and unregister /mnt/d while /mnt/d holds the active lease.
	lDHold, err := cli.AcquireScanLeaseForMount(ctx, "/mnt/d")
	require.NoError(t, err)
	require.NotZero(t, lDHold)

	aGranted := make(chan uint64, 1)
	go func() {
		lid, acqErr := cli.AcquireScanLeaseForMount(ctx, "/mnt/a")
		require.NoError(t, acqErr)
		aGranted <- lid
	}()
	require.Eventually(t, func() bool {
		c.localGC.mu.Lock()
		defer c.localGC.mu.Unlock()
		return len(c.localGC.queue) == 1 && c.localGC.queue[0].mountID == "/mnt/a"
	}, time.Second, 2*time.Millisecond)

	require.NoError(t, cli.UnregisterScanMount("/mnt/d"))
	lA3 := <-aGranted
	require.NotZero(t, lA3, "unregistering active lease holder /mnt/d must immediately advance queue to /mnt/a")
	require.NoError(t, cli.ReleaseScanLeaseWithError(lA3, nil))
}
