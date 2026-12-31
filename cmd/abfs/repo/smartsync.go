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

package repo

const (
	smartSyncFlag   = "smart-sync"
	noSmartSyncFlag = "no-smart-sync"
	headFlag        = "head"
)

// SmartSyncArgs returns the command line arguments that reproduce smartSync
// as registered by the -s/--smart-sync, --no-smart-sync and --head flags.
func SmartSyncArgs(smartSync *bool) []string {
	switch {
	case smartSync == nil:
		return nil
	case *smartSync:
		return []string{"--" + smartSyncFlag}
	default:
		return []string{"--" + noSmartSyncFlag}
	}
}
