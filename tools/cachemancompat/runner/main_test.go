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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/store/localcache"
)

// fakeCacheman serves the cacheman sockets. An object is uploaded when a WaitFor finds it in
// the cache; until then it keeps the sync blocked. Requests to the path in fail get a 500.
type fakeCacheman struct {
	cacheDir string
	mu       sync.Mutex
	fail     string
	// syncClean makes /sync/wait report a clean sync even while uploads are pending, as
	// a cacheman that loses track of blocked uploads would.
	syncClean bool
	// syncNotReady is the number of /sync/wait requests answered with the 503 of a
	// cacheman whose sync client is not set up yet.
	syncNotReady int
	// implemented is the version /interface-version reports as implemented.
	implemented string
	refs        map[string]string
	pending     map[entities.Hash]bool
}

func (f *fakeCacheman) objectPath(h entities.Hash) string {
	s := h.String()
	return filepath.Join(f.cacheDir, "objects", s[:3], s[3:])
}

// upload reports whether every object is in the cache; those that are not stay pending.
// f.mu must be held.
func (f *fakeCacheman) upload(hashes []entities.Hash) bool {
	all := true
	for _, h := range hashes {
		if _, err := os.Stat(f.objectPath(h)); err != nil {
			f.pending[h] = true
			all = false
			continue
		}
		delete(f.pending, h)
	}
	return all
}

