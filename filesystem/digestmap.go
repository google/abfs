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

package filesystem

import (
	"sync"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
)

// digestMap is a concurrency-safe map from Git blob SHA-1 (entities.Hash) to
// RBE SHA-256 (entities.SHA256). Neither type contains pointers, so the GC
// doesn't scan the map's contents. One RWMutex guards it: lookups come in a
// few batched HTTP requests at a time, so it isn't contended.
//
// The zero value of digestMap is ready to use.
type digestMap struct {
	mu sync.RWMutex
	m  map[entities.Hash]entities.SHA256
}

// Put stores all entries, replacing any previous values.
func (m *digestMap) Put(entries ...binding.DigestEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = make(map[entities.Hash]entities.SHA256, len(entries))
	}
	for _, e := range entries {
		m.m[e.Hash] = e.SHA256
	}
}

// Get returns the SHA-256 stored under k, or the zero value if absent.
func (m *digestMap) Get(k entities.Hash) entities.SHA256 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.m[k]
}
