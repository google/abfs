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

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"

	"github.com/google/abfs/shared/instance"
)

func newLocalOnlyInstance(t *testing.T) *instance.Instance {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "cache")
	logDir := filepath.Join(tempDir, "log")
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0755))
	require.NoError(t, os.MkdirAll(logDir, 0755))
	trueVal := true
	inst := instance.NewInstance("default", tempDir, tempDir, "abfs", &instance.ConfigOptional{
		CacheDir:  &cacheDir,
		LogDir:    &logDir,
		LocalOnly: &trueVal,
	}, instance.DefaultFlavor)
	t.Cleanup(func() { require.NoError(t, inst.Close()) })
	return inst
}

func TestNew_UnsupportedOption(t *testing.T) {
	_, err := New(newLocalOnlyInstance(t), nil, "debug")
	require.ErrorContains(t, err, "unsupported option string")
}

func TestNew_ClientHandlerOpt(t *testing.T) {
	h := otelgrpc.NewClientHandler()
	c, err := New(newLocalOnlyInstance(t), nil, ClientHandlerOpt(h))
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Stop()) }()
	require.Equal(t, h, c.clientHandler, "the ABFS client gets the handler")
}
