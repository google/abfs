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
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/bttest"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/casdb"
	"github.com/google/abfs/shared/remote/servers/gcp/depot"
	"github.com/google/abfs/shared/store/lrudisk"
)

type fakeURLDepot struct {
	depot.Depot
	urls map[string]string
}

func newFakeURLDepot(inner depot.Depot) *fakeURLDepot {
	return &fakeURLDepot{
		Depot: inner,
		urls:  make(map[string]string),
	}
}

func (f *fakeURLDepot) Name() string { return "fake-url" }

func (f *fakeURLDepot) Store(ctx context.Context, name string, r io.Reader) (depot.Chunk, error) {
	chunk, err := f.Depot.Store(ctx, name, r)
	chunk.Depot = "fake-url"
	f.urls[chunk.ID] = "https://fake.storage/blob/" + chunk.ID
	return chunk, err
}

func (f *fakeURLDepot) LinkedContent(ctx context.Context, s depot.Chunk) (remote.ContentLink, error) {
	url, ok := f.urls[s.ID]
	if !ok {
		return remote.ContentLink{}, errors.New("not found")
	}
	return remote.ContentLink{
		LinkType: remote.LinkTypeURL,
		Size:     uint64(s.Size),
		Content:  url,
	}, nil
}

func createTestServer(t *testing.T, tiered *depot.TieredDepot) *GCPServer {
	s := &GCPServer{
		headers:      make([]*lru.Cache[entities.Hash, CachedHeader], 256),
		content:      make([]*lru.Cache[entities.Hash, *ObjectContent], 256),
		depot:        tiered,
		storeLinks:   false,
		validateHash: true,
	}
	for i := range s.headers {
		var err error
		s.headers[i], err = lru.New[entities.Hash, CachedHeader](100)
		require.NoError(t, err)
		s.content[i], err = lru.New[entities.Hash, *ObjectContent](100)
		require.NoError(t, err)
	}
	return s
}

func TestGetObjectLinkedContentThresholdAndFallback(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.17"))

	mem := depot.NewMemoryDepot("mem", 1000000)
	fake := newFakeURLDepot(mem)
	tiered := depot.NewTieredDepot([]depot.Depot{fake})

	s := createTestServer(t, tiered)
	s.SetLinksContentThreshold(100)

	// Store a chunk in the fake depot
	contentStr := "this is some data longer than 20 bytes for testing"
	chunks, err := tiered.StoreChunks(ctx, "test-obj-uuid", strings.NewReader(contentStr))
	require.NoError(t, err)
	chunksJSON, err := json.Marshal(chunks)
	require.NoError(t, err)

	hash := entities.Hash{1, 2, 3, 4}

	// 1. Small object (size <= threshold): should return regular stream, not links
	s.headers[hash[0]].Add(hash, newCachedHeader(&ObjectHeader{Id: hash, Size: 50, Type: "BLOB"}))
	s.content[hash[0]].Add(hash, &ObjectContent{Encoding: "raw", Content: string(chunksJSON)})

	r, err := s.GetObject(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, "raw", r.Encoding())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, contentStr, string(data))
	require.NoError(t, r.Close())

	// 2. Large object (size > threshold): should return remote.EncodingLinks containing JSON LinksContent
	s.headers[hash[0]].Add(hash, newCachedHeader(&ObjectHeader{Id: hash, Size: 200, Type: "BLOB"}))

	r, err = s.GetObject(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, remote.EncodingLinks, r.Encoding())
	linksData, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())

	var linksContent remote.LinksContent
	err = json.Unmarshal(linksData, &linksContent)
	require.NoError(t, err)
	assert.Equal(t, "raw", linksContent.Encoding)
	require.Len(t, linksContent.Links, 1)
	assert.Equal(t, remote.LinkTypeURL, linksContent.Links[0].LinkType)
	assert.True(t, strings.HasPrefix(linksContent.Links[0].Content, "https://fake.storage/blob/"))
}

type noLinksDepot struct {
	depot.Depot
}

func (n *noLinksDepot) LinkedContent(ctx context.Context, s depot.Chunk) (remote.ContentLink, error) {
	return remote.ContentLink{}, depot.ErrNoLinkedContent
}

func TestGetObjectLinkedContentFallbackWhenUnsupported(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.17"))

	mem := depot.NewMemoryDepot("mem", 1000000)
	noLink := &noLinksDepot{Depot: mem}
	tiered := depot.NewTieredDepot([]depot.Depot{noLink})

	s := createTestServer(t, tiered)
	s.SetLinksContentThreshold(100)

	contentStr := "some data in memory depot without linked content support"
	chunks, err := tiered.StoreChunks(ctx, "test-obj-uuid", strings.NewReader(contentStr))
	require.NoError(t, err)
	chunksJSON, err := json.Marshal(chunks)
	require.NoError(t, err)

	hash := entities.Hash{5, 6, 7, 8}
	s.headers[hash[0]].Add(hash, newCachedHeader(&ObjectHeader{Id: hash, Size: 500, Type: "BLOB"}))
	s.content[hash[0]].Add(hash, &ObjectContent{Encoding: "zstd", Content: string(chunksJSON)})

	// Even though Size (500) > threshold (100), because depot doesn't support LinkedContent,
	// GetObject cleanly falls back to normal streaming with original encoding "zstd".
	r, err := s.GetObject(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, "zstd", r.Encoding())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, contentStr, string(data))
	require.NoError(t, r.Close())
}

func TestSupportsLinksContentVersionCheck(t *testing.T) {
	s := &GCPServer{}
	s.SetLinksContentThreshold(100)

	// No metadata in context -> false
	assert.False(t, s.supportsLinksContent(context.Background()))

	// client-version <= 0.1.3 -> false
	ctxOld := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.2"))
	assert.False(t, s.supportsLinksContent(ctxOld))

	ctx16 := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.3"))
	assert.True(t, s.supportsLinksContent(ctx16))

	// client-version > 0.1.3 -> true (Incoming)
	ctxNew := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.4"))
	assert.True(t, s.supportsLinksContent(ctxNew))

	// client-version > 0.1.3 -> true (Outgoing fallback)
	ctxOut := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("client-version", "0.1.5"))
	assert.True(t, s.supportsLinksContent(ctxOut))

	// client-version with leading v -> true
	ctxV := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "v0.1.5"))
	assert.True(t, s.supportsLinksContent(ctxV))

	// mixed-case Client-Version -> true
	ctxUpper := metadata.NewIncomingContext(context.Background(), metadata.Pairs("Client-Version", "0.1.6"))
	assert.True(t, s.supportsLinksContent(ctxUpper))
}

func TestCachedHeaderSizeAndRoundTrip(t *testing.T) {
	assert.Equal(t, uintptr(16), unsafe.Sizeof(CachedHeader{}))
	assert.False(t, CachedHeader{}.Valid)

	types := []string{
		string(entities.ObjectTypeBlob),
		string(gitobjects.ObjectTypeDir),
		string(gitobjects.ObjectTypeCommit),
		string(gitobjects.ObjectTypeTag),
		string(gitobjects.ObjectTypeSymRef),
		string(gitobjects.ObjectTypeDeepTree),
		string(objects.ObjectTypeDeepTreeRequest),
		"BLOB",
		"custom-future-type",
		"",
	}

	hash := entities.Hash{9, 8, 7, 6}
	for i, objType := range types {
		orig := &ObjectHeader{
			Id:   hash,
			Size: int64(1024 * (i + 1)),
			Type: objType,
		}
		cached := newCachedHeader(orig)
		assert.True(t, cached.Valid)
		assert.Equal(t, objType, cached.TypeString())
		restored := cached.ObjectHeader(hash)
		assert.Equal(t, orig, restored)
	}
}

