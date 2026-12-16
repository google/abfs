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

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

type fakeInstance struct {
	clusters []string
	probeErr error
	probes   int
}

func (f *fakeInstance) Clusters(context.Context) ([]string, error) { return f.clusters, nil }

func (f *fakeInstance) ProbeConditionalWrite(context.Context) error {
	f.probes++
	return f.probeErr
}

// The checks of the instance are read for every delete.
func TestReadInstanceEvidence(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := &fakeInstance{clusters: []string{"c1"}, probeErr: status.Error(codes.FailedPrecondition, "no transactions")}
	e := readInstanceEvidence(ctx, f, writeBudget{})
	require.Equal([]string{"c1"}, e.clusters)
	require.Equal(codes.FailedPrecondition, status.Code(e.probeErr))
	require.Len(instanceBlockers(&e), 1)

	// The probe is a write of the collector: it is retried on transient
	// errors and not sent once the lease could expire.
	f.probes, f.probeErr = 0, status.Error(codes.Unavailable, "busy")
	e = readInstanceEvidence(ctx, f, writeBudget{deadline: time.Second})
	require.Equal(gc.WriteAttempts, f.probes)
	f.probes, f.probeErr = 0, nil
	expiring := &Lease{}
	expiring.expiry.Store(time.Now().Add(time.Minute).UnixNano())
	e = readInstanceEvidence(ctx, f, writeBudget{deadline: DefaultWriteDeadline, lease: expiring})
	require.Zero(f.probes)
	require.ErrorIs(e.probeErr, errLeaseExpiring)
}

// The probe of the collector's own app profile is a conditional write that
// changes nothing.
func TestInstanceChecks_ProbeConditionalWrite(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	client := newHooksTestBigtable(t)
	require.NoError(NewInstanceChecks("p", "i", client).ProbeConditionalWrite(ctx))
	row, err := client.Open(gc.ObjectsTable).ReadRow(ctx, "abfs-setup-check")
	require.NoError(err)
	require.Empty(row)
}
