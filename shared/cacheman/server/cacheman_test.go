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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/google/abfs/cas/cas/cachelayout"

	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/deeptree"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/rbe"
	rbemodel "github.com/google/abfs/shared/rbe/model"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

func TestCachemanDisabledIndex(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	handler := c.httpHandler()

	// Helper function to make requests
	makeRequest := func(method, path string, body any, resp interface{}) int {
		var reqBody io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			require.NoError(t, err)
			reqBody = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "http://localhost"+path, reqBody)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code == http.StatusOK && resp != nil {
			err := json.NewDecoder(w.Body).Decode(resp)
			require.NoError(t, err)
		}
		return w.Code
	}

	// Test /total-size -> should return 0
	{
		var size uint64
		code := makeRequest("GET", "/total-size", nil, &size)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, uint64(0), size)
	}

	// Test /lru-size -> should return 0
	{
		var size uint64
		code := makeRequest("GET", "/lru-size", nil, &size)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, uint64(0), size)
	}

	// Test /keep-alive -> should return true
	{
		var resp bool
		key := entities.NewHash("deadbeef")
		code := makeRequest("POST", "/keep-alive", key, &resp)
		require.Equal(t, http.StatusOK, code)
		require.True(t, resp)
	}

	// Test /use-many -> should return true
	{
		var resp bool
		keys := []entities.Hash{entities.NewHash("deadbeef")}
		code := makeRequest("POST", "/use-many", keys, &resp)
		require.Equal(t, http.StatusOK, code)
		require.True(t, resp)
	}

	// Test /local-gc -> should return true
	{
		var resp bool
		code := makeRequest("POST", "/local-gc", nil, &resp)
		require.Equal(t, http.StatusOK, code)
		require.True(t, resp)
	}

	// Test /is-object-local-only (with index disabled) -> returns false when absent from
	// local store, and true when present on local disk and not marked Remote.
	{
		var resp bool
		key := entities.NewHash("deadbeef")
		code := makeRequest("POST", "/is-object-local-only", key, &resp)
		require.Equal(t, http.StatusOK, code)
		require.False(t, resp)

		require.NoError(t, c.store.WriteBlob(t.Context(), key, bytes.NewReader([]byte("local-blob"))))
		code = makeRequest("POST", "/is-object-local-only", key, &resp)
		require.Equal(t, http.StatusOK, code)
		require.True(t, resp)
	}

	// Test /stats -> should not panic and return stats with 0/empty values for index
	{
		var stats protocol.CacheManStats
		code := makeRequest("GET", "/stats", nil, &stats)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, int64(0), stats.TotalSize)
		require.Equal(t, int64(0), stats.LRUSize)
	}
}

func TestCachemanPutRefsRace(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal, // Start as LocalOnly to bypass remote setup
		EnableIndex: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	mockRemote := inmemory.New()
	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// Switch to LocalOnly = false, overwrite abfsClient, and recreate dagsync
	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.swapABFSClient(mockRemote)
	c.setupDAGSync(context.Background(), c.getConfig(), true)

	// Inject artificial mailbox delay to trigger the race condition
	c.getSync().MailboxDelay = 200 * time.Millisecond

	ref := entities.RefHash{
		Ref:  "refs/heads/main",
		Hash: entities.EmptyDirHash,
	}

	startTime := time.Now()
	err = c.putRefs(context.Background(), "myserver", "myproject", []entities.RefHash{ref}, true)
	require.NoError(t, err)
	elapsed := time.Since(startTime)

	// We expect the call to block for at least the MailboxDelay (200ms)
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond)
}

type mockARIBlobClient struct {
	blobs map[string][]byte
}

func (m *mockARIBlobClient) Close() error { return nil }
func (m *mockARIBlobClient) FetchBlob(ctx context.Context, ari string) (remote.ContentReadCloser, error) {
	data, ok := m.blobs[ari]
	if !ok {
		return nil, entities.ErrEntryNotFound
	}
	return remote.NewReaderFromBytes(data), nil
}

func TestCachemanFetchARI(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	ariStr := "rbe:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855:11"
	ariPayload := []byte("hello world")

	mockARI := &mockARIBlobClient{
		blobs: map[string][]byte{
			ariStr: ariPayload,
		},
	}
	c.swapARIClient(mockARI)

	// Start worker loop
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.activeWorkers.Go(func() { c.fetchObjectsWorker(ctx) })

	done := make(chan error, 1)
	c.FetchARI(ariStr, defaultFetchPriority, func(err error) {
		done <- err
	})

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for FetchARI")
	}

	// Verify content on disk
	ariHash := entities.Hash(sha1.Sum([]byte(ariStr)))
	has, err := c.store.HasARI(ctx, ariHash)
	require.NoError(t, err)
	require.True(t, has)

	r, err := c.store.OpenARI(ctx, ariHash)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	content, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, ariPayload, content)
}

func TestCacheMan_FetchCASBlob(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	sha256Hex := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	blobPayload := []byte("hello cas world")
	size := int64(len(blobPayload))
	ariStr := fmt.Sprintf("rbe:%s:%d", sha256Hex, size)

	mockARI := &mockARIBlobClient{
		blobs: map[string][]byte{
			ariStr: blobPayload,
		},
	}
	c.swapARIClient(mockARI)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.activeWorkers.Go(func() { c.fetchObjectsWorker(ctx) })

	done := make(chan error, 1)
	c.FetchCASBlob(sha256Hex, size, defaultFetchPriority, func(err error) {
		done <- err
	})

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for FetchCASBlob")
	}

	// Verify content on disk under blobs/
	has, err := c.store.HasCASBlob(ctx, sha256Hex)
	require.NoError(t, err)
	require.True(t, has)

	blobPath := filepath.Join(cacheDir, "blobs", sha256Hex[:3], sha256Hex[3:])
	content, err := os.ReadFile(blobPath)
	require.NoError(t, err)
	require.Equal(t, blobPayload, content)
}

func TestCacheMan_FetchCASBlobUDS(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	sha256Hex := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	blobPayload := []byte("hello cas uds world")
	size := int64(len(blobPayload))
	ariStr := fmt.Sprintf("rbe:%s:%d", sha256Hex, size)

	mockARI := &mockARIBlobClient{
		blobs: map[string][]byte{
			ariStr: blobPayload,
		},
	}
	c.swapARIClient(mockARI)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.activeWorkers.Go(func() { c.fetchObjectsWorker(ctx) })
	go func() {
		_ = c.Serve(ctx)
	}()

	socketPath := filepath.Join(cacheDir, "socket")
	require.Eventually(t, func() bool {
		conn, err := net.Dial("unix", socketPath)
		if err == nil {
			_ = conn.Close()
			return true
		}
		return false
	}, 2*time.Second, 20*time.Millisecond)

	require.Eventually(t, func() bool {
		c.remoteSetupLock.Lock()
		defer c.remoteSetupLock.Unlock()
		return c.appliedRemoteConfig != nil
	}, 2*time.Second, 20*time.Millisecond)

	c.swapARIClient(mockARI)

	conn, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	sha256Bytes := entities.NewSHA256(sha256Hex)

	req := &protocol.FetchCASBlobReq{
		RequestID: 123,
		SHA256:    sha256Bytes,
		Size:      size,
	}
	require.NoError(t, protocol.WriteFetchCASBlobReq(conn, req))

	resp, err := protocol.ReadFetchCASBlobResp(conn)
	require.NoError(t, err)
	require.Equal(t, protocol.RequestID(123), resp.RequestID)
	require.Equal(t, protocol.ResultSuccess, resp.Result)

	// Verify content on disk under blobs/
	has, err := c.store.HasCASBlob(ctx, sha256Hex)
	require.NoError(t, err)
	require.True(t, has)

	blobPath := filepath.Join(cacheDir, "blobs", sha256Hex[:3], sha256Hex[3:])
	content, err := os.ReadFile(blobPath)
	require.NoError(t, err)
	require.Equal(t, blobPayload, content)
}

func TestCachemanOfflineStartup(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	remoteServers := []string{"localhost:59999"}
	flagsConfig := &instance.ConfigOptional{
		CacheDir:      &cacheDir,
		LogDir:        &logDir,
		LocalOnly:     &falseVal,
		EnableIndex:   &trueVal,
		RemoteServers: &remoteServers,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	// Cacheman should start up cleanly even with unreachable remote servers
	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	handler := c.httpHandler()

	makeRequest := func(method, path string, body any, resp interface{}) int {
		var reqBody io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			require.NoError(t, err)
			reqBody = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "http://localhost"+path, reqBody)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code == http.StatusOK && resp != nil {
			err := json.NewDecoder(w.Body).Decode(resp)
			require.NoError(t, err)
		}
		return w.Code
	}

	// /ping should succeed
	{
		var pingResp bool
		code := makeRequest("POST", "/ping", nil, &pingResp)
		require.Equal(t, http.StatusOK, code)
		require.True(t, pingResp)
	}

	// /remote-ok should return 503 because remote is unreachable
	{
		code := makeRequest("POST", "/remote-ok", nil, nil)
		require.Equal(t, http.StatusServiceUnavailable, code)
	}

	// Sync HTTP endpoints should return 503 without panicking when sync is uninitialized
	{
		code := makeRequest("GET", "/sync/dump", nil, nil)
		require.Equal(t, http.StatusServiceUnavailable, code)

		code = makeRequest("GET", "/sync/validate", nil, nil)
		require.Equal(t, http.StatusServiceUnavailable, code)

		code = makeRequest("GET", "/sync/wait", nil, nil)
		require.Equal(t, http.StatusServiceUnavailable, code)
	}

	// Verify Phony, NewMap, and putRefs do not panic when sync is uninitialized
	{
		done := make(chan error, 1)
		c.Phony(0, []entities.Hash{entities.NewHash("0123456789abcdef0123456789abcdef01234567")}, func(err error) {
			done <- err
		})
		require.NoError(t, <-done)

		c.NewMap(entities.NewHash("0123456789abcdef0123456789abcdef01234567"), entities.NewHash("1123456789abcdef0123456789abcdef01234567"), false)

		err := c.putRefs(context.Background(), "server", "project", []entities.RefHash{{Ref: "refs/heads/main", Hash: entities.NewHash("0123456789abcdef0123456789abcdef01234567")}}, false)
		require.Error(t, err)
		require.Contains(t, err.Error(), "sync client not initialized")
	}
}

func TestCachemanLiveReconfig(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	badServers := []string{"localhost:59999"}
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &falseVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()
	inst.NewRemoteConfig(&instance.ConfigOptional{RemoteServers: &badServers})

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// Verify initial config has bad servers
	require.Equal(t, badServers, c.getConfig().RemoteServers)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = c.Serve(ctx)
	}()

	// Exercise concurrent config/client readers while live reconfig runs.
	stopReaders := make(chan struct{})
	var readersWG sync.WaitGroup
	readersWG.Add(1)
	go func() {
		defer readersWG.Done()
		h := entities.NewHash("0123456789abcdef0123456789abcdef01234567")
		for {
			select {
			case <-stopReaders:
				return
			default:
				_, _ = c.GetStat(h)
				_ = c.MapResults(h)
				c.NewMap(h, h, true)
				_ = c.putRefs(ctx, "server", "project", nil, false)
				_ = c.xchgRefs(ctx, "server", "project", nil, false)
				if s := c.getSync(); s != nil {
					_ = s.Stats()
				}
				_ = c.getConfig()
				_ = c.getABFSClient()
				_ = c.getARIClient()
				_ = c.getARESClient()
				_ = c.getIdentityStore()
				_ = inst.GetRemoteConfig()
			}
		}
	}()
	defer func() {
		close(stopReaders)
		readersWG.Wait()
	}()

	// Simulate config change to a new remote server
	newServers := []string{"localhost:58888"}
	inst.NewRemoteConfig(&instance.ConfigOptional{RemoteServers: &newServers})

	// Wait for config to be applied
	require.Eventually(t, func() bool {
		c.remoteSetupLock.Lock()
		defer c.remoteSetupLock.Unlock()
		return c.appliedRemoteConfig != nil && reflect.DeepEqual(c.appliedRemoteConfig.RemoteServers, newServers)
	}, 10*time.Second, 50*time.Millisecond)
}

func TestCachemanEagerPush(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	mockRemote := inmemory.New()
	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.swapABFSClient(mockRemote)
	c.setupDAGSync(context.Background(), c.getConfig(), true)

	// 1. With EagerPush = false (default), NewObject should not trigger a push.
	c.updateTestConfig(func(cfg *instance.Config) { cfg.EagerPush = false })
	blobData1 := []byte("blob content 1")
	blobHash1 := objects.HashBlobBytes(blobData1)
	require.NoError(t, c.store.WriteBlob(context.Background(), blobHash1, bytes.NewReader(blobData1)))

	c.NewObject(blobHash1, protocol.TypeBlob)
	require.Equal(t, int64(0), c.pushBlobsStat.Request.Load())

	// 2. With EagerPush = true, NewObject should trigger a push.
	c.updateTestConfig(func(cfg *instance.Config) { cfg.EagerPush = true })
	blobData2 := []byte("blob content 2")
	blobHash2 := objects.HashBlobBytes(blobData2)
	require.NoError(t, c.store.WriteBlob(context.Background(), blobHash2, bytes.NewReader(blobData2)))

	c.NewObject(blobHash2, protocol.TypeBlob)
	require.Equal(t, int64(1), c.pushBlobsStat.Request.Load())

	require.Eventually(t, func() bool {
		r, err := mockRemote.GetObject(context.Background(), blobHash2)
		if err == nil {
			_ = r.Close()
			return true
		}
		return false
	}, 5*time.Second, 50*time.Millisecond)
}

type mockFailingABFSClient struct {
	ABFSClient
	err error
}

func (m *mockFailingABFSClient) Version(ctx context.Context) (string, error) {
	return "", m.err
}

func (m *mockFailingABFSClient) Close() error {
	return nil
}

func (c *CacheMan) setTestABFSClient(cli ABFSClient) {
	c.swapABFSClient(cli)
	c.setRemoteState(remoteSetupReady)
}

// updateTestConfig publishes a copy-on-write config update so tests preserve
// the immutable-after-publish invariant on c.config and do not mutate inst.Config.
func (c *CacheMan) updateTestConfig(fn func(*instance.Config)) *instance.Config {
	cfg := *c.getConfig()
	fn(&cfg)
	c.setConfig(&cfg)
	return &cfg
}

