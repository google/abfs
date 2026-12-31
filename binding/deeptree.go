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
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/maps"
	"github.com/google/abfs/shared/deeptree"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
)

const (
	CurrentDeepTreeRequestVersion                     = objects.CurrentDeepTreeRequestVersion
	ObjectTypeDeepTreeRequest     entities.ObjectType = objects.ObjectTypeDeepTreeRequest
	DeepTreeThreshold                                 = deeptree.Threshold
)

type FileEntry = entities.FileEntry

type DeepTreeRequest = objects.DeepTreeRequest

func PutDeepTree(ctx context.Context, entries []*entities.DeepEntry, store entities.CASStore) (entities.Hash, error) {
	return deeptree.Put(ctx, entries, store)
}

func CreateDeepTree(tree entities.Hash, store entities.CASStore) (*gitobjects.DeepTreeObject, error) {
	return deeptree.Create(context.Background(), tree, store)
}

func NewDeepTreeRequest(tree entities.Hash, store entities.CASStore) *maps.MapRequest {
	input := &DeepTreeRequest{
		Version: CurrentDeepTreeRequestVersion,
		Tree:    tree,
	}

	return &maps.MapRequest{
		Input: input,
		MapFunc: func(mo maps.MapObject) (maps.MapObject, error) {
			return CreateDeepTree(tree, store)
		},
		OutputDecode: func(hash Hash, content []byte) (maps.MapObject, error) {
			deepTree := new(gitobjects.DeepTreeObject)
			if err := deepTree.Decode(hash, content); err != nil {
				return nil, err
			}
			return deepTree, nil
		},
		Store: store,
	}
}

func UnpackDeepTree(ctx context.Context, deeptree *gitobjects.DeepTreeObject, store entities.CASStore) (int64, int64, error) {
	pushersGrp, ctx := errgroup.WithContext(ctx)
	pushersGrp.SetLimit(8000)

	var deepTreeCount atomic.Int64
	var dirCount atomic.Int64
	deepTreeCount.Store(1)

	encodersGrp, ctx := errgroup.WithContext(ctx)
	encodersGrp.SetLimit(runtime.NumCPU())
	var dfs func(entries []*entities.DeepEntry) error
	tryDFS := func(entries []*entities.DeepEntry) error {
		if encodersGrp.TryGo(func() error {
			return dfs(entries)
		}) {
			return nil
		}
		return dfs(entries)
	}
	dfs = func(entries []*entities.DeepEntry) error {
		treeHash := entries[0].Hash
		treeEntries := make([]entities.FileEntry, 0)
		for i := 1; i < len(entries); i++ {
			ent := entries[i]
			treeEntries = append(treeEntries, entities.FileEntry{
				Name: ent.Name,
				Hash: ent.Hash,
				Mode: ent.Mode,
			})

			if ent.Mode == entities.FileModeDir {
				if err := tryDFS(entries[i : i+int(ent.Size)]); err != nil {
					return err
				}
				i += int(ent.Size) - 1
			}
			if ent.Mode == entities.FileModeDeepTree {
				deepTreeCount.Add(1)
				deeptree, err := FetchObject[gitobjects.DeepTreeObject](ctx, store, ent.Hash)
				if err != nil {
					return err
				}
				if err := tryDFS(deeptree.Entries); err != nil {
					return err
				}
				// The last treeEntry is a deep-tree, but we need the tree object associated with it.
				// The tree object of a deeptree is always the first entry of it and update the type
				// to a tree (instead of the deep-tree).
				lastEntry := &treeEntries[len(treeEntries)-1]
				lastEntry.Hash = deeptree.Entries[0].Hash
				lastEntry.Mode = entities.FileModeDir
			}
		}
		buf, err := gitobjects.EncodeSortedTree(treeEntries)
		if err != nil {
			return err
		}
		hash := objects.HashBytes(buf)
		if hash != treeHash {
			for _, ent := range treeEntries {
				fmt.Println(treeHash, "-->", ent.Mode, ent.Name, ent.Hash)
			}
			return fmt.Errorf("tree hash mismatch: %s != %s", hash, treeHash)
		}
		dirCount.Add(1)
		pushersGrp.Go(func() error {
			return store.PutObject(ctx, hash, buf)
		})
		return nil
	}
	if err := dfs(deeptree.Entries); err != nil {
		return 0, 0, err
	}
	if err := encodersGrp.Wait(); err != nil {
		return 0, 0, err
	}
	if err := pushersGrp.Wait(); err != nil {
		return 0, 0, err
	}
	return deepTreeCount.Load(), dirCount.Load(), nil
}

