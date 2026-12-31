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
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/abfs/shared/entities"
)

type writeTask struct {
	key             entities.Hash
	meta            string
	data            []byte
	reserved        int64
	inFlightTracked bool
}

type shardConfig struct {
	dir              string
	levels           int
	maxBytes         int64
	maxObjectBytes   int64
	maxPendingBytes  int64
	pendingBytes     *atomic.Int64
	workers          int
	queueSize        int
	walChanSize      int
	touchChanSize    int
	flushInterval    time.Duration
	compactThreshold int64
	fsync            bool
}

// shard is an independent manifest-backed local-disk LRU partition. A Store
// composes one or more shards under a single top-level directory lock and
// shared pending-memory budget.
type shard struct {
	dir              string
	objectsDir       string
	tmpDir           string
	levels           int
	maxBytes         int64
	maxObjectBytes   int64
	maxPendingBytes  int64
	flushInterval    time.Duration
	compactThreshold int64
	fsync            bool

	// Lock ordering invariant:
	//   writeMu -> fileLocks[stripe] -> mu
	// Never acquire a lock earlier in this chain while holding a later one.
	writeMu   sync.RWMutex
	closed    bool
	fileLocks [256]sync.Mutex

	mu             sync.Mutex
	lru            *lruIndex
	seq            uint64
	inFlight       map[entities.Hash]struct{}
	manifestClosed bool

	knownDirs [4096]atomic.Bool

	writeCh chan writeTask
	writeWG sync.WaitGroup

	idleMu       sync.Mutex
	idleCond     *sync.Cond
	activeWrites int64

	evictCh     chan struct{}
	evictSyncCh chan chan struct{}
	evictStopCh chan struct{}
	evictDone   chan struct{}
	evictWG     sync.WaitGroup

	walCh            chan walEvent
	touchCh          chan walEvent
	manifestSyncCh   chan chan error
	manifestDone     chan struct{}
	manifestWG       sync.WaitGroup
	manifestCloseErr error

	hits             atomic.Int64
	misses           atomic.Int64
	puts             atomic.Int64
	putDropped       atomic.Int64
	putErrors        atomic.Int64
	evictions        atomic.Int64
	evictedBytes     atomic.Int64
	pendingBytes     *atomic.Int64
	manifestCompacts atomic.Int64
}

func newShard(cfg shardConfig) (*shard, error) {
	objectsDir := filepath.Join(cfg.dir, "objects")
	tmpDir := filepath.Join(cfg.dir, "tmp")
	if err := os.MkdirAll(objectsDir, dirPerms); err != nil {
		return nil, fmt.Errorf("lrudisk: create objects dir: %w", err)
	}

	// Clean any incomplete temp files from a prior crash without scanning objects/.
	if err := os.RemoveAll(tmpDir); err != nil {
		return nil, fmt.Errorf("lrudisk: clean tmp dir: %w", err)
	}
	if err := os.MkdirAll(tmpDir, dirPerms); err != nil {
		return nil, fmt.Errorf("lrudisk: create tmp dir: %w", err)
	}

	s := &shard{
		dir:              cfg.dir,
		objectsDir:       objectsDir,
		tmpDir:           tmpDir,
		levels:           cfg.levels,
		maxBytes:         cfg.maxBytes,
		maxObjectBytes:   cfg.maxObjectBytes,
		maxPendingBytes:  cfg.maxPendingBytes,
		pendingBytes:     cfg.pendingBytes,
		flushInterval:    cfg.flushInterval,
		compactThreshold: cfg.compactThreshold,
		fsync:            cfg.fsync,
		lru:              newLRUIndex(),
		inFlight:         make(map[entities.Hash]struct{}),
		writeCh:          make(chan writeTask, cfg.queueSize),
		evictCh:          make(chan struct{}, 1),
		evictSyncCh:      make(chan chan struct{}),
		evictStopCh:      make(chan struct{}),
		evictDone:        make(chan struct{}),
		walCh:            make(chan walEvent, cfg.walChanSize),
		touchCh:          make(chan walEvent, cfg.touchChanSize),
		manifestSyncCh:   make(chan chan error),
		manifestDone:     make(chan struct{}),
	}
	s.idleCond = sync.NewCond(&s.idleMu)

	maxSeq, walValidBytes, persistedMetas, err := s.loadManifest()
	if err != nil {
		return nil, err
	}
	s.seq = maxSeq

	walFile, err := os.OpenFile(s.walPath(), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("lrudisk: open manifest WAL: %w", err)
	}

	s.manifestWG.Add(1)
	go s.manifestLoop(walFile, walValidBytes, persistedMetas)

	s.evictWG.Add(1)
	go s.evictLoop()

	for i := 0; i < cfg.workers; i++ {
		s.writeWG.Add(1)
		go s.writeWorker()
	}

	// If MaxBytes was lowered since the previous run, trim excess in the background.
	if s.lru.totalBytes > s.maxBytes {
		s.signalEvict()
	}

	return s, nil
}

