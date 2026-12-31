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

package ws

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
)

func TestPrintLongInitialSync(t *testing.T) {
	require := require.New(t)
	status := binding.WorkspaceStatus{Name: "ws1", Path: "/mnt/ws1"}

	var out bytes.Buffer
	(&wsCmd{}).printLong(&out, status)
	require.Regexp(`Mounts: +\(initial sync pending\)`, out.String())
	require.Regexp(`Last Update: +\(initial sync pending\)`, out.String())
	require.Regexp(`Snapshot Hash: +\(initial sync pending\)`, out.String())

	status.LastUpdate = time.Now()
	status.LastSnapshot = entities.EmptyDirHash
	status.Mounts = []binding.WSMount{{Host: "host", Path: "/mnt/ws1"}}
	out.Reset()
	(&wsCmd{}).printLong(&out, status)
	require.NotContains(out.String(), "pending")
	require.Regexp(`Mounts: +1 \(host:/mnt/ws1\)`, out.String())
	require.Contains(out.String(), entities.EmptyDirHash.String())
}
