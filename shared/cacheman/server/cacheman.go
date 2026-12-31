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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	runtimedebug "runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/rexec"
	"github.com/gofrs/flock"
	"github.com/iafan/cwalk"
	"github.com/prometheus/procfs"
	"go.uber.org/multierr"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/cas/cas/cachelayout"
	"github.com/google/abfs/cas/fs/casmount"

	"github.com/google/abfs/remoteconfig"
	"github.com/google/abfs/shared/ari"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/hashpath"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/metrics"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/rbe"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/grpc/client"
	"github.com/google/abfs/shared/store/localcache"
	"github.com/google/abfs/shared/version"
)

// this can be enabled at runtime through the http socket with a command like:
//
//	`curl --unix-socket ~/.abfs/default/cache/http.socket -X PUT http://localhost/debug -d true`
var debug = false

var (
	relFetchMaxDepth = 5
	relFetchMaxCount = 200
)

type Printer interface {
	Printf(format string, a ...any)
	Println(a ...any)

	Fatalf(format string, a ...any)
	Fatal(a ...any)

	Close() error
}

const (
	defaultFetchPriority = 1.0
	gitPrefetchPriority  = 0.8
)

const (
	maintenanceDelay        = 3 * time.Hour
	localGCThreshold        = -1 * time.Hour
	remoteHealthCheckPeriod = 10 * time.Second
	scratchReapPeriod       = 2 * time.Minute
	scratchAbandonPolls     = 3
	abfsScratchPrefix       = "abfs_mnt_"
	HealthBypassFileName    = "health_bypass"
	StatusDirName           = "status"
	RemoteErrFileName       = "remote.err"
	CredsErrFileName        = "creds.err"
)

func SetDebug(d bool) {
	debug = d
}

const (
	ResultWait     = protocol.ResultWait
	ResultSuccess  = protocol.ResultSuccess
	ResultNotFound = protocol.ResultNotFound
	ResultFailed   = protocol.ResultFailed
	ResultTimeout  = protocol.ResultTimeout
)

type ABFSClient interface {
	Close() error
	AddMapResult(ctx context.Context, from, to entities.Hash) error
	GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error)
	GetRefs(ctx context.Context, server string, project string, refs []string) ([]entities.Hash, error)
	Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error)
	MapResults(ctx context.Context, id entities.Hash) ([]entities.Hash, error)
	// PutObject uploads an object and closes reader before returning.
	PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error
	PutRefs(ctx context.Context, server string, project string, refs []entities.RefHash) error
	XchgRef(ctx context.Context, server string, project string, ref string, desired entities.Hash, current entities.Hash) error
	XchgRefs(ctx context.Context, server string, project string, refs []entities.RefXchg) error
	SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]entities.ProjectRefHash, error)
	SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error)
	DeepTree(ctx context.Context, tree entities.Hash) (entities.Hash, error)
	Mark(ctx context.Context, hash entities.Hash, key, value string) (int64, error)
	Version(ctx context.Context) (string, error)
	WhoAmI(ctx context.Context) (string, error)
}

type NewARESFunc func(address string, authInfo instance.AuthInfo) (remote.ARESService, error)
type CheckCredsFunc func(ctx context.Context) error

// defaultCheckCreds is the credentials checker that New installs. A nil checker
// means credentials are not checked, so remote failures are reported as
// connection failures (ENOTCONN) rather than credential failures (ENOKEY).
var defaultCheckCreds CheckCredsFunc

type ARESClient interface {
	remote.ARESService
	// Support returns whether remote execution is available
	Support() bool
}

type StatStore interface {
	Put(key entities.Hash, stat entities.StatInfo) error
	Get(key entities.Hash) (entities.StatInfo, bool)
}

type memStatStore struct {
	storage sync.Map
	// TODO: add cleanup to minimize memory usage
}

func (s *memStatStore) Put(key entities.Hash, stat entities.StatInfo) error {
	s.storage.Store(key, stat)
	return nil
}

func (s *memStatStore) Get(key entities.Hash) (entities.StatInfo, bool) {
	value, ok := s.storage.Load(key)
	if !ok {
		return entities.StatInfo{}, false
	}
	stat, ok := value.(entities.StatInfo)
	return stat, ok
}

type remoteSetupState int32

const (
	// remoteSetupNotStarted means remote client setup has not run (or cacheman is in LocalOnly mode / stopped).
	remoteSetupNotStarted remoteSetupState = iota
	// remoteSetupInProgress means setupRemote or retryRemoteClientInit is currently applying remote config.
	remoteSetupInProgress
	// remoteSetupReady means remote setup finished (including DAGSync) without client initialization failures.
	remoteSetupReady
	// remoteSetupFailed means remote setup finished with at least one client initialization failure;
	// health checks will retry initialization once credentials are valid.
	remoteSetupFailed
)

type CacheMan struct {
	instance *instance.Instance

	// Live-reloadable config and remote resources (updated by applyRuntimeConfig / setupRemote).
	// Hot-path pointers use atomic.Pointer; teardown/recreation is serialized by remoteSetupLock.
	config               atomic.Pointer[instance.Config]
	incomingConfig       atomic.Pointer[instance.Config]
	newConfigC           chan struct{}
	appliedRemoteConfig  *instance.Config
	abfsClient           atomic.Pointer[ABFSClient]
	ariClient            atomic.Pointer[ari.BlobClient]
	aresClient           atomic.Pointer[ARESClient]
	identityStore        atomic.Pointer[rbe.IdentityStore]
	sync                 atomic.Pointer[dagsync.DAGSync]
	tunnels              []*tunnel
	cancelOverridesWatch func()
	cancelSync           func()

	// Startup-only local resources (initialized once in initLocalConfig, immutable until Stop;
	// changing their config fields requires restarting cacheman).
	store          *localcache.LocalCache
	index          Index
	maps           *Maps
	refs           *Refs
	socket         net.Listener
	httpSocket     net.Listener
	httpServer     *http.Server
	socketLock     *flock.Flock
	printer        Printer
	cacheBlockSize int64

	newARES            NewARESFunc
	checkCredsFn       CheckCredsFunc
	healthStatusCode   atomic.Int32
	healthCheckGroup   singleflight.Group
	initDeeptreeGroup  singleflight.Group // see (*CacheMan).resolveDeeptree
	healthCheckTrigger chan struct{}
	serverCtx          context.Context // outlives any one connection; see resolveDeeptree
	cancelServerCtx    context.CancelFunc
	fetchObjReqs       *FetchReqQueue
	fetchBlobsStat     *protocol.QueueStat
	fetchTreesStat     *protocol.QueueStat
	fetchObjectsStat   *protocol.QueueStat
	fetchARIsStat      *protocol.QueueStat
	fetchCASBlobsStat  *protocol.QueueStat
	fetchMapsReqs      *FetchReqQueue
	fetchMapsStat      *protocol.QueueStat
	indexObjReqs       *IndexReqQueue
	newObjReqs         *NewObjectReqQueue
	pendingAdd         *PendingAddTracker
	notifyUseAgg       *NotifyUseAggregator
	activeWorkers      sync.WaitGroup

	relFetchObjectReqs chan RelativeFetchReq
	relFetchObjectStat *protocol.QueueStat
	// stopMu serializes worker registration in Serve() against close(closeChan) in Stop()
	// so WaitGroup.Go cannot race with WaitGroup.Wait during startup cancellation.
	stopMu          sync.Mutex
	stopped         bool
	closeChan       chan struct{}
	periodicLogging bool
	pushBlobsStat   *protocol.PushStat
	pushObjectsStat *protocol.PushStat
	pushTreesStat   *protocol.PushStat
	pushRefsStat    *protocol.PushStat
	pushMapsStat    *protocol.PushStat
	phonyStat       *protocol.PushStat
	executeStat     *protocol.ExecutionStat

	statStore StatStore

	requestCallbacksLock sync.Mutex
	requestCallbacks     map[entities.Hash][]func(error)

	// Serializes full-cache reconciliation (maintenanceWork), explicit cache cleanup (clean),
	// and shutdown teardown (Stop). Lock order: maintenanceLock -> index.evictCh -> remoteSetupLock.
	maintenanceLock      sync.Mutex
	remoteSetupLock      sync.Mutex
	remoteState          atomic.Int32
	abfsInitFailed       bool
	rbeInitFailed        bool
	ariInitFailed        bool
	localGC              *localGCCoordinator
	localGCThresholdNs   atomic.Int64
	localGCSweepDisabled atomic.Bool

	provider       metrics.Provider
	memGauge       metrics.Gauge
	cacheSizeGauge metrics.Gauge
	evictionGauge  metrics.Gauge

	buildDurationHist      metrics.Histogram
	buildCacheHitRatioHist metrics.Histogram
	buildPhaseDurationHist metrics.Histogram
	buildCacheHitsTotal    metrics.Counter
	buildCacheMissesTotal  metrics.Counter
}

func New(inst *instance.Instance, newARES NewARESFunc) (*CacheMan, error) {
	provider := metrics.GetProvider()
	serverCtx, cancelServerCtx := context.WithCancel(context.Background())
	c := &CacheMan{
		instance:           inst,
		newConfigC:         make(chan struct{}, 1),
		healthCheckTrigger: make(chan struct{}, 1),
		newARES:            newARES,
		checkCredsFn:       defaultCheckCreds,
		printer:            new(DefaultPrinter),
		serverCtx:          serverCtx,
		cancelServerCtx:    cancelServerCtx,
		fetchObjReqs:       NewFetchReqQueue(),
		fetchBlobsStat:     new(protocol.QueueStat),
		fetchTreesStat:     new(protocol.QueueStat),
		fetchObjectsStat:   new(protocol.QueueStat),
		fetchARIsStat:      new(protocol.QueueStat),
		fetchCASBlobsStat:  new(protocol.QueueStat),
		fetchMapsReqs:      NewFetchReqQueue(),
		fetchMapsStat:      new(protocol.QueueStat),
		indexObjReqs:       NewIndexReqQueue(),
		newObjReqs:         NewNewObjectReqQueue(),
		pendingAdd:         NewPendingAddTracker(),
		notifyUseAgg:       NewNotifyUseAggregator(),
		relFetchObjectReqs: make(chan RelativeFetchReq, channelBufferMax),
		relFetchObjectStat: new(protocol.QueueStat),
		statStore: &memStatStore{
			storage: sync.Map{},
		},
		index:            &EmptyIndex{},
		closeChan:        make(chan struct{}),
		pushBlobsStat:    new(protocol.PushStat),
		pushObjectsStat:  new(protocol.PushStat),
		pushTreesStat:    new(protocol.PushStat),
		pushRefsStat:     new(protocol.PushStat),
		pushMapsStat:     new(protocol.PushStat),
		phonyStat:        new(protocol.PushStat),
		executeStat:      new(protocol.ExecutionStat),
		requestCallbacks: make(map[entities.Hash][]func(error)),
		provider:         provider,
		memGauge: provider.NewGauge(
			"abfs_cacheman_memory_bytes",
			"Resident Set Size (RSS) memory used by the cacheman daemon.",
			nil,
		),
		cacheSizeGauge: provider.NewGauge(
			"abfs_cacheman_local_cache_size_bytes",
			"Total disk space used by the ABFS local cache.",
			nil,
		),
		evictionGauge: provider.NewGauge(
			"abfs_cacheman_eviction_total",
			"Total number of objects evicted from the local cache.",
			nil,
		),
		buildDurationHist: provider.NewHistogram(
			"abfs_build_duration_seconds",
			"Total wall-clock duration of an ABFS build.",
			[]float64{30, 60, 120, 180, 240, 300, 600, 900, 1200, 1800, 3600, 7200},
			[]string{"build_goal", "status", "android_target"},
		),
		buildCacheHitRatioHist: provider.NewHistogram(
			"abfs_build_cache_hit_ratio",
			"Ratio of cache hits (0.0 to 1.0) for the build.",
			[]float64{0.0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 0.95, 0.99, 1.0},
			[]string{"build_goal", "status", "android_target"},
		),
		buildPhaseDurationHist: provider.NewHistogram(
			"abfs_build_phase_duration_seconds",
			"Time spent in various ninja build phases.",
			[]float64{0.1, 1, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200},
			[]string{"build_goal", "status", "android_target", "phase"},
		),
		buildCacheHitsTotal: provider.NewCounter(
			"abfs_build_cache_hits_total",
			"Total number of cache hits in builds.",
			[]string{"build_goal", "status", "android_target"},
		),
		buildCacheMissesTotal: provider.NewCounter(
			"abfs_build_cache_misses_total",
			"Total number of cache misses in builds.",
			[]string{"build_goal", "status", "android_target"},
		),
	}
	c.localGCThresholdNs.Store(int64(localGCThreshold))
	c.localGC = newLocalGCCoordinator(c.runLocalGCSweep)
	c.httpServer = &http.Server{
		Handler: c.httpHandler(),
	}
	// Initialize to local only clients and let setupRemote overwrite.
	c.setConfig(new(instance.Config))
	c.swapABFSClient(&localOnlyClient{})
	c.swapARESClient(&emptyARES{})

	if err := c.initLocalConfig(inst.GetConfig()); err != nil {
		return nil, err
	}

	inst.RegisterConfigChange(func(config *instance.Config) {
		c.incomingConfig.Store(config)
		select {
		case c.newConfigC <- struct{}{}:
		default:
		}
	})
	if err := inst.StartWatchingConfigFile(); err != nil {
		return nil, err
	}

	// Assume unconnected until we have confirmed.
	if !c.getConfig().LocalOnly {
		c.healthStatusCode.Store(int32(syscall.ENOTCONN))
	}

	return c, nil
}

func loadInterface[T any](p *atomic.Pointer[T]) T {
	if v := p.Load(); v != nil {
		return *v
	}
	var zero T
	return zero
}

func swapInterface[T any](p *atomic.Pointer[T], next T) T {
	var ptr *T
	if any(next) != nil {
		ptr = &next
	}
	if prev := p.Swap(ptr); prev != nil {
		return *prev
	}
	var zero T
	return zero
}

func (c *CacheMan) getConfig() *instance.Config {
	return c.config.Load()
}

func (c *CacheMan) setConfig(config *instance.Config) {
	c.config.Store(config)
}

func (c *CacheMan) getABFSClient() ABFSClient {
	return loadInterface(&c.abfsClient)
}

func (c *CacheMan) swapABFSClient(cli ABFSClient) ABFSClient {
	return swapInterface(&c.abfsClient, cli)
}

func (c *CacheMan) getARIClient() ari.BlobClient {
	return loadInterface(&c.ariClient)
}

func (c *CacheMan) swapARIClient(cli ari.BlobClient) ari.BlobClient {
	return swapInterface(&c.ariClient, cli)
}

func (c *CacheMan) getARESClient() ARESClient {
	return loadInterface(&c.aresClient)
}

func (c *CacheMan) swapARESClient(cli ARESClient) ARESClient {
	return swapInterface(&c.aresClient, cli)
}

func (c *CacheMan) getIdentityStore() rbe.IdentityStore {
	return loadInterface(&c.identityStore)
}

func (c *CacheMan) swapIdentityStore(store rbe.IdentityStore) rbe.IdentityStore {
	return swapInterface(&c.identityStore, store)
}

func (c *CacheMan) getRemoteState() remoteSetupState {
	return remoteSetupState(c.remoteState.Load())
}

func (c *CacheMan) setRemoteState(state remoteSetupState) {
	c.remoteState.Store(int32(state))
}

func (c *CacheMan) finishRemoteSetupStateLocked(config *instance.Config) {
	if config.LocalOnly {
		c.setRemoteState(remoteSetupNotStarted)
	} else if c.abfsInitFailed || c.rbeInitFailed || c.ariInitFailed {
		c.setRemoteState(remoteSetupFailed)
	} else {
		c.setRemoteState(remoteSetupReady)
	}
}

func (c *CacheMan) noRemotePush() bool {
	cfg := c.getConfig()
	return cfg.LocalOnly || cfg.RemoteReadOnly
}

func (c *CacheMan) isDAGSyncChanged(config *instance.Config) bool {
	if c.isRemoteChanged(config) {
		return true
	}
	if c.appliedRemoteConfig == nil {
		return true
	}
	if c.appliedRemoteConfig.ConcurrentUploads != config.ConcurrentUploads {
		return true
	}
	if c.appliedRemoteConfig.OfflineThreshold != config.OfflineThreshold {
		return true
	}

	return false
}