func TestCachedHeaderLRUHeapSavings(t *testing.T) {
	const numHeaders = 1_000_000

	measurePointerCache := func() (uint64, uint64) {
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		shards := make([]*lru.Cache[entities.Hash, *ObjectHeader], 256)
		for i := range shards {
			var err error
			shards[i], err = lru.New[entities.Hash, *ObjectHeader](numHeaders/256 + 16)
			require.NoError(t, err)
		}
		for i := 0; i < numHeaders; i++ {
			var h entities.Hash
			h[0] = byte(i & 0xff)
			binary.LittleEndian.PutUint64(h[1:9], uint64(i))
			shards[h[0]].Add(h, &ObjectHeader{
				Id:   h,
				Size: int64(i),
				Type: string(entities.ObjectTypeBlob),
			})
		}

		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(shards)
		return after.HeapAlloc - before.HeapAlloc, after.HeapObjects - before.HeapObjects
	}

	measureValueCache := func() (uint64, uint64) {
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		shards := make([]*lru.Cache[entities.Hash, CachedHeader], 256)
		for i := range shards {
			var err error
			shards[i], err = lru.New[entities.Hash, CachedHeader](numHeaders/256 + 16)
			require.NoError(t, err)
		}
		for i := 0; i < numHeaders; i++ {
			var h entities.Hash
			h[0] = byte(i & 0xff)
			binary.LittleEndian.PutUint64(h[1:9], uint64(i))
			shards[h[0]].Add(h, newCachedHeader(&ObjectHeader{
				Id:   h,
				Size: int64(i),
				Type: string(entities.ObjectTypeBlob),
			}))
		}

		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(shards)
		return after.HeapAlloc - before.HeapAlloc, after.HeapObjects - before.HeapObjects
	}

	beforeBytes, beforeObjects := measurePointerCache()
	afterBytes, afterObjects := measureValueCache()

	savedBytes := int64(beforeBytes) - int64(afterBytes)
	savedObjects := int64(beforeObjects) - int64(afterObjects)
	projectedGiBAt100M := float64(savedBytes) * 100.0 / (1024 * 1024 * 1024)

	t.Logf("Before (lru.Cache[Hash, *ObjectHeader]): %.2f MiB retained (%d heap objects) for %d headers",
		float64(beforeBytes)/(1024*1024), beforeObjects, numHeaders)
	t.Logf("After  (lru.Cache[Hash, CachedHeader]):  %.2f MiB retained (%d heap objects) for %d headers",
		float64(afterBytes)/(1024*1024), afterObjects, numHeaders)
	t.Logf("Saved per 1M headers:                    %.2f MiB (%d fewer heap objects; %.2f GiB projected at 100M cached headers)",
		float64(savedBytes)/(1024*1024), savedObjects, projectedGiBAt100M)

	// Each *ObjectHeader is 48 bytes on the heap (45.78 MiB per 1M entries), while
	// CachedHeader (16B) fits inside the existing 8B of unused allocator padding in lru.Entry (96B size class).
	assert.GreaterOrEqual(t, savedBytes, int64(40*1024*1024), "expected at least 40 MiB saved per 1M cached headers")
	assert.GreaterOrEqual(t, savedObjects, int64(numHeaders-1000), "expected ~1M fewer heap objects per 1M cached headers")
}

func TestHeadersCacheHitZeroObjectHeaderAllocs(t *testing.T) {
	mem := depot.NewMemoryDepot("mem", 1000000)
	tiered := depot.NewTieredDepot([]depot.Depot{mem})
	s := createTestServer(t, tiered)

	ctx := context.Background()
	keys := make([]entities.Hash, 32)
	for i := range keys {
		keys[i][0] = byte(i)
		keys[i][1] = 42
		s.headers[keys[i][0]].Add(keys[i], newCachedHeader(&ObjectHeader{
			Id:   keys[i],
			Size: int64(100 + i),
			Type: string(entities.ObjectTypeBlob),
		}))
	}

	// Single getHeader lookup on a cache hit returns CachedHeader by value with 0 heap allocations.
	singleAllocs := testing.AllocsPerRun(100, func() {
		hdr, err := s.getHeader(ctx, keys[0])
		if err != nil || !hdr.Valid || hdr.Size != 100 {
			t.Fatal("unexpected header")
		}
	})
	assert.Equal(t, float64(0), singleAllocs, "expected 0 heap allocations for cached s.getHeader")

	// Batch s.Headers lookup on 32 cached keys allocates only the 2 result slices ([]CachedHeader and []entities.ObjectHeader),
	// and 0 per-item *ObjectHeader heap structs.
	batchAllocs := testing.AllocsPerRun(100, func() {
		hdrs, err := s.Headers(ctx, keys)
		if err != nil || len(hdrs) != len(keys) || hdrs[0].Size != 100 {
			t.Fatal("unexpected headers")
		}
	})
	assert.LessOrEqual(t, batchAllocs, float64(3), "expected no per-item *ObjectHeader allocations on batch cache hit")
}

type fakeSpannerServer struct {
	spannerpb.UnimplementedSpannerServer

	mu            sync.Mutex
	nextSession   int
	nextTx        int
	nextProjectID int64
	projects      map[[2]string]int64
	refs          map[[2]any]spanner.NullString
}

func newFakeSpannerServer() *fakeSpannerServer {
	return &fakeSpannerServer{
		projects: make(map[[2]string]int64),
		refs:     make(map[[2]any]spanner.NullString),
	}
}

func (f *fakeSpannerServer) CreateSession(_ context.Context, req *spannerpb.CreateSessionRequest) (*spannerpb.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSession++
	return &spannerpb.Session{
		Name:        fmt.Sprintf("%s/sessions/s-%d", req.GetDatabase(), f.nextSession),
		Multiplexed: req.GetSession().GetMultiplexed(),
	}, nil
}

func (f *fakeSpannerServer) BatchCreateSessions(_ context.Context, req *spannerpb.BatchCreateSessionsRequest) (*spannerpb.BatchCreateSessionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := int(req.GetSessionCount())
	if count <= 0 {
		count = 1
	}
	sessions := make([]*spannerpb.Session, count)
	for i := range count {
		f.nextSession++
		sessions[i] = &spannerpb.Session{
			Name: fmt.Sprintf("%s/sessions/s-%d", req.GetDatabase(), f.nextSession),
		}
	}
	return &spannerpb.BatchCreateSessionsResponse{Session: sessions}, nil
}

func (f *fakeSpannerServer) GetSession(_ context.Context, req *spannerpb.GetSessionRequest) (*spannerpb.Session, error) {
	return &spannerpb.Session{Name: req.GetName()}, nil
}

