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

package ninjago

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/ninja-go/build"
	ninjaruntime "github.com/google/ninja-go/runtime"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/ninjago/ninjalog"
	"github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
)

var errGate = errors.New("gate closed")

// gateStore blocks MapResults, GetObject and PutObject until release is closed, then fails
// them.
type gateStore struct {
	entities.CASStore
	release chan struct{}
}

func (s *gateStore) MapResults(context.Context, entities.Hash) ([]entities.Hash, error) {
	<-s.release
	return nil, errGate
}

func (s *gateStore) GetObject(context.Context, entities.Hash) ([]byte, error) {
	<-s.release
	return nil, errGate
}

func (s *gateStore) PutObject(context.Context, entities.Hash, []byte) error {
	<-s.release
	return errGate
}

type gateClient struct {
	abfsClient
	store *gateStore
}

func (c gateClient) Store() entities.CASStore { return c.store }

type progressCounts struct {
	builders, prepare, lookup, clean int64
}

func (p *buildProgress) counts() progressCounts {
	return progressCounts{
		builders: p.builders.Load(),
		prepare:  p.prepare.Load(),
		lookup:   p.lookup.Load(),
		clean:    p.clean.Load(),
	}
}

func newGateBackend(t *testing.T) (*ABFSBackend, *gateStore) {
	t.Helper()
	g := loadCountGraph(t)
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("out", 0755))

	store := &gateStore{release: make(chan struct{})}
	c := NewABFSBackend()
	c.abfs = gateClient{store: store}
	c.config = &Configuration{}
	c.graph = g
	c.log = &warnLog{}
	return c, store
}

func gateStep(c *ABFSBackend, target string) *build.Step {
	step := build.NewStep(c.graph.Targets.Get(target))
	step.LoadCommand()
	return step
}

func TestBuildProgress_Phases(t *testing.T) {
	tests := []struct {
		name string
		// call blocks in the gate store, or before it when the hash fetchers are not running.
		call         func(c *ABFSBackend, step *build.Step)
		hashFetchers bool
		want         progressCounts
		// noEvent is set when the call fails before the cache lookup, which ends the build.
		noEvent bool
	}{
		{
			name: "cache lookup",
			call: func(c *ABFSBackend, step *build.Step) {
				_, _ = c.ApplyIfCached(step)
			},
			hashFetchers: true,
			want:         progressCounts{lookup: 1},
		},
		{
			name: "input collection",
			call: func(c *ABFSBackend, step *build.Step) {
				_, _ = c.ApplyIfCached(step)
			},
			want:    progressCounts{prepare: 1},
			noEvent: true,
		},
		{
			name: "clean check",
			call: func(c *ABFSBackend, step *build.Step) {
				c.logEntries.Put(step.Node, &ninjalog.LogEntry{})
				_, _ = c.IsClean(step)
			},
			hashFetchers: true,
			want:         progressCounts{clean: 1},
		},
		{
			name: "delayed cache recheck",
			call: func(c *ABFSBackend, step *build.Step) {
				c.evals.Put(step.Node, &Eval{step: step, req: &binding.EvalRequest{}, triedResps: map[entities.Hash]struct{}{}})
				c.eval(context.Background(), step, ninjalog.RunTypeLocal)
			},
			hashFetchers: true,
			want:         progressCounts{lookup: 1},
		},
		{
			name: "exec",
			call: func(c *ABFSBackend, step *build.Step) {
				req := &binding.EvalRequest{Targets: step.Node.Targets}
				_, _ = c.exec(context.Background(), &Eval{step: step, req: req}, ninjalog.RunTypeLocalNoTap)
			},
			hashFetchers: true,
			want:         progressCounts{builders: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, store := newGateBackend(t)
			target := "out/a"
			if !tt.hashFetchers {
				// out/result reads out/a, whose hash is then fetched again and the fetch waits
				// for a hash fetcher.
				target = "out/result"
				c.hashes.Put("out/a", notExistsStat)
			} else {
				c.startHashFetchers()
				t.Cleanup(func() { close(c.hashFetchC) })
			}
			step := gateStep(c, target)

			done := make(chan struct{})
			go func() {
				defer close(done)
				tt.call(c, step)
			}()
			require.Eventually(t, func() bool { return c.progress.counts() == tt.want }, 5*time.Second, time.Millisecond)
			require.Zero(t, c.progress.events.Load())

			close(store.release)
			if !tt.hashFetchers {
				c.startHashFetchers()
				t.Cleanup(func() { close(c.hashFetchC) })
			}
			<-done
			require.Equal(t, progressCounts{}, c.progress.counts())
			if tt.noEvent {
				require.Zero(t, c.progress.events.Load())
			} else {
				require.Positive(t, c.progress.events.Load())
			}
		})
	}
}