func (s *shard) fileLockFor(key entities.Hash) *sync.Mutex {
	// Use key[1] rather than key[0] because Store routes shards by key[0].
	return &s.fileLocks[key[1]]
}

func (s *shard) objectPath(key entities.Hash) string {
	hex := key.String()
	switch s.levels {
	case 2:
		return filepath.Join(s.objectsDir, hex[:3], hex[3:])
	case 3:
		return filepath.Join(s.objectsDir, hex[:3], hex[3:6], hex[6:])
	default:
		panic("lrudisk: unexpected levels value")
	}
}

func (s *shard) ensureParentDir(finalPath string, key entities.Hash) error {
	if s.levels == 2 {
		dirIdx := (int(key[0]) << 4) | int(key[1]>>4)
		if s.knownDirs[dirIdx].Load() {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(finalPath), dirPerms); err != nil {
			return err
		}
		s.knownDirs[dirIdx].Store(true)
		return nil
	}
	return os.MkdirAll(filepath.Dir(finalPath), dirPerms)
}

func (s *shard) has(key entities.Hash) bool {
	s.mu.Lock()
	ok := !s.manifestClosed && s.lru.has(key)
	s.mu.Unlock()
	return ok
}

func (s *shard) open(key entities.Hash) (io.ReadCloser, string, error) {
	s.mu.Lock()
	if s.manifestClosed {
		s.mu.Unlock()
		return nil, "", ErrStoreClosed
	}
	meta, expectedSize, gen, moved, ok := s.lru.touch(key)
	if !ok {
		s.mu.Unlock()
		s.misses.Add(1)
		return nil, "", os.ErrNotExist
	}
	if moved {
		s.seq++
		select {
		case s.touchCh <- walEvent{op: walOpTouch, seq: s.seq, key: key}:
		default:
		}
	}
	s.mu.Unlock()

	f, err := os.Open(s.objectPath(key))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.removeStaleIfGen(key, gen, false)
			s.misses.Add(1)
			return nil, "", os.ErrNotExist
		}
		s.misses.Add(1)
		return nil, "", err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		s.misses.Add(1)
		return nil, "", err
	}
	if !info.Mode().IsRegular() || info.Size() != expectedSize {
		_ = f.Close()
		s.removeStaleIfGen(key, gen, true)
		s.misses.Add(1)
		return nil, "", os.ErrNotExist
	}

	s.hits.Add(1)
	return f, meta, nil
}