func (f *fakeSpannerServer) DeleteSession(_ context.Context, _ *spannerpb.DeleteSessionRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (f *fakeSpannerServer) BeginTransaction(_ context.Context, _ *spannerpb.BeginTransactionRequest) (*spannerpb.Transaction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextTx++
	return &spannerpb.Transaction{Id: []byte(fmt.Sprintf("tx-%d", f.nextTx))}, nil
}

func (f *fakeSpannerServer) Rollback(_ context.Context, _ *spannerpb.RollbackRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (f *fakeSpannerServer) ExecuteStreamingSql(req *spannerpb.ExecuteSqlRequest, stream spannerpb.Spanner_ExecuteStreamingSqlServer) error {
	f.mu.Lock()
	var txMeta *spannerpb.Transaction
	if req.GetTransaction().GetBegin() != nil {
		f.nextTx++
		txMeta = &spannerpb.Transaction{Id: []byte(fmt.Sprintf("tx-%d", f.nextTx))}
	}

	sql := req.GetSql()
	fields := req.GetParams().GetFields()

	switch {
	case strings.HasPrefix(sql, "SELECT ProjectId FROM Projects"):
		key := [2]string{fields["host"].GetStringValue(), fields["project"].GetStringValue()}
		id, ok := f.projects[key]
		f.mu.Unlock()
		var values []*structpb.Value
		if ok {
			values = []*structpb.Value{structpb.NewStringValue(strconv.FormatInt(id, 10))}
		}
		return stream.Send(&spannerpb.PartialResultSet{
			Metadata: &spannerpb.ResultSetMetadata{
				Transaction: txMeta,
				RowType: &spannerpb.StructType{
					Fields: []*spannerpb.StructType_Field{
						{Name: "ProjectId", Type: &spannerpb.Type{Code: spannerpb.TypeCode_INT64}},
					},
				},
			},
			Values: values,
		})

	case strings.HasPrefix(sql, "INSERT INTO Projects"):
		key := [2]string{fields["host"].GetStringValue(), fields["project"].GetStringValue()}
		if _, exists := f.projects[key]; exists {
			f.mu.Unlock()
			return status.Error(codes.AlreadyExists, "project already exists")
		}
		f.nextProjectID++
		id := f.nextProjectID
		f.projects[key] = id
		f.mu.Unlock()
		return stream.Send(&spannerpb.PartialResultSet{
			Metadata: &spannerpb.ResultSetMetadata{
				Transaction: txMeta,
				RowType: &spannerpb.StructType{
					Fields: []*spannerpb.StructType_Field{
						{Name: "ProjectId", Type: &spannerpb.Type{Code: spannerpb.TypeCode_INT64}},
					},
				},
			},
			Values: []*structpb.Value{structpb.NewStringValue(strconv.FormatInt(id, 10))},
		})

	case strings.Contains(sql, "UNNEST(@refs) AS r"):
		projectID, err := strconv.ParseInt(fields["projectId"].GetStringValue(), 10, 64)
		if err != nil {
			f.mu.Unlock()
			return status.Errorf(codes.InvalidArgument, "invalid projectId: %v", err)
		}
		var values []*structpb.Value
		for _, v := range fields["refs"].GetListValue().GetValues() {
			refName := v.GetStringValue()
			target, exists := f.refs[[2]any{projectID, refName}]
			if !exists {
				continue
			}
			values = append(values, structpb.NewStringValue(refName))
			if target.Valid {
				values = append(values, structpb.NewStringValue(target.StringVal))
			} else {
				values = append(values, structpb.NewNullValue())
			}
		}
		f.mu.Unlock()
		return stream.Send(&spannerpb.PartialResultSet{
			Metadata: &spannerpb.ResultSetMetadata{
				Transaction: txMeta,
				RowType: &spannerpb.StructType{
					Fields: []*spannerpb.StructType_Field{
						{Name: "Ref", Type: &spannerpb.Type{Code: spannerpb.TypeCode_STRING}},
						{Name: "Target", Type: &spannerpb.Type{Code: spannerpb.TypeCode_STRING}},
					},
				},
			},
			Values: values,
		})

	default:
		f.mu.Unlock()
		return status.Errorf(codes.Unimplemented, "unsupported SQL: %s", sql)
	}
}

func (f *fakeSpannerServer) Commit(_ context.Context, req *spannerpb.CommitRequest) (*spannerpb.CommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, m := range req.GetMutations() {
		iou := m.GetInsertOrUpdate()
		if iou == nil || iou.GetTable() != "Refs" {
			return nil, status.Errorf(codes.InvalidArgument, "unexpected mutation: %v", m)
		}
		for _, row := range iou.GetValues() {
			vals := row.GetValues()
			projectID, err := strconv.ParseInt(vals[0].GetStringValue(), 10, 64)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid ProjectId: %v", err)
			}
			refName := vals[1].GetStringValue()
			var target spanner.NullString
			if _, isNull := vals[3].GetKind().(*structpb.Value_NullValue); !isNull {
				target = spanner.NullString{StringVal: vals[3].GetStringValue(), Valid: true}
			}
			f.refs[[2]any{projectID, refName}] = target
		}
	}
	return &spannerpb.CommitResponse{CommitTimestamp: timestamppb.Now()}, nil
}

func createTestServerWithCASDB(t *testing.T) (*GCPServer, *fakeSpannerServer) {
	t.Helper()
	ctx := context.Background()

	// Start in-memory Bigtable server.
	btSrv, err := bttest.NewServer("localhost:0")
	require.NoError(t, err)
	t.Cleanup(btSrv.Close)

	btConn, err := grpc.NewClient(btSrv.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = btConn.Close() })

	btAdmin, err := bigtable.NewAdminClient(ctx, "test-proj", "test-bt", option.WithGRPCConn(btConn))
	require.NoError(t, err)
	t.Cleanup(func() { _ = btAdmin.Close() })
	require.NoError(t, btAdmin.CreateTable(ctx, "objects"))
	require.NoError(t, btAdmin.CreateColumnFamily(ctx, "objects", "meta"))
	require.NoError(t, btAdmin.CreateColumnFamily(ctx, "objects", "data"))

	// Start in-memory Spanner server.
	fakeSpanner := newFakeSpannerServer()
	spLis, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	spSrv := grpc.NewServer()
	spannerpb.RegisterSpannerServer(spSrv, fakeSpanner)
	go func() { _ = spSrv.Serve(spLis) }()
	t.Cleanup(func() {
		spSrv.Stop()
		_ = spLis.Close()
	})

	t.Setenv("BIGTABLE_EMULATOR_HOST", btSrv.Addr)
	t.Setenv("SPANNER_EMULATOR_HOST", spLis.Addr().String())

	db, err := casdb.New(ctx, "projects/test-proj/instances/test-inst/databases/test-db", "test-proj", "test-bt", "", 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	mem := depot.NewMemoryDepot("mem", 1000000)
	tiered := depot.NewTieredDepot([]depot.Depot{mem})
	s := createTestServer(t, tiered)
	s.casdb = db
	s.projectsByName = make(map[[2]string]int64)
	s.projectsByID = make(map[int64][2]string)
	return s, fakeSpanner
}

func TestXchgRefsEmptyShortCircuit(t *testing.T) {
	// With s.casdb == nil and s.projectsByName == nil, an empty XchgRefs call must
	// return nil immediately without attempting to look up or create a project.
	s := &GCPServer{}
	require.NoError(t, s.XchgRefs(context.Background(), "server", "project", nil))
	require.NoError(t, s.XchgRefs(context.Background(), "server", "project", []remote.RefXchg{}))
}

func TestGCPServerXchgRefAndXchgRefs(t *testing.T) {
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)

	hash1 := entities.NewHash("1111111111111111111111111111111111111111")
	hash2 := entities.NewHash("2222222222222222222222222222222222222222")
	missingHash := entities.NewHash("9999999999999999999999999999999999999999")

	// Seed hash1 and hash2 in the server's header cache so link validation succeeds for them.
	s.headers[hash1[0]].Add(hash1, newCachedHeader(&ObjectHeader{Id: hash1, Size: 10, Type: string(entities.ObjectTypeBlob)}))
	s.headers[hash2[0]].Add(hash2, newCachedHeader(&ObjectHeader{Id: hash2, Size: 20, Type: string(entities.ObjectTypeBlob)}))

	// 1. XchgRef with missing Desired object fails link validation with ErrObjectLinkValidation.
	err := s.XchgRef(ctx, "srv", "proj", "refs/heads/main", missingHash, entities.ZeroHash)
	var linkErr *remote.ErrObjectLinkValidation
	require.ErrorAs(t, err, &linkErr)
	assert.Equal(t, []entities.Hash{missingHash}, linkErr.MissingLinks)

	// 2. XchgRef from ZeroHash -> hash1 succeeds.
	require.NoError(t, s.XchgRef(ctx, "srv", "proj", "refs/heads/main", hash1, entities.ZeroHash))
	got, err := s.GetRefs(ctx, "srv", "proj", []string{"refs/heads/main"})
	require.NoError(t, err)
	assert.Equal(t, []entities.Hash{hash1}, got)

	// 3. XchgRef with mismatched Current fails with ErrRefMismatch.
	err = s.XchgRef(ctx, "srv", "proj", "refs/heads/main", hash2, entities.ZeroHash)
	var mismatchErr *remote.ErrRefMismatch
	require.ErrorAs(t, err, &mismatchErr)
	assert.Equal(t, "refs/heads/main", mismatchErr.Ref)
	assert.Equal(t, entities.ZeroHash, mismatchErr.Current)
	assert.Equal(t, hash1, mismatchErr.Actual)

	// 4. XchgRefs batch updating refs/heads/main (hash1 -> hash2) and creating refs/heads/dev (ZeroHash -> hash1).
	err = s.XchgRefs(ctx, "srv", "proj", []remote.RefXchg{
		{Ref: "refs/heads/main", Current: hash1, Desired: hash2},
		{Ref: "refs/heads/dev", Current: entities.ZeroHash, Desired: hash1},
	})
	require.NoError(t, err)

	got, err = s.GetRefs(ctx, "srv", "proj", []string{"refs/heads/main", "refs/heads/dev"})
	require.NoError(t, err)
	assert.Equal(t, []entities.Hash{hash2, hash1}, got)

	// 5. XchgRef deleting a ref (Desired == ZeroHash) skips link validation for ZeroHash and tombstones the ref.
	require.NoError(t, s.XchgRef(ctx, "srv", "proj", "refs/heads/dev", entities.ZeroHash, hash1))
	got, err = s.GetRefs(ctx, "srv", "proj", []string{"refs/heads/dev"})
	require.NoError(t, err)
	assert.Equal(t, []entities.Hash{entities.ZeroHash}, got)
}

func TestFilterServerXchgRefAndXchgRefs(t *testing.T) {
	s, _ := createTestServerWithCASDB(t)
	hash1 := entities.NewHash("1111111111111111111111111111111111111111")
	s.headers[hash1[0]].Add(hash1, newCachedHeader(&ObjectHeader{Id: hash1, Size: 10, Type: string(entities.ObjectTypeBlob)}))

	filterServer := NewFilterServer(s, regexp.MustCompile(`^10\.0\.0\.99:`))

	blockedCtx := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.99"), Port: 1234},
	})
	allowedCtx := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 1234},
	})

	// Blocked peer is rejected on both XchgRef and XchgRefs.
	require.ErrorContains(t, filterServer.XchgRef(blockedCtx, "srv", "proj", "refs/heads/main", hash1, entities.ZeroHash), "cannot serve")
	require.ErrorContains(t, filterServer.XchgRefs(blockedCtx, "srv", "proj", []remote.RefXchg{
		{Ref: "refs/heads/main", Current: entities.ZeroHash, Desired: hash1},
	}), "cannot serve")

	// Allowed peer succeeds.
	require.NoError(t, filterServer.XchgRef(allowedCtx, "srv", "proj", "refs/heads/main", hash1, entities.ZeroHash))
	require.NoError(t, filterServer.XchgRefs(allowedCtx, "srv", "proj", []remote.RefXchg{
		{Ref: "refs/heads/main", Current: hash1, Desired: entities.ZeroHash},
	}))
}

