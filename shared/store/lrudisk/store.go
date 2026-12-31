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

// Package lrudisk implements a manifest-backed local-disk LRU object store with
// a configurable maximum byte volume, optional hash-prefix sharding for
// parallel startup and compaction, and asynchronous background writes,
// eviction, and manifest persistence.
package lrudisk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"

	"github.com/google/abfs/shared/entities"
)

const (
	defaultLevels           = 2
	defaultShards           = 1
	maxShards               = 256
	defaultWorkers          = 4
	defaultQueueSize        = 4096
	defaultMaxPendingBytes  = 256 * 1024 * 1024 // 256 MiB
	defaultFlushInterval    = 1 * time.Second
	defaultCompactThreshold = 16 * 1024 * 1024 // 16 MiB

	walChanSize       = 16384
	touchChanSize     = 16384
	minShardQueueSize = 64
	minShardEventChan = 256

	dirPerms       = 0700
	lockFileName   = "store.lock"
	layoutFileName = "shards.meta"
	shardsDirName  = "shards"
)

var (
	// ErrObjectTooLarge is returned by Put when an object exceeds MaxObjectBytes or MaxBytes.
	ErrObjectTooLarge = errors.New("lrudisk: object exceeds maximum allowed size")
	// ErrStoreClosed is returned when operating on a closed Store.
	ErrStoreClosed = errors.New("lrudisk: store is closed")
)

// Options configures an lrudisk.Store.
type Options struct {
	// Dir is the root directory for the store (required).
	Dir string
	// MaxBytes is the maximum total volume in bytes of stored objects (required, > 0).
	MaxBytes int64
	// Shards is the number of independent hash-partitioned LRU shards (must be a
	// power of 2 in [1, 256]; defaults to 1). Each shard owns its own in-memory
	// LRU index, manifest snapshot/WAL, and background loops, enabling parallel
	// startup loading, concurrent compaction, and reduced lock contention.
	Shards int
	// Levels is the subdirectory sharding depth under objects/ (2 or 3; defaults to 2).
	Levels int
	// MaxObjectBytes is the maximum size of any single stored object.
	// If <= 0 or larger than a shard's MaxBytes share, it is clamped to that share.
	MaxObjectBytes int64
	// Workers is the total number of background disk writer goroutines across all
	// shards (defaults to 4 for 1 shard, or 1 per shard when Shards > 1).
	Workers int
	// QueueSize is the total capacity of the async write queues across all shards
	// (defaults to 4096).
	QueueSize int
	// MaxPendingBytes bounds total in-flight memory buffered across all active
	// PendingPuts and queued async writes across all shards (defaults to 256 MiB).
	MaxPendingBytes int64
	// FlushInterval controls how frequently buffered manifest WAL writes are
	// flushed to disk (defaults to 1s).
	FlushInterval time.Duration
	// CompactThreshold is the per-shard WAL size in bytes that triggers background
	// manifest snapshotting and WAL truncation (defaults to 16 MiB).
	CompactThreshold int64
	// Fsync enables fsync on object files, directories, and WAL flushes.
	// Defaults to false for low-latency caching.
	Fsync bool
}

// Stats holds point-in-time metrics for a Store.
type Stats struct {
	Objects          int64
	Bytes            int64
	MaxBytes         int64
	Hits             int64
	Misses           int64
	Puts             int64
	PutDropped       int64
	PutErrors        int64
	Evictions        int64
	EvictedBytes     int64
	PendingWrites    int64
	PendingBytes     int64
	ManifestCompacts int64
}

// Store is a concurrency-safe local-disk LRU store bounded by total byte volume.
// Object metadata and LRU order are maintained in memory and persisted via a
// binary snapshot + WAL manifest so restarts never scan the objects directory.
// When configured with Shards > 1, Store partitions keys by hash prefix across
// independent shards that load, serve, evict, and compact concurrently under a
// single top-level directory lock and shared pending-memory budget.
type Store struct {
	dir            string
	maxBytes       int64
	maxObjectBytes int64
	fileLock       *flock.Flock

	shards     []*shard
	shardShift uint

	pendingBytes atomic.Int64

	closeMu sync.Mutex
	closed  bool
}

