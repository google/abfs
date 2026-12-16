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

package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/mod/semver"
	"google.golang.org/api/option"
	"google.golang.org/grpc/metadata"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"

	"github.com/google/abfs/shared/remote/servers/gcp/casdb"
	"github.com/google/abfs/shared/remote/servers/gcp/depot"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

type (
	ObjectHeader  = casdb.ObjectHeader
	ObjectContent = casdb.ObjectContent
	Server        = GCPServer
)

// CachedHeader is a compact representation of casdb.ObjectHeader
// stored by value in the s.headers LRU cache.  It does not duplicate
// the 20-byte hash. It reduces heap allocations and GC pointer scans.
type CachedHeader struct {
	Size int64
	// Loaded is the cacheNow time the Bigtable read of the header started.
	Loaded uint32
	// Passing for up to 2^16 unique object types
	Type  uint16
	Valid bool
	// Touched is the touch period of this server's last touch of the object.
	Touched uint8
}

const (
	cachedObjTypeUnknown uint16 = iota
	cachedObjTypeBlob
	cachedObjTypeDir
	cachedObjTypeCommit
	cachedObjTypeTag
	cachedObjTypeSymRef
	cachedObjTypeDeepTree
	cachedObjTypeDeepTreeRequest
	cachedObjTypeFirstCustom
)

var (
	customObjTypesMu sync.RWMutex
	customObjTypes   []string
	customObjTypeIDs = make(map[string]uint16)
)

func encodeObjectType(t string) uint16 {
	switch t {
	case string(entities.ObjectTypeBlob):
		return cachedObjTypeBlob
	case string(gitobjects.ObjectTypeDir):
		return cachedObjTypeDir
	case string(gitobjects.ObjectTypeCommit):
		return cachedObjTypeCommit
	case string(gitobjects.ObjectTypeTag):
		return cachedObjTypeTag
	case string(gitobjects.ObjectTypeSymRef):
		return cachedObjTypeSymRef
	case string(gitobjects.ObjectTypeDeepTree):
		return cachedObjTypeDeepTree
	case string(objects.ObjectTypeDeepTreeRequest):
		return cachedObjTypeDeepTreeRequest
	case "":
		return cachedObjTypeUnknown
	}

	// Fall through for newly introduced types, but it is preferred
	// for them to exist above.
	customObjTypesMu.RLock()
	id, ok := customObjTypeIDs[t]
	customObjTypesMu.RUnlock()
	if ok {
		return id
	}

	customObjTypesMu.Lock()
	defer customObjTypesMu.Unlock()
	if id, ok := customObjTypeIDs[t]; ok {
		return id
	}
	nextID := int(cachedObjTypeFirstCustom) + len(customObjTypes)
	if nextID > 65535 {
		return cachedObjTypeUnknown
	}
	id = uint16(nextID)
	customObjTypes = append(customObjTypes, t)
	customObjTypeIDs[t] = id
	return id
}

func decodeObjectType(id uint16) string {
	switch id {
	case cachedObjTypeBlob:
		return string(entities.ObjectTypeBlob)
	case cachedObjTypeDir:
		return string(gitobjects.ObjectTypeDir)
	case cachedObjTypeCommit:
		return string(gitobjects.ObjectTypeCommit)
	case cachedObjTypeTag:
		return string(gitobjects.ObjectTypeTag)
	case cachedObjTypeSymRef:
		return string(gitobjects.ObjectTypeSymRef)
	case cachedObjTypeDeepTree:
		return string(gitobjects.ObjectTypeDeepTree)
	case cachedObjTypeDeepTreeRequest:
		return string(objects.ObjectTypeDeepTreeRequest)
	case cachedObjTypeUnknown:
		return ""
	default:
		idx := int(id) - int(cachedObjTypeFirstCustom)
		customObjTypesMu.RLock()
		defer customObjTypesMu.RUnlock()
		if idx >= 0 && idx < len(customObjTypes) {
			return customObjTypes[idx]
		}
		return ""
	}
}

func newCachedHeader(hdr *ObjectHeader) CachedHeader {
	return CachedHeader{
		Size:   hdr.Size,
		Loaded: cacheNow(),
		Type:   encodeObjectType(hdr.Type),
		Valid:  true,
	}
}

