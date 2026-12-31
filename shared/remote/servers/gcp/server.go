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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/mod/semver"
	"google.golang.org/grpc/metadata"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"

	"github.com/google/abfs/shared/remote/servers/gcp/casdb"
	"github.com/google/abfs/shared/remote/servers/gcp/depot"
	"github.com/google/abfs/shared/store/lrudisk"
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
	// Passing for up to 2^16 unique object types
	Type  uint16
	Valid bool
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
		Size:  hdr.Size,
		Type:  encodeObjectType(hdr.Type),
		Valid: true,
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
	// DefaultLocalCacheMaxBytes is the default volume limit when local disk caching is enabled.
	DefaultLocalCacheMaxBytes = 10 * 1024 * 1024 * 1024 // 10 GiB
	// DefaultLocalCacheMaxObjBytes is the default single-object size limit when links offloading is disabled.
	DefaultLocalCacheMaxObjBytes = 16 * 1024 * 1024 // 16 MiB
	// DefaultLocalCacheShards is the default shard count for the local-disk backing cache.
	DefaultLocalCacheShards   = 16
	cleanupTimeout            = 10 * time.Second
	defaultHeaderFetchTimeout = 60 * time.Second
)

// This is the gcpserver layer version
// The canonical abfs repo has a remote layer with separate versioning
// filled in through the makefile
var version = ""

var _ remote.RemoteCloser = (*GCPServer)(nil)

type headerBatchFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	keys    []entities.Hash
	waiters int
	removed bool

	// Written by runHeaderBatchFlight before close(done).
	results map[entities.Hash]CachedHeader
	err     error
}

type GCPServer struct {
	casdb                  *casdb.CASDB
	depot                  *depot.TieredDepot
	localCache             *lrudisk.Store
	localCacheIncludeTypes map[string]struct{}
	localCacheExcludeTypes map[string]struct{}
	storeLinks             bool
	validateHash           bool
	linksContentThreshold  int64
	eagerWriteChunks       bool
	noHeaderMissCoalescing bool
	headerFetchTimeout     time.Duration

	headers        []*lru.Cache[entities.Hash, CachedHeader]
	content        []*lru.Cache[entities.Hash, *ObjectContent]
	projectIDsLock sync.RWMutex
	projectsByName map[[2]string]int64
	projectsByID   map[int64][2]string

	inflightHeadersMu sync.Mutex
	inflightHeaders   map[entities.Hash]*headerBatchFlight
	// Optional test hook overriding casdb.GetHeaders.
	getHeadersFn func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error)

	headersReqCount       atomic.Int64
	headersRespCount      atomic.Int64
	headersCacheMissCount atomic.Int64
	headersErrCount       atomic.Int64
	headersMissCount      atomic.Int64
}

type NewServerOpts struct {
	ProjectID    string
	InstanceID   string
	DatabaseID   string
	BtInstance   string
	BtAppProfile string
	// BtConnPool sets the Bigtable gRPC connection pool size. A non-positive
	// value uses DefaultBtConnPool.
	BtConnPool            int
	BucketName            string
	MaxCachedHeaders      int
	MaxCachedContents     int
	LinksContentThreshold int64
	// EagerWriteChunks persists incoming PutObject chunks to depot before
	// running object and link validation. When false (default), single-chunk
	// objects (< 1 MiB) are validated before writing to depot.
	EagerWriteChunks bool
	// NoHeaderMissCoalescing disables in-flight coalescing of concurrent
	// getHeaders cache misses. When false (default), concurrent misses for
	// the same keys share a single DB lookup.
	NoHeaderMissCoalescing bool
	// LocalCacheDir enables an optional manifest-backed local-disk LRU backing
	// cache for object content when non-empty.
	LocalCacheDir string
	// LocalCacheMaxBytes is the maximum byte volume of the local backing cache.
	// When LocalCacheDir is set, a non-positive value uses DefaultLocalCacheMaxBytes.
	LocalCacheMaxBytes int64
	// LocalCacheMaxObjBytes caps the maximum size of a single cached object.
	// A non-positive value selects a default derived from LinksContentThreshold
	// (or DefaultLocalCacheMaxObjBytes if links offloading is disabled).
	LocalCacheMaxObjBytes int64
	// LocalCacheShards is the number of independent lrudisk shards (power of 2
	// in [1, 256]). A non-positive value uses DefaultLocalCacheShards.
	LocalCacheShards int
	// LocalCacheIncludeTypes restricts local-disk caching to only the listed
	// object types (e.g., "tree", "commit", "blob"). Empty means all types.
	LocalCacheIncludeTypes []string
	// LocalCacheExcludeTypes excludes the listed object types from local-disk
	// caching. When both include and exclude are set, exclude takes precedence.
	LocalCacheExcludeTypes []string
}

