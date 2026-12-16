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
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
)

// newTestBucket creates a bucket on the Cloud Storage emulator named by
// STORAGE_EMULATOR_HOST_GRPC.
func newTestBucket(t *testing.T) *storage.BucketHandle {
	t.Helper()
	if os.Getenv("STORAGE_EMULATOR_HOST_GRPC") == "" {
		t.Skip("STORAGE_EMULATOR_HOST_GRPC is not set")
	}
	ctx := context.Background()
	client, err := storage.NewGRPCClient(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	b := make([]byte, 6)
	_, err = rand.Read(b)
	require.NoError(t, err)
	bucket := client.Bucket("b" + hex.EncodeToString(b))
	require.NoError(t, bucket.Create(ctx, "test-proj", nil))
	return bucket
}

// Pruning keeps the newest cycles' lists and their companions and leaves
// other objects alone. It deletes nothing once the lease could expire before
// two write deadlines and the clock skew margin have passed, as every other
// write of the collector.
func TestPruneLists(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	bucket := newTestBucket(t)
	names := []string{"abfsgc/condemned/default/9", "abfsgc/condemned/default/9.live", "abfsgc/condemned/default/10", "abfsgc/condemned/default/11", "abfsgc/condemned/default/11.live", "abfsgc/condemned/default/notes", "abfsgc/condemned/other/1"}
	for _, n := range names {
		w := bucket.Object(n).NewWriter(ctx)
		require.NoError(w.Close())
	}
	expiring := &Lease{}
	expiring.expiry.Store(time.Now().Add(2*DefaultWriteDeadline + clockSkewMargin - time.Second).UnixNano())
	removed, err := pruneLists(ctx, writeBudget{deadline: DefaultWriteDeadline, lease: expiring}, bucket, "default", 2)
	require.ErrorIs(err, errLeaseExpiring)
	require.Zero(removed)
	for _, n := range names {
		_, err := bucket.Object(n).Attrs(ctx)
		require.NoError(err, n)
	}

	removed, err = pruneLists(ctx, writeBudget{deadline: DefaultWriteDeadline, lease: farLease()}, bucket, "default", 2)
	require.NoError(err)
	require.Equal(int64(2), removed)
	for i, n := range names {
		_, err := bucket.Object(n).Attrs(ctx)
		if i < 2 {
			require.ErrorIs(err, storage.ErrObjectNotExist, n)
		} else {
			require.NoError(err, n)
		}
	}
}
