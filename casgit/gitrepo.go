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
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/filesystem/dirsync"
	"github.com/google/abfs/shared/entities"
)

const (
	gitIndicesPrefetchPriority = 0.2
	prefetchSymlinksPriority   = 0.3
)

type GitRepo struct {
	casgit *CASGit

	remoteURL  string
	server     string
	project    string
	workDir    string
	gitDir     string
	objectsDir string

	config   *GitConfig
	head     string
	headHash entities.Hash
	remotes  []*Remote
	branches []*Branch
	refs     map[string]string
}

type Remote struct {
	Name    string
	URL     string
	PushURL string
	Fetch   []RefSpec
	Mirror  bool
	TagOpts string
}

type Branch struct {
	Name        string
	Remote      string
	Merge       string
	Rebase      bool
	PushRemote  string
	Description string
}

func (b *Branch) TrackingRef() string {
	// TODO (b/325514695): We need to read the mapping from refspecs
	if b.Remote == "" || b.Merge == "" {
		return ""
	}
	shortName := strings.TrimPrefix(b.Merge, "refs/heads/")
	return fmt.Sprintf("remotes/%s/%s", b.Remote, shortName)
}

func NewGitRepo(casgit *CASGit, workDir, gitDir, objectsDir string) *GitRepo {
	return &GitRepo{
		casgit:     casgit,
		workDir:    workDir,
		gitDir:     gitDir,
		objectsDir: objectsDir,
	}
}

func (r *GitRepo) Server() string {
	return r.server
}

func (r *GitRepo) Project() string {
	return r.project
}

// directRemoteSchemes are URL schemes accepted as a remote URL instead of a
// remote name.
var directRemoteSchemes = []string{"http", "https", "git", "ssh"}

// canonicalRemoteHost maps a remote URL host to the server name used by the
// ABFS store.
var canonicalRemoteHost = func(scheme, host string) string { return host }

// isDirectRemoteURL reports whether s is a URL with one of the
// directRemoteSchemes.
func isDirectRemoteURL(s string) bool {
	for _, scheme := range directRemoteSchemes {
		if strings.HasPrefix(s, scheme+"://") {
			return true
		}
	}
	return false
}

func (r *GitRepo) setRemoteURL(remoteURL string) error {
	parsed, err := url.Parse(remoteURL)
	if err != nil {
		return fmt.Errorf("failed to parse repository URL %s: %v", remoteURL, err)
	}
	if parsed.Scheme == "" {
		return fmt.Errorf("repository URL must be a remote repository")
	}
	r.remoteURL = remoteURL
	r.server = canonicalRemoteHost(parsed.Scheme, parsed.Host)
	r.project = strings.Trim(parsed.Path, "/")
	return nil
}

func (r *GitRepo) addPacks(ctx context.Context) error {
	packs, err := binding.FetchPacksFromStore(ctx, r.server, r.project, r.casgit.store)
	if err != nil {
		return fmt.Errorf("failed to fetch packs from store for server: %q project: %q err: %w", r.server, r.project, err)
	}
	if err := addGitPacks(packs, r.casgit.casfs, r.objectsDir); err != nil {
		return err
	}

	indices := make([]entities.Hash, 0, len(packs.Packs))
	for _, pack := range packs.Packs {
		indices = append(indices, pack.Index)
	}
	if err := r.casgit.cacheman.Prefetch(indices, nil, gitIndicesPrefetchPriority); err != nil {
		log.Printf("cannot prefetch packs for project %s: %v", r.remoteURL, err)
	}
	return nil
}

func (r *GitRepo) findRef(ref string) string {
	if _, found := r.refs[ref]; found {
		return ref
	}
	if _, found := r.refs["refs/heads/"+ref]; found {
		return "refs/heads/" + ref
	}
	if _, found := r.refs["refs/tags/"+ref]; found {
		return "refs/tags/" + ref
	}
	return ""
}