func (c *CacheMan) setupDAGSync(ctx context.Context, config *instance.Config, force bool) {
	if !force && !c.isDAGSyncChanged(config) {
		return
	}
	if c.cancelSync != nil {
		c.cancelSync()
		c.cancelSync = nil
	}
	c.sync.Store(nil)
	if config.LocalOnly || config.RemoteReadOnly {
		return
	}
	abfsClient := c.getABFSClient()
	// Skip DAGSync while on fallback localOnlyClient without marking indexed objects permanently Offline.
	if _, ok := abfsClient.(*localOnlyClient); ok {
		return
	}
	onPush := func(hash entities.Hash, reqType string) {
		// IndexEntries won't be present for ref, map, or phony
		// request types.
		if reqType == "ref" || reqType == "map" || reqType == "phony" {
			return
		}

		if err := c.markObjectRemote(hash, reqType); err != nil {
			c.printer.Printf("Unable to mark hash: %s remote, err: %v\n", hash, err)
		}
	}
	peekOffline := func(hash entities.Hash) (bool, bool) {
		entry := c.index.Get(hash)
		if entry == nil {
			return false, false
		}

		return entry.Offline, true
	}
	sync := dagsync.New(&dagsync.DagSyncOpts{
		Updater:          abfsClient,
		Accessor:         &dagSyncObjectAccessor{cache: c.store},
		OnPush:           onPush,
		WorkersCount:     config.ConcurrentUploads,
		OfflineThreshold: config.OfflineThreshold,
		PeekOffline:      peekOffline,
		Logger:           log.New(&printerLogWriter{c: c}, "", 0),
	})

	syncCtx, syncCancel := context.WithCancel(ctx)
	c.cancelSync = syncCancel
	c.sync.Store(sync)
	go sync.Start(syncCtx)

	c.tryAddPendingRefs()
}

func (c *CacheMan) getSync() *dagsync.DAGSync {
	return c.sync.Load()
}

func (c *CacheMan) tryAddPendingRefs() {
	sync := c.getSync()
	if c.refs == nil || sync == nil {
		return
	}
	pending, err := c.refs.CoalescePending()
	if err != nil {
		c.printer.Printf("Failed to retrieve pending refs from persistent store: %v\n", err)
		return
	}
	if len(pending) == 0 {
		return
	}

	c.printer.Printf("Enqueuing %d pending refs to sync queue...\n", len(pending))
	for _, p := range pending {
		srv, prj := p.Server, p.Project
		rfs := []entities.RefXchg{{
			Ref:     p.Ref,
			Current: p.Current,
			Desired: p.Desired,
		}}
		sync.XchgRefs(srv, prj, rfs, func(err error) {
			if err == nil {
				_ = c.refs.Delete(srv, prj, rfs)
				return
			}
			if shouldDiscardPendingRef(err) {
				_ = c.refs.Discard(srv, prj, rfs)
			}
		})
	}
}

func shouldDiscardPendingRef(err error) bool {
	if err == nil {
		return false
	}
	var mismatchErr *remote.ErrRefMismatch
	var tooLargeErr *remote.ErrMessageTooLarge
	var permErr *remote.ErrPermissionDenied
	// ErrLinkBuildFailed means dagsync already dropped the ref node; discard so c.refs stays in sync and does not pin GC.
	if errors.As(err, &mismatchErr) || errors.As(err, &tooLargeErr) || errors.As(err, &permErr) || errors.Is(err, dagsync.ErrLinkBuildFailed) {
		return true
	}
	if s, ok := status.FromError(err); ok && s.Code() == codes.PermissionDenied {
		return true
	}
	return false
}

type printerLogWriter struct {
	c *CacheMan
}

func (w *printerLogWriter) Write(p []byte) (n int, err error) {
	w.c.printer.Printf("%s", p)
	return len(p), nil
}

func (c *CacheMan) Printer() Printer {
	return c.printer
}

func (c *CacheMan) insertNextRelativeFetchReq(ctx context.Context, req *RelativeFetchReq, t entities.ObjectType) error {
	var nextFetch []entities.Hash
	var nextFetchType []entities.ObjectType
	var nextReqs []RelativeFetchReq

	if stat, err := c.store.Stat(ctx, req.Hash); err != nil {
		return err
	} else {
		if err := c.statStore.Put(req.Hash, stat); err != nil {
			return err
		}
	}

	switch t {
	case gitobjects.ObjectTypeDir:
		hash := req.Hash
		treeb, meta, err := c.store.GetTree(ctx, hash)
		if err != nil {
			return err
		}
		tree, err := entities.DecodeDir(treeb, meta)
		if err != nil {
			return err
		}
		for _, ent := range tree {
			t := entities.ObjectTypeBlob
			if ent.Mode == entities.FileModeDir {
				t = gitobjects.ObjectTypeDir
				nextFetch = append(nextFetch, ent.Hash)
				nextFetchType = append(nextFetchType, gitobjects.ObjectTypeDir)
			}
			if ent.Mode == entities.FileModeRegular || ent.Mode == entities.FileModeExecutable {
				err := c.statStore.Put(ent.Hash, entities.StatInfo{
					Size:    ent.Size,
					Mode:    ent.Mode,
					GitType: t,
				})
				if err != nil {
					return err
				}
			}
		}

		// TODO: add relativeObject of commit object
	}

	for i, h := range nextFetch {
		t := nextFetchType[i]
		if stat, ok := req.FetchStat.Next(); ok {
			nextReq := RelativeFetchReq{
				FetchReq: FetchReq{
					Hash:    h,
					ObjType: protocol.TypeObject,
				},
				FetchStat:   &stat,
				RequestType: t,
			}
			cb := func(err error) {
				if err != nil {
					c.printer.Printf("Failed to fetch (type=%s) for %s: %v\n", t, req.Hash, err)
				} else {
					if err := c.insertNextRelativeFetchReq(ctx, &nextReq, t); err != nil {
						c.printer.Printf("Failed to insert next relative fetch req for %s: %v\n", req.Hash, err)
					}
				}
			}
			nextReq.callback = cb
			nextReqs = append(nextReqs, nextReq)
		}
	}

	for _, req := range nextReqs {
		c.queueFetchReq(req.FetchReq)
	}
	return nil
}

func (f *FetchReq) Callback(err error) {
	if f.callback == nil {
		return
	}
	if st, ok := status.FromError(err); ok && st != nil {
		f.callback(st.Err())
	} else {
		f.callback(err)
	}
}

const (
	channelBufferMax = 1000000
)

type restoreState struct {
	index Index
	maps  *Maps
	refs  *Refs
}

func restoreStateWithClean(printer Printer, rootDir string, logDir string, enableIndex bool, cache *localcache.LocalCache, evictThreshold uint64) (restoreState, error) {
	var (
		index Index
		maps  *Maps
		refs  *Refs
		err   error
	)

	restore := func() error {
		if enableIndex {
			t := time.Now()
			printer.Println("Restoring Index...")
			index, err = setupIndex(rootDir, logDir, printer, cache, evictThreshold)
			if err != nil {
				return err
			}
			printer.Println("Restoring Index took", time.Since(t))
		} else {
			index = &EmptyIndex{}
		}
		t := time.Now()
		printer.Println("Restoring Maps...")
		maps, err = setupMaps(rootDir, printer)
		if err != nil {
			return err
		}
		printer.Println("Restoring Maps took", time.Since(t))

		t = time.Now()
		printer.Println("Restoring Refs...")
		refs, err = setupRefs(rootDir, printer)
		if err != nil {
			return err
		}
		printer.Println("Restoring Refs took", time.Since(t))

		return nil
	}
	if err := restore(); err != nil {
		// Close any partially opened stores before cleaning and retrying.
		_ = closeIfExist(index)
		_ = closeIfExist(maps)
		_ = closeIfExist(refs)
		// Clean and try again
		printer.Printf("Restoring state failed with err: %v, cleaning cache...\n", err)
		if err := clean(rootDir); err != nil {
			return restoreState{}, err
		}
		if err := restore(); err != nil {
			return restoreState{}, clierr.CLIErr("Failed to restore state: %v. Try `abfs cacheman clean -af`", err)
		}
	}

	return restoreState{index: index, maps: maps, refs: refs}, nil
}

func setupIndex(rootDir string, logDir string, printer Printer, cache *localcache.LocalCache, evictThreshold uint64) (Index, error) {
	trackUse := evictThreshold > 0
	opts := &IndexOptions{
		IndexStore:     NewBadgerIndexStore(path.Join(rootDir, "index"), printer, MaxEvictBatchSize, trackUse),
		Cache:          cache,
		EvictThreshold: evictThreshold,
		Printer:        printer,
		LogDir:         logDir,
	}
	index, err := NewIndex(opts)
	if err != nil {
		return nil, err
	}

	return index, nil
}

func setupMaps(rootDir string, printer Printer) (*Maps, error) {
	mapStore := NewBadgerMapStore(path.Join(rootDir, "map"), printer, DefaultTTLHours)
	m, err := NewMaps(mapStore)
	if err != nil {
		return nil, err
	}

	return m, nil
}

func setupRefs(rootDir string, printer Printer) (*Refs, error) {
	refsStore := NewBadgerRefsStore(path.Join(rootDir, "refs"), printer)
	r, err := NewRefs(refsStore)
	if err != nil {
		return nil, err
	}

	return r, nil
}

func (c *CacheMan) setupTunnels(config *instance.Config, force bool) error {
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	c.closeTunnels()

	if config.LocalOnly {
		return nil
	}

	if len(config.TunnelPorts) > 0 {
		if len(config.TunnelPorts) != len(config.RemoteServers) {
			return fmt.Errorf("tunnel ports and remote servers must have the same length")
		}
	}

	c.tunnels = make([]*tunnel, len(config.TunnelPorts))
	for i, port := range config.TunnelPorts {
		if c.isStopped(context.Background()) {
			c.closeTunnels()
			return nil
		}
		if port > 0 {
			c.printer.Printf("Setting up port forward on %d to %s...\n", port, config.RemoteServers[i])
			conn, err := portForward(c.closeChan, c.printer, config.RemoteZone, config.RemoteProject, config.RemoteServers[i], port)
			if err != nil {
				c.printer.Printf("Warning: failed to setup tunnel on port %d: %v\n", port, err)
				continue
			}
			c.tunnels[i] = conn
		}
	}
	return nil
}

func (c *CacheMan) closeTunnels() {
	for _, c := range c.tunnels {
		if c != nil {
			c.Close()
		}
	}
	c.tunnels = nil
}

func (c *CacheMan) openStore(config *instance.Config) (retErr error) {

	cacheOpts := []localcache.CacheOpt{localcache.FsyncOpt(config.FsyncObjects)}
	if config.NoObjectCompression {
		cacheOpts = append(cacheOpts, localcache.NoObjectCompressionOpt())
	}
	cache, err := localcache.NewCache(config.CacheDir, cacheOpts...)
	exclusive := false
	if err != nil {
		if errors.Is(err, localcache.ErrIncompatibleExisting) {
			exclusiveOpts := append(cacheOpts, localcache.BypassCompatCheckOpt(), localcache.ExclusiveLockOpt())
			cache, err = localcache.NewCache(config.CacheDir, exclusiveOpts...)
			exclusive = true
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			if err := cache.Close(); err != nil {
				c.printer.Printf("cache.Close failed: %v\n", err)
			}
			return
		}
		if exclusive {
			// The flock package we use does not ideally update internal state on
			// lock state transitions.
			// e.g. If we want to go from exclusive -> shared -> exclusive, the
			// final exclusive attempt is short circuited and ignored. Inserting an
			// Unlock() between the transition will clear state.
			if err := cache.Unlock(); err != nil {
				c.printer.Printf("cache.Unlock failed: %v\n", err)
			}
			if err := cache.RLock(); err != nil {
				c.printer.Printf("cache.RLock failed: %v\n", err)
			}
		}
	}()

	if !cache.CompatibleExistingCache() {
		c.printer.Println("Uncorrectable cache incompatability detected. Cleaning cache...")
		err := uprevCacheUncorrectable(config.CacheDir)
		if err != nil {
			return err
		}
	}

	c.maintenanceLock.Lock()
	defer c.maintenanceLock.Unlock()

	if err := closeIfExist(c.index); err != nil {
		return fmt.Errorf("failed to close index: %w", err)
	}

	if err := closeIfExist(c.maps); err != nil {
		return fmt.Errorf("failed to close maps: %w", err)
	}

	if err := closeIfExist(c.refs); err != nil {
		return fmt.Errorf("failed to close refs: %w", err)
	}

	restoreState, err := restoreStateWithClean(c.printer, config.CacheDir, config.LogDir, config.EnableIndex, cache, config.EvictThreshold)
	if err != nil {
		return err
	}

	c.index = restoreState.index
	c.maps = restoreState.maps
	c.refs = restoreState.refs
	c.store = cache

	return nil
}

func preserveField[T comparable](changed *[]string, name string, dst *T, prev T) {
	if *dst != prev {
		*dst = prev
		*changed = append(*changed, name)
	}
}

// preserveStartupConfig returns an effective config with all startup-only fields
// preserved from prev, plus the names of any startup-only fields that differed.
// Startup-only fields bind sockets, log files, Badger/localcache stores, or startup
// worker pools (LocalOnly), and therefore require restarting cacheman.
func preserveStartupConfig(prev, next *instance.Config) (*instance.Config, []string) {
	if prev == nil {
		return next, nil
	}
	cp := *next
	var changed []string
	preserveField(&changed, "log-dir", &cp.LogDir, prev.LogDir)
	preserveField(&changed, "cache-dir", &cp.CacheDir, prev.CacheDir)
	preserveField(&changed, "evict-threshold", &cp.EvictThreshold, prev.EvictThreshold)
	preserveField(&changed, "fsync-objects", &cp.FsyncObjects, prev.FsyncObjects)
	preserveField(&changed, "no-object-compression", &cp.NoObjectCompression, prev.NoObjectCompression)
	preserveField(&changed, "enable-index", &cp.EnableIndex, prev.EnableIndex)
	preserveField(&changed, "local-only", &cp.LocalOnly, prev.LocalOnly)
	if len(changed) == 0 {
		return next, nil
	}
	return &cp, changed
}

// initLocalConfig initializes startup-only local resources (log printer, UDS sockets,
// localcache, Badger stores, block size) once in New().
func (c *CacheMan) initLocalConfig(config *instance.Config) error {
	if err := c.setupLogPrinter(config); err != nil {
		return err
	}

	if err := c.listenUDSes(config); err != nil {
		return err
	}

	if err := c.openStore(config); err != nil {
		return err
	}

	if err := c.populateBlockSize(config.CacheDir); err != nil {
		return err
	}

	c.setConfig(config)
	return nil
}

// applyRuntimeConfig publishes live-reloadable config changes without touching active
// sockets, log printers, stores, or startup worker pools (LocalOnly). Startup-only fields
// are preserved; runtime flags (e.g. EagerPush, GitPrefetching, RefUpdateTimeout, Class,
// RemoteReadOnly) take effect immediately, and setupRemote applies remote client/tunnel/sync
// changes asynchronously.
func (c *CacheMan) applyRuntimeConfig(config *instance.Config) {
	effective, changed := preserveStartupConfig(c.getConfig(), config)
	if len(changed) > 0 {
		c.printer.Printf("Warning: startup-only config changes (%s) require restarting cacheman to take effect\n", strings.Join(changed, ", "))
	}

	c.setConfig(effective)
}

// isRemoteChanged reports whether any live-reloadable remote config field differs from
// appliedRemoteConfig, triggering tunnel/client/watcher/DAGSync teardown and recreation.
func (c *CacheMan) isRemoteChanged(config *instance.Config) bool {
	if c.appliedRemoteConfig == nil {
		return true
	}
	if c.appliedRemoteConfig.RBEAsCAS != config.RBEAsCAS {
		return true
	}
	if c.appliedRemoteConfig.RBERemote != config.RBERemote {
		return true
	}
	if c.appliedRemoteConfig.RBEInstance != config.RBEInstance {
		return true
	}
	if c.appliedRemoteConfig.RBECredHelper != config.RBECredHelper {
		return true
	}
	if !reflect.DeepEqual(c.appliedRemoteConfig.RBECredHelperArgs, config.RBECredHelperArgs) {
		return true
	}
	if c.appliedRemoteConfig.RemoteReadOnly != config.RemoteReadOnly {
		return true
	}
	if !reflect.DeepEqual(c.appliedRemoteConfig.RemoteServers, config.RemoteServers) {
		return true
	}
	if c.appliedRemoteConfig.CachemanRemoteConnsPerServer != config.CachemanRemoteConnsPerServer {
		return true
	}
	if !reflect.DeepEqual(c.appliedRemoteConfig.TunnelPorts, config.TunnelPorts) {
		return true
	}
	if !reflect.DeepEqual(c.appliedRemoteConfig.GetAuthInfo(), config.GetAuthInfo()) {
		return true
	}
	return false
}