func (h CachedHeader) TypeString() string {
	return decodeObjectType(h.Type)
}

func (h CachedHeader) ObjectHeader(id entities.Hash) *ObjectHeader {
	if !h.Valid {
		return nil
	}
	return &ObjectHeader{
		Id:   id,
		Size: h.Size,
		Type: decodeObjectType(h.Type),
	}
}

const (
	minVersionLinksContent       = "0.1.3"
	DefaultMaxCachedHeaders      = 100 * 1000 * 1000
	DefaultMaxCachedContents     = 1 * 1000 * 1000
	DefaultLinksContentThreshold = 1 * 1024 * 1024
	// DefaultBtConnPool is the default Bigtable client gRPC connection pool size.
	DefaultBtConnPool = 50
	cleanupTimeout    = 10 * time.Second
	// The caches are sharded by the first byte of the hash.
	cacheShards = 256
)

// This is the gcpserver layer version
// The canonical abfs repo has a remote layer with separate versioning
// filled in through the makefile
var version = ""

var _ remote.RemoteCloser = (*GCPServer)(nil)

type GCPServer struct {
	casdb                 *casdb.CASDB
	addObject             func(ctx context.Context, hdr *ObjectHeader, content *ObjectContent) error
	depot                 *depot.MasterDepot
	gcEdges               *gc.EdgeWriter
	storage               *storage.Client
	storeLinks            bool
	validateHash          bool
	validateLinks         bool
	linksContent          bool
	linksContentThreshold int64

	headers        []*lru.Cache[entities.Hash, CachedHeader]
	content        []*lru.Cache[entities.Hash, contentEntry]
	projectIDsLock sync.RWMutex
	projectsByName map[[2]string]int64
	projectsByID   map[int64][2]string

	headersReqCount       atomic.Int64
	headersRespCount      atomic.Int64
	headersCacheMissCount atomic.Int64
	headersErrCount       atomic.Int64
	headersMissCount      atomic.Int64

	gcHooks gcHooks
}

type NewServerOpts struct {
	ProjectID    string
	InstanceID   string
	DatabaseID   string
	BtInstance   string
	BtAppProfile string
	// BtConnPool sets the Bigtable gRPC connection pool size. A non-positive
	// value uses DefaultBtConnPool.
	BtConnPool        int
	BucketName        string
	MaxCachedHeaders  int
	MaxCachedContents int
	NoLinkValidation  bool
	NoHashValidation  bool
	// ClientMetrics exports the built-in metrics of the Spanner, Bigtable and
	// Cloud Storage client libraries to Cloud Monitoring.
	ClientMetrics bool
	// LinksContent makes GetObject return signed Cloud Storage URLs instead of the
	// content for objects larger than LinksContentThreshold bytes.
	LinksContent          bool
	LinksContentThreshold int64
	// GC turns on the server side of the garbage collector.
	GC bool
	// CacheTTL bounds the age of cache entries; GC needs it unless GCReadOnly.
	CacheTTL time.Duration
	// GCTouchInterval is the touch period; GC needs it unless GCReadOnly.
	GCTouchInterval time.Duration
	// GCHeartbeatInterval is at most gc.MaxHeartbeatInterval; zero uses the default.
	GCHeartbeatInterval time.Duration
	// SmallPools uses the client libraries' default pools, for a short command.
	SmallPools bool
	// GCReadOnly, with GC, writes no rescues, touches or heartbeat, so that the
	// reads of the collector's own commands do not count as a use.
	GCReadOnly bool
}