func TestBuildProgress_DirsAndRSP(t *testing.T) {
	tests := []struct {
		name string
		call func(c *ABFSBackend, step *build.Step) error
	}{
		{name: "dirs", call: (*ABFSBackend).CreateDirs},
		{name: "rsp", call: (*ABFSBackend).CreateRSP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newGateBackend(t)
			step := gateStep(c, "out/a")

			// The call does not block, so repeat it until a check finds it running.
			stop := make(chan struct{})
			done := make(chan error)
			go func() {
				for {
					select {
					case <-stop:
						close(done)
						return
					default:
					}
					if err := tt.call(c, step); err != nil {
						done <- err
						return
					}
				}
			}()
			require.Eventually(t, func() bool { return c.progress.counts() == progressCounts{prepare: 1} }, 5*time.Second, 10*time.Microsecond)
			close(stop)
			require.NoError(t, <-done)

			// Input preparation is not a progress event of its own.
			require.Equal(t, progressCounts{}, c.progress.counts())
			require.Zero(t, c.progress.events.Load())
		})
	}
}

// lastPusher keeps only the last report.
type lastPusher struct {
	req protocol.PushBuildProgressReq
}

func (p *lastPusher) PushBuildProgress(req *protocol.PushBuildProgressReq) (*protocol.PushBuildProgressResp, error) {
	p.req = *req
	return &protocol.PushBuildProgressResp{Enabled: true}, nil
}

// TestBuildProgress_EventBeforeBuildersDone checks that a report with idle builders never
// misses the progress event of a step that left exec.
func TestBuildProgress_EventBeforeBuildersDone(t *testing.T) {
	var p buildProgress
	var entered atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			func() {
				defer p.end(p.begin(&p.builders))
				entered.Store(i)
			}()
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	pusher := &lastPusher{}
	start := time.Now()
	r := newProgressReporter(&p, pusher, "", start)
	deadline := start.Add(500 * time.Millisecond)
	for now := time.Now(); now.Before(deadline); now = time.Now() {
		n := entered.Load()
		r.report(now)
		if pusher.req.BuildersBusy == 0 {
			require.GreaterOrEqual(t, r.lastEvents, n, "builders idle but the step that left exec has no progress event")
		}
	}
}

type fakePusher struct {
	mu      sync.Mutex
	reqs    []protocol.PushBuildProgressReq
	resp    *protocol.PushBuildProgressResp
	err     error
	release chan struct{}
}

func (f *fakePusher) PushBuildProgress(req *protocol.PushBuildProgressReq) (*protocol.PushBuildProgressResp, error) {
	if f.release != nil {
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, *req)
	return f.resp, f.err
}

func (f *fakePusher) last() protocol.PushBuildProgressReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func TestProgressReporter_Report(t *testing.T) {
	var p buildProgress
	pusher := &fakePusher{resp: &protocol.PushBuildProgressResp{Enabled: true}}
	start := time.Unix(1000, 0)
	r := newProgressReporter(&p, pusher, "build-1", start)

	p.prepare.Add(2)
	p.lookup.Add(3)
	p.clean.Add(4)
	require.True(t, r.report(start.Add(15*time.Second)))
	got := pusher.last()
	require.NotEmpty(t, got.RunID)
	require.Equal(t, "build-1", got.BuildID)
	require.InDelta(t, 15.0, got.IntervalSecs, 1e-9)
	require.InDelta(t, 15.0, got.StallSecs, 1e-9)
	require.Equal(t, int64(0), got.BuildersBusy)
	require.Equal(t, int64(2), got.ChecksPrepare)
	require.Equal(t, int64(3), got.ChecksLookup)
	require.Equal(t, int64(4), got.ChecksClean)

	p.builders.Add(1)
	require.True(t, r.report(start.Add(30*time.Second)))
	require.InDelta(t, 30.0, pusher.last().StallSecs, 1e-9)
	require.Equal(t, int64(1), pusher.last().BuildersBusy)

	p.events.Add(1)
	require.True(t, r.report(start.Add(45*time.Second)))
	require.InDelta(t, 0.0, pusher.last().StallSecs, 1e-9)
	require.True(t, r.report(start.Add(60*time.Second)))
	require.InDelta(t, 15.0, pusher.last().StallSecs, 1e-9)
	require.Equal(t, got.RunID, pusher.last().RunID)
}