func TestCachemanRemoteHealthCheck(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	errFile := filepath.Join(cacheDir, StatusDirName, RemoteErrFileName)
	credsErrFile := filepath.Join(cacheDir, StatusDirName, CredsErrFileName)

	// 1. In LocalOnly mode, no error file should be created
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(0), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(err))

	// 2. Set LocalOnly = false with a failing remote client and no credentials
	// checker -> remote.err created, no creds.err, status ENOTCONN
	c.setCheckCreds(nil)
	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.setTestABFSClient(&mockFailingABFSClient{err: os.ErrDeadlineExceeded})

	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	content, err := os.ReadFile(errFile)
	require.NoError(t, err)
	require.Contains(t, string(content), "timestamp:")
	require.Contains(t, string(content), os.ErrDeadlineExceeded.Error())
	_, err = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(err))

	// 3. Test custom generic CheckCreds function via setCheckCreds
	customErr := errors.New("custom creds validation failed")
	c.setCheckCreds(func(ctx context.Context) error {
		return customErr
	})
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(syscall.ENOKEY), c.HealthStatus())
	credsContent, err := os.ReadFile(credsErrFile)
	require.NoError(t, err)
	require.Contains(t, string(credsContent), "custom creds validation failed")

	// 4. Test health_bypass escape hatch: presence of health_bypass file causes early exit from checkRemoteHealth and status 0
	bypassFile := filepath.Join(cacheDir, StatusDirName, HealthBypassFileName)
	require.NoError(t, os.WriteFile(bypassFile, []byte(""), 0644))
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(0), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(err))

	// Remove health_bypass -> both remote.err and creds.err are produced again, status ENOKEY
	require.NoError(t, os.Remove(bypassFile))
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(syscall.ENOKEY), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.NoError(t, err)
	_, err = os.Stat(credsErrFile)
	require.NoError(t, err)

	// 5. Switch to a healthy remote client -> both error files are deleted upon recovery, status 0
	mockRemote := inmemory.New()
	c.setTestABFSClient(mockRemote)

	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(0), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(err))

	// 6. If error occurs again and then switched to localOnly -> error files are cleaned up, status 0
	c.setTestABFSClient(&mockFailingABFSClient{err: os.ErrDeadlineExceeded})
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(syscall.ENOKEY), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.NoError(t, err)
	_, err = os.Stat(credsErrFile)
	require.NoError(t, err)

	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = true })
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(0), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(err))

	// 7. Test RBE empty blob checking when RBE is configured
	c.updateTestConfig(func(cfg *instance.Config) {
		cfg.LocalOnly = false
		cfg.RBEInstance = "projects/test/instances/default"
		cfg.RBERemote = "remotebuildexecution.googleapis.com:443"
	})
	c.setTestABFSClient(mockRemote)
	c.setCheckCreds(nil)

	// 7a. RBE client uninitialized -> error ENOTCONN
	c.swapARIClient(nil)
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	errContent, err := os.ReadFile(errFile)
	require.NoError(t, err)
	require.Contains(t, string(errContent), "rbe: client not initialized")

	// 7b. RBE client failing on empty blob -> error ENOTCONN
	c.swapARIClient(&mockARIBlobClient{blobs: map[string][]byte{}})
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	errContent, err = os.ReadFile(errFile)
	require.NoError(t, err)
	require.Contains(t, string(errContent), "rbe:")

	// 7c. RBE client returning empty blob -> healthy, error files removed, status 0
	emptyARI := "rbe:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855:0"
	c.swapARIClient(&mockARIBlobClient{blobs: map[string][]byte{emptyARI: {}}})
	_ = c.checkRemoteHealth(context.Background())
	require.Equal(t, int32(0), c.HealthStatus())
	_, err = os.Stat(errFile)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(err))
}

func TestCheckStatusProtocol(t *testing.T) {
	c := &CacheMan{
		printer: &bufferPrinter{},
	}

	conn, serverConn := net.Pipe()
	defer func() { _ = conn.Close() }()

	srvConn := newConnection(c, serverConn)
	defer func() { _ = srvConn.Close() }()
	go func() {
		_ = srvConn.Serve()
	}()

	// 1. When status is 0 (healthy)
	c.setHealthStatusCode(0, "")
	require.NoError(t, protocol.WriteCheckStatusReq(conn, 42))
	resp, err := protocol.ReadCheckStatusResp(conn)
	require.NoError(t, err)
	require.Equal(t, protocol.RequestID(42), resp.RequestID)
	require.Equal(t, protocol.ResultSuccess, resp.Result)
	require.Equal(t, int32(0), resp.ErrorCode)

	// 2. When status is ENOTCONN (remote down)
	c.setHealthStatusCode(int32(syscall.ENOTCONN), "connection refused")
	require.NoError(t, protocol.WriteCheckStatusReq(conn, 43))
	resp, err = protocol.ReadCheckStatusResp(conn)
	require.NoError(t, err)
	require.Equal(t, protocol.RequestID(43), resp.RequestID)
	require.Equal(t, protocol.ResultFailed, resp.Result)
	require.Equal(t, int32(syscall.ENOTCONN), resp.ErrorCode)

	// 3. When status is ENOKEY (creds bad)
	c.setHealthStatusCode(int32(syscall.ENOKEY), "expired creds")
	require.NoError(t, protocol.WriteCheckStatusReq(conn, 44))
	resp, err = protocol.ReadCheckStatusResp(conn)
	require.NoError(t, err)
	require.Equal(t, protocol.RequestID(44), resp.RequestID)
	require.Equal(t, protocol.ResultFailed, resp.Result)
	require.Equal(t, int32(syscall.ENOKEY), resp.ErrorCode)
}

type bufferPrinter struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *bufferPrinter) Printf(format string, a ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fmt.Fprintf(&b.buf, format, a...)
}

func (b *bufferPrinter) Println(a ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fmt.Fprintln(&b.buf, a...)
}

func (b *bufferPrinter) Fatalf(format string, a ...any) {
	b.Printf(format, a...)
}

func (b *bufferPrinter) Fatal(a ...any) {
	b.Println(a...)
}

func (b *bufferPrinter) Close() error {
	return nil
}

func (b *bufferPrinter) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSetHealthStatusCode(t *testing.T) {
	bp := &bufferPrinter{}
	c := &CacheMan{
		printer: bp,
	}

	require.Equal(t, int32(0), c.HealthStatus())

	// Storing a new non-zero value with message prints the transition and message
	c.setHealthStatusCode(int32(syscall.ENOTCONN), "network is down")
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	require.Contains(t, bp.buf.String(), fmt.Sprintf("health status changed from 0 to %d: network is down", syscall.ENOTCONN))

	// Storing the same value does not print again
	bp.buf.Reset()
	c.setHealthStatusCode(int32(syscall.ENOTCONN), "network is down")
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	require.Empty(t, bp.buf.String())

	// Storing another new non-zero value prints the new transition and message
	c.setHealthStatusCode(int32(syscall.ENOKEY), "credentials expired")
	require.Equal(t, int32(syscall.ENOKEY), c.HealthStatus())
	require.Contains(t, bp.buf.String(), fmt.Sprintf("health status changed from %d to %d: credentials expired", syscall.ENOTCONN, syscall.ENOKEY))

	// Storing 0 prints recovery without extra message
	bp.buf.Reset()
	c.setHealthStatusCode(0, "")
	require.Equal(t, int32(0), c.HealthStatus())
	require.Contains(t, bp.buf.String(), fmt.Sprintf("health status changed from %d to 0\n", syscall.ENOKEY))
}

func TestHandleRemoteOkUpdatesHealthStatus(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	errFile := filepath.Join(cacheDir, StatusDirName, RemoteErrFileName)

	// Initially unconnected as set in NewCacheMan
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())

	// Configure healthy mock remote
	c.setTestABFSClient(inmemory.New())

	handler := c.httpHandler()

	// 1. Calling /remote-ok directly should establish healthy status (0) and return 200 OK
	req := httptest.NewRequest("GET", "/remote-ok", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int32(0), c.HealthStatus())
	_, statErr := os.Stat(errFile)
	require.True(t, os.IsNotExist(statErr))

	// 2. Switch to failing remote -> /remote-ok returns 503 and establishes ENOTCONN
	c.setCheckCreds(nil)
	c.setTestABFSClient(&mockFailingABFSClient{err: os.ErrDeadlineExceeded})

	req = httptest.NewRequest("GET", "/remote-ok", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	_, statErr = os.Stat(errFile)
	require.NoError(t, statErr)

	// 3. Switch back to healthy remote -> /remote-ok returns 200 OK, resets status to 0, deletes error file
	c.setTestABFSClient(inmemory.New())

	req = httptest.NewRequest("GET", "/remote-ok", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int32(0), c.HealthStatus())
	_, statErr = os.Stat(errFile)
	require.True(t, os.IsNotExist(statErr))
}

func TestTriggerHealthCheck(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initial status is ENOTCONN
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())

	c.setTestABFSClient(inmemory.New())
	c.activeWorkers.Go(func() { c.remoteHealthWorker(ctx) })

	// Status should still be ENOTCONN before trigger (10s timer hasn't expired)
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())

	// Trigger immediate health check
	c.triggerHealthCheck()

	// Health status should update to 0 promptly without waiting 10s
	require.Eventually(t, func() bool {
		return c.HealthStatus() == 0
	}, 1*time.Second, 10*time.Millisecond)
}

func TestCheckRemoteHealthCanceledContextDoesNotSetENOKEY(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Already canceled

	err = c.checkRemoteHealth(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.NotEqual(t, int32(syscall.ENOKEY), c.HealthStatus())
}

func TestCheckRemoteHealthTimeoutSetsENOTCONNNotENOKEY(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// Failing client returns DeadlineExceeded
	c.setTestABFSClient(&mockFailingABFSClient{err: context.DeadlineExceeded})
	// Check creds that would fail with DeadlineExceeded
	c.setCheckCreds(func(ctx context.Context) error {
		return context.DeadlineExceeded
	})

	err = c.checkRemoteHealth(context.Background())
	require.Error(t, err)
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
}

func TestSingleflightDeduplicatesHealthChecks(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	var callCount atomic.Int32
	mockClient := &mockCountingABFSClient{
		onVersion: func() {
			callCount.Add(1)
			time.Sleep(50 * time.Millisecond)
		},
	}
	c.setTestABFSClient(mockClient)

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.checkRemoteHealth(context.Background())
		}()
	}
	wg.Wait()

	// All 5 concurrent calls should have been deduplicated into 1 underlying check
	require.Equal(t, int32(1), callCount.Load())
}

type mockCountingABFSClient struct {
	ABFSClient
	onVersion func()
}

func (m *mockCountingABFSClient) Version(ctx context.Context) (string, error) {
	if m.onVersion != nil {
		m.onVersion()
	}
	return "1.0", nil
}

func (m *mockCountingABFSClient) Close() error {
	return nil
}

// TestSingleflightDeduplicatesInitDeeptree verifies that concurrent
// InitDeeptree requests for the same tree share a single remote fetch and
// DeepTree compile.
//
// This matters because InitDeeptree is served asynchronously: without the
// singleflight in resolveDeeptree, every caller in a client-side fan-out would
// independently run the full (potentially minutes-long) fetch + compile for the
// same tree. Note that fetchGenericObject does not go through queueFetchReq, so
// it does not benefit from the ingress deduplication used by FetchObject.
func TestSingleflightDeduplicatesInitDeeptree(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()
	require.NotNil(t, c.maps, "maps store must be enabled for InitDeeptree")

	tree := entities.NewHash("0123456789abcdef0123456789abcdef01234567")

	// Hold the first fetch open until every caller has arrived. Without the
	// singleflight all of them reach GetObject, so the miss shows up as a
	// deterministic count rather than as a race.
	var fetchCount atomic.Int32
	release := make(chan struct{})
	c.swapABFSClient(&mockBlockingABFSClient{
		target: tree,
		onGetObject: func() {
			fetchCount.Add(1)
			<-release
		},
	})

	const callers = 8
	errs := make([]error, callers)

	var entered atomic.Int32
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entered.Add(1)
			_, errs[i] = c.resolveDeeptree(tree)
		}()
	}

	// Release the leader only once every caller is running inside
	// resolveDeeptree and the leader has reached the fetch.
	//
	// This is not a perfect barrier: "entered resolveDeeptree" is not the same
	// as "registered as a follower in initDeeptreeGroup.Do" - a few statements
	// still separate the two. The short sleep covers that residual window,
	// which is now bounded by a handful of instructions rather than by whether
	// the follower goroutines have been scheduled at all.
	require.Eventually(t, func() bool {
		return entered.Load() == callers && fetchCount.Load() >= 1
	}, 10*time.Second, 5*time.Millisecond, "expected all callers to reach the shared fetch")
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	require.Equal(t, int32(1), fetchCount.Load(),
		"concurrent InitDeeptree requests for the same tree must share one fetch")
	for i, err := range errs {
		require.Error(t, err, "caller %d should observe the shared fetch failure", i)
	}
}

// mockBlockingABFSClient counts and gates GetObject calls for a single target
// hash, ignoring any unrelated background traffic.
type mockBlockingABFSClient struct {
	ABFSClient
	target      entities.Hash
	onGetObject func()
	onCtx       func(context.Context)
}

func (m *mockBlockingABFSClient) GetObject(ctx context.Context, hash entities.Hash) (remote.ContentReadCloser, error) {
	if hash == m.target {
		if m.onCtx != nil {
			m.onCtx(ctx)
		}
		if m.onGetObject != nil {
			m.onGetObject()
		}
	}
	return nil, errors.New("synthetic fetch failure")
}

func (m *mockBlockingABFSClient) Close() error {
	return nil
}

// TestDeeptreeCompileUsesServerContext pins the context scoping of the shared
// DeepTree compile.
//
// Because the compile runs under a server-wide singleflight, its result is
// handed to every coalesced caller. Scoping it to a caller's connection would
// mean that whichever client happened to arrive first could, by disconnecting,
// fail the fetch for everyone else still waiting. It must equally not run on a
// detached background context, or it would outlive shutdown.
func TestDeeptreeCompileUsesServerContext(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)

	tree := entities.NewHash("0123456789abcdef0123456789abcdef01234567")

	var gotCtx context.Context
	c.swapABFSClient(&mockBlockingABFSClient{
		target: tree,
		onCtx:  func(ctx context.Context) { gotCtx = ctx },
	})

	// Stand up a connection and cancel it, standing in for a client that
	// disconnects while a compile it triggered is still in flight.
	serverConn, clientConn := net.Pipe()
	defer func() { _ = serverConn.Close() }()
	defer func() { _ = clientConn.Close() }()
	conn := newConnection(c, serverConn)
	conn.cancel()
	require.Error(t, conn.ctx.Err(), "precondition: the connection context is canceled")

	_, err = c.resolveDeeptree(tree)
	require.Error(t, err, "expected the synthetic fetch failure")

	require.NotNil(t, gotCtx, "the compile should have reached the remote fetch")
	require.NoError(t, gotCtx.Err(),
		"compile context must stay live even though a connection was canceled")

	require.NoError(t, c.Stop())
	require.ErrorIs(t, gotCtx.Err(), context.Canceled,
		"compile context must be the server context, so shutdown still bounds it")
}

