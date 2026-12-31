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

package dagsync

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

type fakeRequest struct {
	tag string
}

func (r *fakeRequest) Links(accessor ObjectAccessor) ([]entities.Hash, error) {
	return nil, nil
}
func (r *fakeRequest) Execute(ctx context.Context, updater ABFSUpdater, accessor ObjectAccessor) error {
	return nil
}
func (r *fakeRequest) Type() string {
	return "object"
}
func (r *fakeRequest) String() string {
	return r.tag
}
func (r *fakeRequest) Key() entities.Hash {
	return entities.Hash{}
}

// TestPreventStall_HandleRequestLinked is a regression test to catch a previous stall bug where dagSync
// would spin at the head of the queue
func TestPreventStall_HandleRequestLinked(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 0, // prevent any background execution
	})

	reqN := &fakeRequest{tag: "n"}
	reqM := &fakeRequest{tag: "m"}

	d.lock.Lock()
	n := d.node(reqN)
	m := d.node(reqM)

	// Set up n depending on m. Since m is in HolderState (unlinked), n.degree remains 0.
	d.addDependency(n, m)

	// Activate n, sending it to QueuedState since its degree is 0.
	d.activate(n)

	if n.state != QueuedState {
		t.Fatalf("expected n to be in QueuedState, got %s", n.state)
	}
	d.lock.Unlock()

	// Simulate m finishing link building by directly passing a requestLinked message to handle().
	// This executes synchronously under lock inside handle().
	d.handle(&requestLinked{node: m, links: nil, err: nil})

	d.lock.Lock()
	defer d.lock.Unlock()

	// With the prevention fix, n should have automatically transitioned to BlockedState
	// when its degree became > 0. Without the fix, it would remain in QueuedState with degree > 0.
	if n.degree == 0 {
		t.Fatalf("expected n.degree > 0, got %d", n.degree)
	}
	if n.state == QueuedState {
		t.Fatalf("prevention failed: n remained in QueuedState with degree %d", n.degree)
	}
	if n.state != BlockedState {
		t.Fatalf("expected n to transition to BlockedState, got %s", n.state)
	}
}

func TestPreventStall_AddDependency(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 0,
	})

	reqN := &fakeRequest{tag: "n"}
	reqM := &fakeRequest{tag: "m"}

	d.lock.Lock()
	defer d.lock.Unlock()

	n := d.node(reqN)
	m := d.node(reqM)

	// Send n to QueuedState
	d.activate(n)
	if n.state != QueuedState {
		t.Fatalf("expected n to be in QueuedState, got %s", n.state)
	}

	// Manually set m to a linked state, e.g. BlockedState
	d.transit(m, BlockedState)

	// Now call addDependency(n, m). Since m is linked, n.degree increments.
	// With the fix, n should immediately transition to BlockedState.
	d.addDependency(n, m)

	if n.degree == 0 {
		t.Fatalf("expected n.degree > 0, got %d", n.degree)
	}
	if n.state == QueuedState {
		t.Fatalf("prevention failed: n remained in QueuedState with degree %d", n.degree)
	}
	if n.state != BlockedState {
		t.Fatalf("expected n to transition to BlockedState, got %s", n.state)
	}
}

// TestRunNextMakesProgressOnCorruptHead: whatever corrupted a queued node,
// runNext must not return true without changing the queue, because run()
// calls it in a tight loop on the only goroutine that drains the mailbox.
func TestRunNextMakesProgressOnCorruptHead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(n *node)
	}{
		{"negative degree", func(n *node) { n.degree = -62 }},
		{"positive degree", func(n *node) { n.degree = 3 }},
		{"not queued state", func(n *node) { n.state = BlockedState }},
		{"not queued state with stale queuedRef", func(n *node) { n.state = BlockedState; n.queuedRef = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(&DagSyncOpts{WorkersCount: 1})
			d.lock.Lock()
			n := d.node(&fakeRequest{tag: "n"})
			d.transit(n, InitialLinkBuildingState)
			d.activate(n)
			tc.corrupt(n)
			d.lock.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const limit = 100
			calls := 0
			for d.runNext(ctx) {
				calls++
				if calls == limit {
					t.Fatalf("runNext returned true %d times with an unchanged corrupt head (livelock)", limit)
				}
			}
			d.lock.Lock()
			defer d.lock.Unlock()
			if d.queue.Len() != 0 {
				t.Errorf("queue length = %d, want 0", d.queue.Len())
			}
		})
	}
}

