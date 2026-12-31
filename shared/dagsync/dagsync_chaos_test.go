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

package dagsync_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

type chaosAccessor struct {
	mu      sync.RWMutex
	blobs   map[entities.Hash][]byte
	objects map[entities.Hash][]byte
}

func newChaosAccessor() *chaosAccessor {
	return &chaosAccessor{
		blobs:   make(map[entities.Hash][]byte),
		objects: make(map[entities.Hash][]byte),
	}
}

func (a *chaosAccessor) putBlob(h entities.Hash, data []byte) {
	a.mu.Lock()
	a.blobs[h] = data
	a.mu.Unlock()
}

func (a *chaosAccessor) deleteBlob(h entities.Hash) {
	a.mu.Lock()
	delete(a.blobs, h)
	a.mu.Unlock()
}

func (a *chaosAccessor) putObject(h entities.Hash, data []byte) {
	a.mu.Lock()
	a.objects[h] = data
	a.mu.Unlock()
}

func (a *chaosAccessor) deleteObject(h entities.Hash) {
	a.mu.Lock()
	delete(a.objects, h)
	a.mu.Unlock()
}

func (a *chaosAccessor) GetObject(_ context.Context, key entities.Hash) ([]byte, error) {
	a.mu.RLock()
	buf, ok := a.objects[key]
	a.mu.RUnlock()
	if !ok {
		return nil, entities.ErrNotExist
	}
	return buf, nil
}

func (a *chaosAccessor) OpenBlob(_ context.Context, key entities.Hash) (dagsync.ReadSizeCloser, error) {
	a.mu.RLock()
	buf, ok := a.blobs[key]
	a.mu.RUnlock()
	if !ok {
		return nil, entities.ErrNotExist
	}
	return &blobReadSizeCloser{rc: io.NopCloser(bytes.NewReader(buf)), size: int64(len(buf))}, nil
}

type chaosUpdater struct {
	*inmemory.InMemoryServer

	down        atomic.Bool
	failHeaders atomic.Bool
	rpcCalls    atomic.Int64
	rpcNotify   chan struct{}

	mu        sync.Mutex
	rng       *rand.Rand
	flakeRate float64
	maxJitter time.Duration
	putCalls  map[entities.Hash]int64
	hdrCalls  map[entities.Hash]int64

	onPutObject func(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) (bool, error)
	onPutRefs   func(ctx context.Context, srv, prj string, refs []entities.RefHash) (bool, error)
}

func newChaosUpdater(seed uint64) *chaosUpdater {
	return &chaosUpdater{
		InMemoryServer: inmemory.New(),
		rpcNotify:      make(chan struct{}, 1),
		rng:            rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		putCalls:       make(map[entities.Hash]int64),
		hdrCalls:       make(map[entities.Hash]int64),
	}
}

func (u *chaosUpdater) recordRPC() {
	u.rpcCalls.Add(1)
	if u.rpcNotify != nil {
		select {
		case u.rpcNotify <- struct{}{}:
		default:
		}
	}
}

// waitRPCDelta blocks until at least delta additional RPCs have reached
// chaosUpdater or maxWait elapses (preventing stalls when nodes are in backoff).
func (u *chaosUpdater) waitRPCDelta(delta int64, maxWait time.Duration) {
	target := u.rpcCalls.Load() + delta
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	for u.rpcCalls.Load() < target {
		select {
		case <-u.rpcNotify:
		case <-timer.C:
			return
		}
	}
}

func (u *chaosUpdater) hdrCount(h entities.Hash) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hdrCalls[h]
}

func (u *chaosUpdater) setDown(down bool) {
	u.down.Store(down)
}

func (u *chaosUpdater) setFailHeaders(fail bool) {
	u.failHeaders.Store(fail)
}

func (u *chaosUpdater) setFlake(rate float64, maxJitter time.Duration) {
	u.mu.Lock()
	u.flakeRate = rate
	u.maxJitter = maxJitter
	u.mu.Unlock()
}