type countingDepot struct {
	depot.Depot
	storeCalls  atomic.Int64
	removeCalls atomic.Int64
	loads       atomic.Int64
	onWrite     func()
}

func (d *countingDepot) Load(ctx context.Context, s depot.Chunk) (io.ReadCloser, error) {
	d.loads.Add(1)
	return d.Depot.Load(ctx, s)
}

func (d *countingDepot) Store(ctx context.Context, name string, r io.Reader) (depot.Chunk, error) {
	return d.StoreValidated(ctx, name, r, nil)
}

func (d *countingDepot) StoreValidated(ctx context.Context, name string, r io.Reader, beforeWrite func(context.Context) error) (depot.Chunk, error) {
	var chunk depot.Chunk
	var err error
	if vd, ok := d.Depot.(depot.ValidatingDepot); ok {
		chunk, err = vd.StoreValidated(ctx, name, r, beforeWrite)
	} else {
		chunk, err = d.Depot.Store(ctx, name, r)
	}
	if err == nil || errors.Is(err, io.EOF) {
		d.storeCalls.Add(1)
		if d.onWrite != nil {
			d.onWrite()
		}
	}
	return chunk, err
}

func (d *countingDepot) Remove(ctx context.Context, s depot.Chunk) error {
	d.removeCalls.Add(1)
	return d.Depot.Remove(ctx, s)
}

type trackingContentReader struct {
	remote.ContentReadCloser
	bytesRead atomic.Int64
}

func (r *trackingContentReader) Read(p []byte) (int, error) {
	n, err := r.ContentReadCloser.Read(p)
	r.bytesRead.Add(int64(n))
	return n, err
}

func makeEncodedLargeTree(t *testing.T, numEntries int, salt byte) (entities.Hash, []byte, []entities.Hash) {
	t.Helper()
	entries := make([]entities.FileEntry, numEntries)
	links := make([]entities.Hash, numEntries)
	for i := range numEntries {
		// Use realistic incompressible SHA-1 hashes so even zstd-compressed trees
		// exceed the 32 KiB inline threshold, while spreading shard byte h[0]
		// evenly across all 256 LRU shards.
		sum := sha1.Sum([]byte(fmt.Sprintf("%d-%d", salt, i)))
		h := entities.Hash(sum)
		h[0] = byte(i & 0xff)
		entries[i] = entities.FileEntry{
			Name: fmt.Sprintf("file_%05d.txt", i),
			Mode: entities.FileModeRegular,
			Hash: h,
		}
		links[i] = h
	}
	encoded, err := gitobjects.EncodeTree(entries)
	require.NoError(t, err)
	hash := entities.Hash(sha1.Sum(encoded))
	return hash, encoded, links
}

func TestPutObjectNonBlobLinkValidationSkipsDepotStore(t *testing.T) {
	for _, tc := range []struct {
		name     string
		encoding string
	}{
		{name: "raw", encoding: remote.EncodingRaw},
		{name: "zstd", encoding: remote.EncodingZStd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, _ := createTestServerWithCASDB(t)
			btTier := &countingDepot{Depot: depot.NewMemoryDepot("bt", 1024*1024)}
			s.depot = depot.NewTieredDepot([]depot.Depot{
				depot.NewInlineDepot("inline", 32*1024, true),
				btTier,
			})

			// ~2,000 entries -> >64 KiB raw (and >32 KiB compressed), matching the
			// Bigtable chunks tier in production.
			treeHash, treeEncoded, links := makeEncodedLargeTree(t, 2000, 0xAB)
			require.Greater(t, len(treeEncoded), 64*1024)

			newReader := func() remote.ContentReadCloser {
				if tc.encoding == remote.EncodingZStd {
					return remote.NewZStdContentReader(treeEncoded)
				}
				return remote.NewReaderFromBytes(treeEncoded)
			}

			// 1. Missing links: PutObject must fail WITHOUT writing to or removing from depot.
			err := s.PutObject(ctx, treeHash, newReader())
			var linkErr *remote.ErrObjectLinkValidation
			require.ErrorAs(t, err, &linkErr)
			assert.Len(t, linkErr.MissingLinks, len(links))
			assert.Equal(t, int64(0), btTier.storeCalls.Load(), "rejected non-blob must not write to depot")
			assert.Equal(t, int64(0), btTier.removeCalls.Load(), "rejected non-blob must not trigger depot remove")

			// 2. Seed all referenced child headers in cache; PutObject now succeeds and stores once.
			for _, h := range links {
				s.headers[h[0]].Add(h, newCachedHeader(&ObjectHeader{
					Id:   h,
					Size: 10,
					Type: string(entities.ObjectTypeBlob),
				}))
			}
			require.NoError(t, s.PutObject(ctx, treeHash, newReader()))
			assert.Equal(t, int64(1), btTier.storeCalls.Load())
			assert.Equal(t, int64(0), btTier.removeCalls.Load())

			// 3. Stored object reads back intact with the original encoding.
			rc, err := s.GetObject(ctx, treeHash)
			require.NoError(t, err)
			assert.Equal(t, tc.encoding, rc.Encoding())
			rawReader, err := remote.DecodeToRaw(rc)
			require.NoError(t, err)
			gotBytes, err := io.ReadAll(rawReader)
			require.NoError(t, err)
			require.NoError(t, rawReader.Close())
			assert.Equal(t, treeEncoded, gotBytes)
		})
	}
}

func TestPutObjectLargeBlobStreamsDirectlyToDepot(t *testing.T) {
	// Generate 1.5 MiB of incompressible pseudo-random bytes so both raw and zstd
	// exceed the 1 MiB Bigtable chunk size and stream across multiple chunks.
	body := make([]byte, 1536*1024)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < len(body); i += 8 {
		binary.LittleEndian.PutUint64(body[i:i+8], rng.Uint64())
	}
	blobRaw := append([]byte(fmt.Sprintf("blob %d\x00", len(body))), body...)
	blobHash := entities.Hash(sha1.Sum(blobRaw))

	for _, tc := range []struct {
		name     string
		encoding string
	}{
		{name: "raw", encoding: remote.EncodingRaw},
		{name: "zstd", encoding: remote.EncodingZStd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, _ := createTestServerWithCASDB(t)

			var baseReader remote.ContentReadCloser
			if tc.encoding == remote.EncodingZStd {
				baseReader = remote.NewZStdContentReader(blobRaw)
			} else {
				baseReader = remote.NewReaderFromBytes(blobRaw)
			}
			tr := &trackingContentReader{ContentReadCloser: baseReader}

			var bytesReadOnFirstChunkWrite atomic.Int64
			btTier := &countingDepot{
				Depot: depot.NewMemoryDepot("bt", 1024*1024),
				onWrite: func() {
					bytesReadOnFirstChunkWrite.Store(tr.bytesRead.Load())
				},
			}
			gcsTier := &countingDepot{Depot: depot.NewMemoryDepot("gcs", 10*1024*1024)}
			s.depot = depot.NewTieredDepot([]depot.Depot{
				depot.NewInlineDepot("inline", 32*1024, true),
				btTier,
				gcsTier,
			})

			require.NoError(t, s.PutObject(ctx, blobHash, tr))
			assert.Equal(t, int64(1), btTier.storeCalls.Load())
			assert.Equal(t, int64(1), gcsTier.storeCalls.Load())
			assert.Equal(t, int64(0), btTier.removeCalls.Load())
			assert.Equal(t, int64(0), gcsTier.removeCalls.Load())
			assert.Less(t, bytesReadOnFirstChunkWrite.Load(), tr.bytesRead.Load(),
				"large blob should write chunk 0 before reading the entire input")

			rc, err := s.GetObject(ctx, blobHash)
			require.NoError(t, err)
			rawReader, err := remote.DecodeToRaw(rc)
			require.NoError(t, err)
			gotBytes, err := io.ReadAll(rawReader)
			require.NoError(t, err)
			require.NoError(t, rawReader.Close())
			assert.Equal(t, blobRaw, gotBytes)
		})
	}

	t.Run("medium_blob_hash_mismatch_skips_depot_write", func(t *testing.T) {
		ctx := context.Background()
		s, _ := createTestServerWithCASDB(t)
		btTier := &countingDepot{Depot: depot.NewMemoryDepot("bt", 1024*1024)}
		s.depot = depot.NewTieredDepot([]depot.Depot{
			depot.NewInlineDepot("inline", 32*1024, true),
			btTier,
		})

		mediumBody := bytes.Repeat([]byte("z"), 64*1024)
		mediumRaw := append([]byte(fmt.Sprintf("blob %d\x00", len(mediumBody))), mediumBody...)
		wrongHash := entities.NewHash("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
		err := s.PutObject(ctx, wrongHash, remote.NewReaderFromBytes(mediumRaw))
		require.ErrorContains(t, err, "expected hash")
		assert.Equal(t, int64(0), btTier.storeCalls.Load())
		assert.Equal(t, int64(0), btTier.removeCalls.Load())
	})

	t.Run("large_blob_hash_mismatch_cleans_up_depot", func(t *testing.T) {
		ctx := context.Background()
		s, _ := createTestServerWithCASDB(t)
		btTier := &countingDepot{Depot: depot.NewMemoryDepot("bt", 1024*1024)}
		gcsTier := &countingDepot{Depot: depot.NewMemoryDepot("gcs", 10*1024*1024)}
		s.depot = depot.NewTieredDepot([]depot.Depot{
			depot.NewInlineDepot("inline", 32*1024, true),
			btTier,
			gcsTier,
		})

		wrongHash := entities.NewHash("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
		err := s.PutObject(ctx, wrongHash, remote.NewReaderFromBytes(blobRaw))
		require.ErrorContains(t, err, "expected hash")
		assert.Equal(t, int64(1), btTier.storeCalls.Load())
		assert.Equal(t, int64(1), gcsTier.storeCalls.Load())
		require.Eventually(t, func() bool {
			return btTier.removeCalls.Load() == 1 && gcsTier.removeCalls.Load() == 1
		}, 5*time.Second, 10*time.Millisecond, "failed streamed blob must trigger async depot cleanup")
	})
}

func TestPutObjectMalformedHeaderSkipsDepotStore(t *testing.T) {
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)
	btTier := &countingDepot{Depot: depot.NewMemoryDepot("bt", 1024*1024)}
	s.depot = depot.NewTieredDepot([]depot.Depot{
		depot.NewInlineDepot("inline", 32*1024, true),
		btTier,
	})

	badPayload := append([]byte("badheader\x00"), bytes.Repeat([]byte("x"), 128*1024)...)
	key := entities.Hash(sha1.Sum(badPayload))
	err := s.PutObject(ctx, key, remote.NewReaderFromBytes(badPayload))
	require.Error(t, err)
	assert.Equal(t, int64(0), btTier.storeCalls.Load())
	assert.Equal(t, int64(0), btTier.removeCalls.Load())
}

