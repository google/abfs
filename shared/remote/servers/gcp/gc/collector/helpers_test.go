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

package collector

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"testing"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/bttest"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// newTestBigtable starts an in-process Bigtable with the tables objects and abfsgc
// and returns a client for it.
func newTestBigtable(t *testing.T) *bigtable.Client {
	t.Helper()
	ctx := context.Background()
	srv, err := bttest.NewServer("localhost:0")
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	conn, err := grpc.NewClient(srv.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	adm, err := bigtable.NewAdminClient(ctx, "test-proj", "test-bt", option.WithGRPCConn(conn))
	require.NoError(t, err)
	require.NoError(t, adm.CreateTable(ctx, "objects"))
	for _, f := range []string{"meta", "data", gc.ObjectsFamily} {
		require.NoError(t, adm.CreateColumnFamily(ctx, "objects", f))
	}
	require.NoError(t, adm.CreateTable(ctx, gc.TableName))
	require.NoError(t, adm.CreateColumnFamily(ctx, gc.TableName, gc.EdgesFamily))
	require.NoError(t, adm.CreateColumnFamily(ctx, gc.TableName, gc.TouchFamily))

	client, err := bigtable.NewClient(ctx, "test-proj", "test-bt", option.WithGRPCConn(conn))
	require.NoError(t, err)
	return client
}

func readGCRow(t *testing.T, client *bigtable.Client, key Hash) *gc.Row {
	t.Helper()
	row, err := client.Open(gc.TableName).ReadRow(context.Background(), key.String(), bigtable.RowFilter(bigtable.LatestNFilter(1)))
	require.NoError(t, err)
	if len(row) == 0 {
		return nil
	}
	r, err := gc.ParseRow(row)
	require.NoError(t, err)
	return r
}

// newHooksTestBigtable starts an in-process Bigtable with the tables objects,
// maps and abfsgc and returns a client for it that dials with opts.
func newHooksTestBigtable(t *testing.T, opts ...grpc.DialOption) *bigtable.Client {
	t.Helper()
	ctx := context.Background()
	srv, err := bttest.NewServer("localhost:0")
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	conn, err := grpc.NewClient(srv.Addr, append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	adm, err := bigtable.NewAdminClient(ctx, "test-proj", "test-bt", option.WithGRPCConn(conn))
	require.NoError(t, err)
	tables := map[string][]string{
		gc.ObjectsTable:  {"meta", "data", gc.ObjectsFamily},
		gc.MapsTableName: {gc.MapsFamily},
		gc.TableName:     {gc.EdgesFamily, gc.TouchFamily},
		"chunks":         {"data"},
	}
	for table, families := range tables {
		require.NoError(t, adm.CreateTable(ctx, table))
		for _, f := range families {
			require.NoError(t, adm.CreateColumnFamily(ctx, table, f))
		}
	}
	client, err := bigtable.NewClient(ctx, "test-proj", "test-bt", option.WithGRPCConn(conn))
	require.NoError(t, err)
	return client
}

func testHashes(n int) []Hash {
	hashes := make([]Hash, n)
	for i := range hashes {
		hashes[i] = Hash(sha1.Sum(fmt.Appendf(nil, "%d", i)))
	}
	return hashes
}

func condemnedOf(t *testing.T, client *bigtable.Client, key Hash) []byte {
	t.Helper()
	r, err := client.Open(gc.ObjectsTable).ReadRow(context.Background(), key.String(), bigtable.RowFilter(bigtable.LatestNFilter(1)))
	require.NoError(t, err)
	for _, item := range r[gc.ObjectsFamily] {
		if item.Column == gc.ObjectsFamily+":"+gc.CondemnedColumn {
			return item.Value
		}
	}
	return nil
}

func versionBytes(v int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(v))
}