// setupRemote applies live-reloadable remote config (tunnels, ABFS/RBE/ARI/ARES clients,
// overrides watcher, DAGSync) under remoteSetupLock using the latest c.getConfig().
func (c *CacheMan) setupRemote(ctx context.Context, force bool) error {
	c.remoteSetupLock.Lock()
	defer c.remoteSetupLock.Unlock()

	if c.isStopped(ctx) {
		return nil
	}

	config := c.getConfig()
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	c.setRemoteState(remoteSetupInProgress)

	if err := c.setupTunnels(config, force); err != nil {
		c.printer.Printf("Warning: failed to setup tunnels: %v\n", err)
	}
	if c.isStopped(ctx) {
		c.closeTunnels()
		return nil
	}

	c.setupRemoteClientsLocked(ctx, config, force)
	if !c.isStopped(ctx) {
		c.appliedRemoteConfig = config
	}
	return nil
}

// setupRemoteClientsLocked initializes remote clients and watchers under remoteSetupLock.
// Each setup* step tears down its prior state first so retries are idempotent and never leak resources.
func (c *CacheMan) setupRemoteClientsLocked(ctx context.Context, config *instance.Config, force bool) {
	if config.RBEAsCAS {
		c.abfsInitFailed = false
		c.ariInitFailed = false
		if err := c.setupRBE(config, force); err != nil {
			c.printer.Printf("Warning: failed to setup RBE: %v\n", err)
			c.rbeInitFailed = true
		} else {
			c.rbeInitFailed = false
		}
	} else {
		c.rbeInitFailed = false
		if err := c.setupABFSClient(config, force); err != nil {
			c.printer.Printf("Warning: failed to setup ABFS client: %v\n", err)
			c.abfsInitFailed = true
		} else {
			c.abfsInitFailed = false
		}
		if err := c.setupARI(config, force); err != nil {
			c.printer.Printf("Warning: failed to setup ARI: %v\n", err)
			c.ariInitFailed = true
		} else {
			c.ariInitFailed = false
		}
	}

	if err := c.setupRemoteConfig(config, force); err != nil {
		c.printer.Printf("Warning: failed to setup remote config: %v\n", err)
	}

	if err := c.setupARESClient(config, c.newARES, force); err != nil {
		c.printer.Printf("Warning: failed to setup ARES client: %v\n", err)
	}

	if c.isStopped(ctx) {
		return
	}
	c.setupDAGSync(ctx, config, force)
	c.finishRemoteSetupStateLocked(config)
}

// retryRemoteClientInit retries only the client initializations that failed, without tearing down already-healthy clients or watchers.
func (c *CacheMan) retryRemoteClientInit(ctx context.Context) {
	c.remoteSetupLock.Lock()
	defer c.remoteSetupLock.Unlock()

	if c.isStopped(ctx) || c.getRemoteState() != remoteSetupFailed {
		return
	}

	c.setRemoteState(remoteSetupInProgress)

	config := c.getConfig()
	needDAGSync := false
	if c.abfsInitFailed {
		if err := c.setupABFSClient(config, true); err != nil {
			c.printer.Printf("Warning: failed to setup ABFS client: %v\n", err)
		} else {
			c.abfsInitFailed = false
			needDAGSync = true
			if err := c.setupRemoteConfig(config, true); err != nil {
				c.printer.Printf("Warning: failed to setup remote config: %v\n", err)
			}
		}
	}

	if c.rbeInitFailed {
		if err := c.setupRBE(config, true); err != nil {
			c.printer.Printf("Warning: failed to setup RBE: %v\n", err)
		} else {
			c.rbeInitFailed = false
			needDAGSync = true
		}
	}

	if c.ariInitFailed {
		if err := c.setupARI(config, true); err != nil {
			c.printer.Printf("Warning: failed to setup ARI: %v\n", err)
		} else {
			c.ariInitFailed = false
		}
	}

	if c.isStopped(ctx) {
		return
	}
	if needDAGSync {
		c.setupDAGSync(ctx, config, true)
	}
	c.finishRemoteSetupStateLocked(config)
}

// closeIfExist closes c if it is non-nil, handling both nil interfaces and typed nil pointers.
func closeIfExist(c io.Closer) error {
	if c == nil {
		return nil
	}
	if v := reflect.ValueOf(c); v.Kind() == reflect.Pointer && v.IsNil() {
		return nil
	}
	return c.Close()
}

func (c *CacheMan) setupRBE(config *instance.Config, force bool) error {
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	if err := closeIfExist(c.swapABFSClient(&localOnlyClient{})); err != nil {
		c.printer.Printf("Error closing abfs client: %v\n", err)
	}
	if err := closeIfExist(c.swapARIClient(nil)); err != nil {
		c.printer.Printf("Error closing ari client: %v\n", err)
	}

	if !config.RBEAsCAS || config.LocalOnly {
		if err := closeIfExist(c.swapIdentityStore(nil)); err != nil {
			c.printer.Printf("Error closing identity store: %v\n", err)
		}
		return nil
	}

	rbeRemote := config.RBERemote

	// Dial RBE before opening identityStore so failed credential checks don't churn Badger.
	ctx := context.Background()
	// Initialize RBE SDK client with timeouts suitable for large repositories (e.g. Android Superproject).
	rbeClient, err := rc.NewClient(ctx, config.RBEInstance, rbe.DialParams(
		rbeRemote,
		config.RBECredHelper,
		config.RBECredHelperArgs,
	), rc.RPCTimeouts{
		"GetTree":          15 * time.Minute,
		"BatchReadBlobs":   5 * time.Minute,
		"BatchUpdateBlobs": 5 * time.Minute,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize RBE client: %w", err)
	}

	// Reuse an already-open identityStore across live RBE reconfigs to avoid BadgerDB
	// close/reopen churn and /identity-{get,put} outages during RBE client reconnects.
	idStore := c.getIdentityStore()
	if idStore == nil {
		idStore, err = rbe.NewBadgerIdentityStore(path.Join(config.CacheDir, "identity"))
		if err != nil {
			_ = rbeClient.Close()
			return fmt.Errorf("failed to open identity store: %w", err)
		}
		c.swapIdentityStore(idStore)
	}

	// TODO: Rename abfsClient to something more generic.
	c.swapABFSClient(rbe.NewRBEClient(&rexec.Client{GrpcClient: rbeClient}, idStore))
	c.swapARIClient(ari.NewClient(&rexec.Client{GrpcClient: rbeClient}))
	return nil
}

func (c *CacheMan) setupARI(config *instance.Config, force bool) error {
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	if config.RBEAsCAS {
		// ariClient is already initialized from shared rbeClient in setupRBE.
		return nil
	}

	if err := closeIfExist(c.swapARIClient(nil)); err != nil {
		c.printer.Printf("Error closing ari client: %v\n", err)
	}

	if config.LocalOnly || config.RBEInstance == "" || config.RBERemote == "" {
		return nil
	}

	ctx := context.Background()
	rbeClient, err := rc.NewClient(ctx, config.RBEInstance, rbe.DialParams(
		config.RBERemote,
		config.RBECredHelper,
		config.RBECredHelperArgs,
	))
	if err != nil {
		return fmt.Errorf("failed to initialize RBE client for ARI: %w", err)
	}

	c.swapARIClient(ari.NewClient(&rexec.Client{GrpcClient: rbeClient}))
	return nil
}

func (c *CacheMan) listenUDSes(config *instance.Config) error {
	socketPath := path.Join(config.CacheDir, "socket")
	httpSocketPath := path.Join(config.CacheDir, "http.socket")
	lock := flock.New(socketPath + ".lock")
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("the cacheman socket is locked")
	}

	_ = os.Remove(socketPath)
	binSocket, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}

	_ = os.Remove(httpSocketPath)
	httpSocket, err := net.Listen("unix", httpSocketPath)
	if err != nil {
		return err
	}

	c.socketLock = lock
	c.socket = binSocket
	c.httpSocket = httpSocket

	return nil
}

func (c *CacheMan) setupLogPrinter(config *instance.Config) error {
	logPath := filepath.Join(config.LogDir, "cacheman")

	if err := os.MkdirAll(path.Dir(logPath), 0755); err != nil {
		return err
	}

	printer, err := NewResilientPrinter(logPath)
	if err != nil {
		return fmt.Errorf("failed to create resilient printer: %w", err)
	}
	if err := closeIfExist(c.printer); err != nil {
		log.Printf("Error closing printer: %v\n", err)
	}
	c.printer = printer
	return nil
}

func (c *CacheMan) populateBlockSize(cacheDir string) error {
	var statfs syscall.Statfs_t
	if err := syscall.Statfs(cacheDir, &statfs); err != nil {
		return err
	}

	c.cacheBlockSize = statfs.Bsize

	return nil
}

func (c *CacheMan) setupABFSClient(config *instance.Config, force bool) error {
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	if err := closeIfExist(c.swapABFSClient(&localOnlyClient{})); err != nil {
		c.printer.Printf("Error closing abfs client: %v\n", err)
	}
	if err := closeIfExist(c.swapIdentityStore(nil)); err != nil {
		c.printer.Printf("Error closing identity store: %v\n", err)
	}

	if config.LocalOnly || config.RBEAsCAS {
		return nil
	}

	abfsServers := config.EffectiveRemoteServers()
	if len(abfsServers) <= 0 {
		c.printer.Println("No remote servers configured, running with local-only fallback")
		return nil
	}

	connsPerServer := config.EffectiveCachemanRemoteConnsPerServer()
	if connsPerServer > 1 {
		c.printer.Printf("Multiplexing across %d connections per server\n", connsPerServer)
	}

	abfsClient, err := client.NewABFSClient(&client.ABFSClientOpts{
		Servers:         abfsServers,
		ConnsPerServer:  connsPerServer,
		AuthInfo:        config.GetAuthInfo(),
		SkipHealthCheck: true,
	})
	if err != nil {
		return err
	}

	c.swapABFSClient(abfsClient)

	return nil
}

func (c *CacheMan) setupRemoteConfig(config *instance.Config, force bool) error {
	// Check before canceling so a no-op setupRemote call doesn't kill an active watcher.
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	if c.cancelOverridesWatch != nil {
		c.cancelOverridesWatch()
		c.cancelOverridesWatch = nil
	}

	if config.LocalOnly || config.RBEAsCAS {
		return nil
	}

	// Defer starting the watcher until abfsClient is live; retryRemoteClientInit will re-run this on recovery.
	if _, ok := c.getABFSClient().(*localOnlyClient); ok {
		return nil
	}

	ctx, cancel := context.WithCancel(c.serverCtx)
	if err := c.watchClientsOverrides(ctx); err != nil {
		cancel()
		return err
	}
	c.cancelOverridesWatch = cancel

	return nil
}

func (c *CacheMan) setupARESClient(config *instance.Config, newARES NewARESFunc, force bool) error {
	if !force && !c.isRemoteChanged(config) {
		return nil
	}

	// Close any prior ARES client so retries/reconfigs don't leak gRPC connections.
	if err := closeIfExist(c.swapARESClient(&emptyARES{})); err != nil {
		c.printer.Printf("Error closing ares client: %v\n", err)
	}

	if config.LocalOnly {
		return nil
	}

	if newARES == nil {
		c.printer.Println("Remote execution is not set")
		return nil
	}

	abfsServers := config.EffectiveRemoteServers()
	if len(abfsServers) <= 0 {
		c.printer.Println("Remote execution is not set")
		return nil
	}
	client, err := newARES(abfsServers[0], config.GetAuthInfo())
	if err != nil {
		c.printer.Printf("Remote execution not supported in current configuration. Only local execution will be used: %v\n", err)
		return nil
	}

	c.printer.Println("Remote execution is supported")
	c.swapARESClient(&aresSupported{client})
	return nil
}

func (c *CacheMan) watchClientsOverrides(ctx context.Context) error {
	abfsClient := c.getABFSClient()
	if _, ok := abfsClient.(*localOnlyClient); ok {
		return nil
	}
	hp, err := hashpath.Parse(instance.ClientsConfigsHashPath)
	if err != nil {
		return err
	}

	go remoteconfig.WatchConfig(ctx, hp, remote.NewRemoteStore(abfsClient), func(overrides *instance.ConfigRemoteOverrides, hash entities.Hash) {
		if ctx.Err() != nil {
			return
		}
		c.instance.SetNewRemoteConfig(c.resolveRemoteConfig(overrides))
	})

	return nil
}

func (c *CacheMan) resolveRemoteConfig(overrides *instance.ConfigRemoteOverrides) *instance.ConfigOptional {
	clientInfo := instance.ClientInfo{
		User:    c.instance.User,
		Class:   c.getConfig().Class,
		Version: version.Version(),
	}

	return instance.ResolveRemoteConfig(clientInfo, overrides)
}

func clean(rootDir string) error {
	return errors.Join(
		entities.IgnoreNotExistErr(cleanDir(path.Join(rootDir, "objects"), nil)),
		entities.IgnoreNotExistErr(cleanDir(path.Join(rootDir, "blobs"), nil)),
		entities.IgnoreNotExistErr(cleanDir(path.Join(rootDir, "aris"), nil)),
		entities.IgnoreNotExistErr(cleanDirAll(path.Join(rootDir, "map"))),
		entities.IgnoreNotExistErr(cleanDir(path.Join(rootDir, "tmp"), nil)),
		entities.IgnoreNotExistErr(cleanDir(path.Join(rootDir, "index"), nil)),
		entities.IgnoreNotExistErr(cleanDirAll(path.Join(rootDir, "refs"))),
	)
}

// uprevCacheUncorrectable wipes the entire cache and should be used when
// a version uprev is not possible or too expensive to correct in place.
func uprevCacheUncorrectable(rootDir string) error {
	if err := clean(rootDir); err != nil {
		return err
	}
	return localcache.WriteCacheVersion(rootDir, localcache.CacheVersion)
}

func timeoutFromStrOrDefault(timeoutStr string, defaultTimeout time.Duration) (time.Duration, error) {
	timeout := defaultTimeout
	if timeoutStr != "" {
		n, err := strconv.ParseInt(timeoutStr, 10, 32)
		if err != nil {
			return timeout, fmt.Errorf("cannot parse int timeout: %s", err)
		}
		timeout = time.Duration(n) * time.Second
	}

	return timeout, nil
}

func (c *CacheMan) logPanic() {
	if p := recover(); p != nil {
		c.printer.Printf("panic %v\n", p)
		runtimedebug.PrintStack()
	}
}

func (c *CacheMan) registerCallback(req FetchReq) (isFirst bool) {
	c.requestCallbacksLock.Lock()
	defer c.requestCallbacksLock.Unlock()
	return c.registerCallbackLocked(req)
}

func (c *CacheMan) registerCallbackLocked(req FetchReq) (isFirst bool) {
	callbacks, exists := c.requestCallbacks[req.Hash]
	callbacks = append(callbacks, req.Callback)
	c.requestCallbacks[req.Hash] = callbacks
	if exists {
		c.fetchObjReqs.UpdatePriority(req.Hash, req.Priority)
	}
	return !exists
}

func (c *CacheMan) performCallbacks(hash entities.Hash, err error) {
	c.requestCallbacksLock.Lock()
	callbacks := c.requestCallbacks[hash]
	delete(c.requestCallbacks, hash)
	c.requestCallbacksLock.Unlock()

	for _, cb := range callbacks {
		cb(err)
	}
}

func (c *CacheMan) fetchBlob(ctx context.Context, hash entities.Hash) (int64, error) {
	var retErr error
	reader, err := c.getABFSClient().GetObject(ctx, hash)
	if err != nil {
		return 0, err
	}
	defer entities.CloseErrCheck(reader, &retErr)

	blobSize, err := objects.ReadBlobHeader(reader)
	if err != nil {
		return 0, err
	}

	if err := c.store.WriteBlob(ctx, hash, reader); err != nil {
		return 0, err
	}
	// Return the disk block size used for this blob so callers avoid re-reading disk.
	return bytesUsed(blobSize, c.cacheBlockSize), nil
}

type countingReader struct {
	reader io.Reader
	count  int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.reader.Read(p)
	cr.count += int64(n)
	return n, err
}

func (c *CacheMan) fetchARI(ctx context.Context, ari string, hash entities.Hash) (int64, error) {
	var retErr error
	ariClient := c.getARIClient()
	if ariClient == nil {
		return 0, errors.New("no client configured to fetch ARI")
	}
	reader, err := ariClient.FetchBlob(ctx, ari)
	if err != nil {
		return 0, err
	}
	defer entities.CloseErrCheck(reader, &retErr)

	if hash.IsZero() {
		hash = entities.Hash(sha1.Sum([]byte(ari)))
	}

	cr := &countingReader{reader: reader}
	if err := c.store.WriteARI(ctx, hash, cr); err != nil {
		return 0, err
	}
	// Return the disk block size computed from measured bytes written.
	return bytesUsed(cr.count, c.cacheBlockSize), nil
}