type mockBundledABFSClient struct {
	ABFSClient
	bundledReader remote.BundledReadCloser
}

func (m *mockBundledABFSClient) GetObject(ctx context.Context, hash entities.Hash) (remote.ContentReadCloser, error) {
	return m.bundledReader, nil
}

func (m *mockBundledABFSClient) Close() error {
	return nil
}

func TestFetchGenericObjectBundled(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	mainData := []byte("main blob content")
	mainHash := objects.HashBlobBytes(mainData)
	mainReader := io.NopCloser(bytes.NewReader(append([]byte(fmt.Sprintf("blob %d\x00", len(mainData))), mainData...)))

	var sidecarBlobs []remote.BundledObject
	for i := 0; i < 5; i++ {
		data := []byte(fmt.Sprintf("sidecar blob content %d", i))
		h := objects.HashBlobBytes(data)
		sidecarBlobs = append(sidecarBlobs, remote.BundledObject{Hash: h, Data: data})
	}

	var sidecarObjects []remote.BundledObject
	dt := &gitobjects.DeepTreeObject{
		DeepTree: entities.DeepTree{
			Entries: []*entities.DeepEntry{
				{Name: "file.txt", Hash: sidecarBlobs[0].Hash, Mode: 0644, Size: int64(len(sidecarBlobs[0].Data))},
			},
		},
	}
	require.NoError(t, dt.Encode())
	sidecarObjects = append(sidecarObjects, remote.BundledObject{Hash: dt.Hash, Data: dt.Encoded})

	fromHash := entities.NewHash("1111111111111111111111111111111111111111")
	toHash := entities.NewHash("2222222222222222222222222222222222222222")
	mapResults := []remote.BundledMapResult{{From: fromHash, To: toHash}}

	bundledReader := remote.NewBundledReader(
		remote.NewContentReader(mainReader, ""),
		sidecarBlobs,
		sidecarObjects,
		mapResults,
	)

	c.swapABFSClient(&mockBundledABFSClient{bundledReader: bundledReader})

	objType, _, err := c.fetchGenericObject(context.Background(), mainHash)
	require.NoError(t, err)
	require.Equal(t, "blob", objType)

	// Verify main blob
	hasMain, err := c.store.HasBlob(context.Background(), mainHash)
	require.NoError(t, err)
	require.True(t, hasMain)

	// Verify sidecar blobs
	for _, b := range sidecarBlobs {
		hasBlob, err := c.store.HasBlob(context.Background(), b.Hash)
		require.NoError(t, err)
		require.True(t, hasBlob)
		require.NotNil(t, c.index.Get(b.Hash))
	}

	// Verify sidecar deep tree object
	hasObj, err := c.store.HasObject(context.Background(), dt.Hash)
	require.NoError(t, err)
	require.True(t, hasObj)
	require.NotNil(t, c.index.Get(dt.Hash))

	// Verify map result
	mapped, err := c.maps.Get(fromHash)
	require.NoError(t, err)
	require.Contains(t, mapped, toHash)
}

func TestMaintenanceDiskPassPreservesRemoteObject(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	// 1. Write a blob to the on-disk cache
	blobData := []byte("test blob data for maintenance reconciliation")
	blobHash := objects.HashBlobBytes(blobData)
	require.NoError(t, c.store.WriteBlob(context.Background(), blobHash, bytes.NewReader(blobData)))

	// 2. Put an index entry with Local: false, Remote: true (simulating an evicted entry or in-flight fetch)
	_, _, _, _, err = c.index.Put(blobHash, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Loose:         true,
		Local:         false,
		Remote:        true,
		Size:          uint64(len(blobData)),
		LastAliveTime: time.Now(),
	})
	require.NoError(t, err)

	// Verify before maintenance: file is on disk, index says Local=false
	hasBlob, err := c.store.HasBlob(context.Background(), blobHash)
	require.NoError(t, err)
	require.True(t, hasBlob)

	entBefore := c.index.Get(blobHash)
	require.NotNil(t, entBefore)
	require.False(t, entBefore.Local)
	require.True(t, entBefore.Remote)

	// 3. Reconcile the on-disk blob
	c.reconcileDiskObject(blobHash, protocol.TypeBlob, map[entities.Hash]struct{}{})

	// 4. Verify after maintenance:
	// - File was NOT deleted from disk!
	hasBlobAfter, err := c.store.HasBlob(context.Background(), blobHash)
	require.NoError(t, err)
	require.True(t, hasBlobAfter, "file must not be deleted by maintenance")

	// - Index entry is updated to Local=true and Remote=true
	entAfter := c.index.Get(blobHash)
	require.NotNil(t, entAfter)
	require.True(t, entAfter.Local, "entry must be restored to Local=true")
	require.True(t, entAfter.Remote, "entry must preserve Remote=true")

	// - LRU size must track the restored entry
	require.Greater(t, c.index.LRUSize(), int64(0), "restored remote entry must be tracked in LRU")
}

type hookOnGetIndex struct {
	EmptyIndex
	onGet func(hash entities.Hash)
}

func (h *hookOnGetIndex) Get(hash entities.Hash) *IndexEntry {
	if h.onGet != nil {
		h.onGet(hash)
	}
	return &IndexEntry{
		EntryType: EntryTypeBlob,
		Loose:     true,
		Local:     true,
		Remote:    true,
	}
}

func TestObjectsInDirIgnoresMissingFiles(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	// 1. Create valid blob files and a tmp* staging file in the same shard directory.
	blobData := []byte("valid blob")
	blobHash := objects.HashBlobBytes(blobData)
	shardDir := filepath.Join(cacheDir, "blobs", blobHash.String()[:3])
	require.NoError(t, os.MkdirAll(shardDir, 0755))
	validBlobPath := filepath.Join(shardDir, blobHash.String()[3:])
	require.NoError(t, os.WriteFile(validBlobPath, blobData, 0644))

	// Create both a persistent tmp* file and a transient tmp* file that gets unlinked
	// after readDirNames snapshots the shard directory but before cwalk lstats it.
	keptTmpPath := filepath.Join(shardDir, "tmp111111111")
	require.NoError(t, os.WriteFile(keptTmpPath, []byte("staging"), 0644))
	transientTmpPath := filepath.Join(shardDir, "tmp504464806")
	require.NoError(t, os.WriteFile(transientTmpPath, []byte("transient staging"), 0644))

	c := &CacheMan{
		index: &hookOnGetIndex{
			onGet: func(hash entities.Hash) {
				_ = os.Remove(transientTmpPath)
			},
		},
	}
	c.setConfig(&instance.Config{CacheDir: cacheDir})

	// 2. Scan directory - must find the valid blob, ignore tmp* files, and not fail with "Broken symlink".
	objs, err := c.maintenanceWalkDir("blobs", protocol.TypeBlob, map[entities.Hash]struct{}{blobHash: {}})
	require.NoError(t, err)
	require.Len(t, objs, 1)
	require.Contains(t, objs, blobHash)

	// 3. Scanning a missing directory where lstat returns (nil, ENOENT) must also not return "Broken symlink".
	emptyObjs, err := c.maintenanceWalkDir("aris", protocol.TypeARI, map[entities.Hash]struct{}{})
	require.NoError(t, err)
	require.Empty(t, emptyObjs)
}

type mockBundledRemote struct {
	*inmemory.InMemoryServer
	bundledBlobs   []remote.BundledObject
	bundledObjects []remote.BundledObject
}

func (m *mockBundledRemote) GetObject(ctx context.Context, hash entities.Hash) (remote.ContentReadCloser, error) {
	rc, err := m.InMemoryServer.GetObject(ctx, hash)
	if err != nil {
		return nil, err
	}
	return remote.NewBundledReader(rc, m.bundledBlobs, m.bundledObjects, nil), nil
}

func TestCachemanFetchGenericObjectBundledBatchIndex(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	ctx := context.Background()
	mockServer := inmemory.New()

	// Create sidecar blob
	sideBlobData := []byte("sidecar-blob-content")
	var sideBlobBuf bytes.Buffer
	require.NoError(t, objects.WriteHeader(&sideBlobBuf, "blob", int64(len(sideBlobData))))
	sideBlobBuf.Write(sideBlobData)
	sideBlobDataWithHdr := sideBlobBuf.Bytes()
	sideBlobHash := objects.HashBytes(sideBlobDataWithHdr)
	require.NoError(t, mockServer.PutObject(ctx, sideBlobHash, remote.NewReaderFromBytes(sideBlobDataWithHdr)))

	// Create sidecar tree
	var treeContent bytes.Buffer
	_, _ = fmt.Fprintf(&treeContent, "%o test.txt\x00", 0100644)
	treeContent.Write(sideBlobHash[:])
	treeRaw := treeContent.Bytes()

	var treeObjBuf bytes.Buffer
	require.NoError(t, objects.WriteHeader(&treeObjBuf, "tree", int64(len(treeRaw))))
	treeObjBuf.Write(treeRaw)
	sideTreeData := treeObjBuf.Bytes()
	sideTreeHash := objects.HashBytes(sideTreeData)
	require.NoError(t, mockServer.PutObject(ctx, sideTreeHash, remote.NewReaderFromBytes(sideTreeData)))

	// Create main object
	mainData := []byte("main-blob-content")
	var mainBlobBuf bytes.Buffer
	require.NoError(t, objects.WriteHeader(&mainBlobBuf, "blob", int64(len(mainData))))
	mainBlobBuf.Write(mainData)
	mainBlobData := mainBlobBuf.Bytes()
	mainHash := objects.HashBytes(mainBlobData)
	require.NoError(t, mockServer.PutObject(ctx, mainHash, remote.NewReaderFromBytes(mainBlobData)))

	bundledClient := &mockBundledRemote{
		InMemoryServer: mockServer,
		bundledBlobs: []remote.BundledObject{
			{Hash: sideBlobHash, Data: sideBlobData},
		},
		bundledObjects: []remote.BundledObject{
			{Hash: sideTreeHash, Data: sideTreeData},
		},
	}

	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.swapABFSClient(bundledClient)

	// Fetch main object which returns bundled reader with sidecars
	objType, _, err := c.fetchGenericObject(ctx, mainHash)
	require.NoError(t, err)
	require.Equal(t, "blob", objType)

	// Verify sidecar blob is in store and index
	hasBlob, err := c.store.HasBlob(ctx, sideBlobHash)
	require.NoError(t, err)
	require.True(t, hasBlob)

	blobEntry := c.index.Get(sideBlobHash)
	require.NotNil(t, blobEntry)
	require.True(t, blobEntry.Remote)
	require.Equal(t, EntryTypeBlob, blobEntry.EntryType)

	// Verify sidecar tree is in store and index
	hasTree, err := c.store.HasObject(ctx, sideTreeHash)
	require.NoError(t, err)
	require.True(t, hasTree)

	treeEntry := c.index.Get(sideTreeHash)
	require.NotNil(t, treeEntry)
	require.True(t, treeEntry.Remote)
	require.Equal(t, EntryTypeTree, treeEntry.EntryType)
}

func TestPendingAddSuppressesEagerPush(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()
	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })

	h := hashOf("pending-add-test-blob")

	// 1. When hash is in pendingAdd, adding local object treats it as remote
	c.pendingAdd.Add(h)

	notifyRemote, err := c.addObjectToIndexWithSize(h, EntryTypeBlob, false, 4096)
	require.NoError(t, err)
	// Must NOT notify remote (eager-push is suppressed)
	require.False(t, notifyRemote)

	// BadgerDB must already reflect Remote: true
	entry := c.index.Get(h)
	require.NotNil(t, entry)
	require.True(t, entry.Remote)

	// 2. Clear pendingAdd, simulated by indexObjectsWorker finishing
	c.pendingAdd.Remove(h)

	// Subsequent local additions still see Remote: true in BadgerDB
	notifyRemote2, err := c.addObjectToIndexWithSize(h, EntryTypeBlob, false, 4096)
	require.NoError(t, err)
	require.False(t, notifyRemote2)

	// 3. A completely new object not in pendingAdd notifies remote
	hNew := hashOf("brand-new-local-blob")
	notifyRemoteNew, err := c.addObjectToIndexWithSize(hNew, EntryTypeBlob, false, 4096)
	require.NoError(t, err)
	require.True(t, notifyRemoteNew)

	entryNew := c.index.Get(hNew)
	require.NotNil(t, entryNew)
	require.False(t, entryNew.Remote)
}

type dedupMockARIBlobClient struct {
	blobs        map[string][]byte
	fetchCount   atomic.Int32
	fetchStarted chan struct{}
	fetchBlock   chan struct{}
	once         sync.Once
}

func (m *dedupMockARIBlobClient) Close() error { return nil }

