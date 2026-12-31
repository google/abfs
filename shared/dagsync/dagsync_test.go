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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/dagsync"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

var (
	content1       = []byte("my sample content1")
	hash1          = objects.HashBlobBytes(content1)
	content2       = []byte("my sample content2")
	hash2          = objects.HashBlobBytes(content2)
	content1stFail = []byte("first try of push of this fails")
	hash1stFail    = objects.HashBlobBytes(content1stFail)
)

func newObject(links ...any) *gitobjects.Tree {
	tree := &object.Tree{Entries: make([]object.TreeEntry, len(links))}
	obj := gitobjects.NewTree(tree)
	for i, link := range links {
		name := fmt.Sprintf("name-%d", i)
		switch l := link.(type) {
		case entities.Hash:
			tree.Entries[i] = object.TreeEntry{Name: name, Hash: plumbing.Hash(l), Mode: filemode.Regular}
		case objects.Object:
			tree.Entries[i] = object.TreeEntry{Name: name, Hash: plumbing.Hash(l.GetHash()), Mode: filemode.Dir}
		default:
			panic(fmt.Errorf("unsupported type %T: %s", link, link))
		}
	}
	if err := obj.Encode(); err != nil {
		panic(err)
	}
	return obj
}

func assertSyncIsGood(t *testing.T, d *dagsync.DAGSync) {
	buf := new(strings.Builder)
	d.Validate(t.Context(), buf, 10*time.Second)
	require.Equal(t, "all good!\n", buf.String())
}

