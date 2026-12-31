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

package cacheman

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/instance"
)

func TestCachemanServicer_InstanceAwareServiceName(t *testing.T) {
	tests := []struct {
		instanceName string
		wantName     string
	}{
		{
			instanceName: "default",
			wantName:     "cacheman@default",
		},
		{
			instanceName: "other",
			wantName:     "cacheman@other",
		},
		{
			instanceName: "custom-kernel",
			wantName:     "cacheman@custom-kernel",
		},
	}

	for _, tc := range tests {
		t.Run(tc.instanceName, func(t *testing.T) {
			c, _ := setupTestCachemanCmd(t)
			c.Instance = &instance.Instance{
				Name: tc.instanceName,
				Config: &instance.Config{
					LogDir: t.TempDir(),
				},
				Flavor: instance.ABFSFlavor,
			}
			s := servicer{cachemanCmd: c}
			service := s.Service()
			assert.Equal(t, tc.wantName, service.Name)
		})
	}
}

func TestCachemanCmd_IncludesJournalSubcommand(t *testing.T) {
	if !SystemctlSupported() {
		t.Skip("systemctl is not supported in this environment")
	}

	r := root.NewRootCommand()
	c := NewCmd(r, nil)
	spec := c.Spec()

	var foundJournal, foundRestartInfo bool
	for _, sub := range spec.Subcommands {
		if sub.Spec().Name == "journal" {
			foundJournal = true
			assert.Contains(t, sub.Spec().Aliases, "journalctl")
			assert.True(t, sub.Spec().RawArgs)
		}
		if sub.Spec().Name == "restart-info" {
			foundRestartInfo = true
			assert.Contains(t, sub.Spec().Aliases, "restartinfo")
			assert.False(t, sub.Spec().RawArgs)
		}
	}
	require.True(t, foundJournal, "cacheman subcommands must include journal when systemctl is supported")
	require.True(t, foundRestartInfo, "cacheman subcommands must include restart-info when systemctl is supported")
}
