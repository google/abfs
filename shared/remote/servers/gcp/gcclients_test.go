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
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
)

// The GC commands get no clients from a server whose reads rescue or touch,
// which would keep the objects they read.
func TestGCClients_RefusesAServerThatRescues(t *testing.T) {
	require := require.New(t)
	s := newGCHooksServer(t, &NewServerOpts{GCTouchInterval: time.Hour})
	_, err := s.GCClients()
	require.ErrorContains(err, "neither rescues nor touches")
	s.gcHooks.rescue = nil
	_, err = s.GCClients()
	require.ErrorContains(err, "neither rescues nor touches")
}

func TestGCClients_NeedsStorage(t *testing.T) {
	require := require.New(t)
	s := newGCHooksServer(t, &NewServerOpts{GCReadOnly: true, GCTouchInterval: time.Hour})
	_, err := s.GCClients()
	require.ErrorContains(err, "no Cloud Storage client")
	s.storage = &storage.Client{}
	clients, err := s.GCClients()
	require.NoError(err)
	require.Same(s.storage, clients.Storage)
	require.Same(s.casdb.BTClient(), clients.Bigtable)
}