func (c *CacheMan) fetchCASBlob(ctx context.Context, sha256Hex string, size int64) (int64, error) {
	if c.store != nil {
		has, err := c.store.HasCASBlob(ctx, sha256Hex)
		if err == nil && has {
			return bytesUsed(size, c.cacheBlockSize), nil
		}
	}
	ariClient := c.getARIClient()
	if ariClient == nil {
		return 0, errors.New("no client configured to fetch CAS blob from RBE")
	}
	ariStr := fmt.Sprintf("rbe:%s:%d", sha256Hex, size)
	reader, err := ariClient.FetchBlob(ctx, ariStr)
	if err != nil {
		return 0, err
	}
	var retErr error
	defer entities.CloseErrCheck(reader, &retErr)

	cr := &countingReader{reader: reader}
	if err := c.store.WriteCASBlob(ctx, sha256Hex, cr); err != nil {
		return 0, err
	}
	return bytesUsed(cr.count, c.cacheBlockSize), nil
}

var errCachemanStopping = errors.New("cacheman is shutting down")

func (c *CacheMan) isStopping() bool {
	if c.closeChan == nil {
		return false
	}
	select {
	case <-c.closeChan:
		return true
	default:
		return false
	}
}

func (c *CacheMan) isStopped(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return c.isStopping()
}

func (c *CacheMan) fetchObjectsWorker(ctx context.Context) {
	defer c.logPanic()

	for !c.isStopped(ctx) {
		req, ok := c.fetchObjReqs.Pop()
		if !ok || c.isStopped(ctx) {
			break
		}

		c.handleFetchReq(ctx, req)
	}
}

func (c *CacheMan) indexObjectsWorker(ctx context.Context) {
	defer c.logPanic()

	for !c.isStopped(ctx) {
		req, ok := c.indexObjReqs.Pop()
		if !ok || c.isStopped(ctx) {
			break
		}

		objType := protocol.ParseRequestType(req.RawType)
		if objType != req.ObjType {
			actualStat := c.fetchQueueStat(objType)
			actualStat.Output.Add(1)
			actualStat.Input.Add(1)
			req.ReqStat.Output.Add(-1)
			req.ReqStat.Input.Add(-1)
		}
		if _, err := c.addFetchedObjectToIndexWithSize(req.Hash, req.EntryType, req.Size); err != nil {
			c.printer.Printf("Failed to index fetched object %s: %v\n", req.Hash, err)
			req.ReqStat.Errors.Add(1)
		}
		if c.pendingAdd != nil {
			c.pendingAdd.Remove(req.Hash)
		}
	}
}

// EnqueueNewObject pushes locally created object notifications to an asynchronous
// queue for background indexing and eager-push without blocking the socket reader.
func (c *CacheMan) EnqueueNewObject(hash entities.Hash, objType protocol.RequestObjectType) {
	c.newObjReqs.Push(NewObjectReq{Hash: hash, ObjType: objType})
}

// NotifyUse records a touched hash into an in-memory deduplicated aggregator,
// which is flushed periodically in batches by notifyUseWorker.
func (c *CacheMan) NotifyUse(hash entities.Hash) {
	c.notifyUseAgg.Add(hash)
}

// newObjectsWorker drains the newObjReqs queue and processes local object
// metadata calculation, BadgerDB index insertion, and remote eager-push in the background.
func (c *CacheMan) newObjectsWorker(ctx context.Context) {
	defer c.logPanic()

	for !c.isStopped(ctx) {
		req, ok := c.newObjReqs.Pop()
		if !ok || c.isStopped(ctx) {
			break
		}
		c.NewObject(req.Hash, req.ObjType)
	}
}

// notifyUseWorker periodically flushes coalesced LRU touch notifications to
// the index store using UseMany in a single concurrent batch.
func (c *CacheMan) notifyUseWorker(ctx context.Context) {
	defer c.logPanic()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	flush := func() {
		hashes := c.notifyUseAgg.Flush()
		if len(hashes) == 0 {
			return
		}
		if err := c.index.UseMany(hashes); err != nil {
			c.printer.Printf("notifyUseWorker failed to UseMany: %v\n", err)
		}
	}

	for {
		select {
		case <-c.closeChan:
			flush()
			return
		case <-ticker.C:
			flush()
		}
	}
}

func (c *CacheMan) fetchQueueStat(t protocol.RequestObjectType) *protocol.QueueStat {
	switch t {
	case protocol.TypeBlob:
		return c.fetchBlobsStat
	case protocol.TypeTree:
		return c.fetchTreesStat
	case protocol.TypeARI:
		return c.fetchARIsStat
	case protocol.TypeCASBlob:
		return c.fetchCASBlobsStat
	default:
		return c.fetchObjectsStat
	}
}

func (c *CacheMan) handleFetchReq(ctx context.Context, req FetchReq) {
	reqStat := c.fetchQueueStat(req.ObjType)

	reqStat.Active.Add(1)
	defer reqStat.Active.Add(-1)
	reqStat.Output.Add(1)

	// Synchronously track this hash in pendingAdd before writing the file to disk or
	// unblocking CASFS callbacks. This ensures neither maintenanceWalkDir nor NewObject
	// can ever observe the fetched file on disk before it is tracked as remote.
	//
	// This is low cost on the blocking path because:
	// 1. Purely in-memory: pendingAdd simply acquires a lightweight Mutex and increments
	//    an in-memory map entry.
	// 2. Zero disk I/O: no file stating (os.Stat) or disk reads are performed.
	// 3. Zero DB contention: no BadgerDB transaction commits, WAL writes, or lock retry loops.
	if c.pendingAdd != nil {
		c.pendingAdd.Add(req.Hash)
	}

	t, sz, err := c.doFetch(ctx, req)
	if err != nil {
		if c.pendingAdd != nil {
			c.pendingAdd.Remove(req.Hash)
		}
		// Local-only objects (e.g. EvalResponse map targets) swept by GC may not exist remotely.
		if debug || req.ObjType != protocol.TypeObject || !entities.IsNotExist(err) {
			c.printer.Printf("error while fetching %s %s: %v\n", req.ObjType, req.Hash, err)
		}
		reqStat.Errors.Add(1)
		c.performCallbacks(req.Hash, err)
		return
	}

	// Unblock CASFS immediately now that the object is written to disk.
	// This eliminates DB commit latency from the user-facing read path.
	c.performCallbacks(req.Hash, nil)

	// Offload index registration to a dedicated dynamic queue to avoid blocking
	// the fetch worker or stalling subsequent requests in the fetch queue.
	// Carry the precomputed on-disk size to avoid redundant disk I/O in the index worker.
	c.indexObjReqs.Push(IndexReq{
		Hash:      req.Hash,
		EntryType: ObjectTypeToEntryType(t),
		ObjType:   req.ObjType,
		ReqStat:   reqStat,
		RawType:   t,
		Size:      sz,
	})
}

func (c *CacheMan) doFetch(ctx context.Context, req FetchReq) (string, int64, error) {
	if req.ObjType == protocol.TypeBlob {
		sz, err := c.fetchBlob(ctx, req.Hash)
		return "blob", sz, err
	}
	if req.ObjType == protocol.TypeARI {
		sz, err := c.fetchARI(ctx, req.ARI, req.Hash)
		return "ari", sz, err
	}
	if req.ObjType == protocol.TypeCASBlob {
		sz, err := c.fetchCASBlob(ctx, req.SHA256Hex, req.Size)
		return "cas_blob", sz, err
	}
	return c.fetchGenericObject(ctx, req.Hash)
}

// entrySize returns the size used on disk, not the bytes of data.
func (c *CacheMan) entrySize(hash entities.Hash, entryType EntryType) (int64, error) {
	ctx := context.Background()

	switch entryType {
	case EntryTypeBlob, EntryTypeObject, EntryTypeARI:
		hdr, err := c.store.ObjectHeader(ctx, hash)
		if err != nil {
			return 0, err
		}
		return bytesUsed(hdr.FileSize(), c.cacheBlockSize), nil
	case EntryTypeTree:
		hdr, err := c.store.ObjectHeader(ctx, hash)
		if err != nil {
			return 0, err
		}

		rawMetaSz, err := c.store.MetaSize(ctx, hash)
		if err != nil {
			if !entities.IsNotExist(err) {
				return 0, err
			}
			// Loose Git trees written via .git/objects may not have a .tree metadata file
			// or may reference local-only blobs unknown to the remote server. Best-effort
			// generate metadata locally; if that still fails, fall back to rawMetaSz = 0
			// so the tree is always indexed and eligible for Mark/Sweep GC.
			if err := c.ensureMeta(ctx, hash); err == nil {
				rawMetaSz, _ = c.store.MetaSize(ctx, hash)
			} else {
				rawMetaSz = 0
			}
		}

		return bytesUsed(hdr.FileSize(), c.cacheBlockSize) + bytesUsed(rawMetaSz, c.cacheBlockSize), nil
	default:
		return 0, fmt.Errorf("unknown entry type %v", entryType)
	}
}

func (c *CacheMan) makeIndexEntryWithSize(hash entities.Hash, entryType EntryType, remote bool, sz int64) (*IndexKeyEntry, error) {
	if sz <= 0 {
		var err error
		sz, err = c.entrySize(hash, entryType)
		if err != nil {
			return nil, err
		}
	}

	offline := !remote && c.noRemotePush()

	return &IndexKeyEntry{
		Key: hash,
		IndexEntry: &IndexEntry{
			EntryType:     entryType,
			Loose:         true,
			Local:         true,
			Remote:        remote,
			Offline:       offline,
			Size:          uint64(sz),
			LastAliveTime: time.Now(),
		},
	}, nil
}

func (c *CacheMan) makeFetchedIndexEntryWithSize(hash entities.Hash, entryType EntryType, sz int64) (*IndexKeyEntry, error) {
	return c.makeIndexEntryWithSize(hash, entryType, true, sz)
}

func (c *CacheMan) addFetchedObjectsToIndex(entries []*IndexKeyEntry) error {
	if !c.getConfig().EnableIndex || len(entries) == 0 {
		return nil
	}
	_, _, err := c.index.PutMany(entries)
	return err
}

func (c *CacheMan) addObjectToIndex(hash entities.Hash, entryType EntryType, remote bool) (notifyRemote bool, err error) {
	return c.addObjectToIndexWithSize(hash, entryType, remote, 0)
}

// addObjectToIndexWithSize adds an object to the index with a precomputed size, falling back to
// entrySize() only if sz <= 0. This allows asynchronous index workers to bypass redundant disk reads.
func (c *CacheMan) addObjectToIndexWithSize(hash entities.Hash, entryType EntryType, remote bool, sz int64) (notifyRemote bool, err error) {
	if !c.getConfig().EnableIndex {
		return false, nil
	}

	// If this object came from a fetch and is still pending asynchronous index registration,
	// we know that it already exists on the remote server.
	// Promote it to remote here so that we skip re-notifying remote of an object it already has.
	if !remote && c.pendingAdd != nil && c.pendingAdd.Has(hash) {
		remote = true
	}

	ke, err := c.makeIndexEntryWithSize(hash, entryType, remote, sz)
	if err != nil {
		return false, err
	}

	_, _, prevEnt, _, err := c.index.Put(ke.Key, ke.IndexEntry)
	if err != nil {
		return false, err
	}
	return !remote && !ke.Offline && (prevEnt == nil || !prevEnt.Remote), nil
}

func (c *CacheMan) addLocalObjectToIndex(hash entities.Hash, entryType EntryType) (notifyRemote bool, err error) {
	return c.addObjectToIndex(hash, entryType, false)
}

func (c *CacheMan) addFetchedObjectToIndex(hash entities.Hash, entryType EntryType) (notifyRemote bool, err error) {
	return c.addObjectToIndex(hash, entryType, true)
}

func (c *CacheMan) addFetchedObjectToIndexWithSize(hash entities.Hash, entryType EntryType, sz int64) (notifyRemote bool, err error) {
	return c.addObjectToIndexWithSize(hash, entryType, true, sz)
}

// markObjectRemote marks an existing index entry as remote. If the entry is missing
// from the index (e.g. pushed early by dagsync before newObjectsWorker processed it),
// it falls back to inserting the entry directly via addObjectToIndex with Remote=true
// to guarantee immediate LRU tracking.
func (c *CacheMan) markObjectRemote(key entities.Hash, reqType string) error {
	if !c.getConfig().EnableIndex {
		return nil
	}

	err := c.index.markObjectRemote(key)
	if err == nil || !errors.Is(err, ErrMissingEntry) {
		return err
	}

	// Fallback: object was pushed before newObjectsWorker indexed it.
	// Index it directly with Remote=true to ensure immediate LRU tracking.
	entryType := ObjectTypeToEntryType(reqType)
	_, err = c.addObjectToIndex(key, entryType, true)
	return err
}

func (c *CacheMan) genTreeMeta(ctx context.Context, content []byte) (entities.TreeMeta, error) {
	entries, err := entities.DecodeDirPlain(content)
	if err != nil {
		return entities.TreeMeta{}, err
	}

	ids := make([]int, 0, len(entries))
	blobHashes := make([]entities.Hash, 0, len(entries))
	sizes := make([]int64, len(entries))

	for i, ent := range entries {
		if ent.Mode.IsFileOrSymlink() {
			if hdr, err := c.store.ObjectHeader(ctx, ent.Hash); err == nil {
				sizes[i] = hdr.Size
				continue
			}
			blobHashes = append(blobHashes, ent.Hash)
			ids = append(ids, i)
		}
	}
	if len(blobHashes) > 0 {
		abfsClient := c.getABFSClient()
		if abfsClient == nil || c.getConfig().LocalOnly {
			return entities.TreeMeta{}, fmt.Errorf("cannot fetch headers for %d missing blobs in local-only mode", len(blobHashes))
		}
		hdrs, err := abfsClient.Headers(ctx, blobHashes)
		if err != nil {
			return entities.TreeMeta{}, err
		}
		for i, hdr := range hdrs {
			if hdr.IsEmpty() {
				return entities.TreeMeta{}, fmt.Errorf("server does not know about %s", blobHashes[i])
			}
			sizes[ids[i]] = hdr.Size
		}
	}
	return entities.TreeMeta{Sizes: sizes}, nil
}
func (c *CacheMan) ensureMeta(ctx context.Context, hash entities.Hash) error {
	content, err := c.store.GetObject(ctx, hash)
	if err != nil {
		return err
	}

	meta, err := c.genTreeMeta(ctx, content)
	if err != nil {
		return err
	}

	return c.store.PutTree(ctx, hash, content, meta)
}

// resolveDeeptree returns the DeepTree hash for tree, compiling it via a remote
// fetch if it is not already mapped and present in the local CAS.
//
// Concurrent callers for the same tree are coalesced through a server-wide
// singleflight group. That is load-bearing: InitDeeptree is served off the
// connection read loop, so without it several in-flight requests for one tree
// would each perform the same (potentially minutes-long) fetch and compile.
//
// This is deliberately a CacheMan method rather than a Connection one. The work
// is server-wide and its result is handed to every coalesced caller, so it must
// not be scoped to whichever connection happened to arrive first.
func (c *CacheMan) resolveDeeptree(tree entities.Hash) (entities.Hash, error) {
	if c.maps == nil {
		return entities.Hash{}, errors.New("maps store not enabled")
	}

	reqDT := &objects.DeepTreeRequest{
		Version: objects.CurrentDeepTreeRequestVersion,
		Tree:    tree,
	}
	if err := reqDT.Encode(); err != nil {
		return entities.Hash{}, fmt.Errorf("encoding deeptree request: %w", err)
	}

	inHash := reqDT.Hash
	c.printer.Printf("InitDeeptree: treeHash=%s, inHash=%s\n", tree, inHash)

	v, err, shared := c.initDeeptreeGroup.Do(inHash.String(), func() (any, error) {
		return c.compileDeeptree(inHash, tree)
	})
	if shared && debug {
		c.printer.Printf("InitDeeptree: request for [%s] coalesced into an in-flight compile\n", tree)
	}
	if err != nil {
		return entities.Hash{}, err
	}
	return v.(entities.Hash), nil
}

