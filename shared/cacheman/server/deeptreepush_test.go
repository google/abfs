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
	"context"
	"crypto/sha1"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/store/localcache"
)

// cachedTrees gives the deep tree builder of the client the trees in the cache.
type cachedTrees struct {
	entities.CASStore
	cache *localcache.LocalCache
}

func (s cachedTrees) GetTree(ctx context.Context, key entities.Hash) ([]byte, entities.TreeMeta, error) {
	return s.cache.GetTree(ctx, key)
}

func (s cachedTrees) PutObject(ctx context.Context, key entities.Hash, content []byte) error {
	return s.cache.PutObject(ctx, key, content)
}

func mapped(t *testing.T, r *checkRemote, from entities.Hash) bool {
	t.Helper()
	to, err := r.ABFSClient.MapResults(context.Background(), from)
	require.NoError(t, err)
	return len(to) > 0
}

// lineCounter counts the log lines that contain match.
type lineCounter struct {
	match string
	n     atomic.Int64
}

func (w *lineCounter) Write(p []byte) (int, error) {
	w.n.Add(int64(strings.Count(string(p), w.match)))
	return len(p), nil
}

// A client cache holds a tree and one of its files, but not its other file, and the server
// holds none of them. The client builds the deep tree of the tree from the cache and stores
// it with its map row, as a mount does when the server has no map row for the tree. The
// file the cache lacks can never be uploaded, so the upload of the deep tree must end and
// leave the upload queue drained.
func TestCacheman_UploadOfDeepTreeNamingDeletedFileEnds(t *testing.T) {
	orig := speculativePushDropAfter
	speculativePushDropAfter = 100 * time.Millisecond
	t.Cleanup(func() { speculativePushDropAfter = orig })
	ctx := context.Background()
	r := newCheckRemote()
	c := newCheckCacheman(t, r, checkOpts{period: time.Hour})
	ds := c.getSync()
	ds.FailCooldown = 10 * time.Millisecond

	deletedContent := "never read by this client, deleted on the server"
	deleted := objects.HashBlobBytes([]byte(deletedContent))
	keptContent := "read by this client before the delete"
	kept := fetchedBlob(t, c, keptContent)
	content, err := gitobjects.EncodeTree([]entities.FileEntry{
		{Name: "deleted", Mode: entities.FileModeRegular, Hash: deleted},
		{Name: "kept", Mode: entities.FileModeRegular, Hash: kept},
	})
	require.NoError(t, err)
	tree := entities.Hash(sha1.Sum(content))
	require.NoError(t, c.store.PutTree(ctx, tree, content, entities.TreeMeta{
		Sizes: []int64{int64(len(deletedContent)), int64(len(keptContent))},
	}))
	_, err = c.addFetchedObjectToIndex(tree, EntryTypeTree)
	require.NoError(t, err)

	retries := &lineCounter{match: "failed to load links node \"" + deleted.String() + "\""}
	ds.UpdateLogger(log.New(retries, "", 0))

	// As the map step of a mount does on a miss: build the deep tree from the cached trees,
	// store the request and the deep tree, then add the map row.
	deepTree, err := binding.CreateDeepTree(tree, cachedTrees{cache: c.store})
	require.NoError(t, err)
	require.NoError(t, deepTree.Encode())
	request := &objects.DeepTreeRequest{Version: objects.CurrentDeepTreeRequestVersion, Tree: tree}
	require.NoError(t, request.Encode())
	for _, obj := range []objects.Object{request, deepTree} {
		require.NoError(t, c.store.PutObject(ctx, obj.GetHash(), obj.GetEncoded()))
		c.NewObject(obj.GetHash(), protocol.TypeObject)
	}
	c.NewMap(request.Hash, deepTree.Hash, false)
	// NewMap hands the map row to the upload queue in the background.
	require.Eventually(t, func() bool {
		_, ok := ds.State(deepTree.Hash.String())
		return ok
	}, 5*time.Second, time.Millisecond)

	const bound = 5 * time.Second
	deadline := time.Now().Add(bound)
	var waitErr error
	for time.Now().Before(deadline) {
		if waitErr = ds.Wait(200 * time.Millisecond); waitErr == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if waitErr != nil {
		deepState, _ := ds.State(deepTree.Hash.String())
		fileState, _ := ds.State(deleted.String())
		t.Fatalf("upload queue not drained after %s: wait: %v; deep tree %s is %s, deleted file %s is %s "+
			"after %d failed link builds; deep tree on server: %v, map on server: %v",
			bound, waitErr, deepTree.Hash, deepState, deleted, fileState,
			retries.n.Load(), r.has(t, deepTree.Hash), mapped(t, r, request.Hash))
	}
	require.False(t, r.has(t, deleted))
}