func New(ctx context.Context, opts *NewServerOpts) (*GCPServer, error) {
	spannerDB := fmt.Sprintf("projects/%s/instances/%s/databases/%s", opts.ProjectID, opts.InstanceID, opts.DatabaseID)

	maxCachedHeaders := opts.MaxCachedHeaders
	if maxCachedHeaders == 0 {
		maxCachedHeaders = DefaultMaxCachedHeaders
	}
	maxCachedContents := opts.MaxCachedContents
	if maxCachedContents == 0 {
		maxCachedContents = DefaultMaxCachedContents
	}
	headers, err := newShardedCache[CachedHeader](maxCachedHeaders)
	if err != nil {
		return nil, fmt.Errorf("invalid headers cache size: %w", err)
	}
	content, err := newShardedCache[contentEntry](maxCachedContents)
	if err != nil {
		return nil, fmt.Errorf("invalid contents cache size: %w", err)
	}
	if opts.LinksContentThreshold < 0 {
		return nil, fmt.Errorf("invalid links content threshold %d", opts.LinksContentThreshold)
	}

	btConnPool := opts.BtConnPool
	switch {
	case opts.SmallPools:
		btConnPool = 0
	case btConnPool <= 0:
		btConnPool = DefaultBtConnPool
	}
	dbOpts := casdb.Options{BtAppProfile: opts.BtAppProfile, BtConnPoolSize: btConnPool, ClientMetrics: opts.ClientMetrics, Small: opts.SmallPools}
	if opts.GC && !opts.GCReadOnly {
		dbOpts.UnaryInterceptor, dbOpts.StreamInterceptor = writeBoundUnary, writeBoundStream
	}
	cas, err := casdb.New(ctx, spannerDB, opts.ProjectID, opts.BtInstance, dbOpts)
	if err != nil {
		return nil, err
	}
	s := &GCPServer{
		headers:               headers,
		content:               content,
		projectsByName:        make(map[[2]string]int64),
		projectsByID:          make(map[int64][2]string),
		storeLinks:            false,
		validateHash:          !opts.NoHashValidation,
		validateLinks:         !opts.NoLinkValidation,
		linksContent:          opts.LinksContent,
		linksContentThreshold: opts.LinksContentThreshold,
		casdb:                 cas,
		addObject:             cas.AddObject,
	}
	if err := s.setMasterDepot(ctx, opts.BucketName, opts.ClientMetrics); err != nil {
		_ = cas.Close()
		return nil, err
	}
	if err := s.checkResources(ctx, opts.BucketName); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("resources missing, run 'abfs server gcp init' to create them: %w", err)
	}
	if err := s.startGCHooks(ctx, opts); err != nil {
		_ = s.Close()
		return nil, err
	}
	// As file-based, so that trees and refs that link the empty file or
	// directory pass link validation on a new database.
	if opts.GC && opts.GCReadOnly {
		return s, nil
	}
	if err := s.PutObject(ctx, entities.EmptyFileHash, remote.NewZStdContentReader(entities.EmptyFileContent)); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("failed to put empty file: %w", err)
	}
	if err := s.PutObject(ctx, entities.EmptyDirHash, remote.NewZStdContentReader(entities.EmptyDirContent)); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("failed to put empty directory: %w", err)
	}
	return s, nil
}

// newShardedCache returns cacheShards LRU caches that hold size entries
// together, at least one per shard.
func newShardedCache[V any](size int) ([]*lru.Cache[entities.Hash, V], error) {
	if size < 0 {
		return nil, fmt.Errorf("negative size %d", size)
	}
	perShard := max(1, (size+cacheShards-1)/cacheShards)
	caches := make([]*lru.Cache[entities.Hash, V], cacheShards)
	for i := range caches {
		var err error
		if caches[i], err = lru.New[entities.Hash, V](perShard); err != nil {
			return nil, err
		}
	}
	return caches, nil
}

func (s *GCPServer) SetLinksContentThreshold(threshold int64) {
	s.linksContentThreshold = threshold
}

func (s *GCPServer) RegisterHTTPRoutes(r *mux.Router) {
	r.Path("/server/status").Methods("GET").HandlerFunc(s.handleGetStatus)
}

func lenCaches[K comparable, V any](c []*lru.Cache[K, V]) int64 {
	var sum int64
	for _, v := range c {
		sum += int64(v.Len())
	}
	return sum
}

