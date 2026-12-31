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

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	casdir "github.com/google/abfs/cas/fs"
	casioctl "github.com/google/abfs/cas/fs/ioctl"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/store/localcache"
)

const (
	KeepAliveInterval             = 15 * time.Minute
	keepAliveFailureRetryInterval = 1 * time.Minute
	keepAliveBatchSize            = 2000
	maxKeepAliveWorkers           = 8
	keepAliveLeaseRenewInterval   = 30 * time.Second
	wsStatusFileName              = ".abfs.ws"
)

var (
	keepAliveIntervalNs           atomic.Int64
	keepAliveLeaseRenewIntervalNs atomic.Int64

	// Overridable in tests.
	keepAliveScanDirFn = casdir.ScanDir
)

func isIoctlUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EOPNOTSUPP)
}

// SetKeepAliveIntervals overrides the scan interval and lease renewal heartbeat interval
// (pass 0 to restore production defaults).
func SetKeepAliveIntervals(scanInterval, renewInterval time.Duration) {
	keepAliveIntervalNs.Store(int64(scanInterval))
	keepAliveLeaseRenewIntervalNs.Store(int64(renewInterval))
}

func currentKeepAliveInterval() time.Duration {
	if d := time.Duration(keepAliveIntervalNs.Load()); d > 0 {
		return d
	}
	return KeepAliveInterval
}

func currentKeepAliveLeaseRenewInterval() time.Duration {
	if d := time.Duration(keepAliveLeaseRenewIntervalNs.Load()); d > 0 {
		return d
	}
	return keepAliveLeaseRenewInterval
}

// StartKeepAliveScanAndNotify periodically acquires a sequential scan lease from
// cacheman, walks mountPoint to refresh LastAliveTime on referenced non-remote
// objects, and releases the lease (which triggers an in-band GC sweep in cacheman
// when the GC interval has elapsed).
func StartKeepAliveScanAndNotify(ctx context.Context, mountPoint string, cacheman *client.Client, store entities.CASStore) {
	StartKeepAliveScanAndNotifyWithTrigger(ctx, mountPoint, cacheman, store, true, nil)
}

type keepAliveGitRepo struct {
	workDir    string
	gitDir     string
	objectsDir string
}

// StartKeepAliveScanAndNotifyWithTrigger runs the periodic keep-alive scan loop.
// When runInitial is true, an initial scan cycle runs immediately upon startup;
// otherwise the loop waits for either the first timer tick or a signal on trigger.
//
// Note: We intentionally do not fence the mount daemon's .abfs.sock HTTP server on
// consecutive keep-alive scan failures:
//  1. Normal VFS reads/writes and builds (ninjago, siso, git) go through the casfs
//     kernel module directly to .cacheman.sock and never traverse .abfs.sock, which
//     only serves CLI control RPCs (abfs status, ws, snapshot, unmount).
//  2. Fencing .abfs.sock after a few 1-minute retry failures would block CLI status
//     and unmount commands whenever cacheman restarts or is briefly unavailable.
//  3. Instead, scan errors are reported to cacheman via ReleaseScanLeaseWithError so
//     cacheman holds off Sweep during mountActiveTTL and surfaces MountScanIssues in
//     `abfs cacheman stats` and `abfs doctor`.
func StartKeepAliveScanAndNotifyWithTrigger(ctx context.Context, mountPoint string, cacheman *client.Client, store entities.CASStore, runInitial bool, trigger <-chan struct{}) {
	startKeepAliveScanWithGitRepos(ctx, mountPoint, cacheman, store, runInitial, trigger, nil)
}

