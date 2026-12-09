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
	"sync"
	"time"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote"
)

const fetchTypeMap = "map"

func fetchTypeLabel(t protocol.RequestObjectType) string {
	switch t {
	case protocol.TypeBlob, protocol.TypeTree, protocol.TypeObject, protocol.TypeARI, protocol.TypeCASBlob:
		return t.String()
	default:
		return "other"
	}
}

// fetchResultLabel matches the result cacheman sends to the requester.
func fetchResultLabel(err error) string {
	switch {
	case err == nil:
		return "ok"
	case entities.IsNotExist(err):
		return "not_found"
	default:
		return "error"
	}
}

type inFlightRPCs struct {
	mu     sync.Mutex
	nextID uint64
	starts map[uint64]time.Time
}

func (r *inFlightRPCs) begin() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.starts == nil {
		r.starts = make(map[uint64]time.Time)
	}
	r.nextID++
	r.starts[r.nextID] = time.Now()
	return r.nextID
}

func (r *inFlightRPCs) end(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.starts, id)
}

func (r *inFlightRPCs) oldestAge(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var oldest time.Duration
	for _, start := range r.starts {
		oldest = max(oldest, now.Sub(start))
	}
	return oldest
}

func (c *CacheMan) oldestServerRPCAge(now time.Time) time.Duration {
	return c.serverRPCs.oldestAge(now)
}

// trackingClient keeps an object read open until its reader is closed, as the RPC does.
type trackingClient struct {
	ABFSClient
	rpcs *inFlightRPCs
}

var _ ABFSClient = (*trackingClient)(nil)

func (c *trackingClient) AddMapResult(ctx context.Context, from, to entities.Hash) error {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.AddMapResult(ctx, from, to)
}

func (c *trackingClient) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	id := c.rpcs.begin()
	reader, err := c.ABFSClient.GetObject(ctx, key)
	if err != nil || reader == nil {
		c.rpcs.end(id)
		return reader, err
	}
	// The wrapper is a plain ContentReader, so a bundled reader loses that type here; the
	// gRPC client returns plain ContentReaders.
	return remote.NewContentReaderWithCustomClose(reader, func() error {
		defer c.rpcs.end(id)
		return reader.Close()
	}), nil
}

func (c *trackingClient) GetRefs(ctx context.Context, server string, project string, refs []string) ([]entities.Hash, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.GetRefs(ctx, server, project, refs)
}

func (c *trackingClient) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.Headers(ctx, keys)
}

func (c *trackingClient) SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.SHA256(ctx, keys)
}

func (c *trackingClient) MapResults(ctx context.Context, id entities.Hash) ([]entities.Hash, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.MapResults(ctx, id)
}

func (c *trackingClient) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.PutObject(ctx, key, reader)
}

func (c *trackingClient) PutRefs(ctx context.Context, server string, project string, refs []entities.RefHash) error {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.PutRefs(ctx, server, project, refs)
}

func (c *trackingClient) SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.SearchRefs(ctx, server, project, refPrefix, limit)
}

func (c *trackingClient) Mark(ctx context.Context, hash entities.Hash, key, value string) (int64, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.Mark(ctx, hash, key, value)
}

func (c *trackingClient) Version(ctx context.Context) (string, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.Version(ctx)
}

func (c *trackingClient) WhoAmI(ctx context.Context) (string, error) {
	defer c.rpcs.end(c.rpcs.begin())
	return c.ABFSClient.WhoAmI(ctx)
}

// trackServerRPCs wraps every client: the exporter is chosen once at start, so a gate on
// the live config could leave the RPC age at 0.
func (c *CacheMan) trackServerRPCs(cli ABFSClient) ABFSClient {
	return &trackingClient{ABFSClient: cli, rpcs: &c.serverRPCs}
}

func unwrapABFSClient(client ABFSClient) ABFSClient {
	if t, ok := client.(*trackingClient); ok {
		return t.ABFSClient
	}
	return client
}