func (s *GCPServer) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	err := json.NewEncoder(w).Encode(struct {
		CachedHeaders         int64
		CachedContent         int64
		HeadersReqCount       int64
		HeadersRespCount      int64
		HeadersCacheMissCount int64
		HeadersErrCount       int64
		HeadersMissCount      int64
	}{
		lenCaches(s.headers),
		lenCaches(s.content),
		s.headersReqCount.Load(),
		s.headersRespCount.Load(),
		s.headersCacheMissCount.Load(),
		s.headersErrCount.Load(),
		s.headersMissCount.Load(),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// Headers implements remote.RemoteProvider.
func (s *GCPServer) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	answer := s.gcHooks.startAnswer()
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return nil, err
	}
	headers, err := s.getHeaders(ctx, pathHeaders, keys, remote.NoTouch(ctx))
	if err != nil {
		return nil, err
	}

	result := make([]entities.ObjectHeader, len(keys))
	for i, obj := range headers {
		if obj.Valid {
			result[i].Size = obj.Size
			result[i].Type = entities.ObjectType(obj.TypeString())
		}
	}
	if err := s.gcHooks.checkAnswer(ctx, pathHeaders, answer); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *GCPServer) supportsLinksContent(ctx context.Context) bool {
	if !s.linksContent {
		return false
	}
	var clientVersion string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("client-version"); len(vals) > 0 {
			clientVersion = vals[0]
		}
	}
	if clientVersion == "" {
		if md, ok := metadata.FromOutgoingContext(ctx); ok {
			if vals := md.Get("client-version"); len(vals) > 0 {
				clientVersion = vals[0]
			}
		}
	}
	if clientVersion == "" {
		return false
	}
	cleanVer := "v" + strings.TrimPrefix(clientVersion, "v")
	return semver.Compare(cleanVer, "v"+minVersionLinksContent) >= 0
}

func (s *GCPServer) getObjectData(ctx context.Context, key remote.Hash) (CachedHeader, *ObjectContent, error) {
	if s.gcHooks.on {
		return s.getObjectDataGC(ctx, key)
	}
	shard := key[0]
	cachedHdr, hdrOk := s.headers[shard].Get(key)
	content, contentOk := s.lookupContent(key)

	switch {
	case hdrOk && contentOk:
		return cachedHdr, content, nil
	case hdrOk && !contentOk:
		var err error
		content, err = s.casdb.GetContent(ctx, key)
		if errors.Is(err, casdb.ErrNotFound) || (err == nil && content == nil) {
			s.headers[shard].Remove(key)
			return CachedHeader{}, nil, entities.ErrNotExist
		}
		if err != nil {
			return CachedHeader{}, nil, err
		}
		s.storeContent(key, content, cacheNow())
		return cachedHdr, content, nil
	case !hdrOk && contentOk:
		header, err := s.casdb.GetHeader(ctx, key)
		if errors.Is(err, casdb.ErrNotFound) || (err == nil && header == nil) {
			s.content[shard].Remove(key)
			return CachedHeader{}, nil, entities.ErrNotExist
		}
		if err != nil {
			return CachedHeader{}, nil, err
		}
		cachedHdr = newCachedHeader(header)
		s.headers[shard].PeekOrAdd(key, cachedHdr)
		return cachedHdr, content, nil
	default:
		header, objContent, err := s.casdb.GetObjectData(ctx, key)
		if errors.Is(err, casdb.ErrNotFound) || (err == nil && header == nil) {
			return CachedHeader{}, nil, entities.ErrNotExist
		}
		if err != nil {
			return CachedHeader{}, nil, err
		}
		cachedHdr = newCachedHeader(header)
		content = objContent
		s.headers[shard].PeekOrAdd(key, cachedHdr)
		s.storeContent(key, content, cacheNow())
		return cachedHdr, content, nil
	}
}

// GetObject implements remote.RemoteProvider.
func (s *GCPServer) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	answer := s.gcHooks.startAnswer()
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return nil, err
	}
	header, content, err := s.getObjectData(ctx, key)
	if err != nil {
		return nil, err
	}

	if s.supportsLinksContent(ctx) && header.Size > s.linksContentThreshold {
		links, err := s.depot.LinkedContents(ctx, content.Content)
		if err == nil {
			linksContent := remote.LinksContent{
				Encoding: content.Encoding,
				Links:    links,
			}
			linksJSON, err := json.Marshal(linksContent)
			if err == nil {
				if err := s.gcHooks.checkAnswer(ctx, pathGetObject, answer); err != nil {
					return nil, err
				}
				return remote.NewContentReader(io.NopCloser(bytes.NewReader(linksJSON)), remote.EncodingLinks), nil
			}
		}
	}

	r, err := s.depot.Load(ctx, content.Content)
	if err != nil {
		return nil, err
	}
	if err := s.gcHooks.checkAnswer(ctx, pathGetObject, answer); err != nil {
		_ = r.Close()
		return nil, err
	}
	if s.gcHooks.on {
		r = &missingChunkReader{ReadCloser: r, ctx: ctx, s: s, key: key, content: content.Content}
	}

	return remote.NewContentReader(r, content.Encoding), nil
}