func (u *chaosUpdater) maybeFail(ctx context.Context) error {
	u.recordRPC()
	var jitter time.Duration
	var flake bool
	u.mu.Lock()
	if u.rng != nil {
		if u.maxJitter > 0 {
			jitter = time.Duration(u.rng.Int64N(int64(u.maxJitter)))
		}
		if u.flakeRate > 0 && u.rng.Float64() < u.flakeRate {
			flake = true
		}
	}
	u.mu.Unlock()

	if jitter > 0 {
		select {
		case <-time.After(jitter):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if u.down.Load() {
		return status.Error(codes.Unavailable, "chaos remote down")
	}
	if flake {
		return status.Error(codes.DeadlineExceeded, "chaos transient flake")
	}
	return nil
}

func (u *chaosUpdater) seedRemoteBlob(t *testing.T, h entities.Hash, data []byte) {
	t.Helper()
	err := u.InMemoryServer.PutObject(context.Background(), h, remote.NewBlobReader(io.NopCloser(bytes.NewReader(data)), int64(len(data))))
	require.NoError(t, err)
}

func (u *chaosUpdater) hasRemote(hashes ...entities.Hash) bool {
	if len(hashes) == 0 {
		return true
	}
	hdrs, err := u.InMemoryServer.Headers(context.Background(), hashes)
	if err != nil || len(hdrs) != len(hashes) {
		return false
	}
	for _, h := range hdrs {
		if h.IsEmpty() {
			return false
		}
	}
	return true
}

func (u *chaosUpdater) putCount(h entities.Hash) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.putCalls[h]
}

func (u *chaosUpdater) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	u.mu.Lock()
	if u.hdrCalls != nil {
		for _, k := range keys {
			u.hdrCalls[k]++
		}
	}
	u.mu.Unlock()
	if u.failHeaders.Load() {
		return nil, status.Error(codes.Unavailable, "chaos headers down")
	}
	if err := u.maybeFail(ctx); err != nil {
		return nil, err
	}
	return u.InMemoryServer.Headers(ctx, keys)
}

func (u *chaosUpdater) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	if u.onPutObject != nil {
		if handled, err := u.onPutObject(ctx, key, reader); handled {
			return err
		}
	}
	u.mu.Lock()
	if u.putCalls != nil {
		u.putCalls[key]++
	}
	u.mu.Unlock()
	if err := u.maybeFail(ctx); err != nil {
		_ = reader.Close()
		return err
	}
	return u.InMemoryServer.PutObject(ctx, key, reader)
}

func (u *chaosUpdater) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	if err := u.maybeFail(ctx); err != nil {
		return err
	}
	return u.InMemoryServer.AddMapResult(ctx, from, to)
}

func (u *chaosUpdater) PutRefs(ctx context.Context, server, project string, refs []entities.RefHash) error {
	if u.onPutRefs != nil {
		if handled, err := u.onPutRefs(ctx, server, project, refs); handled {
			return err
		}
	}
	if err := u.maybeFail(ctx); err != nil {
		return err
	}
	return u.InMemoryServer.PutRefs(ctx, server, project, refs)
}

func (u *chaosUpdater) XchgRef(ctx context.Context, server, project, ref string, desired, current entities.Hash) error {
	if err := u.maybeFail(ctx); err != nil {
		return err
	}
	return u.InMemoryServer.XchgRef(ctx, server, project, ref, desired, current)
}

func (u *chaosUpdater) XchgRefs(ctx context.Context, server, project string, refs []entities.RefXchg) error {
	if err := u.maybeFail(ctx); err != nil {
		return err
	}
	return u.InMemoryServer.XchgRefs(ctx, server, project, refs)
}

// terminalRefCallback forwards only non-transient callback results (nil,
// ErrLinkBuildFailed, ErrRefMismatch, or unexpected errors) so chaos tests can
// wait for final convergence across retries triggered by missing links or flakes.
func terminalRefCallback(ch chan error) dagsync.Callback {
	return func(err error) {
		var linkErr *remote.ErrObjectLinkValidation
		if errors.As(err, &linkErr) {
			return
		}
		if code := status.Code(err); code == codes.Unavailable || code == codes.DeadlineExceeded {
			return
		}
		select {
		case ch <- err:
		default:
		}
	}
}

func assertNonPlaceholderStatsZero(t *testing.T, d *dagsync.DAGSync) {
	t.Helper()
	stats := d.Stats()
	for stateName, counts := range stats.States {
		if stateName == "placeholder" {
			continue
		}
		for typeName, count := range counts {
			require.Equalf(t, int64(0), count, "expected count 0 for %s/%s, got %d", stateName, typeName, count)
		}
	}
}

