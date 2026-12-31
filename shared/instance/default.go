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

package instance

import (
	"os"
	"path/filepath"
	"time"
)

const DefaultFetchTimeout = 2 * time.Minute

// DefaultCachemanRemoteConnsPerServer is the number of gRPC connections opened to each
// remote server when cacheman.remote-conns-per-server is not set. gRPC caps the number
// of concurrent RPCs on a single connection (MAX_CONCURRENT_STREAMS), so a
// pool is needed to keep throughput up.
//
// This is deliberately not part of defaultConfig: leaving the field unset lets
// Config.EffectiveCachemanRemoteConnsPerServer pick a value based on the rest
// of the config, while any value the user sets is honored (up to
// MaxCachemanRemoteConnsPerServer).
const DefaultCachemanRemoteConnsPerServer = 8

// MaxCachemanRemoteConnsPerServer bounds cacheman.remote-conns-per-server so
// that a typo (or a bad remote override) cannot open an unreasonable number of
// connections.
const MaxCachemanRemoteConnsPerServer = 64

// MaxActiveMounts is the default maximum number of active mounts allowed.
const MaxActiveMounts = 10

// DefaultManifestBranch is the default branch used for manifest initialization
// when not overridden.
const DefaultManifestBranch = "main"

var defaultConfig = &Config{
	Class:               "default",
	ManifestScheme:      "https",
	FSType:              "kmod",
	MaxMounts:           MaxActiveMounts,
	AuthType:            AuthTypeNone,
	FetchTimeout:        DefaultFetchTimeout,
	ManifestProjectName: "platform/manifest",
	ManifestBranch:      DefaultManifestBranch,
	EnableIndex:         true,
	EvictThreshold:      uint64(1024 * 1024 * 1024 * 1024), // 1 TB
	FsyncObjects:        true,
	GitPrefetching:      true,
	RefUpdateTimeout:    5 * time.Minute,
	ConcurrentUploads:   20,

	SyncAutoSetup: false,
	SyncPrefetchDirs: []string{
		".repo/repo",
		"build/release",
		"vendor/*/release",
		"vendor/*/build",
		"prebuilts/go",
		"external/golang-protobuf",
		"build/soong",
		"build/blueprint",
		"external/starlark-go",
		"external/pogreb",
	},

	GitPrefetchIndices:  true,
	GitPrefetchSymlinks: true,

	SetupOrderOnlyAsRegular: true,
	SetupRemoteCC:           true,
	SetupRemoteJava:         true,
	SetupRemoteKotlin:       true,
	SetupRemoteMetalava:     true,
	SetupPrefetchInputs:     true,
	SetupPSIMem:             10,
}

func DefaultConfig(instanceDir string) *Config {
	defConfig := defaultConfig.Clone()

	defConfig.CacheDir = filepath.Join(instanceDir, "cache")
	defConfig.LogDir = filepath.Join(instanceDir, "logs")

	rootCAFile := filepath.Join(instanceDir, "abfs_root_ca.crt")
	if _, err := os.Stat(rootCAFile); err == nil {
		defConfig.RootCAFile = rootCAFile
	}
	return defConfig
}
