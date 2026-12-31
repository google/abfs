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

// Package deeptree builds deterministic DeepTree objects from Git tree objects.
package deeptree

import (
	"context"
	"fmt"
	"runtime"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
)

// Threshold is the maximum number of inline entries in a directory subtree
// before it is split into a nested sub-DeepTree object.
const Threshold = 1000

// EncodeRequest constructs and encodes the canonical DeepTreeRequest object
// for tree, populating req.Hash.
func EncodeRequest(tree entities.Hash) (*objects.DeepTreeRequest, []byte, error) {
	req := &objects.DeepTreeRequest{
		Version: objects.CurrentDeepTreeRequestVersion,
		Tree:    tree,
	}
	encoded, err := req.EncodeBytes()
	if err != nil {
		return nil, nil, err
	}
	return req, encoded, nil
}

// Put encodes entries into a DeepTreeObject and stores it in store.
func Put(ctx context.Context, entries []*entities.DeepEntry, store entities.CASStore) (entities.Hash, error) {
	deepTree := &gitobjects.DeepTreeObject{DeepTree: entities.DeepTree{Entries: entries}}
	if err := deepTree.Encode(); err != nil {
		return entities.Hash{}, err
	}
	if err := store.PutObject(ctx, deepTree.Hash, deepTree.Encoded); err != nil {
		return entities.Hash{}, err
	}
	return deepTree.Hash, nil
}

type treePromise struct {
	sync.Once
	entries []entities.FileEntry
}

type treeFetcher struct {
	lock  sync.Mutex
	store entities.CASStore
	trees map[entities.Hash]*treePromise
	sem   chan struct{}
	err   error
}

func newTreeFetcher(store entities.CASStore) *treeFetcher {
	return &treeFetcher{
		store: store,
		sem:   make(chan struct{}, runtime.NumCPU()),
		trees: make(map[entities.Hash]*treePromise),
	}
}

func (f *treeFetcher) setError(err error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.err != nil {
		return
	}
	f.err = err
}

func (f *treeFetcher) error() error {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.err
}

func (f *treeFetcher) treePromise(hash entities.Hash) *treePromise {
	f.lock.Lock()
	defer f.lock.Unlock()

	promise, exists := f.trees[hash]
	if exists {
		return promise
	}
	promise = new(treePromise)
	f.trees[hash] = promise
	return promise
}

func (f *treeFetcher) tree(ctx context.Context, hash entities.Hash) ([]entities.FileEntry, error) {
	promise := f.treePromise(hash)
	promise.Do(func() {
		if f.error() != nil {
			return
		}
		entries, err := f.handle(ctx, hash)
		if err != nil {
			f.setError(fmt.Errorf("hash: %v err: %w", hash, err))
		}
		promise.entries = entries
	})
	return promise.entries, f.error()
}

func (f *treeFetcher) fetchTree(ctx context.Context, hash entities.Hash) ([]byte, entities.TreeMeta, error) {
	select {
	case f.sem <- struct{}{}:
		defer func() { <-f.sem }()
	case <-ctx.Done():
		return nil, entities.TreeMeta{}, ctx.Err()
	}

	return f.store.GetTree(ctx, hash)
}

func (f *treeFetcher) handle(ctx context.Context, hash entities.Hash) ([]entities.FileEntry, error) {
	treeBytes, sizes, err := f.fetchTree(ctx, hash)
	if err != nil {
		return nil, err
	}

	entries, err := entities.DecodeDir(treeBytes, sizes)
	if err != nil {
		return nil, err
	}
	var group errgroup.Group
	for _, ent := range entries {
		if ent.Mode == entities.FileModeDir {
			entHash := ent.Hash
			group.Go(func() error {
				_, err := f.tree(ctx, entHash)
				return err
			})
		}
	}
	return entries, group.Wait()
}

// Create builds a DeepTreeObject for tree using store, splitting any subtree
// larger than Threshold entries into stored nested DeepTree objects.
// The returned root DeepTreeObject is not yet encoded or stored in store.
func Create(ctx context.Context, tree entities.Hash, store entities.CASStore) (*gitobjects.DeepTreeObject, error) {
	fetcher := newTreeFetcher(store)

	entries := []*entities.DeepEntry{{
		Mode: entities.FileModeDir,
		Hash: tree,
	}}

	var dfs func(treeEnt *entities.DeepEntry) error
	dfs = func(treeEnt *entities.DeepEntry) error {
		treeEntries, err := fetcher.tree(ctx, treeEnt.Hash)
		if err != nil {
			return err
		}
		treeEnt.Size++
		for _, ent := range treeEntries {
			start := len(entries)
			child := &entities.DeepEntry{
				Name: ent.Name,
				Mode: ent.Mode,
				Hash: ent.Hash,
			}
			entries = append(entries, child)
			if ent.Mode == entities.FileModeDir {
				if err := dfs(child); err != nil {
					return err
				}
				if child.Size > Threshold {
					child.Name = ""
					hash, err := Put(ctx, entries[start:], store)
					if err != nil {
						return err
					}
					entries = append(entries[:start], &entities.DeepEntry{
						Name: ent.Name,
						Mode: entities.FileModeDeepTree,
						Hash: hash,
					})
					treeEnt.Size++
				} else {
					treeEnt.Size += child.Size
				}
			} else {
				child.Size = ent.Size
				treeEnt.Size++
			}
		}
		return nil
	}
	if err := dfs(entries[0]); err != nil {
		return nil, err
	}
	return &gitobjects.DeepTreeObject{
		DeepTree: entities.DeepTree{Entries: entries},
	}, nil
}
