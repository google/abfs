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
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/manifest"

	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/entities"
)

type SyncOpts struct {
	Jobs                    int
	Rebase                  bool
	SmartSync               *bool
	SmartTag                string
	SyncBranch              map[string]string
	ExplicitManifest        bool
	LocalOnly               bool
	DisableDefaultSmartSync bool
	ManifestServerUsername  string
	ManifestServerPassword  string
	FallbackToGit           bool
}

func (r *Repo) Sync(ctx context.Context, projectsToSync []string, opts SyncOpts) error {
	defer func() {
		if err := r.writeRepoFiles(); err != nil {
			fmt.Printf("Error writing repo files: %v\n", err)
		}
	}()

	overridePath := r.smartSyncOverridePath()
	reuseOverride := false
	if opts.LocalOnly && opts.SmartSync == nil && opts.SmartTag == "" && !opts.ExplicitManifest {
		if _, err := os.Stat(overridePath); err == nil {
			reuseOverride = true
		}
	}
	if !reuseOverride {
		if err := r.removeSmartSyncOverride(); err != nil {
			return err
		}
	}

	if err := r.fetchManifest(ctx, opts.FallbackToGit); err != nil {
		return err
	}

	if err := r.Load(ctx); err != nil {
		return err
	}

	var manifestPref *bool
	if d := r.flatMan.Default; d != nil && d.SyncSmartSync != "" {
		if v, ok := parseConfigBool(d.SyncSmartSync); ok {
			manifestPref = &v
		} else {
			log.Printf("warning: invalid sync-smartsync value %q in manifest", d.SyncSmartSync)
		}
	}
	hasManifestServer := r.flatMan.ManifestServer != nil && r.flatMan.ManifestServer.URL != ""
	smartSync, err := resolveSmartSync(opts, r.checkoutSmartSyncPref(), userSmartSyncPref(), manifestPref, hasManifestServer)
	if err != nil {
		return err
	}

	// Apply smart manifest if requested
	if smartSync || opts.SmartTag != "" {
		if err := r.applyAndLoadSmartManifest(ctx, smartSync, opts); err != nil {
			return err
		}
	}

	return r.sync(ctx, projectsToSync, opts)
}

func (r *Repo) applyAndLoadSmartManifest(ctx context.Context, smartSync bool, opts SyncOpts) error {
	if err := r.applySmartManifest(ctx, smartSync, opts); err != nil {
		return fmt.Errorf("failed to apply smart manifest: %w", err)
	}
	// Re-load the manifest after applying the smart one (which will now load the override)
	if err := r.Load(ctx); err != nil {
		return fmt.Errorf("failed to load smart manifest: %w", err)
	}
	return nil
}

func (r *Repo) removeSmartSyncOverride() error {
	if err := os.Remove(r.smartSyncOverridePath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove smart sync override: %w", err)
	}
	return nil
}

func (r *Repo) sync(ctx context.Context, projectsToSync []string, opts SyncOpts) error {
	if len(projectsToSync) == 0 {
		projectsToSync = slices.Collect(maps.Keys(r.projectsByPath))
	}

	// Projects are synced by path: a name listed at several paths is checked out at each of them.
	toSync := make(map[string]struct{}, len(projectsToSync))
	for _, t := range projectsToSync {
		if _, ok := r.projectsByPath[t]; ok {
			toSync[t] = struct{}{}
			continue
		}
		if projects, ok := r.projectsByName[t]; ok {
			for _, p := range projects {
				toSync[p.GetPath()] = struct{}{}
			}
			continue
		}

		if relPath, err := r.RelativeToRoot(t); err == nil {
			if _, ok := r.projectsByPath[relPath]; ok {
				toSync[relPath] = struct{}{}
				continue
			}
		}

		return fmt.Errorf("project %s not found", t)
	}

	// The paths of one name share the objects directory .repo/project-objects/<name>.git, so they
	// are synced one after another, as repo does.
	byName := make(map[string][]*manifest.Project)
	for p := range toSync {
		project := r.projectsByPath[p]
		byName[project.Name] = append(byName[project.Name], project)
	}

	if err := r.syncRemoves(); err != nil {
		return err
	}

	progress := NewProgress("Syncing:", len(toSync))
	defer progress.Stop()

	var lock sync.Mutex
	var failedErrors []error
	var failedProjects []string
	grp, ctx := errgroup.WithContext(ctx)
	limit := opts.Jobs
	if limit <= 0 {
		limit = runtime.NumCPU()
	}
	grp.SetLimit(limit)
	for _, projects := range byName {
		slices.SortFunc(projects, func(a, b *manifest.Project) int { return strings.Compare(a.GetPath(), b.GetPath()) })
		grp.Go(func() error {
			for _, project := range projects {
				progress.StartTask(project.GetPath())
				err := r.syncProject(ctx, project, opts)
				progress.EndTask(project.GetPath(), err == nil)
				lock.Lock()
				if err != nil {
					failedErrors = append(failedErrors, fmt.Errorf("project %s: %w", project.GetPath(), err))
					failedProjects = append(failedProjects, project.GetPath())
				} else {
					r.curProjects[project.GetPath()] = struct{}{}
				}
				lock.Unlock()
			}
			return nil
		})
	}

	if err := grp.Wait(); err != nil {
		return err
	}

	if len(failedProjects) > 0 {
		for _, e := range failedErrors {
			fmt.Fprintf(os.Stderr, "%s\n", e)
		}
		fmt.Fprintf(os.Stderr, "error: Exited sync due to syncing errors\n")
		fmt.Fprintf(os.Stderr, "Failing projects:\n")
		for _, p := range failedProjects {
			fmt.Fprintf(os.Stderr, "%s\n", p)
		}
		return clierr.CLIErr("failed to sync projects")
	}

	return nil
}