func startKeepAliveScanWithGitRepos(ctx context.Context, mountPoint string, cacheman *client.Client, store entities.CASStore, runInitial bool, trigger <-chan struct{}, gitReposFn func() []keepAliveGitRepo) {
	if cacheman == nil || store == nil {
		return
	}
	defer func() {
		_ = cacheman.UnregisterScanMount(mountPoint)
	}()

	runCycle := func() bool {
		leaseID, err := cacheman.AcquireScanLeaseForMount(ctx, mountPoint)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("Keep-alive failed to acquire scan lease: %v", err)
			}
			return false
		}
		var scanErr error
		defer func() {
			releaseErr := scanErr
			if ctx.Err() != nil && errors.Is(releaseErr, ctx.Err()) {
				releaseErr = context.Canceled
			}
			if err := cacheman.ReleaseScanLeaseWithError(leaseID, releaseErr); err != nil && ctx.Err() == nil {
				log.Printf("Keep-alive failed to release scan lease: %v", err)
			}
		}()

		var repos []keepAliveGitRepo
		if gitReposFn != nil {
			repos = gitReposFn()
		}
		var touchedCount int64
		touchedCount, scanErr = keepAliveScanWithGitRepos(ctx, mountPoint, cacheman, store, leaseID, repos)
		if scanErr != nil {
			if ctx.Err() == nil {
				log.Printf("Keep-alive scan failed: %v", scanErr)
			}
			return false
		}
		log.Printf("Keep-alive scan complete. Touched %d objects.", touchedCount)
		return true
	}

	nextInterval := func(ok bool) time.Duration {
		d := currentKeepAliveInterval()
		if !ok && d > keepAliveFailureRetryInterval {
			return keepAliveFailureRetryInterval
		}
		return d
	}

	initialOK := true
	if runInitial {
		initialOK = runCycle()
		if ctx.Err() != nil {
			return
		}
	}
	timer := time.NewTimer(nextInterval(initialOK))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			ok := runCycle()
			timer.Reset(nextInterval(ok))
		case <-timer.C:
			ok := runCycle()
			timer.Reset(nextInterval(ok))
		}
	}
}

// KeepAliveScan walks mountPoint and sends batches of referenced object hashes to cacheman.
func KeepAliveScan(ctx context.Context, mountPoint string, cacheman *client.Client, store entities.CASStore, leaseID uint64) (int64, error) {
	return keepAliveScanWithGitRepos(ctx, mountPoint, cacheman, store, leaseID, nil)
}

func keepAliveScanWithGitRepos(ctx context.Context, mountPoint string, cacheman *client.Client, store entities.CASStore, leaseID uint64, gitRepos []keepAliveGitRepo) (int64, error) {
	// TODO(b/483506143) Optimize keep alive scan for multiple nsjail chroot
	return newKeepAliveScanner(mountPoint, cacheman, store, leaseID, gitRepos).run(ctx)
}

// scanTask is one queued directory (or unloaded tree hash) for a worker to inspect.
type scanTask struct {
	fullPath     string        // OS path for VFS/ioctl calls and logs
	relPath      string        // path relative to mountPoint ("" for root)
	excludedOnly bool          // under a clean remote ancestor; only hunt for Excluded descendants
	useXattr     bool          // force os.ReadDir + xattrs instead of ScanDir ioctl
	checkHash    entities.Hash // clean dir tree hash; checked in worker pool via IsObjectLocalOnly (or walkLocalObject if unloaded) to avoid serializing RPCs in the parent
	unloaded     bool          // walk checkHash in localCache without opening in CASFS
}

type keepAliveScanner struct {
	mountPoint      string
	cacheman        *client.Client
	store           entities.CASStore
	localCache      *localcache.LocalCache
	leaseID         uint64
	nonPrunableDirs map[string]struct{}

	mu           sync.Mutex
	seen         map[entities.Hash]struct{}
	visitedObjs  map[entities.Hash]struct{}
	batch        []entities.Hash // pending hashes flushed to KeepAliveMany in batches of keepAliveBatchSize
	lastRenewal  time.Time
	touchedCount atomic.Int64

	qMu                sync.Mutex
	qCond              *sync.Cond
	queue              []scanTask
	inFlight           int
	stopped            bool
	fatalErr           error
	mountSupportsIoctl atomic.Bool
}

func newKeepAliveScanner(mountPoint string, cacheman *client.Client, store entities.CASStore, leaseID uint64, gitRepos []keepAliveGitRepo) *keepAliveScanner {
	s := &keepAliveScanner{
		mountPoint:      mountPoint,
		cacheman:        cacheman,
		store:           store,
		localCache:      localCacheFromStore(store),
		leaseID:         leaseID,
		nonPrunableDirs: buildKeepAliveRepoDirs(gitRepos),
		seen:            make(map[entities.Hash]struct{}),
		visitedObjs:     make(map[entities.Hash]struct{}),
		batch:           make([]entities.Hash, 0, keepAliveBatchSize),
		lastRenewal:     time.Now(),
		queue:           []scanTask{{fullPath: mountPoint}},
	}
	s.qCond = sync.NewCond(&s.qMu)
	s.mountSupportsIoctl.Store(true)
	return s
}

func (s *keepAliveScanner) run(ctx context.Context) (int64, error) {
	log.Println("Starting keep-alive scan of local objects...")
	done, err := s.scanRoot(ctx)
	if err != nil {
		return s.touchedCount.Load(), err
	}
	if done {
		return s.flushRemaining()
	}

	s.runWorkers(ctx)
	if s.fatalErr != nil {
		return s.touchedCount.Load(), s.fatalErr
	}
	return s.flushRemaining()
}