func TestDAGSyncNothing(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestDAGSyncSimpleBlobs(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	d.PutBlob(hash1)
	d.PutBlob(hash2)
	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	waitForObjects(t, updater, 2, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestDAGSync(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2
	obj1 := newObject(hash1, hash2)
	accessor.objects[obj1.Hash] = obj1.Encoded
	obj2 := newObject(hash1, obj1)
	accessor.objects[obj2.Hash] = obj2.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	d.PutObject(obj2.Hash)
	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	waitForObjects(t, updater, 4, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	require.LessOrEqual(t, int64(2), updater.Stats().BrokenLinks)

	assertSyncIsGood(t, d)
}

func TestDAGSync2(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2
	obj1 := newObject(hash1, hash2)
	accessor.objects[obj1.Hash] = obj1.Encoded
	obj2 := newObject(hash1, obj1)
	accessor.objects[obj2.Hash] = obj2.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	d.PutObject(obj2.Hash)
	d.PutObject(obj1.Hash)
	d.PutBlob(hash1)
	d.PutBlob(hash2)

	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	waitForObjects(t, updater, 4, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestDAGSyncRetry(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond

	accessor.blobs[hash1] = content1
	accessor.blobs[hash1stFail] = content1stFail
	obj1 := newObject(hash1, hash1stFail)
	accessor.objects[obj1.Hash] = obj1.Encoded
	obj2 := newObject(hash1, obj1)
	accessor.objects[obj2.Hash] = obj2.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	d.PutObject(obj2.Hash)
	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	waitForObjects(t, updater, 4, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	require.LessOrEqual(t, int64(2), updater.Stats().BrokenLinks)

	assertSyncIsGood(t, d)
}

func TestDAGSyncSpecial(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	accessor.getObjDelay = 100 * time.Millisecond
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 10})

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2
	obj1 := newObject(hash1)
	accessor.objects[obj1.Hash] = obj1.Encoded
	obj2 := newObject(hash2)
	accessor.objects[obj2.Hash] = obj2.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.PutObject(obj1.Hash)
	}()
	go func() {
		d.PutObject(obj2.Hash)
	}()
	time.Sleep(50 * time.Millisecond)
	d.AddMapResult(obj1.Hash, obj2.Hash)
	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	waitForObjects(t, updater, 5, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	require.LessOrEqual(t, int64(2), updater.Stats().BrokenLinks)

	assertSyncIsGood(t, d)
}

func TestPhonySuccess(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2
	obj1 := newObject(hash1, hash2)
	accessor.objects[obj1.Hash] = obj1.Encoded
	obj2 := newObject(hash1, obj1)
	accessor.objects[obj2.Hash] = obj2.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	d.PutObject(obj2.Hash)
	d.PutObject(obj1.Hash)
	d.PutBlob(hash1)
	d.PutBlob(hash2)
	var wg sync.WaitGroup
	wg.Add(1)
	d.Phony(1, []entities.Hash{hash1, hash2, obj1.Hash, obj2.Hash}, func(err error) {
		// could be called with an intermediate error before the final success
		if err == nil {
			wg.Done()
		}
	})

	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	wg.Wait()

	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestPhonyError(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	var callbackErr error
	var wg sync.WaitGroup
	wg.Add(1)
	d.Phony(1, []entities.Hash{hash1}, func(err error) {
		callbackErr = err
		wg.Done()
	})

	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	wg.Wait()
	require.Error(t, callbackErr, "expected error from the phony callback since server has no data")

	waitRes := d.Wait(10 * time.Second)
	require.True(t, waitRes.Idle)
	require.Greater(t, waitRes.Blocked+waitRes.Failed, int64(0))
	require.Error(t, waitRes.Err(), "expected error from dagsync since there's a phony node that doesn't have it's dependencies available")

	assertSyncIsGood(t, d)
}

func TestDAGLongChain(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2
	d.PutBlob(hash1)
	d.PutBlob(hash2)

	h1, h2 := hash1, hash2
	for range 1000 {
		obj := newObject(h1, h2)
		accessor.objects[obj.Hash] = obj.Encoded
		h1, h2 = h2, obj.Hash
	}
	d.PutObject(h2)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	waitForObjects(t, updater, 1002, 20*time.Second)
	require.NoError(t, d.Wait(20*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestDAGPriority(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	accessor.getObjDelay = 1 * time.Millisecond
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})

	n := 1000
	var lock sync.Mutex
	var wg sync.WaitGroup
	wg.Add(n + 1)
	hashes := make([]entities.Hash, 0, n)
	dones := make([]entities.Hash, 0, n)
	for i := range n {
		content1 := fmt.Appendf(nil, "my sample content-%d", i)
		hash1 := objects.HashBlobBytes(content1)
		hashes = append(hashes, hash1)
		accessor.blobs[hash1] = content1
		d.PutBlob(hash1)
		d.Phony(0, []entities.Hash{hash1}, func(err error) {
			defer wg.Done()
			require.NoError(t, err)
			lock.Lock()
			defer lock.Unlock()
			dones = append(dones, hash1)
		})
	}
	var highPrioPos = -1
	midHash := hashes[n/2]
	d.Phony(1, []entities.Hash{midHash}, func(err error) {
		defer wg.Done()
		require.NoError(t, err)
		lock.Lock()
		defer lock.Unlock()
		highPrioPos = len(dones)
	})

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	assertSyncIsGood(t, d)

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	// we need to wait for all callbacks before calling cancel() instead of just
	// waiting for the objects to be received. There was a race condition previously
	// where dagsync sometimes processed the context cancellation before calling all
	// of the callbacks.
	wg.Wait()

	assertSyncIsGood(t, d)

	assert.Less(t, float64(highPrioPos), float64(n)*.1)
	require.NoError(t, d.Wait(10*time.Second).Err())
}

// We had a suspected case where maintain() was cleaning up nodes too quickly, leading to missing nodes.
// This test ensures that placeholder nodes are not cleaned up more quickly than the PlaceholderNodeTimeout.
func TestPlaceholderNodeBeforeTimeout(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond
	d.MaintenanceRunInterval = 20 * time.Millisecond
	// huge timeout likely longer than test timeout
	d.PlaceholderNodeTimeout = 5 * time.Minute

	hashB := hash1
	accessor.blobs[hashB] = content1
	objA := newObject(hashB)
	accessor.objects[objA.Hash] = objA.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	// 1. Upload B first to ensure it's on the server and verified
	d.PutBlob(hashB)
	waitForObjects(t, updater, 1, 5*time.Second)

	// Wait for B to be cleaned up mainly to ensure clean state
	require.Eventually(t, func() bool {
		_, exists := d.State(hashB.String())
		return !exists
	}, 5*time.Second, 10*time.Millisecond, "Node B should be cleaned up after execution")

	// 2. Upload A, which depends on B
	// Since B is already on the server, A will succeed.
	// B will be re-created as a placeholder node because A links to it.
	d.PutObject(objA.Hash)
	// we don't want to waitForObjects() because we aren't testing if A is sent to the server; we only care about B

	require.Eventually(t, func() bool {
		_, exists := d.State(hashB.String())
		return exists
	}, 5*time.Second, 10*time.Millisecond, "node B should exist as a placeholder since it's a dependency of A")

	// sleeping for a short time so maintenance has a chance to run
	time.Sleep(100 * time.Millisecond)

	_, exists := d.State(hashB.String())
	require.True(t, exists, "Placeholder node B should still exist before timeout")

	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestPlaceholderNodeAfterTimeout(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond
	d.MaintenanceRunInterval = 20 * time.Millisecond
	d.PlaceholderNodeTimeout = 100 * time.Millisecond

	hashB := hash1
	accessor.blobs[hashB] = content1
	objA := newObject(hashB)
	accessor.objects[objA.Hash] = objA.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	// 1. Upload B first to ensure it's on the server and verified
	d.PutBlob(hashB)
	waitForObjects(t, updater, 1, 5*time.Second)

	// Wait for B to be cleaned up mainly to ensure clean state
	require.Eventually(t, func() bool {
		_, exists := d.State(hashB.String())
		return !exists
	}, 5*time.Second, 10*time.Millisecond, "Node B should be cleaned up after execution")

	// 2. Upload A, which depends on B
	// Since B is already on the server, A will succeed.
	// B will be re-created as a placeholder node because A links to it.
	d.PutObject(objA.Hash)
	// we don't want to waitForObjects() because we aren't testing if A is sent to the server; we only care about B

	// sleeping for longer than the timeout so maintenance should clean up the node
	time.Sleep(d.PlaceholderNodeTimeout * 2)

	_, exists := d.State(hashB.String())
	require.False(t, exists, "Placeholder node B should be cleaned up after timeout")

	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestMissingLinkRetry(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond
	d.MaintenanceRunInterval = 20 * time.Millisecond

	// HashB is the target of the map
	hashB := hash1
	accessor.blobs[hashB] = content1
	// HashA relies on HashB, but we will "forget" to tell dagsync about HashB
	// essentially simulating a case where the server knows better than dagsync
	hashA := hash2
	accessor.blobs[hashA] = content2

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	// We use AddMapResult because it's a simple way to create a dependency
	// that might be checked by the server
	// HashA -> HashB
	d.AddMapResult(hashA, hashB)

	// We expect 2 objects + 1 map = 3 total counts.
	waitForObjects(t, updater, 3, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)
}

func TestStateCountsOnTypeResolution(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond

	hashB := hash1
	accessor.blobs[hashB] = content1
	objA := newObject(hashB)
	accessor.objects[objA.Hash] = objA.Encoded

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	d.PutObject(objA.Hash)

	waitForObjects(t, updater, 2, 5*time.Second)
	require.NoError(t, d.Wait(10*time.Second).Err())

	assertSyncIsGood(t, d)

	// Verify stats have no negative values or leftover counts
	stats := d.Stats()
	for stateName, counts := range stats.States {
		for typeName, count := range counts {
			assert.Equalf(t, int64(0), count, "Expected count of %q in %q state to be 0, but got %d", typeName, stateName, count)
		}
	}
}

func TestDAGSyncXchgRef(t *testing.T) {
	updater := inmemory.New()
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{Updater: updater, Accessor: accessor, WorkersCount: 1})
	d.FailCooldown = time.Microsecond

	accessor.blobs[hash1] = content1
	accessor.blobs[hash2] = content2

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	// Chained XchgRef: ZeroHash -> hash1, then hash1 -> hash2
	d.PutBlob(hash1)
	d.PutBlob(hash2)
	var err1, err2 error
	var wg sync.WaitGroup
	wg.Add(2)
	d.XchgRef("srv", "prj", "refs/heads/main", hash1, entities.ZeroHash, func(err error) {
		err1 = err
		wg.Done()
	})
	d.XchgRef("srv", "prj", "refs/heads/main", hash2, hash1, func(err error) {
		err2 = err
		wg.Done()
	})
	wg.Wait()
	require.NoError(t, err1)
	require.NoError(t, err2)
	require.NoError(t, d.Wait(5*time.Second).Err())

	refs, err := updater.GetRefs(ctx, "srv", "prj", []string{"refs/heads/main"})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{hash2}, refs)

	// Mismatched XchgRef should fail permanently and not leave failed nodes in dagsync
	done := make(chan error, 1)
	d.XchgRef("srv", "prj", "refs/heads/main", hash1, entities.ZeroHash, func(err error) {
		done <- err
	})
	mismatchErr := <-done
	var refMismatch *entities.ErrRefMismatch
	require.ErrorAs(t, mismatchErr, &refMismatch)
	require.NoError(t, d.Wait(5*time.Second).Err())
	assertSyncIsGood(t, d)
}

type permDeniedUpdater struct {
	dagsync.ABFSUpdater
	denyHash entities.Hash
	err      error
}

func (u *permDeniedUpdater) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	if key == u.denyHash {
		return u.err
	}
	return u.ABFSUpdater.PutObject(ctx, key, reader)
}

func TestPermissionDeniedRevDeps(t *testing.T) {
	tests := []struct {
		name      string
		injectErr error
		assertErr func(t *testing.T, err error)
	}{
		{
			name:      "TypedError",
			injectErr: &remote.ErrPermissionDenied{Action: "put blob"},
			assertErr: func(t *testing.T, err error) {
				var permErr *remote.ErrPermissionDenied
				require.ErrorAs(t, err, &permErr)
			},
		},
		{
			name:      "GRPCStatus",
			injectErr: status.Error(codes.PermissionDenied, "access denied"),
			assertErr: func(t *testing.T, err error) {
				st, ok := status.FromError(err)
				require.True(t, ok)
				require.Equal(t, codes.PermissionDenied, st.Code())
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			updater := inmemory.New()
			pUpdater := &permDeniedUpdater{
				ABFSUpdater: updater,
				denyHash:    hash1,
				err:         tc.injectErr,
			}
			accessor := newTestAccessor()
			d := dagsync.New(&dagsync.DagSyncOpts{Updater: pUpdater, Accessor: accessor, WorkersCount: 1})
			d.FailCooldown = time.Microsecond

			accessor.blobs[hash1] = content1
			accessor.blobs[hash2] = content2
			obj1 := newObject(hash1, hash2)
			accessor.objects[obj1.Hash] = obj1.Encoded
			obj2 := newObject(hash1, obj1)
			accessor.objects[obj2.Hash] = obj2.Encoded

			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				<-stopped
			})

			var mu sync.Mutex
			var cbErrs []error
			d.PutRefs("server", "project", []entities.RefHash{{Ref: "main", Hash: obj2.Hash}}, func(err error) {
				mu.Lock()
				defer mu.Unlock()
				cbErrs = append(cbErrs, err)
			})

			go func() {
				d.Start(ctx)
				close(stopped)
			}()

			err := d.Wait(5 * time.Second).Err()
			require.Error(t, err)
			require.Contains(t, err.Error(), "blocked nodes")

			mu.Lock()
			require.NotEmpty(t, cbErrs)
			lastErr := cbErrs[len(cbErrs)-1]
			mu.Unlock()

			tc.assertErr(t, lastErr)

			stateB, okB := d.State(hash1.String())
			require.True(t, okB)
			require.Equal(t, dagsync.FailedState, stateB)

			stateA, okA := d.State(obj1.Hash.String())
			require.True(t, okA)
			require.Equal(t, dagsync.FailedState, stateA)

			stateRoot, okRoot := d.State(obj2.Hash.String())
			require.True(t, okRoot)
			require.Equal(t, dagsync.FailedState, stateRoot)
		})
	}
}

type stressPermDeniedUpdater struct {
	dagsync.ABFSUpdater
	mu             sync.Mutex
	deniedObjects  map[entities.Hash]bool
	deniedMapFrom  map[entities.Hash]bool
	putObjectCalls map[entities.Hash]int
	addMapCalls    map[entities.Hash]int
}

func (u *stressPermDeniedUpdater) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	u.mu.Lock()
	u.putObjectCalls[key]++
	denied := u.deniedObjects[key]
	u.mu.Unlock()
	if denied {
		_ = reader.Close()
		return &remote.ErrPermissionDenied{Action: fmt.Sprintf("put object %s", key)}
	}
	return u.ABFSUpdater.PutObject(ctx, key, reader)
}

func (u *stressPermDeniedUpdater) AddMapResult(ctx context.Context, from entities.Hash, to entities.Hash) error {
	u.mu.Lock()
	u.addMapCalls[from]++
	denied := u.deniedMapFrom[from]
	u.mu.Unlock()
	if denied {
		// Mirrors ACLServer.AddMapResult when MapsAllowed=false: rejects with ErrPermissionDenied
		// BEFORE link validation (ensureLinksExist), so unpushed EvalRequest/EvalResponse/out blobs
		// are never requested as missing links.
		return &remote.ErrPermissionDenied{Action: "writing map result"}
	}
	return u.ABFSUpdater.AddMapResult(ctx, from, to)
}

func TestDAGSyncConcurrentPermissionDeniedStress(t *testing.T) {
	baseUpdater := inmemory.New()
	u := &stressPermDeniedUpdater{
		ABFSUpdater:    baseUpdater,
		deniedObjects:  make(map[entities.Hash]bool),
		deniedMapFrom:  make(map[entities.Hash]bool),
		putObjectCalls: make(map[entities.Hash]int),
		addMapCalls:    make(map[entities.Hash]int),
	}
	accessor := newTestAccessor()

	var pushedMu sync.Mutex
	pushedHashes := make(map[entities.Hash]int)

	const numGroups = 15

	type allowedSubgraph struct {
		blobHash entities.Hash
		child    *gitobjects.Tree
		parent   *gitobjects.Tree
		refName  string
	}
	type deniedObjSubgraph struct {
		deniedBlob entities.Hash
		child      *gitobjects.Tree
		parent     *gitobjects.Tree
		refName    string
	}
	type mapSubgraph struct {
		outBlob  entities.Hash
		reqTree  *gitobjects.Tree
		respTree *gitobjects.Tree
	}

	allowed := make([]allowedSubgraph, numGroups)
	deniedObjs := make([]deniedObjSubgraph, numGroups)
	allowedMaps := make([]mapSubgraph, numGroups)
	deniedMaps := make([]mapSubgraph, numGroups)

	for i := range numGroups {
		// 1. Allowed PutRefs subgraph
		bData := []byte(fmt.Sprintf("allowed-blob-%d", i))
		bHash := objects.HashBlobBytes(bData)
		accessor.blobs[bHash] = bData
		child := newObject(bHash)
		accessor.objects[child.Hash] = child.Encoded
		parent := newObject(bHash, child)
		accessor.objects[parent.Hash] = parent.Encoded
		allowed[i] = allowedSubgraph{
			blobHash: bHash,
			child:    child,
			parent:   parent,
			refName:  fmt.Sprintf("refs/heads/allowed-%d", i),
		}

		// 2. Denied object PutRefs subgraph (leaf blob is rejected with ErrPermissionDenied)
		dbData := []byte(fmt.Sprintf("denied-blob-%d", i))
		dbHash := objects.HashBlobBytes(dbData)
		accessor.blobs[dbHash] = dbData
		u.deniedObjects[dbHash] = true
		dChild := newObject(dbHash)
		accessor.objects[dChild.Hash] = dChild.Encoded
		dParent := newObject(dbHash, dChild)
		accessor.objects[dParent.Hash] = dParent.Encoded
		deniedObjs[i] = deniedObjSubgraph{
			deniedBlob: dbHash,
			child:      dChild,
			parent:     dParent,
			refName:    fmt.Sprintf("refs/heads/denied-%d", i),
		}

		// 3. Allowed MapResult subgraph (Row 4: MapsAllowed=true -> missing links resolved and uploaded)
		amBlobData := []byte(fmt.Sprintf("allowed-map-out-blob-%d", i))
		amBlobHash := objects.HashBlobBytes(amBlobData)
		accessor.blobs[amBlobHash] = amBlobData
		amReq := newObject(amBlobHash)
		accessor.objects[amReq.Hash] = amReq.Encoded
		amResp := newObject(amBlobHash, amReq)
		accessor.objects[amResp.Hash] = amResp.Encoded
		allowedMaps[i] = mapSubgraph{
			outBlob:  amBlobHash,
			reqTree:  amReq,
			respTree: amResp,
		}

		// 4. Denied MapResult subgraph (Row 5: MapsAllowed=false -> rejected before link resolution)
		dmBlobData := []byte(fmt.Sprintf("denied-map-out-blob-%d", i))
		dmBlobHash := objects.HashBlobBytes(dmBlobData)
		accessor.blobs[dmBlobHash] = dmBlobData
		dmReq := newObject(dmBlobHash)
		accessor.objects[dmReq.Hash] = dmReq.Encoded
		dmResp := newObject(dmBlobHash, dmReq)
		accessor.objects[dmResp.Hash] = dmResp.Encoded
		u.deniedMapFrom[dmReq.Hash] = true
		deniedMaps[i] = mapSubgraph{
			outBlob:  dmBlobHash,
			reqTree:  dmReq,
			respTree: dmResp,
		}
	}

	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      u,
		Accessor:     accessor,
		WorkersCount: 8,
		OnPush: func(hash entities.Hash, reqType string) {
			pushedMu.Lock()
			pushedHashes[hash]++
			pushedMu.Unlock()
		},
	})
	d.FailCooldown = time.Millisecond
	d.HoldDeniedDuration = 30 * time.Millisecond
	d.PlaceholderNodeTimeout = 20 * time.Millisecond
	d.MaintenanceRunInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	var submitWg sync.WaitGroup
	allowedRefErrs := make([][]error, numGroups)
	deniedRefErrs := make([][]error, numGroups)
	var cbMu sync.Mutex

	for i := range numGroups {
		submitWg.Add(4)
		go func(idx int) {
			defer submitWg.Done()
			d.PutRefs("srv", "prj", []entities.RefHash{{Ref: allowed[idx].refName, Hash: allowed[idx].parent.Hash}}, func(err error) {
				cbMu.Lock()
				allowedRefErrs[idx] = append(allowedRefErrs[idx], err)
				cbMu.Unlock()
			})
		}(i)

		go func(idx int) {
			defer submitWg.Done()
			d.PutRefs("srv", "prj", []entities.RefHash{{Ref: deniedObjs[idx].refName, Hash: deniedObjs[idx].parent.Hash}}, func(err error) {
				cbMu.Lock()
				deniedRefErrs[idx] = append(deniedRefErrs[idx], err)
				cbMu.Unlock()
			})
		}(i)

		go func(idx int) {
			defer submitWg.Done()
			d.AddMapResult(allowedMaps[idx].reqTree.Hash, allowedMaps[idx].respTree.Hash)
		}(i)

		go func(idx int) {
			defer submitWg.Done()
			d.AddMapResult(deniedMaps[idx].reqTree.Hash, deniedMaps[idx].respTree.Hash)
		}(i)
	}

	submitWg.Wait()

	// Wait until all allowed refs and allowed maps are present on baseUpdater.
	require.Eventually(t, func() bool {
		for i := range numGroups {
			refs, err := baseUpdater.GetRefs(ctx, "srv", "prj", []string{allowed[i].refName})
			if err != nil || len(refs) == 0 || refs[0] != allowed[i].parent.Hash {
				return false
			}
			res, err := baseUpdater.MapResults(ctx, allowedMaps[i].reqTree.Hash)
			if err != nil || len(res) == 0 {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "all allowed refs/maps and their missing-link subgraphs must be uploaded")

	// Wait until all denied PutRefs callbacks have received their terminal ErrPermissionDenied
	// and all denied maps have been attempted once.
	require.Eventually(t, func() bool {
		cbMu.Lock()
		for i := range numGroups {
			errs := deniedRefErrs[i]
			if len(errs) == 0 {
				cbMu.Unlock()
				return false
			}
			var permErr *remote.ErrPermissionDenied
			if !errors.As(errs[len(errs)-1], &permErr) {
				cbMu.Unlock()
				return false
			}
		}
		cbMu.Unlock()

		u.mu.Lock()
		defer u.mu.Unlock()
		for i := range numGroups {
			if u.addMapCalls[deniedMaps[i].reqTree.Hash] == 0 {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "all denied refs and maps must terminate with PermissionDenied")

	// 1. Verify allowed PutRefs succeeded (final callback error == nil) and their objects were marked Remote via OnPush.
	for i := range numGroups {
		cbMu.Lock()
		errs := allowedRefErrs[i]
		cbMu.Unlock()
		require.NotEmpty(t, errs)
		require.NoErrorf(t, errs[len(errs)-1], "allowed PutRefs %d final callback failed", i)

		pushedMu.Lock()
		require.Greater(t, pushedHashes[allowed[i].blobHash], 0)
		require.Greater(t, pushedHashes[allowed[i].child.Hash], 0)
		require.Greater(t, pushedHashes[allowed[i].parent.Hash], 0)
		require.Greater(t, pushedHashes[allowedMaps[i].outBlob], 0, "Row 4 (MapsAllowed=true): out/ blob must be pushed and marked Remote")
		pushedMu.Unlock()
	}

	// 2. Verify denied PutRefs failed with ErrPermissionDenied, invoked terminal PermissionDenied callback once, and did not retry infinitely.
	for i := range numGroups {
		cbMu.Lock()
		errs := deniedRefErrs[i]
		cbMu.Unlock()
		require.NotEmpty(t, errs)
		var permCount int
		for _, e := range errs {
			var permErr *remote.ErrPermissionDenied
			if errors.As(e, &permErr) {
				permCount++
			}
		}
		require.Equal(t, 1, permCount, "denied PutRefs callback must receive ErrPermissionDenied exactly once")

		u.mu.Lock()
		blobAttempts := u.putObjectCalls[deniedObjs[i].deniedBlob]
		mapAttempts := u.addMapCalls[deniedMaps[i].reqTree.Hash]
		dmBlobAttempts := u.putObjectCalls[deniedMaps[i].outBlob]
		u.mu.Unlock()

		require.Equal(t, 1, blobAttempts, "denied blob must not be retried after PermissionDenied")
		require.Equal(t, 1, mapAttempts, "denied map must not be retried after PermissionDenied")
		require.Equal(t, 0, dmBlobAttempts, "Row 5 (MapsAllowed=false): out/ blob referenced by denied map must never be uploaded")

		pushedMu.Lock()
		require.Equal(t, 0, pushedHashes[deniedMaps[i].outBlob], "Row 5 (MapsAllowed=false): out/ blob must remain Not-Remote")
		pushedMu.Unlock()
	}

	// 3. INVARIANT B CHECK: Wait for HoldDeniedDuration (40ms) + MaintenanceRunInterval (15ms)
	// and verify that maintain() evicts 100% of PermissionDenied nodes from memory and d.Validate passes.
	require.Eventually(t, func() bool {
		stats := d.Stats()
		for _, counts := range stats.States {
			for _, count := range counts {
				if count != 0 {
					return false
				}
			}
		}
		return true
	}, 5*time.Second, 15*time.Millisecond, "maintain() must evict all PermissionDenied failed nodes after HoldDeniedDuration")

	require.NoError(t, d.Wait(5*time.Second).Err())
	assertSyncIsGood(t, d)
}

type trackingReadSizeCloser struct {
	io.Reader
	size   int64
	closed atomic.Int32
}

func (t *trackingReadSizeCloser) Close() error {
	if t.closed.Add(1) > 1 {
		return os.ErrClosed
	}
	return nil
}

func (t *trackingReadSizeCloser) Size() (int64, error) {
	return t.size, nil
}

type trackingBlobAccessor struct {
	*TestAccessor
	openFn func(key entities.Hash) (dagsync.ReadSizeCloser, error)
}

func (a *trackingBlobAccessor) OpenBlob(ctx context.Context, key entities.Hash) (dagsync.ReadSizeCloser, error) {
	return a.openFn(key)
}

type noCloseUpdater struct {
	*inmemory.InMemoryServer
	putFn func(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error
}

func (u *noCloseUpdater) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	return u.putFn(ctx, key, reader)
}

func TestPutBlobClosesReaderOnFailureAndDoubleClose(t *testing.T) {
	ctx := context.Background()
	blobData := []byte("blob payload for close test")
	blobHash := objects.HashBlobBytes(blobData)

	// 1. Updater fails without closing reader (e.g. localOnlyClient or uncompressed failure):
	// putBlob must still close the underlying reader.
	var reader1 *trackingReadSizeCloser
	accessor1 := &trackingBlobAccessor{
		TestAccessor: newTestAccessor(),
		openFn: func(key entities.Hash) (dagsync.ReadSizeCloser, error) {
			reader1 = &trackingReadSizeCloser{
				Reader: bytes.NewReader(blobData),
				size:   int64(len(blobData)),
			}
			return reader1, nil
		},
	}
	updater1 := &noCloseUpdater{
		InMemoryServer: inmemory.New(),
		putFn: func(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
			return errors.New("simulated PutObject failure without closing reader")
		},
	}

	req := dagsync.NewObjectRequest(blobHash)
	_, err := req.Links(accessor1)
	require.NoError(t, err)
	err = req.Execute(ctx, updater1, accessor1)
	require.Error(t, err)
	require.NotNil(t, reader1)
	require.GreaterOrEqual(t, reader1.closed.Load(), int32(1), "putBlob must close reader even when updater.PutObject does not")

	// 2. Updater closes reader AND putBlob defers Close() on a reader that returns os.ErrClosed on second close:
	// putBlob must succeed without returning os.ErrClosed.
	var reader2 *trackingReadSizeCloser
	accessor2 := &trackingBlobAccessor{
		TestAccessor: newTestAccessor(),
		openFn: func(key entities.Hash) (dagsync.ReadSizeCloser, error) {
			reader2 = &trackingReadSizeCloser{
				Reader: bytes.NewReader(blobData),
				size:   int64(len(blobData)),
			}
			return reader2, nil
		},
	}
	updater2 := inmemory.New()

	err = req.Execute(ctx, updater2, accessor2)
	require.NoError(t, err, "second Close returning os.ErrClosed must be ignored")
	require.NotNil(t, reader2)
	require.Equal(t, int32(2), reader2.closed.Load())
}

type countingPutUpdater struct {
	*inmemory.InMemoryServer
	putCalls atomic.Int64
}

func (u *countingPutUpdater) PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error {
	u.putCalls.Add(1)
	return u.InMemoryServer.PutObject(ctx, key, reader)
}

func TestFailedLinkBuildBlocksSubsequentParentsAndExpires(t *testing.T) {
	updater := &countingPutUpdater{InMemoryServer: inmemory.New()}
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      updater,
		Accessor:     accessor,
		WorkersCount: 2,
	})
	d.FailCooldown = 15 * time.Millisecond
	d.MaxLinkBuildRetries = 2
	d.HoldMissingLinkDuration = 40 * time.Millisecond
	d.MaintenanceRunInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	missingContent := []byte("missing child blob content")
	missingHash := objects.HashBlobBytes(missingContent)

	// Upload a healthy sibling blob so each parent tree has a unique hash while
	// sharing the same missing child hash.
	parent1 := newObject(missingHash)
	accessor.objects[parent1.Hash] = parent1.Encoded

	// 1. First parent hits the server once, triggering FailedLinkBuildState on missingHash.
	d.PutObject(parent1.Hash)
	require.Eventually(t, func() bool {
		st, ok := d.State(missingHash.String())
		return ok && st == dagsync.FailedLinkBuildState
	}, 5*time.Second, 2*time.Millisecond)
	require.Equal(t, int64(1), updater.putCalls.Load())

	// 2. Enqueue 20 new unique parent trees referencing missingHash while it is in
	// FailedLinkBuildState: none of them should fire PutObject to the server.
	parents := make([]entities.Hash, 0, 20)
	for i := range 20 {
		siblingData := []byte(fmt.Sprintf("sibling-%d", i))
		siblingHash := objects.HashBlobBytes(siblingData)
		require.NoError(t, updater.InMemoryServer.PutObject(ctx, siblingHash, remote.NewBlobReader(io.NopCloser(bytes.NewReader(siblingData)), int64(len(siblingData)))))
		p := newObject(missingHash, siblingHash)
		accessor.Lock()
		accessor.objects[p.Hash] = p.Encoded
		accessor.Unlock()
		parents = append(parents, p.Hash)
		d.PutObject(p.Hash)
	}
	// Reset putCalls count after seeding siblings? Note: seeding used InMemoryServer directly,
	// so updater.putCalls only counts calls made by DAGSync.

	// 3. Once MaxLinkBuildRetries exhausts, missingHash and all parents transition to
	// FailedState, and Wait() reports Failed > 0, Blocked == 0.
	require.Eventually(t, func() bool {
		st, ok := d.State(missingHash.String())
		return ok && st == dagsync.FailedState
	}, 5*time.Second, 5*time.Millisecond)
	for _, ph := range parents {
		require.Eventually(t, func() bool {
			st, ok := d.State(ph.String())
			return ok && st == dagsync.FailedState
		}, 5*time.Second, 5*time.Millisecond)
	}
	require.Equal(t, int64(1), updater.putCalls.Load(), "subsequent parents sharing a missing child must not blast PutObject to the server")

	// Also verify a Phony callback depending on missingHash fails fast during the hold window.
	cbErr := make(chan error, 1)
	d.Phony(1, []entities.Hash{missingHash}, func(err error) { cbErr <- err })
	select {
	case err := <-cbErr:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("expected callback to fail fast on terminal missing-link node")
	}

	// 4. After HoldMissingLinkDuration, maintain() cleans up all terminal failed nodes.
	require.Eventually(t, func() bool {
		_, exists := d.State(missingHash.String())
		return !exists
	}, 5*time.Second, 10*time.Millisecond)
	for _, ph := range parents {
		require.Eventually(t, func() bool {
			_, exists := d.State(ph.String())
			return !exists
		}, 5*time.Second, 10*time.Millisecond)
	}
	require.Eventually(t, func() bool {
		_, exists := d.State("phony:" + missingHash.String())
		return !exists
	}, 5*time.Second, 10*time.Millisecond)
	assertSyncIsGood(t, d)

	// 5. No permanent negative caching: once missingHash is restored locally, a new
	// parent referencing it uploads cleanly.
	accessor.Lock()
	accessor.blobs[missingHash] = missingContent
	accessor.Unlock()
	finalParent := newObject(missingHash, hash1)
	accessor.Lock()
	accessor.blobs[hash1] = content1
	accessor.objects[finalParent.Hash] = finalParent.Encoded
	accessor.Unlock()

	d.PutObject(finalParent.Hash)
	require.NoError(t, d.Wait(5*time.Second).Err())
	hdrs, err := updater.Headers(ctx, []remote.Hash{missingHash, finalParent.Hash})
	require.NoError(t, err)
	require.False(t, hdrs[0].IsEmpty())
	require.False(t, hdrs[1].IsEmpty())
	assertSyncIsGood(t, d)
}

func TestFailedLinkBuildWakesOnNewRequest(t *testing.T) {
	t.Run("wakes_during_FailedLinkBuildState", func(t *testing.T) {
		updater := inmemory.New()
		accessor := newTestAccessor()
		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 2,
		})
		// Huge cooldown proves PutBlob wakes FailedLinkBuildState immediately.
		d.FailCooldown = time.Hour

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		parent := newObject(hash1)
		accessor.objects[parent.Hash] = parent.Encoded

		d.PutObject(parent.Hash)
		require.Eventually(t, func() bool {
			st, ok := d.State(hash1.String())
			return ok && st == dagsync.FailedLinkBuildState
		}, 5*time.Second, 2*time.Millisecond)

		accessor.Lock()
		accessor.blobs[hash1] = content1
		accessor.Unlock()
		d.PutBlob(hash1)

		waitForObjects(t, updater, 2, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		assertSyncIsGood(t, d)
	})

	t.Run("wakes_root_missing_link_from_terminal_FailedState", func(t *testing.T) {
		updater := inmemory.New()
		accessor := newTestAccessor()
		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 2,
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 1
		d.HoldMissingLinkDuration = time.Hour

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		parent := newObject(hash1)
		grandparent := newObject(parent)
		accessor.objects[parent.Hash] = parent.Encoded
		accessor.objects[grandparent.Hash] = grandparent.Encoded
		d.PutObject(grandparent.Hash)

		require.Eventually(t, func() bool {
			stC, okC := d.State(hash1.String())
			stP, okP := d.State(parent.Hash.String())
			stGP, okGP := d.State(grandparent.Hash.String())
			return okC && stC == dagsync.FailedState &&
				okP && stP == dagsync.FailedState &&
				okGP && stGP == dagsync.FailedState
		}, 5*time.Second, 5*time.Millisecond)

		// Restore hash1 locally and re-request it while still within HoldMissingLinkDuration.
		// Once hash1 uploads, both parent and grandparent must auto-recover without being re-pushed.
		accessor.Lock()
		accessor.blobs[hash1] = content1
		accessor.Unlock()
		d.PutBlob(hash1)

		waitForObjects(t, updater, 3, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		assertSyncIsGood(t, d)
	})
}

type headerHookUpdater struct {
	dagsync.ABFSUpdater
	onHeaders func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error)
}

func (u *headerHookUpdater) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	return u.onHeaders(ctx, keys)
}

func TestFailedLinkBuildRecoversWhenChildAppearsRemotely(t *testing.T) {
	updater := inmemory.New()
	var headerCalls atomic.Int32
	wrapped := &headerHookUpdater{
		ABFSUpdater: updater,
		onHeaders: func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
			headerCalls.Add(1)
			return updater.Headers(ctx, keys)
		},
	}
	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      wrapped,
		Accessor:     accessor,
		WorkersCount: 2,
	})
	d.FailCooldown = 30 * time.Millisecond
	d.MaxLinkBuildRetries = 3

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	parent := newObject(hash1)
	accessor.objects[parent.Hash] = parent.Encoded

	d.PutObject(parent.Hash)
	require.Eventually(t, func() bool {
		st, ok := d.State(hash1.String())
		return ok && st == dagsync.FailedLinkBuildState
	}, 5*time.Second, 2*time.Millisecond)

	// Upload hash1 directly to the remote server (never added to local accessor).
	require.NoError(t, updater.PutObject(ctx, hash1, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content1)), int64(len(content1)))))

	// Only the final retry probes updater.Headers, resolving hash1 as already
	// remote and unblocking + uploading parent.
	waitForObjects(t, updater, 2, 5*time.Second)
	require.NoError(t, d.Wait(5*time.Second).Err())
	require.Equal(t, int32(1), headerCalls.Load())
	assertSyncIsGood(t, d)

	// When a missing child never appears remotely across all 3 retries, Headers
	// must still be called only once (on the final retry before failing).
	headerCalls.Store(0)
	d.FailCooldown = 5 * time.Millisecond
	neverPresent := objects.HashBlobBytes([]byte("never-present-remote"))
	parent2 := newObject(neverPresent)
	accessor.Lock()
	accessor.objects[parent2.Hash] = parent2.Encoded
	accessor.Unlock()
	d.PutObject(parent2.Hash)
	require.Eventually(t, func() bool {
		st, ok := d.State(neverPresent.String())
		return ok && st == dagsync.FailedState
	}, 5*time.Second, 2*time.Millisecond)
	require.Equal(t, int32(1), headerCalls.Load(), "expected Headers probe only on the final retry across 3 retries")
}

