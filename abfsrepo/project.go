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
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/abfs/manifest"

	"github.com/google/abfs/casgit"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

const (
	repoProjectsDir    = "projects"
	repoProjectsObjDir = "project-objects"
)

func (r *Repo) projectDotGitPath(proj *manifest.Project) string {
	return path.Join(r.dotRepo, repoProjectsDir, fmt.Sprintf("%s.git", proj.GetPath()))
}

func (r *Repo) projectObjectsPath(proj *manifest.Project) string {
	return path.Join(r.dotRepo, repoProjectsObjDir, fmt.Sprintf("%s.git", proj.Name))
}

func (r *Repo) projectRemote(p *manifest.Project) (*manifest.Remote, error) {
	var remote string
	if r.flatMan.Default != nil {
		remote = r.flatMan.Default.Remote
	}
	if p.Remote != "" {
		remote = p.Remote
	}
	result := r.flatMan.RemoteFromName(remote)
	if result == nil {
		return nil, fmt.Errorf("remote %s not found", remote)
	}
	return result, nil
}

func (r *Repo) projectRevision(p *manifest.Project) (string, error) {
	var revision string
	if r.flatMan.Default != nil {
		revision = r.flatMan.Default.Revision
	}
	remote, err := r.projectRemote(p)
	if err != nil {
		return "", err
	}
	if remote.Revision != "" {
		revision = remote.Revision
	}
	if p.Revision != "" {
		revision = p.Revision
	}
	return revision, nil
}

func (r *Repo) projectTrackingBranch(project *manifest.Project, remote *manifest.Remote, revision string) string {
	var defaultRev, remoteRev string
	if r.flatMan != nil && r.flatMan.Default != nil {
		defaultRev = r.flatMan.Default.Revision
	}
	if remote != nil {
		remoteRev = remote.Revision
	}
	var upstream, destBranch string
	if project != nil {
		upstream = project.Upstream
		destBranch = project.DestBranch
	}
	for _, b := range []string{revision, upstream, destBranch, remoteRev, defaultRev, r.manifestBranch} {
		if strings.HasPrefix(b, "refs/tags/") {
			continue
		}
		b = strings.TrimPrefix(b, "refs/heads/")
		if b != "" && b != "HEAD" && !strings.HasPrefix(b, "refs/") && !entities.IsHash(b) {
			return b
		}
	}
	return ""
}

func (r *Repo) projectTrackingRefs(project *manifest.Project, remote *manifest.Remote, remoteName, revision string) []string {
	var trackingRefs []string
	if entities.IsHash(revision) {
		var defaultRev, remoteRev string
		if r.flatMan != nil && r.flatMan.Default != nil {
			defaultRev = r.flatMan.Default.Revision
		}
		if remote != nil {
			remoteRev = remote.Revision
		}
		var upstream, destBranch string
		if project != nil {
			upstream = project.Upstream
			destBranch = project.DestBranch
		}
		for _, b := range []string{defaultRev, remoteRev, upstream, destBranch} {
			b = strings.TrimPrefix(b, "refs/heads/")
			if b != "" && b != "HEAD" && !strings.HasPrefix(b, "refs/") && !entities.IsHash(b) {
				trackingRefs = append(trackingRefs, fmt.Sprintf("refs/remotes/%s/%s", remoteName, b))
			}
		}
	}
	if mBranch := strings.TrimPrefix(r.manifestBranch, "refs/heads/"); mBranch != "" && mBranch != "HEAD" && !strings.HasPrefix(mBranch, "refs/") && !entities.IsHash(mBranch) {
		trackingRefs = append(trackingRefs, fmt.Sprintf("refs/remotes/m/%s", mBranch))
	}
	return trackingRefs
}

