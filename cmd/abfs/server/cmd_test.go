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
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/root"
)

func TestSubcommands_GetServerHandler(t *testing.T) {
	h := otelgrpc.NewServerHandler()
	for _, sub := range NewCmd(&root.RootCmd{}).subcommands() {
		t.Run(sub.Spec().Name, func(t *testing.T) {
			require := require.New(t)
			require.NoError(cmd.SetEmbedded(sub, func() (*cmd.TelemetryProvider, error) {
				return &cmd.TelemetryProvider{ServerHandler: h}, nil
			}))
			switch s := sub.(type) {
			case *inMemoryCmd:
				require.Equal(h, s.ServerHandler)
			case *fileBasedCmd:
				require.Equal(h, s.ServerHandler)
			default:
				t.Fatalf("unexpected subcommand %T", sub)
			}
		})
	}
}
