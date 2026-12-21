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
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// statsToucher returns the stats it is set to.
type statsToucher struct {
	fakeToucher
	mu    sync.Mutex
	stats gc.TouchStats
	late  atomic.Bool
}

func (f *statsToucher) Late() bool { return f.late.Load() }

func (f *statsToucher) Stats() gc.TouchStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

func (f *statsToucher) set(st gc.TouchStats) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats = st
}

// newHeartbeatServer returns a server on the emulators with the GC hooks on,
// its first heartbeat written, and a statsToucher in place of its toucher.
func newHeartbeatServer(t *testing.T, interval time.Duration) (*GCPServer, *statsToucher) {
	t.Helper()
	s := newEmulatorCASDBServer(t)
	require.NoError(t, s.enableGCHooks(context.Background(), &NewServerOpts{GCHeartbeatInterval: interval, GCTouchInterval: 36 * time.Hour, CacheTTL: 6 * time.Hour}))
	t.Cleanup(s.stopGCHooks)
	s.gcHooks.toucher.Close()
	st := &statsToucher{}
	s.gcHooks.toucher = st
	return s, st
}

func readServer(t *testing.T, s *GCPServer) gc.Server {
	t.Helper()
	servers, err := gc.ReadServers(context.Background(), s.casdb.SpannerClient())
	require.NoError(t, err)
	require.Len(t, servers, 1)
	return servers[0]
}

// The first heartbeat is written before enableGCHooks returns, with the
// server's settings, so a server has its row before its first call.
func TestGCHooks_Heartbeat(t *testing.T) {
	require := require.New(t)
	s, _ := newHeartbeatServer(t, time.Hour)
	r := readServer(t, s)
	require.Equal(s.gcHooks.server.ID, r.ID)
	require.Equal(int64(gc.ExtractorVersion), r.Version)
	require.Equal(int64(5), r.Version, "the version of the GC rules that rescue the request of map results")
	require.True(r.GC)
	require.True(r.LinkValidation)
	require.Equal(36*time.Hour, r.TouchInterval)
	require.Equal(6*time.Hour, r.CacheTTL)
	require.Equal(time.Hour, r.HeartbeatInterval)
	require.WithinDuration(time.Now(), r.LastSeen, time.Minute)
	require.Zero(r.TouchLossTime)
	require.Zero(r.StoppedAt)
	require.Zero(s.gcHooks.heartbeatFailures.Load())
}

// A heartbeat after a lost touch records the loss with its commit time; one
// without a new loss keeps the recorded time.
func TestGCHooks_HeartbeatRecordsLostTouches(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s, st := newHeartbeatServer(t, time.Hour)
	require.NoError(s.heartbeat(ctx))
	require.Zero(readServer(t, s).TouchLossTime)

	st.set(gc.TouchStats{Written: 5, Dropped: 1})
	require.NoError(s.heartbeat(ctx))
	r := readServer(t, s)
	require.Equal(r.LastSeen, r.TouchLossTime)
	first := r.TouchLossTime

	st.set(gc.TouchStats{Written: 9, Dropped: 1})
	require.NoError(s.heartbeat(ctx))
	r = readServer(t, s)
	require.Equal(first, r.TouchLossTime)
	require.True(r.LastSeen.After(first))

	st.set(gc.TouchStats{Written: 9, Dropped: 1, Failed: 1})
	require.NoError(s.heartbeat(ctx))
	r = readServer(t, s)
	require.Equal(r.LastSeen, r.TouchLossTime)
	require.True(r.TouchLossTime.After(first))
}