func (r *Repo) cloneProject(ctx context.Context, project *manifest.Project, opts SyncOpts) error {
	projectPath := path.Join(r.repoRoot, project.GetPath())

	remote, err := r.projectRemote(project)
	if err != nil {
		return err
	}

	remoteName := remote.Name
	if remote.Alias != "" {
		remoteName = remote.Alias
	}

	revision, err := r.projectRevision(project)
	if err != nil {
		return err
	}

	remoteURL, err := manifest.ExpandFetch(remote.Fetch, r.manifestURL)
	if err != nil {
		return err
	}

	projectURL, err := url.Parse(remoteURL)
	if err != nil {
		return err
	}
	projectURL.Path = path.Join(projectURL.Path, project.Name)

	gitDir := r.projectDotGitPath(project)
	objDir := path.Join(r.projectObjectsPath(project), "objects")

	// If the project's git directory already exists, this is a re-sync; update
	// the existing project rather than re-cloning it.
	if _, err := os.Stat(gitDir); err == nil {
		return r.updateProject(ctx, project, remote, projectPath, gitDir, objDir, remoteName, revision, opts)
	} else if !entities.IsNotExist(err) {
		return fmt.Errorf("cannot stat git dir %s: %w", gitDir, err)
	}

	trackingBranch := r.projectTrackingBranch(project, remote, revision)
	trackingRefs := r.projectTrackingRefs(project, remote, remoteName, revision)

	var cloneBranch string
	var cloneCommit entities.Hash
	if entities.IsHash(revision) {
		cloneCommit = entities.NewHash(revision)
		cloneBranch = trackingBranch
	} else {
		cloneBranch = strings.TrimPrefix(revision, "refs/heads/")
		cloneBranch = strings.TrimPrefix(cloneBranch, "refs/tags/")
	}
	err = r.Git.Clone(ctx, casgit.CloneOptions{
		RemoteRepo:       projectURL.String(),
		Directory:        projectPath,
		GitDir:           gitDir,
		ObjectsDir:       objDir,
		Origin:           remoteName,
		Branch:           cloneBranch,
		TrackingRefs:     trackingRefs,
		Commit:           cloneCommit,
		PrefetchIndices:  r.PrefetchIndices,
		PrefetchSymlinks: r.PrefetchSymlinks,
		Quiet:            true,
		SingleBranch:     true,
		NoTags:           true,
		DetachedHead:     true,
	})

	if err != nil {
		if !opts.FallbackToGit {
			return err
		}
		if fallbackErr := r.cloneProjectFallback(ctx, project, projectPath, gitDir, objDir, remoteName, revision, projectURL); fallbackErr != nil {
			return fmt.Errorf("project %s clone failed (%v) and fallback failed: %w", project.Name, err, fallbackErr)
		}
	}

	prj := casgit.NewGitRepo(r.Git, projectPath, gitDir, objDir)
	if err := prj.LoadConfig(); err != nil {
		return err
	}

	if remote.Review != "" {
		if err := prj.AddConfig(fmt.Sprintf("remote.%s.review", remoteName), remote.Review); err != nil {
			return err
		}
	}

	if err := r.ensureGitSymlinks(projectPath, gitDir, objDir); err != nil {
		return err
	}

	//TODO: LFS
	return nil
}