func assertAllStatsZero(t *testing.T, d *dagsync.DAGSync) {
	t.Helper()
	stats := d.Stats()
	for stateName, counts := range stats.States {
		for typeName, count := range counts {
			require.Equalf(t, int64(0), count, "expected count 0 for %s/%s, got %d", stateName, typeName, count)
		}
	}
}

func assertStatsSane(t *testing.T, d *dagsync.DAGSync, workers int64) {
	t.Helper()
	stats := d.Stats()
	var running int64
	for stateName, counts := range stats.States {
		for typeName, count := range counts {
			require.GreaterOrEqualf(t, count, int64(0), "negative count for %s/%s: %d", stateName, typeName, count)
			if stateName == "running" {
				running += count
			}
		}
	}
	require.LessOrEqual(t, running, workers, "running count exceeded workers")
}

type chaosBlob struct {
	hash entities.Hash
	data []byte
}

func makeChaosBlob(label string) chaosBlob {
	data := []byte("chaos-blob:" + label)
	return chaosBlob{hash: objects.HashBlobBytes(data), data: data}
}

type chaosDAG struct {
	root   entities.Hash
	nodes  []entities.Hash // all blobs + trees in this DAG
	trees  []entities.Hash // only trees (with encoded data in treeData)
	leaves []chaosBlob
}

// buildChaosDAG constructs a random DAG of depth 1..maxDepth rooted above the given leaves.
func buildChaosDAG(rng *rand.Rand, tag string, leaves []chaosBlob, maxDepth int, treeData map[entities.Hash][]byte) chaosDAG {
	depth := 1 + rng.IntN(maxDepth)
	cur := make([]any, 0, len(leaves))
	var nodes []entities.Hash
	for _, l := range leaves {
		cur = append(cur, l.hash)
		nodes = append(nodes, l.hash)
	}
	var trees []entities.Hash
	for level := range depth {
		nextCount := 1
		if level < depth-1 {
			nextCount = 1 + rng.IntN(3)
		}
		next := make([]any, 0, nextCount)
		for i := range nextCount {
			// Include every item in the current layer across the next layer so all leaves remain reachable.
			var links []any
			if nextCount == 1 {
				links = append(links, cur...)
			} else {
				for idx, item := range cur {
					if idx%nextCount == i || rng.IntN(3) == 0 {
						links = append(links, item)
					}
				}
				if len(links) == 0 {
					links = append(links, cur[rng.IntN(len(cur))])
				}
			}
			// Make sibling trees distinct with a deterministic marker entry count/order.
			if i > 0 && len(links) == len(cur) {
				links = append(links, cur[i%len(cur)])
			}
			tr := newObject(links...)
			treeData[tr.Hash] = tr.Encoded
			trees = append(trees, tr.Hash)
			nodes = append(nodes, tr.Hash)
			next = append(next, tr)
		}
		cur = next
	}
	root := trees[len(trees)-1]
	return chaosDAG{root: root, nodes: nodes, trees: trees, leaves: leaves}
}

func startChaosSync(t *testing.T, updater dagsync.ABFSUpdater, accessor dagsync.ObjectAccessor, workers int, hold time.Duration, maint time.Duration) *dagsync.DAGSync {
	t.Helper()
	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      updater,
		Accessor:     accessor,
		WorkersCount: workers,
		Logger:       log.New(io.Discard, "", 0),
	})
	d.FailCooldown = 2 * time.Millisecond
	d.MaxLinkBuildRetries = 2
	d.HoldMissingLinkDuration = hold
	d.PlaceholderNodeTimeout = 30 * time.Millisecond
	d.MaintenanceRunInterval = maint

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Errorf("DAGSync did not stop promptly on context cancel")
		}
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()
	return d
}