// Lost map row touches are recorded apart, in MapRowLossTime: a map row touch
// only keeps an eval map row within its retention, so the collector does not
// count them as lost touches. A lost object touch still is one.
func TestGCHooks_HeartbeatRecordsLostMapRowTouchesApart(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s, st := newHeartbeatServer(t, time.Hour)
	st.set(gc.TouchStats{Written: 5, MapRowsWritten: 5, MapRowsDropped: 3})
	require.NoError(s.heartbeat(ctx))
	r := readServer(t, s)
	require.Zero(r.TouchLossTime)
	require.Equal(r.LastSeen, r.MapRowLossTime)
	first := r.MapRowLossTime

	st.set(gc.TouchStats{Written: 5, Dropped: 1, MapRowsWritten: 5, MapRowsDropped: 3})
	require.NoError(s.heartbeat(ctx))
	r = readServer(t, s)
	require.Equal(r.LastSeen, r.TouchLossTime)
	require.Equal(first, r.MapRowLossTime)

	st.set(gc.TouchStats{Written: 5, Dropped: 1, MapRowsWritten: 5, MapRowsDropped: 3, MapRowsFailed: 1})
	require.NoError(s.heartbeat(ctx))
	r = readServer(t, s)
	require.True(r.TouchLossTime.Before(r.LastSeen))
	require.Equal(r.LastSeen, r.MapRowLossTime)

	// So does the stop.
	s2, st2 := newHeartbeatServer(t, time.Hour)
	st2.set(gc.TouchStats{MapRowsDropped: 1, MapRowsFailed: 1})
	logged := captureLog(t)
	s2.stopGCHooks()
	r = readServer(t, s2)
	require.NotZero(r.StoppedAt)
	require.Zero(r.TouchLossTime)
	require.Equal(r.StoppedAt, r.MapRowLossTime)
	require.Contains(logged.String(), "recorded lost map row touches in the GC heartbeat row "+r.ID)
	require.NotContains(logged.String(), "recorded lost object touches")
}

// A heartbeat records a loss while the toucher holds touches that it will
// count as failed once it writes them, as after a freeze of the process.
func TestGCHooks_HeartbeatRecordsLateTouches(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s, st := newHeartbeatServer(t, time.Hour)
	require.NoError(s.heartbeat(ctx))
	require.Zero(readServer(t, s).TouchLossTime)
	st.late.Store(true)
	require.NoError(s.heartbeat(ctx))
	r := readServer(t, s)
	require.Equal(r.LastSeen, r.TouchLossTime)
}

// A heartbeat attempt that starts more than the interval plus the touch
// drain bound after the last one records a loss: the process was frozen with
// its monotonic clock running, and touches of that time may land late.
func TestGCHooks_HeartbeatRecordsAGap(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	now := uint32(1000)
	setCacheNow(t, &now)
	s, _ := newHeartbeatServer(t, time.Hour)
	bound := uint32((time.Hour + gc.TouchDrainBound) / time.Second)
	now += bound
	require.NoError(s.heartbeat(ctx))
	require.Zero(readServer(t, s).TouchLossTime)

	// A failed attempt counts as an attempt, and the gap stays recorded
	// until a heartbeat is written.
	orig := writeServer
	t.Cleanup(func() { writeServer = orig })
	writeServer = func(context.Context, *spanner.Client, *gc.Server, bool, bool) error {
		return status.Error(codes.Unavailable, "injected")
	}
	now += bound + 1
	require.Error(s.heartbeat(ctx))
	writeServer = orig
	now++
	require.NoError(s.heartbeat(ctx))
	r := readServer(t, s)
	require.Equal(r.LastSeen, r.TouchLossTime)
}

// A server that stops keeps its row and records the stop, and the touches it
// lost while stopping, so that the collector can tell a clean stop from a
// crash for as long as it needs the row.
func TestGCHooks_StopKeepsHeartbeatRow(t *testing.T) {
	for _, lose := range []bool{false, true} {
		t.Run(fmt.Sprintf("touches lost %v", lose), func(t *testing.T) {
			require := require.New(t)
			s, st := newHeartbeatServer(t, time.Hour)
			if lose {
				st.set(gc.TouchStats{Failed: 1})
			}
			logged := captureLog(t)
			s.stopGCHooks()
			r := readServer(t, s)
			require.NotZero(r.StoppedAt)
			if lose {
				require.Equal(r.StoppedAt, r.TouchLossTime)
				require.Contains(logged.String(), "recorded lost object touches in the GC heartbeat row "+r.ID)
			} else {
				require.Zero(r.TouchLossTime)
			}
			require.Contains(logged.String(), "GC touches at stop:")
		})
	}
}