// handle decodes the request into a value of type T, runs fn under f.mu and writes its
// result, or its error with the given status.
func handle[T any](f *fakeCacheman, fn func(T) (any, int, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req T
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		f.mu.Lock()
		var (
			res    any
			status int
			err    error
		)
		if r.URL.Path == f.fail {
			res, status, err = "injected failure", http.StatusInternalServerError, os.ErrInvalid
		} else {
			res, status, err = fn(req)
		}
		f.mu.Unlock()
		if err != nil {
			w.WriteHeader(status)
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

func ok[T any](T) (any, int, error) { return true, 0, nil }

func (f *fakeCacheman) xchg(refs []protocol.RefXchg) (any, int, error) {
	for _, x := range refs {
		cur := f.refs[x.Ref]
		if cur == "" {
			cur = entities.ZeroHash.String()
		}
		if cur != x.Current {
			mm := &entities.ErrRefMismatch{Ref: x.Ref, Current: entities.NewHash(x.Current), Actual: entities.NewHash(cur)}
			return mm, http.StatusConflict, mm
		}
	}
	for _, x := range refs {
		f.refs[x.Ref] = x.Desired
	}
	return true, 0, nil
}

func (f *fakeCacheman) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", handle(f, ok[any]))
	mux.HandleFunc("/remote-ok", handle(f, ok[any]))
	mux.HandleFunc("/interface-version", handle(f, func(any) (any, int, error) {
		return map[string]string{"implemented": f.implemented, "required": "1.1.0"}, 0, nil
	}))
	mux.HandleFunc("/sync/wait", handle(f, func(any) (any, int, error) {
		if f.syncNotReady > 0 {
			f.syncNotReady--
			return "sync client not initialized", http.StatusServiceUnavailable, os.ErrNotExist
		}
		f.upload(mapsKeys(f.pending))
		if f.syncClean {
			return protocol.WaitResult{Idle: true}, 0, nil
		}
		return protocol.WaitResult{Idle: true, Blocked: int64(len(f.pending))}, 0, nil
	}))
	mux.HandleFunc("/wait-for", handle(f, func(req protocol.WaitForRequest) (any, int, error) {
		if !f.upload(req.Objects) {
			return "wait for objects timed out", http.StatusRequestTimeout, os.ErrDeadlineExceeded
		}
		return true, 0, nil
	}))
	mux.HandleFunc("/put-refs", handle(f, func(req protocol.PutRefsReq) (any, int, error) {
		for _, rh := range req.Refs {
			f.refs[rh.Ref] = rh.Hash
		}
		return true, 0, nil
	}))
	mux.HandleFunc("/get-refs", handle(f, func(req protocol.GetRefsReq) (any, int, error) {
		hashes := make([]string, len(req.Refs))
		for i, ref := range req.Refs {
			hashes[i] = entities.ZeroHash.String()
			if h, ok := f.refs[ref]; ok {
				hashes[i] = h
			}
		}
		return hashes, 0, nil
	}))
	mux.HandleFunc("/search-refs", handle(f, func(req protocol.SearchRefsReq) (any, int, error) {
		var out []protocol.ProjectRefHash
		for ref, h := range f.refs {
			if strings.HasPrefix(ref, req.RefPrefix) {
				out = append(out, protocol.ProjectRefHash{Project: req.Project, Ref: ref, Hash: h})
			}
		}
		return out, 0, nil
	}))
	mux.HandleFunc("/xchg-ref", handle(f, func(req protocol.XchgRefReq) (any, int, error) {
		return f.xchg([]protocol.RefXchg{{Ref: req.Ref, Current: req.Current, Desired: req.Desired}})
	}))
	mux.HandleFunc("/xchg-refs", handle(f, func(req protocol.XchgRefsReq) (any, int, error) { return f.xchg(req.Refs) }))
	return mux
}

func mapsKeys(m map[entities.Hash]bool) []entities.Hash {
	var out []entities.Hash
	for h := range m {
		out = append(out, h)
	}
	return out
}

// serveBinary reads the new-object notifications the store sends on the binary socket for
// every object it writes.
func serveBinary(c net.Conn) {
	defer func() { _ = c.Close() }()
	t := make([]byte, 1)
	for {
		if _, err := io.ReadFull(c, t); err != nil || protocol.MessageType(t[0]) != protocol.NewObjectType {
			return
		}
		if _, err := protocol.ReadNewObjectMessage(c); err != nil {
			return
		}
	}
}

func startFakeCachemanUnix(t *testing.T) *fakeCacheman {
	t.Helper()
	cacheDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := localcache.WriteCacheVersionIfNotPresent(cacheDir); err != nil {
		t.Fatal(err)
	}
	f := &fakeCacheman{cacheDir: cacheDir, implemented: "1.1.0", refs: map[string]string{}, pending: map[entities.Hash]bool{}}
	srv := httptest.NewUnstartedServer(f.mux())
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(cacheDir, "http.socket"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	binLn, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(cacheDir, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binLn.Close() })
	go func() {
		for {
			conn, err := binLn.Accept()
			if err != nil {
				return
			}
			go serveBinary(conn)
		}
	}()
	return f
}

func TestRunMain(t *testing.T) {
	var stdout, stderr strings.Builder
	for _, args := range [][]string{
		{},
		{"-unknown"},
	} {
		stdout.Reset()
		stderr.Reset()
		if got := runMain(args, &stdout, &stderr); got != 2 {
			t.Errorf("runMain(%v) = %d, want 2", args, got)
		}
	}

	err := runOne(t.Context(), func(context.Context, string) error {
		panic("boom")
	}, "")
	if err == nil || !strings.Contains(err.Error(), "panic: boom") {
		t.Errorf("runOne(panic) = %v, want panic: boom", err)
	}

	f := startFakeCachemanUnix(t)
	stdout.Reset()
	stderr.Reset()
	if got := runMain([]string{"-cache-dir", f.cacheDir}, &stdout, &stderr); got != 0 {
		t.Fatalf("runMain(-cache-dir fake) = %d, want 0 (stderr=%s)", got, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), `{"Scenario":"ping","Err":""}`+"\n"+`{"Scenario":"remote-ok",`) {
		t.Errorf("runMain(-cache-dir fake) = %q, want ping and remote-ok first", stdout.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != len(scenarios) {
		t.Errorf("runMain(-cache-dir fake) printed %d lines, want one per scenario (%d)", len(lines), len(scenarios))
	}
	for _, line := range lines {
		if !strings.Contains(line, `"Err":""`) {
			t.Errorf("scenario failed against fake cacheman: %s", line)
		}
	}

	// The assertion helpers reject answers that differ from what the scenarios wrote.
	cl := cachemanclient.NewClient(f.cacheDir, time.Second)
	defer func() { _ = cl.Close() }()
	h := entities.EmptyDirHash
	for name, err := range map[string]error{
		"wantRefMismatch(nil)":   wantRefMismatch(nil, "a", h),
		"wantRefMismatch(other)": wantRefMismatch(&entities.ErrRefMismatch{Ref: "b"}, "a", h),
		"wantRefs(unwritten)":    wantRefs(t.Context(), cl, []string{"refs/abfs/compat/unwritten"}, []entities.Hash{h}),
	} {
		if err == nil {
			t.Errorf("%s = nil, want error", name)
		}
	}

	// Each scenario must fail when a call it makes fails.
	for _, c := range []struct{ scenario, fail string }{
		{"put-get-search-refs", "/put-refs"}, {"put-get-search-refs", "/get-refs"},
		{"put-get-search-refs", "/search-refs"}, {"put-get-search-refs", "/wait-for"},
		{"xchg-refs", "/wait-for"}, {"xchg-refs", "/xchg-ref"}, {"xchg-refs", "/xchg-refs"}, {"xchg-refs", "/get-refs"},
		{"wait-reports-a-pending-upload", "/sync/wait"}, {"wait-reports-a-pending-upload", "/wait-for"},
		{"workspace-ref-update-during-upload", "/xchg-ref"}, {"interface-version", "/interface-version"},
	} {
		f.mu.Lock()
		f.fail = c.fail
		f.mu.Unlock()
		if err := scenarios[c.scenario](t.Context(), f.cacheDir); err == nil {
			t.Errorf("%s with a failing %s = nil, want error", c.scenario, c.fail)
		}
	}

	// A failed wait check still writes the object, so the sync is not left blocked.
	f.mu.Lock()
	f.fail, f.pending = "/sync/wait", map[entities.Hash]bool{}
	f.mu.Unlock()
	if err := waitPendingUpload(t.Context(), f.cacheDir); err == nil {
		t.Errorf("waitPendingUpload(failing /sync/wait) = nil, want error")
	}
	f.mu.Lock()
	f.fail = ""
	pending := mapsKeys(f.pending)
	unblocked := len(f.pending) > 0 && f.upload(mapsKeys(f.pending))
	f.mu.Unlock()
	if !unblocked {
		t.Errorf("waitPendingUpload(failing /sync/wait) left pending = %v missing from the cache, want its object written", pending)
	}

	f.mu.Lock()
	f.implemented = "bad"
	f.mu.Unlock()
	if err := interfaceVersion(t.Context(), f.cacheDir); err == nil {
		t.Errorf("interfaceVersion(implemented %q) = nil, want error", "bad")
	}
	f.mu.Lock()
	f.implemented = "1.1.0"
	f.mu.Unlock()

	// remote-ok waits until the sync client is ready, and gives up when ctx is done.
	f.mu.Lock()
	f.syncNotReady = 2
	f.mu.Unlock()
	if err := remoteOK(t.Context(), f.cacheDir); err != nil {
		t.Errorf("remoteOK(sync client ready after 2 answers) = %v, want nil", err)
	}
	f.mu.Lock()
	left := f.syncNotReady
	f.syncNotReady = 1 << 30
	f.mu.Unlock()
	if left != 0 {
		t.Errorf("remoteOK() returned with syncNotReady = %d, want 0", left)
	}
	notReadyCtx, cancelNotReady := context.WithTimeout(t.Context(), time.Second)
	defer cancelNotReady()
	if err := remoteOK(notReadyCtx, f.cacheDir); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("remoteOK(sync client never ready, 1s ctx) = %v, want context.DeadlineExceeded", err)
	}
	f.mu.Lock()
	f.syncNotReady = 0
	f.mu.Unlock()

	f.mu.Lock()
	f.fail, f.syncClean = "", true
	f.mu.Unlock()
	if err := waitPendingUpload(t.Context(), f.cacheDir); err == nil {
		t.Errorf("wait-reports-a-pending-upload with a sync reported clean while blocked = nil, want error")
	}

	// Exercise the error paths of each scenario against an empty directory with no running
	// cacheman (with a canceled context for remote-ok so it does not poll for 60s).
	emptyDir := t.TempDir()
	for name, run := range scenarios {
		ctx := t.Context()
		if name == "remote-ok" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
		if err := run(ctx, emptyDir); err == nil {
			t.Errorf("%s(emptyDir) = nil, want error", name)
		}
	}
}