// compileDeeptree looks up the DeepTree mapping for tree and, if it is absent
// or its object has been evicted from the local CAS, triggers the remote fetch
// that compiles it.
//
// Must only be called through c.initDeeptreeGroup.
func (c *CacheMan) compileDeeptree(inHash entities.Hash, tree entities.Hash) (entities.Hash, error) {
	// Scoped to the server, not to a caller: this result is shared with every
	// request coalesced into the same singleflight, so cancelation must not
	// follow any one client's connection.
	ctx := c.serverCtx

	hashes, err := c.maps.Get(inHash)
	c.printer.Printf("InitDeeptree: query returned err=%v, len(hashes)=%d\n", err, len(hashes))
	if err == nil && len(hashes) > 0 {
		// Gap 1 Fix: Verify physical file presence in CAS
		if hasObj, _ := c.store.HasObject(ctx, hashes[0]); hasObj {
			return hashes[0], nil
		}
	}

	c.printer.Printf("[%s] Deeptree mapping missing or expired in Cacheman. Triggering remote fetch & compilation...\n", tree)
	if _, _, err := c.fetchGenericObject(ctx, tree); err != nil {
		return entities.Hash{}, fmt.Errorf("resolving and compiling deeptree via remote fetch: %w", err)
	}

	// Query maps again to retrieve the generated deeptree hash.
	hashes, err = c.maps.Get(inHash)
	c.printer.Printf("InitDeeptree after fetch: query returned err=%v, len(hashes)=%d\n", err, len(hashes))
	if err != nil {
		return entities.Hash{}, fmt.Errorf("retrieving generated deeptree mapping after fetch: %w", err)
	}
	if len(hashes) == 0 {
		return entities.Hash{}, fmt.Errorf("no deeptree mapping generated for tree [%s] after fetch", tree)
	}
	return hashes[0], nil
}

func (c *CacheMan) fetchGenericObject(ctx context.Context, hash entities.Hash) (s string, sz int64, retErr error) {
	reader, err := c.getABFSClient().GetObject(ctx, hash)
	if err != nil {
		return "", 0, err
	}
	defer entities.CloseErrCheck(reader, &retErr)

	if bundled, ok := reader.(remote.BundledReadCloser); ok {
		// Process any side-car objects (e.g., trees and symlink targets from RBE)
		// and eagerly populate the local store to avoid extra round-trips.
		var indexEntries []*IndexKeyEntry
		var indexMu sync.Mutex
		enableIndex := c.getConfig().EnableIndex

		eg, egCtx := errgroup.WithContext(ctx)
		eg.SetLimit(runtime.NumCPU())
		for _, obj := range bundled.Blobs() {
			eg.Go(func() error {
				if err := c.store.WriteBlob(egCtx, obj.Hash, bytes.NewReader(obj.Data)); err == nil {
					if enableIndex {
						diskBytesSz := bytesUsed(int64(len(obj.Data)), c.cacheBlockSize)
						ke, err := c.makeFetchedIndexEntryWithSize(obj.Hash, EntryTypeBlob, diskBytesSz)
						if err != nil {
							return err
						}
						indexMu.Lock()
						indexEntries = append(indexEntries, ke)
						indexMu.Unlock()
					}
				}
				return nil
			})
		}
		for _, obj := range bundled.Objects() {
			eg.Go(func() error {
				objType, _, err := entities.DecodeObject(obj.Data)
				if err == nil && entities.ObjectType(objType) == gitobjects.ObjectTypeDeepTree {
					if err := c.store.PutObject(egCtx, obj.Hash, obj.Data); err == nil {
						if enableIndex {
							diskBytesSz := bytesUsed(int64(len(obj.Data)), c.cacheBlockSize)
							ke, err := c.makeFetchedIndexEntryWithSize(obj.Hash, EntryTypeObject, diskBytesSz)
							if err != nil {
								return err
							}
							indexMu.Lock()
							indexEntries = append(indexEntries, ke)
							indexMu.Unlock()
						}
					}
					return nil
				}

				// If it is not a DeepTree, it is a standard Tree.
				meta, err := c.genTreeMeta(egCtx, obj.Data)
				if err != nil {
					return err
				}
				if err := c.store.PutTree(egCtx, obj.Hash, obj.Data, meta); err == nil {
					if enableIndex {
						rawMetaSz := int64(8 * len(meta.Sizes))
						diskBytesSz := bytesUsed(int64(len(obj.Data)), c.cacheBlockSize) + bytesUsed(rawMetaSz, c.cacheBlockSize)
						ke, err := c.makeFetchedIndexEntryWithSize(obj.Hash, EntryTypeTree, diskBytesSz)
						if err != nil {
							return err
						}
						indexMu.Lock()
						indexEntries = append(indexEntries, ke)
						indexMu.Unlock()
					}
				}
				return nil
			})
		}
		for _, m := range bundled.MapResults() {
			eg.Go(func() error {
				return c.maps.Put(m.From, m.To)
			})
		}
		if err := eg.Wait(); err != nil {
			return "", 0, err
		}

		if err := c.addFetchedObjectsToIndex(indexEntries); err != nil {
			return "", 0, err
		}
	}

	t, n, err := objects.ReadHeader(reader)
	if err != nil {
		return "", 0, err
	}

	if entities.ObjectType(t) == entities.ObjectTypeBlob {
		if err := c.store.WriteBlob(ctx, hash, reader); err != nil {
			return t, 0, err
		}
		return t, bytesUsed(n, c.cacheBlockSize), nil
	}

	content, err := io.ReadAll(objects.PrependHeaderReader(reader, t, n))
	if err != nil {
		return t, 0, err
	}

	if entities.ObjectType(t) == gitobjects.ObjectTypeDir {
		meta, err := c.genTreeMeta(ctx, content)
		if err != nil {
			return t, 0, err
		}
		if err := c.store.PutTree(ctx, hash, content, meta); err != nil {
			return t, 0, err
		}
		rawMetaSz := int64(8 * len(meta.Sizes))
		treeSz := bytesUsed(int64(len(content)), c.cacheBlockSize) + bytesUsed(rawMetaSz, c.cacheBlockSize)
		return t, treeSz, nil
	}

	if err := c.store.PutObject(ctx, hash, content); err != nil {
		return t, 0, err
	}
	return t, bytesUsed(int64(len(content)), c.cacheBlockSize), nil
}

func (c *CacheMan) fetchMaps(ctx context.Context) {
	defer c.logPanic()

	for !c.isStopped(ctx) {
		req, ok := c.fetchMapsReqs.Pop()
		if !ok || c.isStopped(ctx) {
			break
		}
		c.fetchMapsStat.Output.Add(1)
		func() {
			var err error
			defer func() {
				if err != nil {
					c.fetchMapsStat.Errors.Add(1)
				}
				req.Callback(err)
			}()

			remotes, err := c.getABFSClient().MapResults(ctx, req.Hash)
			if err != nil {
				return
			}
			locals, err := c.maps.Get(req.Hash)
			if err != nil {
				return
			}
			localSet := make(map[entities.Hash]struct{}, len(locals))
			for _, h := range locals {
				localSet[h] = struct{}{}
			}
			for _, h := range remotes {
				if _, ok := localSet[h]; !ok {
					if err := c.maps.Put(req.Hash, h); err != nil {
						c.printer.Printf("failed to put map for %v: %v\n", req.Hash.String(), err)
					}
				}
			}
		}()
	}
}

type scratchCandidate struct {
	ino   uint64
	polls int
}

func (c *CacheMan) scratchReap(ctx context.Context) {
	defer c.logPanic()

	cfg := c.getConfig()
	enabled := cfg != nil && cfg.CacheDir != ""
	if !enabled {
		return
	}
	candidates := make(map[string]scratchCandidate)
	var lastCacheDir string

	timer := time.NewTimer(scratchReapPeriod)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closeChan:
			return
		case <-timer.C:
			cacheDir := c.getConfig().CacheDir
			if cacheDir != lastCacheDir {
				clear(candidates)
				lastCacheDir = cacheDir
			}
			if n, err := tombstoneAbandonedScratch(cacheDir, candidates, casmount.ActiveScratches); err != nil {
				c.printer.Printf("failed to check abandoned scratch in %s: %v\n", cacheDir, err)
			} else if n > 0 {
				c.printer.Printf("tombstoned %d abandoned scratch instance(s) in %s\n", n, cacheDir)
			}
			if n, err := cachelayout.Sweep(cacheDir); err != nil {
				c.printer.Printf("failed to sweep cache dir %s: %v\n", cacheDir, err)
			} else if n > 0 {
				c.printer.Printf("reclaimed %d tombstoned scratch instance(s) from %s\n", n, cacheDir)
			}
			timer.Reset(scratchReapPeriod)
		}
	}
}

// tombstoneAbandonedScratch tracks unmounted abfs_mnt_* scratch directories
// under cacheDir across reap ticks (keyed by directory inode so a slot that is
// tombstoned and re-allocated is not mistaken for the previous directory). Once
// an instance has been observed unmounted for scratchAbandonPolls consecutive
// ticks, it is renamed to a tombstone so cachelayout.Sweep can reap it.
func tombstoneAbandonedScratch(
	cacheDir string,
	candidates map[string]scratchCandidate,
	lookupActive func(string) (map[string]bool, error),
) (int, error) {
	scratchBase := filepath.Join(cacheDir, cachelayout.ScratchDir)
	entries, err := os.ReadDir(scratchBase)
	if os.IsNotExist(err) {
		clear(candidates)
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	var abfsDirs []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), abfsScratchPrefix) {
			abfsDirs = append(abfsDirs, e.Name())
		}
	}
	if len(abfsDirs) == 0 {
		clear(candidates)
		return 0, nil
	}

	active, err := lookupActive(cacheDir)
	if err != nil {
		return 0, err
	}

	seen := make(map[string]bool, len(abfsDirs))
	for _, name := range abfsDirs {
		seen[name] = true
		if active[name] {
			delete(candidates, name)
			continue
		}
		ino, ok := scratchDirInode(filepath.Join(scratchBase, name))
		if !ok {
			delete(candidates, name)
			continue
		}
		if prev, exists := candidates[name]; exists && prev.ino == ino {
			prev.polls++
			candidates[name] = prev
		} else {
			candidates[name] = scratchCandidate{ino: ino, polls: 1}
		}
	}
	for name := range candidates {
		if !seen[name] {
			delete(candidates, name)
		}
	}

	var tombstoned int
	var errs error
	for name, cand := range candidates {
		if cand.polls < scratchAbandonPolls {
			continue
		}
		tomb, err := cachelayout.TombstoneScratchInstance(cacheDir, name)
		if err != nil {
			errs = multierr.Append(errs, err)
			continue
		}
		delete(candidates, name)
		if tomb != "" {
			tombstoned++
		}
	}
	return tombstoned, errs
}

func scratchDirInode(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Ino, true
}

func (c *CacheMan) periodicPushMetrics(ctx context.Context) {
	defer c.logPanic()

	cfg := c.getConfig()
	enabled := cfg != nil && cfg.RecordClientMetrics
	if !enabled {
		return
	}

	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closeChan:
			return
		case <-ticker.C:
			var rssBytes uint64
			if p, err := procfs.Self(); err == nil {
				if stat, err := p.Stat(); err == nil {
					rssBytes = uint64(stat.ResidentMemory())
				}
			}

			c.memGauge.Set(float64(rssBytes))
			c.cacheSizeGauge.Set(float64(c.index.TotalSize()))
			c.evictionGauge.Set(float64(c.index.EvictCount()))

			pushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := c.provider.Push(pushCtx); err != nil {
				c.printer.Printf("Failed to push cacheman metrics: %v\n", err)
			}
			cancel()
		}
	}
}

func (c *CacheMan) remoteHealthWorker(ctx context.Context) {
	defer c.logPanic()

	timer := time.NewTimer(remoteHealthCheckPeriod)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closeChan:
			return
		case <-c.healthCheckTrigger:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if c.isStopped(ctx) {
				return
			}
			_ = c.checkRemoteHealth(context.Background())
			timer.Reset(remoteHealthCheckPeriod)
		case <-timer.C:
			if c.isStopped(ctx) {
				return
			}
			_ = c.checkRemoteHealth(context.Background())
			timer.Reset(remoteHealthCheckPeriod)
		}
	}
}

func (c *CacheMan) triggerHealthCheck() {
	if c.healthCheckTrigger == nil {
		return
	}
	select {
	case c.healthCheckTrigger <- struct{}{}:
	default:
	}
}

func (c *CacheMan) checkRemoteHealth(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	ch := c.healthCheckGroup.DoChan("checkRemoteHealth", func() (any, error) {
		return nil, c.doCheckRemoteHealth()
	})

	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-ch:
		return res.Err
	}
}

// doCheckRemoteHealth probes remote connectivity and updates daemon healthStatusCode
// and status error files. LocalOnly mode (and health_bypass) is treated as healthy
// (nil error, status 0) so local operations do not fail with ENOTCONN.
func (c *CacheMan) doCheckRemoteHealth() error {
	const emptyRBEDigestARI = "rbe:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855:0"

	if c.isStopped(context.Background()) {
		return context.Canceled
	}

	config := c.getConfig()

	// Sample these each time because the config can change dynamically.
	statusDir := filepath.Join(config.CacheDir, StatusDirName)
	errFile := filepath.Join(statusDir, RemoteErrFileName)
	errTmpFile := filepath.Join(statusDir, RemoteErrFileName+".tmp")
	credsErrFile := filepath.Join(statusDir, CredsErrFileName)
	credsErrTmpFile := filepath.Join(statusDir, CredsErrFileName+".tmp")
	bypassFile := filepath.Join(statusDir, HealthBypassFileName)

	removeErrFiles := func() {
		_ = os.Remove(errFile)
		_ = os.Remove(errTmpFile)
		_ = os.Remove(credsErrFile)
		_ = os.Remove(credsErrTmpFile)
	}

	if _, err := os.Stat(bypassFile); err == nil || config.LocalOnly {
		c.setHealthStatusCode(0, "")
		removeErrFiles()
		return nil
	}

	switch c.getRemoteState() {
	case remoteSetupNotStarted, remoteSetupInProgress:
		return errors.New("remote client initializing")
	}

	checkCtx, cancel := context.WithTimeout(context.Background(), remoteHealthCheckPeriod)
	defer cancel()

	if c.closeChan != nil {
		stopChan := c.closeChan
		go func() {
			select {
			case <-stopChan:
				cancel()
			case <-checkCtx.Done():
			}
		}()
	}

	// Memoize checkCreds so the credentials checker runs at most once per health-check tick.
	var credsChecked bool
	var credsErr error
	checkCredsOnce := func() error {
		if !credsChecked {
			credsChecked = true
			credsErr = c.checkCreds(checkCtx)
		}
		return credsErr
	}

	// If client init failed previously, retry once credentials pass checkCreds.
	if c.getRemoteState() == remoteSetupFailed && checkCtx.Err() == nil && checkCredsOnce() == nil {
		c.retryRemoteClientInit(c.serverCtx)
	}

	if c.isStopped(context.Background()) {
		return context.Canceled
	}
	config = c.getConfig()
	switch c.getRemoteState() {
	case remoteSetupNotStarted, remoteSetupInProgress:
		return errors.New("remote client initializing")
	}

	abfsClient := c.getABFSClient()
	ariClient := c.getARIClient()

	var errs error
	if abfsClient == nil {
		errs = multierr.Append(errs, errors.New("remote client not initialized"))
	} else {
		if _, err := abfsClient.Version(checkCtx); err != nil {
			errs = multierr.Append(errs, err)
		}
	}

	if config.RBEInstance != "" && config.RBERemote != "" && !config.RBEAsCAS {
		if ariClient == nil {
			errs = multierr.Append(errs, errors.New("rbe: client not initialized"))
		} else {
			rc, err := ariClient.FetchBlob(checkCtx, emptyRBEDigestARI)
			if err != nil {
				errs = multierr.Append(errs, fmt.Errorf("rbe: %w", err))
			} else {
				_ = rc.Close()
			}
		}
	}

	if c.isStopped(context.Background()) {
		return context.Canceled
	}

	if errs == nil {
		c.setHealthStatusCode(0, "")
		removeErrFiles()
		return nil
	}

	// If a live reconfig interrupted the probe by swapping/closing clients,
	// bail without writing stale remote.err/creds.err.
	switch c.getRemoteState() {
	case remoteSetupNotStarted, remoteSetupInProgress:
		return errors.New("remote client initializing")
	}

	// Only check credentials if checkCtx has not timed out.
	// A timeout or cancellation must not be reported as a credential failure (ENOKEY).
	if checkCtx.Err() == nil {
		credsErr = checkCredsOnce()
	}
	if c.isStopped(context.Background()) {
		return context.Canceled
	}

	if err := os.MkdirAll(statusDir, 0755); err != nil {
		c.printer.Printf("failed to create status dir %s: %v\n", statusDir, err)
	}

	// Write remote disconnected error
	content := fmt.Sprintf("timestamp: %s\nerror: %v\n", time.Now().Format(time.RFC3339), errs)
	if writeErr := os.WriteFile(errTmpFile, []byte(content), 0644); writeErr == nil {
		_ = os.Rename(errTmpFile, errFile)
	}

	if credsErr != nil && !errors.Is(credsErr, context.DeadlineExceeded) && !errors.Is(credsErr, context.Canceled) {
		c.setHealthStatusCode(int32(syscall.ENOKEY), credsErr.Error())
		credsMsg := fmt.Sprintf("timestamp: %s\nerror: %v\n", time.Now().Format(time.RFC3339), credsErr)
		if writeErr := os.WriteFile(credsErrTmpFile, []byte(credsMsg), 0644); writeErr == nil {
			_ = os.Rename(credsErrTmpFile, credsErrFile)
		}
		return multierr.Append(errs, credsErr)
	} else {
		c.setHealthStatusCode(int32(syscall.ENOTCONN), errs.Error())
		_ = os.Remove(credsErrFile)
		_ = os.Remove(credsErrTmpFile)
		return errs
	}
}

