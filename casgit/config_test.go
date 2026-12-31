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

package casgit

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/abfs/shared/entities"
)

func TestGitConfigParseAndGet(t *testing.T) {
	src := `# top comment
[core]
	repositoryformatversion = 0
	filemode = true
	bare = false
[remote "origin"]
	url = https://example.com/repo
	fetch = +refs/heads/*:refs/remotes/origin/*
	fetch = +refs/tags/*:refs/tags/*
[branch "main"]
	remote = origin
	merge = refs/heads/main
[Section.Sub]
	Key = Value
`
	cfg, err := ParseGitConfig(strings.NewReader(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	cases := []struct {
		key, want string
	}{
		{"core.repositoryformatversion", "0"},
		{"core.filemode", "true"},
		{"remote.origin.url", "https://example.com/repo"},
		{"branch.main.remote", "origin"},
		{"branch.main.merge", "refs/heads/main"},
		{"section.sub.key", "Value"},
		{"Core.FileMode", "true"},
	}
	for _, c := range cases {
		v, ok, err := cfg.Get(c.key)
		if err != nil || !ok {
			t.Errorf("Get(%q) ok=%v err=%v", c.key, ok, err)
			continue
		}
		if v != c.want {
			t.Errorf("Get(%q) = %q, want %q", c.key, v, c.want)
		}
	}

	all, err := cfg.GetAll("remote.origin.fetch")
	if err != nil {
		t.Fatalf("GetAll: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("GetAll returned %d entries, want 2", len(all))
	}
}

func TestGitConfigQuotedValues(t *testing.T) {
	src := `[user]
	name = "Alice Example"
	email = " spaced "
	bio = "line1\nline2\twith\\back"
`
	cfg, err := ParseGitConfig(strings.NewReader(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := func(k string) string {
		v, _, _ := cfg.Get(k)
		return v
	}
	if got("user.name") != "Alice Example" {
		t.Errorf("name = %q", got("user.name"))
	}
	if got("user.email") != " spaced " {
		t.Errorf("email = %q", got("user.email"))
	}
	if got("user.bio") != "line1\nline2\twith\\back" {
		t.Errorf("bio = %q", got("user.bio"))
	}
}

func TestGitConfigContinuationAndComments(t *testing.T) {
	src := `[core]
	# inline comment skipped
	multiline = first \
second ; trailing
	hashvalue = "value#with#hash"
	bool
`
	cfg, err := ParseGitConfig(strings.NewReader(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	v, _, _ := cfg.Get("core.multiline")
	if v != "firstsecond" {
		t.Errorf("multiline = %q", v)
	}
	v, _, _ = cfg.Get("core.hashvalue")
	if v != "value#with#hash" {
		t.Errorf("hashvalue = %q", v)
	}
	v, _, _ = cfg.Get("core.bool")
	if v != "true" {
		t.Errorf("bool = %q", v)
	}
}

func TestGitConfigSetAddUnsetWriteRoundtrip(t *testing.T) {
	src := `[core]
	bare = false
[remote "origin"]
	url = https://example.com/repo
	fetch = +refs/heads/*:refs/remotes/origin/*
`
	cfg, err := ParseGitConfig(strings.NewReader(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := cfg.Set("core.bare", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Add("remote.origin.fetch", "+refs/tags/*:refs/tags/*"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Add("branch.dev.remote", "origin"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Add("branch.dev.merge", "refs/heads/dev"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Unset("core.bare"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Add("user.name", "needs # quoting"); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := cfg.Write(&buf); err != nil {
		t.Fatalf("write: %v", err)
	}

	cfg2, err := ParseGitConfig(&buf)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if _, ok, _ := cfg2.Get("core.bare"); ok {
		t.Errorf("core.bare should be unset")
	}
	all, _ := cfg2.GetAll("remote.origin.fetch")
	if len(all) != 2 {
		t.Errorf("fetch entries = %d, want 2", len(all))
	}
	if v, _, _ := cfg2.Get("branch.dev.merge"); v != "refs/heads/dev" {
		t.Errorf("branch.dev.merge = %q", v)
	}
	if v, _, _ := cfg2.Get("user.name"); v != "needs # quoting" {
		t.Errorf("user.name = %q", v)
	}
}

func TestGitConfigInvalidKey(t *testing.T) {
	cfg := &GitConfig{}
	if err := cfg.Add("nodot", "x"); err == nil {
		t.Errorf("expected error for keyless add")
	}
	if _, err := cfg.GetAll("nodot"); err == nil {
		t.Errorf("expected error for keyless get")
	}
}

type fakeCASStore struct {
	entities.CASStore
	searchRefs func(server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error)
	getRefs    func(server, project string, refs []string) ([]entities.Hash, error)
}

func (f *fakeCASStore) SearchRefs(ctx context.Context, server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
	if f.searchRefs != nil {
		return f.searchRefs(server, project, refPrefix, limit)
	}
	return nil, nil
}

func (f *fakeCASStore) GetRefs(ctx context.Context, server, project string, refs []string) ([]entities.Hash, error) {
	if f.getRefs != nil {
		return f.getRefs(server, project, refs)
	}
	return nil, os.ErrNotExist
}

func TestCloneWriteConfigAndGetRefsCommitSingleBranch(t *testing.T) {
	commitHash := entities.NewHash("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	store := &fakeCASStore{
		searchRefs: func(server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
			t.Fatalf("unexpected SearchRefs(%q, %q, %q) during single-branch commit clone", server, project, refPrefix)
			return nil, nil
		},
	}
	cg := NewWithCASFS(store, nil)

	tests := []struct {
		name         string
		branch       string
		trackingRefs []string
		wantFetch    string
		wantRefs     map[string]string
	}{
		{
			name:         "explicit branch with tracking refs",
			branch:       "main",
			trackingRefs: []string{"refs/remotes/aosp/main", "refs/remotes/m/main"},
			wantFetch:    "refs/heads/main:refs/remotes/aosp/main",
			wantRefs: map[string]string{
				"refs/remotes/aosp/main": commitHash.String(),
				"refs/remotes/m/main":    commitHash.String(),
			},
		},
		{
			name:         "refs/heads/ prefix stripped",
			branch:       "refs/heads/main",
			trackingRefs: []string{"refs/remotes/m/main"},
			wantFetch:    "refs/heads/main:refs/remotes/aosp/main",
			wantRefs: map[string]string{
				"refs/remotes/aosp/main": commitHash.String(),
				"refs/remotes/m/main":    commitHash.String(),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gitDir := t.TempDir()
			clone := &GitClone{
				CloneOptions: CloneOptions{
					RemoteRepo:   "https://android.googlesource.com/platform/build",
					Origin:       "aosp",
					Branch:       tc.branch,
					TrackingRefs: tc.trackingRefs,
					Commit:       commitHash,
					SingleBranch: true,
					NoTags:       true,
					DetachedHead: true,
					GitDir:       gitDir,
				},
				GitRepo:     NewGitRepo(cg, gitDir, gitDir, filepath.Join(gitDir, "objects")),
				commitHash:  commitHash,
				cloneSource: cloneSourceCommit,
			}

			if err := clone.writeConfig(); err != nil {
				t.Fatalf("writeConfig: %v", err)
			}

			cfg, err := ReadGitConfig(gitDir)
			if err != nil {
				t.Fatalf("ReadGitConfig: %v", err)
			}
			gotFetch, ok, err := cfg.Get("remote.aosp.fetch")
			if err != nil || !ok {
				t.Fatalf("Get(remote.aosp.fetch) ok=%v err=%v", ok, err)
			}
			if gotFetch != tc.wantFetch {
				t.Errorf("remote.aosp.fetch = %q, want %q", gotFetch, tc.wantFetch)
			}

			refs, err := clone.getRefs(context.Background())
			if err != nil {
				t.Fatalf("getRefs: %v", err)
			}
			if len(refs) != len(tc.wantRefs) {
				t.Fatalf("getRefs returned %v, want %v", refs, tc.wantRefs)
			}
			for k, wantV := range tc.wantRefs {
				if refs[k] != wantV {
					t.Errorf("refs[%q] = %q, want %q", k, refs[k], wantV)
				}
			}
		})
	}
}

func TestFetchCommitSkipsSearchRefsAndUpdatesTrackingRefs(t *testing.T) {
	gitDir := t.TempDir()
	cfg := &GitConfig{}
	_ = cfg.Add("remote.aosp.url", "https://android.googlesource.com/platform/build")
	// Even if a legacy wildcard refspec exists in config, commit-pinned fetch must not use it.
	_ = cfg.Add("remote.aosp.fetch", "+refs/heads/*:refs/remotes/aosp/*")
	if err := WriteGitConfig(gitDir, cfg); err != nil {
		t.Fatalf("WriteGitConfig: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("1111111111111111111111111111111111111111\n"), 0644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	store := &fakeCASStore{
		searchRefs: func(server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
			t.Fatalf("SearchRefs(%q, %q, %q) must not be called for commit-pinned fetch", server, project, refPrefix)
			return nil, nil
		},
	}
	cg := NewWithCASFS(store, nil)
	targetCommit := entities.NewHash("2222222222222222222222222222222222222222")
	trackingRefs := []string{"refs/remotes/aosp/main", "refs/remotes/m/main"}

	err := cg.Fetch(context.Background(), FetchOptions{
		Remote:       "aosp",
		Commit:       targetCommit,
		TrackingRefs: trackingRefs,
		GitDir:       gitDir,
		ObjectDir:    filepath.Join(gitDir, "objects"),
		NoTags:       true,
		Quiet:        true,
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	for _, ref := range trackingRefs {
		b, err := os.ReadFile(filepath.Join(gitDir, ref))
		if err != nil {
			t.Fatalf("read ref %s: %v", ref, err)
		}
		if got := strings.TrimSpace(string(b)); got != targetCommit.String() {
			t.Errorf("ref %s = %q, want %q", ref, got, targetCommit)
		}
	}
}

func TestFetchSingleBranchRefSpecQueriesOnlyTargetBranch(t *testing.T) {
	gitDir := t.TempDir()
	cfg := &GitConfig{}
	_ = cfg.Add("remote.aosp.url", "https://android.googlesource.com/platform/build")
	_ = cfg.Add("remote.aosp.fetch", "+refs/heads/*:refs/remotes/aosp/*")
	if err := WriteGitConfig(gitDir, cfg); err != nil {
		t.Fatalf("WriteGitConfig: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("1111111111111111111111111111111111111111\n"), 0644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	remoteHash := entities.NewHash("3333333333333333333333333333333333333333")
	var searchedPrefixes []string
	store := &fakeCASStore{
		searchRefs: func(server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
			searchedPrefixes = append(searchedPrefixes, refPrefix)
			return []entities.ProjectRefHash{
				{
					Project: project,
					Ref:     "refs/heads/main",
					Hash:    remoteHash,
				},
			}, nil
		},
	}
	cg := NewWithCASFS(store, nil)

	err := cg.Fetch(context.Background(), FetchOptions{
		Remote:       "aosp",
		RefSpecs:     []string{"+refs/heads/main:refs/remotes/aosp/main"},
		TrackingRefs: []string{"refs/remotes/m/main"},
		GitDir:       gitDir,
		ObjectDir:    filepath.Join(gitDir, "objects"),
		NoTags:       true,
		Quiet:        true,
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if len(searchedPrefixes) != 1 || searchedPrefixes[0] != "refs/heads/main" {
		t.Fatalf("SearchRefs prefixes = %v, want [\"refs/heads/main\"]", searchedPrefixes)
	}

	for _, ref := range []string{"refs/remotes/aosp/main", "refs/remotes/m/main"} {
		b, err := os.ReadFile(filepath.Join(gitDir, ref))
		if err != nil {
			t.Fatalf("read ref %s: %v", ref, err)
		}
		if got := strings.TrimSpace(string(b)); got != remoteHash.String() {
			t.Errorf("ref %s = %q, want %q", ref, got, remoteHash)
		}
	}
}