// A server whose first heartbeat cannot be written does not start, so that
// no server rescues or touches without a row the collector can check.
func TestGCHooks_FirstHeartbeatFailureStopsStart(t *testing.T) {
	require := require.New(t)
	s := newEmulatorCASDBServer(t)
	orig, origTimeout := writeServer, firstHeartbeatTimeout
	t.Cleanup(func() { writeServer, firstHeartbeatTimeout = orig, origTimeout })
	writeServer = func(context.Context, *spanner.Client, *gc.Server, bool, bool) error {
		return status.Error(codes.PermissionDenied, "injected")
	}
	firstHeartbeatTimeout = 200 * time.Millisecond
	err := s.enableGCHooks(context.Background(), &NewServerOpts{GCHeartbeatInterval: time.Minute, GCTouchInterval: time.Hour, CacheTTL: time.Hour})
	require.ErrorContains(err, "failed to write the first GC heartbeat")
	require.Nil(s.gcHooks.stopHeartbeat)
	servers, err := gc.ReadServers(context.Background(), s.casdb.SpannerClient())
	require.NoError(err)
	require.Empty(servers)
}

// A start that is cancelled, for example by a stop signal, stops retrying
// the first heartbeat at once.
func TestGCHooks_FirstHeartbeatStopsWithStartContext(t *testing.T) {
	require := require.New(t)
	s := newEmulatorCASDBServer(t)
	orig := writeServer
	t.Cleanup(func() { writeServer = orig })
	writeServer = func(context.Context, *spanner.Client, *gc.Server, bool, bool) error {
		return status.Error(codes.Unavailable, "injected")
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	err := s.enableGCHooks(ctx, &NewServerOpts{GCHeartbeatInterval: time.Minute, GCTouchInterval: time.Hour, CacheTTL: time.Hour})
	require.ErrorIs(err, context.Canceled)
	require.Less(time.Since(start), firstHeartbeatRetry)
	require.Nil(s.gcHooks.stopHeartbeat)
}

// Once the last successful heartbeat is older than two intervals plus the
// write timeout, every call that reads or writes the store answers Unavailable and the health probe fails,
// until a heartbeat succeeds again. A server that lost its Spanner writes must
// not serve uses whose lost touches no row would show.
func TestGCHooks_StopsServingWithStaleHeartbeat(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	now := uint32(1000)
	setCacheNow(t, &now)
	s, _ := newHeartbeatServer(t, gc.MaxHeartbeatInterval)
	key := putBlob(t, s, "stale heartbeat")
	var failing atomic.Bool
	orig := writeServer
	t.Cleanup(func() { writeServer = orig })
	writeServer = func(ctx context.Context, c *spanner.Client, sv *gc.Server, lost, mapRowsLost bool) error {
		if failing.Load() {
			return status.Error(codes.PermissionDenied, "injected")
		}
		return orig(ctx, c, sv, lost, mapRowsLost)
	}
	// Every call that reads or writes the store, each with the code it got.
	// The calls run in this order: PutRefs creates the server and project
	// that the later ref reads look up.
	var n atomic.Int32
	type namedCall struct {
		name string
		call func() error
	}
	calls := []namedCall{
		{"Headers", func() error { _, err := s.Headers(ctx, []entities.Hash{key}); return err }},
		{"GetObject", func() error { return readObject(s, key) }},
		{"PutObject", func() error {
			content := fmt.Sprintf("put %d", n.Add(1))
			return putRaw(s, objects.HashBlobBytes([]byte(content)), fmt.Appendf(nil, "blob %d\x00%s", len(content), content))
		}},
		{"MapResults", func() error { _, err := s.MapResults(ctx, key); return err }},
		{"AddMapResult", func() error { return s.AddMapResult(ctx, key, key) }},
		{"PutRefs", func() error {
			return s.PutRefs(ctx, "example.com", "p", []remote.RefHash{{Ref: "refs/heads/main", Hash: key}})
		}},
		{"XchgRefs", func() error {
			return s.XchgRefs(ctx, "example.com", "p", []remote.RefXchg{{Ref: fmt.Sprintf("refs/heads/x%d", n.Add(1)), Desired: key}})
		}},
		{"GetRefs", func() error { _, err := s.GetRefs(ctx, "example.com", "p", []string{"refs/heads/main"}); return err }},
		{"SearchRefs", func() error {
			_, err := s.SearchRefs(ctx, "example.com", "p", "refs/heads/", 10)
			return err
		}},
	}
	serving := func() error {
		herr := calls[0].call()
		for _, c := range calls[1:] {
			err := c.call()
			require.Equal(clientCode(herr), clientCode(err), "%s: %v", c.name, err)
		}
		require.Equal(clientCode(herr), clientCode(s.CheckGCHeartbeat(ctx)))
		return herr
	}
	require.NoError(serving())

	failing.Store(true)
	stale := uint32(2*gc.MaxHeartbeatInterval/time.Second + heartbeatTimeout/time.Second)
	now += uint32(gc.MaxHeartbeatInterval / time.Second)
	require.Error(s.heartbeat(ctx))
	require.NoError(serving(), "one failed heartbeat")
	now = 1000 + stale
	require.NoError(serving())
	now++
	err := serving()
	require.Equal(codes.Unavailable, clientCode(err), err)
	require.ErrorContains(err, "GC heartbeat stale")

	failing.Store(false)
	require.NoError(s.heartbeat(ctx))
	require.NoError(serving())
	require.Equal(int64(1), s.gcHooks.heartbeatFailures.Load())
}

// A server with GC needs a cache TTL and a touch interval, without which the
// collector refuses every condemn and delete, and a heartbeat interval of at
// most gc.MaxHeartbeatInterval, because the collector waits that long for
// one.
func TestGCHooks_RejectsBadDurations(t *testing.T) {
	tests := []struct {
		name string
		opts NewServerOpts
		want string
	}{
		{"negative TTL", NewServerOpts{CacheTTL: -time.Second, GCHeartbeatInterval: time.Minute}, "invalid negative cache TTL"},
		{"no TTL", NewServerOpts{GCTouchInterval: time.Hour}, "invalid cache TTL 0: with GC it must be above 0"},
		{"no touch interval", NewServerOpts{CacheTTL: time.Hour}, "invalid GC touch interval 0: with GC it must be above 0"},
		{"long heartbeat", NewServerOpts{CacheTTL: time.Hour, GCTouchInterval: time.Hour, GCHeartbeatInterval: 11 * time.Minute}, "invalid GC heartbeat interval 11m0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := createTestServerWithCASDB(t)
			tt.opts.GC = true
			require.ErrorContains(t, s.startGCHooks(context.Background(), &tt.opts), tt.want)
		})
	}
}

// The heartbeat interval is fixed; zero uses the default. A server that only
// reads, as the collector's commands run it, needs no TTL, touches or
// heartbeat.
func TestGCHookOpts(t *testing.T) {
	require := require.New(t)
	o, err := gcHookOpts(&NewServerOpts{GC: true, CacheTTL: DefaultCacheTTL, GCTouchInterval: DefaultGCTouchInterval})
	require.NoError(err)
	require.Equal(DefaultGCHeartbeatInterval, o.GCHeartbeatInterval)

	o, err = gcHookOpts(&NewServerOpts{GC: true, CacheTTL: time.Hour, GCTouchInterval: time.Hour, GCHeartbeatInterval: time.Minute})
	require.NoError(err)
	require.Equal(time.Minute, o.GCHeartbeatInterval)

	o, err = gcHookOpts(&NewServerOpts{GC: true, GCReadOnly: true})
	require.NoError(err)
	require.Zero(o.GCHeartbeatInterval)
}