func (s *shard) removeStaleIfGen(key entities.Hash, gen uint64, removeFile bool) {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if s.closed {
		return
	}

	lock := s.fileLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	_, removed := s.lru.removeIfGen(key, gen)
	var delEv walEvent
	if removed {
		s.seq++
		delEv = walEvent{op: walOpDelete, seq: s.seq, key: key}
	}
	s.mu.Unlock()

	if removed {
		if removeFile {
			if err := os.Remove(s.objectPath(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("lrudisk: failed to remove stale object %s: %v", key, err)
			}
		}
		s.walCh <- delEv
	}
}

func (s *shard) put(ctx context.Context, key entities.Hash, meta string, r io.Reader) error {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}

	// Fast path: content-addressed object already cached.
	s.mu.Lock()
	if _, _, _, moved, ok := s.lru.touch(key); ok {
		if moved && !s.manifestClosed {
			s.seq++
			select {
			case s.touchCh <- walEvent{op: walOpTouch, seq: s.seq, key: key}:
			default:
			}
		}
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	tmpPath, size, err := s.writeReaderToTemp(ctx, r)
	if err != nil {
		return err
	}
	return s.commitTempFile(key, meta, tmpPath, size, false)
}

func (s *shard) writeReaderToTemp(ctx context.Context, r io.Reader) (tmpPath string, written int64, retErr error) {
	f, err := os.CreateTemp(s.tmpDir, "obj-*")
	if err != nil {
		return "", 0, err
	}
	tmpPath = f.Name()
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	n, err := io.Copy(f, io.LimitReader(r, s.maxObjectBytes+1))
	if err != nil {
		return "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if n > s.maxObjectBytes {
		return "", 0, ErrObjectTooLarge
	}
	if s.fsync {
		if err := f.Sync(); err != nil {
			return "", 0, err
		}
	}
	closed = true
	if err := f.Close(); err != nil {
		return "", 0, err
	}
	return tmpPath, n, nil
}

func (s *shard) writeBytesToTemp(data []byte) (tmpPath string, retErr error) {
	f, err := os.CreateTemp(s.tmpDir, "obj-*")
	if err != nil {
		return "", err
	}
	tmpPath = f.Name()
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			return "", err
		}
	}
	if s.fsync {
		if err := f.Sync(); err != nil {
			return "", err
		}
	}
	closed = true
	if err := f.Close(); err != nil {
		return "", err
	}
	return tmpPath, nil
}

func (s *shard) commitTempFile(key entities.Hash, meta string, tmpPath string, size int64, clearInFlight bool) error {
	lock := s.fileLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	finalPath := s.objectPath(key)
	if err := s.ensureParentDir(finalPath, key); err != nil {
		_ = os.Remove(tmpPath)
		if clearInFlight {
			s.clearInFlight(key)
		}
		return err
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.MkdirAll(filepath.Dir(finalPath), dirPerms); mkErr == nil {
				err = os.Rename(tmpPath, finalPath)
			}
		}
		if err != nil {
			_ = os.Remove(tmpPath)
			if clearInFlight {
				s.clearInFlight(key)
			}
			return err
		}
	}

	if s.fsync {
		if err := syncDir(filepath.Dir(finalPath)); err != nil {
			if clearInFlight {
				s.clearInFlight(key)
			}
			return err
		}
	}

	s.mu.Lock()
	metaID, err := s.lru.internMeta(meta)
	if err != nil {
		alreadyPresent := s.lru.has(key)
		if clearInFlight {
			delete(s.inFlight, key)
		}
		s.mu.Unlock()
		if !alreadyPresent {
			_ = os.Remove(finalPath)
		}
		return err
	}
	s.lru.put(key, size, metaID)
	s.seq++
	putEv := walEvent{
		op:     walOpPut,
		seq:    s.seq,
		key:    key,
		size:   size,
		metaID: metaID,
		meta:   meta,
	}
	overLimit := s.lru.totalBytes > s.maxBytes
	if clearInFlight {
		delete(s.inFlight, key)
	}
	s.mu.Unlock()

	s.puts.Add(1)
	s.walCh <- putEv
	if overLimit {
		s.signalEvict()
	}
	return nil
}

func (s *shard) clearInFlight(key entities.Hash) {
	s.mu.Lock()
	delete(s.inFlight, key)
	s.mu.Unlock()
}

// PendingPut buffers an in-flight object stream in memory up to MaxObjectBytes
// and MaxPendingBytes without blocking or returning write errors, then hands it
// off to background disk writers on Commit.
type PendingPut struct {
	shard    *shard
	key      entities.Hash
	meta     string
	buf      []byte
	reserved int64
	aborted  bool
	done     bool
}

func (s *shard) startAsyncPut(key entities.Hash, meta string) (*PendingPut, bool) {
	s.writeMu.RLock()
	closed := s.closed
	s.writeMu.RUnlock()
	if closed {
		return nil, false
	}

	s.mu.Lock()
	if s.manifestClosed || s.lru.has(key) {
		s.mu.Unlock()
		return nil, false
	}
	if _, exists := s.inFlight[key]; exists {
		s.mu.Unlock()
		return nil, false
	}
	if s.pendingBytes.Load() >= s.maxPendingBytes {
		s.mu.Unlock()
		s.putDropped.Add(1)
		return nil, false
	}
	s.inFlight[key] = struct{}{}
	s.mu.Unlock()

	return &PendingPut{
		shard: s,
		key:   key,
		meta:  meta,
	}, true
}