func (c *CacheMan) HealthStatus() int32 {
	return c.healthStatusCode.Load()
}

func (c *CacheMan) setHealthStatusCode(code int32, msg string) {
	if old := c.healthStatusCode.Swap(code); old != code {
		if code != 0 && msg != "" {
			c.printer.Printf("health status changed from %d to %d: %s\n", old, code, msg)
		} else {
			c.printer.Printf("health status changed from %d to %d\n", old, code)
		}
	}
}

func (c *CacheMan) setCheckCreds(f CheckCredsFunc) {
	c.checkCredsFn = f
}

// checkCreds checks the validity of user credentials using the configured checker.
func (c *CacheMan) checkCreds(ctx context.Context) error {
	if c.checkCredsFn == nil {
		return nil
	}
	return c.checkCredsFn(ctx)
}

func (c *CacheMan) Serve(ctx context.Context) error {
	c.stopMu.Lock()
	if c.stopped {
		c.stopMu.Unlock()
		return nil
	}
	c.printer.Printf("Listening on %s...\n", c.socket.Addr())

	initialConfig := c.getConfig()

	c.activeWorkers.Go(func() {
		if err := c.maintenance(ctx); err != nil && !c.isStopped(ctx) {
			c.printer.Printf("Error while running maintenance: %v\n", err)
		}
	})

	workers := runtime.NumCPU()
	for range workers {
		c.activeWorkers.Go(func() { c.newObjectsWorker(ctx) })
	}
	c.activeWorkers.Go(func() { c.notifyUseWorker(ctx) })

	if !initialConfig.LocalOnly {
		for range workers {
			c.activeWorkers.Go(func() { c.fetchObjectsWorker(ctx) })
			c.activeWorkers.Go(func() { c.indexObjectsWorker(ctx) })
			c.activeWorkers.Go(func() { c.fetchMaps(ctx) })
			c.activeWorkers.Go(func() { c.prefetchGitObject(ctx) })
		}
		c.activeWorkers.Go(c.periodicLogStats)
	} else {
		c.printer.Println("Cacheman is running in localOnly mode...")
	}
	c.activeWorkers.Go(func() { c.scratchReap(ctx) })
	c.activeWorkers.Go(func() { c.periodicPushMetrics(ctx) })
	c.activeWorkers.Go(func() { c.remoteHealthWorker(ctx) })
	c.activeWorkers.Go(func() { c.handleNewConfig(ctx) })
	c.stopMu.Unlock()

	go func() {
		err := c.httpServer.Serve(c.httpSocket)
		if err != nil && err != http.ErrServerClosed && !c.isStopped(ctx) {
			c.printer.Printf("Error while listening on %s: %v\n", c.httpSocket.Addr(), err)
		}
	}()

	// setupRemote in the background to allow Serve()ing in the event of unhealthy connection.
	go func() {
		if err := c.setupRemote(ctx, false); err != nil && !c.isStopped(ctx) {
			c.printer.Printf("Error during remote setup: %v\n", err)
		}
		if !c.isStopped(ctx) {
			c.triggerHealthCheck()
		}
	}()

	//FIXME: Fix the context use and exit process from cacheman (b/299644385)
	for {
		conn, err := c.socket.Accept()
		if err != nil {
			return err
		}
		connection := newConnection(c, conn)

		go func() {
			if debug {
				defer c.printer.Printf("Connection Closed %s\n", conn.RemoteAddr())
			}
			defer func() {
				if err := connection.Close(); err != nil {
					c.printer.Printf("error closing connection %s: %v\n", conn.RemoteAddr(), err)
				}
			}()

			if debug {
				c.printer.Printf("New connection created %s\n", conn.RemoteAddr())
			}
			if err := connection.Serve(); err != nil {
				c.printer.Printf("error handling connection %s: %v\n", conn.RemoteAddr(), err)
			}
		}()
	}
}

func (c *CacheMan) handleNewConfig(ctx context.Context) {
	defer c.logPanic()

	for {
		select {
		case <-c.newConfigC:
		case <-c.closeChan:
			return
		case <-ctx.Done():
			return
		}
		if c.isStopped(ctx) {
			return
		}

		config := c.incomingConfig.Load()
		c.printer.Printf("Applying new config...\n")
		// Publish live-reloadable config immediately; startup-only local resources
		// (sockets/stores/printer) are never reopened here, so this cannot fail.
		c.applyRuntimeConfig(config)
		go func() {
			if err := c.setupRemote(ctx, false); err != nil && !c.isStopped(ctx) {
				c.printer.Printf("Error while applying new remote config: %v\n", err)
			}
			if !c.isStopped(ctx) {
				c.triggerHealthCheck()
			}
		}()
		c.printer.Printf("Successfully applied new config.\n")
	}
}

func (c *CacheMan) periodicLogStats() {
	defer c.logPanic()

	if !c.periodicLogging {
		c.printer.Printf("Periodic logging is disabled. You can enable it by running `curl --unix-socket %s -X PUT http://localhost/log -d true`\n", c.httpSocket.Addr())
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.closeChan:
			return
		case <-ticker.C:
		}
		if c.periodicLogging {
			sb := new(strings.Builder)
			sb.WriteString("\n")
			// read retries aren't implemented, but we print 0 for consistent formatting
			fmt.Fprintf(sb, "Fetch Blob:\t Input=%-15d Output=%-15d Errors=%-15d Retries=%-15d Length=%-15d\n",
				c.fetchBlobsStat.Input.Load(), c.fetchBlobsStat.Output.Load(), c.fetchBlobsStat.Errors.Load(), 0, c.fetchBlobsStat.Input.Load()-c.fetchBlobsStat.Output.Load())
			fmt.Fprintf(sb, "Fetch Tree:\t Input=%-15d Output=%-15d Errors=%-15d Retries=%-15d Length=%-15d\n",
				c.fetchTreesStat.Input.Load(), c.fetchTreesStat.Output.Load(), c.fetchTreesStat.Errors.Load(), 0, c.fetchTreesStat.Input.Load()-c.fetchTreesStat.Output.Load())
			fmt.Fprintf(sb, "Fetch Object:\t Input=%-15d Output=%-15d Errors=%-15d Retries=%-15d Length=%-15d\n",
				c.fetchObjectsStat.Input.Load(), c.fetchObjectsStat.Output.Load(), c.fetchObjectsStat.Errors.Load(), 0, c.fetchObjectsStat.Input.Load()-c.fetchObjectsStat.Output.Load())
			fmt.Fprintf(sb, "Fetch ARI:\t Input=%-15d Output=%-15d Errors=%-15d Retries=%-15d Length=%-15d\n",
				c.fetchARIsStat.Input.Load(), c.fetchARIsStat.Output.Load(), c.fetchARIsStat.Errors.Load(), 0, c.fetchARIsStat.Input.Load()-c.fetchARIsStat.Output.Load())
			fmt.Fprintf(sb, "Fetch Map:\t Input=%-15d Output=%-15d Errors=%-15d Retries=%-15d Length=%-15d\n",
				c.fetchMapsStat.Input.Load(), c.fetchMapsStat.Output.Load(), c.fetchMapsStat.Errors.Load(), 0, c.fetchMapsStat.Input.Load()-c.fetchMapsStat.Output.Load())
			fmt.Fprintf(sb, "Git Fetch:\t Input=%-15d Output=%-15d Errors=%-15d Retries=%-15d Length=%-15d\n",
				c.relFetchObjectStat.Input.Load(), c.relFetchObjectStat.Output.Load(), c.relFetchObjectStat.Errors.Load(), 0, c.relFetchObjectStat.Input.Load()-c.relFetchObjectStat.Output.Load())
			if sync := c.getSync(); sync != nil {
				stats := sync.Stats()
				fmt.Fprintf(sb, "Push stats\t Broken:%-14d Missing:%-15d\n", stats.BrokenLinks, stats.MissingObjects)

				printPush := func(req string, pushStat *protocol.PushStat) {
					fmt.Fprintf(sb, "Requests=%-12s ", pushStat.Diff())
					fmt.Fprintf(sb, "Queued=%-15d ", stats.States["queued"][req])
					fmt.Fprintf(sb, "Blocked=%-14d ", stats.States["blocked"][req])
					fmt.Fprintf(sb, "Pushing=%-15d ", stats.States["running"][req])
					fmt.Fprintf(sb, "Failed=%-15d\n", stats.States["failed"][req])
				}
				fmt.Fprintf(sb, "Push Blob:\t ")
				printPush("blob", c.pushBlobsStat)
				fmt.Fprintf(sb, "Push Object:\t ")
				printPush("object", c.pushObjectsStat)
				fmt.Fprintf(sb, "Push Tree:\t ")
				printPush("tree", c.pushTreesStat)
				fmt.Fprintf(sb, "Push Map:\t ")
				printPush("map", c.pushMapsStat)
				fmt.Fprintf(sb, "Push Ref:\t ")
				printPush("ref", c.pushRefsStat)
				fmt.Fprintf(sb, "Phony:\t ")
				printPush("phony", c.phonyStat)
			}
			fmt.Fprintf(sb, "Execute:\t ")
			fmt.Fprintf(sb, "Requests=%-12d \n", c.executeStat.Request.Load())
			fmt.Fprintf(sb, "Success=%-14d \n", c.executeStat.Success.Load())
			fmt.Fprintf(sb, "Failed=%-15d \n", c.executeStat.Failed.Load())

			c.printer.Println(sb.String())
		}
	}
}

func (c *CacheMan) Stats() protocol.CacheManStats {
	abfsClient := c.getABFSClient()
	_, err := abfsClient.Version(context.Background())
	connected := err == nil
	var stats dagsync.Stats
	if sync := c.getSync(); sync != nil {
		stats = sync.Stats()
	}

	stat := protocol.CacheManStats{
		Connected:     connected,
		TotalSize:     int64(c.index.TotalSize()),
		LRUSize:       c.index.LRUSize(),
		LocalCount:    c.index.LocalCount(),
		IndexCount:    c.index.IndexCount(),
		GCStart:       c.index.GCStart(),
		GCEnd:         c.index.GCEnd(),
		SweepStart:    c.index.SweepStart(),
		SweepEnd:      c.index.SweepEnd(),
		SweepDisabled: c.isLocalGCSweepDisabled(),
		EvictStart:    c.index.EvictStart(),
		EvictEnd:      c.index.EvictEnd(),
		EvictCount:    c.index.EvictCount(),
		OldestObject:  c.index.OldestUsed(),
		FetchBlobs:    c.fetchBlobsStat,
		FetchTrees:    c.fetchTreesStat,
		FetchObjects:  c.fetchObjectsStat,
		FetchARIs:     c.fetchARIsStat,
		FetchCASBlobs: c.fetchCASBlobsStat,
		FetchMaps:     c.fetchMapsStat,
		OverallPushStat: protocol.OverallPushStat{
			BrokenLinks:    stats.BrokenLinks,
			MissingObjects: stats.MissingObjects,
		},
		PushBlobs:   pushGroup("blob", c.pushBlobsStat, stats),
		PushObjects: pushGroup("object", c.pushObjectsStat, stats),
		PushTrees:   pushGroup("tree", c.pushTreesStat, stats),
		PushMaps:    pushGroup("map", c.pushMapsStat, stats),
		PushRefs:    pushGroup("ref", c.pushRefsStat, stats),
		Phony:       pushGroup("phony", c.phonyStat, stats),
		Execute: protocol.ExecStat{
			Request: c.executeStat.Request.Load(),
			Success: c.executeStat.Success.Load(),
			Failed:  c.executeStat.Failed.Load(),
		},
	}

	if cli, ok := abfsClient.(*client.ABFSClient); ok {
		stat.ClientStat = cli.Stat()
	}
	if c.localGC != nil {
		stat.MountScans, stat.MountScanIssues, stat.SweepQueued = c.localGC.MountScanStats()
	}

	return stat
}

func pushGroup(req string, ps *protocol.PushStat, ds dagsync.Stats) protocol.PushGroupStat {
	var queued, blocked, pushing, failed, failedLinkBuild int64
	if ds.States != nil {
		queued = ds.States["queued"][req]
		blocked = ds.States["blocked"][req]
		pushing = ds.States["running"][req]
		failed = ds.States["failed"][req]
		failedLinkBuild = ds.States["failed-link-building"][req]
	}
	return protocol.PushGroupStat{
		Requests:        ps.Request.Load(),
		Queued:          queued,
		Blocked:         blocked,
		Pushing:         pushing,
		Failed:          failed,
		FailedLinkBuild: failedLinkBuild,
	}
}

func (c *CacheMan) RunLocalGC() error {
	if !c.getConfig().EnableIndex {
		return nil
	}
	return c.localGC.TriggerSweep()
}

func (c *CacheMan) maybeRunLocalGC() error {
	if !c.getConfig().EnableIndex {
		return nil
	}
	return c.localGC.TriggerSweepIfDue()
}

func (c *CacheMan) keepAliveCooldown() time.Duration {
	if bi, ok := c.index.(*badgerIndex); ok {
		if bis, ok := bi.indexStore.(*BadgerIndexStore); ok {
			return bis.KeepAliveCooldown()
		}
	}
	return keepAliveCooldown
}

func (c *CacheMan) localGCThreshold() time.Duration {
	if d := time.Duration(c.localGCThresholdNs.Load()); d != 0 {
		return d
	}
	return localGCThreshold
}

func (c *CacheMan) isLocalGCSweepDisabled() bool {
	if cfg := c.getConfig(); cfg != nil && cfg.DisableLocalGCSweep {
		return true
	}
	return c.localGCSweepDisabled.Load()
}

func (c *CacheMan) runLocalGCSweep(cycleStart time.Time) error {
	if !c.getConfig().EnableIndex {
		return nil
	}
	if c.isLocalGCSweepDisabled() {
		c.printer.Println("Skipping local object garbage collection sweep (disabled).")
		return nil
	}
	c.printer.Println("Starting local object garbage collection.")
	threshold := c.localGCThreshold()
	// Evict objects not touched within localGCThreshold, capped at
	// (cycleStart - keepAliveCooldown) so neither a slow scan queue (>1h) nor
	// an active mount whose entries were within keepAliveCooldown at scan start
	// can ever have live objects swept before its next scan completes.
	cutoff := time.Now().Add(threshold)
	if !cycleStart.IsZero() {
		safeCutoff := cycleStart.Add(-c.keepAliveCooldown())
		if safeCutoff.Before(cutoff) {
			cutoff = safeCutoff
		}
	}
	evicted, err := c.index.Sweep(cutoff.UnixNano(), c.collectSweepProtectedHashes)
	if err != nil {
		c.printer.Printf("Local object GC sweep failed : %v\n", err)
	} else {
		c.printer.Printf("Local object GC sweep complete. Evicted %d objects.\n", evicted)
	}
	return err
}