func (r *Repo) cloneProjectFallback(ctx context.Context, project *manifest.Project, projectPath, gitDir, objDir, remoteName, revision string, projectURL *url.URL) (returnErr error) {
	log.Printf("ABFS clone for %s failed, attempting fallback to git...", project.Name)

	// Clean up on exit if fallback fails completely
	defer func() {
		if returnErr != nil {
			_ = os.RemoveAll(projectPath)
			_ = os.RemoveAll(gitDir)
		}
	}()

	// 1. First try optimized fallback with default branch or upstream
	defaultRev := ""
	if r.flatMan != nil && r.flatMan.Default != nil {
		defaultRev = r.flatMan.Default.Revision
	}
	fallbackBranch, hasFallback := determineFallbackBranch(project.Upstream, defaultRev, revision)

	if hasFallback {
		if err := r.tryOptimizedFallback(ctx, project, projectPath, gitDir, objDir, remoteName, revision, fallbackBranch, projectURL); err == nil {
			return nil
		} else {
			log.Printf("Optimized fallback for %s failed (%v), falling back to full git clone...", project.Name, err)
		}
	}

	// 2. Full bare clone fallback with worktree
	log.Printf("Optimized fallback for %s failed, falling back to full git clone...", project.Name)
	_ = os.RemoveAll(projectPath)
	_ = os.RemoveAll(gitDir)

	if err := os.MkdirAll(projectPath, 0755); err != nil {
		return fmt.Errorf("failed to create project directory %s: %w", projectPath, err)
	}
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		return fmt.Errorf("failed to create git dir %s: %w", gitDir, err)
	}

	// Exclude project and gitDir from CASFS cache so objects/packfiles are not uploaded
	// All files will be backed by the scratch directory of the mount.
	if err := r.CASFS.SetExcluded(projectPath, true); err != nil {
		return fmt.Errorf("failed to exclude project dir %s from cache: %w", projectPath, err)
	}
	if err := r.CASFS.SetExcluded(gitDir, true); err != nil {
		return fmt.Errorf("failed to exclude git dir %s from cache: %w", gitDir, err)
	}

	if err := r.shellGit.GitCloneBareWithWorktree(ctx, gitDir, projectPath, projectURL.String(), remoteName, revision); err != nil {
		return fmt.Errorf("failed to git clone %s for %s: %w", revision, project.Name, err)
	}

	log.Printf("Checked out %s from git fallback.", project.Name)
	return nil
}

func (r *Repo) tryOptimizedFallback(ctx context.Context, project *manifest.Project, projectPath, gitDir, objDir, remoteName, revision, fallbackBranch string, projectURL *url.URL) error {
	_ = os.RemoveAll(projectPath)
	_ = os.RemoveAll(gitDir)

	if err := r.Git.Clone(ctx, casgit.CloneOptions{
		RemoteRepo:       projectURL.String(),
		Directory:        projectPath,
		GitDir:           gitDir,
		ObjectsDir:       objDir,
		Origin:           remoteName,
		Branch:           fallbackBranch,
		PrefetchIndices:  r.PrefetchIndices,
		PrefetchSymlinks: r.PrefetchSymlinks,
		Quiet:            true,
		SingleBranch:     true,
		NoTags:           true,
		DetachedHead:     true,
	}); err != nil {
		return fmt.Errorf("base clone failed: %w", err)
	}

	// Ensure worktree and symlinks are configured so git checkout FETCH_HEAD works into projectPath
	if err := r.ensureGitSymlinks(projectPath, gitDir, objDir); err != nil {
		return fmt.Errorf("configuring git symlinks: %w", err)
	}
	_ = r.shellGit.AddConfig(gitDir, "core.worktree", projectPath)

	fetchCmd := exec.CommandContext(ctx, r.shellGit.BinPath, "--git-dir="+gitDir, "fetch", remoteName, revision)
	if fetchErr := fetchCmd.Run(); fetchErr != nil {
		return fmt.Errorf("git fetch failed: %w", fetchErr)
	}

	checkoutCmd := exec.CommandContext(ctx, r.shellGit.BinPath, "--git-dir="+gitDir, "--work-tree="+projectPath, "checkout", "-f", "--detach", "FETCH_HEAD")
	if checkoutErr := checkoutCmd.Run(); checkoutErr != nil {
		return fmt.Errorf("git checkout failed: %w", checkoutErr)
	}

	log.Printf("Optimized git fallback for %s succeeded.", project.Name)
	return nil
}