func New(ctx context.Context, opts *NewServerOpts) (*GCPServer, error) {
	spannerDB := fmt.Sprintf("projects/%s/instances/%s/databases/%s", opts.ProjectID, opts.InstanceID, opts.DatabaseID)

	btConnPool := opts.BtConnPool
	if btConnPool <= 0 {
		btConnPool = DefaultBtConnPool
	}
	cas, err := casdb.New(ctx, spannerDB, opts.ProjectID, opts.BtInstance, opts.BtAppProfile, btConnPool)
	if err != nil {
		return nil, err
	}
	maxCachedHeaders := opts.MaxCachedHeaders
	if maxCachedHeaders == 0 {
		maxCachedHeaders = DefaultMaxCachedHeaders
	}
	maxCachedContents := opts.MaxCachedContents
	if maxCachedContents == 0 {
		maxCachedContents = DefaultMaxCachedContents
	}
	linksThreshold := opts.LinksContentThreshold
	if linksThreshold == 0 {
		linksThreshold = DefaultLinksContentThreshold
	}
	s := &GCPServer{
		headers:                make([]*lru.Cache[entities.Hash, CachedHeader], 256),
		content:                make([]*lru.Cache[entities.Hash, *ObjectContent], 256),
		localCacheIncludeTypes: normalizeObjectTypeSet(opts.LocalCacheIncludeTypes),
		localCacheExcludeTypes: normalizeObjectTypeSet(opts.LocalCacheExcludeTypes),
		projectsByName:         make(map[[2]string]int64),
		projectsByID:           make(map[int64][2]string),
		storeLinks:             false,
		validateHash:           true,
		linksContentThreshold:  linksThreshold,
		eagerWriteChunks:       opts.EagerWriteChunks,
		noHeaderMissCoalescing: opts.NoHeaderMissCoalescing,
		casdb:                  cas,
	}
	for i := range s.headers {
		s.headers[i], err = lru.New[entities.Hash, CachedHeader](maxCachedHeaders / 256)
		if err != nil {
			return nil, err
		}
	}
	for i := range s.content {
		s.content[i], err = lru.New[entities.Hash, *ObjectContent](maxCachedContents / 256)
		if err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	if opts.LocalCacheDir != "" {
		maxBytes := opts.LocalCacheMaxBytes
		if maxBytes <= 0 {
			maxBytes = DefaultLocalCacheMaxBytes
		}
		maxObjBytes := opts.LocalCacheMaxObjBytes
		if maxObjBytes <= 0 {
			if linksThreshold > 0 {
				// Allow modest overhead above linksThreshold for zstd framing on incompressible payloads.
				maxObjBytes = linksThreshold + linksThreshold/10 + 4096
			} else {
				maxObjBytes = DefaultLocalCacheMaxObjBytes
			}
		}
		if maxObjBytes > maxBytes {
			maxObjBytes = maxBytes
		}
		shards := opts.LocalCacheShards
		if shards <= 0 {
			shards = DefaultLocalCacheShards
		}
		lc, err := lrudisk.New(lrudisk.Options{
			Dir:            opts.LocalCacheDir,
			MaxBytes:       maxBytes,
			MaxObjectBytes: maxObjBytes,
			Shards:         shards,
		})
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("failed to initialize local object cache: %w", err)
		}
		s.localCache = lc
	}
	if err := s.setTieredDepot(ctx, opts.BucketName); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *GCPServer) SetLinksContentThreshold(threshold int64) {
	s.linksContentThreshold = threshold
}

// SetLocalCache configures or replaces the optional local-disk LRU backing cache.
func (s *GCPServer) SetLocalCache(cache *lrudisk.Store) {
	s.localCache = cache
}

