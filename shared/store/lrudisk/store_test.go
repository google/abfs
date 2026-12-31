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

package lrudisk

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func testHash(i int) entities.Hash {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(i))
	return entities.Hash(sha1.Sum(b[:]))
}

func readAllFromStore(t *testing.T, s *Store, key entities.Hash) ([]byte, string) {
	t.Helper()
	rc, meta, err := s.Open(key)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return data, meta
}

func TestStoreBasicPutOpenDelete(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 1024,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	ctx := context.Background()
	k1 := testHash(1)
	k2 := testHash(2)
	kEmpty := testHash(3)

	// Miss returns os.ErrNotExist.
	_, _, err = s.Open(k1)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.False(t, s.Has(k1))

	// Put and Open with metadata.
	require.NoError(t, s.Put(ctx, k1, "zstd", bytes.NewReader([]byte("hello world"))))
	require.NoError(t, s.Put(ctx, k2, "raw", bytes.NewReader([]byte("abcdef"))))
	require.NoError(t, s.Put(ctx, kEmpty, "raw", bytes.NewReader(nil)))

	assert.True(t, s.Has(k1))
	data, meta := readAllFromStore(t, s, k1)
	assert.Equal(t, []byte("hello world"), data)
	assert.Equal(t, "zstd", meta)

	data, meta = readAllFromStore(t, s, k2)
	assert.Equal(t, []byte("abcdef"), data)
	assert.Equal(t, "raw", meta)

	data, meta = readAllFromStore(t, s, kEmpty)
	assert.Empty(t, data)
	assert.Equal(t, "raw", meta)

	stats := s.Stats()
	assert.Equal(t, int64(3), stats.Objects)
	assert.Equal(t, int64(len("hello world")+len("abcdef")), stats.Bytes)
	assert.Equal(t, int64(3), stats.Hits)
	assert.Equal(t, int64(1), stats.Misses)

	// Delete removes object from index and disk.
	require.NoError(t, s.Delete(k1))
	assert.False(t, s.Has(k1))
	_, _, err = s.Open(k1)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(s.objectPath(k1))
	assert.True(t, errors.Is(err, os.ErrNotExist))
}

func TestStoreLRUEvictionByVolume(t *testing.T) {
	dir := t.TempDir()
	// Allow at most 250 bytes: fits two 100-byte objects, evicts oldest on third.
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 250,
		Workers:  1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	ctx := context.Background()
	k1, k2, k3, k4 := testHash(1), testHash(2), testHash(3), testHash(4)
	payload := func(b byte) []byte { return bytes.Repeat([]byte{b}, 100) }

	require.NoError(t, s.Put(ctx, k1, "raw", bytes.NewReader(payload('a'))))
	require.NoError(t, s.Put(ctx, k2, "raw", bytes.NewReader(payload('b'))))
	require.NoError(t, s.WaitIdle())

	// Touch k1 so k2 becomes the least-recently-used entry.
	data, _ := readAllFromStore(t, s, k1)
	assert.Equal(t, payload('a'), data)

	// Adding k3 (total 300 > 250) must evict k2 in the background, keeping k1 and k3.
	require.NoError(t, s.Put(ctx, k3, "raw", bytes.NewReader(payload('c'))))
	require.NoError(t, s.WaitIdle())

	assert.True(t, s.Has(k1), "recently accessed k1 should remain cached")
	assert.False(t, s.Has(k2), "least recently used k2 should be evicted")
	assert.True(t, s.Has(k3), "newly inserted k3 should be cached")
	_, err = os.Stat(s.objectPath(k2))
	assert.True(t, errors.Is(err, os.ErrNotExist), "evicted file should be deleted from disk")

	// Adding k4 (200 bytes) must evict BOTH k1 and k3 (since k4+k3 = 300 > 250).
	require.NoError(t, s.Put(ctx, k4, "raw", bytes.NewReader(bytes.Repeat([]byte{'d'}, 200))))
	require.NoError(t, s.WaitIdle())

	assert.False(t, s.Has(k1))
	assert.False(t, s.Has(k3))
	assert.True(t, s.Has(k4))
	stats := s.Stats()
	assert.Equal(t, int64(200), stats.Bytes)
	assert.Equal(t, int64(3), stats.Evictions)
	assert.Equal(t, int64(300), stats.EvictedBytes)
}