func TestMaintainCleansFailedState(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 0,
	})
	d.PlaceholderNodeTimeout = 10 * time.Millisecond
	d.HoldDeniedDuration = 10 * time.Millisecond

	reqNormal := &fakeRequest{tag: "normal-failed-node"}
	reqPerm := &fakeRequest{tag: "perm-failed-node"}
	reqM := &fakeRequest{tag: "dependent-node"}

	d.lock.Lock()
	normal := d.node(reqNormal)
	perm := d.node(reqPerm)
	m := d.node(reqM)

	d.transit(normal, FailedState)
	d.transit(perm, FailedState)
	perm.permissionDenied = true

	d.addDependency(m, perm)
	if !m.permissionDenied || m.state != FailedState {
		t.Fatalf("expected m to immediately fail with permissionDenied, got state=%s, permissionDenied=%v", m.state, m.permissionDenied)
	}

	// Simulate all failed nodes untouched longer than timeout
	normal.touch = time.Now().Add(-20 * time.Millisecond)
	perm.touch = time.Now().Add(-20 * time.Millisecond)
	m.touch = time.Now().Add(-20 * time.Millisecond)
	d.lock.Unlock()

	d.lock.Lock()
	d.maintain()
	d.lock.Unlock()

	d.lock.Lock()
	defer d.lock.Unlock()
	if d.nodes["normal-failed-node"] == nil {
		t.Fatalf("expected normal non-permission-denied failed node to NOT be deleted by maintain")
	}
	if d.nodes["perm-failed-node"] != nil {
		t.Fatalf("expected perm-failed-node to be deleted by maintain")
	}
	if d.nodes["dependent-node"] != nil {
		t.Fatalf("expected dependent-node (which failed via permissionDenied) to also be deleted by maintain")
	}
}

func TestPermissionDeniedLinkResolutionInvariants(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 0,
	})
	d.HoldDeniedDuration = 10 * time.Millisecond

	reqPerm := &fakeRequest{tag: "perm-failed-child"}
	reqParent := &fakeRequest{tag: "parent-node"}

	d.lock.Lock()
	child := d.node(reqPerm)
	parent := d.node(reqParent)

	// Simulate parent adding dependency on child while child is in InitialLinkBuildingState (unlinked).
	d.addDependency(parent, child)

	if parent.degree != 0 {
		t.Fatalf("expected parent.degree to be 0 for unlinked child, got %d", parent.degree)
	}

	// Fail child via failNodePermissionDenied while child is in InitialLinkBuildingState.
	d.failNodePermissionDenied(child, &remote.ErrPermissionDenied{Action: "read links"}, make(map[*node]bool))

	if child.state != FailedState {
		t.Fatalf("expected child to be in FailedState, got %s", child.state)
	}
	if parent.degree != 1 {
		t.Fatalf("expected parent.degree to be incremented to 1 upon child transitioning to FailedState, got %d", parent.degree)
	}

	d.lock.Unlock()

	// Delivering a late requestLinked for an already permission-denied node must be a no-op
	// and preserve graph invariants.
	d.handle(&requestLinked{
		node:    parent,
		links:   []entities.Hash{entities.NewHash("1111111111111111111111111111111111111111")},
		err:     nil,
		oldType: parent.request.Type(),
	})

	// Validate should pass without errors.
	var buf strings.Builder
	d.Validate(context.Background(), &buf, time.Minute)
	if !strings.Contains(buf.String(), "all good!") {
		t.Fatalf("Validate failed after failNodePermissionDenied: %s", buf.String())
	}

	d.lock.Lock()
	child.touch = time.Now().Add(-20 * time.Millisecond)
	d.maintain()
	if parent.degree != 0 {
		t.Fatalf("expected parent.degree to return to 0 after maintain cleaned up child, got %d", parent.degree)
	}
	d.lock.Unlock()

	buf.Reset()
	d.Validate(context.Background(), &buf, time.Minute)
	if !strings.Contains(buf.String(), "all good!") {
		t.Fatalf("Validate failed after maintain cleaned up child: %s", buf.String())
	}
}