// SetLocalCacheTypeFilter configures optional include and exclude object type
// filters for the local-disk backing cache. Empty includeTypes allows all types;
// excludeTypes always takes precedence over includeTypes.
func (s *GCPServer) SetLocalCacheTypeFilter(includeTypes, excludeTypes []string) {
	s.localCacheIncludeTypes = normalizeObjectTypeSet(includeTypes)
	s.localCacheExcludeTypes = normalizeObjectTypeSet(excludeTypes)
}

func normalizeObjectTypeSet(types []string) map[string]struct{} {
	if len(types) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(types))
	for _, t := range types {
		t = strings.TrimSpace(t)
		if t != "" {
			set[t] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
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
	var localCacheStats *lrudisk.Stats
	if s.localCache != nil {
		stats := s.localCache.Stats()
		localCacheStats = &stats
	}
	err := json.NewEncoder(w).Encode(struct {
		CachedHeaders         int64
		CachedContent         int64
		HeadersReqCount       int64
		HeadersRespCount      int64
		HeadersCacheMissCount int64
		HeadersErrCount       int64
		HeadersMissCount      int64
		LocalCache            *lrudisk.Stats `json:",omitempty"`
	}{
		lenCaches(s.headers),
		lenCaches(s.content),
		s.headersReqCount.Load(),
		s.headersRespCount.Load(),
		s.headersCacheMissCount.Load(),
		s.headersErrCount.Load(),
		s.headersMissCount.Load(),
		localCacheStats,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// Headers implements remote.RemoteProvider.
func (s *GCPServer) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	headers, err := s.getHeaders(ctx, keys)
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
	return result, nil
}

func (s *GCPServer) supportsLinksContent(ctx context.Context) bool {
	if s.linksContentThreshold == 0 {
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
	shard := key[0]
	cachedHdr, hdrOk := s.headers[shard].Get(key)
	content, contentOk := s.content[shard].Get(key)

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
		s.content[shard].PeekOrAdd(key, content)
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
		s.content[shard].PeekOrAdd(key, content)
		return cachedHdr, content, nil
	}
}

func (s *GCPServer) isObjectTypeCacheable(objType string) bool {
	if len(s.localCacheIncludeTypes) > 0 {
		if _, ok := s.localCacheIncludeTypes[objType]; !ok {
			return false
		}
	}
	if len(s.localCacheExcludeTypes) > 0 {
		if _, excluded := s.localCacheExcludeTypes[objType]; excluded {
			return false
		}
	}
	return true
}

func (s *GCPServer) shouldCacheObject(rawSize int64, objType string, encoding string) bool {
	if s.localCache == nil || encoding == remote.EncodingLinks {
		return false
	}
	if s.linksContentThreshold > 0 && rawSize > s.linksContentThreshold {
		return false
	}
	return s.isObjectTypeCacheable(objType)
}

type cachingReadCloser struct {
	r      io.ReadCloser
	pp     *lrudisk.PendingPut
	eof    bool
	hadErr bool
}

func newCachingReadCloser(r io.ReadCloser, pp *lrudisk.PendingPut) io.ReadCloser {
	return &cachingReadCloser{
		r:  r,
		pp: pp,
	}
}

func (c *cachingReadCloser) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.pp != nil {
		_, _ = c.pp.Write(p[:n])
	}
	if err == io.EOF {
		c.eof = true
	} else if err != nil {
		c.hadErr = true
		if c.pp != nil {
			c.pp.Abort()
			c.pp = nil
		}
	}
	return n, err
}

func (c *cachingReadCloser) Close() error {
	err := c.r.Close()
	if c.pp != nil {
		if c.eof && !c.hadErr && err == nil {
			c.pp.Commit()
		} else {
			c.pp.Abort()
		}
		c.pp = nil
	}
	return err
}

// GetObject implements remote.RemoteProvider.
func (s *GCPServer) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	if s.localCache != nil {
		skipLocalCache := false
		if cachedHdr, ok := s.headers[key[0]].Get(key); ok && cachedHdr.Valid {
			if s.linksContentThreshold > 0 && s.supportsLinksContent(ctx) && cachedHdr.Size > s.linksContentThreshold {
				skipLocalCache = true
			}
			if !skipLocalCache && !s.isObjectTypeCacheable(cachedHdr.TypeString()) {
				skipLocalCache = true
			}
		}
		if !skipLocalCache {
			if r, enc, err := s.localCache.Open(key); err == nil {
				return remote.NewContentReader(r, enc), nil
			}
		}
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
				return remote.NewContentReader(io.NopCloser(bytes.NewReader(linksJSON)), remote.EncodingLinks), nil
			}
		}
	}

	r, err := s.depot.Load(ctx, content.Content)
	if err != nil {
		return nil, err
	}

	if s.shouldCacheObject(header.Size, header.TypeString(), content.Encoding) {
		if pp, ok := s.localCache.StartAsyncPut(key, content.Encoding); ok {
			r = newCachingReadCloser(r, pp)
		}
	}

	return remote.NewContentReader(r, content.Encoding), nil
}