func (r *GitRepo) resolveRef(ref string) (Hash, error) {
	data, ok := r.refs[ref]
	if !ok {
		return Hash{}, entities.NotExistErrf("cannot find ref %s", ref)
	}

	return r.resolveRefContent(data)
}

func (r *GitRepo) resolveRefContent(refContent string) (Hash, error) {
	if entities.IsHash(refContent) {
		return entities.NewHash(refContent), nil
	}
	if ref, ok := strings.CutPrefix(refContent, "ref: "); ok {
		return r.resolveRef(ref)
	}
	return Hash{}, fmt.Errorf("invalid ref content: %s", refContent)
}

func (r *GitRepo) Load() error {
	if err := r.LoadConfig(); err != nil {
		return err
	}
	if err := r.loadRemotes(); err != nil {
		return err
	}
	if err := r.loadBranches(); err != nil {
		return err
	}
	if err := r.loadRefs(); err != nil {
		return err
	}
	if err := r.loadCurrentHead(); err != nil {
		return err
	}
	return nil
}

func (r *GitRepo) LoadConfig() (retErr error) {
	f, err := os.Open(path.Join(r.gitDir, "config"))
	if err != nil {
		return fmt.Errorf("failed to open git config file: %w", err)
	}
	defer entities.CloseErrCheck(f, &retErr)

	config, err := ParseGitConfig(f)
	if err != nil {
		return fmt.Errorf("failed to parse git config: %w", err)
	}
	r.config = config
	return nil
}

func (r *GitRepo) loadRefs() error {
	refs, err := r.casgit.readRefs(r.gitDir, nil)
	if err != nil {
		return err
	}
	r.refs = refs
	return nil
}

func (r *GitRepo) loadCurrentHead() error {
	data, err := os.ReadFile(path.Join(r.gitDir, "HEAD"))
	if err != nil {
		if entities.IsNotExist(err) {
			return entities.NotExistErrf("cannot find the HEAD file in git directory: %s", r.gitDir)
		}
		return err
	}
	r.head = strings.TrimSpace(string(data))

	h, err := r.resolveRefContent(r.head)
	if err != nil {
		if entities.IsNotExist(err) {
			return nil
		}
		return err
	}
	r.headHash = h
	return nil
}

func (r *GitRepo) IsDetached() bool {
	return !strings.HasPrefix(r.head, "ref: ")
}

func (r *GitRepo) CurrentBranch() (*Branch, error) {
	if r.IsDetached() {
		return nil, entities.NotExistErrf("HEAD is detached")
	}
	ref := strings.TrimPrefix(r.head, "ref: ")
	branchName := strings.TrimPrefix(ref, "refs/heads/")
	for _, branch := range r.branches {
		if branch.Name == branchName {
			return branch, nil
		}
	}
	return nil, entities.NotExistErrf("cannot find the current branch for ref %s", ref)
}

func (r *GitRepo) GetBranch(name string) *Branch {
	for _, branch := range r.branches {
		if branch.Name == name {
			return branch
		}
	}
	return nil
}

func (r *GitRepo) GetRemote(remote string) (*Remote, error) {
	for _, r := range r.remotes {
		if r.Name == remote {
			return r, nil
		}
	}
	return nil, fmt.Errorf("remote %q not found", remote)
}

func (r *GitRepo) loadRemotes() error {
	configs := r.config.Group("remote")
	remotes := make([]*Remote, 0, len(configs))

	for _, group := range configs {
		remote := &Remote{Name: group.Name}
		for i, key := range group.Keys {
			value := group.Values[i]
			switch key {
			case "url":
				remote.URL = value
			case "pushurl":
				remote.PushURL = value
			case "fetch":
				spec, err := ParseRefSpec(value)
				if err != nil {
					return fmt.Errorf("invalid fetch refspec %q for remote %q: %w", value, group.Name, err)
				}
				remote.Fetch = append(remote.Fetch, spec)
			case "mirror":
				remote.Mirror = value == "true"
			case "tagopt":
				remote.TagOpts = value
			}
		}
		remotes = append(remotes, remote)
	}
	r.remotes = remotes
	return nil
}