func TestFailedLinkBuildHeaderProbeBoundedAndCanceledOnStop(t *testing.T) {
	const maxWorkers = 2
	const numMissing = 10

	var inFlight, maxInFlight atomic.Int32
	full := make(chan struct{})
	var fullOnce sync.Once
	updater := &headerHookUpdater{
		ABFSUpdater: inmemory.New(),
		onHeaders: func(ctx context.Context, _ []remote.Hash) ([]entities.ObjectHeader, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for prev := maxInFlight.Load(); cur > prev && !maxInFlight.CompareAndSwap(prev, cur); prev = maxInFlight.Load() {
			}
			if cur == maxWorkers {
				fullOnce.Do(func() { close(full) })
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	accessor := newTestAccessor()
	links := make([]any, numMissing)
	for i := range numMissing {
		links[i] = objects.HashBlobBytes([]byte(fmt.Sprintf("missing-probe-%d", i)))
	}
	parent := newObject(links...)
	accessor.objects[parent.Hash] = parent.Encoded

	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      updater,
		Accessor:     accessor,
		WorkersCount: maxWorkers,
	})
	d.FailCooldown = 5 * time.Millisecond
	d.MaxLinkBuildRetries = 1

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	d.PutObject(parent.Hash)
	select {
	case <-full:
	case <-time.After(5 * time.Second):
		cancel()
		<-stopped
		t.Fatal("timed out waiting for concurrent Headers probes to saturate semaphore")
	}

	time.Sleep(20 * time.Millisecond)
	require.Equal(t, int32(maxWorkers), maxInFlight.Load(), "Headers probe concurrency must be capped at WorkersCount")

	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("DAGSync.Start did not exit promptly after context cancel; Headers probe was not canceled")
	}
}