// scanRoot inspects mountPoint itself once before walking children (handling
// unloaded or unreadable mount roots and marking a clean local-only root tree
// hash). It returns done=true when the root is unloaded and no directory walk
// is needed.
func (s *keepAliveScanner) scanRoot(ctx context.Context) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	rootLoaded, err := bindcas.Loaded(s.mountPoint)
	if err != nil {
		return false, err
	}
	if !rootLoaded {
		rootHash, err := bindcas.Hash(s.mountPoint)
		if err != nil {
			return false, err
		}
		if err := s.walkLocalObject(ctx, rootHash); err != nil {
			return false, err
		}
		return true, nil
	}

	rootDirty, err := bindcas.Dirty(s.mountPoint)
	if err != nil {
		return false, err
	}
	if !rootDirty {
		rootHash, err := bindcas.Hash(s.mountPoint)
		if err != nil {
			return false, err
		}
		if !rootHash.IsZero() && rootHash != entities.EmptyDirHash {
			isLocalOnly, err := s.store.IsObjectLocalOnly(ctx, rootHash)
			if err != nil {
				return false, err
			}
			if isLocalOnly {
				if err := s.recordHash(rootHash); err != nil {
					return false, err
				}
			}
		}
	}
	return false, nil
}

func (s *keepAliveScanner) runWorkers(ctx context.Context) {
	// Cap workers to limit lock contention on high-core hosts (casfs
	// lazy_lock, shared scan mutexes, and the cacheman HTTP pool).
	numWorkers := min(max(runtime.GOMAXPROCS(0), 1), maxKeepAliveWorkers)
	var wg sync.WaitGroup
	wg.Add(numWorkers)
	for i := 0; i < numWorkers; i++ {
		go func() {
			defer wg.Done()
			buf := make([]byte, casdir.DefaultReadDirBufSize)
			for {
				task, ok := s.dequeue()
				if !ok {
					return
				}
				if err := s.runTask(ctx, task, buf); err != nil {
					s.fail(err)
				}
				s.finishTask()
			}
		}()
	}
	wg.Wait()
}

func (s *keepAliveScanner) fail(err error) {
	if err == nil {
		return
	}
	s.qMu.Lock()
	if s.fatalErr == nil {
		s.fatalErr = err
	}
	s.stopped = true
	s.qCond.Broadcast()
	s.qMu.Unlock()
}

func (s *keepAliveScanner) enqueue(t scanTask) {
	s.qMu.Lock()
	if !s.stopped {
		s.queue = append(s.queue, t)
		s.qCond.Signal()
	}
	s.qMu.Unlock()
}

func (s *keepAliveScanner) dequeue() (scanTask, bool) {
	s.qMu.Lock()
	defer s.qMu.Unlock()
	for len(s.queue) == 0 && s.inFlight > 0 && !s.stopped {
		s.qCond.Wait()
	}
	if s.stopped || len(s.queue) == 0 {
		return scanTask{}, false
	}
	task := s.queue[len(s.queue)-1]
	s.queue = s.queue[:len(s.queue)-1]
	s.inFlight++
	return task, true
}

func (s *keepAliveScanner) finishTask() {
	s.qMu.Lock()
	s.inFlight--
	if s.inFlight == 0 && len(s.queue) == 0 {
		s.qCond.Broadcast()
	}
	s.qMu.Unlock()
}

func (s *keepAliveScanner) runTask(ctx context.Context, task scanTask, buf []byte) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if task.unloaded {
		return s.walkLocalObject(ctx, task.checkHash)
	}
	if !task.checkHash.IsZero() {
		if err := s.maybeRenewLease(); err != nil {
			return err
		}
		isLocalOnly, err := s.store.IsObjectLocalOnly(ctx, task.checkHash)
		if err != nil {
			return err
		}
		if !isLocalOnly {
			if canPruneLoadedDir(s.mountPoint, task.relPath, task.fullPath, s.nonPrunableDirs) {
				return nil
			}
			task.excludedOnly = true
		} else if err := s.recordHash(task.checkHash); err != nil {
			return err
		}
	}
	if task.useXattr || !s.mountSupportsIoctl.Load() {
		return s.scanDirXattr(ctx, task)
	}
	return s.scanDirIoctl(ctx, task, buf)
}

