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

package repo

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestSmartSyncFlags(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	tests := []struct {
		name string
		args []string
		want *bool
	}{
		{name: "no flags", want: nil},
		{name: "smart-sync", args: []string{"--smart-sync"}, want: boolPtr(true)},
		{name: "short smart-sync", args: []string{"-s"}, want: boolPtr(true)},
		{name: "smart-sync=false", args: []string{"--smart-sync=false"}, want: boolPtr(false)},
		{name: "no-smart-sync", args: []string{"--no-smart-sync"}, want: boolPtr(false)},
		{name: "head", args: []string{"--head"}, want: boolPtr(false)},
		{name: "last wins: -s --head", args: []string{"-s", "--head"}, want: boolPtr(false)},
		{name: "last wins: --no-smart-sync -s", args: []string{"--no-smart-sync", "-s"}, want: boolPtr(true)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &syncCmd{}
			fl := pflag.NewFlagSet("test", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			require.NoError(t, fl.Parse(tc.args))
			require.Equal(t, tc.want, c.SmartSync)

			// Round trip through SmartSyncArgs.
			roundTrip := &syncCmd{}
			fl2 := pflag.NewFlagSet("test", pflag.ContinueOnError)
			roundTrip.RegisterFlags(fl2)
			require.NoError(t, fl2.Parse(SmartSyncArgs(c.SmartSync)))
			require.Equal(t, tc.want, roundTrip.SmartSync)
		})
	}
}