// PutObject implements remote.RemoteProvider.
func (s *GCPServer) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) (retErr error) {
	defer entities.CloseErrCheck(reader, &retErr)
	answer := s.gcHooks.startAnswer()
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return err
	}

	existingHdr, err := s.getHeader(ctx, key)
	if err != nil {
		return err
	}
	if existingHdr.Valid {
		return s.gcHooks.checkAnswer(ctx, pathPutObject, answer)
	}

	validateOpt := remote.ExtractLinksOpt(true)
	validator, err := remote.NewValidator(key, reader.Encoding(), validateOpt, remote.ValidateHashOpt(s.validateHash), remote.ExtractLinksOpt(true))
	if err != nil {
		return err
	}
	defer func() { _ = validator.Close() }()

	origReader := io.TeeReader(reader, validator)

	namePrefix := fmt.Sprintf("%s-%s", key, uuid.New().String())
	content, err := s.depot.Store(ctx, namePrefix, origReader)
	if err != nil {
		return err
	}
	addAttempted := false
	defer func() {
		if retErr == nil {
			return
		}
		if addAttempted {
			// A failed AddObject call may still have written the object row, for
			// example when the response was lost, and other replicas may have
			// read it, so the content stays for a later orphan sweep.
			log.Printf("Kept content of failed PutObject (%s): the object row may reference it", key)
			return
		}
		go s.removeFailedContent(key, content)
	}()

	if err := validator.Close(); err != nil {
		return err
	}

	links := validator.Links()
	var edges, unlinked []entities.Hash
	if s.gcEdges != nil {
		if edges, err = gc.ObjectEdges(key, validator.Type(), validator.Object()); err != nil {
			return err
		}
		if s.gcHooks.on && s.validateLinks {
			unlinked = gc.Unlinked(edges, links)
		}
	}
	guard := s.validationGuard()
	if err := s.validateObjectLinks(ctx, links, unlinked); err != nil {
		return err
	}
	// The edges go first, so that no object row exists without them. Their
	// touch is made after written, so the cached touch period holds.
	written := cacheNow()
	if s.gcEdges != nil {
		if err := guard.do(ctx, func(ctx context.Context) error {
			return s.gcEdges.Write(ctx, key, validator.Type(), edges)
		}); err != nil {
			return err
		}
	}

	header := &casdb.ObjectHeader{
		Id:   key,
		Type: validator.Type(),
		Size: validator.Size(),
	}
	objContent := &casdb.ObjectContent{
		Encoding: reader.Encoding(),
		Content:  content,
	}

	err = guard.do(ctx, func(ctx context.Context) error {
		addAttempted = true
		return s.addObject(ctx, header, objContent)
	})
	if err == nil {
		s.storeHeader(header, written, true)
		s.storeContent(key, objContent, written)
	}

	return err
}

// removeFailedContent removes the content stored by a PutObject that failed
// before it tried to write the object row.
func (s *GCPServer) removeFailedContent(key entities.Hash, content string) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := s.depot.Remove(ctx, content); err != nil {
		log.Printf("Failed to remove content of failed PutObject (%s): %v", key, err)
	} else {
		log.Printf("Removed content of failed PutObject (%s) in %s", key, time.Since(start))
	}
}

// MapResults implements remote.RemoteProvider.
func (s *GCPServer) MapResults(ctx context.Context, from remote.Hash) ([]remote.Hash, error) {
	answer := s.gcHooks.startAnswer()
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return nil, err
	}
	results, err := s.casdb.MapResults(ctx, from)
	if err != nil || !s.gcHooks.on {
		return results, err
	}
	if results, err = s.liveMapResults(ctx, from, results); err != nil {
		return nil, err
	}
	if err := s.gcHooks.checkAnswer(ctx, pathMapResults, answer); err != nil {
		return nil, err
	}
	return results, nil
}