func (m *dedupMockARIBlobClient) FetchBlob(ctx context.Context, ari string) (remote.ContentReadCloser, error) {
	m.fetchCount.Add(1)
	m.once.Do(func() {
		if m.fetchStarted != nil {
			close(m.fetchStarted)
		}
	})
	if m.fetchBlock != nil {
		select {
		case <-m.fetchBlock:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	data, ok := m.blobs[ari]
	if !ok {
		return nil, entities.ErrEntryNotFound
	}
	return remote.NewReaderFromBytes(data), nil
}

func TestFetchIngressDeduplication(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	ariStr := "rbe:deduptest:1234"
	ariPayload := []byte("deduplicated ari content")

	mockARI := &dedupMockARIBlobClient{
		blobs: map[string][]byte{
			ariStr: ariPayload,
		},
		fetchStarted: make(chan struct{}),
		fetchBlock:   make(chan struct{}),
	}
	c.swapARIClient(mockARI)

	const phase1Callers = 10
	const phase2Callers = 10
	const totalCallers = phase1Callers + phase2Callers

	var allCallbacksDone sync.WaitGroup
	allCallbacksDone.Add(totalCallers)

	errs := make([]error, totalCallers)

	// Phase 1: Call FetchARI while worker is NOT yet running (queued in heap)
	var phase1Done sync.WaitGroup
	for i := 0; i < phase1Callers; i++ {
		phase1Done.Add(1)
		go func(idx int) {
			defer phase1Done.Done()
			c.FetchARI(ariStr, defaultFetchPriority, func(err error) {
				errs[idx] = err
				allCallbacksDone.Done()
			})
		}(i)
	}
	phase1Done.Wait()

	// Ingress deduplication should ensure only 1 item entered the queue
	require.Equal(t, int64(1), c.fetchARIsStat.Input.Load(), "Input stat should only increment once for deduplicated requests in heap")

	// Start fetch worker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.activeWorkers.Go(func() { c.fetchObjectsWorker(ctx) })

	// Wait until the worker pops the request and begins fetching
	select {
	case <-mockARI.fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker to start fetch")
	}

	// Phase 2: Call FetchARI while the worker is actively in-flight (blocked on fetchBlock)
	var phase2Done sync.WaitGroup
	for i := phase1Callers; i < totalCallers; i++ {
		phase2Done.Add(1)
		go func(idx int) {
			defer phase2Done.Done()
			c.FetchARI(ariStr, defaultFetchPriority, func(err error) {
				errs[idx] = err
				allCallbacksDone.Done()
			})
		}(i)
	}
	phase2Done.Wait()

	// Ingress deduplication should still ensure only 1 item entered the queue
	require.Equal(t, int64(1), c.fetchARIsStat.Input.Load(), "Input stat should remain 1 when requests arrive while in-flight")

	// Now unblock the in-flight fetch
	close(mockARI.fetchBlock)

	// Wait for all callbacks across both phases to complete
	done := make(chan struct{})
	go func() {
		allCallbacksDone.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for callbacks to finish")
	}

	// Verify all callbacks succeeded without errors
	for i := 0; i < totalCallers; i++ {
		require.NoError(t, errs[i], "caller %d returned error", i)
	}

	// Assertions on stats and remote call counts
	require.Equal(t, int64(1), c.fetchARIsStat.Input.Load(), "Input should be 1")
	require.Equal(t, int64(1), c.fetchARIsStat.Output.Load(), "Output should be 1")
	require.Equal(t, int32(1), mockARI.fetchCount.Load(), "Remote FetchBlob should be called exactly once")

	// Verify content on disk
	ariHash := entities.Hash(sha1.Sum([]byte(ariStr)))
	has, err := c.store.HasARI(ctx, ariHash)
	require.NoError(t, err)
	require.True(t, has)

	r, err := c.store.OpenARI(ctx, ariHash)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	content, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, ariPayload, content)
}

func TestFetchIngressPriorityPromotion(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	ariSlowPrefetch := "rbe:slow-prefetch:0"
	ariPromoted := "rbe:promoted:1"
	ariMedium := "rbe:medium:2"

	unblockSlowFetches := make(chan struct{})
	var fetchOrderMu sync.Mutex
	var fetchOrder []string
	c.swapARIClient(&orderRecordingARIClient{
		blobs: map[string][]byte{
			ariSlowPrefetch: []byte("slow prefetch payload"),
			ariPromoted:     []byte("promoted payload"),
			ariMedium:       []byte("medium payload"),
		},
		onFetch: func(ari string) {
			fetchOrderMu.Lock()
			fetchOrder = append(fetchOrder, ari)
			fetchOrderMu.Unlock()
			// Simulate slow/backlog fetches for non-promoted items: if either of these
			// is popped before ariPromoted, the worker blocks here and starves ariPromoted.
			if ari != ariPromoted {
				<-unblockSlowFetches
			}
		},
	})

	var promotedWG sync.WaitGroup
	promotedWG.Add(3)
	var backgroundWG sync.WaitGroup
	backgroundWG.Add(2)

	const prefetchPriority = 0.5

	// 1. Queue an earlier prefetch (0.5) ahead of ariPromoted in FIFO order.
	c.FetchARI(ariSlowPrefetch, prefetchPriority, func(err error) {
		require.NoError(t, err)
		backgroundWG.Done()
	})
	// 2. Queue ariPromoted as a low-priority prefetch (0.5) behind ariSlowPrefetch.
	c.FetchARI(ariPromoted, prefetchPriority, func(err error) {
		require.NoError(t, err)
		promotedWG.Done()
	})
	// 3. Queue ariMedium at a higher priority (0.8) than the initial prefetch.
	c.FetchARI(ariMedium, gitPrefetchPriority, func(err error) {
		require.NoError(t, err)
		backgroundWG.Done()
	})
	// 4. Request ariPromoted on-demand (1.0): should coalesce and promote its priority
	// above both ariMedium (0.8) and the earlier ariSlowPrefetch (0.5).
	c.FetchARI(ariPromoted, defaultFetchPriority, func(err error) {
		require.NoError(t, err)
		promotedWG.Done()
	})
	// 5. Subsequent low-priority request (0.5) for ariPromoted must not downgrade its priority.
	c.FetchARI(ariPromoted, prefetchPriority, func(err error) {
		require.NoError(t, err)
		promotedWG.Done()
	})

	require.Equal(t, int64(3), c.fetchARIsStat.Input.Load(), "only 3 unique ARIs should be queued")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.activeWorkers.Go(func() { c.fetchObjectsWorker(ctx) })

	// Without priority promotion, the worker would pop ariMedium (0.8) or ariSlowPrefetch (earlier 0.5)
	// first, block on unblockSlowFetches, and starve ariPromoted until timeout.
	promotedDone := make(chan struct{})
	go func() {
		promotedWG.Wait()
		close(promotedDone)
	}()
	select {
	case <-promotedDone:
	case <-time.After(2 * time.Second):
		close(unblockSlowFetches)
		t.Fatal("ariPromoted was starved behind lower-priority fetches")
	}

	// Now allow the remaining medium/low-priority fetches to complete.
	close(unblockSlowFetches)
	backgroundWG.Wait()

	fetchOrderMu.Lock()
	defer fetchOrderMu.Unlock()
	require.Equal(t, []string{ariPromoted, ariMedium, ariSlowPrefetch}, fetchOrder, "promoted request must be popped before medium and earlier low-priority requests")
}

type orderRecordingARIClient struct {
	blobs   map[string][]byte
	onFetch func(ari string)
}

func (m *orderRecordingARIClient) Close() error { return nil }

func (m *orderRecordingARIClient) FetchBlob(ctx context.Context, ari string) (remote.ContentReadCloser, error) {
	if m.onFetch != nil {
		m.onFetch(ari)
	}
	data, ok := m.blobs[ari]
	if !ok {
		return nil, entities.ErrEntryNotFound
	}
	return remote.NewReaderFromBytes(data), nil
}

type capturingPrinter struct {
	mu   sync.Mutex
	logs []string
}

func (p *capturingPrinter) Printf(format string, v ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.logs = append(p.logs, fmt.Sprintf(format, v...))
}

func (p *capturingPrinter) Println(v ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.logs = append(p.logs, fmt.Sprintln(v...))
}

func (p *capturingPrinter) Fatalf(format string, v ...any) {
	p.Printf(format, v...)
}

func (p *capturingPrinter) Fatal(v ...any) {
	p.Println(v...)
}

func (p *capturingPrinter) Close() error {
	return nil
}

func (p *capturingPrinter) contains(substr string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, line := range p.logs {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

func TestMaintenanceAndEvictionRace(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	evictThreshold := uint64(1000)
	flagsConfig := &instance.ConfigOptional{
		CacheDir:       &cacheDir,
		LogDir:         &logDir,
		LocalOnly:      &trueVal,
		EnableIndex:    &trueVal,
		EvictThreshold: &evictThreshold,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	origPrinter := c.printer
	defer func() {
		c.printer = origPrinter
		require.NoError(t, c.Stop())
	}()

	printer := &capturingPrinter{}
	c.printer = printer

	// 1. Verify that missing files during maintenanceDiskPass (Local=false, Remote=true)
	// do not log "failed to restore local entry" when the file was already unlinked.
	evictedHash := objects.HashBlobBytes([]byte("already-unlinked-evicted-blob"))
	_, _, _, _, err = c.index.Put(evictedHash, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Loose:         true,
		Local:         false,
		Remote:        true,
		Size:          100,
		LastAliveTime: time.Now(),
	})
	require.NoError(t, err)

	c.reconcileDiskObject(evictedHash, protocol.TypeBlob, map[entities.Hash]struct{}{})
	require.False(t, printer.contains("failed to restore local entry"), "must not log error when evicted file is already missing on disk")

	// 2. Verify that LockEviction blocks background eviction while held, and triggers eviction upon unlock.
	unlock := c.index.LockEviction()

	// Add blobs exceeding the 90% background trigger (900 bytes out of 1000) while LockEviction is held.
	for idx := range 5 {
		data := []byte(fmt.Sprintf("blob-content-%d", idx))
		h := objects.HashBlobBytes(data)
		require.NoError(t, c.store.WriteBlob(context.Background(), h, bytes.NewReader(data)))
		_, _, _, _, err := c.index.Put(h, &IndexEntry{
			EntryType:     EntryTypeBlob,
			Loose:         true,
			Local:         true,
			Remote:        true,
			Size:          200,
			LastAliveTime: time.Now(),
		})
		require.NoError(t, err)
	}

	// Eviction must not have run while LockEviction is held.
	require.Equal(t, int64(0), c.index.EvictCount(), "eviction must be blocked while LockEviction is held")

	// Releasing LockEviction should automatically re-evaluate and trigger background eviction.
	unlock()
	require.Eventually(t, func() bool {
		return c.index.EvictCount() > 0
	}, 5*time.Second, 10*time.Millisecond, "eviction should trigger automatically once LockEviction is released")

	// 3. Verify that maintenanceWork removes index entries for files deleted off disk outside of cacheman,
	// while keeping index entries for files still present on disk.
	keptData := []byte("blob-kept-on-disk")
	keptHash := objects.HashBlobBytes(keptData)
	require.NoError(t, c.store.WriteBlob(context.Background(), keptHash, bytes.NewReader(keptData)))
	_, _, _, _, err = c.index.Put(keptHash, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Loose:         true,
		Local:         true,
		Remote:        true,
		Size:          uint64(len(keptData)),
		LastAliveTime: time.Now(),
	})
	require.NoError(t, err)

	userDeletedData := []byte("blob-deleted-by-user-off-disk")
	userDeletedHash := objects.HashBlobBytes(userDeletedData)
	require.NoError(t, c.store.WriteBlob(context.Background(), userDeletedHash, bytes.NewReader(userDeletedData)))
	_, _, _, _, err = c.index.Put(userDeletedHash, &IndexEntry{
		EntryType:     EntryTypeBlob,
		Loose:         true,
		Local:         true,
		Remote:        true,
		Size:          uint64(len(userDeletedData)),
		LastAliveTime: time.Now(),
	})
	require.NoError(t, err)

	// Simulate user manually deleting the file from disk outside of cacheman.
	require.NoError(t, c.store.RemoveBlob(context.Background(), userDeletedHash))

	// 4. Verify that trees in objects/ (both unindexed and Remote=false) are reconciled as EntryTypeTree.
	var treeContent bytes.Buffer
	_, _ = fmt.Fprintf(&treeContent, "%o file.txt\x00", 0100644)
	treeContent.Write(keptHash[:])
	treeRaw := treeContent.Bytes()

	var treeObjBuf bytes.Buffer
	require.NoError(t, objects.WriteHeader(&treeObjBuf, "tree", int64(len(treeRaw))))
	treeObjBuf.Write(treeRaw)
	treeData := treeObjBuf.Bytes()
	treeHash := objects.HashBytes(treeData)
	require.NoError(t, c.store.PutTree(context.Background(), treeHash, treeData, entities.TreeMeta{Sizes: []int64{int64(len(keptData))}}))

	require.NoError(t, c.maintenanceWork())

	require.Nil(t, c.index.Get(userDeletedHash), "entry deleted off disk by user must be removed from index by maintenanceWork")
	require.NotNil(t, c.index.Get(keptHash), "entry still present on disk must be retained in index by maintenanceWork")
	treeEnt := c.index.Get(treeHash)
	require.NotNil(t, treeEnt, "unindexed tree on disk must be indexed by maintenanceWork")
	require.Equal(t, EntryTypeTree, treeEnt.EntryType, "tree in objects/ must be reconciled as EntryTypeTree")

	// Re-running maintenance when treeEnt exists with Remote=false must also preserve EntryTypeTree.
	require.NoError(t, c.maintenanceWork())
	treeEntAfter := c.index.Get(treeHash)
	require.NotNil(t, treeEntAfter)
	require.Equal(t, EntryTypeTree, treeEntAfter.EntryType, "existing tree entry must retain EntryTypeTree across maintenance")

	// 5. Verify that clean(req.Hashes) removes both the index entry and the on-disk file,
	// so subsequent maintenanceWork does not re-index the cleaned hash.
	require.NoError(t, c.clean(protocol.CleanReq{Hashes: []string{keptHash.String()}}))
	require.Nil(t, c.index.Get(keptHash), "clean must remove hash from index")
	hasKept, err := c.store.HasBlob(context.Background(), keptHash)
	require.NoError(t, err)
	require.False(t, hasKept, "clean must remove blob file from disk when EnableIndex is true")
	require.NoError(t, c.maintenanceWork())
	require.Nil(t, c.index.Get(keptHash), "cleaned hash must not be resurrected by subsequent maintenance")

	// 6. Verify that clean(req.Aris) removes both the index entry and the on-disk ARI file,
	// and that package-level clean(cacheDir) also cleans the aris directory.
	ariData := []byte("ari-content-to-clean")
	ariHash := objects.HashBlobBytes(ariData)
	require.NoError(t, c.store.WriteARI(context.Background(), ariHash, bytes.NewReader(ariData)))
	_, _, _, _, err = c.index.Put(ariHash, &IndexEntry{
		EntryType:     EntryTypeARI,
		Loose:         true,
		Local:         true,
		Remote:        true,
		Size:          uint64(len(ariData)),
		LastAliveTime: time.Now(),
	})
	require.NoError(t, err)

	require.NoError(t, c.clean(protocol.CleanReq{Aris: true}))
	require.Nil(t, c.index.Get(ariHash), "clean(Aris: true) must remove ARI hash from index")
	hasARI, err := c.store.HasARI(context.Background(), ariHash)
	require.NoError(t, err)
	require.False(t, hasARI, "clean(Aris: true) must remove ARI file from disk")
	require.NoError(t, c.maintenanceWork())
	require.Nil(t, c.index.Get(ariHash), "cleaned ARI hash must not be resurrected by subsequent maintenance")

	// Verify offline clean(rootDir) removes ARI files while preserving shard directories.
	offlineRoot := t.TempDir()
	offlineARIShard := filepath.Join(offlineRoot, "aris", "abc")
	require.NoError(t, os.MkdirAll(offlineARIShard, 0755))
	offlineARIFile := filepath.Join(offlineARIShard, "def0123456789abcdef0123456789abcdef01")
	require.NoError(t, os.WriteFile(offlineARIFile, []byte("offline-ari"), 0644))
	require.NoError(t, clean(offlineRoot))
	_, err = os.Stat(offlineARIFile)
	require.True(t, entities.IsNotExist(err), "clean(rootDir) must remove regular files under aris/")
	_, err = os.Stat(offlineARIShard)
	require.NoError(t, err, "clean(rootDir) must preserve aris shard directories")
}

func TestCachemanXchgRefMismatchHTTP(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	mockRemote := inmemory.New()
	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.swapABFSClient(mockRemote)
	c.setupDAGSync(context.Background(), c.getConfig(), true)
	go func() {
		_ = c.httpServer.Serve(c.httpSocket)
	}()

	// Seed the empty dir object on the mock remote so link validation succeeds.
	require.NoError(t, mockRemote.PutObject(context.Background(), entities.EmptyDirHash, remote.NewReaderFromBytes(entities.EmptyDirContent)))

	httpClient := client.NewHTTPClient(cacheDir)

	// 1. Initial XchgRef from ZeroHash -> EmptyDirHash succeeds.
	err = httpClient.XchgRef(context.Background(), "myserver", "myproject", "refs/heads/main", entities.EmptyDirHash, entities.ZeroHash, true)
	require.NoError(t, err)

	// 2. XchgRef with stale Current (ZeroHash) fails with typed *entities.ErrRefMismatch over HTTP.
	err = httpClient.XchgRef(context.Background(), "myserver", "myproject", "refs/heads/main", entities.EmptyDirHash, entities.ZeroHash, true)
	var mismatchErr *entities.ErrRefMismatch
	require.ErrorAs(t, err, &mismatchErr)
	require.Equal(t, "refs/heads/main", mismatchErr.Ref)
	require.Equal(t, entities.ZeroHash, mismatchErr.Current)
	require.Equal(t, entities.EmptyDirHash, mismatchErr.Actual)
}

type blockingRemoteProvider struct {
	remote.RemoteCloser
	blockGetRefs     bool
	getRefsCtxErr    chan error
	blockSearchRefs  bool
	searchRefsCtxErr chan error
	writeEntered     chan struct{}
	releaseWrite     chan struct{}
}

func (b *blockingRemoteProvider) notifyWriteEntered() {
	if b.writeEntered != nil {
		select {
		case b.writeEntered <- struct{}{}:
		default:
		}
	}
}

func (b *blockingRemoteProvider) GetRefs(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error) {
	if b.blockGetRefs {
		<-ctx.Done()
		select {
		case b.getRefsCtxErr <- ctx.Err():
		default:
		}
		return nil, ctx.Err()
	}
	return b.RemoteCloser.GetRefs(ctx, server, project, refs)
}

func (b *blockingRemoteProvider) SearchRefs(ctx context.Context, server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
	if b.blockSearchRefs {
		<-ctx.Done()
		select {
		case b.searchRefsCtxErr <- ctx.Err():
		default:
		}
		return nil, ctx.Err()
	}
	return b.RemoteCloser.SearchRefs(ctx, server, project, refPrefix, limit)
}

func (b *blockingRemoteProvider) PutRefs(ctx context.Context, server, project string, refs []entities.RefHash) error {
	b.notifyWriteEntered()
	select {
	case <-b.releaseWrite:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.RemoteCloser.PutRefs(ctx, server, project, refs)
}

func (b *blockingRemoteProvider) XchgRef(ctx context.Context, server, project, ref string, desired, current entities.Hash) error {
	b.notifyWriteEntered()
	select {
	case <-b.releaseWrite:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.RemoteCloser.XchgRef(ctx, server, project, ref, desired, current)
}

func (b *blockingRemoteProvider) XchgRefs(ctx context.Context, server, project string, refs []entities.RefXchg) error {
	b.notifyWriteEntered()
	select {
	case <-b.releaseWrite:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.RemoteCloser.XchgRefs(ctx, server, project, refs)
}

func TestCachemanRefContextCancellationHTTP(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	mockRemote := &blockingRemoteProvider{
		RemoteCloser:     inmemory.New(),
		blockGetRefs:     true,
		getRefsCtxErr:    make(chan error, 1),
		blockSearchRefs:  true,
		searchRefsCtxErr: make(chan error, 1),
		releaseWrite:     make(chan struct{}),
	}

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()
	defer close(mockRemote.releaseWrite)

	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.swapABFSClient(mockRemote)
	c.setupDAGSync(context.Background(), c.getConfig(), true)
	go func() {
		_ = c.httpServer.Serve(c.httpSocket)
	}()

	require.NoError(t, mockRemote.PutObject(context.Background(), entities.EmptyDirHash, remote.NewReaderFromBytes(entities.EmptyDirContent)))

	httpClient := client.NewHTTPClient(cacheDir)

	// 1. GetRefs cancels promptly when client context expires and cancels remote GetRefs.
	getCtx, getCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer getCancel()
	start := time.Now()
	_, err = httpClient.GetRefs(getCtx, "myserver", "myproject", []string{"refs/heads/main"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
	select {
	case remoteErr := <-mockRemote.getRefsCtxErr:
		require.ErrorIs(t, remoteErr, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server-side GetRefs context cancellation")
	}

	// 2. SearchRefs cancels promptly when client context expires and cancels remote SearchRefs.
	searchCtx, searchCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer searchCancel()
	start = time.Now()
	_, err = httpClient.SearchRefs(searchCtx, "myserver", "myproject", "refs/heads/", 10)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
	select {
	case remoteErr := <-mockRemote.searchRefsCtxErr:
		require.ErrorIs(t, remoteErr, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server-side SearchRefs context cancellation")
	}

	// 3. PutRefs returns promptly when client context expires instead of waiting for RefUpdateTimeout (5m).
	putCtx, putCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer putCancel()
	start = time.Now()
	err = httpClient.PutRefs(putCtx, "myserver", "myproject", []entities.RefHash{
		{Ref: "refs/heads/put", Hash: entities.EmptyDirHash},
	}, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)

	// 4. XchgRef returns promptly when client context expires instead of waiting for RefUpdateTimeout (5m).
	xchgCtx, xchgCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer xchgCancel()
	start = time.Now()
	err = httpClient.XchgRef(xchgCtx, "myserver", "myproject", "refs/heads/main", entities.EmptyDirHash, entities.ZeroHash, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)

	// 5. XchgRefs also returns promptly when client context expires.
	xchgsCtx, xchgsCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer xchgsCancel()
	start = time.Now()
	err = httpClient.XchgRefs(xchgsCtx, "myserver", "myproject", []entities.RefXchg{
		{Ref: "refs/heads/other", Current: entities.ZeroHash, Desired: entities.EmptyDirHash},
	}, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestCachemanPersistentRefs(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	mockRemote := inmemory.New()
	c, err := New(inst, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Set up remote client and dagsync
	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c.swapABFSClient(mockRemote)
	c.setupDAGSync(ctx, c.getConfig(), true)

	handler := c.httpHandler()

	makeRequest := func(method, path string, body any, resp interface{}) int {
		var reqBody io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			require.NoError(t, err)
			reqBody = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "http://localhost"+path, reqBody)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code == http.StatusOK && resp != nil {
			err := json.NewDecoder(w.Body).Decode(resp)
			require.NoError(t, err)
		}
		return w.Code
	}

	h1 := entities.EmptyDirHash
	refName := "refs/abfs/ws/user/alice/my-ws"

	// 1. Test XchgRef persists to local store and updates remote
	{
		xchgReq := protocol.XchgRefReq{
			Server:   "myserver",
			Project:  "myproject",
			Ref:      refName,
			Current:  entities.ZeroHash.String(),
			Desired:  h1.String(),
			Blocking: true,
		}
		var xchgResp bool
		code := makeRequest("POST", "/xchg-ref", xchgReq, &xchgResp)
		require.Equal(t, http.StatusOK, code)
		require.True(t, xchgResp)

		// Verify ref exists in remote
		remoteHashes, err := mockRemote.GetRefs(context.Background(), "myserver", "myproject", []string{refName})
		require.NoError(t, err)
		require.Equal(t, []entities.Hash{h1}, remoteHashes)
	}

	// 2. Write refName2, refName3 to the persistent ref store directly rather than through cacheman.
	// This should get consumed and pushed on restart.
	// Also test restart coalescing: ZeroHash -> h1 followed by h1 -> h2 coalesces to ZeroHash -> h2 on restart.
	h2 := entities.EmptyFileHash
	refName2 := "refs/abfs/ws/user/alice/my-ws2"
	require.NoError(t, c.refs.Put("myserver", "myproject", []entities.RefXchg{
		{Ref: refName2, Current: entities.ZeroHash, Desired: h1},
	}))
	require.NoError(t, c.refs.Put("myserver", "myproject", []entities.RefXchg{
		{Ref: refName2, Current: h1, Desired: h2},
	}))

	// Query /get-refs should return h2 for refName2
	{
		getReq := protocol.GetRefsReq{
			Server:  "myserver",
			Project: "myproject",
			Refs:    []string{refName2},
		}
		var hashes []string
		code := makeRequest("POST", "/get-refs", getReq, &hashes)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, []string{h2.String()}, hashes)
	}

	// Query /search-refs should return both refName and refName2
	{
		searchReq := protocol.SearchRefsReq{
			Server:    "myserver",
			Project:   "myproject",
			RefPrefix: "refs/abfs/ws/user/alice",
		}
		var searchResp []protocol.ProjectRefHash
		code := makeRequest("POST", "/search-refs", searchReq, &searchResp)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, searchResp, 2)
	}

	// Pending local deletion (Desired == ZeroHash) should hide refName from /search-refs
	{
		require.NoError(t, c.refs.Put("myserver", "myproject", []entities.RefXchg{
			{Ref: refName, Current: h1, Desired: entities.ZeroHash},
		}))
		searchReq := protocol.SearchRefsReq{
			Server:    "myserver",
			Project:   "myproject",
			RefPrefix: "refs/abfs/ws/user/alice",
		}
		var searchResp []protocol.ProjectRefHash
		code := makeRequest("POST", "/search-refs", searchReq, &searchResp)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, searchResp, 1)
		require.Equal(t, refName2, searchResp[0].Ref)

		require.NoError(t, c.refs.Discard("myserver", "myproject", []entities.RefXchg{
			{Ref: refName, Current: h1, Desired: entities.ZeroHash},
		}))
	}

	refName3 := "refs/abfs/ws/user/alice/my-ws3"
	// Query /search-refs with empty project should search across all projects and preserve Project names
	{
		require.NoError(t, c.refs.Put("myserver", "myproject2", []entities.RefXchg{
			{Ref: refName3, Current: entities.ZeroHash, Desired: h2},
		}))
		searchReq := protocol.SearchRefsReq{
			Server:    "myserver",
			Project:   "",
			RefPrefix: "refs/abfs/ws/user/alice",
		}
		var searchResp []protocol.ProjectRefHash
		code := makeRequest("POST", "/search-refs", searchReq, &searchResp)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, searchResp, 3)

		projects := make(map[string]bool)
		for _, r := range searchResp {
			projects[r.Project] = true
		}
		require.True(t, projects["myproject"])
		require.True(t, projects["myproject2"])
	}

	// Also inject a conflicting pending ref (refNameConflict expects Current=h1, but remote has ZeroHash)
	// On startup rehydration, remote will reject it with ErrRefMismatch and cacheman should discard it from c.refs.
	refNameConflict := "refs/abfs/ws/user/alice/my-ws-conflict"
	require.NoError(t, c.refs.Put("myserver", "myproject", []entities.RefXchg{
		{Ref: refNameConflict, Current: h1, Desired: h2},
	}))

	// Stop cacheman
	require.NoError(t, c.Stop())

	// 3. Restart cacheman to test startup rehydration
	// The refName2 and refName3 injection should push through, and refNameConflict should be discarded
	c2, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c2.Stop())
	}()

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	c2.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = false })
	c2.swapABFSClient(mockRemote)
	c2.setupDAGSync(ctx2, c2.getConfig(), true)

	// Wait for background worker to sync pending refs to mockRemote
	require.Eventually(t, func() bool {
		rHashes, err := mockRemote.GetRefs(context.Background(), "myserver", "myproject", []string{refName2})
		rHashes3, err3 := mockRemote.GetRefs(context.Background(), "myserver", "myproject2", []string{refName3})
		if err != nil || len(rHashes) == 0 || err3 != nil || len(rHashes3) == 0 {
			return false
		}
		return rHashes[0] == h2 && rHashes3[0] == h2
	}, 5*time.Second, 50*time.Millisecond)

	// Verify pending refs (including the conflicted one) were deleted/discarded from local store
	require.Eventually(t, func() bool {
		pending, err := c2.refs.AllPending()
		return err == nil && len(pending) == 0
	}, 5*time.Second, 50*time.Millisecond)
}

func TestTombstoneAbandonedScratch(t *testing.T) {
	cacheDir := t.TempDir()
	require.NoError(t, cachelayout.CreateNamedScratchInstance(cacheDir, "abfs_mnt_a")) // mounted
	require.NoError(t, cachelayout.CreateNamedScratchInstance(cacheDir, "abfs_mnt_b")) // abandoned
	require.NoError(t, cachelayout.CreateNamedScratchInstance(cacheDir, "abfs_mnt_c")) // activates on tick 2
	require.NoError(t, cachelayout.CreateNamedScratchInstance(cacheDir, "inst_other")) // non-abfs prefix

	candidates := make(map[string]scratchCandidate)
	var tick int
	lookupActive := func(dir string) (map[string]bool, error) {
		tick++
		active := map[string]bool{"abfs_mnt_a": true}
		if tick >= 2 {
			active["abfs_mnt_c"] = true
		}
		return active, nil
	}

	// Ticks 1..scratchAbandonPolls-1 observe unmounted candidates without tombstoning.
	for i := 1; i < scratchAbandonPolls; i++ {
		n, err := tombstoneAbandonedScratch(cacheDir, candidates, lookupActive)
		require.NoError(t, err)
		require.Equal(t, 0, n)
	}

	// On tick scratchAbandonPolls, abfs_mnt_b reaches threshold and is tombstoned.
	n, err := tombstoneAbandonedScratch(cacheDir, candidates, lookupActive)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Sweep should reclaim the single tombstoned instance (abfs_mnt_b).
	swept, err := cachelayout.Sweep(cacheDir)
	require.NoError(t, err)
	require.Equal(t, 1, swept)

	// abfs_mnt_a, abfs_mnt_c, and inst_other must still exist; abfs_mnt_b must be gone.
	_, err = os.Stat(cachelayout.ScratchInstancePath(cacheDir, "abfs_mnt_a"))
	require.NoError(t, err)
	_, err = os.Stat(cachelayout.ScratchInstancePath(cacheDir, "abfs_mnt_c"))
	require.NoError(t, err)
	_, err = os.Stat(cachelayout.ScratchInstancePath(cacheDir, "inst_other"))
	require.NoError(t, err)
	_, err = os.Stat(cachelayout.ScratchInstancePath(cacheDir, "abfs_mnt_b"))
	require.True(t, os.IsNotExist(err))
}

func TestSetupDAGSyncSkipsLocalOnlyClientAndRecoversOnHealthCheck(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	srvAddr := newHealthServer(t, grpc_health_v1.HealthCheckResponse_SERVING)
	remoteServers := []string{srvAddr}
	missingCA := filepath.Join(tempDir, "nonexistent-ca.pem")
	flagsConfig := &instance.ConfigOptional{
		CacheDir:      &cacheDir,
		LogDir:        &logDir,
		LocalOnly:     &falseVal,
		EnableIndex:   &trueVal,
		EagerPush:     &trueVal,
		RemoteServers: &remoteServers,
		RootCAFile:    &missingCA,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()
	c.setCheckCreds(nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. setupRemote fails in setupABFSClient (missing RootCAFile), leaving c.abfsClient as *localOnlyClient.
	// setupDAGSync must NOT start DAGSync against *localOnlyClient, and setupRemoteConfig must not start a watcher.
	require.NoError(t, c.setupRemote(ctx, false))
	_, isLocalOnly := c.getABFSClient().(*localOnlyClient)
	require.True(t, isLocalOnly, "abfsClient should fall back to *localOnlyClient when NewABFSClient fails")
	require.Equal(t, remoteSetupFailed, c.getRemoteState(), "remoteState should be remoteSetupFailed when setupABFSClient fails")
	require.Nil(t, c.getSync(), "DAGSync must not be started when abfsClient is *localOnlyClient")
	require.Nil(t, c.cancelOverridesWatch, "overrides watch must not be started when abfsClient is *localOnlyClient")

	// 2. Objects added while on *localOnlyClient should be indexed as Remote=false, Offline=false.
	blobData := []byte("blob-created-during-localonly-fallback")
	blobHash := objects.HashBlobBytes(blobData)
	require.NoError(t, c.store.WriteBlob(ctx, blobHash, bytes.NewReader(blobData)))
	c.NewObject(blobHash, protocol.TypeBlob)

	ent := c.index.Get(blobHash)
	require.NotNil(t, ent)
	require.True(t, ent.Local)
	require.False(t, ent.Remote)
	require.False(t, ent.Offline, "fallback to localOnlyClient must not permanently mark objects Offline")

	// 3. While credentials are still invalid, checkRemoteHealth should not retry client init,
	// should call checkCreds only once per health check tick, and should report ENOKEY.
	c.updateTestConfig(func(cfg *instance.Config) {
		cfg.RootCAFile = ""
		cfg.DisableTLS = true
	})
	var credsCalls atomic.Int32
	c.setCheckCreds(func(ctx context.Context) error {
		credsCalls.Add(1)
		return errors.New("credentials expired")
	})
	_ = c.checkRemoteHealth(ctx)
	_, isLocalOnly = c.getABFSClient().(*localOnlyClient)
	require.True(t, isLocalOnly, "checkRemoteHealth should not retry client init while credentials are still invalid")
	require.Equal(t, int32(1), credsCalls.Load(), "checkCreds should only be invoked once per health check tick")
	require.Equal(t, int32(syscall.ENOKEY), c.HealthStatus())

	// 4. Once credentials are valid (e.g. the user refreshed them), checkRemoteHealth should retry client init,
	// initialize a real ABFSClient, start the remote config watcher, and start DAGSync.
	c.setCheckCreds(nil)
	_ = c.checkRemoteHealth(ctx)

	_, isLocalOnly = c.getABFSClient().(*localOnlyClient)
	require.False(t, isLocalOnly, "checkRemoteHealth should recover abfsClient once initialization succeeds")
	require.Equal(t, remoteSetupReady, c.getRemoteState())
	require.NotNil(t, c.cancelOverridesWatch, "overrides watch should be started after retryRemoteClientInit recovers")
	require.NotNil(t, c.getSync(), "DAGSync should be started after setupRemote recovers")

	// 5. If only setupARI failed while abfsClient and DAGSync are healthy, retryRemoteClientInit
	// must only retry setupARI without tearing down the healthy abfsClient or DAGSync.
	origABFSClient := c.getABFSClient()
	origSync := c.getSync()
	c.updateTestConfig(func(cfg *instance.Config) {
		cfg.RBEInstance = "projects/test/instances/default"
		cfg.RBERemote = "" // invalid/empty RBERemote causes no-op setupARI, or invalid service when set
	})
	c.remoteSetupLock.Lock()
	c.ariInitFailed = true
	c.setRemoteState(remoteSetupFailed)
	c.remoteSetupLock.Unlock()

	_ = c.checkRemoteHealth(ctx)
	require.Same(t, origABFSClient, c.getABFSClient(), "retryRemoteClientInit must not replace healthy abfsClient when only ariInitFailed")
	require.Same(t, origSync, c.getSync(), "retryRemoteClientInit must not restart healthy DAGSync when only ariInitFailed")
	require.Equal(t, remoteSetupReady, c.getRemoteState())
}

func TestHotPathsDoNotBlockOnSlowRemoteSetup(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	otherCacheDir := filepath.Join(tempDir, "other-cache")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	badServers := []string{"127.0.0.1:1"}
	flagsConfig := &instance.ConfigOptional{
		LocalOnly:   &falseVal,
		EnableIndex: &trueVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()
	inst.NewRemoteConfig(&instance.ConfigOptional{
		CacheDir:      &cacheDir,
		LogDir:        &logDir,
		RemoteServers: &badServers,
	})

	enteredARES := make(chan struct{})
	releaseARES := make(chan struct{})
	var enteredOnce sync.Once
	blockingNewARES := func(string, instance.AuthInfo) (remote.ARESService, error) {
		enteredOnce.Do(func() { close(enteredARES) })
		<-releaseARES
		return nil, errors.New("ares unavailable")
	}

	c, err := New(inst, blockingNewARES)
	require.NoError(t, err)
	c.setCheckCreds(nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = c.Serve(ctx)
	}()

	select {
	case <-enteredARES:
	case <-time.After(5 * time.Second):
		close(releaseARES)
		t.Fatal("timed out waiting for setupRemote to enter newARES")
	}

	blobData := []byte("hot-path-local-blob")
	blobHash := objects.HashBlobBytes(blobData)
	require.NoError(t, c.store.WriteBlob(ctx, blobHash, bytes.NewReader(blobData)))
	require.NoError(t, c.statStore.Put(blobHash, entities.StatInfo{Size: int64(len(blobData))}))

	// Local hot paths and runtime config updates must complete without waiting on remoteSetupLock,
	// and startup-bound local paths (CacheDir) must be preserved across live config updates.
	hotPathErr := make(chan error, 1)
	go func() {
		if _, err := c.GetStat(blobHash); err != nil {
			hotPathErr <- fmt.Errorf("GetStat: %w", err)
			return
		}
		h := entities.NewHash("0123456789abcdef0123456789abcdef01234567")
		c.NewMap(h, h, false)
		if err := c.maintenanceWork(); err != nil {
			hotPathErr <- fmt.Errorf("maintenanceWork: %w", err)
			return
		}

		httpCli := client.NewHTTPClient(cacheDir)
		readCfg, err := httpCli.ReadConfig()
		if err != nil {
			hotPathErr <- fmt.Errorf("ReadConfig: %w", err)
			return
		}
		if readCfg.CacheDir != cacheDir {
			hotPathErr <- fmt.Errorf("unexpected CacheDir: got %q, want %q", readCfg.CacheDir, cacheDir)
			return
		}
		if err := httpCli.RemoteOK(); err == nil || !strings.Contains(err.Error(), "remote client initializing") {
			hotPathErr <- fmt.Errorf("RemoteOK during slow setupRemote: got %v, want remote client initializing", err)
			return
		}

		inst.NewRemoteConfig(&instance.ConfigOptional{
			CacheDir:      &otherCacheDir,
			LogDir:        &logDir,
			RemoteServers: &badServers,
			EagerPush:     &trueVal,
		})
		deadline := time.Now().Add(time.Second)
		for !c.getConfig().EagerPush {
			if time.Now().After(deadline) {
				hotPathErr <- errors.New("timed out waiting for EagerPush runtime config update")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := c.getConfig().CacheDir; got != cacheDir {
			hotPathErr <- fmt.Errorf("runtime config overwrote startup CacheDir: got %q, want %q", got, cacheDir)
			return
		}
		hotPathErr <- nil
	}()

	select {
	case err := <-hotPathErr:
		if err != nil {
			close(releaseARES)
			require.NoError(t, c.Stop())
			<-serveDone
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		close(releaseARES)
		_ = c.Stop()
		<-serveDone
		t.Fatal("local hot-path or config update blocked on slow setupRemote")
	}

	close(releaseARES)
	require.NoError(t, c.Stop())
	<-serveDone
}

func TestRemoteHealthAndRemoteOkStates(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	flagsConfig := &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &falseVal,
		EnableIndex: &falseVal,
	}

	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	c, err := New(inst, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, c.Stop())
	}()

	var credsCalls atomic.Int32
	c.setCheckCreds(func(ctx context.Context) error {
		credsCalls.Add(1)
		return errors.New("creds should not be checked while initializing")
	})

	handler := c.httpHandler()
	errFile := filepath.Join(cacheDir, StatusDirName, RemoteErrFileName)
	credsErrFile := filepath.Join(cacheDir, StatusDirName, CredsErrFileName)

	callRemoteOk := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/remote-ok", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// 1. Before initial setupRemote has run (remoteSetupNotStarted), both /remote-ok
	// and checkRemoteHealth fast-fail as initializing without running checkCreds,
	// writing error files, or reporting local-only mode.
	require.Equal(t, remoteSetupNotStarted, c.getRemoteState())
	w := callRemoteOk()
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), "remote client initializing")
	require.NotContains(t, w.Body.String(), "local-only")

	err = c.checkRemoteHealth(context.Background())
	require.ErrorContains(t, err, "remote client initializing")
	require.Equal(t, int32(syscall.ENOTCONN), c.HealthStatus())
	require.Equal(t, int32(0), credsCalls.Load())
	_, statErr := os.Stat(errFile)
	require.True(t, os.IsNotExist(statErr))
	_, statErr = os.Stat(credsErrFile)
	require.True(t, os.IsNotExist(statErr))

	// 2. While setupRemote/reconfig holds remoteSetupLock in remoteSetupInProgress
	// (even with abfsClient temporarily swapped to localOnlyClient), /remote-ok and
	// checkRemoteHealth return immediately without blocking on remoteSetupLock.
	c.remoteSetupLock.Lock()
	c.setRemoteState(remoteSetupInProgress)
	c.swapABFSClient(&localOnlyClient{})

	done := make(chan error, 1)
	go func() {
		w := callRemoteOk()
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "remote client initializing") {
			done <- fmt.Errorf("unexpected /remote-ok response: code=%d body=%q", w.Code, w.Body.String())
			return
		}
		if err := c.checkRemoteHealth(context.Background()); err == nil || !strings.Contains(err.Error(), "remote client initializing") {
			done <- fmt.Errorf("unexpected checkRemoteHealth error: %v", err)
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		c.remoteSetupLock.Unlock()
		require.NoError(t, err)
	case <-time.After(time.Second):
		c.remoteSetupLock.Unlock()
		t.Fatal("health check or /remote-ok blocked while remoteSetupLock was held")
	}
	require.Equal(t, int32(0), credsCalls.Load())
	_, statErr = os.Stat(errFile)
	require.True(t, os.IsNotExist(statErr))

	// 3. Once setup settles in remoteSetupReady, /remote-ok and checkRemoteHealth succeed.
	c.setTestABFSClient(inmemory.New())
	w = callRemoteOk()
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int32(0), c.HealthStatus())

	// 4. In remoteSetupFailed, /remote-ok delegates to checkRemoteHealth and triggers recovery.
	c.setCheckCreds(nil)
	c.remoteSetupLock.Lock()
	c.ariInitFailed = true
	c.setRemoteState(remoteSetupFailed)
	c.remoteSetupLock.Unlock()
	w = callRemoteOk()
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, remoteSetupReady, c.getRemoteState())
	require.Equal(t, int32(0), c.HealthStatus())

	// 5. In LocalOnly mode, /remote-ok explicitly reports local-only mode (independent
	// of abfsClient type), while checkRemoteHealth reports healthy status 0.
	c.updateTestConfig(func(cfg *instance.Config) { cfg.LocalOnly = true })
	w = callRemoteOk()
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), "cacheman is running in local-only mode")
	require.NoError(t, c.checkRemoteHealth(context.Background()))
	require.Equal(t, int32(0), c.HealthStatus())
}

func TestResilientPrinterConcurrentWriteAndRecreate(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "cacheman.log")
	rp, err := NewResilientPrinter(logFile)
	require.NoError(t, err)

	var wg sync.WaitGroup
	stopWriters := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stopWriters:
					return
				default:
					rp.Printf("worker %d line %d\n", id, j)
					rp.Println("worker", id, "println", j)
				}
			}
		}(i)
	}

	for i := 0; i < 5; i++ {
		require.NoError(t, os.Remove(logFile))
		require.Eventually(t, func() bool {
			info, err := os.Stat(logFile)
			return err == nil && info.Size() > 0
		}, 2*time.Second, 5*time.Millisecond, "log file should be recreated and written to on iteration %d", i)
	}

	close(stopWriters)
	wg.Wait()

	rp.Println("before close")
	require.NoError(t, rp.Close())
	rp.Println("after close")

	content, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.Contains(t, string(content), "before close")
	require.NotContains(t, string(content), "after close")
}

