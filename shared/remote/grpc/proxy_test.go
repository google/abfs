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

package grpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type stubConnManager struct {
	conn *grpc.ClientConn
}

func (s stubConnManager) Select() (*grpc.ClientConn, error) {
	return s.conn, nil
}

func TestProxyDirector_StripsHeaders(t *testing.T) {
	old := proxyStrippedHeaders
	t.Cleanup(func() { proxyStrippedHeaders = old })
	proxyStrippedHeaders = []string{"x-test-credential"}

	director := ProxyDirector("abfs.ABFS", map[string]ConnectionManager{
		"ares.ARES": stubConnManager{},
	})

	inMD := metadata.Pairs(
		"client-version", "0.1.2",
		"x-test-credential", "secret",
		"x-custom-header", "keep-me",
	)
	inCtx := metadata.NewIncomingContext(t.Context(), inMD)

	outCtx, _, err := director(inCtx, "/ares.ARES/Execute")
	require.NoError(t, err)

	outMD, ok := metadata.FromOutgoingContext(outCtx)
	require.True(t, ok)
	assert.Empty(t, outMD.Get("x-test-credential"))
	assert.Equal(t, []string{"0.1.2"}, outMD.Get("client-version"))
	assert.Equal(t, []string{"keep-me"}, outMD.Get("x-custom-header"))
}