func (r *Repo) syncRemoves() error {
	if err := r.syncProjectRemoves(); err != nil {
		return err
	}
	if err := r.syncCopyFileRemoves(); err != nil {
		return err
	}
	if err := r.syncLinkFileRemoves(); err != nil {
		return err
	}
	return nil
}

func (r *Repo) syncProjectRemoves() error {
	toRemove := make([]string, 0)
	for p := range r.curProjects {
		if _, ok := r.projectsByPath[p]; !ok {
			toRemove = append(toRemove, p)
		}
	}
	if len(toRemove) == 0 {
		return nil
	}

	slices.SortFunc(toRemove, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(b, a)
	})

	activeObjDirs := make(map[string]struct{}, len(r.projectsByName))
	for _, proj := range r.projectsByName {
		activeObjDirs[filepath.Clean(r.projectObjectsPath(proj))] = struct{}{}
	}
	projectsDirRoot := filepath.Clean(path.Join(r.dotRepo, repoProjectsDir))
	projectsObjDirRoot := filepath.Clean(path.Join(r.dotRepo, repoProjectsObjDir))

	for _, p := range toRemove {
		workDir := path.Join(r.repoRoot, p)
		if err := r.Client.RemoveGitRepo(workDir); err != nil {
			return err
		}

		gitDir := path.Join(r.dotRepo, repoProjectsDir, fmt.Sprintf("%s.git", p))
		objProjDir := resolveProjectObjectsDir(gitDir, projectsObjDirRoot, p)

		if err := os.RemoveAll(workDir); err != nil {
			return err
		}
		removeEmptyParents(filepath.Dir(workDir), r.repoRoot)

		if err := os.RemoveAll(gitDir); err != nil {
			return err
		}
		removeEmptyParents(filepath.Dir(gitDir), projectsDirRoot)

		if objProjDir != "" && strings.HasPrefix(objProjDir, projectsObjDirRoot+string(os.PathSeparator)) {
			if _, inUse := activeObjDirs[objProjDir]; !inUse {
				if err := os.RemoveAll(objProjDir); err != nil {
					return err
				}
				removeEmptyParents(filepath.Dir(objProjDir), projectsObjDirRoot)
			}
		}

		delete(r.curProjects, p)
	}
	return nil
}

func resolveProjectObjectsDir(gitDir, projectsObjDirRoot, projectPath string) string {
	for _, sub := range []string{"objects", "hooks"} {
		target, err := os.Readlink(filepath.Join(gitDir, sub))
		if err != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(filepath.Join(gitDir, sub)), target)
		}
		return filepath.Clean(filepath.Dir(target))
	}
	return filepath.Clean(path.Join(projectsObjDirRoot, fmt.Sprintf("%s.git", projectPath)))
}

func removeEmptyParents(dir, stopAt string) {
	stopAt = filepath.Clean(stopAt)
	for d := filepath.Clean(dir); d != stopAt && d != "." && d != "/"; d = filepath.Dir(d) {
		if !strings.HasPrefix(d, stopAt+string(os.PathSeparator)) {
			break
		}
		if err := os.Remove(d); err != nil {
			break
		}
	}
}

func (r *Repo) syncCopyFileRemoves() error {
	oldCopyFiles := maps.Clone(r.curCopyFiles)

	for _, p := range r.projectsByPath {
		for _, c := range p.Copyfile {
			delete(oldCopyFiles, c.Dest)
		}
	}

	for c := range oldCopyFiles {
		if err := os.Remove(path.Join(r.repoRoot, c)); err != nil {
			if !entities.IsNotExist(err) {
				return err
			}
		}
		delete(r.curCopyFiles, c)
	}

	return nil
}

func (r *Repo) syncLinkFileRemoves() error {
	oldLinkFiles := maps.Clone(r.curLinkFiles)

	for _, p := range r.projectsByPath {
		for _, c := range p.Linkfile {
			delete(oldLinkFiles, c.Dest)
		}
	}

	for c := range oldLinkFiles {
		if err := os.Remove(path.Join(r.repoRoot, c)); err != nil {
			if !entities.IsNotExist(err) {
				return err
			}
		}
		delete(r.curLinkFiles, c)
	}

	return nil
}

func (r *Repo) syncProject(ctx context.Context, project *manifest.Project, opts SyncOpts) error {
	if err := r.cloneProject(ctx, project, opts); err != nil {
		return err
	}

	if err := r.createCommitHook(project); err != nil {
		return fmt.Errorf("failed to create symlink for commit-msg hook: %w", err)
	}

	if err := r.linkShareableDir(project); err != nil {
		return fmt.Errorf("error while link repo shareable dir: %w", err)
	}

	if err := r.createSymlinks(project); err != nil {
		return fmt.Errorf("error while creating the manifest symlinks: %w", err)
	}

	if err := r.copyFiles(project); err != nil {
		return fmt.Errorf("error while creating the manifest copyfiles: %w", err)
	}

	return nil
}