func TestGetHeadersInflightCoalescing(t *testing.T) {
	t.Run("coalesces_concurrent_misses_and_does_not_cache_negatives", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1024*1024)
		s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))

		hFound := entities.NewHash("1111111111111111111111111111111111111111")
		hMissing := entities.NewHash("2222222222222222222222222222222222222222")
		hLater := entities.NewHash("3333333333333333333333333333333333333333")

		var dbMu sync.Mutex
		dbStore := map[entities.Hash]*ObjectHeader{
			hFound: {Id: hFound, Size: 42, Type: string(entities.ObjectTypeBlob)},
		}
		var dbCalls atomic.Int64
		entered := make(chan struct{})
		release := make(chan struct{})

		s.getHeadersFn = func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
			callNum := dbCalls.Add(1)
			if callNum == 1 {
				close(entered)
				<-release
			}
			dbMu.Lock()
			defer dbMu.Unlock()
			var out []*ObjectHeader
			for _, h := range hashes {
				if hdr, ok := dbStore[h]; ok {
					out = append(out, hdr)
				}
			}
			return out, nil
		}

		// Launch 20 concurrent callers requesting overlapping keys including duplicates.
		reqKeys := []entities.Hash{hFound, hMissing, hLater, hMissing}
		const concurrency = 20
		var wg sync.WaitGroup
		errs := make([]error, concurrency)
		results := make([][]entities.ObjectHeader, concurrency)

		// Start leader first so it deterministically enters getHeadersFn before waiters join.
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[0], errs[0] = s.Headers(context.Background(), reqKeys)
		}()
		<-entered

		for i := 1; i < concurrency; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = s.Headers(context.Background(), reqKeys)
			}(i)
		}

		// Wait until all 19 waiters have attached to the leader's in-flight batch.
		require.Eventually(t, func() bool {
			s.inflightHeadersMu.Lock()
			defer s.inflightHeadersMu.Unlock()
			b := s.inflightHeaders[hMissing]
			return b != nil && b.waiters == concurrency
		}, 5*time.Second, 5*time.Millisecond)

		close(release)
		wg.Wait()

		assert.Equal(t, int64(1), dbCalls.Load(), "all concurrent callers must coalesce into 1 DB call")
		for i := range concurrency {
			require.NoError(t, errs[i])
			require.Len(t, results[i], len(reqKeys))
			assert.Equal(t, int64(42), results[i][0].Size)
			assert.Equal(t, entities.ObjectTypeBlob, results[i][0].Type)
			assert.True(t, results[i][1].IsEmpty())
			assert.True(t, results[i][2].IsEmpty())
			assert.True(t, results[i][3].IsEmpty())
		}

		s.inflightHeadersMu.Lock()
		assert.Empty(t, s.inflightHeaders)
		s.inflightHeadersMu.Unlock()

		// Add hLater to the backend after the first wave completes; the very next
		// lookup must observe it immediately (proving no negative caching).
		dbMu.Lock()
		dbStore[hLater] = &ObjectHeader{Id: hLater, Size: 99, Type: string(gitobjects.ObjectTypeDir)}
		dbMu.Unlock()

		hdrs, err := s.Headers(context.Background(), []entities.Hash{hFound, hLater, hMissing})
		require.NoError(t, err)
		assert.Equal(t, int64(2), dbCalls.Load())
		assert.Equal(t, int64(42), hdrs[0].Size)
		assert.Equal(t, int64(99), hdrs[1].Size)
		assert.Equal(t, gitobjects.ObjectTypeDir, hdrs[1].Type)
		assert.True(t, hdrs[2].IsEmpty())
	})

	t.Run("partial_overlap_fetches_only_untracked_keys", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1024*1024)
		s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))

		h1 := entities.NewHash("1111111111111111111111111111111111111111")
		h2 := entities.NewHash("2222222222222222222222222222222222222222")
		h3 := entities.NewHash("3333333333333333333333333333333333333333")

		var callsMu sync.Mutex
		var seenBatches [][]entities.Hash
		call1Entered := make(chan struct{})
		call1Release := make(chan struct{})
		call2Done := make(chan struct{})

		s.getHeadersFn = func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
			cp := append([]entities.Hash(nil), hashes...)
			callsMu.Lock()
			seenBatches = append(seenBatches, cp)
			callNum := len(seenBatches)
			callsMu.Unlock()

			if callNum == 1 {
				close(call1Entered)
				<-call1Release
			}
			var out []*ObjectHeader
			for _, h := range hashes {
				if h == h1 || h == h3 {
					out = append(out, &ObjectHeader{Id: h, Size: 7, Type: string(entities.ObjectTypeBlob)})
				}
			}
			if callNum == 2 {
				close(call2Done)
			}
			return out, nil
		}

		var resA, resB []entities.ObjectHeader
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			resA, errA = s.Headers(context.Background(), []entities.Hash{h1, h2})
		}()
		<-call1Entered

		go func() {
			defer wg.Done()
			resB, errB = s.Headers(context.Background(), []entities.Hash{h2, h3})
		}()
		<-call2Done
		close(call1Release)
		wg.Wait()

		require.NoError(t, errA)
		require.NoError(t, errB)
		callsMu.Lock()
		require.Len(t, seenBatches, 2)
		assert.Equal(t, []entities.Hash{h1, h2}, seenBatches[0])
		assert.Equal(t, []entities.Hash{h3}, seenBatches[1], "second caller must not re-query in-flight h2")
		callsMu.Unlock()

		assert.Equal(t, int64(7), resA[0].Size)
		assert.True(t, resA[1].IsEmpty())
		assert.True(t, resB[0].IsEmpty())
		assert.Equal(t, int64(7), resB[1].Size)
	})

	t.Run("leader_cancel_does_not_abort_waiter", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1024*1024)
		s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))

		h1 := entities.NewHash("1111111111111111111111111111111111111111")
		entered := make(chan struct{})
		release := make(chan struct{})

		s.getHeadersFn = func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
			close(entered)
			select {
			case <-release:
				return []*ObjectHeader{{Id: h1, Size: 55, Type: string(entities.ObjectTypeBlob)}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		ctxA, cancelA := context.WithCancel(context.Background())
		doneA := make(chan error, 1)
		go func() {
			_, err := s.Headers(ctxA, []entities.Hash{h1})
			doneA <- err
		}()
		<-entered

		var resB []entities.ObjectHeader
		doneB := make(chan error, 1)
		go func() {
			var err error
			resB, err = s.Headers(context.Background(), []entities.Hash{h1})
			doneB <- err
		}()

		require.Eventually(t, func() bool {
			s.inflightHeadersMu.Lock()
			defer s.inflightHeadersMu.Unlock()
			b := s.inflightHeaders[h1]
			return b != nil && b.waiters == 2
		}, 5*time.Second, 5*time.Millisecond)

		cancelA()
		require.ErrorIs(t, <-doneA, context.Canceled)

		close(release)
		require.NoError(t, <-doneB)
		require.Len(t, resB, 1)
		assert.Equal(t, int64(55), resB[0].Size)
	})

	t.Run("all_callers_cancel_cancels_db_fetch_and_cleans_up", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1024*1024)
		s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))

		h1 := entities.NewHash("1111111111111111111111111111111111111111")
		var callCount atomic.Int64
		entered := make(chan struct{})
		dbCanceled := make(chan struct{})

		s.getHeadersFn = func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
			if callCount.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				close(dbCanceled)
				return nil, ctx.Err()
			}
			return []*ObjectHeader{{Id: h1, Size: 88, Type: string(entities.ObjectTypeBlob)}}, nil
		}

		ctxA, cancelA := context.WithCancel(context.Background())
		doneA := make(chan error, 1)
		go func() {
			_, err := s.Headers(ctxA, []entities.Hash{h1})
			doneA <- err
		}()
		<-entered

		ctxB, cancelB := context.WithCancel(context.Background())
		doneB := make(chan error, 1)
		go func() {
			_, err := s.Headers(ctxB, []entities.Hash{h1})
			doneB <- err
		}()

		require.Eventually(t, func() bool {
			s.inflightHeadersMu.Lock()
			defer s.inflightHeadersMu.Unlock()
			b := s.inflightHeaders[h1]
			return b != nil && b.waiters == 2
		}, 5*time.Second, 5*time.Millisecond)

		cancelA()
		require.ErrorIs(t, <-doneA, context.Canceled)
		cancelB()
		require.ErrorIs(t, <-doneB, context.Canceled)

		select {
		case <-dbCanceled:
		case <-time.After(5 * time.Second):
			t.Fatal("expected underlying DB fetch context to cancel once all waiters left")
		}

		// A fresh caller must immediately run a new DB call and succeed.
		hdrs, err := s.Headers(context.Background(), []entities.Hash{h1})
		require.NoError(t, err)
		assert.Equal(t, int64(2), callCount.Load())
		assert.Equal(t, int64(88), hdrs[0].Size)
	})

	t.Run("bounded_fetch_timeout_unblocks_and_cleans_up", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1024*1024)
		s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))
		s.headerFetchTimeout = 200 * time.Millisecond

		h1 := entities.NewHash("1111111111111111111111111111111111111111")
		var callCount atomic.Int64
		entered := make(chan struct{})

		s.getHeadersFn = func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
			if callCount.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []*ObjectHeader{{Id: h1, Size: 77, Type: string(entities.ObjectTypeBlob)}}, nil
		}

		// Both callers pass context.Background() (no deadline), yet the stalled DB
		// fetch must still time out via headerFetchTimeout instead of pinning h1.
		doneA := make(chan error, 1)
		go func() {
			_, err := s.Headers(context.Background(), []entities.Hash{h1})
			doneA <- err
		}()
		<-entered

		doneB := make(chan error, 1)
		go func() {
			_, err := s.Headers(context.Background(), []entities.Hash{h1})
			doneB <- err
		}()

		require.Eventually(t, func() bool {
			s.inflightHeadersMu.Lock()
			defer s.inflightHeadersMu.Unlock()
			b := s.inflightHeaders[h1]
			return b != nil && b.waiters == 2
		}, 5*time.Second, 1*time.Millisecond)

		require.ErrorIs(t, <-doneA, context.DeadlineExceeded)
		require.ErrorIs(t, <-doneB, context.DeadlineExceeded)
		assert.Equal(t, int64(1), callCount.Load())

		s.inflightHeadersMu.Lock()
		assert.Empty(t, s.inflightHeaders)
		s.inflightHeadersMu.Unlock()

		hdrs, err := s.Headers(context.Background(), []entities.Hash{h1})
		require.NoError(t, err)
		assert.Equal(t, int64(2), callCount.Load())
		assert.Equal(t, int64(77), hdrs[0].Size)
	})

	t.Run("no_header_miss_coalescing_bypasses_inflight_map", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1024*1024)
		s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))
		s.noHeaderMissCoalescing = true

		hMissing := entities.NewHash("2222222222222222222222222222222222222222")
		hFound := entities.NewHash("1111111111111111111111111111111111111111")

		var dbCalls atomic.Int64
		bothEntered := make(chan struct{})
		release := make(chan struct{})

		s.getHeadersFn = func(ctx context.Context, hashes []entities.Hash) ([]*ObjectHeader, error) {
			if dbCalls.Add(1) == 2 {
				close(bothEntered)
			}
			<-release
			var out []*ObjectHeader
			for _, h := range hashes {
				if h == hFound {
					out = append(out, &ObjectHeader{Id: hFound, Size: 33, Type: string(entities.ObjectTypeBlob)})
				}
			}
			return out, nil
		}

		reqKeys := []entities.Hash{hFound, hMissing, hMissing}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		results := make([][]entities.ObjectHeader, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = s.Headers(context.Background(), reqKeys)
			}(i)
		}

		// Both callers must reach getHeadersFn concurrently without coalescing.
		select {
		case <-bothEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("expected both callers to hit getHeadersFn concurrently when coalescing is disabled")
		}
		close(release)
		wg.Wait()

		assert.Equal(t, int64(2), dbCalls.Load())
		for i := range 2 {
			require.NoError(t, errs[i])
			require.Len(t, results[i], len(reqKeys))
			assert.Equal(t, int64(33), results[i][0].Size)
			assert.True(t, results[i][1].IsEmpty())
			assert.True(t, results[i][2].IsEmpty())
		}
		s.inflightHeadersMu.Lock()
		assert.Empty(t, s.inflightHeaders)
		s.inflightHeadersMu.Unlock()
	})
}