func TestStoreObjectTooLarge(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:            dir,
		MaxBytes:       1000,
		MaxObjectBytes: 100,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	ctx := context.Background()
	k1 := testHash(1)
	kBig := testHash(2)

	require.NoError(t, s.Put(ctx, k1, "raw", bytes.NewReader(bytes.Repeat([]byte{'a'}, 50))))
	err = s.Put(ctx, kBig, "raw", bytes.NewReader(bytes.Repeat([]byte{'b'}, 101)))
	require.ErrorIs(t, err, ErrObjectTooLarge)

	assert.False(t, s.Has(kBig))
	assert.True(t, s.Has(k1))

	// PutAsync also drops oversized objects without disrupting existing ones.
	assert.False(t, s.PutAsync(kBig, "raw", bytes.Repeat([]byte{'b'}, 101)))
	require.NoError(t, s.WaitIdle())
	assert.False(t, s.Has(kBig))
	assert.GreaterOrEqual(t, s.Stats().PutDropped, int64(1))
}

func TestStoreAsyncPutAndPendingPut(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:             dir,
		MaxBytes:        1024,
		MaxObjectBytes:  200,
		MaxPendingBytes: 300,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	// 1. PutAsync copies data and persists in background.
	k1 := testHash(1)
	buf := []byte("async-content")
	require.True(t, s.PutAsync(k1, "zstd", buf))
	// Mutate caller slice immediately to verify Store made a copy.
	buf[0] = 'X'

	require.NoError(t, s.WaitIdle())
	got, meta := readAllFromStore(t, s, k1)
	assert.Equal(t, []byte("async-content"), got)
	assert.Equal(t, "zstd", meta)

	// 2. StartAsyncPut deduplicates concurrent writers for the same key.
	k2 := testHash(2)
	pp1, ok := s.StartAsyncPut(k2, "raw")
	require.True(t, ok)
	ppDup, ok := s.StartAsyncPut(k2, "raw")
	assert.False(t, ok)
	assert.Nil(t, ppDup)

	_, err = pp1.Write([]byte("part1-"))
	require.NoError(t, err)
	_, err = pp1.Write([]byte("part2"))
	require.NoError(t, err)
	assert.True(t, pp1.Commit())
	// Idempotent Abort after Commit must not release or fail.
	pp1.Abort()

	require.NoError(t, s.WaitIdle())
	got, meta = readAllFromStore(t, s, k2)
	assert.Equal(t, []byte("part1-part2"), got)
	assert.Equal(t, "raw", meta)

	// 3. Abort releases in-flight reservation and memory budget.
	k3 := testHash(3)
	pp3, ok := s.StartAsyncPut(k3, "raw")
	require.True(t, ok)
	_, err = pp3.Write(bytes.Repeat([]byte{'z'}, 150))
	require.NoError(t, err)
	assert.Equal(t, int64(150), s.Stats().PendingBytes)
	pp3.Abort()
	assert.Equal(t, int64(0), s.Stats().PendingBytes)
	assert.False(t, s.Has(k3))

	// Key can be reserved again after Abort.
	pp3Retry, ok := s.StartAsyncPut(k3, "raw")
	require.True(t, ok)
	_, _ = pp3Retry.Write([]byte("recovered"))
	assert.True(t, pp3Retry.Commit())
	require.NoError(t, s.WaitIdle())
	got, _ = readAllFromStore(t, s, k3)
	assert.Equal(t, []byte("recovered"), got)

	// 4. Exceeding MaxObjectBytes in PendingPut.Write drops silently without error.
	k4 := testHash(4)
	pp4, ok := s.StartAsyncPut(k4, "raw")
	require.True(t, ok)
	n, err := pp4.Write(bytes.Repeat([]byte{'q'}, 250))
	require.NoError(t, err)
	assert.Equal(t, 250, n)
	assert.Equal(t, int64(0), s.Stats().PendingBytes)
	assert.False(t, pp4.Commit())
	require.NoError(t, s.WaitIdle())
	assert.False(t, s.Has(k4))
}