// TestDAGSyncChaosInHoldRecovery exercises concurrent uploads with remote flaps,
// random missing children, rogue-GC blob deletion, delayed local restores during
// the hold window, remote-only children discovered via Headers after an outage,
// and permanent missing children across multiple deterministic seeds.
func TestDAGSyncChaosInHoldRecovery(t *testing.T) {
	for _, seed := range []uint64{1, 7, 42, 1337, 9001} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed+17))
			updater := newChaosUpdater(seed)
			accessor := newChaosAccessor()
			treeData := make(map[entities.Hash][]byte)
			const workers = 4

			d := startChaosSync(t, updater, accessor, workers, time.Hour, 50*time.Millisecond)

			var expectedRemote []entities.Hash
			var permBrokenHashes []entities.Hash
			var permBrokenLeaves []chaosBlob
			var permBrokenParents []entities.Hash
			var lateLocalLeaves []chaosBlob
			var lateRemoteLeaves []chaosBlob
			var lateRemoteParents []entities.Hash
			var evictedRecoverBlobs []chaosBlob
			var evictedPermBlobs []chaosBlob

			// 1. Healthy DAGs (some sharing leaves).
			sharedHealthy := makeChaosBlob(fmt.Sprintf("s%d-shared-healthy", seed))
			accessor.putBlob(sharedHealthy.hash, sharedHealthy.data)
			var healthyRoots []entities.Hash
			for i := range 8 {
				b := makeChaosBlob(fmt.Sprintf("s%d-h-%d", seed, i))
				accessor.putBlob(b.hash, b.data)
				dag := buildChaosDAG(rng, fmt.Sprintf("s%d-h-%d", seed, i), []chaosBlob{b, sharedHealthy}, 3, treeData)
				for _, th := range dag.trees {
					accessor.putObject(th, treeData[th])
				}
				healthyRoots = append(healthyRoots, dag.root)
				expectedRemote = append(expectedRemote, dag.nodes...)
			}

			// 2. Late-local DAGs: 1-2 leaves initially missing, restored during hold window.
			for i := range 6 {
				miss1 := makeChaosBlob(fmt.Sprintf("s%d-ll-%d-a", seed, i))
				miss2 := makeChaosBlob(fmt.Sprintf("s%d-ll-%d-b", seed, i))
				okLeaf := makeChaosBlob(fmt.Sprintf("s%d-ll-%d-ok", seed, i))
				accessor.putBlob(okLeaf.hash, okLeaf.data)
				leaves := []chaosBlob{miss1, okLeaf}
				lateLocalLeaves = append(lateLocalLeaves, miss1)
				if i%2 == 0 {
					leaves = append(leaves, miss2)
					lateLocalLeaves = append(lateLocalLeaves, miss2)
				}
				dag := buildChaosDAG(rng, fmt.Sprintf("s%d-ll-%d", seed, i), leaves, 3, treeData)
				for _, th := range dag.trees {
					accessor.putObject(th, treeData[th])
				}
				expectedRemote = append(expectedRemote, dag.nodes...)
				// Submit parent only; later restoring leaves must auto-wake the whole DAG.
				d.PutObject(dag.root)
			}

			// 3. Late-remote DAGs: child absent locally; enters FailedLinkBuildState, then
			// remote goes down while we seed the child directly onto remote.
			for i := range 4 {
				remLeaf := makeChaosBlob(fmt.Sprintf("s%d-lr-%d", seed, i))
				okLeaf := makeChaosBlob(fmt.Sprintf("s%d-lr-%d-ok", seed, i))
				accessor.putBlob(okLeaf.hash, okLeaf.data)
				dag := buildChaosDAG(rng, fmt.Sprintf("s%d-lr-%d", seed, i), []chaosBlob{remLeaf, okLeaf}, 3, treeData)
				for _, th := range dag.trees {
					accessor.putObject(th, treeData[th])
				}
				lateRemoteLeaves = append(lateRemoteLeaves, remLeaf)
				lateRemoteParents = append(lateRemoteParents, dag.root)
				expectedRemote = append(expectedRemote, dag.nodes...)
			}
			// Fail Headers probes while parents trigger ErrObjectLinkValidation for late-remote
			// leaves, then bring the whole remote down before seeding them remotely.
			updater.setFailHeaders(true)
			for _, root := range lateRemoteParents {
				d.PutObject(root)
			}
			require.Eventually(t, func() bool {
				for _, l := range lateRemoteLeaves {
					if _, ok := d.State(l.hash.String()); !ok {
						return false
					}
				}
				return true
			}, 5*time.Second, time.Millisecond)
			updater.setDown(true)
			updater.setFailHeaders(false)

			// Submit healthy roots and XchgRefs while remote is down.
			type refResult struct {
				ref     string
				desired entities.Hash
				errC    chan error
			}
			var healthyRefs []refResult
			for i, root := range healthyRoots {
				if i%2 == 0 {
					d.PutObject(root)
				} else {
					d.PutTree(root)
				}
				ref := fmt.Sprintf("refs/heads/s%d-h-%d", seed, i)
				ch := make(chan error, 4)
				d.XchgRef("srv", "prj", ref, root, entities.ZeroHash, terminalRefCallback(ch))
				healthyRefs = append(healthyRefs, refResult{ref: ref, desired: root, errC: ch})
			}
			for i, root := range lateRemoteParents {
				ref := fmt.Sprintf("refs/heads/s%d-lr-%d", seed, i)
				ch := make(chan error, 4)
				d.XchgRef("srv", "prj", ref, root, entities.ZeroHash, terminalRefCallback(ch))
				healthyRefs = append(healthyRefs, refResult{ref: ref, desired: root, errC: ch})
			}

			// 4. Permanently missing leaf shared by multiple parents.
			sharedPerm := makeChaosBlob(fmt.Sprintf("s%d-perm-shared", seed))
			permBrokenLeaves = append(permBrokenLeaves, sharedPerm)
			permBrokenHashes = append(permBrokenHashes, sharedPerm.hash)
			for i := range 6 {
				okLeaf := makeChaosBlob(fmt.Sprintf("s%d-pb-%d-ok", seed, i))
				accessor.putBlob(okLeaf.hash, okLeaf.data)
				dag := buildChaosDAG(rng, fmt.Sprintf("s%d-pb-%d", seed, i), []chaosBlob{sharedPerm, okLeaf}, 2, treeData)
				for _, th := range dag.trees {
					accessor.putObject(th, treeData[th])
					permBrokenHashes = append(permBrokenHashes, th)
				}
				permBrokenParents = append(permBrokenParents, dag.root)
				d.PutObject(dag.root)
			}

			// 5. Evicted PutBlobs (some permanently gone, some deleted mid-flight and restored later).
			for i := range 4 {
				rb := makeChaosBlob(fmt.Sprintf("s%d-ev-rec-%d", seed, i))
				evictedRecoverBlobs = append(evictedRecoverBlobs, rb)
				expectedRemote = append(expectedRemote, rb.hash)
				if i%2 == 0 {
					// Present initially, then deleted by rogue GC while remote is down.
					accessor.putBlob(rb.hash, rb.data)
				}
				d.PutBlob(rb.hash)

				pb := makeChaosBlob(fmt.Sprintf("s%d-ev-perm-%d", seed, i))
				evictedPermBlobs = append(evictedPermBlobs, pb)
				permBrokenHashes = append(permBrokenHashes, pb.hash)
				if i%2 == 0 {
					accessor.putBlob(pb.hash, pb.data)
				}
				d.PutBlob(pb.hash)
			}

			// Wait until the initially-present PutBlobs have actually failed Execute while remote
			// is down, then simulate rogue GC deleting them mid-flight.
			for i := 0; i < 4; i += 2 {
				rbHash := evictedRecoverBlobs[i].hash
				pbHash := evictedPermBlobs[i].hash
				require.Eventually(t, func() bool {
					stR, okR := d.State(rbHash.String())
					stP, okP := d.State(pbHash.String())
					return okR && stR == dagsync.FailedState && okP && stP == dagsync.FailedState
				}, 5*time.Second, time.Millisecond)
				accessor.deleteBlob(rbHash)
				accessor.deleteBlob(pbHash)
			}

			// Flap remote reachability while seeding late-remote blobs during outage,
			// pacing each flap step by actual RPC traffic rather than fixed sleeps.
			for _, l := range lateRemoteLeaves {
				updater.seedRemoteBlob(t, l.hash, l.data)
			}
			for step := range 12 {
				updater.setDown(step%3 == 0)
				updater.setFlake(0.4, time.Millisecond)
				if step == 4 {
					// Ensure the first half of late-local leaves have entered link-failure/failed
					// state before restoring them mid-chaos (the other half waits for FailedState below).
					for i, l := range lateLocalLeaves {
						if i%2 == 0 {
							require.Eventually(t, func() bool {
								st, ok := d.State(l.hash.String())
								return ok && (st == dagsync.FailedLinkBuildState || st == dagsync.FailedState)
							}, 5*time.Second, time.Millisecond)
							accessor.putBlob(l.hash, l.data)
							d.PutBlob(l.hash)
						}
					}
				}
				assertStatsSane(t, d, workers)
				updater.waitRPCDelta(4, 25*time.Millisecond)
			}

			// Heal remote and ensure late-local leaves hit terminal FailedState first (so auto-wake is exercised).
			updater.setDown(false)
			updater.setFlake(0, 0)
			for i, l := range lateLocalLeaves {
				if i%2 == 1 {
					require.Eventually(t, func() bool {
						st, ok := d.State(l.hash.String())
						return ok && st == dagsync.FailedState
					}, 5*time.Second, 5*time.Millisecond)
				}
			}
			// Restore remaining late-local leaves and recoverable PutBlobs without re-pushing parents.
			for i, l := range lateLocalLeaves {
				if i%2 == 1 {
					accessor.putBlob(l.hash, l.data)
					d.PutBlob(l.hash)
				}
			}
			for _, rb := range evictedRecoverBlobs {
				accessor.putBlob(rb.hash, rb.data)
				d.PutBlob(rb.hash)
			}

			// Verify all healthy, late-local, late-remote, and recovered PutBlobs reach remote.
			require.Eventually(t, func() bool {
				return updater.hasRemote(expectedRemote...)
			}, 10*time.Second, 10*time.Millisecond, "seed=%d: not all recoverable objects uploaded", seed)

			// Verify all healthy and late-remote XchgRefs succeeded (none terminated during outage).
			for _, rr := range healthyRefs {
				select {
				case err := <-rr.errC:
					require.NoError(t, err, "seed=%d ref=%s", seed, rr.ref)
				case <-time.After(5 * time.Second):
					t.Fatalf("seed=%d ref=%s: timed out waiting for XchgRef callback", seed, rr.ref)
				}
				got, err := updater.GetRefs(context.Background(), "srv", "prj", []string{rr.ref})
				require.NoError(t, err)
				require.Equal(t, []entities.Hash{rr.desired}, got)
			}

			// Permanently broken nodes and evicted PutBlobs must expire out of PendingHashes().
			require.Eventually(t, func() bool {
				pending := make(map[entities.Hash]bool)
				for _, h := range d.PendingHashes() {
					pending[h] = true
				}
				for _, h := range permBrokenHashes {
					if pending[h] {
						return false
					}
				}
				return true
			}, 5*time.Second, 10*time.Millisecond, "seed=%d: permanently broken objects still pinned in PendingHashes", seed)

			// None of the permanently broken parents should have been uploaded.
			for _, ph := range permBrokenParents {
				require.False(t, updater.hasRemote(ph))
			}

			// Restoring permBrokenLeaves later must auto-wake and upload the previously broken parents too.
			for _, l := range permBrokenLeaves {
				accessor.putBlob(l.hash, l.data)
				d.PutBlob(l.hash)
			}
			require.Eventually(t, func() bool {
				return updater.hasRemote(permBrokenParents...)
			}, 5*time.Second, 10*time.Millisecond, "seed=%d: restored perm-broken parents did not auto-upload", seed)
			for _, pb := range evictedPermBlobs {
				accessor.putBlob(pb.hash, pb.data)
				d.PutBlob(pb.hash)
			}
			require.Eventually(t, func() bool {
				return d.Wait(10*time.Millisecond).Err() == nil
			}, 5*time.Second, 10*time.Millisecond)
			assertNonPlaceholderStatsZero(t, d)
			require.Empty(t, d.PendingHashes())
			assertSyncIsGood(t, d)
		})
	}
}