func (s *keepAliveScanner) scanDirIoctl(ctx context.Context, task scanTask, buf []byte) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for entry, err := range keepAliveScanDirFn(task.fullPath, casdir.WithReadDirBuffer(buf)) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if isIoctlUnsupported(err) {
				if task.relPath == "" {
					s.mountSupportsIoctl.Store(false)
				}
				return s.scanDirXattr(ctx, task)
			}
			return handleDirReadErr(task, err)
		}
		if err := s.maybeRenewLease(); err != nil {
			return err
		}

		entType := entry.EntryType()
		if entType == casioctl.CASFS_TYPE_CTRL ||
			entType == casioctl.CASFS_TYPE_FIFO ||
			entType == casioctl.CASFS_TYPE_SOCKET {
			continue
		}

		name := entry.Name()
		isDir := entry.IsDir()
		if name == bindcas.GitDirName && !isDir {
			continue
		}

		fullPath := filepath.Join(task.fullPath, name)
		if isDir {
			s.scanIoctlDirEntry(entry, entType, fullPath, joinRelPath(task.relPath, name), task.excludedOnly)
			continue
		}
		if err := s.scanIoctlFileEntry(ctx, entry, entType, name, fullPath, task.excludedOnly); err != nil {
			return err
		}
	}
	return nil
}

func (s *keepAliveScanner) scanIoctlDirEntry(entry *casdir.DirEntry, entType uint8, fullPath, relPath string, excludedOnly bool) {
	// Virtual git objects directories use gitfs_dir_operations (no dirscan ioctl).
	if entType == casioctl.CASFS_TYPE_GIT_OBJECTS_DIR ||
		entType == casioctl.CASFS_TYPE_GIT_OBJECT_DIR {
		s.enqueue(scanTask{fullPath: fullPath, relPath: relPath, useXattr: true})
		return
	}

	if !entry.Loaded() {
		// Unloaded dirs have no dirty or excluded descendants (though the dir
		// itself may be excluded, e.g. SetExcluded + SetHash), so walkLocalObject
		// can safely prune at any Remote node without canPruneLoadedDir or
		// opening/hydrating the dir in CASFS.
		if !excludedOnly || entry.Excluded() {
			h := entities.Hash(entry.Header().Sha)
			if !h.IsZero() && h != entities.EmptyDirHash {
				s.enqueue(scanTask{checkHash: h, unloaded: true})
			}
		}
		return
	}

	if entry.Dirty() {
		s.enqueue(scanTask{fullPath: fullPath, relPath: relPath})
		return
	}

	h := entities.Hash(entry.Header().Sha)
	if h.IsZero() || h == entities.EmptyDirHash {
		// A loaded clean directory whose only children are Excluded=true hashes
		// to EmptyDirHash; descend without calling canPruneLoadedDir to reach them.
		s.enqueue(scanTask{fullPath: fullPath, relPath: relPath})
		return
	}

	// Inside a clean remote ancestor, non-excluded clean subdirs are already
	// covered by the ancestor's remote tree hash; only descend if excluded
	// descendants may live underneath.
	if excludedOnly && !entry.Excluded() {
		if !canPruneLoadedDir(s.mountPoint, relPath, fullPath, s.nonPrunableDirs) {
			s.enqueue(scanTask{fullPath: fullPath, relPath: relPath, excludedOnly: true})
		}
		return
	}

	// Defer IsObjectLocalOnly to the receiving worker so a flat directory
	// with many clean subdirs does not serialize RPCs on one worker.
	s.enqueue(scanTask{
		fullPath:  fullPath,
		relPath:   relPath,
		checkHash: h,
	})
}

func (s *keepAliveScanner) scanIoctlFileEntry(ctx context.Context, entry *casdir.DirEntry, entType uint8, name, fullPath string, excludedOnly bool) error {
	if entType == casioctl.CASFS_TYPE_REG || entType == casioctl.CASFS_TYPE_REG_EXEC {
		if err := s.handleSpecialMetadataFile(ctx, name, fullPath); err != nil {
			return err
		}
	}
	if excludedOnly && !entry.Excluded() {
		return nil
	}
	if entry.Dirty() || entry.IsARI() {
		return nil
	}
	return s.recordHash(entities.Hash(entry.Header().Sha))
}

