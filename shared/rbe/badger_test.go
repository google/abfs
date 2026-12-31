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

package rbe

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/rbe/model"
)

func TestBadgerIdentityStore(t *testing.T) {
	tempDir := t.TempDir()
	store, err := NewBadgerIdentityStore(filepath.Join(tempDir, "identity"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	hash1 := entities.NewHash("a0423896973644771497bdc03eb99d5281615b51")
	node1 := model.Node{
		Digest: model.Digest{
			SHA256: "sha256-1111",
			Size:   100,
		},
		Type: model.NodeTypeFile,
	}

	// Test single Put & Get
	err = store.Put(hash1, node1)
	require.NoError(t, err)

	gotNode, found, err := store.Get(hash1)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, node1, gotNode)

	// Test Get not found
	hashMissing := entities.NewHash("ffffffffffffffffffffffffffffffffffffffff")
	_, found, err = store.Get(hashMissing)
	require.NoError(t, err)
	assert.False(t, found)

	// Test PutMany
	hash2 := entities.NewHash("b0423896973644771497bdc03eb99d5281615b52")
	hash3 := entities.NewHash("c0423896973644771497bdc03eb99d5281615b53")
	node2 := model.Node{
		Digest: model.Digest{
			SHA256: "sha256-2222",
			Size:   200,
		},
		Type: model.NodeTypeDirectory,
	}
	node3 := model.Node{
		Digest: model.Digest{
			SHA256: "sha256-3333",
			Size:   300,
		},
		Type: model.NodeTypeSymlink,
	}

	entries := []IdentityEntry{
		{SHA1: hash2, Node: node2},
		{SHA1: hash3, Node: node3},
	}
	err = store.PutMany(entries)
	require.NoError(t, err)

	gotNode2, found, err := store.Get(hash2)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, node2, gotNode2)

	gotNode3, found, err := store.Get(hash3)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, node3, gotNode3)
}

func TestBadgerIdentityStoreConcurrentClose(t *testing.T) {
	store, err := NewBadgerIdentityStore(filepath.Join(t.TempDir(), "identity"))
	require.NoError(t, err)

	hashFor := func(i uint64) entities.Hash {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], i)
		return entities.Hash(sha1.Sum(buf[:]))
	}
	seedHash := hashFor(0)
	seedNode := model.Node{
		Digest: model.Digest{SHA256: "sha256-seed", Size: 42},
		Type:   model.NodeTypeFile,
	}
	require.NoError(t, store.Put(seedHash, seedNode))

	var opsCompleted atomic.Int64
	ready := make(chan struct{})
	var readyOnce sync.Once
	markOp := func() {
		if opsCompleted.Add(1) >= 40 {
			readyOnce.Do(func() { close(ready) })
		}
	}

	errCh := make(chan error, 64)
	var wg sync.WaitGroup

	// Concurrent Get workers.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				_, _, err := store.Get(seedHash)
				if err != nil {
					if !errors.Is(err, badger.ErrDBClosed) {
						errCh <- fmt.Errorf("unexpected Get error: %w", err)
					}
					return
				}
				markOp()
			}
		}()
	}

	// Concurrent Put workers.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(workerID uint64) {
			defer wg.Done()
			for i := uint64(1); i <= 500; i++ {
				h := hashFor(workerID*1000 + i)
				err := store.Put(h, seedNode)
				if err != nil {
					if !errors.Is(err, badger.ErrDBClosed) {
						errCh <- fmt.Errorf("unexpected Put error: %w", err)
					}
					return
				}
				markOp()
			}
		}(uint64(w + 1))
	}

	// Concurrent PutMany workers.
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(workerID uint64) {
			defer wg.Done()
			for i := uint64(1); i <= 200; i++ {
				entries := []IdentityEntry{
					{SHA1: hashFor(100000 + workerID*1000 + i*2), Node: seedNode},
					{SHA1: hashFor(100000 + workerID*1000 + i*2 + 1), Node: seedNode},
				}
				err := store.PutMany(entries)
				if err != nil {
					if !errors.Is(err, badger.ErrDBClosed) {
						errCh <- fmt.Errorf("unexpected PutMany error: %w", err)
					}
					return
				}
				markOp()
			}
		}(uint64(w + 1))
	}

	<-ready

	// Close concurrently from two goroutines to verify idempotency and synchronization.
	var closeWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			if err := store.Close(); err != nil {
				errCh <- fmt.Errorf("unexpected Close error: %w", err)
			}
		}()
	}

	closeWG.Wait()
	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}

	// Post-close operations must cleanly fail with badger.ErrDBClosed and repeat Close must be a no-op.
	_, _, err = store.Get(seedHash)
	require.ErrorIs(t, err, badger.ErrDBClosed)
	require.ErrorIs(t, store.Put(seedHash, seedNode), badger.ErrDBClosed)
	require.ErrorIs(t, store.PutMany([]IdentityEntry{{SHA1: seedHash, Node: seedNode}}), badger.ErrDBClosed)
	require.NoError(t, store.Close())
}
