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
	"errors"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"
)

// GCClients are the clients of the server that the GC commands use.
type GCClients struct {
	Spanner  *spanner.Client
	Bigtable *bigtable.Client
	Storage  *storage.Client
}

// GCClients returns the clients for a GC command. It fails on a server that
// rescues or touches what it reads, so that a command does not keep the
// objects it reads.
func (s *GCPServer) GCClients() (*GCClients, error) {
	if s.gcHooks.rescue != nil || s.gcHooks.toucher != nil {
		return nil, errors.New("the GC commands need a server that neither rescues nor touches the objects it reads")
	}
	if s.storage == nil {
		return nil, errors.New("the server has no Cloud Storage client for the condemned lists and the delete records")
	}
	return &GCClients{Spanner: s.casdb.SpannerClient(), Bigtable: s.casdb.BTClient(), Storage: s.storage}, nil
}
