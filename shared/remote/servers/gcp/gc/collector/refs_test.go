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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestClassifyRef(t *testing.T) {
	tests := []struct {
		project, ref string
		want         RefClass
	}{
		{"platform/a", "refs/heads/main", RefSource},
		{"platform/a", "HEAD", RefSource},
		{"platform/a", "abfs/project-status", RefProjectStatus},
		{"platform/a", "abfs/pushed-packs", RefPushedPacks},
		{entities.ABFSMetaProject, "config", RefConfig},
		{entities.ABFSMetaProject, "acl", RefACL},
		{entities.ABFSMetaProject, "refs/abfs/ws/user/u/ws", RefWorkspace},
		{entities.ABFSMetaProject, "refs/abfs/snapshot/user/u/0123456789abcdef0123456789abcdef01234567", RefSnapshot},
		{entities.ABFSMetaProject, "refs/abfs/mount/user/u/1", RefMount},
		{entities.ABFSMetaProject, "refs/abfs/unmount/user/u/1", RefUnmount},
		{entities.ABFSMetaProject, "refs/abfs/build/user/u/b", RefBuild},
		{entities.ABFSMetaProject, "refs/abfs/build-start/user/u/b", RefBuildStart},
		{entities.ABFSMetaProject, "refs/abfs/other/x", RefOtherMeta},
		{entities.ABFSMetaProject, "refs/heads/main", RefSource},
		// Only the project abfs-meta holds the client refs.
		{"platform/a", "refs/abfs/mount/user/u/1", RefSource},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, classifyRef(tt.project, tt.ref), "%s %s", tt.project, tt.ref)
	}
}

func TestRefRetention(t *testing.T) {
	o := DefaultDryRunOpts()
	now := time.Now()
	tests := []struct {
		class   RefClass
		age     time.Duration
		expired bool
	}{
		{RefSource, 10000 * time.Hour, false},
		{RefWorkspace, 10000 * time.Hour, false},
		{RefMount, 335 * time.Hour, false},
		{RefMount, 337 * time.Hour, true},
		{RefBuild, 719 * time.Hour, false},
		{RefBuildStart, 721 * time.Hour, true},
		{RefUnmount, time.Hour, false},
		{RefUnmount, 721 * time.Hour, true},
		{RefSnapshot, 719 * time.Hour, false},
		{RefSnapshot, 721 * time.Hour, true},
	}
	for _, tt := range tests {
		require.Equal(t, tt.expired, o.refRetention(tt.class, now.Add(-tt.age), now), "%s %s", tt.class, tt.age)
	}
}