func TestCachemanConcurrentServeAndStop(t *testing.T) {
	for i := 0; i < 8; i++ {
		tempDir := t.TempDir()
		cacheDir := filepath.Join(tempDir, "cache")
		logDir := filepath.Join(tempDir, "log")
		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
		require.NoError(t, os.MkdirAll(logDir, 0755))

		falseVal := false
		trueVal := true
		badServers := []string{"127.0.0.1:1"}
		if i%4 == 2 {
			badServers = []string{}
		}
		inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
			CacheDir:      &cacheDir,
			LogDir:        &logDir,
			LocalOnly:     &falseVal,
			EnableIndex:   &trueVal,
			RemoteServers: &badServers,
		}, instance.DefaultFlavor)

		c, err := New(inst, nil)
		require.NoError(t, err)

		var checkStartedOnce sync.Once
		checkStarted := make(chan struct{})
		if i%4 == 2 {
			c.setCheckCreds(func(checkCtx context.Context) error {
				checkStartedOnce.Do(func() { close(checkStarted) })
				<-checkCtx.Done()
				return checkCtx.Err()
			})
		} else {
			c.setCheckCreds(nil)
		}

		ctx, cancel := context.WithCancel(context.Background())
		serveDone := make(chan struct{})
		startGate := make(chan struct{})
		go func() {
			defer close(serveDone)
			<-startGate
			_ = c.Serve(ctx)
		}()

		close(startGate)
		switch i % 4 {
		case 1:
			runtime.Gosched()
		case 2:
			<-checkStarted
		case 3:
			badCfg := *inst.GetConfig()
			badCfg.LogDir = "/dev/null/invalid"
			c.incomingConfig.Store(&badCfg)
			select {
			case c.newConfigC <- struct{}{}:
			default:
			}
			time.Sleep(10 * time.Millisecond)
		}

		stopStart := time.Now()
		cancel()
		require.NoError(t, c.Stop())
		require.NoError(t, c.Stop())
		require.Less(t, time.Since(stopStart), time.Second)
		if i%4 == 2 {
			_, statErr := os.Stat(filepath.Join(cacheDir, StatusDirName, RemoteErrFileName))
			require.True(t, os.IsNotExist(statErr), "shutdown-canceled health check must not write remote.err")
		}
		<-serveDone
		require.NoError(t, inst.Close())
	}
}