func TestFailedLinkBuildDoesNotPoisonSubsequentRefUpdate(t *testing.T) {
	for _, tc := range []struct {
		name             string
		waitForFirstFail bool
	}{
		{name: "queued_after_first_ref_fails", waitForFirstFail: true},
		{name: "queued_while_first_ref_still_blocked", waitForFirstFail: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updater := inmemory.New()
			accessor := newTestAccessor()
			d := dagsync.New(&dagsync.DagSyncOpts{
				Updater:      updater,
				Accessor:     accessor,
				WorkersCount: 2,
			})
			d.FailCooldown = 5 * time.Millisecond
			if !tc.waitForFirstFail {
				d.FailCooldown = 50 * time.Millisecond
			}
			d.MaxLinkBuildRetries = 1
			d.HoldMissingLinkDuration = time.Hour

			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				<-stopped
			})
			go func() {
				d.Start(ctx)
				close(stopped)
			}()

			const refName = "refs/heads/main"
			missingHash := objects.HashBlobBytes([]byte("missing-snapshot"))

			// 1. First XchgRef points to a missing object -> exhausts retries and fails.
			err1 := make(chan error, 4)
			d.XchgRef("srv", "prj", refName, missingHash, entities.ZeroHash, func(err error) {
				var linkErr *remote.ErrObjectLinkValidation
				if errors.As(err, &linkErr) {
					return
				}
				err1 <- err
			})

			if tc.waitForFirstFail {
				select {
				case err := <-err1:
					require.Error(t, err)
				case <-time.After(5 * time.Second):
					t.Fatal("expected first XchgRef to fail after missing-link retries exhausted")
				}
			} else {
				require.Eventually(t, func() bool {
					st, ok := d.State(missingHash.String())
					return ok && st == dagsync.FailedLinkBuildState
				}, 5*time.Second, 2*time.Millisecond)
			}

			// 2. A subsequent healthy XchgRef on the same ref must NOT be poisoned by
			// the failed ref update and must succeed.
			accessor.Lock()
			accessor.blobs[hash1] = content1
			accessor.Unlock()
			err2 := make(chan error, 4)
			d.XchgRef("srv", "prj", refName, hash1, entities.ZeroHash, func(err error) {
				var linkErr *remote.ErrObjectLinkValidation
				if errors.As(err, &linkErr) {
					return
				}
				err2 <- err
			})
			select {
			case err := <-err2:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("expected healthy second XchgRef on the same ref to succeed")
			}

			if !tc.waitForFirstFail {
				select {
				case err := <-err1:
					require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)
					require.True(t, entities.IsNotExist(err))
				case <-time.After(5 * time.Second):
					t.Fatal("expected first XchgRef callback to receive terminal error")
				}
			}

			refs, err := updater.GetRefs(ctx, "srv", "prj", []string{refName})
			require.NoError(t, err)
			require.Equal(t, []entities.Hash{hash1}, refs)
			assertSyncIsGood(t, d)
		})
	}
}