func (s *keepAliveScanner) scanDirXattr(ctx context.Context, task scanTask) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	entries, err := os.ReadDir(task.fullPath)
	if err != nil {
		return handleDirReadErr(task, err)
	}

	childUseXattr := !s.mountSupportsIoctl.Load()
	for _, d := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.maybeRenewLease(); err != nil {
			return err
		}

		name := d.Name()
		if name == bindcas.ControlDirName {
			continue
		}
		isDir := d.IsDir()
		if name == bindcas.GitDirName && !isDir {
			continue
		}

		fullPath := filepath.Join(task.fullPath, name)
		if isDir {
			s.scanXattrDirEntry(fullPath, joinRelPath(task.relPath, name), childUseXattr)
			continue
		}
		if err := s.scanXattrFileEntry(ctx, d, name, fullPath); err != nil {
			return err
		}
	}
	return nil
}

func (s *keepAliveScanner) scanXattrDirEntry(fullPath, relPath string, childUseXattr bool) {
	loaded, err := bindcas.Loaded(fullPath)
	if err != nil {
		if !entities.IsNotExist(err) {
			log.Printf("Keep-alive scan skipping directory %s (Loaded check): %v", fullPath, err)
		}
		return
	}
	if loaded {
		dirty, err := bindcas.Dirty(fullPath)
		if err != nil {
			if !entities.IsNotExist(err) {
				log.Printf("Keep-alive scan skipping directory %s (Dirty check): %v", fullPath, err)
			}
			return
		}
		if dirty {
			s.enqueue(scanTask{fullPath: fullPath, relPath: relPath, useXattr: childUseXattr})
			return
		}
	}

	hash, err := bindcas.Hash(fullPath)
	if err != nil {
		if !entities.IsNotExist(err) {
			log.Printf("Keep-alive scan skipping directory %s (Hash check): %v", fullPath, err)
		}
		return
	}
	if hash.IsZero() || hash == entities.EmptyDirHash {
		if loaded {
			s.enqueue(scanTask{fullPath: fullPath, relPath: relPath, useXattr: childUseXattr})
		}
		return
	}
	if !loaded {
		s.enqueue(scanTask{checkHash: hash, unloaded: true})
		return
	}
	s.enqueue(scanTask{fullPath: fullPath, relPath: relPath, useXattr: childUseXattr, checkHash: hash})
}

func (s *keepAliveScanner) scanXattrFileEntry(ctx context.Context, d os.DirEntry, name, fullPath string) error {
	mode := d.Type()
	if !mode.IsRegular() && mode&os.ModeSymlink == 0 {
		return nil
	}
	if mode.IsRegular() {
		if err := s.handleSpecialMetadataFile(ctx, name, fullPath); err != nil {
			return err
		}
	}
	if dirty, err := bindcas.Dirty(fullPath); err == nil && dirty {
		return nil
	}
	hash, err := bindcas.Hash(fullPath)
	if err != nil {
		if entities.IsNotExist(err) || errors.Is(err, syscall.EINVAL) {
			return nil
		}
		log.Printf("Keep-alive scan skipping file %s (Hash check): %v", fullPath, err)
		return nil
	}
	return s.recordHash(hash)
}

func (s *keepAliveScanner) handleSpecialMetadataFile(ctx context.Context, base, fullPath string) error {
	// .abfs.mount-details and .abfs.ws are Dirty=true/Excluded=true JSON files whose
	// Hash / LastSnapshot / PendingSnapshot fields reference the MountDetails or
	// WSSnapshot DAG in localcache.
	switch base {
	case MountDetailsFileName:
		if h := readMountDetailsHash(fullPath); !h.IsZero() {
			return s.walkLocalObject(ctx, h)
		}
	case wsStatusFileName:
		for _, h := range readWorkspaceSnapshotHashes(fullPath) {
			if err := s.walkLocalObject(ctx, h); err != nil {
				return err
			}
		}
	}
	return nil
}