// AddMapResult implements remote.RemoteProvider.
func (s *GCPServer) AddMapResult(ctx context.Context, from remote.Hash, to remote.Hash) error {
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return err
	}
	if !s.validateLinks {
		return s.casdb.AddMapResult(ctx, from, to)
	}
	// Unlike object links, a zero hash is not allowed here, as in file-based.
	guard := s.validationGuard()
	hdrs, err := s.getHeaders(ctx, pathValidation, []entities.Hash{from, to}, false)
	if err != nil {
		return err
	}

	if !hdrs[0].Valid || !hdrs[1].Valid {
		var missing []entities.Hash

		if !hdrs[0].Valid {
			missing = append(missing, from)
		}
		if !hdrs[1].Valid {
			missing = append(missing, to)
		}

		return &remote.ErrObjectLinkValidation{MissingLinks: missing}
	}
	return guard.do(ctx, func(ctx context.Context) error { return s.casdb.AddMapResult(ctx, from, to) })
}

func (s *GCPServer) projectForRefs(ctx context.Context, server string, project string, createIfMissing bool) (int64, error) {
	key := [2]string{server, project}

	s.projectIDsLock.RLock()
	id, ok := s.projectsByName[key]
	s.projectIDsLock.RUnlock()
	if ok {
		return id, nil
	}

	s.projectIDsLock.Lock()
	defer s.projectIDsLock.Unlock()
	id, ok = s.projectsByName[key]
	if ok {
		return id, nil
	}

	var err error
	if createIfMissing {
		id, err = s.casdb.GetOrCreateProject(ctx, server, project)
	} else {
		id, err = s.casdb.GetProjectID(ctx, server, project)
	}

	if err != nil {
		return 0, err
	}

	s.projectsByName[key] = id
	s.projectsByID[id] = key

	return id, nil
}

// GetRefs implements remote.RemoteProvider.
func (s *GCPServer) GetRefs(ctx context.Context, server string, project string, refs []string) ([]remote.Hash, error) {
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return nil, err
	}
	id, err := s.projectForRefs(ctx, server, project, false)
	if errors.Is(err, casdb.ErrNotFound) {
		if err := s.checkServerExists(ctx, server); err != nil {
			return nil, err
		}
		return make([]remote.Hash, len(refs)), nil
	}
	if err != nil {
		return nil, err
	}
	return s.casdb.GetRefs(ctx, id, refs)
}

// checkServerExists returns a not-exist error when no project of server has
// been created, as file-based does for a server it has no refs file for.
func (s *GCPServer) checkServerExists(ctx context.Context, server string) error {
	exists, err := s.casdb.HostExists(ctx, server)
	if err != nil {
		return err
	}
	if !exists {
		return entities.NotExistErrf("server %q not found", server)
	}
	return nil
}

// SearchRefs implements remote.RemoteProvider.
func (s *GCPServer) SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]remote.ProjectRefHash, error) {
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return nil, err
	}
	var projectID *int64
	if project != "" {
		id, err := s.projectForRefs(ctx, server, project, false)
		if errors.Is(err, casdb.ErrNotFound) {
			return nil, s.checkServerExists(ctx, server)
		}
		if err != nil {
			return nil, err
		}
		projectID = &id
	}

	refIDs, err := s.casdb.SearchRefs(ctx, server, projectID, refPrefix, limit)
	if err != nil {
		return nil, err
	}
	if len(refIDs) == 0 {
		return nil, s.checkServerExists(ctx, server)
	}

	s.projectIDsLock.RLock()
	missingsSet := make(map[int64]struct{}, 0)
	for _, r := range refIDs {
		_, ok := s.projectsByID[r.ProjectID]
		if !ok {
			missingsSet[r.ProjectID] = struct{}{}
		}
	}
	s.projectIDsLock.RUnlock()

	if len(missingsSet) > 0 {
		missings := make([]int64, 0, len(missingsSet))
		for id := range missingsSet {
			missings = append(missings, id)
		}

		projects, err := s.casdb.GetProjectsByIDs(ctx, missings)
		if err != nil {
			return nil, err
		}
		s.projectIDsLock.Lock()
		for i, sp := range projects {
			if _, ok := s.projectsByID[missings[i]]; !ok {
				s.projectsByID[missings[i]] = sp
				s.projectsByName[sp] = missings[i]
			}
		}
		s.projectIDsLock.Unlock()
	}

	refs := make([]remote.ProjectRefHash, 0, len(refIDs))
	s.projectIDsLock.RLock()
	defer s.projectIDsLock.RUnlock()
	for _, refID := range refIDs {
		sp := s.projectsByID[refID.ProjectID]
		refs = append(refs, remote.ProjectRefHash{
			Project: sp[1],
			Ref:     refID.Ref,
			Hash:    refID.Hash,
		})
	}

	return refs, nil
}

