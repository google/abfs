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

package client

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/auth"
)

type Hash = entities.Hash

const clientVersion = "0.1.3"
const serverMinVersion = "0.1.2"

const (
	// TODO: reduce timeout values after measuring actual times
	rpcCallTimeout = 1 * time.Hour
)

// ABFSClient serves the purpose of converting from gRPC conventions to golang conventions
type ABFSClient struct {
	cm *connectionManager

	closeOnce sync.Once
}

var _ remote.RemoteProvider = (*ABFSClient)(nil)

type ABFSClientOpts struct {
	Servers []string
	// ConnsPerServer is the number of connections to open to each address in
	// Servers. Values below 1 are treated as 1.
	//
	// gRPC caps the number of concurrent RPCs on a single connection
	// (MAX_CONCURRENT_STREAMS), so throughput sensitive clients need a pool of
	// connections per server to saturate the link. In a future grpc-go, this should
	// no longer be needed because gRPC will silently create more connections
	// when MAX_CONCURRENT_STREAMS is reached.
	// See https://github.com/grpc/grpc/issues/21386
	ConnsPerServer     int
	AuthInfo           instance.AuthInfo
	SkipHealthCheck    bool
	DisableCompression bool
}

func NewABFSClient(o *ABFSClientOpts) (*ABFSClient, error) {
	if len(o.Servers) == 0 {
		return nil, errors.New("empty server list provided")
	}
	connsPerServer := o.ConnsPerServer
	if connsPerServer < 1 {
		connsPerServer = 1
	}
	tokenSource, err := auth.GenerateTokenSource(o.AuthInfo)
	if err != nil {
		return nil, err
	}
	cm, err := newConnectionManager(o.Servers, connsPerServer, tokenSource, o.AuthInfo, o.SkipHealthCheck, o.DisableCompression)
	if err != nil {
		return nil, err
	}

	c := &ABFSClient{
		cm: cm,
	}

	return c, nil
}

// Close closes the server connections. It is safe to call more than once.
func (c *ABFSClient) Close() error {
	var err error
	c.closeOnce.Do(func() { err = c.cm.close() })
	return err
}

func (c *ABFSClient) HealthCheck(ctx context.Context, service string) error {
	return c.cm.healthCheck(service)
}

// Headers implements remote.RemoteProvider.
func (c *ABFSClient) Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(entities.ZeroHash).Headers(ctx, keys)
}

// GetObject implements remote.RemoteProvider.
func (c *ABFSClient) GetObject(ctx context.Context, key remote.Hash) (remote.ContentReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)

	newReader, err := c.cm.get(key).GetObject(ctx, key)
	if err != nil {
		cancel()
		return nil, err
	}

	return remote.NewContentReaderWithCustomClose(newReader, func() error {
		defer cancel()
		return newReader.Close()
	}), nil
}

// PutObject implements remote.RemoteProvider.
func (c *ABFSClient) PutObject(ctx context.Context, key remote.Hash, reader remote.ContentReadCloser) error {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(key).PutObject(ctx, key, reader)
}

func (c *ABFSClient) AddMapResult(ctx context.Context, from, to Hash) error {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(from).AddMapResult(ctx, from, to)
}

func (c *ABFSClient) MapResults(ctx context.Context, id Hash) ([]Hash, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(id).MapResults(ctx, id)
}

// GetRefs implements remote.RemoteProvider.
func (c *ABFSClient) GetRefs(ctx context.Context, server string, project string, refs []string) ([]entities.Hash, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.getRefs().GetRefs(ctx, instance.MaybeRemoveScheme(server), project, refs)
}

// PutRefs implements remote.RemoteProvider.
func (c *ABFSClient) PutRefs(ctx context.Context, server string, project string, refs []entities.RefHash) error {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.getRefs().PutRefs(ctx, instance.MaybeRemoveScheme(server), project, refs)
}

// XchgRef implements remote.RemoteProvider.
func (c *ABFSClient) XchgRef(ctx context.Context, server string, project string, ref string, desired entities.Hash, current entities.Hash) error {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.getRefs().XchgRef(ctx, instance.MaybeRemoveScheme(server), project, ref, desired, current)
}

// XchgRefs implements remote.RemoteProvider.
func (c *ABFSClient) XchgRefs(ctx context.Context, server string, project string, refs []entities.RefXchg) error {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.getRefs().XchgRefs(ctx, instance.MaybeRemoveScheme(server), project, refs)
}

// SearchRefs implements remote.RemoteProvider.
func (c *ABFSClient) SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.getRefs().SearchRefs(ctx, instance.MaybeRemoveScheme(server), project, refPrefix, limit)
}

// SHA256 implements remote.RemoteProvider.
func (c *ABFSClient) SHA256(ctx context.Context, keys []remote.Hash) ([]entities.SHA256, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(entities.ZeroHash).SHA256(ctx, keys)
}

// DeepTree implements remote.RemoteProvider.
func (c *ABFSClient) DeepTree(ctx context.Context, tree Hash) (Hash, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(tree).DeepTree(ctx, tree)
}

func (c *ABFSClient) Mark(ctx context.Context, hash Hash, key, value string) (int64, error) {
	return 0, errors.New("not implemented")
}

// Version implements remote.RemoteProvider.
func (c *ABFSClient) Version(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(entities.ZeroHash).Version(ctx)
}

// WhoAmI implements remote.RemoteProvider.
func (c *ABFSClient) WhoAmI(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
	defer cancel()

	return c.cm.get(entities.ZeroHash).WhoAmI(ctx)
}

func (c *ABFSClient) Stat() protocol.ClientStat {
	return protocol.ClientStat{
		BytesSent:     c.cm.bytesSent.Load(),
		LastSent:      time.Unix(0, c.cm.lastSent.Load()),
		BytesReceived: c.cm.bytesReceived.Load(),
		LastReceived:  time.Unix(0, c.cm.lastReceived.Load()),
	}
}