func (r *GitRepo) loadBranches() error {
	configs := r.config.Group("branch")
	branches := make([]*Branch, 0, len(configs))

	for _, group := range configs {
		branch := &Branch{Name: group.Name}
		for i, key := range group.Keys {
			value := group.Values[i]
			switch key {
			case "remote":
				branch.Remote = value
			case "merge":
				branch.Merge = value
			case "rebase":
				branch.Rebase = value == "true"
			case "pushRemote":
				branch.PushRemote = value
			case "description":
				branch.Description = value
			}
		}
		branches = append(branches, branch)
	}
	r.branches = branches
	return nil
}

func (r *GitRepo) GetAllConfig(key string) ([]string, error) {
	return r.config.GetAll(key)
}

func (r *GitRepo) GetConfig(key, defaultValue string) (string, error) {
	val, found, err := r.config.Get(key)
	if err != nil {
		return "", err
	}
	if !found {
		return defaultValue, nil
	}
	return val, nil
}

func (r *GitRepo) AddConfig(key, value string) error {
	if err := r.config.Add(key, value); err != nil {
		return err
	}
	return WriteGitConfig(r.gitDir, r.config)
}

func (r *GitRepo) SetConfig(key, value string) error {
	if err := r.config.Set(key, value); err != nil {
		return err
	}
	return WriteGitConfig(r.gitDir, r.config)
}

func (r *GitRepo) UnsetConfig(key string) error {
	if err := r.config.Unset(key); err != nil {
		return err
	}
	return WriteGitConfig(r.gitDir, r.config)
}

func (r *GitRepo) RevParse(ref string) (string, error) {
	return r.casgit.shellgit.RevParse(r.workDir, ref)
}

func (r *GitRepo) DiffHeadWorkDir(ctx context.Context) ([]dirsync.DiffAction, error) {
	curTree, err := r.casgit.casfs.Hash(r.workDir)
	if err != nil {
		return nil, err
	}
	return r.DiffHeadTree(ctx, curTree)
}

func (r *GitRepo) DiffHeadTree(ctx context.Context, treeHash entities.Hash) ([]dirsync.DiffAction, error) {
	var headTree entities.Hash
	if !r.headHash.IsZero() {
		headC, err := r.casgit.ResolveCommit(ctx, r.headHash)
		if err != nil {
			return nil, err
		}
		headTree = entities.Hash(headC.TreeHash)
	}
	return dirsync.DirDiffList(ctx, r.casgit.store, headTree, treeHash, true)
}

func (r *GitRepo) LocalCommits(branchName string) ([]string, error) {
	if branchName == "" {
		return nil, nil
	}
	if branch := r.GetBranch(branchName); branch != nil {
		trackingRef := branch.TrackingRef()
		if trackingRef != "" {
			return r.casgit.shellgit.RevListReverse(r.workDir, trackingRef, branchName)
		}
	}
	return nil, nil
}

func (r *GitRepo) HasUncommitedChanges() (bool, error) {
	return r.casgit.shellgit.HasUncommitedChanges(r.workDir)
}

func (r *GitRepo) RebaseCommitsOnto(projectName string, localCommits []string, revision string) error {
	if len(localCommits) == 0 {
		return nil
	}

	oldbase := localCommits[0] + "^"
	tip := localCommits[len(localCommits)-1]
	if err := r.casgit.shellgit.RebaseOnto(r.workDir, revision, oldbase, tip); err != nil {
		return fmt.Errorf("failed to rebase local commits for project %s: %w", projectName, err)
	}

	return nil
}