func TestPutObjectEagerWriteChunksWritesBeforeValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)
	s.eagerWriteChunks = true

	btTier := &countingDepot{Depot: depot.NewMemoryDepot("bt", 1024*1024)}
	s.depot = depot.NewTieredDepot([]depot.Depot{
		depot.NewInlineDepot("inline", 32*1024, true),
		btTier,
	})

	treeHash, treeEncoded, links := makeEncodedLargeTree(t, 2000, 0xCD)
	require.Greater(t, len(treeEncoded), 64*1024)

	err := s.PutObject(ctx, treeHash, remote.NewZStdContentReader(treeEncoded))
	var linkErr *remote.ErrObjectLinkValidation
	require.ErrorAs(t, err, &linkErr)
	assert.Len(t, linkErr.MissingLinks, len(links))
	assert.Equal(t, int64(1), btTier.storeCalls.Load(), "eagerWriteChunks must persist chunk before link validation")
	require.Eventually(t, func() bool {
		return btTier.removeCalls.Load() == 1
	}, 5*time.Second, 10*time.Millisecond, "rejected eager-written chunk must trigger async cleanup")
}

func TestPutObjectConcurrentBurstWithMissingLinksEndToEnd(t *testing.T) {
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)
	cd := &countingDepot{Depot: depot.NewMemoryDepot("mem", 10*1024*1024)}
	s.depot = depot.NewTieredDepot([]depot.Depot{cd})

	// Simulate 10 concurrent unique large trees sharing missing child links.
	const numTrees = 10
	var wg sync.WaitGroup
	errs := make([]error, numTrees)
	for i := range numTrees {
		entries := make([]entities.FileEntry, 500)
		for j := range entries {
			var h entities.Hash
			h[0] = 0xCC
			binary.LittleEndian.PutUint32(h[1:5], uint32(j+1))
			if j == 0 {
				// Make each parent tree hash unique.
				h[5] = byte(i + 1)
			}
			entries[j] = entities.FileEntry{
				Name: fmt.Sprintf("f_%04d.txt", j),
				Mode: entities.FileModeRegular,
				Hash: h,
			}
		}
		encoded, err := gitobjects.EncodeTree(entries)
		require.NoError(t, err)
		treeHash := entities.Hash(sha1.Sum(encoded))

		wg.Add(1)
		go func(idx int, key entities.Hash, raw []byte) {
			defer wg.Done()
			errs[idx] = s.PutObject(ctx, key, remote.NewZStdContentReader(raw))
		}(i, treeHash, encoded)
	}
	wg.Wait()

	for i := range numTrees {
		var linkErr *remote.ErrObjectLinkValidation
		require.ErrorAs(t, errs[i], &linkErr)
		assert.Len(t, linkErr.MissingLinks, 500)
	}
	assert.Equal(t, int64(0), cd.storeCalls.Load(), "none of the rejected trees should write to depot")
	assert.Equal(t, int64(0), cd.removeCalls.Load(), "none of the rejected trees should trigger depot cleanup")
}