func TestFailedLinkBuildWakeDuringInFlightProbe(t *testing.T) {
	baseUpdater := inmemory.New()
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var probeOnce sync.Once
	updater := &headerHookUpdater{
		ABFSUpdater: baseUpdater,
		onHeaders: func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
			probeOnce.Do(func() { close(probeStarted) })
			select {
			case <-releaseProbe:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return baseUpdater.Headers(ctx, keys)
		},
	}

	accessor := newTestAccessor()
	parent := newObject(hash1)
	accessor.objects[parent.Hash] = parent.Encoded

	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      updater,
		Accessor:     accessor,
		WorkersCount: 2,
	})
	d.FailCooldown = 5 * time.Millisecond
	d.MaxLinkBuildRetries = 1

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	d.PutObject(parent.Hash)
	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Headers probe to start")
	}

	// Restore hash1 and call PutBlob while the final retry's Headers probe is still in flight.
	// The wake-up must serialize behind the in-flight linkRequest (avoiding concurrent Links()
	// and stateCounts skew) and prevent the stale probe miss from marking hash1 terminal.
	accessor.Lock()
	accessor.blobs[hash1] = content1
	accessor.Unlock()
	d.PutBlob(hash1)
	time.Sleep(10 * time.Millisecond)

	// Confirm the in-flight probe did not overlap with a premature upload before release.
	stat := baseUpdater.Stats()
	require.Equal(t, 0, int(stat.Count())-inmemory.InitObjectsCount)

	close(releaseProbe)
	waitForObjects(t, baseUpdater, 2, 5*time.Second)
	require.NoError(t, d.Wait(5*time.Second).Err())
	assertSyncIsGood(t, d)

	stats := d.Stats()
	for stateName, counts := range stats.States {
		for typeName, count := range counts {
			require.Equalf(t, int64(0), count, "expected count 0 for %s/%s, got %d", stateName, typeName, count)
		}
	}
}

func TestFailedLinkBuildWakeWithMultipleDependencies(t *testing.T) {
	t.Run("waits_for_all_missing_children", func(t *testing.T) {
		updater := &countingPutUpdater{InMemoryServer: inmemory.New()}
		accessor := newTestAccessor()
		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 2,
			Logger:       log.New(io.Discard, "", 0),
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 1
		d.HoldMissingLinkDuration = time.Hour

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		parent := newObject(hash1, hash2)
		accessor.objects[parent.Hash] = parent.Encoded
		d.PutObject(parent.Hash)

		require.Eventually(t, func() bool {
			st1, ok1 := d.State(hash1.String())
			st2, ok2 := d.State(hash2.String())
			stP, okP := d.State(parent.Hash.String())
			return ok1 && st1 == dagsync.FailedState &&
				ok2 && st2 == dagsync.FailedState &&
				okP && stP == dagsync.FailedState
		}, 5*time.Second, 5*time.Millisecond)
		require.Empty(t, d.PendingHashes())

		// Restore only hash1: parent must stay in FailedState because hash2 is still missing.
		accessor.Lock()
		accessor.blobs[hash1] = content1
		accessor.Unlock()
		d.PutBlob(hash1)

		waitForObjects(t, updater.InMemoryServer, 1, 5*time.Second)
		require.Equal(t, int64(2), updater.putCalls.Load())
		stP, okP := d.State(parent.Hash.String())
		require.True(t, okP)
		require.Equal(t, dagsync.FailedState, stP)

		// Restore hash2: parent must now wake and upload automatically.
		accessor.Lock()
		accessor.blobs[hash2] = content2
		accessor.Unlock()
		d.PutBlob(hash2)

		waitForObjects(t, updater.InMemoryServer, 3, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		assertSyncIsGood(t, d)
	})

	t.Run("moves_to_blocked_while_healthy_sibling_still_uploading", func(t *testing.T) {
		base := inmemory.New()
		healthyStarted := make(chan struct{})
		releaseHealthy := make(chan struct{})
		var once sync.Once
		updater := &chaosUpdater{
			InMemoryServer: base,
			onPutObject: func(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) (bool, error) {
				if key == hash2 {
					once.Do(func() { close(healthyStarted) })
					select {
					case <-releaseHealthy:
					case <-ctx.Done():
						_ = reader.Close()
						return true, ctx.Err()
					}
				}
				return false, nil
			},
		}
		accessor := newTestAccessor()
		accessor.blobs[hash2] = content2
		parent := newObject(hash1, hash2)
		accessor.objects[parent.Hash] = parent.Encoded

		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 4,
			Logger:       log.New(io.Discard, "", 0),
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 1
		d.HoldMissingLinkDuration = time.Hour

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		// Put hash2 first so it stays blocked in RunningState, and make hash1 terminal.
		d.PutBlob(hash2)
		<-healthyStarted
		d.PutObject(hash1)
		require.Eventually(t, func() bool {
			st, ok := d.State(hash1.String())
			return ok && st == dagsync.FailedState
		}, 5*time.Second, 5*time.Millisecond)

		d.PutObject(parent.Hash)
		// Add edge parent -> hash2 via parent linking (since hash1 is ordered before hash2,
		// use a parent with hash2 first so both edges exist before hash1 fails parent).
		parent2 := newObject(hash2, hash1)
		accessor.Lock()
		accessor.objects[parent2.Hash] = parent2.Encoded
		accessor.Unlock()
		d.PutObject(parent2.Hash)

		require.Eventually(t, func() bool {
			st, ok := d.State(parent2.Hash.String())
			return ok && st == dagsync.FailedState
		}, 5*time.Second, 5*time.Millisecond)
		require.NotContains(t, d.PendingHashes(), parent2.Hash)

		// Restoring hash1 wakes parent2 into BlockedState (still waiting on hash2) and re-pins it.
		accessor.Lock()
		accessor.blobs[hash1] = content1
		accessor.Unlock()
		d.PutBlob(hash1)

		require.Eventually(t, func() bool {
			st, ok := d.State(parent2.Hash.String())
			return ok && st == dagsync.BlockedState
		}, 5*time.Second, 5*time.Millisecond)
		require.Contains(t, d.PendingHashes(), parent2.Hash)

		close(releaseHealthy)
		waitForObjects(t, base, 4, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		assertSyncIsGood(t, d)
	})
}

func TestFailedLinkBuildProbeRPCErrorRetriesAndRecovers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		seedRemotely bool
	}{
		{name: "exists_remotely_after_outage", seedRemotely: true},
		{name: "absent_remotely_after_outage", seedRemotely: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := inmemory.New()
			var failHeaders atomic.Bool
			failHeaders.Store(true)
			var probeCalls atomic.Int32
			updater := &headerHookUpdater{
				ABFSUpdater: base,
				onHeaders: func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
					probeCalls.Add(1)
					if failHeaders.Load() {
						return nil, status.Error(codes.Unavailable, "remote unreachable")
					}
					return base.Headers(ctx, keys)
				},
			}

			accessor := newTestAccessor()
			parent := newObject(hash1)
			accessor.objects[parent.Hash] = parent.Encoded

			d := dagsync.New(&dagsync.DagSyncOpts{
				Updater:      updater,
				Accessor:     accessor,
				WorkersCount: 2,
				Logger:       log.New(io.Discard, "", 0),
			})
			d.FailCooldown = 5 * time.Millisecond
			d.MaxLinkBuildRetries = 1
			d.HoldMissingLinkDuration = 30 * time.Millisecond
			d.MaintenanceRunInterval = 10 * time.Millisecond

			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				<-stopped
			})
			go func() {
				d.Start(ctx)
				close(stopped)
			}()

			refErrC := make(chan error, 4)
			d.XchgRef("srv", "prj", "refs/heads/main", parent.Hash, entities.ZeroHash, func(err error) {
				var linkErr *remote.ErrObjectLinkValidation
				if errors.As(err, &linkErr) {
					return
				}
				refErrC <- err
			})

			// Multiple failed Headers probes must NOT terminate hash1 or fail XchgRef.
			require.Eventually(t, func() bool {
				return probeCalls.Load() >= 3
			}, 5*time.Second, 5*time.Millisecond)
			select {
			case err := <-refErrC:
				t.Fatalf("unexpected early XchgRef callback during Headers outage: %v", err)
			default:
			}
			st, ok := d.State(hash1.String())
			require.True(t, ok)
			require.Equal(t, dagsync.FailedLinkBuildState, st)
			require.Contains(t, d.PendingHashes(), parent.Hash)

			if tc.seedRemotely {
				require.NoError(t, base.PutObject(ctx, hash1, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content1)), int64(len(content1)))))
			}
			failHeaders.Store(false)

			select {
			case err := <-refErrC:
				if tc.seedRemotely {
					require.NoError(t, err)
					hdrs, hErr := base.Headers(ctx, []remote.Hash{hash1, parent.Hash})
					require.NoError(t, hErr)
					require.False(t, hdrs[0].IsEmpty())
					require.False(t, hdrs[1].IsEmpty())
					refs, rErr := base.GetRefs(ctx, "srv", "prj", []string{"refs/heads/main"})
					require.NoError(t, rErr)
					require.Equal(t, []entities.Hash{parent.Hash}, refs)
				} else {
					require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)
					require.Eventually(t, func() bool {
						return len(d.PendingHashes()) == 0
					}, 5*time.Second, 5*time.Millisecond)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for XchgRef callback after outage healed")
			}

			require.Eventually(t, func() bool {
				return len(d.PendingHashes()) == 0 && d.Wait(10*time.Millisecond).Err() == nil
			}, 5*time.Second, 10*time.Millisecond)
			assertNonPlaceholderStatsZero(t, d)
			assertSyncIsGood(t, d)
		})
	}
}