// PutObject implements remote.RemoteProvider.
func (s *GCPServer) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) (retErr error) {
	defer entities.CloseErrCheck(reader, &retErr)

	existingHdr, err := s.getHeader(ctx, key)
	if err != nil || existingHdr.Valid {
		return err
	}

	validator, err := remote.NewValidator(key, reader.Encoding(), remote.ValidateHashOpt(s.validateHash), remote.ExtractLinksOpt(true))
	if err != nil {
		return err
	}
	defer func() { _ = validator.Close() }()

	validated := false
	validate := func(vCtx context.Context) error {
		if validated {
			return nil
		}
		validated = true
		if err := validator.Close(); err != nil {
			return err
		}
		if links := validator.Links(); len(links) > 0 {
			return s.validateObjectLinks(vCtx, links)
		}
		return nil
	}

	origReader := io.TeeReader(reader, validator)
	var pendingPut *lrudisk.PendingPut
	if s.localCache != nil && reader.Encoding() != remote.EncodingLinks {
		if pp, ok := s.localCache.StartAsyncPut(key, reader.Encoding()); ok {
			pendingPut = pp
			defer pendingPut.Abort()
			origReader = io.TeeReader(origReader, pendingPut)
		}
	}

	namePrefix := fmt.Sprintf("%s-%s", key, uuid.New().String())
	var beforeWrite func(context.Context) error
	if !s.eagerWriteChunks {
		beforeWrite = validate
	}
	content, err := s.depot.StoreValidated(ctx, namePrefix, origReader, beforeWrite)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			// Note: there is a tiny window where AddObject could commit on the
			// server while returning a client-side context error, causing this
			// cleanup to remove the committed chunk.
			go func() {
				start := time.Now()
				cleanupCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
				defer cancel()
				if err := s.depot.Remove(cleanupCtx, content); err != nil {
					log.Printf("Failed to remove content of failed PutObject (%s): %v", key, err)
				} else {
					log.Printf("Removed content of failed PutObject (%s) in %s", key, time.Since(start))
				}
			}()
		}
	}()

	if err := validate(ctx); err != nil {
		return err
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

	err = s.casdb.AddObject(ctx, header, objContent)
	if err == nil {
		s.headers[key[0]].PeekOrAdd(key, newCachedHeader(header))
		s.content[key[0]].PeekOrAdd(key, objContent)
		if pendingPut != nil && s.shouldCacheObject(header.Size, header.Type, reader.Encoding()) {
			pendingPut.Commit()
		}
	}

	return err
}

// MapResults implements remote.RemoteProvider.
func (s *GCPServer) MapResults(ctx context.Context, from remote.Hash) ([]remote.Hash, error) {
	return s.casdb.MapResults(ctx, from)
}