// TestDAGSyncChaosExpiryAndReentry exercises short hold durations with concurrent
// outages, PutObject burst suppression on shared missing children, broken-then-healthy
// XchgRef updates, full maintenance expiry (zero leaked nodes/stats), and re-submission
// of previously broken parents once their missing children reappear.
func TestDAGSyncChaosExpiryAndReentry(t *testing.T) {
	for _, seed := range []uint64{3, 19, 101, 2026} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed^0x55555555))
			updater := newChaosUpdater(seed)
			accessor := newChaosAccessor()
			treeData := make(map[entities.Hash][]byte)
			const workers = 4

			d := startChaosSync(t, updater, accessor, workers, 60*time.Millisecond, 10*time.Millisecond)

			// Seed a shared permanently-missing child with 12 unique parents and 4 XchgRefs.
			missing := makeChaosBlob(fmt.Sprintf("exp-%d-missing", seed))
			var brokenParents []entities.Hash
			var brokenHealthyLeaves []chaosBlob
			for i := range 12 {
				okLeaf := makeChaosBlob(fmt.Sprintf("exp-%d-ok-%d", seed, i))
				accessor.putBlob(okLeaf.hash, okLeaf.data)
				brokenHealthyLeaves = append(brokenHealthyLeaves, okLeaf)
				dag := buildChaosDAG(rng, fmt.Sprintf("exp-%d-b-%d", seed, i), []chaosBlob{missing, okLeaf}, 3, treeData)
				for _, th := range dag.trees {
					accessor.putObject(th, treeData[th])
				}
				brokenParents = append(brokenParents, dag.root)
			}

			// Also create a vanished-after-links tree and a missing PutBlob.
			vanished := newObject(brokenHealthyLeaves[0].hash, brokenHealthyLeaves[1].hash)
			accessor.putObject(vanished.Hash, vanished.Encoded)
			missingBlob := makeChaosBlob(fmt.Sprintf("exp-%d-mb", seed))

			// Create healthy replacement targets for XchgRefs and PutRefs chains.
			var goodTargets []chaosBlob
			for i := range 8 {
				gb := makeChaosBlob(fmt.Sprintf("exp-%d-good-%d", seed, i))
				accessor.putBlob(gb.hash, gb.data)
				goodTargets = append(goodTargets, gb)
				d.PutBlob(gb.hash)
			}

			// Submit broken parents in scrambled order with an initial outage + flakes.
			updater.setDown(true)
			d.PutObject(vanished.Hash)
			d.PutBlob(missingBlob.hash)
			order := rng.Perm(len(brokenParents))
			for _, idx := range order {
				d.PutObject(brokenParents[idx])
			}

			// Queue broken-then-healthy XchgRefs on separate refs during the outage/flake phase.
			var brokenRefErrs []chan error
			var healthyRefErrs []chan error
			for i := range 4 {
				ref := fmt.Sprintf("refs/heads/exp-%d-xchg-%d", seed, i)
				bCh := make(chan error, 4)
				hCh := make(chan error, 4)
				d.XchgRef("srv", "prj", ref, brokenParents[i], entities.ZeroHash, terminalRefCallback(bCh))
				d.XchgRef("srv", "prj", ref, goodTargets[i].hash, entities.ZeroHash, terminalRefCallback(hCh))
				brokenRefErrs = append(brokenRefErrs, bCh)
				healthyRefErrs = append(healthyRefErrs, hCh)
			}

			// Queue PutRefs chains: R0 (good) -> R1 (broken) -> R2 (good). Final value must be R2.
			type putRefExpect struct {
				ref     string
				want    entities.Hash
				r2Done  chan error
				r1Error chan error
			}
			var putRefChecks []putRefExpect
			for i := range 2 {
				ref := fmt.Sprintf("refs/heads/exp-%d-put-%d", seed, i)
				r1Ch := make(chan error, 4)
				r2Ch := make(chan error, 4)
				d.PutRefs("srv", "prj", []entities.RefHash{{Ref: ref, Hash: goodTargets[4+2*i].hash}})
				d.PutRefs("srv", "prj", []entities.RefHash{{Ref: ref, Hash: brokenParents[4+i]}}, terminalRefCallback(r1Ch))
				want := goodTargets[5+2*i].hash
				d.PutRefs("srv", "prj", []entities.RefHash{{Ref: ref, Hash: want}}, terminalRefCallback(r2Ch))
				putRefChecks = append(putRefChecks, putRefExpect{ref: ref, want: want, r2Done: r2Ch, r1Error: r1Ch})
			}

			// Also submit AddMapResult and Phony requests covering both broken and healthy targets.
			brokenPhonyErr := make(chan error, 4)
			d.Phony(1, []entities.Hash{brokenParents[0]}, terminalRefCallback(brokenPhonyErr))
			d.AddMapResult(goodTargets[0].hash, brokenParents[1])
			d.AddMapResult(goodTargets[0].hash, goodTargets[1].hash)

			// Wait until vanished has passed Links() and failed PutObject while remote is down,
			// then delete it from local disk before remote reachability ever turns back on.
			require.Eventually(t, func() bool {
				st, ok := d.State(vanished.Hash.String())
				return ok && st == dagsync.FailedState
			}, 5*time.Second, time.Millisecond)
			accessor.deleteObject(vanished.Hash)

			// Flap remote reachability, pacing each step on actual RPC traffic.
			for step := range 8 {
				updater.setDown(step%2 == 0)
				updater.setFlake(0.35, time.Millisecond)
				assertStatsSane(t, d, workers)
				updater.waitRPCDelta(4, 25*time.Millisecond)
			}
			updater.setDown(false)
			updater.setFlake(0, 0)

			// All broken XchgRefs must fail with ErrLinkBuildFailed; all healthy ones must succeed.
			for i := range 4 {
				select {
				case err := <-brokenRefErrs[i]:
					require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed, "seed=%d broken xchg %d", seed, i)
				case <-time.After(5 * time.Second):
					t.Fatalf("seed=%d broken xchg %d timed out", seed, i)
				}
				select {
				case err := <-healthyRefErrs[i]:
					require.NoError(t, err, "seed=%d healthy xchg %d", seed, i)
				case <-time.After(5 * time.Second):
					t.Fatalf("seed=%d healthy xchg %d timed out", seed, i)
				}
				ref := fmt.Sprintf("refs/heads/exp-%d-xchg-%d", seed, i)
				got, err := updater.GetRefs(context.Background(), "srv", "prj", []string{ref})
				require.NoError(t, err)
				require.Equal(t, []entities.Hash{goodTargets[i].hash}, got)
			}

			for _, pc := range putRefChecks {
				require.ErrorIs(t, <-pc.r1Error, dagsync.ErrLinkBuildFailed)
				require.NoError(t, <-pc.r2Done)
				got, err := updater.GetRefs(context.Background(), "srv", "prj", []string{pc.ref})
				require.NoError(t, err)
				require.Equal(t, []entities.Hash{pc.want}, got, "seed=%d ref=%s overwritten out of order", seed, pc.ref)
			}

			select {
			case err := <-brokenPhonyErr:
				require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed, "seed=%d broken phony", seed)
			case <-time.After(5 * time.Second):
				t.Fatalf("seed=%d broken phony timed out", seed)
			}

			// Wait for maintenance to expire all terminal failed nodes and orphan placeholders;
			// nothing remains pinned or leaked.
			drained := assert.Eventually(t, func() bool {
				res := d.Wait(10 * time.Millisecond)
				if !res.Idle || res.Blocked != 0 || res.Failed != 0 || len(d.PendingHashes()) != 0 {
					return false
				}
				for _, counts := range d.Stats().States {
					for _, c := range counts {
						if c != 0 {
							return false
						}
					}
				}
				return true
			}, 10*time.Second, 15*time.Millisecond)
			require.Truef(t, drained, "seed=%d: DAGSync did not drain to zero after expiry (stats=%+v, pending=%d)", seed, d.Stats(), len(d.PendingHashes()))
			assertSyncIsGood(t, d)

			// Re-entry: restore missing leaf and vanished tree, then re-submit previously broken parents
			// and advance an XchgRef to brokenParents[0]. Everything must proceed cleanly.
			accessor.putBlob(missing.hash, missing.data)
			accessor.putObject(vanished.Hash, vanished.Encoded)
			accessor.putBlob(missingBlob.hash, missingBlob.data)
			for _, bp := range brokenParents {
				d.PutObject(bp)
			}
			d.PutObject(vanished.Hash)
			d.PutBlob(missingBlob.hash)

			reRefErr := make(chan error, 4)
			d.XchgRef("srv", "prj", fmt.Sprintf("refs/heads/exp-%d-xchg-0", seed), brokenParents[0], goodTargets[0].hash, terminalRefCallback(reRefErr))
			select {
			case err := <-reRefErr:
				require.NoError(t, err, "seed=%d: re-entry XchgRef failed", seed)
			case <-time.After(5 * time.Second):
				t.Fatalf("seed=%d: re-entry XchgRef timed out", seed)
			}

			require.Eventually(t, func() bool {
				return updater.hasRemote(brokenParents...) &&
					updater.hasRemote(vanished.Hash, missingBlob.hash, missing.hash) &&
					d.Wait(10*time.Millisecond).Err() == nil
			}, 5*time.Second, 10*time.Millisecond)
			assertNonPlaceholderStatsZero(t, d)
			require.Empty(t, d.PendingHashes())
			assertSyncIsGood(t, d)
		})
	}
}