// New opens or creates a manifest-backed local-disk LRU Store at opts.Dir.
func New(opts Options) (*Store, error) {
	if opts.Dir == "" {
		return nil, errors.New("lrudisk: Dir is required")
	}
	if opts.MaxBytes <= 0 {
		return nil, fmt.Errorf("lrudisk: MaxBytes must be > 0, got %d", opts.MaxBytes)
	}
	shards := opts.Shards
	if shards == 0 {
		shards = defaultShards
	}
	if shards < 1 || shards > maxShards || (shards&(shards-1)) != 0 {
		return nil, fmt.Errorf("lrudisk: Shards must be a power of 2 between 1 and %d, got %d", maxShards, shards)
	}
	if opts.MaxBytes < int64(shards) {
		return nil, fmt.Errorf("lrudisk: MaxBytes (%d) must be >= Shards (%d)", opts.MaxBytes, shards)
	}
	levels := opts.Levels
	if levels == 0 {
		levels = defaultLevels
	}
	if levels != 2 && levels != 3 {
		return nil, fmt.Errorf("lrudisk: unsupported Levels %d (must be 2 or 3)", levels)
	}

	baseShardMaxBytes := opts.MaxBytes / int64(shards)
	remBytes := opts.MaxBytes % int64(shards)

	maxObjBytes := opts.MaxObjectBytes
	if maxObjBytes <= 0 || maxObjBytes > baseShardMaxBytes {
		maxObjBytes = baseShardMaxBytes
	}

	var perShardWorkers int
	if opts.Workers <= 0 {
		if shards == 1 {
			perShardWorkers = defaultWorkers
		} else {
			perShardWorkers = 1
		}
	} else {
		perShardWorkers = (opts.Workers + shards - 1) / shards
	}

	var perShardQueue int
	if opts.QueueSize <= 0 {
		perShardQueue = defaultQueueSize / shards
		if perShardQueue < minShardQueueSize {
			perShardQueue = minShardQueueSize
		}
	} else {
		perShardQueue = (opts.QueueSize + shards - 1) / shards
	}

	perShardWalChan := walChanSize / shards
	if perShardWalChan < minShardEventChan {
		perShardWalChan = minShardEventChan
	}
	perShardTouchChan := touchChanSize / shards
	if perShardTouchChan < minShardEventChan {
		perShardTouchChan = minShardEventChan
	}

	maxPendingBytes := opts.MaxPendingBytes
	if maxPendingBytes <= 0 {
		maxPendingBytes = defaultMaxPendingBytes
	}
	flushInterval := opts.FlushInterval
	if flushInterval <= 0 {
		flushInterval = defaultFlushInterval
	}
	compactThreshold := opts.CompactThreshold
	if compactThreshold <= 0 {
		compactThreshold = defaultCompactThreshold
	}

	if err := os.MkdirAll(opts.Dir, dirPerms); err != nil {
		return nil, fmt.Errorf("lrudisk: create store dir: %w", err)
	}

	fl := flock.New(filepath.Join(opts.Dir, lockFileName))
	locked, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("lrudisk: lock store dir: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("lrudisk: store directory %q is already locked by another process", opts.Dir)
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = fl.Unlock()
		}
	}()

	if err := prepareShardLayout(opts.Dir, shards, opts.Fsync); err != nil {
		return nil, err
	}

	s := &Store{
		dir:            opts.Dir,
		maxBytes:       opts.MaxBytes,
		maxObjectBytes: maxObjBytes,
		fileLock:       fl,
		shards:         make([]*shard, shards),
		shardShift:     uint(8 - bits.TrailingZeros(uint(shards))),
	}

	buildConfig := func(i int) shardConfig {
		shardDir := opts.Dir
		if shards > 1 {
			shardDir = filepath.Join(opts.Dir, shardsDirName, fmt.Sprintf("%02x", i))
		}
		shardMaxBytes := baseShardMaxBytes
		if int64(i) < remBytes {
			shardMaxBytes++
		}
		return shardConfig{
			dir:              shardDir,
			levels:           levels,
			maxBytes:         shardMaxBytes,
			maxObjectBytes:   maxObjBytes,
			maxPendingBytes:  maxPendingBytes,
			pendingBytes:     &s.pendingBytes,
			workers:          perShardWorkers,
			queueSize:        perShardQueue,
			walChanSize:      perShardWalChan,
			touchChanSize:    perShardTouchChan,
			flushInterval:    flushInterval,
			compactThreshold: compactThreshold,
			fsync:            opts.Fsync,
		}
	}

	if shards == 1 {
		sh, err := newShard(buildConfig(0))
		if err != nil {
			return nil, err
		}
		s.shards[0] = sh
	} else {
		errs := make([]error, shards)
		var nextIdx atomic.Int32
		concurrency := runtime.GOMAXPROCS(0) * 2
		if concurrency < 8 {
			concurrency = 8
		}
		if concurrency > shards {
			concurrency = shards
		}

		var wg sync.WaitGroup
		for w := 0; w < concurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= shards {
						return
					}
					sh, err := newShard(buildConfig(idx))
					if err != nil {
						errs[idx] = fmt.Errorf("shard %02x: %w", idx, err)
						continue
					}
					s.shards[idx] = sh
				}
			}()
		}
		wg.Wait()

		if initErr := errors.Join(errs...); initErr != nil {
			closeShardsParallel(s.shards)
			return nil, initErr
		}
	}

	cleanupLock = false
	return s, nil
}