// AddMapResult implements remote.RemoteProvider.
func (s *GCPServer) AddMapResult(ctx context.Context, from remote.Hash, to remote.Hash) error {
	hdrs, err := s.getHeaders(ctx, []entities.Hash{from, to})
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
	return s.casdb.AddMapResult(ctx, from, to)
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
	id, err := s.projectForRefs(ctx, server, project, false)
	if errors.Is(err, casdb.ErrNotFound) {
		return nil, entities.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return s.casdb.GetRefs(ctx, id, refs)
}

// SearchRefs implements remote.RemoteProvider.
func (s *GCPServer) SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]remote.ProjectRefHash, error) {
	var projectID *int64
	if project != "" {
		id, err := s.projectForRefs(ctx, server, project, false)
		if err != nil {
			return nil, err
		}
		projectID = &id
	}

	refIDs, err := s.casdb.SearchRefs(ctx, projectID, refPrefix, limit)
	if err != nil {
		return nil, err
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
	for _, refID := range refIDs {
		sp := s.projectsByID[refID.ProjectID]
		if sp[0] != server {
			continue
		}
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
	id, err := s.projectForRefs(ctx, server, project, true)
	if err != nil {
		return err
	}
	links := make([]entities.Hash, len(refs))
	for i, ref := range refs {
		links[i] = ref.Hash
	}
	if err := s.validateObjectLinks(ctx, links); err != nil {
		return err
	}
	return s.casdb.AddRefs(ctx, id, refs)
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
	if err := s.validateObjectLinks(ctx, links); err != nil {
		return err
	}
	return s.casdb.XchgRefs(ctx, id, refs)
}

// SHA256 implements remote.RemoteProvider.
func (s *GCPServer) SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error) {
	return nil, errors.New("unimplemented")
}

// DeepTree implements remote.RemoteProvider. On-demand DeepTree generation is
// provided by wrapping GCPServer with servers.NewDeepTreeServer.
func (s *GCPServer) DeepTree(ctx context.Context, tree remote.Hash) (remote.Hash, error) {
	return entities.ZeroHash, fmt.Errorf("%w: DeepTree requires DeepTreeServer wrapper", remote.ErrUnimplemented)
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
	var errs []error
	if s.localCache != nil {
		errs = append(errs, s.localCache.Close())
	}
	if s.casdb != nil {
		errs = append(errs, s.casdb.Close())
	}
	return errors.Join(errs...)
}

func (s *GCPServer) setTieredDepot(ctx context.Context, bucketName string) error {
	btCli := s.casdb.BTClient()

	bucketCli, err := storage.NewGRPCClient(ctx)
	if err != nil {
		return err
	}

	writeDepots := []depot.Depot{
		depot.NewInlineDepot("inline", 32*1024, true),
		depot.NewBigtableDepot("bigtable", 1*1024*1024, btCli, "chunks"),
		depot.NewBucketDepot("bucket", 10*1024*1024, bucketCli, bucketName),
		depot.NewBucketDepot("bucket", 1000*1024*1024, bucketCli, bucketName),
	}

	s.depot = depot.NewTieredDepot(writeDepots)
	return nil
}

func (s *GCPServer) getHeader(ctx context.Context, hash entities.Hash) (CachedHeader, error) {
	if cached, ok := s.headers[hash[0]].Get(hash); ok {
		return cached, nil
	}
	obj, err := s.casdb.GetHeader(ctx, hash)
	if err == casdb.ErrNotFound {
		return CachedHeader{}, nil
	}
	if err != nil || obj == nil {
		return CachedHeader{}, err
	}
	cached := newCachedHeader(obj)
	s.headers[hash[0]].PeekOrAdd(hash, cached)
	return cached, nil
}

func (s *GCPServer) fetchHeadersFromDB(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
	if s.getHeadersFn != nil {
		return s.getHeadersFn(ctx, hashes)
	}
	return s.casdb.GetHeaders(ctx, hashes)
}

func (s *GCPServer) removeInflightLocked(batch *headerBatchFlight) {
	if batch.removed {
		return
	}
	batch.removed = true
	for _, h := range batch.keys {
		if s.inflightHeaders[h] == batch {
			delete(s.inflightHeaders, h)
		}
	}
}

func (s *GCPServer) runHeaderBatchFlight(ctx context.Context, batch *headerBatchFlight) {
	defer func() {
		if r := recover(); r != nil {
			batch.err = fmt.Errorf("panic fetching headers: %v", r)
		}
		s.inflightHeadersMu.Lock()
		s.removeInflightLocked(batch)
		s.inflightHeadersMu.Unlock()
		close(batch.done)
		batch.cancel()
	}()

	objs, err := s.fetchHeadersFromDB(ctx, batch.keys)
	if err != nil {
		batch.err = err
		return
	}
	if len(objs) > 0 {
		batch.results = make(map[entities.Hash]CachedHeader, len(objs))
		for _, o := range objs {
			cached := newCachedHeader(o)
			s.headers[o.Id[0]].PeekOrAdd(o.Id, cached)
			batch.results[o.Id] = cached
		}
	}
}

func (s *GCPServer) getHeaders(ctx context.Context, hashes []entities.Hash) ([]CachedHeader, error) {
	result := make([]CachedHeader, len(hashes))
	var misses []entities.Hash
	var missesIdx map[entities.Hash][]int
	s.headersReqCount.Add(int64(len(hashes)))
	missCount := 0
	for i, h := range hashes {
		if cached, ok := s.headers[h[0]].Get(h); ok {
			result[i] = cached
			s.headersRespCount.Add(1)
		} else {
			if missesIdx == nil {
				missesIdx = make(map[entities.Hash][]int)
			}
			if m, ok := missesIdx[h]; ok {
				missesIdx[h] = append(m, i)
			} else {
				misses = append(misses, h)
				missesIdx[h] = []int{i}
			}
			missCount++
		}
	}

	if missCount == 0 {
		return result, nil
	}

	s.headersCacheMissCount.Add(int64(missCount))

	var foundCount int
	var err error
	if s.noHeaderMissCoalescing {
		foundCount, err = s.fetchMissingHeadersDirect(ctx, result, misses, missesIdx)
	} else {
		foundCount, err = s.fetchMissingHeaders(ctx, result, misses, missesIdx)
	}
	if err != nil {
		s.headersErrCount.Add(int64(missCount))
		return nil, err
	}

	s.headersRespCount.Add(int64(foundCount))
	s.headersMissCount.Add(int64(missCount - foundCount))

	return result, nil
}

func (s *GCPServer) fetchMissingHeadersDirect(ctx context.Context, result []CachedHeader, misses []entities.Hash, missesIdx map[entities.Hash][]int) (int, error) {
	objs, err := s.fetchHeadersFromDB(ctx, misses)
	if err != nil {
		return 0, err
	}
	foundCount := 0
	for _, o := range objs {
		cached := newCachedHeader(o)
		s.headers[o.Id[0]].PeekOrAdd(o.Id, cached)
		foundCount += applyCachedHeader(result, missesIdx[o.Id], cached)
	}
	return foundCount, nil
}

type headerWaitKey struct {
	hash  entities.Hash
	batch *headerBatchFlight
}

type headerFetchPlan struct {
	ownBatch        *headerBatchFlight
	ownFetchCtx     context.Context
	waitKeys        []headerWaitKey
	attachedBatches []*headerBatchFlight
	foundCount      int
}

func applyCachedHeader(result []CachedHeader, idxs []int, cached CachedHeader) int {
	for _, idx := range idxs {
		result[idx] = cached
	}
	return len(idxs)
}

func waitHeaderBatchFlight(ctx context.Context, batch *headerBatchFlight) error {
	select {
	case <-batch.done:
		return batch.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *GCPServer) releaseInflightBatchLocked(batch *headerBatchFlight) {
	batch.waiters--
	if batch.waiters == 0 {
		s.removeInflightLocked(batch)
		batch.cancel()
	}
}

// releaseInflightHeaderBatches decrements waiter refcounts on exit and cancels
// any batch whose last waiter leaves so disconnected clients do not keep
// orphaned Bigtable reads running while preserving active lookups for other
// waiters.
func (s *GCPServer) releaseInflightHeaderBatches(ownBatch *headerBatchFlight, attachedBatches []*headerBatchFlight) {
	s.inflightHeadersMu.Lock()
	defer s.inflightHeadersMu.Unlock()
	if ownBatch != nil {
		s.releaseInflightBatchLocked(ownBatch)
	}
	for _, batch := range attachedBatches {
		s.releaseInflightBatchLocked(batch)
	}
}

// claimInflightHeaderBatches partitions cache-missing hashes under
// inflightHeadersMu into: (1) late cache hits written straight to result,
// (2) keys already being fetched by existing in-flight batches (attaching as a
// waiter), and (3) unclaimed keys registered under a new ownBatch.
func (s *GCPServer) claimInflightHeaderBatches(ctx context.Context, result []CachedHeader, misses []entities.Hash, missesIdx map[entities.Hash][]int) headerFetchPlan {
	var plan headerFetchPlan
	var ownKeys []entities.Hash
	var seenBatch map[*headerBatchFlight]struct{}

	s.inflightHeadersMu.Lock()
	defer s.inflightHeadersMu.Unlock()

	if s.inflightHeaders == nil {
		s.inflightHeaders = make(map[entities.Hash]*headerBatchFlight)
	}
	allOwn := true
	splitOwn := func(i int) {
		if allOwn {
			allOwn = false
			if i > 0 {
				ownKeys = append(ownKeys, misses[:i]...)
			}
		}
	}
	for i, h := range misses {
		if cached, ok := s.headers[h[0]].Get(h); ok {
			splitOwn(i)
			plan.foundCount += applyCachedHeader(result, missesIdx[h], cached)
			continue
		}
		if batch, ok := s.inflightHeaders[h]; ok {
			splitOwn(i)
			plan.waitKeys = append(plan.waitKeys, headerWaitKey{hash: h, batch: batch})
			if seenBatch == nil {
				seenBatch = make(map[*headerBatchFlight]struct{})
			}
			if _, seen := seenBatch[batch]; !seen {
				seenBatch[batch] = struct{}{}
				batch.waiters++
				plan.attachedBatches = append(plan.attachedBatches, batch)
			}
		} else if !allOwn {
			ownKeys = append(ownKeys, h)
		}
	}
	if allOwn {
		ownKeys = misses
	}
	if len(ownKeys) > 0 {
		timeout := s.headerFetchTimeout
		if timeout <= 0 {
			timeout = defaultHeaderFetchTimeout
		}
		var cancel context.CancelFunc
		plan.ownFetchCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), timeout)
		plan.ownBatch = &headerBatchFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			keys:    ownKeys,
			waiters: 1,
		}
		for _, h := range ownKeys {
			s.inflightHeaders[h] = plan.ownBatch
		}
	}
	return plan
}