func TestCachemanPprofOverUnixSocket(t *testing.T) {
	origDebug := debug
	t.Cleanup(func() { debug = origDebug })

	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	falseVal := false
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &falseVal,
	}, instance.DefaultFlavor)
	t.Cleanup(func() {
		require.NoError(t, inst.Close())
	})

	c, err := New(inst, nil)
	require.NoError(t, err)

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = c.httpServer.Serve(c.httpSocket)
	}()
	t.Cleanup(func() {
		require.NoError(t, c.Stop())
		<-serveDone
	})

	sockPath := filepath.Join(cacheDir, "http.socket")
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	t.Cleanup(httpClient.CloseIdleConnections)

	// Verify pprof index and goroutine endpoints work over the UDS.
	resp, err := httpClient.Get("http://localhost/debug/pprof/")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), "goroutine")

	resp, err = httpClient.Get("http://localhost/debug/pprof/goroutine?debug=2")
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), "goroutine ")

	// Verify /debug/pprof without trailing slash redirects to /debug/pprof/ cleanly.
	resp, err = httpClient.Get("http://localhost/debug/pprof")
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "/debug/pprof/", resp.Request.URL.Path)
	require.Contains(t, string(body), "goroutine")

	resp, err = httpClient.Get("http://localhost/debug/pprof/cmdline")
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, body)

	// Verify existing GET/PUT /debug endpoints remain intact.
	req, err := http.NewRequest(http.MethodPut, "http://localhost/debug", strings.NewReader("true"))
	require.NoError(t, err)
	resp, err = httpClient.Do(req)
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "true\n", string(body))

	resp, err = httpClient.Get("http://localhost/debug")
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "true\n", string(body))
}

