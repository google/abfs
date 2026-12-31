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
	"fmt"
	"log"
	"os"
	"sync"

	"github.com/dgraph-io/badger/v4"

	"github.com/google/abfs/shared/entities"
)

// LocalCache persists node-local flattened DeepTree file lists
// ("d#<20B-treeHash>") in BadgerDB v4.
type LocalCache struct {
	// mu acts as a lifecycle drain gate: active Badger View/Update operations
	// acquire RLock so they run concurrently, while Close acquires Lock
	// exclusively to drain active operations and publish closed/closeErr.
	mu       sync.RWMutex
	closed   bool
	closeErr error
	db       *badger.DB
}

var _ FlatDeepTreeCache = (*LocalCache)(nil)

// NewLocalCache opens or creates a disk-backed LocalCache at dir.
// Callers must pass a non-empty dir; use NewInMemoryLocalCache for tests.
func NewLocalCache(dir string) (*LocalCache, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: local cache dir must be non-empty", ErrInvalidIndexInput)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("creating search local cache dir: %w", err)
	}
	return openLocalCache(badger.DefaultOptions(dir))
}

// NewInMemoryLocalCache opens an ephemeral in-memory BadgerDB LocalCache
// intended for tests.
func NewInMemoryLocalCache() (*LocalCache, error) {
	return openLocalCache(badger.DefaultOptions("").WithInMemory(true))
}

func openLocalCache(opts badger.Options) (*LocalCache, error) {
	opts = opts.WithLogger(badgerErrorLogger{}).WithDetectConflicts(false)
	db, err := badger.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("opening badger search local cache: %w", err)
	}
	return &LocalCache{db: db}, nil
}

// badgerErrorLogger forwards BadgerDB errors and warnings to the standard
// logger while silencing verbose Info/Debug output.
type badgerErrorLogger struct{}

func (badgerErrorLogger) Errorf(f string, v ...any) {
	log.Printf("[search-local-cache] ERROR: "+f, v...)
}
func (badgerErrorLogger) Warningf(f string, v ...any) {
	log.Printf("[search-local-cache] WARN: "+f, v...)
}
func (badgerErrorLogger) Infof(string, ...any)  {}
func (badgerErrorLogger) Debugf(string, ...any) {}

func flatDeepTreeKey(treeHash entities.Hash) []byte {
	b := make([]byte, 2+len(treeHash))
	b[0] = 'd'
	b[1] = '#'
	copy(b[2:], treeHash[:])
	return b
}

// FlatDeepTree returns the cached flattened file list for treeHash, or
// (nil, false, nil) on a cache miss.
func (c *LocalCache) FlatDeepTree(ctx context.Context, treeHash entities.Hash) (*FlatDeepTree, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if treeHash.IsZero() {
		return nil, false, fmt.Errorf("%w: empty tree hash", ErrInvalidIndexInput)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, false, ErrStoreClosed
	}
	var flat FlatDeepTree
	err := c.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(flatDeepTreeKey(treeHash))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			if err := json.Unmarshal(val, &flat); err != nil {
				return fmt.Errorf("%w: flat DeepTree %s: %v", ErrCorruptIndex, treeHash, err)
			}
			if flat.TreeHash != treeHash {
				return fmt.Errorf("%w: flat DeepTree %s has embedded tree hash %s", ErrCorruptIndex, treeHash, flat.TreeHash)
			}
			return nil
		})
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &flat, true, nil
}

// PutFlatDeepTree persists flat under "d#<treeHash>".
func (c *LocalCache) PutFlatDeepTree(ctx context.Context, flat *FlatDeepTree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if flat == nil || flat.TreeHash.IsZero() {
		return fmt.Errorf("%w: flat DeepTree must be non-nil with non-zero tree hash", ErrInvalidIndexInput)
	}
	b, err := json.Marshal(flat)
	if err != nil {
		return err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return ErrStoreClosed
	}
	return c.db.Update(func(txn *badger.Txn) error {
		return txn.Set(flatDeepTreeKey(flat.TreeHash), b)
	})
}

// Close drains active cache calls and closes the underlying BadgerDB instance.
// Safe to call multiple times.
func (c *LocalCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.closeErr = c.db.Close()
	}
	return c.closeErr
}