func TestStoreManifestPersistenceNoScan(t *testing.T) {
	dir := t.TempDir()
	k1, k2, k3 := testHash(1), testHash(2), testHash(3)
	kOrphan := testHash(99)

	// Create store, populate 3 objects, touch k1 so LRU order is [k2 (LRU), k3, k1 (MRU)].
	s1, err := New(Options{
		Dir:      dir,
		MaxBytes: 1000,
	})
	require.NoError(t, err)

	ctx := context.Background()
	require.NoError(t, s1.Put(ctx, k1, "zstd", bytes.NewReader(bytes.Repeat([]byte{'1'}, 100))))
	require.NoError(t, s1.Put(ctx, k2, "raw", bytes.NewReader(bytes.Repeat([]byte{'2'}, 100))))
	require.NoError(t, s1.Put(ctx, k3, "zstd", bytes.NewReader(bytes.Repeat([]byte{'3'}, 100))))
	_, _ = readAllFromStore(t, s1, k1)
	require.NoError(t, s1.Close())

	// Place an untracked file directly in objects/ to prove reopen loads from
	// manifest and does NOT scan the objects directory.
	orphanHex := kOrphan.String()
	orphanPath := filepath.Join(dir, "objects", orphanHex[:3], orphanHex[3:])
	require.NoError(t, os.MkdirAll(filepath.Dir(orphanPath), 0700))
	require.NoError(t, os.WriteFile(orphanPath, []byte("untracked"), 0600))

	// Reopen with smaller MaxBytes (250): must preserve LRU order from manifest
	// and evict k2 (oldest), keeping k3 and k1, while ignoring kOrphan!
	s2, err := New(Options{
		Dir:      dir,
		MaxBytes: 250,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()

	require.NoError(t, s2.WaitIdle())

	assert.False(t, s2.Has(kOrphan), "reopen must load from manifest, not scan objects/")
	assert.False(t, s2.Has(k2), "LRU entry k2 should be evicted when MaxBytes shrinks")
	assert.True(t, s2.Has(k3))
	assert.True(t, s2.Has(k1))

	data, meta := readAllFromStore(t, s2, k1)
	assert.Equal(t, bytes.Repeat([]byte{'1'}, 100), data)
	assert.Equal(t, "zstd", meta)
	data, meta = readAllFromStore(t, s2, k3)
	assert.Equal(t, bytes.Repeat([]byte{'3'}, 100), data)
	assert.Equal(t, "zstd", meta)
}

func TestStoreWALReplayAndCompaction(t *testing.T) {
	dir := t.TempDir()
	// Low CompactThreshold forces periodic snapshot compaction during runtime.
	s1, err := New(Options{
		Dir:              dir,
		MaxBytes:         100 * 1024,
		CompactThreshold: 256,
		FlushInterval:    10 * time.Millisecond,
	})
	require.NoError(t, err)

	ctx := context.Background()
	for i := 0; i < 30; i++ {
		require.NoError(t, s1.Put(ctx, testHash(i), fmt.Sprintf("enc-%d", i%3), bytes.NewReader([]byte(fmt.Sprintf("val-%d", i)))))
	}
	require.NoError(t, s1.WaitIdle())
	assert.GreaterOrEqual(t, s1.Stats().ManifestCompacts, int64(1))

	// Put one more key and flush WAL, then simulate an ungraceful crash by
	// copying manifest.snap + manifest.wal + objects/ into a fresh dir BEFORE Close().
	kExtra := testHash(100)
	require.NoError(t, s1.Put(ctx, kExtra, "zstd", bytes.NewReader([]byte("from-wal"))))
	require.NoError(t, s1.WaitIdle())

	crashDir := t.TempDir()
	copyFile := func(src, dst string) {
		t.Helper()
		b, err := os.ReadFile(src)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0700))
		require.NoError(t, os.WriteFile(dst, b, 0600))
	}
	copyFile(filepath.Join(dir, manifestSnapName), filepath.Join(crashDir, manifestSnapName))
	copyFile(filepath.Join(dir, manifestWALName), filepath.Join(crashDir, manifestWALName))
	for i := 0; i < 30; i++ {
		h := testHash(i)
		rel := filepath.Join("objects", h.String()[:3], h.String()[3:])
		copyFile(filepath.Join(dir, rel), filepath.Join(crashDir, rel))
	}
	extraRel := filepath.Join("objects", kExtra.String()[:3], kExtra.String()[3:])
	copyFile(filepath.Join(dir, extraRel), filepath.Join(crashDir, extraRel))

	require.NoError(t, s1.Close())

	// Append garbage bytes to crashDir's WAL to simulate a torn tail write on crash.
	wf, err := os.OpenFile(filepath.Join(crashDir, manifestWALName), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	require.NoError(t, err)
	_, err = wf.Write([]byte{walOpPut, 0x26, 0x00, 0xde, 0xad, 0xbe, 0xef})
	require.NoError(t, err)
	require.NoError(t, wf.Close())

	// Reopen crashDir: must cleanly recover snapshot + valid WAL prefix and ignore torn tail.
	s2, err := New(Options{
		Dir:      crashDir,
		MaxBytes: 100 * 1024,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()

	assert.Equal(t, int64(31), s2.Stats().Objects)
	got, meta := readAllFromStore(t, s2, kExtra)
	assert.Equal(t, []byte("from-wal"), got)
	assert.Equal(t, "zstd", meta)
	for i := 0; i < 30; i++ {
		got, meta := readAllFromStore(t, s2, testHash(i))
		assert.Equal(t, fmt.Sprintf("val-%d", i), string(got))
		assert.Equal(t, fmt.Sprintf("enc-%d", i%3), meta)
	}
}

func TestStoreCorruptSnapshotResetsCleanly(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, manifestSnapName), []byte("not-a-valid-snapshot"), 0600))

	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 1024,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	assert.Equal(t, int64(0), s.Stats().Objects)
	k := testHash(1)
	require.NoError(t, s.Put(context.Background(), k, "raw", bytes.NewReader([]byte("ok"))))
	got, meta := readAllFromStore(t, s, k)
	assert.Equal(t, []byte("ok"), got)
	assert.Equal(t, "raw", meta)
}

