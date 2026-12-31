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

// Command probe prints, as one JSON object, the client <-> cacheman interface versions of
// the tree it is built in. cachemancompat builds the probe of each tree and reads the
// output of another version's probe, so fields are only ever added to it.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/google/abfs/shared/version"
)

type versions struct {
	ABFSCachemanImplementedVersion string
	ABFSCachemanRequiredVersion    string
	CachemanABFSImplementedVersion string
	CachemanABFSRequiredVersion    string
}

type output struct {
	Versions versions
}

func main() {
	os.Exit(run(os.Stdout, os.Stderr))
}

func run(stdout, stderr io.Writer) int {
	out := output{
		Versions: versions{
			ABFSCachemanImplementedVersion: version.ABFSCachemanImplementedVersion,
			ABFSCachemanRequiredVersion:    version.ABFSCachemanRequiredVersion,
			CachemanABFSImplementedVersion: version.CachemanABFSImplementedVersion,
			CachemanABFSRequiredVersion:    version.CachemanABFSRequiredVersion,
		},
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