func TestApplyRuntimeConfigPreservesLocalOnly(t *testing.T) {
	for _, tc := range []struct {
		name      string
		initial   bool
		incoming  bool
		wantWarn  bool
		wantLocal bool
	}{
		{
			name:      "true_to_false_preserved_with_warning",
			initial:   true,
			incoming:  false,
			wantWarn:  true,
			wantLocal: true,
		},
		{
			name:      "false_to_true_preserved_with_warning",
			initial:   false,
			incoming:  true,
			wantWarn:  true,
			wantLocal: false,
		},
		{
			name:      "unchanged_local_only_no_warning",
			initial:   true,
			incoming:  true,
			wantWarn:  false,
			wantLocal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bp := &bufferPrinter{}
			c := &CacheMan{printer: bp}
			c.setConfig(&instance.Config{
				CacheDir:  "/tmp/cache",
				LogDir:    "/tmp/log",
				LocalOnly: tc.initial,
				EagerPush: false,
			})

			c.applyRuntimeConfig(&instance.Config{
				CacheDir:  "/tmp/cache",
				LogDir:    "/tmp/log",
				LocalOnly: tc.incoming,
				EagerPush: true,
			})

			got := c.getConfig()
			require.Equal(t, tc.wantLocal, got.LocalOnly)
			require.True(t, got.EagerPush, "live-reloadable fields should still take effect")
			if tc.wantWarn {
				require.Contains(t, bp.String(), "startup-only config changes (local-only) require restarting cacheman to take effect")
			} else {
				require.NotContains(t, bp.String(), "require restarting cacheman to take effect")
			}
		})
	}

	t.Run("multiple_startup_fields_preserved_and_listed", func(t *testing.T) {
		bp := &bufferPrinter{}
		c := &CacheMan{printer: bp}
		c.setConfig(&instance.Config{
			LogDir:              "/tmp/log",
			CacheDir:            "/tmp/cache",
			EvictThreshold:      1024,
			FsyncObjects:        true,
			NoObjectCompression: false,
			EnableIndex:         true,
			LocalOnly:           false,
			EagerPush:           false,
		})

		c.applyRuntimeConfig(&instance.Config{
			LogDir:              "/tmp/log2",
			CacheDir:            "/tmp/cache2",
			EvictThreshold:      2048,
			FsyncObjects:        false,
			NoObjectCompression: true,
			EnableIndex:         false,
			LocalOnly:           true,
			EagerPush:           true,
		})

		got := c.getConfig()
		require.Equal(t, "/tmp/log", got.LogDir)
		require.Equal(t, "/tmp/cache", got.CacheDir)
		require.Equal(t, uint64(1024), got.EvictThreshold)
		require.True(t, got.FsyncObjects)
		require.False(t, got.NoObjectCompression)
		require.True(t, got.EnableIndex)
		require.False(t, got.LocalOnly)
		require.True(t, got.EagerPush)
		require.Contains(t, bp.String(), "startup-only config changes (log-dir, cache-dir, evict-threshold, fsync-objects, no-object-compression, enable-index, local-only) require restarting cacheman to take effect")
	})
}

func TestLiveReloadPreservesLocalOnly(t *testing.T) {
	t.Run("local_only_true_to_false", func(t *testing.T) {
		tempDir := t.TempDir()
		cacheDir := filepath.Join(tempDir, "cache")
		logDir := filepath.Join(tempDir, "log")
		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
		require.NoError(t, os.MkdirAll(logDir, 0755))

		trueVal := true
		falseVal := false
		servers := []string{"127.0.0.1:1"}
		flagsConfig := &instance.ConfigOptional{
			CacheDir:    &cacheDir,
			LogDir:      &logDir,
			EnableIndex: &falseVal,
		}

		inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
		t.Cleanup(func() {
			require.NoError(t, inst.Close())
		})
		inst.NewRemoteConfig(&instance.ConfigOptional{
			LocalOnly: &trueVal,
		})

		var aresCalls atomic.Int32
		newARES := func(string, instance.AuthInfo) (remote.ARESService, error) {
			aresCalls.Add(1)
			return nil, errors.New("ares unavailable")
		}

		c, err := New(inst, newARES)
		require.NoError(t, err)
		c.setCheckCreds(nil)

		ctx, cancel := context.WithCancel(context.Background())
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			_ = c.Serve(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			require.NoError(t, c.Stop())
			<-serveDone
		})

		require.Eventually(t, func() bool {
			c.remoteSetupLock.Lock()
			defer c.remoteSetupLock.Unlock()
			return c.appliedRemoteConfig != nil
		}, 5*time.Second, 20*time.Millisecond)

		inst.NewRemoteConfig(&instance.ConfigOptional{
			LocalOnly:     &falseVal,
			EagerPush:     &trueVal,
			RemoteServers: &servers,
		})

		require.Eventually(t, func() bool {
			if !c.getConfig().EagerPush {
				return false
			}
			c.remoteSetupLock.Lock()
			defer c.remoteSetupLock.Unlock()
			return c.appliedRemoteConfig != nil && reflect.DeepEqual(c.appliedRemoteConfig.RemoteServers, servers)
		}, 5*time.Second, 20*time.Millisecond)

		require.True(t, c.getConfig().LocalOnly, "LocalOnly must remain true across live config reload")
		_, isLocalClient := c.getABFSClient().(*localOnlyClient)
		require.True(t, isLocalClient, "abfsClient must remain localOnlyClient when started in LocalOnly mode")
		require.Equal(t, int32(0), aresCalls.Load(), "newARES must not be called in LocalOnly mode")
		require.Equal(t, remoteSetupNotStarted, c.getRemoteState())

		httpCli := client.NewHTTPClient(cacheDir)
		readCfg, err := httpCli.ReadConfig()
		require.NoError(t, err)
		require.True(t, readCfg.LocalOnly)

		logBytes, err := os.ReadFile(filepath.Join(logDir, "cacheman"))
		require.NoError(t, err)
		require.Contains(t, string(logBytes), "require restarting cacheman to take effect")
	})

	t.Run("local_only_false_to_true", func(t *testing.T) {
		tempDir := t.TempDir()
		cacheDir := filepath.Join(tempDir, "cache")
		logDir := filepath.Join(tempDir, "log")
		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
		require.NoError(t, os.MkdirAll(logDir, 0755))

		trueVal := true
		falseVal := false
		servers := []string{"127.0.0.1:1"}
		flagsConfig := &instance.ConfigOptional{
			CacheDir:    &cacheDir,
			LogDir:      &logDir,
			EnableIndex: &falseVal,
		}

		inst := instance.NewInstance("default", tempDir, tempDir, "abfs", flagsConfig, instance.DefaultFlavor)
		t.Cleanup(func() {
			require.NoError(t, inst.Close())
		})
		inst.NewRemoteConfig(&instance.ConfigOptional{
			LocalOnly:     &falseVal,
			RemoteServers: &servers,
		})

		var aresCalls atomic.Int32
		newARES := func(string, instance.AuthInfo) (remote.ARESService, error) {
			aresCalls.Add(1)
			return nil, errors.New("ares unavailable")
		}

		c, err := New(inst, newARES)
		require.NoError(t, err)
		c.setCheckCreds(nil)

		ctx, cancel := context.WithCancel(context.Background())
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			_ = c.Serve(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			require.NoError(t, c.Stop())
			<-serveDone
		})

		require.Eventually(t, func() bool {
			c.remoteSetupLock.Lock()
			defer c.remoteSetupLock.Unlock()
			return c.appliedRemoteConfig != nil && aresCalls.Load() == 1
		}, 5*time.Second, 20*time.Millisecond)

		inst.NewRemoteConfig(&instance.ConfigOptional{
			LocalOnly:     &trueVal,
			EagerPush:     &trueVal,
			RemoteServers: &servers,
		})

		require.Eventually(t, func() bool {
			return c.getConfig().EagerPush
		}, 5*time.Second, 20*time.Millisecond)

		require.False(t, c.getConfig().LocalOnly, "LocalOnly must remain false across live config reload")
		c.remoteSetupLock.Lock()
		remoteChanged := c.isRemoteChanged(c.getConfig())
		c.remoteSetupLock.Unlock()
		require.False(t, remoteChanged, "LocalOnly-only reload must not trigger remote re-setup")
		require.NoError(t, c.setupRemote(ctx, false))
		require.Equal(t, int32(1), aresCalls.Load(), "newARES must not be re-invoked for LocalOnly-only reload")

		httpCli := client.NewHTTPClient(cacheDir)
		readCfg, err := httpCli.ReadConfig()
		require.NoError(t, err)
		require.False(t, readCfg.LocalOnly)

		logBytes, err := os.ReadFile(filepath.Join(logDir, "cacheman"))
		require.NoError(t, err)
		require.Contains(t, string(logBytes), "require restarting cacheman to take effect")
	})
}

func TestSetupRBEIdentityStoreLifecycle(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	rbeInstance := "projects/test/instances/one"
	credHelper := "/bin/true"
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:      &cacheDir,
		LogDir:        &logDir,
		LocalOnly:     &falseVal,
		EnableIndex:   &falseVal,
		RBEAsCAS:      &trueVal,
		RBEInstance:   &rbeInstance,
		RBECredHelper: &credHelper,
	}, instance.DefaultFlavor)
	t.Cleanup(func() {
		require.NoError(t, inst.Close())
	})

	c, err := New(inst, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, c.Stop())
	})

	// 1. setupRBE must preserve an already-open identityStore while RBEAsCAS is enabled
	// (even if dialing RBE fails transiently) instead of closing/reopening BadgerDB.
	firstStore, err := rbe.NewBadgerIdentityStore(filepath.Join(cacheDir, "identity"))
	require.NoError(t, err)
	c.swapIdentityStore(firstStore)

	h := entities.NewHash("a0423896973644771497bdc03eb99d5281615b51")
	wantNode := rbemodel.Node{
		Digest: rbemodel.Digest{SHA256: "sha256-reconfig", Size: 123},
		Type:   rbemodel.NodeTypeFile,
	}
	require.NoError(t, firstStore.Put(h, wantNode))

	// Empty RBERemote fails fast in rc.NewClient without network retries.
	require.Error(t, c.setupRBE(c.getConfig(), true))
	require.Same(t, firstStore, c.getIdentityStore(), "setupRBE should preserve an already-open identityStore when RBEAsCAS remains enabled")

	gotNode, found, err := firstStore.Get(h)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, wantNode, gotNode)

	// 2. setupRBE closes and clears identityStore when RBEAsCAS is disabled.
	cfgDisabled := c.updateTestConfig(func(cfg *instance.Config) {
		cfg.RBEAsCAS = false
	})
	require.NoError(t, c.setupRBE(cfgDisabled, true))
	require.Nil(t, c.getIdentityStore())

	_, _, err = firstStore.Get(h)
	require.ErrorIs(t, err, badger.ErrDBClosed)

	// 3. Concurrent HTTP /identity-{get,put} requests racing against setupABFSClient
	// closing identityStore must never panic or race.
	secondStore, err := rbe.NewBadgerIdentityStore(filepath.Join(cacheDir, "identity"))
	require.NoError(t, err)
	c.swapIdentityStore(secondStore)

	handler := c.httpHandler()
	putBody, err := json.Marshal(protocol.IdentityPutReq{
		SHA1:   h,
		SHA256: wantNode.Digest.SHA256,
		Size:   wantNode.Digest.Size,
		Type:   int(wantNode.Type),
	})
	require.NoError(t, err)
	getBody, err := json.Marshal(protocol.IdentityGetReq{SHA1: h})
	require.NoError(t, err)

	var ops atomic.Int32
	ready := make(chan struct{})
	var readyOnce sync.Once
	stopWorkers := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stopWorkers:
					return
				default:
				}
				var req *http.Request
				if id%2 == 0 {
					req = httptest.NewRequest("POST", "/identity-put", bytes.NewReader(putBody))
				} else {
					req = httptest.NewRequest("POST", "/identity-get", bytes.NewReader(getBody))
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				if ops.Add(1) >= 20 {
					readyOnce.Do(func() { close(ready) })
				}
			}
		}(i)
	}

	<-ready
	require.NoError(t, c.setupABFSClient(cfgDisabled, true))
	close(stopWorkers)
	wg.Wait()

	require.Nil(t, c.getIdentityStore())
	_, _, err = secondStore.Get(h)
	require.ErrorIs(t, err, badger.ErrDBClosed)
}