func TestStoreSelfHealsMissingDiskFile(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 1024,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	k := testHash(1)
	require.NoError(t, s.Put(context.Background(), k, "raw", bytes.NewReader([]byte("hello"))))
	require.Equal(t, int64(5), s.Stats().Bytes)

	// Externally remove the backing file.
	require.NoError(t, os.Remove(s.objectPath(k)))

	_, _, err = s.Open(k)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.False(t, s.Has(k))
	assert.Equal(t, int64(0), s.Stats().Bytes)
	assert.Equal(t, int64(0), s.Stats().Objects)
}

func TestStoreSelfHealsSizeMismatchDiskFile(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 1024,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	ctx := context.Background()
	kEmpty := testHash(10)
	require.NoError(t, s.Put(ctx, kEmpty, "raw", bytes.NewReader(nil)))

	for _, tc := range []struct {
		name    string
		key     entities.Hash
		corrupt func(path string) error
	}{
		{
			name: "zero_length_truncation",
			key:  testHash(1),
			corrupt: func(path string) error {
				return os.Truncate(path, 0)
			},
		},
		{
			name: "partial_truncation",
			key:  testHash(2),
			corrupt: func(path string) error {
				return os.Truncate(path, 2)
			},
		},
		{
			name: "oversized_file",
			key:  testHash(3),
			corrupt: func(path string) error {
				return os.WriteFile(path, []byte("much longer than hello"), 0600)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, s.Put(ctx, tc.key, "raw", bytes.NewReader([]byte("hello"))))
			require.True(t, s.Has(tc.key))

			objPath := s.objectPath(tc.key)
			require.NoError(t, tc.corrupt(objPath))

			_, _, err := s.Open(tc.key)
			require.ErrorIs(t, err, os.ErrNotExist)
			assert.False(t, s.Has(tc.key))
			assert.Equal(t, int64(0), s.Stats().Bytes)
			_, statErr := os.Stat(objPath)
			assert.True(t, errors.Is(statErr, os.ErrNotExist), "corrupt file should be removed from disk")

			// Re-putting the same key succeeds and serves fresh bytes.
			require.NoError(t, s.Put(ctx, tc.key, "raw", bytes.NewReader([]byte("hello"))))
			got, meta := readAllFromStore(t, s, tc.key)
			assert.Equal(t, []byte("hello"), got)
			assert.Equal(t, "raw", meta)
			require.NoError(t, s.Delete(tc.key))
		})
	}

	// Legitimate zero-byte object is unaffected by the size check.
	got, meta := readAllFromStore(t, s, kEmpty)
	assert.Empty(t, got)
	assert.Equal(t, "raw", meta)
}