func (c *CacheMan) collectSweepProtectedHashes() (map[entities.Hash]struct{}, error) {
	var roots []entities.Hash
	if sync := c.getSync(); sync != nil {
		roots = append(roots, sync.PendingHashes()...)
	}
	if c.refs != nil {
		pending, err := c.refs.AllPending()
		if err != nil {
			return nil, fmt.Errorf("failed to list pending refs: %w", err)
		}
		for _, p := range pending {
			if !p.Desired.IsZero() {
				roots = append(roots, p.Desired)
			}
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	return c.expandProtectedLocalDAG(roots)
}

// expandProtectedLocalDAG walks the transitive closure of local-only (non-remote)
// objects reachable from roots so Sweep never deletes dependencies of objects or
// refs pending upload in dagsync or c.refs.
func (c *CacheMan) expandProtectedLocalDAG(roots []entities.Hash) (map[entities.Hash]struct{}, error) {
	protected := make(map[entities.Hash]struct{}, len(roots))
	queue := make([]entities.Hash, 0, len(roots))
	enqueue := func(h entities.Hash) {
		if h.IsZero() || h == entities.EmptyFileHash || h == entities.EmptyDirHash {
			return
		}
		if _, seen := protected[h]; seen {
			return
		}
		protected[h] = struct{}{}
		queue = append(queue, h)
	}
	for _, h := range roots {
		enqueue(h)
	}

	ctx := context.Background()
	for head := 0; head < len(queue); head++ {
		h := queue[head]

		if entry := c.index.Get(h); entry != nil {
			if entry.Remote || entry.EntryType == EntryTypeBlob || entry.EntryType == EntryTypeARI {
				continue
			}
		}
		if c.store == nil {
			continue
		}

		content, err := c.store.GetObject(ctx, h)
		if err != nil {
			if entities.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("failed to read pending object %s during sweep: %w", h, err)
		}

		objType, _, err := entities.DecodeObject(content)
		if err != nil {
			continue
		}

		switch entities.ObjectType(objType) {
		case gitobjects.ObjectTypeDir:
			entries, err := entities.DecodeDirPlain(content)
			if err != nil {
				c.printer.Printf("Sweep protection: failed to decode tree %s: %v\n", h, err)
				continue
			}
			for _, ent := range entries {
				if ent.Mode == entities.FileModeSubmodule || ent.Hash.IsZero() || ent.Hash == entities.EmptyFileHash || ent.Hash == entities.EmptyDirHash {
					continue
				}
				if ent.Mode.IsDir() {
					enqueue(ent.Hash)
				} else if ent.Mode.IsFileOrSymlink() {
					protected[ent.Hash] = struct{}{}
				}
			}
		default:
			links, err := objects.Factory.Links(h, content)
			if err != nil {
				c.printer.Printf("Sweep protection: failed to decode links for %s (%s): %v\n", h, objType, err)
				continue
			}
			for _, link := range links {
				enqueue(link)
			}
		}
	}

	return protected, nil
}

func (c *CacheMan) Stop() error {
	c.stopMu.Lock()
	if c.stopped {
		c.stopMu.Unlock()
		return nil
	}
	c.stopped = true
	close(c.closeChan)
	c.stopMu.Unlock()

	if c.localGC != nil {
		c.localGC.Stop()
	}
	if c.cancelServerCtx != nil {
		c.cancelServerCtx()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	err := c.httpServer.Shutdown(shutdownCtx)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	c.fetchObjReqs.Close()
	c.fetchMapsReqs.Close()
	c.indexObjReqs.Close()
	c.newObjReqs.Close()
	close(c.relFetchObjectReqs)
	c.activeWorkers.Wait()

	// Wait for any in-flight maintenance run or remote setup to finish before closing clients/index/store.
	// Cancel watchers and close tunnels under remoteSetupLock (after closeChan is closed) so an in-flight setupRemote cannot race or leak.
	c.maintenanceLock.Lock()
	defer c.maintenanceLock.Unlock()
	c.remoteSetupLock.Lock()
	if c.cancelOverridesWatch != nil {
		c.cancelOverridesWatch()
		c.cancelOverridesWatch = nil
	}
	if c.cancelSync != nil {
		c.cancelSync()
		c.cancelSync = nil
	}
	c.sync.Store(nil)
	c.closeTunnels()

	multierr.AppendInto(&err, closeIfExist(c.socket))
	if closeErr := closeIfExist(c.httpSocket); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		multierr.AppendInto(&err, closeErr)
	}
	multierr.AppendInto(&err, closeIfExist(c.socketLock))
	c.setRemoteState(remoteSetupNotStarted)
	multierr.AppendInto(&err, closeIfExist(c.swapABFSClient(&localOnlyClient{})))
	multierr.AppendInto(&err, closeIfExist(c.swapARIClient(nil)))
	multierr.AppendInto(&err, closeIfExist(c.swapARESClient(&emptyARES{})))
	multierr.AppendInto(&err, closeIfExist(c.swapIdentityStore(nil)))
	c.remoteSetupLock.Unlock()

	// Close index first (which waits for any active eviction to finish)
	// before closing the underlying localcache store and printer.
	multierr.AppendInto(&err, closeIfExist(c.index))
	multierr.AppendInto(&err, closeIfExist(c.maps))
	multierr.AppendInto(&err, closeIfExist(c.refs))
	multierr.AppendInto(&err, closeIfExist(c.store))

	return entities.FirstError(err, closeIfExist(c.printer))
}

func (c *CacheMan) FetchObject(hash entities.Hash, objType protocol.RequestObjectType, priority float64, callback func(error)) {
	c.queueFetchReq(FetchReq{Hash: hash, Priority: priority, ObjType: objType, callback: callback})
}

func (c *CacheMan) FetchARI(ari string, priority float64, callback func(error)) {
	hash := entities.Hash(sha1.Sum([]byte(ari)))
	c.queueFetchReq(FetchReq{Hash: hash, ARI: ari, Priority: priority, ObjType: protocol.TypeARI, callback: callback})
}

func (c *CacheMan) FetchCASBlob(sha256Hex string, size int64, priority float64, callback func(error)) {
	key := fmt.Sprintf("cas:%s:%d", sha256Hex, size)
	hash := entities.Hash(sha1.Sum([]byte(key)))
	c.queueFetchReq(FetchReq{
		Hash:      hash,
		SHA256Hex: sha256Hex,
		Size:      size,
		Priority:  priority,
		ObjType:   protocol.TypeCASBlob,
		callback:  callback,
	})
}

func (c *CacheMan) queueFetchReq(req FetchReq) {
	switch req.ObjType {
	case protocol.TypeBlob, protocol.TypeTree, protocol.TypeObject, protocol.TypeARI, protocol.TypeCASBlob:
	default:
		req.Callback(fmt.Errorf("unknown object type %02x", byte(req.ObjType)))
		return
	}

	if req.Hash == entities.EmptyFileHash || req.Hash == entities.EmptyDirHash {
		req.Callback(nil)
		return
	}

	// Ingress deduplication: hold requestCallbacksLock across registration and Push so
	// concurrent callers cannot call UpdatePriority before req is in fetchObjReqs.
	c.requestCallbacksLock.Lock()
	defer c.requestCallbacksLock.Unlock()
	if isFirst := c.registerCallbackLocked(req); !isFirst {
		return
	}

	c.fetchQueueStat(req.ObjType).Input.Add(1)
	c.fetchObjReqs.Push(req)
}

func (c *CacheMan) pushObjectToSync(hash entities.Hash, objType protocol.RequestObjectType) {
	sync := c.getSync()
	cfg := c.getConfig()
	if sync == nil || !cfg.EagerPush || cfg.LocalOnly || cfg.RemoteReadOnly {
		return
	}
	switch objType {
	case protocol.TypeBlob:
		c.pushBlobsStat.Request.Add(1)
		go sync.PutBlob(hash)
	case protocol.TypeTree:
		c.pushTreesStat.Request.Add(1)
		go sync.PutTree(hash)
	case protocol.TypeObject:
		c.pushObjectsStat.Request.Add(1)
		go sync.PutObject(hash)
	}
}

func (c *CacheMan) NewObject(hash entities.Hash, objType protocol.RequestObjectType) {
	var addErr error
	var notifyRemote bool

	if objType == protocol.TypeObject {
		if hdr, err := c.store.ObjectHeader(context.Background(), hash); err == nil && hdr.Type == gitobjects.ObjectTypeDir {
			objType = protocol.TypeTree
		}
	}

	switch objType {
	case protocol.TypeBlob:
		notifyRemote, addErr = c.addLocalObjectToIndex(hash, EntryTypeBlob)
		if notifyRemote {
			c.pushObjectToSync(hash, objType)
		}
	case protocol.TypeTree:
		notifyRemote, addErr = c.addLocalObjectToIndex(hash, EntryTypeTree)
		if notifyRemote {
			c.pushObjectToSync(hash, objType)
		}
	case protocol.TypeObject:
		notifyRemote, addErr = c.addLocalObjectToIndex(hash, EntryTypeObject)
		if notifyRemote {
			c.pushObjectToSync(hash, objType)
		}
	case protocol.TypeARI: // This only happens on maintenance runs. CASFS does not notify any ARI.
		_, addErr = c.addFetchedObjectToIndex(hash, EntryTypeARI)
	default:
		c.printer.Printf("NewObject(%s): Unknown object type %02x\n", hash, byte(objType))
		return
	}

	if addErr != nil {
		// The object can be missing from disk if it was evicted concurrently while receiving NewObject message.
		// This is self-correcting because the next time it is read, it will be re-fetched.
		if !entities.IsNotExist(addErr) {
			c.printer.Printf("NewObject(%s): Unable to add to index err: %v\n", hash, addErr)
		}
	}
}

// Phony - callback could be called multiple times with errors before a successful call because of retries
func (c *CacheMan) Phony(priority dagsync.RequestPriority, objects []entities.Hash, callback dagsync.Callback) {
	c.phonyStat.Request.Add(1)

	// if all of our objects are already marked remote in the index, we can skip dagsync
	misses := make([]entities.Hash, 0, len(objects))

	for _, h := range objects {
		ent := c.index.Get(h)
		if ent == nil || !ent.Remote {
			misses = append(misses, h)
		}
	}

	if len(misses) == 0 {
		callback(nil)
		return
	}

	if sync := c.getSync(); sync != nil && !c.noRemotePush() { // calling this function with localOnly=true doesn't make much sense, but we check just in case
		go sync.Phony(priority, misses, callback)
	} else {
		callback(nil)
	}
}

func (c *CacheMan) FetchMap(hash entities.Hash, priority float64, callback func(error)) {
	req := FetchReq{Hash: hash, Priority: priority, callback: callback}

	c.fetchMapsStat.Input.Add(1)
	c.fetchMapsReqs.Push(req)
}

func (c *CacheMan) MapResults(hash entities.Hash) []entities.Hash {
	hashes, err := c.maps.Get(hash)
	if err != nil {
		c.printer.Printf("failed to look maps for %v: %v\n", hash.String(), err)
		return nil
	}
	// Local GC may have removed map targets, so filter those out.
	// They fall out of map store eventually due to TTL.
	if c.getConfig().LocalOnly && c.store != nil {
		ctx := context.Background()
		valid := make([]entities.Hash, 0, len(hashes))
		for _, h := range hashes {
			hasObj, _ := c.store.HasObject(ctx, h)
			hasBlob, _ := c.store.HasBlob(ctx, h)
			if hasObj || hasBlob {
				valid = append(valid, h)
			}
		}
		return valid
	}
	return hashes
}

func (c *CacheMan) NewMap(from, to entities.Hash, localOnly bool) {
	c.pushMapsStat.Request.Add(1)
	if err := c.maps.Put(from, to); err != nil {
		c.printer.Printf("failed to put map for %v: %v\n", from.String(), err)
	}
	if sync := c.getSync(); sync != nil && !localOnly && !c.getConfig().RemoteReadOnly {
		go sync.AddMapResult(from, to)
	}
}

func (c *CacheMan) clean(req protocol.CleanReq) error {
	c.maintenanceLock.Lock()
	defer c.maintenanceLock.Unlock()

	if c.isStopped(context.Background()) {
		return nil
	}

	cfg := c.getConfig()
	if cfg.EnableIndex {
		unlockEviction := c.index.LockEviction()
		defer unlockEviction()
	}

	cacheDir := cfg.CacheDir
	if req.Blobs {
		c.printer.Println("Cleaning blobs...")
		if err := c.cleanDir(path.Join(cacheDir, "blobs")); err != nil {
			return err
		}
	}

	if req.Objects {
		c.printer.Println("Cleaning objects...")
		if err := c.cleanDir(path.Join(cacheDir, "objects")); err != nil {
			return err
		}
	}

	if req.Aris {
		c.printer.Println("Cleaning aris...")
		if err := c.cleanDir(path.Join(cacheDir, "aris")); err != nil {
			return err
		}
	}

	c.printer.Println("Cleaning hashes...")
	// Hash cleanup is best effort and does not throw errors.
	for _, h := range req.Hashes {
		if !entities.IsHash(h) {
			continue
		}
		postfix := h[:3] + "/" + h[3:]

		// Maps don't get tracked by index and can be simply removed
		if err := os.Remove(filepath.Join(cacheDir, "map", postfix)); err != nil {
			log.Printf("Failed to remove map %q: %v", h, err)
		}

		if _, err := os.Stat(filepath.Join(cacheDir, "blobs", postfix)); err == nil { // if NO error
			if cfg.EnableIndex {
				if err := c.index.Delete(entities.NewHash(h)); err != nil {
					log.Printf("Failed to evict %q: %v", h, err)
				}
			}
			if err := os.Remove(filepath.Join(cacheDir, "blobs", postfix)); err != nil && !entities.IsNotExist(err) {
				log.Printf("Failed to remove blob %q: %v", h, err)
			}
		}

		if _, err := os.Stat(filepath.Join(cacheDir, "objects", postfix)); err == nil { // if NO error
			if cfg.EnableIndex {
				if err := c.index.Delete(entities.NewHash(h)); err != nil {
					log.Printf("Failed to evict %q: %v", h, err)
				}
			}
			if err := os.Remove(filepath.Join(cacheDir, "objects", postfix)); err != nil && !entities.IsNotExist(err) {
				log.Printf("Failed to remove object %q: %v", h, err)
			}
		}

		if _, err := os.Stat(filepath.Join(cacheDir, "aris", postfix)); err == nil { // if NO error
			if cfg.EnableIndex {
				if err := c.index.Delete(entities.NewHash(h)); err != nil {
					log.Printf("Failed to evict %q: %v", h, err)
				}
			}
			if err := os.Remove(filepath.Join(cacheDir, "aris", postfix)); err != nil && !entities.IsNotExist(err) {
				log.Printf("Failed to remove ari %q: %v", h, err)
			}
		}
	}
	c.printer.Println("Done cleaning")

	return nil
}

func cleanDir(directory string, beforeRemove func(path string) error) error {
	if _, err := os.Stat(directory); err != nil {
		if entities.IsNotExist(err) {
			return fmt.Errorf("%s does not exist %w", directory, err)
		} else {
			return fmt.Errorf("error while cleaning %s: %v", directory, err)
		}
	}

	err := cwalk.Walk(directory, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			if entities.IsNotExist(err) {
				// The passed in error is from an lstat, so if the file is
				// already removed we can gracefully ignore.
				return nil
			}
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		if beforeRemove != nil {
			if err := beforeRemove(path); err != nil {
				return err
			}
		}

		if err := os.Remove(filepath.Join(directory, path)); err != nil {
			// beforeRemove() may have removed the file
			if !entities.IsNotExist(err) {
				return err
			}
		}
		return nil
	})

	// The cwalk library returns "Broken symlink" whenever lstat returns
	// a nil info. Ignore this error since it indicates the file was already
	// removed.
	if err != nil {
		realErrors := []string{}

		allErrs := strings.Split(err.Error(), "\n")
		for _, e := range allErrs {
			if !strings.Contains(e, "Broken symlink") {
				realErrors = append(realErrors, e)
			}
		}

		if len(realErrors) > 0 {
			return fmt.Errorf("failed to walk %s: %s", directory, strings.Join(realErrors, "\n"))
		}
	}

	return nil
}

func cleanDirAll(directory string) error {
	if _, err := os.Stat(directory); err != nil {
		if entities.IsNotExist(err) {
			return fmt.Errorf("%s does not exist %w", directory, err)
		} else {
			return fmt.Errorf("error while cleaning %s: %v", directory, err)
		}
	}

	ents, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	dirs := make(chan string)
	go func() {
		for _, ent := range ents {
			dirs <- ent.Name()
		}
		close(dirs)
	}()

	eg := new(errgroup.Group)
	eg.SetLimit(runtime.NumCPU())
	for dir := range dirs {
		eg.Go(func() error {
			return os.RemoveAll(filepath.Join(directory, dir))
		})
	}

	return eg.Wait()
}

func bytesUsed(rawSize, blockSize int64) int64 {
	return int64(math.Ceil(float64(rawSize)/float64(blockSize)) * float64(blockSize))
}

func (c *CacheMan) cleanDir(directory string) error {
	enableIndex := c.getConfig().EnableIndex
	beforeRemove := func(path string) error {
		if !enableIndex {
			return nil
		}
		s := strings.ReplaceAll(path, "/", "")
		if entities.IsHash(s) {
			if err := c.index.Delete(entities.NewHash(s)); err != nil {
				if !entities.IsNotExist(err) {
					c.printer.Printf("Failed to evict %q err: %v\n", s, err)
				}
			}
		}

		return nil
	}

	return cleanDir(directory, beforeRemove)
}

func (c *CacheMan) putRefs(ctx context.Context, server, project string, refHashes []entities.RefHash, blocking bool) error {
	cfg := c.getConfig()
	if cfg.LocalOnly {
		return errors.New("cannot putRefs in localOnly mode")
	}
	if cfg.RemoteReadOnly {
		c.printer.Printf("skipping putRefs for %s@%s in remoteReadOnly mode\n", project, server)
		return nil
	}
	if len(refHashes) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.isStopping() {
		return errCachemanStopping
	}
	sync := c.getSync()
	if sync == nil {
		return errors.New("sync client not initialized")
	}
	if debug {
		c.printer.Printf("PutRefs(server=%q, project=%q, refs=%v)\n", server, project, refHashes)
	}

	if !blocking {
		sync.PutRefs(server, project, refHashes)
		return nil
	}

	done := make(chan error, 1)
	sync.PutRefs(server, project, refHashes, func(err error) {
		var linkErr *remote.ErrObjectLinkValidation
		if errors.As(err, &linkErr) && len(linkErr.MissingLinks) > 0 {
			return
		}
		select {
		case done <- err:
		default:
		}
	})

	csRefs := func() string {
		refs := new(strings.Builder)
		for i, r := range refHashes {
			if i > 0 {
				refs.WriteByte(',')
			}
			fmt.Fprintf(refs, "%s=%s", r.Ref, r.Hash)
		}
		return refs.String()
	}

	timer := time.NewTimer(cfg.RefUpdateTimeout)
	defer timer.Stop()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf(
				"failed to update refs %s for %s@%s: %w", csRefs(),
				project, server, err,
			)
		}
		return nil
	case <-c.closeChan:
		return fmt.Errorf(
			"failed to update refs %s for %s@%s: %w", csRefs(),
			project, server, errCachemanStopping,
		)
	case <-ctx.Done():
		return fmt.Errorf(
			"failed to update refs %s for %s@%s: %w", csRefs(),
			project, server, ctx.Err(),
		)
	case <-timer.C:
		return fmt.Errorf(
			"failed to update refs %s for %s@%s: timed out after %s", csRefs(),
			project, server, cfg.RefUpdateTimeout,
		)
	}
}