func TestCacheMan_LocalGCSweepEscapeHatch(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "logs")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	trueVal := true
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &trueVal,
		EnableIndex: &trueVal,
	}, instance.DefaultFlavor)
	defer func() { require.NoError(t, inst.Close()) }()

	c, err := New(inst, nil)
	require.NoError(t, err)

	// Positive threshold makes cutoff = now + 1h so any local-only blob is immediately sweep-eligible.
	c.localGCThresholdNs.Store(int64(time.Hour))

	ctx, cancel := context.WithCancel(context.Background())
	httpDone := make(chan struct{})
	go func() {
		defer close(httpDone)
		_ = c.httpServer.Serve(c.httpSocket)
	}()

	cli := client.NewHTTPClient(cacheDir)
	defer func() {
		cli.CloseIdleConnections()
		cancel()
		require.NoError(t, c.Stop())
		<-httpDone
	}()
	require.Eventually(t, func() bool { return cli.Ping() == nil }, 5*time.Second, 20*time.Millisecond)

	writeLocalBlob := func(data string) entities.Hash {
		h := objects.HashBlobBytes([]byte(data))
		require.NoError(t, c.store.WriteBlob(ctx, h, bytes.NewReader([]byte(data))))
		_, _, _, _, err := c.index.Put(h, &IndexEntry{
			EntryType:     EntryTypeBlob,
			Size:          uint64(len(data)),
			Local:         true,
			Remote:        false,
			LastAliveTime: time.Now().Add(-2 * time.Hour),
		})
		require.NoError(t, err)
		return h
	}

	// Default: sweep is enabled.
	enabled, err := cli.GetLocalGCSweep()
	require.NoError(t, err)
	require.True(t, enabled)
	stats, err := cli.Stats()
	require.NoError(t, err)
	require.False(t, stats.SweepDisabled)

	// 1. Disable sweep via HTTP: StartGC must not delete local-only blobs.
	h1 := writeLocalBlob("keep-while-http-disabled")
	require.NoError(t, cli.SetLocalGCSweep(false))

	enabled, err = cli.GetLocalGCSweep()
	require.NoError(t, err)
	require.False(t, enabled)
	stats, err = cli.Stats()
	require.NoError(t, err)
	require.True(t, stats.SweepDisabled)

	require.NoError(t, cli.StartGC())
	require.NotNil(t, c.index.Get(h1))
	has, err := c.store.HasBlob(ctx, h1)
	require.NoError(t, err)
	require.True(t, has)

	// 2. Re-enable sweep via HTTP: StartGC now sweeps the expired blob.
	require.NoError(t, cli.SetLocalGCSweep(true))
	enabled, err = cli.GetLocalGCSweep()
	require.NoError(t, err)
	require.True(t, enabled)

	require.NoError(t, cli.StartGC())
	require.Nil(t, c.index.Get(h1))
	has, err = c.store.HasBlob(ctx, h1)
	require.NoError(t, err)
	require.False(t, has)

	// 3. Disable sweep via live-reloaded config: blocks sweep and rejects HTTP re-enable with 409.
	h2 := writeLocalBlob("keep-while-config-disabled")
	nextCfg := *c.getConfig()
	nextCfg.DisableLocalGCSweep = true
	c.applyRuntimeConfig(&nextCfg)

	enabled, err = cli.GetLocalGCSweep()
	require.NoError(t, err)
	require.False(t, enabled)
	stats, err = cli.Stats()
	require.NoError(t, err)
	require.True(t, stats.SweepDisabled)

	// Also ensure an HTTP disable followed by HTTP enable clears the HTTP override while reporting 409.
	require.NoError(t, cli.SetLocalGCSweep(false))
	err = cli.SetLocalGCSweep(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "409")

	require.NoError(t, cli.StartGC())
	require.NotNil(t, c.index.Get(h2))

	// 4. Re-enable via live-reloaded config: sweep immediately resumes and evicts h2.
	nextCfg.DisableLocalGCSweep = false
	c.applyRuntimeConfig(&nextCfg)

	enabled, err = cli.GetLocalGCSweep()
	require.NoError(t, err)
	require.True(t, enabled)

	require.NoError(t, cli.StartGC())
	require.Nil(t, c.index.Get(h2))
	has, err = c.store.HasBlob(ctx, h2)
	require.NoError(t, err)
	require.False(t, has)
}

func TestHTTPDeepTree(t *testing.T) {
	ctx := context.Background()
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))

	falseVal := false
	trueVal := true
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:    &cacheDir,
		LogDir:      &logDir,
		LocalOnly:   &falseVal,
		EnableIndex: &trueVal,
	}, instance.DefaultFlavor)
	defer func() { require.NoError(t, inst.Close()) }()

	inmem := inmemory.New()
	blobData := []byte("cacheman deeptree test")
	blobHash := objects.HashBlobBytes(blobData)
	rawBlob := append([]byte(fmt.Sprintf("blob %d\x00", len(blobData))), blobData...)
	require.NoError(t, inmem.PutObject(ctx, blobHash, remote.NewZStdContentReader(rawBlob)))
	rawTree, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "a.txt", Mode: entities.FileModeRegular, Hash: blobHash},
	})
	require.NoError(t, err)
	treeHash := objects.HashBytes(rawTree)
	require.NoError(t, inmem.PutObject(ctx, treeHash, remote.NewZStdContentReader(rawTree)))

	dtSrv := servers.NewDeepTreeServer(ctx, inmem, 2)
	defer func() { require.NoError(t, dtSrv.Close()) }()

	c, err := New(inst, nil)
	require.NoError(t, err)
	c.setTestABFSClient(dtSrv)

	httpDone := make(chan struct{})
	go func() {
		defer close(httpDone)
		_ = c.httpServer.Serve(c.httpSocket)
	}()

	cli := client.NewHTTPClient(cacheDir)
	defer func() {
		cli.CloseIdleConnections()
		c.setTestABFSClient(&localOnlyClient{})
		require.NoError(t, c.Stop())
		<-httpDone
	}()
	require.Eventually(t, func() bool { return cli.Ping() == nil }, 5*time.Second, 20*time.Millisecond)

	// 1. Successful server-side DeepTree generation caches the map entry locally.
	dtHash, err := cli.DeepTree(ctx, treeHash)
	require.NoError(t, err)
	require.False(t, dtHash.IsZero())

	req, _, err := deeptree.EncodeRequest(treeHash)
	require.NoError(t, err)
	cachedResults, err := cli.MapResults(req.Hash)
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{dtHash}, cachedResults)

	// 2. Missing tree returns entities.ErrNotExist.
	_, err = cli.DeepTree(ctx, entities.NewHash("2222222222222222222222222222222222222222"))
	require.True(t, entities.IsNotExist(err))

	// 3. Unimplemented remote returns errors.ErrUnsupported.
	c.setTestABFSClient(inmem)
	_, err = cli.DeepTree(ctx, treeHash)
	require.ErrorIs(t, err, errors.ErrUnsupported)

	// 4. LocalOnly mode returns errors.ErrUnsupported without calling remote.
	cfg := *c.getConfig()
	cfg.LocalOnly = true
	c.applyRuntimeConfig(&cfg)
	_, err = cli.DeepTree(ctx, treeHash)
	require.ErrorIs(t, err, errors.ErrUnsupported)
}

func TestCachemanStats_FailedLinkBuild(t *testing.T) {
	ds := dagsync.Stats{
		States: map[string]map[string]int64{
			"blocked":              {"ref": 3},
			"failed":               {"ref": 1},
			"failed-link-building": {"object": 6},
		},
	}
	ps := &protocol.PushStat{}
	require.Equal(t, int64(6), pushGroup("object", ps, ds).FailedLinkBuild)
	refStat := pushGroup("ref", ps, ds)
	require.Equal(t, int64(3), refStat.Blocked)
	require.Equal(t, int64(1), refStat.Failed)
}

func TestCachemanRefUpdatesFailFastOnShutdown(t *testing.T) {
	newRefCacheMan := func(t *testing.T, rem remote.RemoteCloser) (*CacheMan, string) {
		t.Helper()
		tempDir := t.TempDir()
		cacheDir, logDir := filepath.Join(tempDir, "cache"), filepath.Join(tempDir, "log")
		require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
		require.NoError(t, os.MkdirAll(logDir, 0755))

		trueVal, falseVal := true, false
		inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
			CacheDir: &cacheDir, LogDir: &logDir, LocalOnly: &trueVal, EnableIndex: &falseVal,
		}, instance.DefaultFlavor)
		t.Cleanup(func() { require.NoError(t, inst.Close()) })

		c, err := New(inst, nil)
		require.NoError(t, err)
		c.updateTestConfig(func(cfg *instance.Config) {
			cfg.LocalOnly = false
			cfg.RefUpdateTimeout = 30 * time.Second
		})
		c.swapABFSClient(rem)
		c.setupDAGSync(context.Background(), c.getConfig(), true)
		return c, cacheDir
	}

	t.Run("RejectsAfterCloseWithoutPersisting", func(t *testing.T) {
		c, _ := newRefCacheMan(t, inmemory.New())
		defer func() { require.NoError(t, c.Stop()) }()

		// Simulate the Stop() window after close(c.closeChan) while httpServer.Shutdown drains.
		origCloseChan := c.closeChan
		closedChan := make(chan struct{})
		close(closedChan)
		c.closeChan = closedChan
		defer func() { c.closeChan = origCloseChan }()

		handler := c.httpHandler()
		reqs := []struct {
			path string
			body any
		}{
			{"/xchg-ref", protocol.XchgRefReq{Server: "srv", Project: "prj", Ref: "refs/abfs/ws/user/alice/ws1", Current: entities.ZeroHash.String(), Desired: entities.EmptyDirHash.String(), Blocking: true}},
			{"/xchg-refs", protocol.XchgRefsReq{Server: "srv", Project: "prj", Refs: []protocol.RefXchg{{Ref: "refs/abfs/ws/user/alice/ws2", Current: entities.ZeroHash.String(), Desired: entities.EmptyDirHash.String()}}, Blocking: true}},
			{"/put-refs", protocol.PutRefsReq{Server: "srv", Project: "prj", Refs: []protocol.RefHash{{Ref: "refs/abfs/ws/user/alice/ws3", Hash: entities.EmptyDirHash.String()}}, Blocking: true}},
		}
		for _, tc := range reqs {
			buf := new(bytes.Buffer)
			require.NoError(t, json.NewEncoder(buf).Encode(tc.body))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", tc.path, buf))
			require.Equal(t, http.StatusServiceUnavailable, w.Code, tc.path)
			require.Contains(t, w.Body.String(), "shutting down", tc.path)
		}

		pending, err := c.refs.AllPending()
		require.NoError(t, err)
		require.Empty(t, pending)
	})

	t.Run("UnblocksInFlightBlockingCallsAndPreservesPersistedRef", func(t *testing.T) {
		baseRemote := inmemory.New()
		require.NoError(t, baseRemote.PutObject(context.Background(), entities.EmptyDirHash, remote.NewReaderFromBytes(entities.EmptyDirContent)))
		blockingRemote := &blockingRemoteProvider{
			RemoteCloser: baseRemote,
			writeEntered: make(chan struct{}, 2),
			releaseWrite: make(chan struct{}),
		}
		t.Cleanup(func() { close(blockingRemote.releaseWrite) })

		c, cacheDir := newRefCacheMan(t, blockingRemote)
		go func() { _ = c.httpServer.Serve(c.httpSocket) }()

		httpClient := client.NewHTTPClient(cacheDir)
		refName := "refs/abfs/ws/user/alice/ws-inflight"
		errCh := make(chan error, 2)
		go func() {
			errCh <- httpClient.XchgRef(context.Background(), "srv", "prj", refName, entities.EmptyDirHash, entities.ZeroHash, true)
		}()
		go func() {
			errCh <- httpClient.PutRefs(context.Background(), "srv", "prj", []entities.RefHash{{Ref: "refs/heads/main", Hash: entities.EmptyDirHash}}, true)
		}()

		for range 2 {
			select {
			case <-blockingRemote.writeEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for ref writes to reach remote")
			}
		}

		stopStart := time.Now()
		require.NoError(t, c.Stop())
		require.Less(t, time.Since(stopStart), 2*time.Second)

		for range 2 {
			select {
			case err := <-errCh:
				require.ErrorContains(t, err, "503")
				require.ErrorContains(t, err, "shutting down")
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for ref write to unblock on Stop()")
			}
		}

		reopened := NewBadgerRefsStore(filepath.Join(cacheDir, "refs"), &DefaultPrinter{})
		require.NoError(t, reopened.Open())
		defer func() { require.NoError(t, reopened.Close()) }()
		pending, err := reopened.AllPending()
		require.NoError(t, err)
		require.Len(t, pending, 1)
		require.Equal(t, refName, pending[0].Ref)
	})
}
