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

package version

// this is magically filled in through the Makefile
var version = "0.0.0"

// Version returns the application version if the running binary was built with the Makefile
func Version() string {
	return version
}

const (
	// ABFSCachemanImplementedVersion is the virtual interface version ABFS client implements for Cacheman.
	ABFSCachemanImplementedVersion = "1.1.0"

	// ABFSCachemanRequiredVersion is the minimum virtual interface version ABFS client requires from Cacheman.
	ABFSCachemanRequiredVersion = "1.1.0"

	// ABFSCASFSImplementedVersion is the virtual interface version ABFS client implements for CASFS.
	ABFSCASFSImplementedVersion = "1.7.0"

	// ABFSCASFSRequiredVersion is the minimum virtual interface version ABFS client requires from CASFS.
	ABFSCASFSRequiredVersion = "1.5.0"

	// CachemanABFSImplementedVersion is the virtual interface version Cacheman daemon implements for ABFS.
	CachemanABFSImplementedVersion = "1.1.0"

	// CachemanABFSRequiredVersion is the minimum virtual interface version Cacheman daemon requires from ABFS client.
	CachemanABFSRequiredVersion = "1.1.0"
)