// PutRefs implements remote.RemoteProvider.
func (s *GCPServer) PutRefs(ctx context.Context, server string, project string, refs []remote.RefHash) error {
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return err
	}
	id, err := s.projectForRefs(ctx, server, project, true)
	if err != nil {
		return err
	}
	links := make([]entities.Hash, len(refs))
	for i, ref := range refs {
		links[i] = ref.Hash
	}
	guard := s.validationGuard()
	if err := s.validateObjectLinks(ctx, links, nil); err != nil {
		return err
	}
	return guard.do(ctx, func(ctx context.Context) error { return s.casdb.AddRefs(ctx, id, refs) })
}

// XchgRef implements remote.RemoteProvider.
func (s *GCPServer) XchgRef(ctx context.Context, server string, project string, ref string, desired remote.Hash, current remote.Hash) error {
	return s.XchgRefs(ctx, server, project, []remote.RefXchg{
		{
			Ref:     ref,
			Current: current,
			Desired: desired,
		},
	})
}

// XchgRefs implements remote.RemoteProvider.
func (s *GCPServer) XchgRefs(ctx context.Context, server string, project string, refs []remote.RefXchg) error {
	if err := s.gcHooks.checkHeartbeat(); err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	id, err := s.projectForRefs(ctx, server, project, true)
	if err != nil {
		return err
	}
	links := make([]entities.Hash, len(refs))
	for i, ref := range refs {
		links[i] = ref.Desired
	}
	guard := s.validationGuard()
	if err := s.validateObjectLinks(ctx, links, nil); err != nil {
		return err
	}
	return guard.do(ctx, func(ctx context.Context) error { return s.casdb.XchgRefs(ctx, id, refs) })
}

// Mark implements remote.RemoteProvider.
func (s *GCPServer) Mark(ctx context.Context, hash remote.Hash, key string, value string) (int64, error) {
	return 0, errors.New("unimplemented")
}

// Version implements remote.RemoteProvider.
func (s *GCPServer) Version(ctx context.Context) (string, error) {
	if version != "" {
		return version, nil
	}
	return servers.ServerVersion, nil
}

// WhoAmI implements remote.RemoteProvider.
func (s *GCPServer) WhoAmI(ctx context.Context) (string, error) {
	return "", errors.New("unimplemented")
}

// Close implements remote.RemoteCloser.
func (s *GCPServer) Close() error {
	s.stopGCHooks()
	err := s.casdb.Close()
	if s.storage != nil {
		err = errors.Join(err, s.storage.Close())
	}
	return err
}

func (s *GCPServer) setMasterDepot(ctx context.Context, bucketName string, clientMetrics bool) error {
	btCli := s.casdb.BTClient()

	var storageOpts []option.ClientOption
	if !clientMetrics {
		storageOpts = append(storageOpts, storage.WithDisabledClientMetrics())
	}
	bucketCli, err := storage.NewGRPCClient(ctx, storageOpts...)
	if err != nil {
		return err
	}
	s.storage = bucketCli

	writeDepots := []depot.Depot{
		depot.NewInlineDepot("inline", 32*1024, true),
		depot.NewBigtableDepot("bigtable", 1*1024*1024, btCli, "chunks"),
		depot.NewBucketDepot("bucket", 10*1024*1024, bucketCli, bucketName),
		depot.NewBucketDepot("bucket", 1000*1024*1024, bucketCli, bucketName),
	}

	s.depot = depot.NewMasterDepot(writeDepots)
	return nil
}