func TestStoreExclusiveDirectoryLock(t *testing.T) {
	dir := t.TempDir()
	s1, err := New(Options{Dir: dir, MaxBytes: 1024})
	require.NoError(t, err)
	defer func() { require.NoError(t, s1.Close()) }()

	_, err = New(Options{Dir: dir, MaxBytes: 1024})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already locked")
}

func TestStoreThreeLevelSharding(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{Dir: dir, MaxBytes: 1024, Levels: 3})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	k := testHash(42)
	require.NoError(t, s.Put(context.Background(), k, "zstd", bytes.NewReader([]byte("three-levels"))))
	got, meta := readAllFromStore(t, s, k)
	assert.Equal(t, []byte("three-levels"), got)
	assert.Equal(t, "zstd", meta)

	hex := k.String()
	expectedPath := filepath.Join(dir, "objects", hex[:3], hex[3:6], hex[6:])
	_, err = os.Stat(expectedPath)
	require.NoError(t, err)
}

func TestStoreConcurrentReadWriteEvictRace(t *testing.T) {
	dir := t.TempDir()
	// Tight MaxBytes forces continuous background eviction under heavy concurrency.
	s, err := New(Options{
		Dir:              dir,
		MaxBytes:         4 * 1024,
		MaxObjectBytes:   512,
		MaxPendingBytes:  16 * 1024,
		Workers:          4,
		QueueSize:        64,
		CompactThreshold: 1024,
		FlushInterval:    5 * time.Millisecond,
	})
	require.NoError(t, err)

	const numKeys = 80
	payloads := make([][]byte, numKeys)
	hashes := make([]entities.Hash, numKeys)
	for i := 0; i < numKeys; i++ {
		hashes[i] = testHash(i)
		payloads[i] = bytes.Repeat([]byte{byte('a' + i%26)}, 100+(i%5)*50)
	}

	var wg sync.WaitGroup
	// Concurrent async writers, sync writers, readers, and deleters.
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for step := 0; step < 150; step++ {
				idx := (id*31 + step*7) % numKeys
				k := hashes[idx]
				switch step % 5 {
				case 0, 1:
					s.PutAsync(k, "zstd", payloads[idx])
				case 2:
					rc, meta, err := s.Open(k)
					if err == nil {
						data, rerr := io.ReadAll(rc)
						_ = rc.Close()
						assert.NoError(t, rerr)
						assert.Equal(t, payloads[idx], data)
						assert.Equal(t, "zstd", meta)
					} else {
						assert.ErrorIs(t, err, os.ErrNotExist)
					}
				case 3:
					_ = s.Put(ctx, k, "zstd", bytes.NewReader(payloads[idx]))
				case 4:
					if step%15 == 4 {
						_ = s.Delete(k)
					}
				}
			}
		}(g)
	}
	wg.Wait()

	require.NoError(t, s.WaitIdle())
	stats := s.Stats()
	assert.LessOrEqual(t, stats.Bytes, int64(4*1024))
	assert.Equal(t, int64(0), stats.PendingBytes)
	assert.Equal(t, int64(0), stats.PendingWrites)
	assert.Equal(t, int64(0), stats.PutErrors)

	require.NoError(t, s.Close())

	// Verify reopened manifest matches what survived on disk.
	s2, err := New(Options{Dir: dir, MaxBytes: 4 * 1024})
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()

	assert.LessOrEqual(t, s2.Stats().Bytes, int64(4*1024))
	for i := 0; i < numKeys; i++ {
		if s2.Has(hashes[i]) {
			got, meta := readAllFromStore(t, s2, hashes[i])
			assert.Equal(t, payloads[i], got)
			assert.Equal(t, "zstd", meta)
		}
	}
}