func TestHandleFailedExec_MissingLinkPermissionDeniedSingleCallback(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 0,
	})

	deniedHash := entities.NewHash("2222222222222222222222222222222222222222")
	permErr := &remote.ErrPermissionDenied{Action: "put object"}

	d.lock.Lock()
	deniedChild := d.node(NewObjectRequest(deniedHash))
	d.failNodePermissionDenied(deniedChild, permErr, make(map[*node]bool))

	parent := d.node(&fakeRequest{tag: "parent-with-missing-link"})
	cbCh := make(chan error, 4)
	parent.callbacks = append(parent.callbacks, func(err error) {
		cbCh <- err
	})
	d.transit(parent, QueuedState)
	d.transit(parent, RunningState)
	d.lock.Unlock()

	d.handle(&executed{
		node: parent,
		err: &remote.ErrObjectLinkValidation{
			MissingLinks: []entities.Hash{deniedHash},
		},
	})

	select {
	case gotErr := <-cbCh:
		if gotErr != permErr {
			t.Fatalf("expected callback error %v, got %v", permErr, gotErr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for callback")
	}

	select {
	case extraErr := <-cbCh:
		t.Fatalf("expected callback to be invoked once, got duplicate callback with %v", extraErr)
	case <-time.After(30 * time.Millisecond):
	}
}

// TestStaleRetryFailedNodeDoesNotDoubleExecute reproduces the mailbox ordering
// [newRequest(child), retryFailedNode(child)] after a transient failure: the
// duplicate request re-activates the failed child, runNext starts it, and only
// then does the scheduled retry arrive. The stale retry must not queue the
// running child a second time, or the second completion decrements the
// parent's degree again (degree < 0) and runNext spins on the parent forever.
func TestStaleRetryFailedNodeDoesNotDoubleExecute(t *testing.T) {
	d := New(&DagSyncOpts{WorkersCount: 0})
	d.FailCooldown = time.Hour // keep the real scheduled retry from firing

	reqP := &fakeRequest{tag: "parent"}
	reqC := &fakeRequest{tag: "child"}

	d.lock.Lock()
	p := d.node(reqP)
	c := d.node(reqC)
	d.transit(c, InitialLinkBuildingState)
	d.activate(c)
	d.transit(p, InitialLinkBuildingState)
	// The parent links to the child 62 times (e.g. a tree with 62 entries that
	// share one blob), matching the -62 degree in the bug report.
	for i := 0; i < 62; i++ {
		d.addDependency(p, c)
	}
	d.activate(p)
	if p.state != BlockedState || p.degree != 62 {
		t.Fatalf("setup: parent state=%s degree=%d, want blocked/62", p.state, p.degree)
	}
	d.transit(c, RunningState) // runNext starts the child
	d.lock.Unlock()

	// First execution fails transiently: child -> FailedState, retry scheduled.
	d.handle(&executed{node: c, err: errors.New("transient")})
	stale := &retryFailedNode{node: c} // what the scheduled retry will send

	// A duplicate request for the child is processed first and re-activates it.
	d.handle(&newRequest{request: reqC})
	d.lock.Lock()
	if c.state != QueuedState {
		t.Fatalf("child state after duplicate request = %s, want queued", c.state)
	}
	d.transit(c, RunningState) // runNext starts execution #2
	d.lock.Unlock()

	// The stale retry arrives while the child is running.
	d.handle(stale)

	d.lock.Lock()
	thirdRun := false
	if c.state == QueuedState { // runNext would start execution #3
		d.transit(c, RunningState)
		thirdRun = true
	}
	d.lock.Unlock()

	d.handle(&executed{node: c}) // execution #2 succeeds
	if thirdRun {
		d.handle(&executed{node: c}) // execution #3 succeeds
	}

	d.lock.Lock()
	defer d.lock.Unlock()
	if thirdRun {
		t.Errorf("stale retryFailedNode re-queued a running node (executed twice)")
	}
	if p.degree != 0 {
		t.Errorf("parent degree = %d after child completed, want 0", p.degree)
	}
	if p.state != QueuedState {
		t.Errorf("parent state = %s, want queued", p.state)
	}
}

func TestScheduleConcurrentTransitNoDataRace(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 0,
		Logger:       log.New(io.Discard, "", 0),
	})
	d.stopC = make(chan struct{})
	defer func() {
		d.stopped.Store(true)
		close(d.stopC)
		d.pendingJobs.Wait()
		d.mailbox.Close()
	}()

	d.lock.Lock()
	n := d.node(&fakeRequest{tag: "n"})
	d.transit(n, FailedState)
	for range 100 {
		d.schedule(0, n, func() {})
	}
	d.lock.Unlock()

	for range 100 {
		d.lock.Lock()
		d.transit(n, QueuedState)
		d.transit(n, FailedState)
		d.lock.Unlock()
	}

	d.pendingJobs.Wait()
}

