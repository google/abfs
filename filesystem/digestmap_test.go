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
	"testing"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
)

func TestDigestMap_ConcurrentAccess(t *testing.T) {
	var m digestMap
	entry := binding.DigestEntry{
		Hash:   entities.NewHash("1111111111111111111111111111111111111111"),
		SHA256: entities.NewSHA256("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
	}

	var wg sync.WaitGroup
	for _, fn := range []func(){
		func() { m.Put(entry) },
		func() { _ = m.Get(entry.Hash) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				fn()
			}
		}()
	}
	wg.Wait()
}