func TestStoreSlotFreeListReuse(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 300,
		Workers:  1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	ctx := context.Background()
	payload := bytes.Repeat([]byte{'x'}, 100)
	for i := 0; i < 50; i++ {
		require.NoError(t, s.Put(ctx, testHash(i), "raw", bytes.NewReader(payload)))
		require.NoError(t, s.WaitIdle())
	}

	sh := s.shards[0]
	sh.mu.Lock()
	slotsCap := len(sh.lru.slots)
	sh.mu.Unlock()

	// At most 4 slots should ever be allocated (3 kept + 1 briefly over limit before eviction).
	assert.LessOrEqual(t, slotsCap, 5, "freed slots must be reused instead of growing unboundedly")
	assert.Equal(t, int64(3), s.Stats().Objects)
	assert.Equal(t, int64(300), s.Stats().Bytes)
}

func TestStorePendingMemoryBudgetAndZeroByteAsync(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:             dir,
		MaxBytes:        4096,
		MaxObjectBytes:  1024,
		MaxPendingBytes: 150,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	// Hold 100 bytes in an uncommitted PendingPut.
	pp1, ok := s.StartAsyncPut(testHash(1), "raw")
	require.True(t, ok)
	_, err = pp1.Write(bytes.Repeat([]byte{'a'}, 100))
	require.NoError(t, err)

	// Second PendingPut exceeding remaining 50-byte budget drops without error or blocking.
	pp2, ok := s.StartAsyncPut(testHash(2), "raw")
	require.True(t, ok)
	n, err := pp2.Write(bytes.Repeat([]byte{'b'}, 80))
	require.NoError(t, err)
	assert.Equal(t, 80, n)
	assert.False(t, pp2.Commit())

	// Commit pp1 and verify zero-byte async put also succeeds.
	assert.True(t, pp1.Commit())
	kEmpty := testHash(3)
	assert.True(t, s.PutAsync(kEmpty, "raw", nil))

	require.NoError(t, s.WaitIdle())
	assert.Equal(t, int64(0), s.Stats().PendingBytes)
	assert.True(t, s.Has(testHash(1)))
	assert.False(t, s.Has(testHash(2)))
	got, meta := readAllFromStore(t, s, kEmpty)
	assert.Empty(t, got)
	assert.Equal(t, "raw", meta)
}

func TestStoreCloseDuringConcurrentOps(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 8 * 1024,
		Workers:  2,
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				k := testHash(id*100 + i)
				s.PutAsync(k, "raw", []byte("data"))
				if rc, _, err := s.Open(k); err == nil {
					_, _ = io.ReadAll(rc)
					_ = rc.Close()
				}
				_ = s.Delete(k)
			}
		}(g)
	}

	time.Sleep(5 * time.Millisecond)
	require.NoError(t, s.Close())
	// Second Close is idempotent.
	require.NoError(t, s.Close())
	wg.Wait()

	// Operations after Close fail cleanly.
	_, _, err = s.Open(testHash(0))
	assert.ErrorIs(t, err, ErrStoreClosed)
	assert.ErrorIs(t, s.Put(context.Background(), testHash(0), "raw", bytes.NewReader([]byte("x"))), ErrStoreClosed)
	assert.False(t, s.PutAsync(testHash(0), "raw", []byte("x")))
}