func TestPendingHashes(t *testing.T) {
	d := New(&DagSyncOpts{WorkersCount: 0})

	hObj := entities.NewHash("1111111111111111111111111111111111111111")
	hMapFrom := entities.NewHash("2222222222222222222222222222222222222222")
	hMapTo := entities.NewHash("3333333333333333333333333333333333333333")
	hPutRef := entities.NewHash("4444444444444444444444444444444444444444")
	hXchgCur := entities.NewHash("5555555555555555555555555555555555555555")
	hXchgDes := entities.NewHash("6666666666666666666666666666666666666666")
	hPhony := entities.NewHash("7777777777777777777777777777777777777777")
	hRetryingLinkBuild := entities.NewHash("8888888888888888888888888888888888888888")
	hActiveHolder := entities.NewHash("9999999999999999999999999999999999999999")
	hOrphanHolder := entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	hDenied := entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	hDeniedHolderChild := entities.NewHash("cccccccccccccccccccccccccccccccccccccccc")
	hMissingLink := entities.NewHash("dddddddddddddddddddddddddddddddddddddddd")
	hMissingLinkHolderChild := entities.NewHash("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")

	d.lock.Lock()
	nObj := d.node(NewObjectRequest(hObj))
	d.transit(nObj, FailedState)
	d.transit(d.node(&AddMapRequest{from: hMapFrom, to: hMapTo}), QueuedState)
	d.transit(d.node(&PutRefsRequest{
		server: "srv", project: "prj",
		refs: []entities.RefHash{{Ref: "refs/heads/main", Hash: hPutRef}, {Ref: "refs/heads/del"}},
	}), BlockedState)
	nXchg := d.node(&XchgRefsRequest{
		server: "srv", project: "prj",
		refs: []entities.RefXchg{{Ref: "refs/abfs/ws/u/w", Current: hXchgCur, Desired: hXchgDes}},
	})
	d.transit(nXchg, QueuedState)
	d.transit(nXchg, RunningState)
	d.transit(d.node(&PhonyRequest{links: []entities.Hash{hPhony, entities.ZeroHash}}), InitialLinkBuildingState)
	d.transit(d.node(NewObjectRequest(hRetryingLinkBuild)), FailedLinkBuildState)

	// Holder with an active revDep is protected; orphan and terminal-only holders are not.
	d.addDependency(nObj, d.node(NewObjectRequest(hActiveHolder)))
	_ = d.node(NewObjectRequest(hOrphanHolder))

	nDenied := d.node(NewObjectRequest(hDenied))
	d.addDependency(nDenied, d.node(NewObjectRequest(hDeniedHolderChild)))
	d.failNodePermissionDenied(nDenied, &remote.ErrPermissionDenied{Action: "put"}, make(map[*node]bool))

	nMissing := d.node(NewObjectRequest(hMissingLink))
	d.addDependency(nMissing, d.node(NewObjectRequest(hMissingLinkHolderChild)))
	d.failNodeMissingLink(nMissing, entities.NotExistErrf("missing"), make(map[*node]bool))
	d.lock.Unlock()

	got := d.PendingHashes()
	require.ElementsMatch(t, []entities.Hash{
		hObj, hMapFrom, hMapTo, hPutRef, hXchgDes, hPhony, hRetryingLinkBuild, hActiveHolder,
	}, got)
	require.NotContains(t, got, hXchgCur)
	require.NotContains(t, got, hOrphanHolder)
	require.NotContains(t, got, hDenied)
	require.NotContains(t, got, hDeniedHolderChild)
	require.NotContains(t, got, hMissingLink)
	require.NotContains(t, got, hMissingLinkHolderChild)

	d.stopped.Store(true)
	require.Nil(t, d.PendingHashes())
}