// Write appends p to the in-memory buffer. It always returns (len(p), nil) so
// it can safely be used with io.TeeReader without ever disrupting the primary
// data path. If size or memory budgets are exceeded, it immediately drops its
// buffer and becomes a no-op.
func (p *PendingPut) Write(b []byte) (int, error) {
	if p.done || p.aborted || len(b) == 0 {
		return len(b), nil
	}
	n := int64(len(b))
	if int64(len(p.buf))+n > p.shard.maxObjectBytes {
		p.dropBuffer()
		p.shard.putDropped.Add(1)
		return len(b), nil
	}
	if p.shard.pendingBytes.Add(n) > p.shard.maxPendingBytes {
		p.shard.pendingBytes.Add(-n)
		p.dropBuffer()
		p.shard.putDropped.Add(1)
		return len(b), nil
	}
	p.reserved += n
	p.buf = append(p.buf, b...)
	return len(b), nil
}

func (p *PendingPut) dropBuffer() {
	if p.reserved > 0 {
		p.shard.pendingBytes.Add(-p.reserved)
		p.reserved = 0
	}
	p.buf = nil
	p.aborted = true
}

// Commit hands the buffered bytes off to the background writer queue without
// blocking. Returns true if queued, false if dropped.
func (p *PendingPut) Commit() bool {
	if p.done {
		return false
	}
	p.done = true
	if p.aborted {
		p.shard.clearInFlight(p.key)
		return false
	}

	task := writeTask{
		key:             p.key,
		meta:            p.meta,
		data:            p.buf,
		reserved:        p.reserved,
		inFlightTracked: true,
	}
	p.buf = nil
	p.reserved = 0

	s := p.shard
	s.writeMu.RLock()
	if s.closed {
		s.writeMu.RUnlock()
		if task.reserved > 0 {
			s.pendingBytes.Add(-task.reserved)
		}
		s.clearInFlight(task.key)
		s.putDropped.Add(1)
		return false
	}

	s.idleMu.Lock()
	s.activeWrites++
	s.idleMu.Unlock()

	select {
	case s.writeCh <- task:
		s.writeMu.RUnlock()
		return true
	default:
		s.writeMu.RUnlock()
		s.decActiveWrites()
		if task.reserved > 0 {
			s.pendingBytes.Add(-task.reserved)
		}
		s.clearInFlight(task.key)
		s.putDropped.Add(1)
		return false
	}
}

// Abort discards any buffered bytes and releases the in-flight reservation.
// Safe to call multiple times or after Commit.
func (p *PendingPut) Abort() {
	if p.done {
		return
	}
	p.done = true
	p.dropBuffer()
	p.shard.clearInFlight(p.key)
}

func (s *shard) putAsync(key entities.Hash, meta string, data []byte) bool {
	if int64(len(data)) > s.maxObjectBytes {
		s.putDropped.Add(1)
		return false
	}
	pp, ok := s.startAsyncPut(key, meta)
	if !ok {
		return false
	}
	_, _ = pp.Write(data)
	return pp.Commit()
}

func (s *shard) decActiveWrites() {
	s.idleMu.Lock()
	s.activeWrites--
	if s.activeWrites == 0 {
		s.idleCond.Broadcast()
	}
	s.idleMu.Unlock()
}

func (s *shard) writeWorker() {
	defer s.writeWG.Done()
	for task := range s.writeCh {
		s.processWriteTask(task)
	}
}

func (s *shard) processWriteTask(task writeTask) {
	defer s.decActiveWrites()
	defer func() {
		if task.reserved > 0 {
			s.pendingBytes.Add(-task.reserved)
		}
	}()

	tmpPath, err := s.writeBytesToTemp(task.data)
	if err != nil {
		if task.inFlightTracked {
			s.clearInFlight(task.key)
		}
		s.putErrors.Add(1)
		log.Printf("lrudisk: failed to write temp file for %s: %v", task.key, err)
		return
	}

	if err := s.commitTempFile(task.key, task.meta, tmpPath, int64(len(task.data)), task.inFlightTracked); err != nil {
		s.putErrors.Add(1)
		log.Printf("lrudisk: failed to commit object %s: %v", task.key, err)
	}
}