func lookupMappedDeepTree(ctx context.Context, reqHash entities.Hash, store entities.CASStore) (*gitobjects.DeepTreeObject, error) {
	hashes, err := store.MapResults(ctx, reqHash)
	if err != nil {
		return nil, fmt.Errorf("failed to find the map result for %s: %w", reqHash, err)
	}
	for _, h := range hashes {
		dt, err := FetchObject[gitobjects.DeepTreeObject](ctx, store, h)
		if err == nil {
			return dt, nil
		}
		// Map entries can point to target objects swept by local GC; treat as a miss.
		if entities.IsNotExist(err) {
			continue
		}
		return nil, fmt.Errorf("failed to load deeptree %s mapped from %s: %w", h, reqHash, err)
	}
	return nil, nil
}

// DeepTreeForTree resolves the DeepTree for tree:
//  1. Check the store's currently cached map entries.
//  2. If the store supports server-side DeepTree generation, call it directly
//     (the server checks its own map cache before generating).
//  3. Otherwise, or if the server call is unsupported or fails (except for
//     NotExist, where the server already checked its map), refresh map results
//     from remote and check again.
//  4. Fall back to generating, storing, and mapping the DeepTree locally.
func DeepTreeForTree(ctx context.Context, tree entities.Hash, store entities.CASStore) (*gitobjects.DeepTreeObject, error) {
	req, reqBytes, err := deeptree.EncodeRequest(tree)
	if err != nil {
		return nil, fmt.Errorf("cannot encode deeptree request: %w", err)
	}

	if dt, err := lookupMappedDeepTree(ctx, req.Hash, store); err != nil || dt != nil {
		return dt, err
	}

	dtGen, hasServerDeepTree := store.(entities.DeepTreeGenerator)
	refreshRemoteMap := !hasServerDeepTree
	if hasServerDeepTree {
		dtHash, err := dtGen.DeepTree(ctx, tree)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			refreshRemoteMap = !entities.IsNotExist(err)
			if !errors.Is(err, errors.ErrUnsupported) && !entities.IsNotExist(err) {
				log.Printf("failed to generate deeptree for %s, falling back to client generation: %v", tree, err)
			}
		} else if !dtHash.IsZero() {
			dt, fetchErr := FetchObject[gitobjects.DeepTreeObject](ctx, store, dtHash)
			if fetchErr == nil {
				return dt, nil
			}
			if ctx.Err() != nil {
				return nil, fetchErr
			}
			log.Printf("failed to fetch server-generated deeptree %s for %s, falling back to client generation: %v", dtHash, tree, fetchErr)
		}
	}

	if refreshRemoteMap {
		if err := store.RefreshMapResults(ctx, req.Hash); err != nil {
			return nil, fmt.Errorf("failed to refresh map result for %s: %w", req.Hash, err)
		}
		if dt, err := lookupMappedDeepTree(ctx, req.Hash, store); err != nil || dt != nil {
			return dt, err
		}
	}

	return calcAndSaveDeepTree(ctx, store, req, reqBytes)
}

func calcAndSaveDeepTree(ctx context.Context, store entities.CASStore, req *objects.DeepTreeRequest, reqBytes []byte) (*gitobjects.DeepTreeObject, error) {
	dt, err := deeptree.Create(ctx, req.Tree, store)
	if err != nil {
		return nil, err
	}
	if err := dt.Encode(); err != nil {
		return nil, fmt.Errorf("cannot encode deeptree for %s: %w", req.Hash, err)
	}
	if err := store.PutObject(ctx, dt.Hash, dt.Encoded); err != nil {
		return nil, fmt.Errorf("cannot store deeptree %s for %s: %w", dt.Hash, req.Hash, err)
	}
	if err := store.PutObject(ctx, req.Hash, reqBytes); err != nil {
		return nil, fmt.Errorf("cannot store deeptree request %s: %w", req.Hash, err)
	}
	if err := store.AddMapResult(ctx, req.Hash, dt.Hash); err != nil {
		return nil, fmt.Errorf("cannot add deeptree map %s -> %s: %w", req.Hash, dt.Hash, err)
	}
	return dt, nil
}
