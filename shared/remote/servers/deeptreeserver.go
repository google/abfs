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

package servers

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/google/abfs/shared/deeptree"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
)

const (
	// DefaultDeepTreeConcurrency caps how many distinct root DeepTree
	// generations run concurrently on a server instance.
	DefaultDeepTreeConcurrency = 4
	defaultDeepTreeTimeout     = 10 * time.Minute
)

// DeepTreeServer wraps any remote.RemoteCloser to serve on-demand DeepTree
// generation: if a map result already exists for the tree's DeepTreeRequest it
// returns it directly; otherwise it builds the DeepTree in-process, stores the
// DeepTree (plus any threshold-split sub-DeepTrees), DeepTreeRequest, and map
// entry on the underlying backend, and returns the resulting DeepTree hash.
//
// Concurrent requests for the same tree are deduplicated with singleflight, and
// distinct concurrent generations are bounded by a semaphore.
type DeepTreeServer struct {
	remote.RemoteCloser
	baseCtx    context.Context
	cancel     context.CancelFunc
	store      *remote.RemoteStore
	sem        chan struct{}
	genTimeout time.Duration
	sf         singleflight.Group
}

var _ remote.RemoteCloser = (*DeepTreeServer)(nil)

// NewDeepTreeServer wraps server with on-demand DeepTree generation.
// If baseCtx is nil, context.Background() is used. If maxConcurrency <= 0,
// DefaultDeepTreeConcurrency is used.
func NewDeepTreeServer(baseCtx context.Context, server remote.RemoteCloser, maxConcurrency int) *DeepTreeServer {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if maxConcurrency <= 0 {
		maxConcurrency = DefaultDeepTreeConcurrency
	}
	ctx, cancel := context.WithCancel(baseCtx)
	return &DeepTreeServer{
		RemoteCloser: server,
		baseCtx:      ctx,
		cancel:       cancel,
		store:        remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: server})),
		sem:          make(chan struct{}, maxConcurrency),
		genTimeout:   defaultDeepTreeTimeout,
	}
}

// DeepTree returns an existing mapped DeepTree hash for tree, or generates and
// stores one on the underlying backend.
func (s *DeepTreeServer) DeepTree(ctx context.Context, tree remote.Hash) (remote.Hash, error) {
	if tree.IsZero() {
		return entities.ZeroHash, entities.NotExistErrf("tree %s not found", tree)
	}

	req, reqBytes, err := deeptree.EncodeRequest(tree)
	if err != nil {
		return entities.ZeroHash, err
	}

	// Fast path: already mapped.
	results, err := s.MapResults(ctx, req.Hash)
	if err != nil {
		return entities.ZeroHash, err
	}
	if len(results) > 0 {
		return results[0], nil
	}

	// Deduplicate concurrent requests for the same tree across clients.
	// Generation uses s.baseCtx (without client gRPC metadata or client
	// cancellation) so one caller disconnecting cannot abort other waiters
	// and backend GetObject calls never return EncodingLinks.
	ch := s.sf.DoChan(req.Hash.String(), func() (any, error) {
		genCtx, cancel := context.WithTimeout(s.baseCtx, s.genTimeout)
		defer cancel()

		select {
		case s.sem <- struct{}{}:
			defer func() { <-s.sem }()
		case <-genCtx.Done():
			return entities.ZeroHash, genCtx.Err()
		}

		// Re-check map after acquiring slot in case another replica or a
		// previous flight just completed.
		results, err := s.MapResults(genCtx, req.Hash)
		if err != nil {
			return entities.ZeroHash, err
		}
		if len(results) > 0 {
			return results[0], nil
		}

		hdrs, err := s.Headers(genCtx, []remote.Hash{tree})
		if err != nil {
			return entities.ZeroHash, err
		}
		if len(hdrs) == 0 || hdrs[0].IsEmpty() {
			return entities.ZeroHash, entities.NotExistErrf("tree %s not found", tree)
		}
		if hdrs[0].Type != gitobjects.ObjectTypeDir {
			return entities.ZeroHash, fmt.Errorf("%w: object %s has type %q, expected %q",
				remote.ErrInvalidArgument, tree, hdrs[0].Type, gitobjects.ObjectTypeDir)
		}

		dt, err := deeptree.Create(genCtx, tree, s.store)
		if err != nil {
			return entities.ZeroHash, err
		}
		if err := dt.Encode(); err != nil {
			return entities.ZeroHash, err
		}
		if err := s.store.PutObject(genCtx, dt.Hash, dt.Encoded); err != nil {
			return entities.ZeroHash, err
		}
		if err := s.store.PutObject(genCtx, req.Hash, reqBytes); err != nil {
			return entities.ZeroHash, err
		}
		if err := s.AddMapResult(genCtx, req.Hash, dt.Hash); err != nil {
			return entities.ZeroHash, err
		}
		return dt.Hash, nil
	})

	select {
	case <-ctx.Done():
		return entities.ZeroHash, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return entities.ZeroHash, res.Err
		}
		return res.Val.(entities.Hash), nil
	}
}

// Close cancels any in-flight DeepTree generations and closes the wrapped server.
func (s *DeepTreeServer) Close() error {
	s.cancel()
	return s.RemoteCloser.Close()
}
