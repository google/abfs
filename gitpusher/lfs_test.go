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

package gitpusher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	shellgit "github.com/google/abfs/git"
	"github.com/google/abfs/shared/remote/servers/inmemory"
)

// lfsTestBranch is a branch whose commit holds one LFS file.
type lfsTestBranch struct {
	// lfsConfig is the external endpoint that .lfsconfig names, a URL with a
	// scheme to write as is, or "" for a branch without the file.
	lfsConfig string
	// storedOn is the endpoint that holds the object: one of the external
	// endpoints, "upstream" for the LFS store of the git host, or "" for an
	// object that no endpoint holds.
	storedOn string
	// previous, if set, is the parent commit of the branch. Its object id
	// is keyed by the branch name plus "~1".
	previous *lfsTestBranch
	// tag makes the commit reachable only from an annotated tag of the
	// branch name instead of from a branch.
	tag bool
	// ref, if set, is the full name of the ref to create instead of a
	// branch.
	ref string
	// path is the name of the LFS file, "file.bin" if empty.
	path string
}

type lfsBatchObject struct {
	OID     string `json:"oid"`
	Size    int64  `json:"size"`
	Actions any    `json:"actions,omitempty"`
	Error   any    `json:"error,omitempty"`
}

// lfsTestUser and lfsTestPassword are the credentials that the external
// endpoints require when a test asks for HTTP Basic auth.
const (
	lfsTestUser     = "lfs-user"
	lfsTestPassword = "lfs-password"
)

