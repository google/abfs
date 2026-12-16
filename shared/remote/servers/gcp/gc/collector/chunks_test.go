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
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
)

// laterBy moves the wall clock d ahead for the rest of the test.
func laterBy(t *testing.T, d time.Duration) {
	orig := wallNow
	wallNow = func() time.Time { return orig().Add(d) }
	t.Cleanup(func() { wallNow = orig })
}

// leaseAt is a lease that does not expire within an hour of the wall clock.
func leaseAt() *Lease {
	l := &Lease{Epoch: 3}
	l.expiry.Store(wallNow().Add(time.Hour).UnixNano())
	return l
}

// The retention of a delete record counts from its flag, when its chunks
// were deleted, not from its write: a record whose chunk step ran days late
// stays the undo window after it.
func TestPruneRecords_RetentionCountsFromTheFlag(t *testing.T) {
	require := require.New(t)
	now := time.Now()
	oldest := now.Add(-undoWindow)
	old := now.Add(-undoWindow - 24*time.Hour)
	flagged := map[string]string{chunksDoneMetadata: "9"}
	for _, tt := range []struct {
		name  string
		attrs storage.ObjectAttrs
		want  bool
	}{
		{"flagged now", storage.ObjectAttrs{Created: old, Updated: now, Metadata: flagged}, false},
		{"flagged long ago", storage.ObjectAttrs{Created: old, Updated: old, Metadata: flagged}, true},
		{"unflagged", storage.ObjectAttrs{Created: old, Updated: old}, false},
	} {
		require.Equal(tt.want, flaggedBefore(&tt.attrs, oldest), tt.name)
	}

	// The flag write moves the update time of the record.
	ctx := context.Background()
	bucket := newTestBucket(t)
	obj := bucket.Object("abfsgc/deleted/default/3/0-0-0")
	require.NoError(obj.NewWriter(ctx).Close())
	time.Sleep(10 * time.Millisecond)
	attrs, err := obj.Update(ctx, storage.ObjectAttrsToUpdate{Metadata: flagged})
	require.NoError(err)
	require.True(attrs.Updated.After(attrs.Created), "updated %s, created %s", attrs.Updated, attrs.Created)
}