func TestFailedLinkBuildProbePermissionDenied(t *testing.T) {
	base := inmemory.New()
	updater := &headerHookUpdater{
		ABFSUpdater: base,
		onHeaders: func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
			return nil, status.Error(codes.PermissionDenied, "denied")
		},
	}
	accessor := newTestAccessor()
	parent := newObject(hash1)
	accessor.objects[parent.Hash] = parent.Encoded

	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      updater,
		Accessor:     accessor,
		WorkersCount: 2,
		Logger:       log.New(io.Discard, "", 0),
	})
	d.FailCooldown = 5 * time.Millisecond
	d.MaxLinkBuildRetries = 1
	d.HoldDeniedDuration = 30 * time.Millisecond
	d.MaintenanceRunInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	errC := make(chan error, 2)
	d.PutObject(parent.Hash)
	d.Phony(1, []entities.Hash{parent.Hash}, func(err error) {
		var linkErr *remote.ErrObjectLinkValidation
		if errors.As(err, &linkErr) {
			return
		}
		errC <- err
	})

	select {
	case err := <-errC:
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.NotErrorIs(t, err, dagsync.ErrLinkBuildFailed)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for permission denied callback")
	}

	require.Eventually(t, func() bool {
		_, exists := d.State(hash1.String())
		return !exists
	}, 5*time.Second, 10*time.Millisecond)
	assertSyncIsGood(t, d)
}

func TestPutBlobAndExecuteMissingFromDisk(t *testing.T) {
	t.Run("missing_putblob_expires_and_unpins", func(t *testing.T) {
		base := inmemory.New()
		var headerCalls atomic.Int32
		updater := &headerHookUpdater{
			ABFSUpdater: base,
			onHeaders: func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
				headerCalls.Add(1)
				return base.Headers(ctx, keys)
			},
		}
		accessor := newTestAccessor()
		parent := newObject(hash1)
		accessor.objects[parent.Hash] = parent.Encoded

		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 2,
			Logger:       log.New(io.Discard, "", 0),
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 2
		d.HoldMissingLinkDuration = 40 * time.Millisecond
		d.MaintenanceRunInterval = 10 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		d.PutBlob(hash1)
		d.PutObject(parent.Hash)
		refErrC := make(chan error, 4)
		d.XchgRef("srv", "prj", "refs/heads/main", parent.Hash, entities.ZeroHash, func(err error) {
			var linkErr *remote.ErrObjectLinkValidation
			if errors.As(err, &linkErr) {
				return
			}
			refErrC <- err
		})

		select {
		case err := <-refErrC:
			require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)
			require.True(t, entities.IsNotExist(err))
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for missing PutBlob to fail XchgRef")
		}
		require.Equal(t, int32(1), headerCalls.Load())
		require.Empty(t, d.PendingHashes())

		require.Eventually(t, func() bool {
			return d.Wait(10*time.Millisecond).Err() == nil
		}, 5*time.Second, 10*time.Millisecond)
		assertAllStatsZero(t, d)
		assertSyncIsGood(t, d)
	})

	t.Run("missing_putblob_already_remote_unblocks_without_onpush", func(t *testing.T) {
		base := inmemory.New()
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, base.PutObject(ctx, hash1, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content1)), int64(len(content1)))))

		var pushedHash1 atomic.Bool
		accessor := newTestAccessor()
		parent := newObject(hash1)
		accessor.objects[parent.Hash] = parent.Encoded

		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      base,
			Accessor:     accessor,
			WorkersCount: 2,
			Logger:       log.New(io.Discard, "", 0),
			OnPush: func(h entities.Hash, _ string) {
				if h == hash1 {
					pushedHash1.Store(true)
				}
			},
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 1

		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		d.PutBlob(hash1)
		d.PutObject(parent.Hash)

		waitForObjects(t, base, 2, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		require.False(t, pushedHash1.Load())
		assertAllStatsZero(t, d)
		assertSyncIsGood(t, d)
	})

	t.Run("missing_putblob_wake_during_in_flight_probe", func(t *testing.T) {
		base := inmemory.New()
		probeStarted := make(chan struct{})
		releaseProbe := make(chan struct{})
		var once sync.Once
		updater := &headerHookUpdater{
			ABFSUpdater: base,
			onHeaders: func(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
				once.Do(func() { close(probeStarted) })
				select {
				case <-releaseProbe:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return base.Headers(ctx, keys)
			},
		}
		accessor := newTestAccessor()
		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 2,
			Logger:       log.New(io.Discard, "", 0),
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 1
		d.HoldMissingLinkDuration = time.Hour

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		d.PutBlob(hash1)
		select {
		case <-probeStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for PutBlob Headers probe")
		}

		accessor.Lock()
		accessor.blobs[hash1] = content1
		accessor.Unlock()
		d.PutBlob(hash1)
		close(releaseProbe)

		waitForObjects(t, base, 1, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		assertAllStatsZero(t, d)
		assertSyncIsGood(t, d)
	})

	t.Run("tree_vanishes_between_links_and_execute", func(t *testing.T) {
		updater := newChaosUpdater(1)
		updater.setDown(true)
		accessor := newTestAccessor()
		accessor.blobs[hash1] = content1
		parent := newObject(hash1)
		accessor.objects[parent.Hash] = parent.Encoded

		d := dagsync.New(&dagsync.DagSyncOpts{
			Updater:      updater,
			Accessor:     accessor,
			WorkersCount: 2,
			Logger:       log.New(io.Discard, "", 0),
		})
		d.FailCooldown = 5 * time.Millisecond
		d.MaxLinkBuildRetries = 1
		d.HoldMissingLinkDuration = 40 * time.Millisecond
		d.MaintenanceRunInterval = 10 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		go func() {
			d.Start(ctx)
			close(stopped)
		}()

		d.PutObject(parent.Hash)
		// Wait until parent is linked and blocked/failed on PutObject while remote is down.
		require.Eventually(t, func() bool {
			st, ok := d.State(parent.Hash.String())
			return ok && st == dagsync.FailedState
		}, 5*time.Second, 5*time.Millisecond)

		// Delete parent from local disk (simulating rogue GC after Links() already succeeded).
		accessor.Lock()
		delete(accessor.objects, parent.Hash)
		accessor.Unlock()

		// While remote is down, parent must keep probing Headers (at least 3 failed probes)
		// and remain pinned in PendingHashes rather than expiring prematurely.
		require.Eventually(t, func() bool {
			return updater.hdrCount(parent.Hash) >= 3
		}, 5*time.Second, 2*time.Millisecond)
		require.Contains(t, d.PendingHashes(), parent.Hash)

		// Once remote returns, parent expires cleanly instead of staying pinned forever.
		updater.setDown(false)
		require.Eventually(t, func() bool {
			return len(d.PendingHashes()) == 0
		}, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool {
			return d.Wait(10*time.Millisecond).Err() == nil
		}, 5*time.Second, 10*time.Millisecond)
		assertNonPlaceholderStatsZero(t, d)

		// Re-inserting parent later uploads cleanly.
		accessor.Lock()
		accessor.objects[parent.Hash] = parent.Encoded
		accessor.Unlock()
		d.PutObject(parent.Hash)
		waitForObjects(t, updater.InMemoryServer, 2, 5*time.Second)
		require.NoError(t, d.Wait(5*time.Second).Err())
		assertSyncIsGood(t, d)
	})
}

func TestFailedLinkBuildRefChainPreservesOrdering(t *testing.T) {
	base := inmemory.New()
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, base.PutObject(ctx, hash1, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content1)), int64(len(content1)))))
	require.NoError(t, base.PutObject(ctx, hash2, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content2)), int64(len(content2)))))

	r0Started := make(chan struct{})
	releaseR0 := make(chan struct{})
	var r0Once sync.Once
	var mu sync.Mutex
	var applied []entities.Hash
	updater := &chaosUpdater{
		InMemoryServer: base,
		onPutRefs: func(ctx context.Context, srv, prj string, refs []entities.RefHash) (bool, error) {
			if len(refs) == 1 && refs[0].Hash == hash1 {
				r0Once.Do(func() { close(r0Started) })
				select {
				case <-releaseR0:
				case <-ctx.Done():
					return true, ctx.Err()
				}
			}
			err := base.PutRefs(ctx, srv, prj, refs)
			if err == nil && len(refs) == 1 {
				mu.Lock()
				applied = append(applied, refs[0].Hash)
				mu.Unlock()
			}
			return true, err
		},
	}

	accessor := newTestAccessor()
	d := dagsync.New(&dagsync.DagSyncOpts{
		Updater:      updater,
		Accessor:     accessor,
		WorkersCount: 4,
		Logger:       log.New(io.Discard, "", 0),
	})
	d.FailCooldown = 5 * time.Millisecond
	d.MaxLinkBuildRetries = 1
	d.HoldMissingLinkDuration = time.Hour

	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	const refName = "refs/heads/ordered"
	missing := objects.HashBlobBytes([]byte("missing-mid-ref"))
	content3 := []byte("ref-target-3")
	hash3 := objects.HashBlobBytes(content3)
	require.NoError(t, base.PutObject(ctx, hash3, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content3)), int64(len(content3)))))

	// First fail missing so R1 fails synchronously on link resolution while R0 is in flight.
	d.PutObject(missing)
	require.Eventually(t, func() bool {
		st, ok := d.State(missing.String())
		return ok && st == dagsync.FailedState
	}, 5*time.Second, 5*time.Millisecond)

	// R0 stalls in PutRefs.
	r0Done := make(chan error, 1)
	d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: hash1}}, func(err error) { r0Done <- err })
	<-r0Started

	// R1 references a second missing child that fails after R2 is already chained behind R1.
	missing2 := objects.HashBlobBytes([]byte("missing-mid-ref-2"))
	d.PutObject(missing2)
	require.Eventually(t, func() bool {
		st, ok := d.State(missing2.String())
		return ok && st == dagsync.FailedLinkBuildState
	}, 5*time.Second, 2*time.Millisecond)

	r1Err := make(chan error, 2)
	r2Done := make(chan error, 1)
	d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: missing2}}, func(err error) {
		var linkErr *remote.ErrObjectLinkValidation
		if errors.As(err, &linkErr) {
			return
		}
		r1Err <- err
	})
	r2Tag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: hash2}}, func(err error) { r2Done <- err })

	select {
	case err := <-r1Err:
		require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for R1 to fail")
	}

	// R2 must remain in BlockedState behind R0 even after R1 is removed.
	st2, ok2 := d.State(r2Tag.String())
	require.True(t, ok2)
	require.Equal(t, dagsync.BlockedState, st2)
	select {
	case err := <-r2Done:
		t.Fatalf("R2 jumped ahead of R0 (err=%v)", err)
	default:
	}

	// Also queue a ref pointing to the already-terminal missing hash followed by R3;
	// R3 must still stay in BlockedState behind R2 and R0.
	rFailFast := make(chan error, 2)
	r3Done := make(chan error, 1)
	d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: missing}}, func(err error) { rFailFast <- err })
	r3Tag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: hash3}}, func(err error) { r3Done <- err })
	require.ErrorIs(t, <-rFailFast, dagsync.ErrLinkBuildFailed)

	require.Eventually(t, func() bool {
		st, ok := d.State(r3Tag.String())
		return ok && st == dagsync.BlockedState
	}, 5*time.Second, time.Millisecond)
	select {
	case err := <-r3Done:
		t.Fatalf("R3 jumped ahead of R0 (err=%v)", err)
	default:
	}

	close(releaseR0)
	require.NoError(t, <-r0Done)
	require.NoError(t, <-r2Done)
	require.NoError(t, <-r3Done)

	mu.Lock()
	require.Equal(t, []entities.Hash{hash1, hash2, hash3}, applied)
	mu.Unlock()

	refs, err := base.GetRefs(ctx, "srv", "prj", []string{refName})
	require.NoError(t, err)
	require.Equal(t, []entities.Hash{hash3}, refs)
	assertSyncIsGood(t, d)
}