// walkLocalObject traverses a local (Not-Remote) CAS object or DAG node
// (WSSnapshot, IndexSnapObject, MountDetails, Tree, Commit, Tag, etc.) directly
// in localCache, marking it and any reachable Not-Remote children while pruning
// immediately at Remote nodes. Used for metadata DAGs and unloaded dirs (which
// cannot hide excluded descendants) without triggering remote fetches or kernel
// hydration.
func (s *keepAliveScanner) walkLocalObject(ctx context.Context, h entities.Hash) error {
	if h.IsZero() || h == entities.EmptyDirHash || h == entities.EmptyFileHash {
		return nil
	}
	s.mu.Lock()
	if _, visited := s.visitedObjs[h]; visited {
		s.mu.Unlock()
		return nil
	}
	s.visitedObjs[h] = struct{}{}
	s.mu.Unlock()

	if err := s.maybeRenewLease(); err != nil {
		return err
	}

	isLocalOnly, err := s.store.IsObjectLocalOnly(ctx, h)
	if err != nil {
		return err
	}
	if !isLocalOnly {
		return nil
	}

	if err := s.recordHash(h); err != nil {
		return err
	}

	if s.localCache == nil {
		return nil
	}
	content, err := s.localCache.GetObject(ctx, h)
	if err != nil {
		if entities.IsNotExist(err) {
			return nil
		}
		return err
	}

	objType, _, err := entities.DecodeObject(content)
	if err != nil {
		return nil
	}

	switch entities.ObjectType(objType) {
	case gitobjects.ObjectTypeDir:
		entries, err := entities.DecodeDirPlain(content)
		if err != nil {
			return nil
		}
		for _, ent := range entries {
			if ent.Mode == entities.FileModeSubmodule {
				continue
			}
			if ent.Mode.IsDir() {
				if err := s.walkLocalObject(ctx, ent.Hash); err != nil {
					return err
				}
			} else if ent.Mode.IsFileOrSymlink() {
				if err := s.recordHash(ent.Hash); err != nil {
					return err
				}
			}
		}
	case binding.ObjectTypeIndexSnapObject:
		// Reached via .abfs.ws -> WSSnapshot.Links(); Links() are staged index blobs.
		var snap binding.IndexSnapObject
		if err := snap.Decode(h, content); err == nil {
			for _, link := range snap.Links() {
				if err := s.recordHash(link); err != nil {
					return err
				}
			}
		}
	case binding.ObjectTypeMountDetails:
		// Reached via .abfs.mount-details or WSSnapshot.Links(); Links() are manifest blobs.
		var md binding.MountDetails
		if err := md.Decode(h, content); err == nil {
			for _, link := range md.Links() {
				if err := s.recordHash(link); err != nil {
					return err
				}
			}
		}
	default:
		// Reached via .abfs.ws (WSSnapshot -> MountDetails, IndexSnapObject, and snapshot trees).
		if _, obj, err := objects.Factory.Decode(h, content); err == nil {
			for _, link := range obj.Links() {
				if err := s.walkLocalObject(ctx, link); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *keepAliveScanner) recordHash(h entities.Hash) error {
	if h.IsZero() {
		return nil
	}
	var toFlush []entities.Hash
	s.mu.Lock()
	if _, exists := s.seen[h]; !exists {
		s.seen[h] = struct{}{}
		s.batch = append(s.batch, h)
		if len(s.batch) >= keepAliveBatchSize {
			toFlush = s.batch
			s.batch = make([]entities.Hash, 0, keepAliveBatchSize)
			s.lastRenewal = time.Now()
		}
	}
	s.mu.Unlock()
	return s.flushBatch(toFlush, false)
}

func (s *keepAliveScanner) maybeRenewLease() error {
	if s.leaseID == 0 {
		return nil
	}
	var toFlush []entities.Hash
	var shouldRenew bool
	s.mu.Lock()
	if time.Since(s.lastRenewal) >= currentKeepAliveLeaseRenewInterval() {
		s.lastRenewal = time.Now()
		shouldRenew = true
		if len(s.batch) > 0 {
			toFlush = s.batch
			s.batch = make([]entities.Hash, 0, keepAliveBatchSize)
		}
	}
	s.mu.Unlock()
	if !shouldRenew {
		return nil
	}
	return s.flushBatch(toFlush, true)
}

func (s *keepAliveScanner) flushBatch(hashes []entities.Hash, forceRenew bool) error {
	if len(hashes) == 0 && (!forceRenew || s.leaseID == 0) {
		return nil
	}
	if err := s.cacheman.KeepAliveMany(s.leaseID, hashes); err != nil {
		return err
	}
	s.touchedCount.Add(int64(len(hashes)))
	return nil
}

func (s *keepAliveScanner) flushRemaining() (int64, error) {
	s.mu.Lock()
	remaining := s.batch
	s.batch = nil
	s.mu.Unlock()
	if err := s.flushBatch(remaining, false); err != nil {
		return s.touchedCount.Load(), err
	}
	return s.touchedCount.Load(), nil
}

func handleDirReadErr(task scanTask, err error) error {
	if task.relPath == "" {
		return err
	}
	if !entities.IsNotExist(err) {
		log.Printf("Keep-alive scan skipping %s: %v", task.fullPath, err)
	}
	return nil
}

func joinRelPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return filepath.Join(parent, name)
}

func localCacheFromStore(store entities.CASStore) *localcache.LocalCache {
	if lp, ok := store.(interface {
		Local() *localcache.LocalCache
	}); ok {
		return lp.Local()
	}
	return nil
}

// canPruneLoadedDir reports whether a loaded, clean directory whose tree hash is
// present on the remote server can be safely skipped with filepath.SkipDir.
//
// CASFS omits Excluded=true children from a parent directory's Dirty flag and tree
// hash, and the kernel does not track a "has_excluded_descendant" bit on ancestor
// inodes. Rather than walking every loaded directory unconditionally, we check the
// five path categories that ABFS marks Excluded=true, in evaluation order:
//  1. Registered git repo ancestors, gitDirs, and objectsDirs (nonPrunableDirs)
//  2. .repo internals (.repo/projects, .repo/project-objects, .repo/manifests.git)
//  3. .git internals (.git/index, .git/objects)
//  4. Direct children of a mount/chroot/standalone-git root (out/, dist/, .repo/, .abfs.*, .ctrl/, real .git/)
//  5. Git project worktree ancestors in .repo mounts (checked via isGitProjectAncestor)
func canPruneLoadedDir(mountPoint, relPath, fullPath string, nonPrunableDirs map[string]struct{}) bool {
	if relPath == "." || relPath == "" {
		return false
	}

	// Fast O(1) check for registered git repo ancestors, gitDirs, and objectsDirs
	// before any filesystem probing or .repo/.git subpath pruning.
	if _, ok := nonPrunableDirs[filepath.ToSlash(relPath)]; ok {
		return false
	}

	if repoSubPath, ok := splitRepoSubPath(relPath); ok {
		return canPruneRepoSubPath(repoSubPath)
	}
	if gitSubPath, ok := splitGitSubPath(relPath); ok {
		return canPruneGitSubPath(gitSubPath)
	}

	// Never skip a repo, chroot, or standalone git worktree root containing
	// .repo, .abfs.sock, .ctrl, or a real .git directory (symlinks used by
	// Android repo projects point into .repo/projects/ and can still be pruned).
	if _, err := os.Lstat(filepath.Join(fullPath, casgit.RepoDirName)); err == nil {
		return false
	}
	if _, err := os.Lstat(filepath.Join(fullPath, entities.ABFSSocketFileName)); err == nil {
		return false
	}
	if _, err := os.Lstat(filepath.Join(fullPath, bindcas.ControlDirName)); err == nil {
		return false
	}
	if st, err := os.Lstat(filepath.Join(fullPath, bindcas.GitDirName)); err == nil && st.IsDir() {
		return false
	}

	// In --repo mounts, git project worktrees are excluded from parent tree
	// hashes. Any ancestor directory of a git project must not be pruned.
	if isGitProjectAncestor(mountPoint, relPath) {
		return false
	}

	return true
}

func splitRepoSubPath(relPath string) (string, bool) {
	p := filepath.ToSlash(relPath)
	if p == casgit.RepoDirName {
		return "", true
	}
	if after, ok := strings.CutPrefix(p, casgit.RepoDirName+"/"); ok {
		return after, true
	}
	if strings.HasSuffix(p, "/"+casgit.RepoDirName) {
		return "", true
	}
	if _, after, ok := strings.Cut(p, "/"+casgit.RepoDirName+"/"); ok {
		return after, true
	}
	return "", false
}

// canPruneRepoSubPath reports whether a clean remote directory inside .repo has no
// excluded CAS children and can be pruned by its tree hash.
// Inside .repo:
//   - .repo itself excludes manifests, manifests.git, and repo.
//   - .repo/projects/<workDir>.git is excluded from its parent, and its index
//     file and objects symlink are excluded from <workDir>.git.
//   - .repo/project-objects/<project.Name>.git/objects and
//     .repo/manifests.git/objects are created via CreateGitObjects, which CASFS
//     excludes from the parent .git directory hash.
//
// Only self-contained subtrees without excluded CAS children (manifests, repo,
// packs, and .../objects/pack) can be safely pruned.
func canPruneRepoSubPath(repoSubPath string) bool {
	if repoSubPath == "manifests" || strings.HasPrefix(repoSubPath, "manifests/") {
		return true
	}
	if repoSubPath == "repo" || strings.HasPrefix(repoSubPath, "repo/") {
		return true
	}
	if repoSubPath == "packs" || strings.HasPrefix(repoSubPath, "packs/") {
		return true
	}
	if strings.HasSuffix(repoSubPath, "/objects/pack") || strings.Contains(repoSubPath, "/objects/pack/") {
		return true
	}
	return false
}

func splitGitSubPath(relPath string) (string, bool) {
	p := filepath.ToSlash(relPath)
	if p == bindcas.GitDirName {
		return "", true
	}
	if after, ok := strings.CutPrefix(p, bindcas.GitDirName+"/"); ok {
		return after, true
	}
	if strings.HasSuffix(p, "/"+bindcas.GitDirName) {
		return "", true
	}
	if _, after, ok := strings.Cut(p, "/"+bindcas.GitDirName+"/"); ok {
		return after, true
	}
	return "", false
}

// canPruneGitSubPath reports whether a clean remote directory inside a standalone
// or embedded .git directory can be pruned by its tree hash.
// .git itself excludes index and objects (created via CreateGitObjects), so .git
// and .git/objects must not be pruned before visiting index and objects/pack.
func canPruneGitSubPath(gitSubPath string) bool {
	return gitSubPath != "" && gitSubPath != "objects"
}

func buildKeepAliveRepoDirs(repos []keepAliveGitRepo) map[string]struct{} {
	if len(repos) == 0 {
		return nil
	}
	dirs := make(map[string]struct{}, len(repos)*4)
	normalize := func(raw string) string {
		if raw == "" {
			return ""
		}
		p := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(raw)), "/")
		if p == "" || p == "." {
			return ""
		}
		return p
	}
	addStrictAncestors := func(p string) {
		for idx := strings.LastIndexByte(p, '/'); idx > 0; idx = strings.LastIndexByte(p[:idx], '/') {
			dirs[p[:idx]] = struct{}{}
		}
	}
	addDirAndAncestors := func(raw string) {
		p := normalize(raw)
		if p == "" {
			return
		}
		dirs[p] = struct{}{}
		addStrictAncestors(p)
	}
	for _, repo := range repos {
		if wd := normalize(repo.workDir); wd != "" {
			// Only add strict ancestors of workDir so clean repo-style symlink
			// worktrees can still be pruned at the project root.
			addStrictAncestors(wd)
		}
		if gd := normalize(repo.gitDir); gd != "" {
			addDirAndAncestors(gd)
			addDirAndAncestors(gd + "/objects")
		}
		addDirAndAncestors(repo.objectsDir)
	}
	return dirs
}