func (r *GitRepo) UpdateLocalBranchToHead(projectName string, branchName string) error {
	headHash, err := r.RevParse("HEAD")
	if err != nil {
		return fmt.Errorf("failed to get HEAD hash for project %s: %w", projectName, err)
	}
	if err := r.casgit.shellgit.UpdateRef(r.workDir, "refs/heads/"+branchName, headHash); err != nil {
		return fmt.Errorf("failed to update branch ref for project %s: %w", projectName, err)
	}
	if err := r.casgit.shellgit.SetSymbolicRef(r.workDir, "HEAD", "refs/heads/"+branchName); err != nil {
		return fmt.Errorf("failed to symbolic checkout branch for project %s: %w", projectName, err)
	}
	return nil
}

const ABFSInitializedMarker = ".abfs_initialized"

// WriteABFSInitializedMarker records that gitDir's objects directory is ready for ABFS.
func WriteABFSInitializedMarker(gitDir string) error {
	initMarker := path.Join(gitDir, ABFSInitializedMarker)
	if err := os.WriteFile(initMarker, []byte("true\n"), 0644); err != nil {
		return fmt.Errorf("failed to write %s: %w", initMarker, err)
	}
	return nil
}

// isEmptyGitObjectsDir reports whether dir is an empty native git-init
// objects directory containing at most empty "info" and/or "pack" subdirs.
func isEmptyGitObjectsDir(dir string) (bool, error) {
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if (e.Name() != "info" && e.Name() != "pack") || e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			return false, nil
		}
		sub, err := os.ReadDir(path.Join(dir, e.Name()))
		if err != nil || len(sub) > 0 {
			return false, err
		}
	}
	return true, nil
}

// EnsureABFSRepo configures an existing git repository to use ABFS CASFS objects
// without destroying existing loose or packed Git objects.
func (g *CASGit) EnsureABFSRepo(absDir, gitDir string) error {
	// 1. Check if .abfs_initialized marker exists in gitDir to maintain idempotency
	// without modifying .git/config (which would invalidate repo's config cache).
	initMarker := path.Join(gitDir, ABFSInitializedMarker)
	if _, err := os.Stat(initMarker); err == nil {
		return nil
	}

	// 2. Replace objectsDir only when missing or an empty git-init skeleton
	// (preserving existing objects/packs and symlinks).
	objectsDir := path.Join(gitDir, "objects")
	needCreate := false
	if _, err := os.Lstat(objectsDir); errors.Is(err, os.ErrNotExist) {
		needCreate = true
	} else if err != nil {
		return fmt.Errorf("failed to stat objects dir %s: %w", objectsDir, err)
	} else if empty, err := isEmptyGitObjectsDir(objectsDir); err != nil {
		return fmt.Errorf("failed to inspect objects dir %s: %w", objectsDir, err)
	} else if empty {
		if err := os.RemoveAll(objectsDir); err != nil {
			return fmt.Errorf("failed to remove native objects dir %s: %w", objectsDir, err)
		}
		needCreate = true
	}

	// 3. Create intercepted objects dir via CASFS if needed.
	if g.casfs != nil {
		if needCreate {
			if err := g.casfs.CreateGitObjects(path.Dir(objectsDir), path.Base(objectsDir)); err != nil {
				return fmt.Errorf("failed to create intercepted objects dir: %w", err)
			}
		}
		if err := g.casfs.SetExcluded(gitDir, true); err != nil {
			return fmt.Errorf("failed to set git dir excluded: %w", err)
		}
	} else if needCreate {
		if err := os.MkdirAll(objectsDir, 0755); err != nil {
			return fmt.Errorf("failed to create objects dir: %w", err)
		}
	}

	// 4. Create objects/pack.
	if err := os.MkdirAll(path.Join(objectsDir, "pack"), 0755); err != nil {
		return fmt.Errorf("failed to create pack dir: %w", err)
	}

	// 5. Write .abfs_initialized marker in gitDir.
	return WriteABFSInitializedMarker(gitDir)
}
