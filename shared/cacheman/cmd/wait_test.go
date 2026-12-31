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

package cacheman

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/cmd"
)

func startMockCachemanHTTP(t *testing.T, cacheDir string, handler http.HandlerFunc) {
	t.Helper()
	sockPath := filepath.Join(cacheDir, "http.socket")
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
}

func TestWaitCmd_StructuredResponseAndIgnoreFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		resp      protocol.WaitResult
		wantErr   string
		wantCalls int32
	}{
		{
			name:      "idle clean",
			args:      []string{"-t", "5"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 0, Failed: 0},
			wantCalls: 1,
		},
		{
			name:      "blocked fails with --no-retry",
			args:      []string{"-t", "5", "-n"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 2, Failed: 0},
			wantErr:   "dagsync is idle but there are 0 failed and 2 blocked nodes",
			wantCalls: 1,
		},
		{
			name:      "blocked masked with --ignore-blocked without retry",
			args:      []string{"-t", "5", "--ignore-blocked"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 2, Failed: 0},
			wantCalls: 1,
		},
		{
			name:      "failed fails with --no-retry",
			args:      []string{"-t", "5", "-n"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 0, Failed: 3},
			wantErr:   "dagsync is idle but there are 3 failed and 0 blocked nodes",
			wantCalls: 1,
		},
		{
			name:      "failed masked with --ignore-failed without retry",
			args:      []string{"-t", "5", "--ignore-failed"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 0, Failed: 3},
			wantCalls: 1,
		},
		{
			name:      "both blocked and failed require both ignore flags",
			args:      []string{"-t", "5", "-n", "--ignore-blocked"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 2, Failed: 3},
			wantErr:   "dagsync is idle but there are 3 failed and 2 blocked nodes",
			wantCalls: 1,
		},
		{
			name:      "both blocked and failed masked with both ignore flags",
			args:      []string{"-t", "5", "--ignore-blocked", "--ignore-failed"},
			resp:      protocol.WaitResult{Idle: true, Blocked: 2, Failed: 3},
			wantCalls: 1,
		},
		{
			name:      "not idle returns timeout error even with ignore flags",
			args:      []string{"-t", "5", "-n", "--ignore-blocked", "--ignore-failed"},
			resp:      protocol.WaitResult{Idle: false, Blocked: 1, Failed: 1},
			wantErr:   "timeout waiting for dagsync to be idle",
			wantCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, cacheDir := setupTestCachemanCmd(t)
			var calls atomic.Int32
			startMockCachemanHTTP(t, cacheDir, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/sync/wait", r.URL.Path)
				calls.Add(1)
				require.NoError(t, json.NewEncoder(w).Encode(tc.resp))
			})

			wCmd := NewWaitCmd(c)
			wCmd.CachemanProvider = &cmd.CachemanProvider{
				Cacheman: client.NewClient(cacheDir, time.Second),
			}
			t.Cleanup(func() { _ = wCmd.Cacheman.Close() })

			var out bytes.Buffer
			wCmd.out = &out

			fl := pflag.NewFlagSet("wait", pflag.ContinueOnError)
			wCmd.RegisterFlags(fl)
			require.NoError(t, fl.Parse(tc.args))

			err := wCmd.Exec(context.Background(), fl)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantCalls, calls.Load())

			var got protocol.WaitResult
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			require.Equal(t, tc.resp, got)
		})
	}
}

func TestWaitCmd_Retries(t *testing.T) {
	t.Run("unavailable then idle", func(t *testing.T) {
		c, cacheDir := setupTestCachemanCmd(t)
		var calls atomic.Int32
		startMockCachemanHTTP(t, cacheDir, func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				http.Error(w, "sync client not initialized", http.StatusServiceUnavailable)
				return
			}
			require.NoError(t, json.NewEncoder(w).Encode(protocol.WaitResult{Idle: true}))
		})

		// With --no-retry, fails on first unavailable response without retrying.
		{
			wCmd := NewWaitCmd(c)
			wCmd.CachemanProvider = &cmd.CachemanProvider{
				Cacheman: client.NewClient(cacheDir, time.Second),
			}
			t.Cleanup(func() { _ = wCmd.Cacheman.Close() })
			var out bytes.Buffer
			wCmd.out = &out

			fl := pflag.NewFlagSet("wait", pflag.ContinueOnError)
			wCmd.RegisterFlags(fl)
			require.NoError(t, fl.Parse([]string{"-t", "5", "-n"}))

			err := wCmd.Exec(context.Background(), fl)
			require.ErrorContains(t, err, "sync client not initialized")
			require.Equal(t, int32(1), calls.Load())
			require.Empty(t, out.String())
		}

		// Reset counter: without --no-retry, retries when unavailable and succeeds on second attempt.
		calls.Store(0)
		{
			wCmd := NewWaitCmd(c)
			wCmd.CachemanProvider = &cmd.CachemanProvider{
				Cacheman: client.NewClient(cacheDir, time.Second),
			}
			t.Cleanup(func() { _ = wCmd.Cacheman.Close() })
			var out bytes.Buffer
			wCmd.out = &out

			fl := pflag.NewFlagSet("wait", pflag.ContinueOnError)
			wCmd.RegisterFlags(fl)
			require.NoError(t, fl.Parse([]string{"-t", "5"}))

			err := wCmd.Exec(context.Background(), fl)
			require.NoError(t, err)
			require.Equal(t, int32(2), calls.Load())

			var got protocol.WaitResult
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			require.Equal(t, protocol.WaitResult{Idle: true}, got)
		}
	})

	t.Run("retries on non-idle, blocked, and failed until resolved", func(t *testing.T) {
		c, cacheDir := setupTestCachemanCmd(t)
		var calls atomic.Int32
		responses := []protocol.WaitResult{
			{Idle: false, Blocked: 1, Failed: 1},
			{Idle: true, Blocked: 1, Failed: 0},
			{Idle: true, Blocked: 0, Failed: 1},
			{Idle: true, Blocked: 0, Failed: 0},
		}
		startMockCachemanHTTP(t, cacheDir, func(w http.ResponseWriter, r *http.Request) {
			idx := int(calls.Add(1)) - 1
			if idx >= len(responses) {
				idx = len(responses) - 1
			}
			require.NoError(t, json.NewEncoder(w).Encode(responses[idx]))
		})

		wCmd := NewWaitCmd(c)
		wCmd.CachemanProvider = &cmd.CachemanProvider{
			Cacheman: client.NewClient(cacheDir, time.Second),
		}
		t.Cleanup(func() { _ = wCmd.Cacheman.Close() })
		var out bytes.Buffer
		wCmd.out = &out

		fl := pflag.NewFlagSet("wait", pflag.ContinueOnError)
		wCmd.RegisterFlags(fl)
		require.NoError(t, fl.Parse([]string{"-t", "10"}))

		err := wCmd.Exec(context.Background(), fl)
		require.NoError(t, err)
		require.Equal(t, int32(4), calls.Load())

		var got protocol.WaitResult
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		require.Equal(t, protocol.WaitResult{Idle: true, Blocked: 0, Failed: 0}, got)
	})
}