func (s *GCPServer) getHeader(ctx context.Context, hash entities.Hash) (CachedHeader, error) {
	if cached, ok := s.lookupHeader(hash); ok {
		s.touchHit(pathPutObject, hash, cached)
		return cached, nil
	}
	start := cacheNow()
	obj, err := s.casdb.GetHeader(ctx, hash)
	rescued := false
	if err == nil && obj != nil {
		if err = s.gcHooks.checkReadAge(start); err == nil {
			rescued, err = s.rescueCondemned(ctx, pathPutObject, obj)
		}
	}
	if err == casdb.ErrNotFound {
		s.forgetMissing(hash)
		return CachedHeader{}, nil
	}
	if err != nil || obj == nil {
		return CachedHeader{}, err
	}
	cached := s.storeHeader(obj, start, rescued)
	s.touchHit(pathPutObject, hash, cached)
	return cached, nil
}

// With noTouch, getHeaders records no use and rescues nothing: a condemned
// object is answered as missing and not cached, so a later read rescues it.
func (s *GCPServer) getHeaders(ctx context.Context, path rescuePath, hashes []entities.Hash, noTouch bool) ([]CachedHeader, error) {
	result := make([]CachedHeader, len(hashes))
	var misses []entities.Hash
	missesIdx := make(map[entities.Hash][]int)
	s.headersReqCount.Add(int64(len(hashes)))
	missCount := 0
	for i, h := range hashes {
		if cached, ok := s.lookupHeader(h); ok {
			result[i] = cached
			s.headersRespCount.Add(1)
			if !noTouch {
				s.touchHit(path, h, cached)
			}
		} else if m, ok := missesIdx[h]; ok {
			missesIdx[h] = append(m, i)
			missCount++
		} else {
			misses = append(misses, h)
			missesIdx[h] = []int{i}
			missCount++
		}
	}

	if missCount == 0 {
		return result, nil
	}

	s.headersCacheMissCount.Add(int64(missCount))

	start := cacheNow()
	objs, err := s.casdb.GetHeaders(ctx, misses)
	var rescued map[entities.Hash]bool
	if err == nil && s.gcHooks.on {
		if err = s.gcHooks.checkReadAge(start); err == nil && !noTouch {
			objs, rescued, err = s.rescueHeaders(ctx, path, objs)
		}
	}
	if err != nil {
		s.headersErrCount.Add(int64(missCount))
		return nil, err
	}

	foundCount := 0
	for _, o := range objs {
		if noTouch && o.Condemned != nil {
			continue
		}
		cached := s.storeHeader(o, start, rescued[o.Id])
		if !noTouch {
			s.touchHit(path, o.Id, cached)
		}
		for _, i := range missesIdx[o.Id] {
			foundCount++
			result[i] = cached
		}
		delete(missesIdx, o.Id)
	}
	// The keys left do not exist; drop their expired entries.
	for h := range missesIdx {
		s.forgetMissing(h)
	}

	s.headersRespCount.Add(int64(foundCount))
	s.headersMissCount.Add(int64(missCount - foundCount))

	return result, nil
}

// validateObjectLinks reads the unlinked GC edges with the links, so that it
// rescues them as links, but accepts them absent: a client may never upload
// them.
func (s *GCPServer) validateObjectLinks(ctx context.Context, links, unlinked []entities.Hash) error {
	if !s.validateLinks {
		return nil
	}
	nonZeroLinks := links[:0]
	for _, p := range links {
		if !p.IsZero() {
			nonZeroLinks = append(nonZeroLinks, p)
		}
	}
	links = nonZeroLinks

	hashes := links
	if len(unlinked) > 0 {
		hashes = slices.Concat(links, unlinked)
	}
	objs, err := s.getHeaders(ctx, pathValidation, hashes, false)
	if err != nil {
		return err
	}
	var missing []entities.Hash
	for i, o := range objs[:len(links)] {
		if !o.Valid && !links[i].IsZero() {
			missing = append(missing, links[i])
		}
	}
	if len(missing) > 0 {
		return &remote.ErrObjectLinkValidation{MissingLinks: missing}
	}
	return nil
}

// SHA256 implements remote.RemoteProvider.
func (s *GCPServer) SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error) {
	return nil, errors.New("unimplemented")
}
