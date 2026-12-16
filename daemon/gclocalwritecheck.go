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
	"log"
	"slices"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/instance"
)

// CachemanFeatures is the part of the cacheman client that reads cacheman's features.
type CachemanFeatures interface {
	Features() ([]string, error)
}

// GCLocalWriteCheck reports whether the cacheman of a mount with config keeps locally
// written content until the server confirms it, for the mount details. It asks cacheman only
// when config has gc-keepalive on. Without the check the mount still starts: the server GC
// refuses deletes for mount details without it.
func GCLocalWriteCheck(config *instance.Config, cacheman CachemanFeatures) bool {
	if config == nil || !config.GCKeepAlive || config.LocalOnly {
		return false
	}
	features, err := cacheman.Features()
	if err != nil {
		log.Printf("Warning: cannot read the cacheman features, the mount details record no local write check: %v", err)
		return false
	}
	if !slices.Contains(features, protocol.FeatureGCLocalWriteCheck) {
		log.Printf("Warning: gc-keepalive is on, but cacheman does not keep local writes until the server confirms them; restart cacheman with gc-keepalive on")
		return false
	}
	return true
}