func TestFailedLinkBuildRefChainTailRestoreAndMultiRef(t *testing.T) {
	t.Run("restores_lastRefNode_when_tail_fails", func(t *testing.T) {
		base := inmemory.New()
		ctx := t.Context()
		require.NoError(t, base.PutObject(ctx, hash1, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content1)), int64(len(content1)))))
		require.NoError(t, base.PutObject(ctx, hash2, remote.NewBlobReader(io.NopCloser(bytes.NewReader(content2)), int64(len(content2)))))

		r0Started := make(chan struct{})
		releaseR0 := make(chan struct{})
		var r0Once sync.Once
		var mu sync.Mutex
		var applied []entities.Hash
		updater := &chaosUpdater{
			InMemoryServer: base,
			onPutRefs: func(ctx context.Context, srv, prj string, refs []entities.RefHash) (bool, error) {
				if len(refs) == 1 && refs[0].Hash == hash1 {
					r0Once.Do(func() { close(r0Started) })
					select {
					case <-releaseR0:
					case <-ctx.Done():
						return true, ctx.Err()
					}
				}
				err := base.PutRefs(ctx, srv, prj, refs)
				if err == nil && len(refs) == 1 {
					mu.Lock()
					applied = append(applied, refs[0].Hash)
					mu.Unlock()
				}
				return true, err
			},
		}
		updater.setFailHeaders(true)

		d := startChaosSync(t, updater, newChaosAccessor(), 4, time.Hour, time.Hour)
		const refName = "refs/heads/tail-restore"
		missing := objects.HashBlobBytes([]byte("missing-tail-ref"))

		r0Done := make(chan error, 1)
		d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: hash1}}, func(err error) { r0Done <- err })
		<-r0Started

		// Put missing into FailedLinkBuildState (not terminal yet) so R1 completes linking
		// and becomes the tail of lastRefNode[refName] with R0 as its predecessor.
		d.PutObject(missing)
		require.Eventually(t, func() bool {
			st, ok := d.State(missing.String())
			return ok && st == dagsync.FailedLinkBuildState
		}, 5*time.Second, time.Millisecond)

		r1Err := make(chan error, 2)
		r1Tag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: missing}}, terminalRefCallback(r1Err))
		require.Eventually(t, func() bool {
			st, ok := d.State(r1Tag.String())
			return ok && st == dagsync.BlockedState
		}, 5*time.Second, time.Millisecond)

		// Let missing exhaust retries and fail R1 with no successor queued yet.
		updater.setFailHeaders(false)
		select {
		case err := <-r1Err:
			require.ErrorIs(t, err, dagsync.ErrLinkBuildFailed)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tail R1 to fail")
		}
		_, exists := d.State(r1Tag.String())
		require.False(t, exists)

		// R2 arrives after R1 is deleted; lastRefNode[refName] must have been restored to R0.
		r2Done := make(chan error, 1)
		r2Tag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: refName, Hash: hash2}}, func(err error) { r2Done <- err })
		require.Eventually(t, func() bool {
			st, ok := d.State(r2Tag.String())
			return ok && st == dagsync.BlockedState
		}, 5*time.Second, time.Millisecond)
		select {
		case err := <-r2Done:
			t.Fatalf("R2 jumped ahead of R0 after tail R1 failed (err=%v)", err)
		default:
		}

		close(releaseR0)
		require.NoError(t, <-r0Done)
		require.NoError(t, <-r2Done)

		mu.Lock()
		require.Equal(t, []entities.Hash{hash1, hash2}, applied)
		mu.Unlock()
		assertSyncIsGood(t, d)
	})

	t.Run("overlapping_multi_ref_batches", func(t *testing.T) {
		base := inmemory.New()
		ctx := t.Context()
		content3 := []byte("multi-ref-target-3")
		hash3 := objects.HashBlobBytes(content3)
		for h, data := range map[entities.Hash][]byte{hash1: content1, hash2: content2, hash3: content3} {
			require.NoError(t, base.PutObject(ctx, h, remote.NewBlobReader(io.NopCloser(bytes.NewReader(data)), int64(len(data)))))
		}

		r0aStarted, releaseR0a := make(chan struct{}), make(chan struct{})
		r0bStarted, releaseR0b := make(chan struct{}), make(chan struct{})
		var r0aOnce, r0bOnce sync.Once
		updater := &chaosUpdater{
			InMemoryServer: base,
			onPutRefs: func(ctx context.Context, srv, prj string, refs []entities.RefHash) (bool, error) {
				if len(refs) == 2 && refs[0].Ref == "refs/heads/a" && refs[0].Hash == hash1 {
					r0aOnce.Do(func() { close(r0aStarted) })
					select {
					case <-releaseR0a:
					case <-ctx.Done():
						return true, ctx.Err()
					}
				} else if len(refs) == 1 && refs[0].Ref == "refs/heads/b" && refs[0].Hash == hash2 {
					r0bOnce.Do(func() { close(r0bStarted) })
					select {
					case <-releaseR0b:
					case <-ctx.Done():
						return true, ctx.Err()
					}
				}
				return true, base.PutRefs(ctx, srv, prj, refs)
			},
		}
		updater.setFailHeaders(true)

		d := startChaosSync(t, updater, newChaosAccessor(), 4, time.Hour, time.Hour)
		missing := objects.HashBlobBytes([]byte("missing-multi-ref"))

		// R0a updates {a, c} (so ref c is outside R1's keySet); R0b updates {b}.
		r0aDone := make(chan error, 1)
		r0bDone := make(chan error, 1)
		r0aTag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: "refs/heads/a", Hash: hash1}, {Ref: "refs/heads/c", Hash: hash1}}, func(err error) { r0aDone <- err })
		d.PutRefs("srv", "prj", []entities.RefHash{{Ref: "refs/heads/b", Hash: hash2}}, func(err error) { r0bDone <- err })
		<-r0aStarted
		<-r0bStarted

		d.PutObject(missing)
		require.Eventually(t, func() bool {
			st, ok := d.State(missing.String())
			return ok && st == dagsync.FailedLinkBuildState
		}, 5*time.Second, time.Millisecond)

		// R1 touches {a, b} behind both R0a and R0b, and R2 touches {a, b} behind R1.
		r1Err := make(chan error, 2)
		r2Done := make(chan error, 1)
		r1Tag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: "refs/heads/a", Hash: missing}, {Ref: "refs/heads/b", Hash: hash2}}, terminalRefCallback(r1Err))
		r2Tag := d.PutRefs("srv", "prj", []entities.RefHash{{Ref: "refs/heads/a", Hash: hash3}, {Ref: "refs/heads/b", Hash: hash3}}, func(err error) { r2Done <- err })
		require.Eventually(t, func() bool {
			st1, ok1 := d.State(r1Tag.String())
			st2, ok2 := d.State(r2Tag.String())
			return ok1 && st1 == dagsync.BlockedState && ok2 && st2 == dagsync.BlockedState
		}, 5*time.Second, time.Millisecond)

		updater.setFailHeaders(false)
		require.ErrorIs(t, <-r1Err, dagsync.ErrLinkBuildFailed)

		// Releasing only R0a must complete R0a while leaving R2 in BlockedState behind R0b.
		close(releaseR0a)
		require.NoError(t, <-r0aDone)
		require.Eventually(t, func() bool {
			_, exists := d.State(r0aTag.String())
			return !exists
		}, 5*time.Second, time.Millisecond)
		st2, ok2 := d.State(r2Tag.String())
		require.True(t, ok2)
		require.Equal(t, dagsync.BlockedState, st2)
		select {
		case err := <-r2Done:
			t.Fatalf("R2 jumped ahead of R0b (err=%v)", err)
		default:
		}

		close(releaseR0b)
		require.NoError(t, <-r0bDone)
		require.NoError(t, <-r2Done)

		refs, err := base.GetRefs(ctx, "srv", "prj", []string{"refs/heads/a", "refs/heads/b", "refs/heads/c"})
		require.NoError(t, err)
		require.Equal(t, []entities.Hash{hash3, hash3, hash1}, refs)
		assertSyncIsGood(t, d)
	})

	t.Run("overlapping_multi_ref_preserves_newest_predecessor", func(t *testing.T) {
		// Regression test for R0{a,b} <- R1{b} <- R2{a,b} (fails): R2 depends on both R0 and R1,
		// so bridging R2 must restore R1 (not R0) as the predecessor/tail for ref b.
		content3 := []byte("overlap-target-3")
		hash3 := objects.HashBlobBytes(content3)
		content4 := []byte("overlap-target-4")
		hash4 := objects.HashBlobBytes(content4)
		content5 := []byte("overlap-target-5")
		hash5 := objects.HashBlobBytes(content5)

		for iter := range 10 {
			base := inmemory.New()
			ctx := t.Context()
			for h, data := range map[entities.Hash][]byte{
				hash1: content1, hash2: content2, hash3: content3, hash4: content4, hash5: content5,
			} {
				require.NoError(t, base.PutObject(ctx, h, remote.NewBlobReader(io.NopCloser(bytes.NewReader(data)), int64(len(data)))))
			}

			r0Started, releaseR0 := make(chan struct{}), make(chan struct{})
			r1Started, releaseR1 := make(chan struct{}), make(chan struct{})
			var r0Once, r1Once sync.Once
			var mu sync.Mutex
			var bOrder []entities.Hash
			updater := &chaosUpdater{
				InMemoryServer: base,
				onPutRefs: func(ctx context.Context, srv, prj string, refs []entities.RefHash) (bool, error) {
					if len(refs) == 2 && refs[0].Ref == "refs/heads/a" && refs[0].Hash == hash1 {
						r0Once.Do(func() { close(r0Started) })
						select {
						case <-releaseR0:
						case <-ctx.Done():
							return true, ctx.Err()
						}
					} else if len(refs) == 1 && refs[0].Ref == "refs/heads/b" && refs[0].Hash == hash2 {
						r1Once.Do(func() { close(r1Started) })
						select {
						case <-releaseR1:
						case <-ctx.Done():
							return true, ctx.Err()
						}
					}
					err := base.PutRefs(ctx, srv, prj, refs)
					if err == nil {
						mu.Lock()
						for _, r := range refs {
							if r.Ref == "refs/heads/b" {
								bOrder = append(bOrder, r.Hash)
							}
						}
						mu.Unlock()
					}
					return true, err
				},
			}
			updater.setFailHeaders(true)

			d := startChaosSync(t, updater, newChaosAccessor(), 4, time.Hour, time.Hour)
			missing := objects.HashBlobBytes([]byte(fmt.Sprintf("overlap-missing-%d", iter)))

			// R0{a,b} blocks in PutRefs.
			r0Done := make(chan error, 1)
			r0Tag := d.PutRefs("srv", "prj", []entities.RefHash{
				{Ref: "refs/heads/a", Hash: hash1},
				{Ref: "refs/heads/b", Hash: hash1},
			}, func(err error) { r0Done <- err })
			<-r0Started

			// R1{b} chains behind R0.
			r1Done := make(chan error, 1)
			r1Tag := d.PutRefs("srv", "prj", []entities.RefHash{
				{Ref: "refs/heads/b", Hash: hash2},
			}, func(err error) { r1Done <- err })
			require.Eventually(t, func() bool {
				st, ok := d.State(r1Tag.String())
				return ok && st == dagsync.BlockedState
			}, 5*time.Second, time.Millisecond)

			// Seed missing into FailedLinkBuildState so R2 links before failing.
			d.PutObject(missing)
			require.Eventually(t, func() bool {
				st, ok := d.State(missing.String())
				return ok && st == dagsync.FailedLinkBuildState
			}, 5*time.Second, time.Millisecond)

			// R2{a,b} depends on BOTH R0 (for a) and R1 (for b), with a missing child.
			// Queue R3{b} behind R2 on odd iterations; on even iterations let R2 fail as the tail
			// and submit R3{b} after R2 is removed so both bridging and lastRefNode restore are tested.
			r2Err := make(chan error, 2)
			r2Tag := d.PutRefs("srv", "prj", []entities.RefHash{
				{Ref: "refs/heads/a", Hash: missing},
				{Ref: "refs/heads/b", Hash: hash3},
			}, terminalRefCallback(r2Err))
			require.Eventually(t, func() bool {
				st, ok := d.State(r2Tag.String())
				return ok && st == dagsync.BlockedState
			}, 5*time.Second, time.Millisecond)

			r3Done := make(chan error, 1)
			var r3Tag fmt.Stringer
			if iter%2 == 1 {
				r3Tag = d.PutRefs("srv", "prj", []entities.RefHash{
					{Ref: "refs/heads/b", Hash: hash4},
				}, func(err error) { r3Done <- err })
				require.Eventually(t, func() bool {
					st, ok := d.State(r3Tag.String())
					return ok && st == dagsync.BlockedState
				}, 5*time.Second, time.Millisecond)
			}

			updater.setFailHeaders(false)
			require.ErrorIs(t, <-r2Err, dagsync.ErrLinkBuildFailed)

			if iter%2 == 0 {
				r3Tag = d.PutRefs("srv", "prj", []entities.RefHash{
					{Ref: "refs/heads/b", Hash: hash4},
				}, func(err error) { r3Done <- err })
				require.Eventually(t, func() bool {
					st, ok := d.State(r3Tag.String())
					return ok && st == dagsync.BlockedState
				}, 5*time.Second, time.Millisecond)
			}

			// Also verify ref a was restored to R0 (not R1): R4{a} completes once R0 finishes
			// even while R1{b} is still held in PutRefs.
			r4Done := make(chan error, 1)
			d.PutRefs("srv", "prj", []entities.RefHash{
				{Ref: "refs/heads/a", Hash: hash5},
			}, func(err error) { r4Done <- err })

			// Release R0: R1{b} starts and blocks in PutRefs, R4{a} completes, and R3{b} MUST stay blocked behind R1.
			close(releaseR0)
			require.NoError(t, <-r0Done)
			require.Eventually(t, func() bool {
				_, exists := d.State(r0Tag.String())
				return !exists
			}, 5*time.Second, time.Millisecond)
			<-r1Started
			require.NoError(t, <-r4Done)

			st3, ok3 := d.State(r3Tag.String())
			require.True(t, ok3, "iter=%d: R3 disappeared while R1 was still running", iter)
			require.Equal(t, dagsync.BlockedState, st3, "iter=%d: R3 was not blocked behind R1", iter)
			select {
			case err := <-r3Done:
				t.Fatalf("iter=%d: R3 jumped ahead of R1 (err=%v)", iter, err)
			default:
			}

			close(releaseR1)
			require.NoError(t, <-r1Done)
			require.NoError(t, <-r3Done)

			mu.Lock()
			require.Equal(t, []entities.Hash{hash1, hash2, hash4}, bOrder, "iter=%d", iter)
			mu.Unlock()
			refs, err := base.GetRefs(ctx, "srv", "prj", []string{"refs/heads/a", "refs/heads/b"})
			require.NoError(t, err)
			require.Equal(t, []entities.Hash{hash5, hash4}, refs)
			assertSyncIsGood(t, d)
		}
	})
}