func prepareShardLayout(dir string, shards int, fsyncDir bool) error {
	layoutPath := filepath.Join(dir, layoutFileName)
	data, err := os.ReadFile(layoutPath)
	if err == nil {
		stored, parseErr := parseShardLayout(data)
		if parseErr != nil {
			return fmt.Errorf("lrudisk: invalid shard layout file %s: %w", layoutPath, parseErr)
		}
		if stored != shards {
			return fmt.Errorf("lrudisk: store directory %q was initialized with %d shards, cannot open with %d", dir, stored, shards)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("lrudisk: read shard layout file %s: %w", layoutPath, err)
	}

	shardsDir := filepath.Join(dir, shardsDirName)
	if _, statErr := os.Stat(shardsDir); statErr == nil {
		return fmt.Errorf("lrudisk: store directory %q contains %s/ without %s", dir, shardsDirName, layoutFileName)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("lrudisk: stat %s: %w", shardsDir, statErr)
	}

	if shards == 1 {
		return nil
	}

	// Refuse to overlay a sharded layout onto an existing single-shard store.
	for _, legacyName := range []string{"objects", manifestSnapName, manifestWALName} {
		p := filepath.Join(dir, legacyName)
		if _, statErr := os.Stat(p); statErr == nil {
			return fmt.Errorf("lrudisk: store directory %q was initialized with 1 shard, cannot open with %d", dir, shards)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("lrudisk: stat %s: %w", p, statErr)
		}
	}

	return writeShardLayout(dir, layoutPath, shards, fsyncDir)
}

func parseShardLayout(data []byte) (int, error) {
	line := strings.TrimSpace(string(data))
	val, ok := strings.CutPrefix(line, "shards=")
	if !ok {
		return 0, fmt.Errorf("unexpected format %q", line)
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 1 || n > maxShards || (n&(n-1)) != 0 {
		return 0, fmt.Errorf("invalid shard count %q", val)
	}
	return n, nil
}

func writeShardLayout(dir, layoutPath string, shards int, fsyncDir bool) (retErr error) {
	tmpPath := layoutPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("lrudisk: create shard layout file: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := fmt.Fprintf(f, "shards=%d\n", shards); err != nil {
		return fmt.Errorf("lrudisk: write shard layout file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("lrudisk: sync shard layout file: %w", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("lrudisk: close shard layout file: %w", err)
	}
	if err := os.Rename(tmpPath, layoutPath); err != nil {
		return fmt.Errorf("lrudisk: rename shard layout file: %w", err)
	}
	if fsyncDir {
		if err := syncDir(dir); err != nil {
			return fmt.Errorf("lrudisk: sync store dir: %w", err)
		}
	}
	return nil
}

func closeShardsParallel(shards []*shard) []error {
	errs := make([]error, len(shards))
	if len(shards) == 1 {
		if shards[0] != nil {
			errs[0] = shards[0].close()
		}
		return errs
	}
	var wg sync.WaitGroup
	for i, sh := range shards {
		if sh == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, sh *shard) {
			defer wg.Done()
			errs[idx] = sh.close()
		}(i, sh)
	}
	wg.Wait()
	return errs
}

func (s *Store) shardFor(key entities.Hash) *shard {
	return s.shards[int(key[0])>>s.shardShift]
}

func (s *Store) objectPath(key entities.Hash) string {
	return s.shardFor(key).objectPath(key)
}

// Shards returns the configured number of shards.
func (s *Store) Shards() int {
	return len(s.shards)
}

// MaxBytes returns the configured maximum total byte volume of the store.
func (s *Store) MaxBytes() int64 {
	return s.maxBytes
}

// MaxObjectBytes returns the configured maximum single-object byte size.
func (s *Store) MaxObjectBytes() int64 {
	return s.maxObjectBytes
}

// Has reports whether key is currently tracked in the in-memory manifest without
// modifying LRU order or performing disk I/O.
func (s *Store) Has(key entities.Hash) bool {
	return s.shardFor(key).has(key)
}

// Open opens the cached object for reading and returns its reader and stored
// metadata string. Cache misses return os.ErrNotExist with zero disk I/O.
func (s *Store) Open(key entities.Hash) (io.ReadCloser, string, error) {
	return s.shardFor(key).open(key)
}

// Put synchronously stores the contents of r under key with the given metadata.
// Eviction and manifest persistence still run in the background.
func (s *Store) Put(ctx context.Context, key entities.Hash, meta string, r io.Reader) error {
	return s.shardFor(key).put(ctx, key, meta, r)
}

// StartAsyncPut reserves a deduplicated slot to capture an object stream in
// memory and persist it in the background. It returns (nil, false) without
// blocking if the store is closed, the key is already cached or in flight, or
// the pending memory budget is exhausted.
func (s *Store) StartAsyncPut(key entities.Hash, meta string) (*PendingPut, bool) {
	return s.shardFor(key).startAsyncPut(key, meta)
}

// PutAsync copies data and schedules an asynchronous background write without
// blocking the caller. Returns true if accepted into the background queue.
func (s *Store) PutAsync(key entities.Hash, meta string, data []byte) bool {
	return s.shardFor(key).putAsync(key, meta, data)
}

// Delete removes key from the LRU index and disk.
func (s *Store) Delete(key entities.Hash) error {
	return s.shardFor(key).delete(key)
}

// WaitIdle waits for all currently queued async writes, pending evictions, and
// buffered manifest WAL writes across all shards to finish.
func (s *Store) WaitIdle() error {
	if len(s.shards) == 1 {
		return s.shards[0].waitIdle()
	}
	errs := make([]error, len(s.shards))
	var wg sync.WaitGroup
	for i, sh := range s.shards {
		wg.Add(1)
		go func(idx int, sh *shard) {
			defer wg.Done()
			errs[idx] = sh.waitIdle()
		}(i, sh)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Stats returns a point-in-time snapshot of store usage and counters aggregated
// across all shards.
func (s *Store) Stats() Stats {
	if len(s.shards) == 1 {
		return s.shards[0].stats()
	}
	total := Stats{
		MaxBytes:     s.maxBytes,
		PendingBytes: s.pendingBytes.Load(),
	}
	for _, sh := range s.shards {
		st := sh.stats()
		total.Objects += st.Objects
		total.Bytes += st.Bytes
		total.Hits += st.Hits
		total.Misses += st.Misses
		total.Puts += st.Puts
		total.PutDropped += st.PutDropped
		total.PutErrors += st.PutErrors
		total.Evictions += st.Evictions
		total.EvictedBytes += st.EvictedBytes
		total.PendingWrites += st.PendingWrites
		total.ManifestCompacts += st.ManifestCompacts
	}
	return total
}

// Close drains queued background writes, performs a final eviction check,
// snapshots every shard's manifest cleanly in parallel, and releases the
// directory lock.
func (s *Store) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	errs := closeShardsParallel(s.shards)
	if err := s.fileLock.Unlock(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
