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

package gcp

import (
	"context"
	"os"
	"sync"
	"testing"

	"cloud.google.com/go/bigtable"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// fakeChecks answers the checks of the Bigtable instance. hook runs once, at
// the next probe: after the mark of a cycle and before its delete step.
type fakeChecks struct {
	mu       sync.Mutex
	clusters []string
	probeErr error
	hook     func()
	probes   int
}

// newInterceptedClient returns a Bigtable client of the emulator whose calls
// pass through the interceptors.
func newInterceptedClient(t *testing.T, opts ...grpc.DialOption) *bigtable.Client {
	t.Helper()
	conn, err := grpc.NewClient(os.Getenv("BIGTABLE_EMULATOR_HOST"), append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	bt, err := bigtable.NewClient(context.Background(), emulatorProject, emulatorBigtable, option.WithGRPCConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { _ = bt.Close() })
	return bt
}