func (s *shard) delete(key entities.Hash) error {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}

	lock := s.fileLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	_, removed := s.lru.remove(key)
	var delEv walEvent
	if removed {
		s.seq++
		delEv = walEvent{op: walOpDelete, seq: s.seq, key: key}
	}
	s.mu.Unlock()

	err := os.Remove(s.objectPath(key))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if removed {
		s.walCh <- delEv
	}
	return err
}

func (s *shard) signalEvict() {
	select {
	case s.evictCh <- struct{}{}:
	default:
	}
}

func (s *shard) evictLoop() {
	defer s.evictWG.Done()
	defer close(s.evictDone)

	for {
		select {
		case <-s.evictCh:
			s.evictExcess()
		case reply := <-s.evictSyncCh:
			s.evictExcess()
			close(reply)
		case <-s.evictStopCh:
			s.evictExcess()
			return
		}
	}
}

func (s *shard) evictExcess() {
	for {
		s.mu.Lock()
		if s.lru.totalBytes <= s.maxBytes {
			s.mu.Unlock()
			return
		}
		key, _, gen, ok := s.lru.peekTail()
		s.mu.Unlock()
		if !ok {
			return
		}

		lock := s.fileLockFor(key)
		lock.Lock()

		s.mu.Lock()
		if s.lru.totalBytes <= s.maxBytes {
			s.mu.Unlock()
			lock.Unlock()
			return
		}
		evictedSize, removed := s.lru.removeTailIfGen(key, gen)
		if !removed {
			// Tail entry was touched or deleted concurrently; re-evaluate.
			s.mu.Unlock()
			lock.Unlock()
			continue
		}
		s.seq++
		delEv := walEvent{op: walOpDelete, seq: s.seq, key: key}
		s.mu.Unlock()

		if err := os.Remove(s.objectPath(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("lrudisk: failed to remove evicted object %s: %v", key, err)
		}
		s.walCh <- delEv
		lock.Unlock()

		s.evictions.Add(1)
		s.evictedBytes.Add(evictedSize)
	}
}

func (s *shard) waitIdle() error {
	s.idleMu.Lock()
	for s.activeWrites > 0 {
		s.idleCond.Wait()
	}
	s.idleMu.Unlock()

	evictReply := make(chan struct{})
	select {
	case s.evictSyncCh <- evictReply:
		<-evictReply
	case <-s.evictDone:
	}

	manifestReply := make(chan error, 1)
	select {
	case s.manifestSyncCh <- manifestReply:
		return <-manifestReply
	case <-s.manifestDone:
		return nil
	}
}

func (s *shard) stats() Stats {
	s.mu.Lock()
	objects := s.lru.len()
	bytes := s.lru.totalBytes
	s.mu.Unlock()

	s.idleMu.Lock()
	pendingWrites := s.activeWrites
	s.idleMu.Unlock()

	return Stats{
		Objects:          objects,
		Bytes:            bytes,
		MaxBytes:         s.maxBytes,
		Hits:             s.hits.Load(),
		Misses:           s.misses.Load(),
		Puts:             s.puts.Load(),
		PutDropped:       s.putDropped.Load(),
		PutErrors:        s.putErrors.Load(),
		Evictions:        s.evictions.Load(),
		EvictedBytes:     s.evictedBytes.Load(),
		PendingWrites:    pendingWrites,
		PendingBytes:     s.pendingBytes.Load(),
		ManifestCompacts: s.manifestCompacts.Load(),
	}
}

func (s *shard) close() error {
	s.writeMu.Lock()
	if s.closed {
		s.writeMu.Unlock()
		return nil
	}
	s.closed = true
	close(s.writeCh)
	s.writeMu.Unlock()

	// Wait for all in-flight async writes to finish.
	s.writeWG.Wait()

	// Stop the evictor after a final trim pass.
	close(s.evictStopCh)
	s.evictWG.Wait()

	// Stop manifest loop; once closed, no writer, evictor, or reader can emit events.
	s.mu.Lock()
	s.manifestClosed = true
	close(s.walCh)
	close(s.touchCh)
	s.mu.Unlock()

	s.manifestWG.Wait()

	return s.manifestCloseErr
}

func syncDir(dir string) (retErr error) {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer entities.CloseErrCheck(d, &retErr)
	return d.Sync()
}
