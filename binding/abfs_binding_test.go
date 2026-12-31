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

package binding

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestClientDialContextHonorsCancel(t *testing.T) {
	require := require.New(t)

	rootDir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(rootDir, entities.ABFSSocketFileName))
	require.NoError(err)
	t.Cleanup(func() { _ = ln.Close() })

	client, err := NewClient(rootDir, entities.ABFSSocketFileName, "", false, 0)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	tr, ok := client.cli.Transport.(*http.Transport)
	require.True(ok)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	conn, err := tr.DialContext(canceledCtx, "unix", "")
	if conn != nil {
		_ = conn.Close()
	}
	require.ErrorIs(err, context.Canceled)
}

func TestRemoveWSWithReasonHonorsTimeout(t *testing.T) {
	require := require.New(t)

	rootDir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(rootDir, entities.ABFSSocketFileName))
	require.NoError(err)

	release := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(release)
		_ = srv.Close()
	})

	client, err := NewClient(rootDir, entities.ABFSSocketFileName, "", false, 0)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = client.RemoveWSWithReason(ctx, WSMountInactiveReasonUser)
	require.ErrorIs(err, context.DeadlineExceeded)
	require.Less(time.Since(start), 2*time.Second)
}

func startPingSocketServer(t *testing.T, sockPath string) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
}

func makeDirWithExactSocketLen(t *testing.T, baseDir string, targetSockLen int) string {
	t.Helper()
	// filepath.Join(dir, entities.ABFSSocketFileName) has length len(dir) + 1 + len(ABFSSocketFileName).
	wantDirLen := targetSockLen - 1 - len(entities.ABFSSocketFileName)
	dir := filepath.Clean(baseDir)
	require.Greater(t, wantDirLen, len(dir)+1)

	for len(dir) < wantDirLen {
		rem := wantDirLen - len(dir) - 1
		segLen := min(rem, 40)
		// Avoid leaving a 1-byte gap (len(dir) == wantDirLen - 1), which cannot
		// be filled by "/" + a non-empty path segment.
		if rem == 41 {
			segLen = 39
		}
		dir = filepath.Join(dir, strings.Repeat("a", segLen))
	}
	require.Len(t, filepath.Join(dir, entities.ABFSSocketFileName), targetSockLen)
	return dir
}

func TestClientLongSockBoundary(t *testing.T) {
	require := require.New(t)
	shortDir := t.TempDir()
	startPingSocketServer(t, filepath.Join(shortDir, entities.ABFSSocketFileName))

	longRoot := makeDirWithExactSocketLen(t, t.TempDir(), maxUnixSocketPathLen+1)
	require.NoError(os.MkdirAll(filepath.Dir(longRoot), 0o755))
	require.NoError(os.Symlink(shortDir, longRoot))

	longSock := filepath.Join(longRoot, entities.ABFSSocketFileName)
	require.Len(longSock, maxUnixSocketPathLen+1)

	// Verify raw net.Dial fails with EINVAL at the 108-byte sun_path boundary.
	rawConn, rawErr := net.Dial("unix", longSock)
	if rawConn != nil {
		_ = rawConn.Close()
	}
	require.ErrorIs(rawErr, syscall.EINVAL)

	client, err := NewClient(longRoot, entities.ABFSSocketFileName, "", false, 0)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	require.Equal(longRoot, client.Root())
	require.NoError(client.ProviderPing())
}

func TestClientLongSockStalePWD(t *testing.T) {
	require := require.New(t)
	base := t.TempDir()
	realDir := makeDirWithExactSocketLen(t, base, maxUnixSocketPathLen+20)
	require.NoError(os.MkdirAll(realDir, 0o755))

	// Server listens via short symlink while client resolves realDir (>108B) via stale PWD.
	shortLink := filepath.Join(base, "s")
	require.NoError(os.Symlink(realDir, shortLink))
	shortSock := filepath.Join(shortLink, entities.ABFSSocketFileName)
	require.LessOrEqual(len(shortSock), maxUnixSocketPathLen)
	startPingSocketServer(t, shortSock)

	stalePWD := t.TempDir()
	t.Chdir(shortLink)
	t.Setenv("PWD", stalePWD)

	client, err := NewClient(".", entities.ABFSSocketFileName, "", false, 0)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	require.Greater(len(filepath.Join(client.Root(), entities.ABFSSocketFileName)), maxUnixSocketPathLen)
	require.NoError(client.ProviderPing())
}

func TestClientLongSockCancel(t *testing.T) {
	require := require.New(t)
	shortDir := t.TempDir()
	startPingSocketServer(t, filepath.Join(shortDir, entities.ABFSSocketFileName))

	longRoot := makeDirWithExactSocketLen(t, t.TempDir(), maxUnixSocketPathLen+16)
	require.NoError(os.MkdirAll(filepath.Dir(longRoot), 0o755))
	require.NoError(os.Symlink(shortDir, longRoot))

	client, err := NewClient(longRoot, entities.ABFSSocketFileName, "", false, 0)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	tr, ok := client.cli.Transport.(*http.Transport)
	require.True(ok)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	conn, err := tr.DialContext(canceledCtx, "unix", "")
	if conn != nil {
		_ = conn.Close()
	}
	require.ErrorIs(err, context.Canceled)
}

func TestClientLongSockMissing(t *testing.T) {
	require := require.New(t)
	shortDir := t.TempDir()
	shortSock := filepath.Join(shortDir, entities.ABFSSocketFileName)
	ln, err := net.Listen("unix", shortSock)
	require.NoError(err)

	longRoot := makeDirWithExactSocketLen(t, t.TempDir(), maxUnixSocketPathLen+16)
	require.NoError(os.MkdirAll(filepath.Dir(longRoot), 0o755))
	require.NoError(os.Symlink(shortDir, longRoot))

	client, err := NewClient(longRoot, entities.ABFSSocketFileName, "", false, 0)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	require.NoError(ln.Close())
	err = client.ProviderPing()
	require.Error(err)
	require.ErrorIs(err, os.ErrNotExist)
}