func TestGCPServerLocalCacheGetObjectMissThenHit(t *testing.T) {
	ctx := context.Background()
	mem := depot.NewMemoryDepot("mem", 1000000)
	counting := &countingDepot{Depot: mem}
	master := depot.NewTieredDepot([]depot.Depot{counting})

	lc, err := lrudisk.New(lrudisk.Options{
		Dir:      t.TempDir(),
		MaxBytes: 1024 * 1024,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })

	s := createTestServer(t, master)
	s.SetLinksContentThreshold(1024)
	s.SetLocalCache(lc)

	payload := "cached object bytes from depot"
	chunks, err := master.StoreChunks(ctx, "obj-1", strings.NewReader(payload))
	require.NoError(t, err)
	chunksJSON, err := json.Marshal(chunks)
	require.NoError(t, err)

	hash := entities.Hash{10, 20, 30, 40}
	s.headers[hash[0]].Add(hash, newCachedHeader(&ObjectHeader{Id: hash, Size: int64(len(payload)), Type: "blob"}))
	s.content[hash[0]].Add(hash, &ObjectContent{Encoding: remote.EncodingZStd, Content: string(chunksJSON)})

	// 1. First GetObject misses local cache, streams from depot, and caches asynchronously.
	r, err := s.GetObject(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, remote.EncodingZStd, r.Encoding())
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, payload, string(got))
	require.NoError(t, r.Close())
	assert.Equal(t, int64(1), counting.loads.Load())

	require.NoError(t, lc.WaitIdle())
	assert.True(t, lc.Has(hash))

	// 2. Evict in-memory header & content caches so a local cache miss would panic on nil casdb.
	//    A local cache hit must serve directly from disk with zero depot/CASDB calls.
	s.headers[hash[0]].Remove(hash)
	s.content[hash[0]].Remove(hash)

	r2, err := s.GetObject(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, remote.EncodingZStd, r2.Encoding())
	got2, err := io.ReadAll(r2)
	require.NoError(t, err)
	assert.Equal(t, payload, string(got2))
	require.NoError(t, r2.Close())

	assert.Equal(t, int64(1), counting.loads.Load(), "second GetObject must be served from local cache without hitting depot")
	assert.Equal(t, int64(1), lc.Stats().Hits)
}

func TestGCPServerLocalCachePartialReadDoesNotCache(t *testing.T) {
	ctx := context.Background()
	mem := depot.NewMemoryDepot("mem", 1000000)
	master := depot.NewTieredDepot([]depot.Depot{mem})

	lc, err := lrudisk.New(lrudisk.Options{
		Dir:      t.TempDir(),
		MaxBytes: 1024 * 1024,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })

	s := createTestServer(t, master)
	s.SetLinksContentThreshold(1024)
	s.SetLocalCache(lc)

	payload := "partial read should never be cached"
	chunks, err := master.StoreChunks(ctx, "obj-partial", strings.NewReader(payload))
	require.NoError(t, err)
	chunksJSON, err := json.Marshal(chunks)
	require.NoError(t, err)

	hash := entities.Hash{11, 22, 33, 44}
	s.headers[hash[0]].Add(hash, newCachedHeader(&ObjectHeader{Id: hash, Size: int64(len(payload)), Type: "blob"}))
	s.content[hash[0]].Add(hash, &ObjectContent{Encoding: remote.EncodingRaw, Content: string(chunksJSON)})

	r, err := s.GetObject(ctx, hash)
	require.NoError(t, err)
	partial := make([]byte, 5)
	_, err = io.ReadFull(r, partial)
	require.NoError(t, err)
	require.NoError(t, r.Close())

	require.NoError(t, lc.WaitIdle())
	assert.False(t, lc.Has(hash), "incomplete read must not be committed to local cache")
	assert.Equal(t, int64(0), lc.Stats().PendingBytes)
}

func TestGCPServerLocalCacheSkipsEncodingLinks(t *testing.T) {
	ctxLinks := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.17"))
	ctxLegacy := metadata.NewIncomingContext(context.Background(), metadata.Pairs("client-version", "0.1.2"))

	mem := depot.NewMemoryDepot("mem", 1000000)
	fake := newFakeURLDepot(mem)
	master := depot.NewTieredDepot([]depot.Depot{fake})

	lc, err := lrudisk.New(lrudisk.Options{
		Dir:      t.TempDir(),
		MaxBytes: 1024 * 1024,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })

	s := createTestServer(t, master)
	s.SetLinksContentThreshold(100)
	s.SetLocalCache(lc)

	payload := strings.Repeat("L", 250)
	chunks, err := master.StoreChunks(ctxLinks, "obj-large", strings.NewReader(payload))
	require.NoError(t, err)
	chunksJSON, err := json.Marshal(chunks)
	require.NoError(t, err)

	hash := entities.Hash{12, 23, 34, 45}
	s.headers[hash[0]].Add(hash, newCachedHeader(&ObjectHeader{Id: hash, Size: int64(len(payload)), Type: "blob"}))
	s.content[hash[0]].Add(hash, &ObjectContent{Encoding: remote.EncodingRaw, Content: string(chunksJSON)})

	// 1. Modern client gets EncodingLinks and does not populate local cache.
	r, err := s.GetObject(ctxLinks, hash)
	require.NoError(t, err)
	assert.Equal(t, remote.EncodingLinks, r.Encoding())
	_, err = io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())

	require.NoError(t, lc.WaitIdle())
	assert.False(t, lc.Has(hash))

	// 2. Legacy client streams object > linksContentThreshold directly without populating local cache.
	rLegacy, err := s.GetObject(ctxLegacy, hash)
	require.NoError(t, err)
	assert.Equal(t, remote.EncodingRaw, rLegacy.Encoding())
	got, err := io.ReadAll(rLegacy)
	require.NoError(t, err)
	assert.Equal(t, payload, string(got))
	require.NoError(t, rLegacy.Close())

	require.NoError(t, lc.WaitIdle())
	assert.False(t, lc.Has(hash), "objects above linksContentThreshold should not enter local cache")
}

func TestGCPServerLocalCachePopulatesOnPutObject(t *testing.T) {
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)

	mem := depot.NewMemoryDepot("mem", 1000000)
	counting := &countingDepot{Depot: mem}
	s.depot = depot.NewTieredDepot([]depot.Depot{counting})
	s.SetLinksContentThreshold(100)

	lc, err := lrudisk.New(lrudisk.Options{
		Dir:      t.TempDir(),
		MaxBytes: 1024 * 1024,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })
	s.SetLocalCache(lc)

	// 1. Valid small blob is asynchronously populated into local cache on PutObject.
	smallContent := []byte("hello local cache")
	smallHash := objects.HashBlobBytes(smallContent)
	smallGitObj := append([]byte(fmt.Sprintf("blob %d\x00", len(smallContent))), smallContent...)

	require.NoError(t, s.PutObject(ctx, smallHash, remote.NewZStdContentReader(smallGitObj)))
	require.NoError(t, lc.WaitIdle())
	assert.True(t, lc.Has(smallHash))

	// Subsequent GetObject is served directly from local cache with 0 depot loads.
	r, err := s.GetObject(ctx, smallHash)
	require.NoError(t, err)
	assert.Equal(t, remote.EncodingZStd, r.Encoding())
	rawReader, err := remote.DecodeToRaw(r)
	require.NoError(t, err)
	got, err := io.ReadAll(rawReader)
	require.NoError(t, err)
	require.NoError(t, rawReader.Close())
	assert.Equal(t, smallGitObj, got)
	assert.Equal(t, int64(0), counting.loads.Load())

	// 2. Invalid hash fails PutObject and is NOT cached.
	badHash := entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	err = s.PutObject(ctx, badHash, remote.NewZStdContentReader(smallGitObj))
	require.Error(t, err)
	require.NoError(t, lc.WaitIdle())
	assert.False(t, lc.Has(badHash))
	assert.Equal(t, int64(0), lc.Stats().PendingBytes)

	// 3. Large blob (> linksContentThreshold) commits to depot/CASDB but is NOT cached locally.
	largeContent := []byte(strings.Repeat("B", 200))
	largeHash := objects.HashBlobBytes(largeContent)
	largeGitObj := append([]byte(fmt.Sprintf("blob %d\x00", len(largeContent))), largeContent...)

	require.NoError(t, s.PutObject(ctx, largeHash, remote.NewZStdContentReader(largeGitObj)))
	require.NoError(t, lc.WaitIdle())
	assert.False(t, lc.Has(largeHash))
	assert.Equal(t, int64(0), lc.Stats().PendingBytes)
}