func TestStoreShardedPersistenceAndEviction(t *testing.T) {
	dir := t.TempDir()
	const shards = 16
	s1, err := New(Options{
		Dir:            dir,
		MaxBytes:       shards * 2000,
		MaxObjectBytes: 500,
		Shards:         shards,
	})
	require.NoError(t, err)
	assert.Equal(t, shards, s1.Shards())
	assert.Equal(t, int64(shards*2000), s1.MaxBytes())
	assert.Equal(t, int64(500), s1.MaxObjectBytes())

	ctx := context.Background()
	const numKeys = 160
	hashes := make([]entities.Hash, numKeys)
	payloads := make([][]byte, numKeys)
	for i := 0; i < numKeys; i++ {
		hashes[i] = testHash(i)
		payloads[i] = bytes.Repeat([]byte{byte('a' + i%26)}, 40)
		meta := fmt.Sprintf("enc-%d", i%3)
		require.NoError(t, s1.Put(ctx, hashes[i], meta, bytes.NewReader(payloads[i])))
	}
	require.NoError(t, s1.WaitIdle())

	stats := s1.Stats()
	assert.Equal(t, int64(numKeys), stats.Objects)
	assert.Equal(t, int64(numKeys*40), stats.Bytes)
	assert.Equal(t, int64(shards*2000), stats.MaxBytes)

	// Verify sharded directory layout on disk: shards.meta + shards/00..0f, no root objects/.
	_, err = os.Stat(filepath.Join(dir, layoutFileName))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, "objects"))
	assert.True(t, errors.Is(err, os.ErrNotExist))
	for i := 0; i < shards; i++ {
		_, err = os.Stat(filepath.Join(dir, shardsDirName, fmt.Sprintf("%02x", i)))
		require.NoError(t, err)
	}

	// Verify every key landed in the shard matching its top nibble.
	nonEmptyShards := 0
	for i, sh := range s1.shards {
		sh.mu.Lock()
		n := sh.lru.len()
		sh.mu.Unlock()
		if n > 0 {
			nonEmptyShards++
		}
		entries, err := os.ReadDir(sh.objectsDir)
		require.NoError(t, err)
		prefix := fmt.Sprintf("%x", i)
		for _, e := range entries {
			assert.True(t, len(e.Name()) == 3 && e.Name()[:1] == prefix,
				"shard %02x should only contain %sxx subdirs, got %s", i, prefix, e.Name())
		}
	}
	assert.Greater(t, nonEmptyShards, 1)

	require.NoError(t, s1.Close())

	// Reopen in parallel with smaller MaxBytes so shards trim excess on startup.
	s2, err := New(Options{
		Dir:      dir,
		MaxBytes: shards * 160,
		Shards:   shards,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()

	require.NoError(t, s2.WaitIdle())
	stats2 := s2.Stats()
	assert.LessOrEqual(t, stats2.Bytes, int64(shards*160))
	assert.Greater(t, stats2.Objects, int64(0))
	assert.Greater(t, stats2.Evictions, int64(0))

	surviving := 0
	for i := 0; i < numKeys; i++ {
		if s2.Has(hashes[i]) {
			surviving++
			got, meta := readAllFromStore(t, s2, hashes[i])
			assert.Equal(t, payloads[i], got)
			assert.Equal(t, fmt.Sprintf("enc-%d", i%3), meta)
		}
	}
	assert.Equal(t, int(stats2.Objects), surviving)
}

func TestStoreShardedLayoutValidation(t *testing.T) {
	// Invalid shard counts.
	for _, bad := range []int{-1, 3, 5, 512} {
		_, err := New(Options{Dir: t.TempDir(), MaxBytes: 1024, Shards: bad})
		require.Error(t, err)
	}

	// MaxBytes smaller than shard count is rejected.
	_, err := New(Options{Dir: t.TempDir(), MaxBytes: 8, Shards: 16})
	require.Error(t, err)

	// Reopening a sharded store with a different shard count fails clearly.
	shardedDir := t.TempDir()
	s, err := New(Options{Dir: shardedDir, MaxBytes: 16 * 1024, Shards: 16})
	require.NoError(t, err)

	// Top-level exclusive lock prevents concurrent opens.
	_, err = New(Options{Dir: shardedDir, MaxBytes: 16 * 1024, Shards: 16})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already locked")
	require.NoError(t, s.Close())

	_, err = New(Options{Dir: shardedDir, MaxBytes: 16 * 1024, Shards: 8})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "initialized with 16 shards")

	_, err = New(Options{Dir: shardedDir, MaxBytes: 16 * 1024, Shards: 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "initialized with 16 shards")

	// Opening an existing single-shard store with Shards > 1 fails clearly.
	singleDir := t.TempDir()
	s1, err := New(Options{Dir: singleDir, MaxBytes: 4096, Shards: 1})
	require.NoError(t, err)
	require.NoError(t, s1.Close())

	_, err = New(Options{Dir: singleDir, MaxBytes: 4096, Shards: 16})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "initialized with 1 shard")
}