// newLFSTestServer starts an LFS server that serves the batch API under
// /<name> and the objects it holds under /download/, and counts every request
// in requests. With basicAuth set, both require lfsTestUser and
// lfsTestPassword.
func newLFSTestServer(t *testing.T, name string, objects map[string][]byte, basicAuth bool, requests *atomic.Int64) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	authorized := func(w http.ResponseWriter, r *http.Request) bool {
		if !basicAuth {
			return true
		}
		if user, password, ok := r.BasicAuth(); ok && user == lfsTestUser && password == lfsTestPassword {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /"+name+"/objects/batch", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		var req struct {
			Operation string           `json:"operation"`
			Objects   []lfsBatchObject `json:"objects"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Operation != "download" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		resp := struct {
			Transfer string           `json:"transfer"`
			Objects  []lfsBatchObject `json:"objects"`
		}{Transfer: "basic"}
		for _, obj := range req.Objects {
			out := lfsBatchObject{OID: obj.OID, Size: obj.Size}
			if _, ok := objects[obj.OID]; ok {
				out.Actions = map[string]any{"download": map[string]string{"href": server.URL + "/download/" + obj.OID}}
			} else {
				out.Error = map[string]any{"code": http.StatusNotFound, "message": "not found"}
			}
			resp.Objects = append(resp.Objects, out)
		}
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("GET /download/{oid}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		content, ok := objects[r.PathValue("oid")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(content)
	})
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func runTestGit(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("/usr/bin/git", append([]string{"-c", "safe.bareRepository=all"}, args...)...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	require.NoError(t, err, "git %s", strings.Join(args, " "))
	return strings.TrimSpace(string(out))
}

// newLFSTestUpstream creates the upstream repository and the external LFS
// endpoints, and returns the upstream path, the LFS object id per branch and
// the request count per external endpoint.
// The objects of the git host live in the upstream repository, where git-lfs
// finds them through the remote URL; the external endpoints are HTTP servers.
// With basicAuth set, the external endpoints require HTTP Basic auth and
// $HOME/.netrc holds the credentials.
func newLFSTestUpstream(t *testing.T, branches map[string]lfsTestBranch, basicAuth bool) (string, map[string]string, map[string]*atomic.Int64) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	for _, v := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "GIT_ASKPASS", "SSH_ASKPASS"} {
		t.Setenv(v, "")
	}
	for _, v := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(v, "test")
	}
	for _, v := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(v, "test@example.com")
	}

	if basicAuth {
		netrc := fmt.Sprintf("machine 127.0.0.1 login %s password %s\n", lfsTestUser, lfsTestPassword)
		require.NoError(t, os.WriteFile(filepath.Join(root, ".netrc"), []byte(netrc), 0600))
	}

	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "", "init", "--bare", upstream)

	// The objects of each external endpoint, filled before any fetch.
	extObjects := make(map[string]map[string][]byte)
	servers := make(map[string]*httptest.Server)
	requests := make(map[string]*atomic.Int64)
	extURL := func(name string) string {
		if _, ok := servers[name]; !ok {
			extObjects[name] = make(map[string][]byte)
			requests[name] = new(atomic.Int64)
			servers[name] = newLFSTestServer(t, name, extObjects[name], basicAuth, requests[name])
		}
		return servers[name].URL + "/" + name
	}

	oids := make(map[string]string)
	var writeCommit func(key string, branch lfsTestBranch) string
	writeCommit = func(key string, branch lfsTestBranch) string {
		content := []byte("content of " + key)
		sum := sha256.Sum256(content)
		oid := hex.EncodeToString(sum[:])
		oids[key] = oid
		switch branch.storedOn {
		case "":
		case "upstream":
			dir := filepath.Join(upstream, "lfs", "objects", oid[0:2], oid[2:4])
			require.NoError(t, os.MkdirAll(dir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, oid), content, 0644))
		default:
			extURL(branch.storedOn)
			extObjects[branch.storedOn][oid] = content
		}

		pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(content))
		path := branch.path
		if path == "" {
			path = "file.bin"
		}
		tree := fmt.Sprintf("100644 blob %s\t%s\n", runTestGit(t, upstream, pointer, "hash-object", "-w", "--stdin"), path)
		tree += fmt.Sprintf("100644 blob %s\t.gitattributes\n", runTestGit(t, upstream, "*.bin filter=lfs diff=lfs merge=lfs -text\n", "hash-object", "-w", "--stdin"))
		if branch.lfsConfig != "" {
			endpoint := branch.lfsConfig
			if !strings.Contains(endpoint, "://") {
				endpoint = extURL(endpoint)
			}
			config := fmt.Sprintf("[lfs]\n\turl = %s\n", endpoint)
			tree += fmt.Sprintf("100644 blob %s\t.lfsconfig\n", runTestGit(t, upstream, config, "hash-object", "-w", "--stdin"))
		}
		args := []string{"commit-tree", "-m", key}
		if branch.previous != nil {
			args = append(args, "-p", writeCommit(key+"~1", *branch.previous))
		}
		return runTestGit(t, upstream, "", append(args, runTestGit(t, upstream, tree, "mktree"))...)
	}
	for name, branch := range branches {
		commit := writeCommit(name, branch)
		switch {
		case branch.tag:
			runTestGit(t, upstream, "", "tag", "-a", "-m", name, name, commit)
		case branch.ref != "":
			runTestGit(t, upstream, "", "update-ref", branch.ref, commit)
		default:
			runTestGit(t, upstream, "", "update-ref", "refs/heads/"+name, commit)
		}
	}
	return upstream, oids, requests
}

func TestPushLFSObjects(t *testing.T) {
	shgit := shellgit.NewShellGit("")
	if !shgit.LFSEnabled() {
		t.Skip("git-lfs is not installed")
	}

	tests := []struct {
		name     string
		branches map[string]lfsTestBranch
		// head is the default branch of upstream.
		head     string
		refSpecs []string
		// basicAuth makes the external endpoints require HTTP Basic auth.
		basicAuth  bool
		wantPushed []string
		wantErr    string
		// wantNoRequests are the external endpoints that must get no
		// request.
		wantNoRequests []string
	}{
		{
			name:       "default branch other than master",
			branches:   map[string]lfsTestBranch{"product/main": {lfsConfig: "ext1", storedOn: "ext1"}},
			head:       "product/main",
			wantPushed: []string{"product/main"},
		},
		{
			name: "default branch outside the refspec",
			branches: map[string]lfsTestBranch{
				"product/main": {lfsConfig: "ext1", storedOn: "ext1"},
				"release/r1":   {lfsConfig: "ext1", storedOn: "ext1"},
			},
			head:       "product/main",
			refSpecs:   []string{"refs/heads/release/*:refs/heads/release/*"},
			wantPushed: []string{"release/r1"},
		},
		{
			name: "default branch without .lfsconfig",
			branches: map[string]lfsTestBranch{
				"meta":         {storedOn: "upstream"},
				"product/main": {lfsConfig: "ext1", storedOn: "ext1"},
			},
			head:       "meta",
			wantPushed: []string{"meta", "product/main"},
		},
		{
			name:       "default branch unborn",
			branches:   map[string]lfsTestBranch{"product/main": {lfsConfig: "ext1", storedOn: "ext1"}},
			head:       "master",
			wantPushed: []string{"product/main"},
		},
		{
			name: "one endpoint per branch",
			branches: map[string]lfsTestBranch{
				"product/main": {lfsConfig: "ext1", storedOn: "ext1"},
				"release/r1":   {lfsConfig: "ext2", storedOn: "ext2"},
			},
			head:       "product/main",
			wantPushed: []string{"product/main", "release/r1"},
		},
		{
			name: "branch on the LFS store of the git host",
			branches: map[string]lfsTestBranch{
				"product/main": {lfsConfig: "ext1", storedOn: "ext1"},
				"legacy":       {storedOn: "upstream"},
			},
			head:       "product/main",
			wantPushed: []string{"product/main", "legacy"},
		},
		{
			name:       "no .lfsconfig",
			branches:   map[string]lfsTestBranch{"main": {storedOn: "upstream"}},
			head:       "main",
			wantPushed: []string{"main"},
		},
		{
			name:       "path with spaces",
			branches:   map[string]lfsTestBranch{"main": {lfsConfig: "ext1", storedOn: "ext1", path: "a large file.bin"}},
			head:       "main",
			wantPushed: []string{"main"},
		},
		{
			name: "endpoint changed in history",
			branches: map[string]lfsTestBranch{
				"main": {
					lfsConfig: "ext2",
					storedOn:  "ext2",
					previous:  &lfsTestBranch{lfsConfig: "ext1", storedOn: "ext1"},
				},
			},
			head:       "main",
			wantPushed: []string{"main~1", "main"},
		},
		{
			name: "object that no endpoint holds",
			branches: map[string]lfsTestBranch{
				"product/main": {lfsConfig: "ext1", storedOn: "ext1"},
				"lost":         {lfsConfig: "ext1"},
			},
			head:       "product/main",
			wantPushed: []string{"product/main"},
			wantErr:    "1 LFS objects are missing",
		},
		{
			name: ".lfsconfig added in history",
			branches: map[string]lfsTestBranch{
				"main": {
					lfsConfig: "ext1",
					storedOn:  "ext1",
					previous:  &lfsTestBranch{storedOn: "upstream"},
				},
			},
			head:       "main",
			wantPushed: []string{"main~1", "main"},
		},
		{
			name: "commit reachable only from a tag",
			branches: map[string]lfsTestBranch{
				"main": {lfsConfig: "ext1", storedOn: "ext1"},
				"v1":   {lfsConfig: "ext2", storedOn: "ext2", tag: true},
			},
			head:       "main",
			wantPushed: []string{"main", "v1"},
		},
		{
			name: "rejected endpoint",
			branches: map[string]lfsTestBranch{
				"main":   {lfsConfig: "ext1", storedOn: "ext1"},
				"remote": {lfsConfig: "ssh://example.invalid/x"},
			},
			head:       "main",
			wantPushed: []string{"main"},
			wantErr:    "1 LFS objects are missing",
		},
		{
			name: "master names a rejected endpoint",
			branches: map[string]lfsTestBranch{
				"master": {lfsConfig: "ssh://example.invalid/x"},
				"meta":   {storedOn: "upstream"},
			},
			head:       "meta",
			wantPushed: []string{"meta"},
			wantErr:    "1 LFS objects are missing",
		},
		{
			name: "master names an endpoint, another branch none",
			branches: map[string]lfsTestBranch{
				"master": {lfsConfig: "ext1", storedOn: "ext1"},
				"legacy": {storedOn: "upstream"},
			},
			head:       "master",
			wantPushed: []string{"master", "legacy"},
		},
		{
			name: "review ref names another endpoint",
			branches: map[string]lfsTestBranch{
				"main":   {lfsConfig: "ext1", storedOn: "ext1"},
				"review": {lfsConfig: "ext2", storedOn: "ext2", ref: "refs/pull/1/head"},
			},
			head:           "main",
			wantPushed:     []string{"main"},
			wantErr:        "1 LFS objects are missing",
			wantNoRequests: []string{"ext2"},
		},
		{
			name:       "endpoint with Basic auth",
			branches:   map[string]lfsTestBranch{"main": {lfsConfig: "ext1", storedOn: "ext1"}},
			head:       "main",
			basicAuth:  true,
			wantPushed: []string{"main"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstream, oids, requests := newLFSTestUpstream(t, tc.branches, tc.basicAuth)
			runTestGit(t, upstream, "", "symbolic-ref", "HEAD", "refs/heads/"+tc.head)

			// A rejected ssh endpoint must never reach ssh.
			sshMarker := filepath.Join(t.TempDir(), "ssh-called")
			sshScript := filepath.Join(t.TempDir(), "ssh")
			require.NoError(t, os.WriteFile(sshScript, []byte("#!/bin/sh\ntouch "+sshMarker+"\nexit 1\n"), 0755))
			t.Setenv("GIT_SSH_COMMAND", sshScript)
			t.Setenv("GIT_SSH", sshScript)

			refSpecs := tc.refSpecs
			if refSpecs == nil {
				refSpecs = defaultRefSpecs
			}
			dir := filepath.Join(t.TempDir(), "mirror.git")
			p := &pusher{
				dirPath:       dir,
				shgit:         shgit,
				remoteName:    defaultRemoteName,
				pushedLFSRefs: make(map[string]struct{}),
				config: &ProjectConfig{
					URL:         upstream,
					FetchConfig: FetchConfig{FetchRefSpecs: refSpecs, LFS: true},
				},
			}
			require.NoError(t, ensureGitRepo(dir))
			require.NoError(t, p.writeGitConfig())
			require.NoError(t, fetchWithRetry(shgit, dir))
			newRefs, err := shgit.ShowRefs(dir)
			require.NoError(t, err)
			p.newRefs = newRefs

			server := inmemory.New()
			err = p.pushLFSObjects(context.Background(), server)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}

			require.Len(t, p.pushedLFSRefs, len(tc.wantPushed))
			for _, branch := range tc.wantPushed {
				require.Contains(t, p.pushedLFSRefs, oids[branch])
				lfsReq := &binding.LFSRequest{LFSOID: oids[branch]}
				require.NoError(t, lfsReq.Encode())
				results, err := server.MapResults(context.Background(), lfsReq.Hash)
				require.NoError(t, err)
				require.Len(t, results, 1)
			}
			require.NoFileExists(t, sshMarker)
			for _, name := range tc.wantNoRequests {
				require.Zero(t, requests[name].Load(), "requests to %s", name)
			}
		})
	}
}

func TestValidLFSEndpoint(t *testing.T) {
	tests := []struct {
		endpoint string
		want     bool
	}{
		{"http://lfs.example.com/repo", true},
		{"https://lfs.example.com/repo.git/info/lfs", true},
		{"file:///srv/lfs/repo.git", false},
		{"file:///srv/lfs", false},
		{"http://", false},
		{"https://", false},
		{"https:///path", false},
		{"http://:80", false},
		{"ssh://git@example.com/repo.git", false},
		{"git@example.com:repo.git", false},
		{"", false},
		{"https://lfs.example.com/\x01repo", false},
		{"https://lfs.example.com/\x7frepo", false},
		{"https://lfs.example.com/repo\nhttps://other.example.com", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.endpoint), func(t *testing.T) {
			require.Equal(t, tt.want, shellgit.ValidLFSEndpoint(tt.endpoint))
		})
	}
}