func determineFallbackBranch(upstream, defaultRevision, revision string) (string, bool) {
	branch := ""
	if upstream != "" && !entities.IsHash(upstream) {
		branch = upstream
	} else if defaultRevision != "" && !entities.IsHash(defaultRevision) {
		branch = defaultRevision
	}
	if branch == "HEAD" {
		branch = ""
	}

	if revision != branch {
		return branch, true
	}
	if entities.IsHash(revision) {
		return "", true
	}
	return "", false
}

func (r *Repo) updateManifest(ctx context.Context, fallbackToGit bool) error {
	if strings.TrimPrefix(r.manifestBranch, "refs/heads/") == "" {
		return nil
	}
	gitDir := path.Join(r.dotRepo, "manifests.git")
	objDir := path.Join(gitDir, "objects")
	// origin should be the remote name because manifest itself couldn't specify remote name
	gitRepo := casgit.NewGitRepo(r.Git, r.manifestsDir, gitDir, objDir)
	trackingBranch := strings.TrimPrefix(r.manifestBranch, "refs/heads/")
	if strings.HasPrefix(trackingBranch, "refs/tags/") || entities.IsHash(trackingBranch) || trackingBranch == "HEAD" {
		trackingBranch = ""
	}
	err := r.updateGitRepo(ctx, gitRepo, "manifests", r.manifestsDir, gitDir, objDir, "origin", r.manifestBranch, trackingBranch, nil, SyncOpts{})
	if err != nil && fallbackToGit {
		log.Printf("ABFS update for manifests failed (%v), falling back to git...", err)
		if fetchErr := r.shellGit.Fetch(gitDir); fetchErr != nil {
			log.Printf("Warning: git fetch fallback for manifests failed: %v", fetchErr)
		}
		return r.shellGit.Checkout(r.manifestsDir, r.manifestBranch)
	}
	return err
}

func (r *Repo) updateProject(ctx context.Context, project *manifest.Project, remote *manifest.Remote, workDir, gitDir, objDir, remoteName, revision string, opts SyncOpts) error {
	gitObjects := filepath.Join(gitDir, "objects")
	if info, statErr := os.Lstat(gitObjects); statErr == nil && info.IsDir() {
		if err := r.setExcluded(gitObjects, true); err != nil {
			return fmt.Errorf("excluding %s: %w", gitObjects, err)
		}
		objDir = gitObjects
	} else if statErr != nil && !entities.IsNotExist(statErr) {
		return statErr
	}
	gitRepo := casgit.NewGitRepo(r.Git, workDir, gitDir, objDir)
	trackingBranch := r.projectTrackingBranch(project, remote, revision)
	trackingRefs := r.projectTrackingRefs(project, remote, remoteName, revision)
	err := r.updateGitRepo(ctx, gitRepo, project.Name, workDir, gitDir, objDir, remoteName, revision, trackingBranch, trackingRefs, opts)
	if err != nil && opts.FallbackToGit {
		log.Printf("ABFS update for %s failed (%v), falling back to git...", project.Name, err)
		if symErr := r.ensureGitSymlinks(workDir, gitDir, objDir); symErr != nil {
			return symErr
		}
		if fetchErr := r.shellGit.Fetch(gitDir); fetchErr != nil {
			log.Printf("Warning: git fetch fallback for %s failed: %v", project.Name, fetchErr)
		}
		return r.shellGit.Checkout(workDir, revision)
	}
	return err
}

