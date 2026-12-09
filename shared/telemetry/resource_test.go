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

package telemetry

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

func resourceValue(t *testing.T, res *resource.Resource, key attribute.Key) string {
	v, ok := res.Set().Value(key)
	require.True(t, ok, "%s not set", key)
	return v.AsString()
}

func TestNewResource_ServiceName(t *testing.T) {
	clearOTelEnv(t)
	tests := []struct {
		role Role
		want string
	}{
		{role: RoleCommand, want: "abfs"},
		{role: RoleServer, want: "abfs-server"},
		{role: RoleGitPusher, want: "abfs-git-pusher"},
		{role: RoleCacheman, want: "abfs-cacheman"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			res, err := newResource(context.Background(), Config{Role: tt.role})
			require.NoError(t, err, "error from newResource")
			require.Equal(t, tt.want, resourceValue(t, res, "service.name"))
		})
	}
}

func TestNewResource_Attributes(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	host, err := os.Hostname()
	require.NoError(err, "error reading the host name")

	res, err := newResource(context.Background(), Config{
		Role:       RoleCacheman,
		Daemon:     true,
		Instance:   "default",
		Attributes: []attribute.KeyValue{attribute.String("abfs.username", "hash")},
	})
	require.NoError(err, "error from newResource")
	require.Equal(host+"/default", resourceValue(t, res, "service.instance.id"))
	require.Equal("hash", resourceValue(t, res, "abfs.username"))
	require.Equal("go", resourceValue(t, res, "telemetry.sdk.language"))
}

func TestNewResource_EnvironmentWins(t *testing.T) {
	clearOTelEnv(t)
	require := require.New(t)
	t.Setenv("OTEL_SERVICE_NAME", "cacheman-eu")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=builder-7,abfs.username=other,deployment.environment.name=ci")

	res, err := newResource(context.Background(), Config{
		Role:       RoleCacheman,
		Instance:   "default",
		Attributes: []attribute.KeyValue{attribute.String("abfs.username", "hash")},
	})
	require.NoError(err, "error from newResource")
	require.Equal("cacheman-eu", resourceValue(t, res, "service.name"))
	require.Equal("builder-7", resourceValue(t, res, "service.instance.id"))
	require.Equal("other", resourceValue(t, res, "abfs.username"))
	require.Equal("ci", resourceValue(t, res, "deployment.environment.name"))
}

func TestInstanceID_Daemon(t *testing.T) {
	require.Equal(t, "build-1/default", instanceID(Config{Daemon: true, Instance: "default"}, "build-1"))
	require.Equal(t, "build-1", instanceID(Config{Daemon: true}, "build-1"))
}

// Two short commands of one instance on one host must not write to the same
// cumulative series.
func TestInstanceID_CommandIsUniquePerProcess(t *testing.T) {
	require := require.New(t)
	cfg := Config{Instance: "default"}
	first := instanceID(cfg, "build-1")
	id, err := uuid.Parse(first)
	require.NoError(err, "instance id %q is not a UUID", first)
	require.Equal(uuid.Version(4), id.Version())
	require.NotEqual(first, instanceID(cfg, "build-1"))
}
