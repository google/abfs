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
	"fmt"
	"net"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/grpc/server"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// startTestServer starts an in-memory ABFS server and returns its address.
// The server is stopped when the test finishes.
func startTestServer(t *testing.T) string {
	t.Helper()

	lis, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	fserver := inmemory.New()
	s, err := server.NewGRPCServer(&server.GRPCServerOpts{Server: fserver})
	if err != nil {
		_ = fserver.Close()
		t.Fatalf("failed to create grpc server: %v", err)
	}
	go func() {
		if err := s.Serve(lis); err != nil {
			t.Errorf("failed to serve the ABFS server: %v", err)
		}
	}()
	t.Cleanup(func() {
		s.GracefulStop()
		// lis is closed by the gRPC server
		if err := fserver.Close(); err != nil {
			t.Logf("failed to close the server: %v", err)
		}
	})

	return fmt.Sprintf("localhost:%d", lis.Addr().(*net.TCPAddr).Port)
}

func newTestClient(t *testing.T, connsPerServer int, servers ...string) *ABFSClient {
	t.Helper()

	c, err := NewABFSClient(&ABFSClientOpts{
		Servers:        servers,
		ConnsPerServer: connsPerServer,
		AuthInfo:       instance.CreateAuthInfo(instance.AuthTypeNone, "", "", true),
	})
	if err != nil {
		t.Fatalf("did not connect: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Logf("failed to close the client: %v", err)
		}
	})

	return c
}

func TestConnsPerServer(t *testing.T) {
	addr := startTestServer(t)

	for _, tc := range []struct {
		name           string
		connsPerServer int
		wantConns      int
	}{
		{name: "unset means a single connection", connsPerServer: 0, wantConns: 1},
		{name: "negative is clamped to a single connection", connsPerServer: -3, wantConns: 1},
		{name: "pooled", connsPerServer: 4, wantConns: 4},
		{name: "default pool size", connsPerServer: instance.DefaultCachemanRemoteConnsPerServer, wantConns: instance.DefaultCachemanRemoteConnsPerServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			c := newTestClient(t, tc.connsPerServer, addr)

			require.Len(c.cm.conns, tc.wantConns)
			require.Len(c.cm.pools, 1, "one pool per server")
			for _, pool := range c.cm.pools {
				require.Len(pool.clients, tc.wantConns)
				require.NotContains(pool.clients, nil, "every pool slot should hold a dialed client")
			}
			for i, conn := range c.cm.conns {
				require.Equal(addr, conn.Target(), "unexpected target for conn %d", i)
			}

			// The pool should still behave like a normal client.
			_, err := c.GetObject(context.Background(), entities.EmptyFileHash)
			require.NoError(err)
		})
	}
}

func TestConnsPerServer_MultipleServers(t *testing.T) {
	require := require.New(t)

	first, second := startTestServer(t), startTestServer(t)
	c := newTestClient(t, 3, first, second)

	require.Len(c.cm.conns, 6)
	require.Len(c.cm.pools, 2, "one pool per server")
	perTarget := make(map[string]int)
	for _, conn := range c.cm.conns {
		perTarget[conn.Target()]++
	}
	require.Equal(map[string]int{first: 3, second: 3}, perTarget)
}

// TestConnsPerServer_SpreadsLoad guards the reason the pool exists: requests to
// one server have to land on more than one connection, otherwise we are still
// bounded by the throughput limits of a single connection. This must hold even
// for a single hash (e.g. entities.ZeroHash, used for refs and metadata calls).
func TestConnsPerServer_SpreadsLoad(t *testing.T) {
	require := require.New(t)

	c := newTestClient(t, instance.DefaultCachemanRemoteConnsPerServer, startTestServer(t))

	used := make(map[remote.RemoteProvider]bool)
	for range 2 * instance.DefaultCachemanRemoteConnsPerServer {
		used[c.cm.get(entities.ZeroHash)] = true
	}
	require.Len(used, instance.DefaultCachemanRemoteConnsPerServer, "a single hash should rotate over the whole pool")
}

// TestConnsPerServer_DoesNotAffectSharding guards that server selection is
// independent of the pool size: the same hash must map to the same server
// whatever connsPerServer is.
func TestConnsPerServer_DoesNotAffectSharding(t *testing.T) {
	require := require.New(t)

	servers := []string{startTestServer(t), startTestServer(t), startTestServer(t)}
	single := newTestClient(t, 1, servers...)
	pooled := newTestClient(t, 8, servers...)

	// serverFor returns the address of the server that get(h) routed to.
	serverFor := func(c *ABFSClient, h Hash) string {
		p := c.cm.get(h)
		for _, pool := range c.cm.pools {
			if slices.Contains(pool.clients, p) {
				return pool.addr
			}
		}
		t.Fatalf("provider for %s not found in any pool", h)
		return ""
	}

	for i := range 256 {
		var h Hash
		h[0], h[1] = byte(i), byte(i>>8)
		require.Equal(serverFor(single, h), serverFor(pooled, h), "hash %s moved servers when connsPerServer changed", h)
	}
}