func TestStoreShardedSharedPendingBudget(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:             dir,
		MaxBytes:        16 * 1024,
		MaxObjectBytes:  1024,
		MaxPendingBytes: 150,
		Shards:          16,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	// Craft two keys guaranteed to route to different shards.
	var kShard0, kShard1 entities.Hash
	kShard0[0] = 0x00
	kShard1[0] = 0x10
	require.NotEqual(t, s.shardFor(kShard0), s.shardFor(kShard1))

	pp1, ok := s.StartAsyncPut(kShard0, "raw")
	require.True(t, ok)
	_, err = pp1.Write(bytes.Repeat([]byte{'a'}, 100))
	require.NoError(t, err)
	assert.Equal(t, int64(100), s.Stats().PendingBytes)

	// Another shard shares the same global 150-byte pending budget.
	pp2, ok := s.StartAsyncPut(kShard1, "raw")
	require.True(t, ok)
	_, err = pp2.Write(bytes.Repeat([]byte{'b'}, 80))
	require.NoError(t, err)
	assert.False(t, pp2.Commit())

	assert.True(t, pp1.Commit())
	require.NoError(t, s.WaitIdle())
	assert.Equal(t, int64(0), s.Stats().PendingBytes)
	assert.True(t, s.Has(kShard0))
	assert.False(t, s.Has(kShard1))
}

func TestStoreShardedConcurrentRace(t *testing.T) {
	dir := t.TempDir()
	const shards = 16
	s, err := New(Options{
		Dir:              dir,
		MaxBytes:         shards * 512,
		MaxObjectBytes:   256,
		MaxPendingBytes:  16 * 1024,
		Shards:           shards,
		CompactThreshold: 256,
		FlushInterval:    5 * time.Millisecond,
	})
	require.NoError(t, err)

	const numKeys = 160
	payloads := make([][]byte, numKeys)
	hashes := make([]entities.Hash, numKeys)
	for i := 0; i < numKeys; i++ {
		hashes[i] = testHash(i)
		payloads[i] = bytes.Repeat([]byte{byte('a' + i%26)}, 60+(i%4)*40)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for step := 0; step < 150; step++ {
				idx := (id*37 + step*11) % numKeys
				k := hashes[idx]
				switch step % 5 {
				case 0, 1:
					s.PutAsync(k, "zstd", payloads[idx])
				case 2:
					rc, meta, err := s.Open(k)
					if err == nil {
						data, rerr := io.ReadAll(rc)
						_ = rc.Close()
						assert.NoError(t, rerr)
						assert.Equal(t, payloads[idx], data)
						assert.Equal(t, "zstd", meta)
					} else {
						assert.ErrorIs(t, err, os.ErrNotExist)
					}
				case 3:
					_ = s.Put(ctx, k, "zstd", bytes.NewReader(payloads[idx]))
				case 4:
					if step%15 == 4 {
						_ = s.Delete(k)
					}
				}
			}
		}(g)
	}
	wg.Wait()

	require.NoError(t, s.WaitIdle())
	stats := s.Stats()
	assert.LessOrEqual(t, stats.Bytes, int64(shards*512))
	assert.Equal(t, int64(0), stats.PendingBytes)
	assert.Equal(t, int64(0), stats.PendingWrites)
	assert.Equal(t, int64(0), stats.PutErrors)

	require.NoError(t, s.Close())

	// Parallel reopen verifies every surviving shard entry matches disk.
	s2, err := New(Options{Dir: dir, MaxBytes: shards * 512, Shards: shards})
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()

	assert.LessOrEqual(t, s2.Stats().Bytes, int64(shards*512))
	for i := 0; i < numKeys; i++ {
		if s2.Has(hashes[i]) {
			got, meta := readAllFromStore(t, s2, hashes[i])
			assert.Equal(t, payloads[i], got)
			assert.Equal(t, "zstd", meta)
		}
	}
}

func TestStoreShardedCloseDuringConcurrentOps(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		Dir:      dir,
		MaxBytes: 16 * 1024,
		Shards:   16,
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				k := testHash(id*100 + i)
				s.PutAsync(k, "raw", []byte("data"))
				if rc, _, err := s.Open(k); err == nil {
					_, _ = io.ReadAll(rc)
					_ = rc.Close()
				}
				_ = s.Delete(k)
			}
		}(g)
	}

	time.Sleep(5 * time.Millisecond)
	var closeWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			assert.NoError(t, s.Close())
		}()
	}
	closeWG.Wait()
	wg.Wait()

	_, _, err = s.Open(testHash(0))
	assert.ErrorIs(t, err, ErrStoreClosed)
	assert.ErrorIs(t, s.Put(context.Background(), testHash(0), "raw", bytes.NewReader([]byte("x"))), ErrStoreClosed)
	assert.False(t, s.PutAsync(testHash(0), "raw", []byte("x")))
}
