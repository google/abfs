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
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	"github.com/google/abfs/third_party/rendezvous"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
	"github.com/google/abfs/shared/remote/servers/auth"
)

// tlsHelpText is appended to the error when a direct connection fails because the server
// expects TLS.
var tlsHelpText = `
The server may have TLS handshaking enabled. Please do the following:
1. Set auth-type to 'gcpuser' or 'gcpsa': 'abfs --auth-type gcpuser config -w'
2. If the server uses a private CA, set root-ca-file to its root certificate
`

// retryPolicy allows gRPC to transparently retry on transient errors
const retryPolicy = `{
  "methodConfig": [{
    "name": [{}],
    "retryPolicy": {
      "maxAttempts": 5,
      "initialBackoff": "0.5s",
      "maxBackoff": "5s",
      "backoffMultiplier": 2,
      "retryableStatusCodes": ["UNAVAILABLE", "UNKNOWN"]
    }
  }]
}`

// serverPool holds the pooled connections to a single server address.
// Requests are spread over the pool round-robin.
type serverPool struct {
	addr    string
	clients []remote.RemoteProvider
	next    atomic.Uint64
}

func (p *serverPool) pick() remote.RemoteProvider {
	return p.clients[(p.next.Add(1)-1)%uint64(len(p.clients))]
}

// connectionManager handles compression via remote.CompressingProvider.
//
// Requests are routed in two independent steps: rendezvous hashing picks the
// server (one hasher entry per server), then round-robin picks a connection
// from that server's pool.
type connectionManager struct {
	// pools is keyed by hasher entry; there is one pool per server.
	pools map[string]*serverPool
	// conns is a flat list of every connection, used for close and health checks.
	conns []*grpc.ClientConn

	hasher *rendezvous.Hasher

	bytesSent     atomic.Int64
	lastSent      atomic.Int64
	bytesReceived atomic.Int64
	lastReceived  atomic.Int64

	tokenSource        auth.TokenSource
	authInfo           instance.AuthInfo
	skipHealthCheck    bool
	disableCompression bool
}

var _ abfsgrpc.BytesStatHandler = (*connectionManager)(nil)

func (cm *connectionManager) AddBytesSent(n int64) {
	cm.bytesSent.Add(n)
	cm.lastSent.Store(time.Now().UnixNano())
}

func (cm *connectionManager) AddBytesReceived(n int64) {
	cm.bytesReceived.Add(n)
	cm.lastReceived.Store(time.Now().UnixNano())
}

func newConnectionManager(servers []string, connsPerServer int, tokenSource auth.TokenSource, authInfo instance.AuthInfo, skipHealthCheck, disableCompression bool) (*connectionManager, error) {
	connsPerServer = max(connsPerServer, 1)
	cm := &connectionManager{
		pools:              make(map[string]*serverPool, len(servers)),
		conns:              make([]*grpc.ClientConn, len(servers)*connsPerServer),
		hasher:             rendezvous.New(),
		tokenSource:        tokenSource,
		authInfo:           authInfo,
		skipHealthCheck:    skipHealthCheck,
		disableCompression: disableCompression,
	}

	if err := cm.dial(servers, connsPerServer); err != nil {
		if err := cm.close(); err != nil {
			log.Printf("Failed to close connection manager: %v", err)
		}
		return nil, err
	}

	return cm, nil
}

// dial opens connsPerServer connections to every address in servers. Multiple
// connections to the same address are a workaround for gRPC's
// MAX_CONCURRENT_STREAMS limit; see ABFSClientOpts.ConnsPerServer.
func (cm *connectionManager) dial(servers []string, connsPerServer int) error {
	var g errgroup.Group
	var mu sync.Mutex
	for si, server := range servers {
		// TODO: need to use a consistent value here like full VM name instead of this index-based value
		key := fmt.Sprintf("worker-%d", si)
		pool := &serverPool{addr: server, clients: make([]remote.RemoteProvider, connsPerServer)}
		cm.pools[key] = pool
		cm.hasher.Add(key)

		for ci := range connsPerServer {
			// dialing in parallel because the connections wait for healthy before returning
			g.Go(func() error {
				conn, err := abfsgrpc.GrpcDialHealthy(&abfsgrpc.GrpcDialOpts{
					ServiceName:      pb.ABFS_ServiceDesc.ServiceName,
					Address:          server,
					BytesStatHandler: cm,
					ClientVersion:    clientVersion,
					ServerMinVersion: serverMinVersion,
					AuthType:         cm.authInfo.Type,
					TokenSource:      cm.tokenSource,
					RootCAFile:       cm.authInfo.RootCAFile,
					RetryPolicy:      retryPolicy,
					DisableTLS:       cm.authInfo.DisableTLS,
					SkipHealthCheck:  cm.skipHealthCheck,
				})
				if err != nil {
					helpText := ""
					if strings.Contains(err.Error(), "error reading server preface: EOF") {
						helpText = tlsHelpText
					}
					return fmt.Errorf("error making a direct connection to address %q: %w%s", server, err, helpText)
				}

				var provider remote.RemoteProvider = abfsgrpc.NewPBClient(pb.NewABFSClient(conn))
				if !cm.disableCompression {
					provider = remote.NewCompressingProvider(provider)
				}
				mu.Lock()
				cm.conns[si*connsPerServer+ci] = conn
				pool.clients[ci] = provider
				mu.Unlock()
				return nil
			})
		}
	}

	return g.Wait()
}

func (cm *connectionManager) getRefs() remote.RemoteProvider {
	// FIXME all refs data need to go to single server, we need to designate one
	return cm.get(entities.ZeroHash)
}

func (cm *connectionManager) get(h Hash) remote.RemoteProvider {
	// using 4 characters of hash because that's the git minimum according to
	// https://git-scm.com/book/en/v2/Git-Tools-Revision-Selection#_short_sha_1
	// in the future we might add support for abbreviated hash retrieval
	return cm.pools[cm.hasher.Get(hashStr(h))].pick()
}

func (cm *connectionManager) close() error {
	errs := make([]error, len(cm.conns))
	for i, conn := range cm.conns {
		if conn != nil {
			errs[i] = conn.Close()
		}
	}

	return errors.Join(errs...)
}

func (cm *connectionManager) healthCheck(service string) error {
	var g errgroup.Group
	for _, conn := range cm.conns {
		g.Go(func() error { return abfsgrpc.HealthCheck(conn, service) })
	}
	return g.Wait()
}

func hashStr(h Hash) string {
	return h.String()[:4]
}