// isGitProjectAncestor reports whether relPath is a non-excluded parent directory
// above one or more excluded git project worktrees (e.g. "packages/modules" above
// "packages/modules/Bluetooth"). Repo mirrors the worktree hierarchy under
// .repo/projects/<workDir>.git, so .repo/projects/<relPath> exists as a directory
// iff a git project lives underneath relPath. Once the scan reaches the project root
// itself, .repo/projects/<workDir> is not a directory (.git is suffixed), allowing
// clean remote projects to be pruned in one step.
func isGitProjectAncestor(mountPoint, relPath string) bool {
	p := filepath.ToSlash(relPath)
	if st, err := os.Lstat(filepath.Join(mountPoint, casgit.RepoDirName, "projects", filepath.FromSlash(p))); err == nil && st.IsDir() {
		return true
	}
	// Also check if relPath is <chroot>/<subPath> where <chroot> has its own .repo/projects/<subPath>.
	for idx := 0; idx < len(p); {
		slash := strings.IndexByte(p[idx:], '/')
		if slash < 0 {
			break
		}
		split := idx + slash
		prefix := p[:split]
		rest := p[split+1:]
		if rest != "" {
			chrootRoot := filepath.Join(mountPoint, filepath.FromSlash(prefix))
			candidate := filepath.Join(chrootRoot, casgit.RepoDirName, "projects", filepath.FromSlash(rest))
			if st, err := os.Lstat(candidate); err == nil && st.IsDir() {
				return true
			}
		}
		idx = split + 1
	}
	return false
}

func readMountDetailsHash(path string) entities.Hash {
	data, err := os.ReadFile(path)
	if err != nil {
		return entities.ZeroHash
	}
	var md struct {
		Hash entities.Hash
	}
	if err := json.Unmarshal(data, &md); err != nil {
		return entities.ZeroHash
	}
	return md.Hash
}

func readWorkspaceSnapshotHashes(path string) []entities.Hash {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ws binding.WorkspaceStatus
	if err := json.Unmarshal(data, &ws); err != nil {
		return nil
	}
	hashes := make([]entities.Hash, 0, 2)
	for _, h := range []entities.Hash{ws.LastSnapshot, ws.PendingSnapshot} {
		if !h.IsZero() {
			hashes = append(hashes, h)
		}
	}
	return hashes
}