func (r *Repo) updateGitRepo(ctx context.Context, gitRepo *casgit.GitRepo, projectName, workDir, gitDir, objDir, remoteName, revision, trackingBranch string, trackingRefs []string, opts SyncOpts) error {
	if err := gitRepo.Load(); err != nil {
		return fmt.Errorf("failed to load git repo: %w", err)
	}

	if trackingBranch != "" {
		fetchKey := fmt.Sprintf("remote.%s.fetch", remoteName)
		wildcardSpec := fmt.Sprintf("refs/heads/*:refs/remotes/%s/*", remoteName)
		if specs, err := gitRepo.GetAllConfig(fetchKey); err == nil && len(specs) == 1 && strings.TrimPrefix(specs[0], "+") == wildcardSpec {
			singleSpec := fmt.Sprintf("refs/heads/%s:refs/remotes/%s/%s", trackingBranch, remoteName, trackingBranch)
			if err := gitRepo.SetConfig(fetchKey, singleSpec); err != nil {
				log.Printf("warning: failed to update %s for %s: %v", fetchKey, projectName, err)
			}
		}
	}

	fetchOpts := casgit.FetchOptions{
		Remote:       remoteName,
		TrackingRefs: trackingRefs,
		GitDir:       gitDir,
		ObjectDir:    objDir,
		NoTags:       true,
		Quiet:        true,
	}
	if entities.IsHash(revision) {
		fetchOpts.Commit = entities.NewHash(revision)
	} else if strings.HasPrefix(revision, "refs/tags/") {
		tag := strings.TrimPrefix(revision, "refs/tags/")
		fetchOpts.RefSpecs = []string{fmt.Sprintf("+refs/tags/%s:refs/tags/%s", tag, tag)}
	} else {
		branch := strings.TrimPrefix(revision, "refs/heads/")
		fetchOpts.RefSpecs = []string{fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", branch, remoteName, branch)}
	}

	fetch := &casgit.GitFetch{
		FetchOptions: fetchOpts,
		GitRepo:      gitRepo,
	}

	if err := fetch.Fetch(ctx); err != nil {
		return fmt.Errorf("failed to fetch project %s: %w", projectName, err)
	}

	if !entities.IsHash(revision) {
		if strings.HasPrefix(revision, "refs/tags/") {
			revision = fmt.Sprintf("refs/tags/%s", strings.TrimPrefix(revision, "refs/tags/"))
		} else {
			revision = strings.TrimPrefix(revision, "refs/heads/")
			revision = fmt.Sprintf("refs/remotes/%s/%s", remoteName, revision)
		}
	}

	localCommits := []string{}
	localBranchName := ""

	if !gitRepo.IsDetached() {
		if branch, err := gitRepo.CurrentBranch(); err == nil {
			localBranchName = branch.Name
			localCommits, err = gitRepo.LocalCommits(localBranchName)
			if err != nil {
				return err
			}
		}
	}

	hasUncommited, err := gitRepo.HasUncommitedChanges()
	if err != nil {
		return fmt.Errorf("failed to check uncommitted changes for project %s: %w", projectName, err)
	}

	// failed if there there are uncommited files on a branch
	if localBranchName != "" && hasUncommited {
		return fmt.Errorf("project %s contains uncommitted changes", projectName)
	}

	if localBranchName != "" && len(localCommits) > 0 {
		baseCommit, err := gitRepo.RevParse(localCommits[0] + "^")
		if err == nil {
			revCommit, err := gitRepo.RevParse(revision)
			if err == nil && baseCommit == revCommit {
				// Upstream has no new commits, keep local branch and local commits as-is.
				return r.ensureGitSymlinks(workDir, gitDir, objDir)
			}
		}

		if !opts.Rebase {
			return fmt.Errorf("branch %s has %d local commits and is behind %s; use --rebase to rebase or fix manually", localBranchName, len(localCommits), revision)
		}
	}

	checkout := &casgit.GitCheckout{
		CheckoutOptions: casgit.CheckoutOptions{
			Target:    revision,
			GitDir:    gitDir,
			ObjectDir: objDir,
			WorkDir:   workDir,
			Detach:    true,
			Force:     true,
			Quiet:     true,
		},
		GitRepo: gitRepo,
	}

	if err := checkout.Checkout(ctx); err != nil {
		return fmt.Errorf("failed to checkout project %s at %s: %w", projectName, revision, err)
	}

	// Ensure the .git and objects symlinks are in place and excluded (idempotent).
	if err := r.ensureGitSymlinks(workDir, gitDir, objDir); err != nil {
		return err
	}

	if localBranchName != "" {
		// Just hard reset if there are no rebase flag
		if len(localCommits) > 0 && opts.Rebase {
			if err := gitRepo.RebaseCommitsOnto(projectName, localCommits, revision); err != nil {
				return err
			}
		}

		if err := gitRepo.UpdateLocalBranchToHead(projectName, localBranchName); err != nil {
			return err
		}
	}

	return nil
}

func (r *Repo) createSymlinks(project *manifest.Project) error {
	for _, link := range project.Linkfile {
		target := path.Join(project.GetPath(), link.Src)
		sym := path.Join(r.repoRoot, link.Dest)
		if err := r.symlink(target, sym, false); err != nil {
			if entities.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("cannot create symlink %s pointing to %s: %w", sym, target, err)
		}
	}
	return nil
}

func (r *Repo) linkShareableDir(project *manifest.Project) error {
	repoShareableDirs := []string{
		"hooks",
		"rr-cache",
		"objects",
	}

	for _, dir := range repoShareableDirs {
		old := path.Join(r.projectObjectsPath(project), dir)
		newPath := path.Join(r.projectDotGitPath(project), dir)

		if _, err := os.Stat(old); err != nil {
			if entities.IsNotExist(err) {
				continue
			}
			return err
		}

		if dir == "objects" {
			info, err := os.Lstat(newPath)
			if err != nil && !entities.IsNotExist(err) {
				return err
			}
			if err == nil && info.IsDir() {
				if err := r.setExcluded(newPath, true); err != nil {
					return fmt.Errorf("excluding %s: %w", newPath, err)
				}
				continue
			}
		}

		rel, err := filepath.Rel(filepath.Dir(newPath), old)
		if err != nil {
			return err
		}

		if existing, err := os.Readlink(newPath); err == nil && existing == rel {
			if dir == "objects" {
				if err := r.setExcluded(newPath, true); err != nil {
					return fmt.Errorf("excluding %s: %w", newPath, err)
				}
			}
			continue
		}

		if err := os.RemoveAll(newPath); err != nil {
			return err
		}
		if err := os.Symlink(rel, newPath); err != nil {
			return err
		}
		if dir == "objects" {
			if err := r.setExcluded(newPath, true); err != nil {
				return fmt.Errorf("excluding %s: %w", newPath, err)
			}
		}
	}
	return nil
}

func (r *Repo) copyFiles(project *manifest.Project) error {
	for _, copyFile := range project.Copyfile {
		srcFilePath := path.Join(r.repoRoot, project.GetPath(), copyFile.Src)
		dstFilePath := path.Join(r.repoRoot, copyFile.Dest)

		dstDir := path.Dir(dstFilePath)
		if err := os.MkdirAll(dstDir, 0755); err != nil {
			return fmt.Errorf("cannot create dir %s: %w", dstDir, err)
		}

		stat, err := r.CASFS.HashStat(srcFilePath)
		if err != nil {
			// If file exists on disk (e.g. from git fallback), copy using standard file I/O
			if content, readErr := os.ReadFile(srcFilePath); readErr == nil {
				if writeErr := os.WriteFile(dstFilePath, content, 0644); writeErr != nil {
					return fmt.Errorf("cannot write copyfile %s: %w", dstFilePath, writeErr)
				}
				continue
			}
			if entities.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("cannot stat source file of copyfile %s: %w", srcFilePath, err)
		}

		if err := os.Remove(dstFilePath); err != nil && !entities.IsNotExist(err) {
			return fmt.Errorf("cannot remove existing copyfile %s: %w", dstFilePath, err)
		}

		if err := r.CASFS.Mknod(dstFilePath, stat.Mode, 0); err != nil {
			return fmt.Errorf("cannot create the target file of copyfile %s: %w", dstFilePath, err)
		}

		if err = r.CASFS.SetHashSize(dstFilePath, stat.Hash, stat.Size); err != nil {
			return fmt.Errorf("cannot set attribute from %s to %s: %w", srcFilePath, dstFilePath, err)
		}
	}
	return nil
}

func (r *Repo) ensureGitSymlinks(workDir, gitDir, objDir string) error {
	dotGit := filepath.Join(workDir, ".git")
	if filepath.Clean(gitDir) != filepath.Clean(dotGit) {
		info, err := os.Lstat(dotGit)
		if err != nil && !entities.IsNotExist(err) {
			return err
		}
		if err == nil && info.IsDir() {
			if err := r.setExcluded(dotGit, true); err != nil {
				return fmt.Errorf("excluding %s: %w", dotGit, err)
			}
		} else if err := r.symlink(gitDir, dotGit, true); err != nil {
			return err
		}
	}
	gitObjects := filepath.Join(gitDir, "objects")
	if filepath.Clean(objDir) != filepath.Clean(gitObjects) {
		info, err := os.Lstat(gitObjects)
		if err != nil && !entities.IsNotExist(err) {
			return err
		}
		if err == nil && info.IsDir() {
			if err := r.setExcluded(gitObjects, true); err != nil {
				return fmt.Errorf("excluding %s: %w", gitObjects, err)
			}
		} else if _, err := os.Stat(objDir); err == nil {
			if err := r.symlink(objDir, gitObjects, true); err != nil {
				return err
			}
		} else if !entities.IsNotExist(err) {
			return fmt.Errorf("stat objects dir: %w", err)
		}
	}
	return nil
}

func (r *Repo) setExcluded(path string, excluded bool) error {
	if r.CASFS != nil {
		return r.CASFS.SetExcluded(path, excluded)
	}
	return bindcas.SetExcluded(path, excluded)
}

func (r *Repo) symlink(target, path string, exclude bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.repoRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if absTarget == absPath {
		if exclude {
			if err := r.setExcluded(path, true); err != nil {
				return fmt.Errorf("excluding %s: %w", path, err)
			}
		}
		return nil
	}
	rel, err := filepath.Rel(filepath.Dir(absPath), absTarget)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.IsDir() {
			return fmt.Errorf("cannot replace directory %s with symlink to %s: %w", path, target, entities.ErrEntryADirectory)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			existing, rerr := os.Readlink(path)
			if rerr != nil {
				return rerr
			}
			if existing == rel {
				if exclude {
					if err := r.setExcluded(path, true); err != nil {
						return fmt.Errorf("excluding %s: %w", path, err)
					}
				}
				return nil
			}
		}
		// path exists as a non-directory entry; remove it so we can replace it.
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !entities.IsNotExist(err) {
		return err
	}

	if err := os.Symlink(rel, path); err != nil {
		return err
	}
	if exclude {
		if err := r.setExcluded(path, true); err != nil {
			return fmt.Errorf("excluding %s: %w", path, err)
		}
	}
	return nil
}

func (r *Repo) createCommitHook(project *manifest.Project) error {
	target := path.Join(r.projectObjectsPath(project), "hooks", "commit-msg")
	if _, err := os.Stat(target); err == nil {
		return nil
	} else if !entities.IsNotExist(err) {
		return fmt.Errorf("cannot check existence of target file of hook %s: %w", target, err)
	}

	source := path.Join(r.dotRepo, "repo", "hooks", "commit-msg")
	if _, err := os.Stat(source); entities.IsNotExist(err) {
		return nil
	}
	hash, err := r.CASFS.Hash(source)
	if err != nil {
		return fmt.Errorf("cannot geth hash of %s: %w", target, err)
	}

	if err := os.MkdirAll(path.Dir(target), 0755); err != nil {
		return err
	}
	if err := r.CASFS.Mknod(target, entities.FileModeExecutable, 0); err != nil {
		return fmt.Errorf("cannot create the target file of copyfile %s: %w", target, err)
	}

	return r.CASFS.SetHash(target, hash)
}