func (c *CacheMan) xchgRefs(ctx context.Context, server, project string, refXchgs []entities.RefXchg, blocking bool) error {
	cfg := c.getConfig()
	if cfg.LocalOnly {
		return errors.New("cannot xchgRefs in localOnly mode")
	}
	if cfg.RemoteReadOnly {
		c.printer.Printf("skipping xchgRefs for %s@%s in remoteReadOnly mode\n", project, server)
		return nil
	}
	if len(refXchgs) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.isStopping() {
		return errCachemanStopping
	}
	sync := c.getSync()
	if sync == nil {
		return errors.New("sync client not initialized")
	}
	if debug {
		c.printer.Printf("XchgRefs(server=%q, project=%q, refs=%v)\n", server, project, refXchgs)
	}

	if c.refs != nil {
		if err := c.refs.Put(server, project, refXchgs); err != nil {
			var mismatchErr *entities.ErrRefMismatch
			if errors.As(err, &mismatchErr) {
				return err
			}
			c.printer.Printf("Failed to persist refs to local store: %v\n", err)
		}
	}

	onComplete := func(err error) {
		if c.refs == nil {
			return
		}
		if err == nil {
			_ = c.refs.Delete(server, project, refXchgs)
			return
		}
		if shouldDiscardPendingRef(err) {
			_ = c.refs.Discard(server, project, refXchgs)
		}
	}

	// Non-blocking mode queues asynchronously and drops any CAS mismatch error.
	if !blocking {
		sync.XchgRefs(server, project, refXchgs, onComplete)
		return nil
	}

	done := make(chan error, 1)
	sync.XchgRefs(server, project, refXchgs, func(err error) {
		var linkErr *remote.ErrObjectLinkValidation
		// Don't issue callback on link validation failure as dagsync will
		// upload missing objects and retry.
		if errors.As(err, &linkErr) && len(linkErr.MissingLinks) > 0 {
			return
		}
		onComplete(err)
		select {
		case done <- err:
		default:
		}
	})

	csRefs := func() string {
		refs := new(strings.Builder)
		for i, r := range refXchgs {
			if i > 0 {
				refs.WriteByte(',')
			}
			fmt.Fprintf(refs, "%s=%s->%s", r.Ref, r.Current, r.Desired)
		}
		return refs.String()
	}

	timer := time.NewTimer(cfg.RefUpdateTimeout)
	defer timer.Stop()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf(
				"failed to xchg refs %s for %s@%s: %w", csRefs(),
				project, server, err,
			)
		}
		return nil
	case <-c.closeChan:
		return fmt.Errorf(
			"failed to xchg refs %s for %s@%s: %w", csRefs(),
			project, server, errCachemanStopping,
		)
	case <-ctx.Done():
		return fmt.Errorf(
			"failed to xchg refs %s for %s@%s: %w", csRefs(),
			project, server, ctx.Err(),
		)
	case <-timer.C:
		return fmt.Errorf(
			"failed to xchg refs %s for %s@%s: timed out after %s", csRefs(),
			project, server, cfg.RefUpdateTimeout,
		)
	}
}

func (c *CacheMan) reconcileDiskObject(hash entities.Hash, objType protocol.RequestObjectType, trackedInLRU map[entities.Hash]struct{}) {
	// Sentinel empty hashes are never indexed or evicted.
	if hash == entities.EmptyFileHash || hash == entities.EmptyDirHash {
		return
	}
	// In-flight fetches are already queued for asynchronous index registration.
	if c.pendingAdd != nil && c.pendingAdd.Has(hash) {
		return
	}

	entry := c.index.Get(hash)
	resolveObjType := func() protocol.RequestObjectType {
		if objType != protocol.TypeObject {
			return objType
		}
		if entry != nil {
			if entry.EntryType == EntryTypeTree {
				return protocol.TypeTree
			}
			return objType
		}
		if hdr, err := c.store.ObjectHeader(context.Background(), hash); err == nil && hdr.Type == gitobjects.ObjectTypeDir {
			return protocol.TypeTree
		}
		return objType
	}

	if entry == nil {
		// 1. Object is on disk, but not in the index.
		// This will add to the index, push to the remote if EagerPush is enabled,
		// and receive the dagsync callbacks to update 'remote' tracking.
		c.NewObject(hash, resolveObjType())
	} else if !entry.Local {
		// 2. Object is on disk and in the index, but index says local=false.
		// Preserve known remote status: if it was already remote (e.g. an evicted object or
		// re-fetched download), re-index with remote=true so LRU tracking is restored without
		// risk of pinning. If it was local-only, delegate to NewObject to initiate remote push.
		if entry.Remote {
			if _, err := c.addFetchedObjectToIndex(hash, entry.EntryType); err != nil && !entities.IsNotExist(err) {
				c.printer.Printf("maintenance: failed to restore local entry for %q: %v\n", hash.String(), err)
			}
		} else {
			c.NewObject(hash, resolveObjType())
		}
	} else if !entry.Remote {
		// 3. Object is on disk and already indexed as local=true, remote=false.
		// Push directly via dagsync without re-indexing so LastAliveTime is not reset.
		if !entry.Offline {
			c.pushObjectToSync(hash, resolveObjType())
		}
	} else if entry.Local && entry.Remote {
		// 4. Object is fully synced but might be missing from LRU tracking.
		if _, tracked := trackedInLRU[hash]; !tracked {
			if err := c.index.Use(hash); err != nil {
				c.printer.Printf("Failed to restore LRU tracking for %q: %v\n", hash.String(), err)
			}
		}
	}
}

// In our cwalk fork (v1.1.0-abfs), returning filepath.SkipDir on a file skips only that file
// (not the parent dir) and avoids cwalk's "Broken symlink" error when info is nil.
var cwalkSkipFile = filepath.SkipDir

func (c *CacheMan) maintenanceWalkDir(dir string, objType protocol.RequestObjectType, trackedInLRU map[entities.Hash]struct{}) (map[entities.Hash]struct{}, error) {
	switch objType {
	case protocol.TypeBlob, protocol.TypeObject, protocol.TypeARI:
	default:
		return nil, fmt.Errorf("unexpected objType: %v", objType.String())
	}

	var mu sync.Mutex
	seen := make(map[entities.Hash]struct{})

	if err := cwalk.Walk(path.Join(c.getConfig().CacheDir, dir), func(relPath string, info fs.FileInfo, err error) error {
		if err != nil {
			if entities.IsNotExist(err) {
				// Return cwalkSkipFile (not nil) when info is nil, since cwalk treats
				// (err == nil && info == nil) as "Broken symlink".
				return cwalkSkipFile
			}
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		replaced := strings.Replace(relPath, "/", "", 1)
		if !entities.IsHash(replaced) {
			return nil
		}

		hash := entities.NewHash(replaced)
		mu.Lock()
		seen[hash] = struct{}{}
		mu.Unlock()

		c.reconcileDiskObject(hash, objType, trackedInLRU)
		return nil
	}); err != nil {
		return nil, err
	}

	return seen, nil
}

// maintenance updates the index and/or localcache
// to a consistent state.
//  1. If object is on disk, but not in the index:
//     Add to the index and push to ABFS remote
//  2. If object is on disk and in the index, but index says local=false:
//     Restore local=true (or re-index via NewObject)
//  3. If object is on disk and in the index, but index says remote=false:
//     Push to remote
//  4. If object is missing on disk, but is in the index:
//     Remove from the index
func (c *CacheMan) maintenance(ctx context.Context) error {
	ticker := time.NewTicker(maintenanceDelay)
	defer ticker.Stop()

	if err := c.maintenanceWork(); err != nil {
		c.printer.Printf("Maintenance failed with error: %v\n", err)
	}

	for {
		select {
		case <-ticker.C:
		case <-c.closeChan:
			return nil
		case <-ctx.Done():
			return nil
		}

		if err := c.maybeRunLocalGC(); err != nil {
			c.printer.Printf("Local GC during maintenance failed with error: %v\n", err)
		}
		if err := c.maintenanceWork(); err != nil {
			c.printer.Printf("Maintenance failed with error: %v\n", err)
		}
	}
}

func (c *CacheMan) maintenanceWork() error {
	c.maintenanceLock.Lock()
	defer c.maintenanceLock.Unlock()

	if !c.getConfig().EnableIndex || c.isStopped(context.Background()) {
		return nil
	}

	// Serialize maintenance against background LRU eviction so that eviction does not
	// unlink files on disk while maintenance reconciles the cache directory.
	unlockEviction := c.index.LockEviction()
	defer unlockEviction()

	t := time.Now()

	c.printer.Println("Starting maintenance...")
	defer func() {
		c.printer.Println("Maintenance completed in", time.Since(t))
	}()

	// Read the full LRU list to find what is tracked
	lruList, err := c.index.ReadLRU()
	if err != nil {
		return err
	}
	trackedInLRU := make(map[entities.Hash]struct{}, len(lruList))
	for _, item := range lruList {
		trackedInLRU[item.Key] = struct{}{}
	}

	// First pass - reconcile on-disk objects inline during the directory walk and
	// record seen hashes so Pass 2 does not re-stat files already seen on disk.
	blobs, err := c.maintenanceWalkDir("blobs", protocol.TypeBlob, trackedInLRU)
	if err != nil {
		return err
	}
	objects, err := c.maintenanceWalkDir("objects", protocol.TypeObject, trackedInLRU)
	if err != nil {
		return err
	}
	aris, err := c.maintenanceWalkDir("aris", protocol.TypeARI, trackedInLRU)
	if err != nil {
		return err
	}

	// Second pass - iterate through index objects.
	// Entries aren't deleted during iteration, but a bulk delete request is issued
	// after.
	// We only delete items that aren't already set with a TTL. If the item has a TTL,
	// we let the storage layer handle the cleanup. This prevents duplicate decrements to
	// the indexCount.
	// If key was not seen during Pass 1 (!ok), re-check disk via Has* before deleting:
	// this deletes entries whose files are genuinely missing on disk, while preserving
	// objects that were written and indexed after Pass 1 already walked their directory.
	ctx := context.Background()
	var toDelete []entities.Hash
	if err := c.index.ForEach(func(key entities.Hash, entry *IndexEntry, expiresAt uint64) error {
		// Evicted tombstones have a TTL; let BadgerDB expire them to avoid double-decrementing indexCount.
		if expiresAt != 0 {
			return nil
		}
		switch entry.EntryType {
		case EntryTypeBlob:
			if _, ok := blobs[key]; !ok {
				if has, err := c.store.HasBlob(ctx, key); err == nil && !has {
					toDelete = append(toDelete, key)
				}
			}
		case EntryTypeARI:
			if _, ok := aris[key]; !ok {
				if has, err := c.store.HasARI(ctx, key); err == nil && !has {
					toDelete = append(toDelete, key)
				}
			}
		default:
			if _, ok := objects[key]; !ok {
				if has, err := c.store.HasObject(ctx, key); err == nil && !has {
					toDelete = append(toDelete, key)
				}
			}
		}

		return nil
	}); err != nil {
		return err
	}

	if _, _, err := c.index.DeleteMany(toDelete); err != nil {
		return err
	}

	return nil
}

func (c *CacheMan) PrefetchGitObject(hash entities.Hash, callback func(error)) {
	cnt := new(atomic.Int32)
	cnt.Add(int32(relFetchMaxCount))
	req := RelativeFetchReq{
		FetchReq: FetchReq{
			Hash:     hash,
			Priority: gitPrefetchPriority,
			callback: callback,
		},
		FetchStat: &relativeFetchStat{
			RemainDepth:  relFetchMaxDepth,
			RemainCntItr: cnt,
		},
		RequestType: entities.ObjectTypeUnknown,
	}
	c.relFetchObjectStat.Input.Add(1)
	c.relFetchObjectReqs <- req
}

func (c *CacheMan) prefetchGitObject(ctx context.Context) {
	defer c.logPanic()

	for req := range c.relFetchObjectReqs {
		c.relFetchObjectStat.Output.Add(1)

		isFirst := c.registerCallback(req.FetchReq)
		if !isFirst {
			continue
		}

		var err error
		var t string
		var sz int64
		var stat entities.StatInfo
		if stat, err = c.store.Stat(ctx, req.Hash); err != nil {
			if entities.IsNotExist(err) {
				if c.pendingAdd != nil {
					c.pendingAdd.Add(req.Hash)
				}
				t, sz, err = c.fetchGenericObject(ctx, req.Hash)
				if err != nil {
					c.printer.Printf("error while fetching git object %s: %v\n", req.Hash, err)
					c.relFetchObjectStat.Errors.Add(1)
				} else {
					_, err = c.addFetchedObjectToIndexWithSize(req.Hash, ObjectTypeToEntryType(t), sz)
				}
				if c.pendingAdd != nil {
					c.pendingAdd.Remove(req.Hash)
				}

				if err == nil {
					stat, err = c.store.Stat(ctx, req.Hash)
				}
			}
		}

		if err == nil {
			err = c.statStore.Put(req.Hash, stat)
		} else {
			c.printer.Printf("error while getting stat of git object %s: %v\n", req.Hash, err)
		}

		c.performCallbacks(req.Hash, err)

		if err != nil {
			continue
		}

		hdr, err := c.store.ObjectHeader(ctx, req.Hash)
		if err != nil {
			c.printer.Printf("error while getting header of git object %s: %v\n", req.Hash, err)
			continue
		} else {
			err := c.insertNextRelativeFetchReq(ctx, &req, entities.ObjectType(hdr.Type))
			if err != nil {
				c.printer.Printf("error while making relative git requests for %s: %v\n", req.Hash, err)
			}
		}
	}
}

func (c *CacheMan) GetStat(h entities.Hash) (entities.StatInfo, error) {
	if !c.getConfig().GitPrefetching {
		return c.store.Stat(context.Background(), h)
	}

	if st, ok := c.statStore.Get(h); ok {
		return st, nil
	} else {
		return entities.StatInfo{}, fmt.Errorf("stat for hash %s not found", h)
	}
}

func (c *CacheMan) Prefetch(ctx context.Context, blobs, objects []entities.Hash, priority float64) error {
	if debug {
		c.printer.Printf("Prefetching %d blobs and %d objects with priority %f\n", len(blobs), len(objects), priority)
	}

	var grp errgroup.Group
	grp.SetLimit(runtime.NumCPU())
	for _, h := range blobs {
		grp.Go(func() error {
			has, err := c.store.HasBlob(ctx, h)
			if err != nil || has {
				return err
			}
			c.FetchObject(h, protocol.TypeBlob, priority, nil)
			return nil
		})
	}
	for _, h := range objects {
		grp.Go(func() error {
			has, err := c.store.HasObject(ctx, h)
			if err != nil || has {
				return err
			}
			c.FetchObject(h, protocol.TypeObject, priority, nil)
			return nil
		})
	}

	return grp.Wait()
}