// fetchMissingHeaders resolves cache-missing header hashes by coalescing
// concurrent lookups for the same keys in flight without caching negative
// results after a lookup completes.
//
// Each in-flight request registers only its unclaimed misses in inflightHeaders
// under a single headerBatchFlight, while inflightHeadersMu is held only for
// map bookkeeping (never across Bigtable I/O):
//   - No overlap: Request A ({H1..H100}) and Request B ({H101..H200}) each
//     start their own batch and query Bigtable concurrently.
//   - Partial overlap: while Request A ({H1..H100}) is in flight, Request B
//     ({H99..H200}) attaches to A's batch for {H99, H100} and starts a
//     concurrent batch only for {H101..H200}, then stitches results from both.
//   - Cancellation: waiters are refcounted per batch so A canceling does not
//     abort B's wait, while all waiters leaving immediately cancels the shared
//     Bigtable fetch.
func (s *GCPServer) fetchMissingHeaders(ctx context.Context, result []CachedHeader, misses []entities.Hash, missesIdx map[entities.Hash][]int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	plan := s.claimInflightHeaderBatches(ctx, result, misses, missesIdx)
	if plan.ownBatch == nil && len(plan.attachedBatches) == 0 {
		return plan.foundCount, nil
	}
	defer s.releaseInflightHeaderBatches(plan.ownBatch, plan.attachedBatches)

	if plan.ownBatch != nil {
		go s.runHeaderBatchFlight(plan.ownFetchCtx, plan.ownBatch)
		if err := waitHeaderBatchFlight(ctx, plan.ownBatch); err != nil {
			return 0, err
		}
	}
	for _, batch := range plan.attachedBatches {
		if err := waitHeaderBatchFlight(ctx, batch); err != nil {
			return 0, err
		}
	}

	foundCount := plan.foundCount
	if plan.ownBatch != nil && len(plan.ownBatch.results) > 0 {
		for _, h := range plan.ownBatch.keys {
			if cached, ok := plan.ownBatch.results[h]; ok {
				foundCount += applyCachedHeader(result, missesIdx[h], cached)
			}
		}
	}
	for _, wk := range plan.waitKeys {
		if cached, ok := wk.batch.results[wk.hash]; ok {
			foundCount += applyCachedHeader(result, missesIdx[wk.hash], cached)
		}
	}

	return foundCount, nil
}

func (s *GCPServer) validateObjectLinks(ctx context.Context, links []entities.Hash) error {
	nonZeroLinks := links[:0]
	for _, p := range links {
		if !p.IsZero() {
			nonZeroLinks = append(nonZeroLinks, p)
		}
	}
	links = nonZeroLinks

	objs, err := s.getHeaders(ctx, links)
	if err != nil {
		return err
	}
	var missing []entities.Hash
	for i, o := range objs {
		if !o.Valid && !links[i].IsZero() {
			missing = append(missing, links[i])
		}
	}
	if len(missing) > 0 {
		return &remote.ErrObjectLinkValidation{MissingLinks: missing}
	}
	return nil
}
