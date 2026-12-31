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

package depot

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/bttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func setupTestBigtableDepot(t *testing.T, maxBytes int64) Depot {
	t.Helper()
	srv, err := bttest.NewServer("localhost:0")
	require.NoError(t, err)
	t.Cleanup(srv.Close)

	ctx := context.Background()
	conn, err := grpc.NewClient(srv.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	adminClient, err := bigtable.NewAdminClient(ctx, "proj", "inst", option.WithGRPCConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminClient.Close() })

	err = adminClient.CreateTable(ctx, "chunks")
	require.NoError(t, err)
	err = adminClient.CreateColumnFamily(ctx, "chunks", "data")
	require.NoError(t, err)

	client, err := bigtable.NewClient(ctx, "proj", "inst", option.WithGRPCConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	return NewBigtableDepot("bigtable", maxBytes, client, "chunks")
}

func TestBigtableDepotUniqueChunkIDsAndSafeRemove(t *testing.T) {
	ctx := context.Background()
	d := setupTestBigtableDepot(t, 1024*1024)
	tiered := NewTieredDepot([]Depot{d})

	payload := "identical payload content for testing unique chunk IDs"
	objHash := fmt.Sprintf("%x", sha1.Sum([]byte(payload)))

	namePrefix1 := objHash + "-uuid-1"
	chunks1, err := tiered.StoreChunks(ctx, namePrefix1, strings.NewReader(payload))
	require.NoError(t, err)
	require.Len(t, chunks1, 1)
	assert.Equal(t, namePrefix1+"-0", chunks1[0].ID)

	namePrefix2 := objHash + "-uuid-2"
	chunks2, err := tiered.StoreChunks(ctx, namePrefix2, strings.NewReader(payload))
	require.NoError(t, err)
	require.Len(t, chunks2, 1)
	assert.Equal(t, namePrefix2+"-0", chunks2[0].ID)

	// Storing identical content must generate distinct chunk IDs.
	assert.NotEqual(t, chunks1[0].ID, chunks2[0].ID)

	// Removing chunk1 must not affect chunk2.
	require.NoError(t, d.Remove(ctx, chunks1[0]))

	_, err = d.Load(ctx, chunks1[0])
	assert.ErrorIs(t, err, ErrNotFound)

	r, err := d.Load(ctx, chunks2[0])
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	loaded, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, payload, string(loaded))
}

func TestStoreValidatedSkipsBigtableWriteOnRejection(t *testing.T) {
	ctx := context.Background()
	btDepot := setupTestBigtableDepot(t, 1024*1024)
	overflowDepot := NewMemoryDepot("overflow", 10*1024*1024)
	tiered := NewTieredDepot([]Depot{
		NewInlineDepot("inline", 32*1024, true),
		btDepot,
		overflowDepot,
	})

	sentinel := errors.New("validation rejected")

	// 1. <= 32 KiB (inline tier): beforeWrite rejects before returning chunk.
	var calls int
	_, err := tiered.StoreValidated(ctx, "inline-reject", strings.NewReader("small"), func(context.Context) error {
		calls++
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, 1, calls)

	// 2. 32 KiB .. < 1 MiB (Bigtable tier): beforeWrite rejects BEFORE btTable.Apply.
	calls = 0
	mediumPayload := bytes.Repeat([]byte("a"), 64*1024)
	_, err = tiered.StoreValidated(ctx, "bt-reject", bytes.NewReader(mediumPayload), func(context.Context) error {
		calls++
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, 1, calls)

	// Verify Bigtable has no chunk row for the rejected write.
	_, err = btDepot.Load(ctx, Chunk{Depot: "bigtable", ID: "bt-reject-0", Size: int64(len(mediumPayload))})
	assert.ErrorIs(t, err, ErrNotFound)

	// 3. Same payload with passing beforeWrite persists cleanly in Bigtable.
	calls = 0
	desc, err := tiered.StoreValidated(ctx, "bt-accept", bytes.NewReader(mediumPayload), func(context.Context) error {
		calls++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	rc, err := tiered.Load(ctx, desc)
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, mediumPayload, got)

	// 4. >= 1 MiB (multi-chunk): beforeWrite is NOT called during chunk 0 so
	// large objects stream directly without extra buffering.
	calls = 0
	largePayload := bytes.Repeat([]byte("b"), 1024*1024+4096)
	desc, err = tiered.StoreValidated(ctx, "bt-large", bytes.NewReader(largePayload), func(context.Context) error {
		calls++
		return sentinel
	})
	require.NoError(t, err)
	assert.Equal(t, 0, calls, "multi-chunk objects must not block on beforeWrite")
	rc, err = tiered.Load(ctx, desc)
	require.NoError(t, err)
	got, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, largePayload, got)
}