func TestFailedLinkBuildDegreeInvariants(t *testing.T) {
	d := New(&DagSyncOpts{
		WorkersCount: 1,
		Logger:       log.New(io.Discard, "", 0),
	})
	d.FailCooldown = time.Hour
	d.HoldMissingLinkDuration = 10 * time.Millisecond
	d.MaxLinkBuildRetries = 2
	d.stopC = make(chan struct{})
	defer func() {
		d.stopped.Store(true)
		close(d.stopC)
		d.pendingJobs.Wait()
		d.mailbox.Close()
	}()

	validate := func(step string) {
		t.Helper()
		var buf strings.Builder
		d.Validate(context.Background(), &buf, time.Minute)
		if buf.String() != "all good!\n" {
			t.Fatalf("Validate failed at %s: %s", step, buf.String())
		}
	}

	reqP := &fakeRequest{tag: "parent"}
	reqC := &fakeRequest{tag: "child"}
	missErr := entities.NotExistErrf("missing child")

	d.lock.Lock()
	p := d.node(reqP)
	c := d.node(reqC)
	d.transit(c, InitialLinkBuildingState)
	d.addDependency(p, c)
	d.transit(p, QueuedState)
	if p.degree != 0 {
		t.Fatalf("setup: expected p.degree=0 while c is in InitialLinkBuildingState, got %d", p.degree)
	}
	d.lock.Unlock()

	// 1. First link-build failure moves c -> FailedLinkBuildState (blocksParents=true),
	// incrementing p.degree to 1 and blocking p.
	d.handle(&requestLinked{node: c, err: missErr})
	d.lock.Lock()
	if c.state != FailedLinkBuildState || p.state != BlockedState || p.degree != 1 {
		t.Fatalf("after failure #1: c=%s p=%s degree=%d", c.state, p.state, p.degree)
	}
	d.lock.Unlock()
	validate("failure #1")

	// 2. Second failure keeps c in FailedLinkBuildState without double-incrementing p.degree.
	d.handle(&requestLinked{node: c, err: missErr})
	d.lock.Lock()
	if c.state != FailedLinkBuildState || p.degree != 1 {
		t.Fatalf("after failure #2: c=%s degree=%d", c.state, p.degree)
	}
	d.lock.Unlock()
	validate("failure #2")

	// 2b. Validate allows failedNodeCooldown + nodeStaleTimeout slack (e.g. while probing
	// Headers after the cooldown elapses).
	d.lock.Lock()
	c.touch = time.Now().Add(-d.failedNodeCooldown(c) - 10*time.Millisecond)
	d.lock.Unlock()
	validate("during probe past cooldown")

	// 3. Recovery from FailedLinkBuildState activates c without double-incrementing p.degree.
	d.handle(&requestLinked{node: c, links: nil, err: nil, oldType: "object"})
	d.lock.Lock()
	if c.state != QueuedState || p.degree != 1 || p.state != BlockedState {
		t.Fatalf("after recovery: c=%s p=%s degree=%d", c.state, p.state, p.degree)
	}
	// A stale requestLinked after c leaves FailedLinkBuildState must not skew stateCounts.
	wantQueuedObj := d.stateCounts[QueuedState]["object"]
	wantQueuedBlob := d.stateCounts[QueuedState]["blob"]
	d.lock.Unlock()
	d.handle(&requestLinked{node: c, oldType: "blob"})
	d.lock.Lock()
	require.Equal(t, wantQueuedObj, d.stateCounts[QueuedState]["object"])
	require.Equal(t, wantQueuedBlob, d.stateCounts[QueuedState]["blob"])
	d.transit(c, RunningState)
	d.lock.Unlock()
	validate("recovery")

	// 4. Child execution completes -> p unblocks to QueuedState with degree 0.
	d.handle(&executed{node: c})
	d.lock.Lock()
	if p.state != QueuedState || p.degree != 0 {
		t.Fatalf("after child executed: p=%s degree=%d", p.state, p.degree)
	}
	d.lock.Unlock()
	validate("child executed")
}
