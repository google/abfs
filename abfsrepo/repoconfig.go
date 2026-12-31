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

package abfsrepo

import (
	"log"
	"os"
	"path"

	"github.com/google/abfs/casgit"
)

func checkoutRepoConfigPath(repoRoot string) string {
	return path.Join(repoRoot, ".repo", "config")
}

func userRepoConfigPath() (string, error) {
	dir := os.Getenv("REPO_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = home
	}
	return path.Join(dir, ".repoconfig", "config"), nil
}

func readGitConfigFile(p string) *casgit.GitConfig {
	f, err := os.Open(p)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("warning: cannot read %s: %v", p, err)
		}
		return nil
	}
	defer func() { _ = f.Close() }()
	cfg, err := casgit.ParseGitConfig(f)
	if err != nil {
		log.Printf("warning: cannot parse %s: %v", p, err)
		return nil
	}
	return cfg
}

func repoConfigPaths(repoRoot string) []string {
	var paths []string
	if repoRoot != "" {
		paths = append(paths, checkoutRepoConfigPath(repoRoot))
	}
	if p, err := userRepoConfigPath(); err == nil {
		paths = append(paths, p)
	}
	return paths
}

func lookupRepoConfig(repoRoot, key string) (string, bool) {
	for _, p := range repoConfigPaths(repoRoot) {
		cfg := readGitConfigFile(p)
		if cfg == nil {
			continue
		}
		if v, found, err := cfg.Get(key); err == nil && found {
			return v, true
		}
	}
	return "", false
}
