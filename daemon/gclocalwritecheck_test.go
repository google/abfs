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

package daemon

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/instance"
)

type fakeFeatures struct {
	features []string
	err      error
	calls    int
}

func (f *fakeFeatures) Features() ([]string, error) {
	f.calls++
	return f.features, f.err
}

func TestGCLocalWriteCheck(t *testing.T) {
	require := require.New(t)

	check := []string{protocol.FeatureGCLocalWriteCheck}
	tests := []struct {
		name        string
		gcKeepAlive bool
		cacheman    *fakeFeatures
		want        bool
		wantCalls   int
	}{
		// A mount without gc-keepalive sends cacheman nothing extra.
		{"keep-alive off", false, &fakeFeatures{features: check}, false, 0},
		{"cacheman checks", true, &fakeFeatures{features: check}, true, 1},
		// An older cacheman, or one whose own config has gc-keepalive off.
		{"cacheman without the check", true, &fakeFeatures{}, false, 1},
		{"cacheman unreachable", true, &fakeFeatures{err: errors.New("no cacheman")}, false, 1},
	}
	for _, tt := range tests {
		config := &instance.Config{GCKeepAlive: tt.gcKeepAlive}
		require.Equal(tt.want, GCLocalWriteCheck(config, tt.cacheman), tt.name)
		require.Equal(tt.wantCalls, tt.cacheman.calls, tt.name)
	}
}