// serveCacheman serves handler on the HTTP socket of a cache dir and returns the dir.
func serveCacheman(t *testing.T, handler http.Handler) string {
	t.Helper()
	dir := t.TempDir()
	lis, err := net.Listen("unix", path.Join(dir, "http.socket"))
	require.NoError(t, err)
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })
	return dir
}

func TestProgressReporter_Stops(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    bool
	}{
		{
			name: "enabled",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"Enabled": true}`))
			},
			want: true,
		},
		{
			name: "metrics off",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"Enabled": false}`))
			},
		},
		{
			name: "server error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := mux.NewRouter()
			r.HandleFunc("/push-build-progress", tt.handler).Methods("POST")
			dir := serveCacheman(t, r)
			var p buildProgress
			rep := newProgressReporter(&p, newProgressClient(dir), "", time.Now())
			require.Equal(t, tt.want, rep.report(time.Now()))
		})
	}

	t.Run("old cacheman", func(t *testing.T) {
		r := mux.NewRouter()
		r.HandleFunc("/push-build-metrics", func(http.ResponseWriter, *http.Request) {}).Methods("POST")
		dir := serveCacheman(t, r)
		var p buildProgress
		rep := newProgressReporter(&p, newProgressClient(dir), "", time.Now())

		tick := make(chan time.Time)
		go rep.run(tick)
		tick <- time.Now()
		select {
		case <-rep.done:
		case <-time.After(5 * time.Second):
			t.Fatal("reporter still running after a 404")
		}
	})
}

func TestProgressReporter_CachemanUnavailable(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		var p buildProgress
		rep := newProgressReporter(&p, newProgressClient(t.TempDir()), "", time.Now())
		require.True(t, rep.report(time.Now()))
	})

	t.Run("hung", func(t *testing.T) {
		dir := serveCacheman(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		var p buildProgress
		rep := newProgressReporter(&p, newProgressClient(dir), "", time.Now())
		start := time.Now()
		require.True(t, rep.report(time.Now()))
		require.Less(t, time.Since(start), progressReportTimeout+time.Second)
	})

	t.Run("stop while a report hangs", func(t *testing.T) {
		var p buildProgress
		pusher := &fakePusher{resp: &protocol.PushBuildProgressResp{Enabled: true}, release: make(chan struct{})}
		defer close(pusher.release)
		rep := newProgressReporter(&p, pusher, "", time.Now())
		tick := make(chan time.Time)
		go rep.run(tick)
		tick <- time.Now()

		start := time.Now()
		rep.stop()
		require.Less(t, time.Since(start), 100*time.Millisecond)
	})
}

func TestBuildProgress_ReporterRunsWithBuild(t *testing.T) {
	c, _ := newGateBackend(t)
	c.config = &Configuration{NoARES: true, CacheDir: t.TempDir()}
	c.outDir = "out"
	require.NoError(t, os.WriteFile("out/.build_start", []byte(`{"BuildID": "build-1"}`), 0644))

	params := ninjaruntime.NewRunParams()
	params.CliFlags = &ninjaruntime.CliFlags{ConcurrencyLevel: 1}
	params.Log = c.log
	ctx := context.WithValue(context.Background(), ninjaruntime.RunParamsKey, params)
	ctx = context.WithValue(ctx, ninjaruntime.BackendKey, build.BuildBackend(c))
	require.NoError(t, c.BuildInit(build.NewEngine(ctx, c.graph)))
	require.NotNil(t, c.reporter)
	require.Equal(t, "build-1", c.reporter.req.BuildID)

	require.NoError(t, c.FinalizeBuild(nil))
	select {
	case <-c.reporter.done:
	case <-time.After(5 * time.Second):
		t.Fatal("reporter still running after the build")
	}
}

func TestStopProgressReporter(t *testing.T) {
	// A dry run and a failed BuildInit leave no reporter, and stopping none is a no-op.
	c := NewABFSBackend()
	c.stopProgressReporter()

	var p buildProgress
	pusher := &fakePusher{resp: &protocol.PushBuildProgressResp{Enabled: true}}
	c.reporter = newProgressReporter(&p, pusher, "", time.Now())
	tick := make(chan time.Time)
	go c.reporter.run(tick)
	c.stopProgressReporter()
	select {
	case <-c.reporter.done:
	case <-time.After(5 * time.Second):
		t.Fatal("reporter still running after stop")
	}
}

var _ progressPusher = (*client.HttpClient)(nil)