func TestGCPServerStatusIncludesLocalCache(t *testing.T) {
	mem := depot.NewMemoryDepot("mem", 1000000)
	s := createTestServer(t, depot.NewTieredDepot([]depot.Depot{mem}))

	// Without local cache configured, LocalCache field is omitted.
	rec := httptest.NewRecorder()
	s.handleGetStatus(rec, httptest.NewRequest(http.MethodGet, "/server/status", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "LocalCache")

	// With local cache configured, LocalCache stats are included.
	lc, err := lrudisk.New(lrudisk.Options{
		Dir:      t.TempDir(),
		MaxBytes: 4096,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })
	s.SetLocalCache(lc)

	rec2 := httptest.NewRecorder()
	s.handleGetStatus(rec2, httptest.NewRequest(http.MethodGet, "/server/status", nil))
	require.Equal(t, http.StatusOK, rec2.Code)
	var body struct {
		LocalCache *lrudisk.Stats
	}
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &body))
	require.NotNil(t, body.LocalCache)
	assert.Equal(t, int64(4096), body.LocalCache.MaxBytes)
}

func TestGCPServerLocalCacheTypeFilteringGetObject(t *testing.T) {
	ctx := context.Background()

	storeObject := func(t *testing.T, s *GCPServer, master *depot.TieredDepot, key entities.Hash, objType, payload string) {
		t.Helper()
		chunks, err := master.StoreChunks(ctx, key.String(), strings.NewReader(payload))
		require.NoError(t, err)
		chunksJSON, err := json.Marshal(chunks)
		require.NoError(t, err)
		s.headers[key[0]].Add(key, newCachedHeader(&ObjectHeader{Id: key, Size: int64(len(payload)), Type: objType}))
		s.content[key[0]].Add(key, &ObjectContent{Encoding: remote.EncodingRaw, Content: string(chunksJSON)})
	}

	readObj := func(t *testing.T, s *GCPServer, key entities.Hash) string {
		t.Helper()
		r, err := s.GetObject(ctx, key)
		require.NoError(t, err)
		b, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		return string(b)
	}

	blobHash := entities.Hash{1, 2, 3, 4}
	treeHash := entities.Hash{2, 3, 4, 5}
	commitHash := entities.Hash{3, 4, 5, 6}

	// 1. Include list only: caches only tree and commit, skips blob.
	t.Run("include_only", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1000000)
		counting := &countingDepot{Depot: mem}
		master := depot.NewTieredDepot([]depot.Depot{counting})
		lc, err := lrudisk.New(lrudisk.Options{Dir: t.TempDir(), MaxBytes: 1024 * 1024})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lc.Close()) })

		s := createTestServer(t, master)
		s.SetLocalCache(lc)
		s.SetLocalCacheTypeFilter([]string{"tree", " commit "}, nil)

		storeObject(t, s, master, blobHash, "blob", "blob-bytes")
		storeObject(t, s, master, treeHash, "tree", "tree-bytes")
		storeObject(t, s, master, commitHash, "commit", "commit-bytes")

		assert.Equal(t, "blob-bytes", readObj(t, s, blobHash))
		assert.Equal(t, "tree-bytes", readObj(t, s, treeHash))
		assert.Equal(t, "commit-bytes", readObj(t, s, commitHash))
		require.NoError(t, lc.WaitIdle())

		assert.False(t, lc.Has(blobHash))
		assert.True(t, lc.Has(treeHash))
		assert.True(t, lc.Has(commitHash))
	})

	// 2. Exclude list only: caches tree and commit, skips blob.
	t.Run("exclude_only", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1000000)
		counting := &countingDepot{Depot: mem}
		master := depot.NewTieredDepot([]depot.Depot{counting})
		lc, err := lrudisk.New(lrudisk.Options{Dir: t.TempDir(), MaxBytes: 1024 * 1024})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lc.Close()) })

		s := createTestServer(t, master)
		s.SetLocalCache(lc)
		s.SetLocalCacheTypeFilter(nil, []string{"blob"})

		storeObject(t, s, master, blobHash, "blob", "blob-bytes")
		storeObject(t, s, master, treeHash, "tree", "tree-bytes")
		storeObject(t, s, master, commitHash, "commit", "commit-bytes")

		assert.Equal(t, "blob-bytes", readObj(t, s, blobHash))
		assert.Equal(t, "tree-bytes", readObj(t, s, treeHash))
		assert.Equal(t, "commit-bytes", readObj(t, s, commitHash))
		require.NoError(t, lc.WaitIdle())

		assert.False(t, lc.Has(blobHash))
		assert.True(t, lc.Has(treeHash))
		assert.True(t, lc.Has(commitHash))
	})

	// 3. Both include and exclude set: exclude takes precedence over include,
	//    and GetObject skips already-cached objects whose type is now excluded.
	t.Run("include_and_exclude_precedence", func(t *testing.T) {
		mem := depot.NewMemoryDepot("mem", 1000000)
		counting := &countingDepot{Depot: mem}
		master := depot.NewTieredDepot([]depot.Depot{counting})
		lc, err := lrudisk.New(lrudisk.Options{Dir: t.TempDir(), MaxBytes: 1024 * 1024})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lc.Close()) })

		// Pre-populate blob into local cache as if from an earlier run.
		require.NoError(t, lc.Put(ctx, blobHash, remote.EncodingRaw, strings.NewReader("stale-local-blob")))

		s := createTestServer(t, master)
		s.SetLocalCache(lc)
		s.SetLocalCacheTypeFilter([]string{"tree", "blob"}, []string{"blob"})

		storeObject(t, s, master, blobHash, "blob", "depot-blob")
		storeObject(t, s, master, treeHash, "tree", "tree-bytes")
		storeObject(t, s, master, commitHash, "commit", "commit-bytes")

		// Excluded blob skips local cache and reads from depot.
		assert.Equal(t, "depot-blob", readObj(t, s, blobHash))
		assert.Equal(t, int64(1), counting.loads.Load())

		// Included tree is cached; unlisted commit is not.
		assert.Equal(t, "tree-bytes", readObj(t, s, treeHash))
		assert.Equal(t, "commit-bytes", readObj(t, s, commitHash))
		require.NoError(t, lc.WaitIdle())

		assert.True(t, lc.Has(treeHash))
		assert.False(t, lc.Has(commitHash))
	})
}

func TestGCPServerLocalCacheTypeFilteringPutObject(t *testing.T) {
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)

	mem := depot.NewMemoryDepot("mem", 1000000)
	s.depot = depot.NewTieredDepot([]depot.Depot{mem})
	s.SetLinksContentThreshold(1024)

	lc, err := lrudisk.New(lrudisk.Options{Dir: t.TempDir(), MaxBytes: 1024 * 1024})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })
	s.SetLocalCache(lc)
	s.SetLocalCacheTypeFilter(nil, []string{"blob"})

	// Excluded blob commits to CASDB/depot, but does not enter local cache.
	blobContent := []byte("excluded blob content")
	blobHash := objects.HashBlobBytes(blobContent)
	blobGitObj := append([]byte(fmt.Sprintf("blob %d\x00", len(blobContent))), blobContent...)
	require.NoError(t, s.PutObject(ctx, blobHash, remote.NewZStdContentReader(blobGitObj)))
	require.NoError(t, lc.WaitIdle())
	assert.False(t, lc.Has(blobHash))
	assert.Equal(t, int64(0), lc.Stats().PendingBytes)

	// Non-excluded tree commits and populates local cache.
	treeGitObj := []byte("tree 0\x00")
	h := objects.NewHasher()
	_, _ = h.Write(treeGitObj)
	var treeHash entities.Hash
	copy(treeHash[:], h.Sum(nil))
	require.NoError(t, s.PutObject(ctx, treeHash, remote.NewZStdContentReader(treeGitObj)))
	require.NoError(t, lc.WaitIdle())
	assert.True(t, lc.Has(treeHash))
	assert.Equal(t, int64(0), lc.Stats().PendingBytes)
}
