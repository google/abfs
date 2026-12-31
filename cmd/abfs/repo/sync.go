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

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"github.com/google/abfs/abfsrepo"
	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/optflags"
	"github.com/google/abfs/shared/instance"
)

type syncCmd struct {
	*repoCmd
	abfsrepo.SyncOpts

	manifestName string

	repo *abfsrepo.Repo
}

func newSyncCmd(c *repoCmd) *syncCmd {
	return &syncCmd{repoCmd: c}
}

func (c *syncCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "sync",
		Usage: "[options] [<project>...]",
		Desc:  `Update working tree to the latest revision`,
	}
}

func (c *syncCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.IntVarP(&c.Jobs, "jobs", "j", 0, "Number of jobs to run in parallel. Zero uses the number of CPU cores")
	fl.BoolVar(&c.Rebase, "rebase", false, "Rebase local commits on top of new upstream")
	optflags.OptBool(fl, &c.SmartSync, smartSyncFlag, "s", "Sync to a known good revision as specified by the manifest server")
	optflags.OptBoolNegated(fl, &c.SmartSync, noSmartSyncFlag, "", "Disable smart sync and sync to ToT instead")
	optflags.OptBoolNegated(fl, &c.SmartSync, headFlag, "", "Alias for --no-smart-sync")
	fl.StringVarP(&c.SmartTag, "smart-tag", "t", "", "Sync to a tag as specified by the manifest server")
	fl.StringVarP(&c.ManifestServerUsername, "manifest-server-username", "u", "", "Username to authenticate with the manifest server")
	fl.StringVarP(&c.ManifestServerPassword, "manifest-server-password", "p", "", "Password to authenticate with the manifest server")
	fl.BoolVar(&c.FallbackToGit, "fallback-to-git", false, "Fallback to git operation directly if mount fails on a project.")
	fl.BoolVarP(&c.LocalOnly, "local-only", "l", false, "Keep the existing smart sync manifest instead of fetching a new one")
	fl.StringVarP(&c.manifestName, "manifest-name", "m", "", "Temporary manifest to use for this sync (only disables default smart sync)")

	// Placeholder flags to accept all git-repo sync flags
	fl.Int("jobs-network", 0, "")
	fl.Int("jobs-checkout", 0, "")
	fl.Bool("fail-fast", false, "")
	fl.Bool("force-sync", false, "")
	fl.Bool("force-checkout", false, "")
	fl.Bool("force-remove-dirty", false, "")
	fl.Bool("no-manifest-update", false, "")
	fl.Bool("nmu", false, "")
	fl.Bool("interleaved", false, "")
	fl.Bool("no-interleaved", false, "")
	fl.BoolP("network-only", "n", false, "")
	fl.BoolP("detach", "d", false, "")
	fl.BoolP("current-branch", "c", false, "")
	fl.Bool("no-current-branch", false, "")
	fl.StringP("groups", "g", "", "")
	fl.Bool("clone-bundle", false, "")
	fl.Bool("no-clone-bundle", false, "")
	fl.Bool("recurse-submodules", false, "")
	fl.Bool("no-recurse-submodules", false, "")
	fl.Bool("fetch-submodules", false, "")
	fl.Bool("no-fetch-submodules", false, "")
	fl.Bool("use-superproject", false, "")
	fl.Bool("no-use-superproject", false, "")
	fl.String("superproject-revision", "", "")
	fl.Bool("tags", false, "")
	fl.Bool("no-tags", false, "")
	fl.Bool("optimized-fetch", false, "")
	fl.Int("retry-fetches", 0, "")
	fl.Bool("prune", false, "")
	fl.Bool("no-prune", false, "")
	fl.Bool("auto-gc", false, "")
	fl.Bool("no-auto-gc", false, "")
	fl.BoolP("force-broken", "f", false, "")
	fl.Bool("no-repo-verify", false, "")
	fl.Bool("repo-upgraded", false, "")
	fl.Bool("verify", false, "")
	fl.Bool("no-verify", false, "")
	fl.BoolP("verbose", "v", false, "")
	fl.BoolP("quiet", "q", false, "")
	fl.Bool("outer-manifest", false, "")
	fl.Bool("no-outer-manifest", false, "")
	fl.Bool("this-manifest-only", false, "")
	fl.Bool("no-this-manifest-only", false, "")
	fl.Bool("all-manifests", false, "")

	// Hidden wrapper flags passed when older abfs.py falls back to sys.argv[2:] on repo aliases.
	fl.String("wrapper-version", "", "")
	_ = fl.MarkHidden("wrapper-version")
	fl.String("wrapper-path", "", "")
	_ = fl.MarkHidden("wrapper-path")
	fl.String("repo-dir", "", "")
	_ = fl.MarkHidden("repo-dir")
}

func (c *syncCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	if fl.Changed("wrapper-version") || fl.Changed("wrapper-path") || fl.Changed("repo-dir") {
		// Older repo wrappers (.repo/repo/abfs.py) pass the original repo
		// command line through, e.g. `--wrapper-version=... -- <alias> ...`
		// for a sync alias. Run it like `abfs repo <alias> ...`.
		repoRoot := currentRepoRoot()
		if repoDir, _ := fl.GetString("repo-dir"); repoDir != "" {
			repoRoot = filepath.Dir(filepath.Clean(repoDir))
		}
		name, args := wrapperCommand(fl.Args())
		return c.execSubcommand(ctx, repoRoot, name, args)
	}

	implementedFlags := map[string]bool{
		"jobs":                     true,
		"rebase":                   true,
		"smart-sync":               true,
		"no-smart-sync":            true,
		"head":                     true,
		"local-only":               true,
		"manifest-name":            true,
		"smart-tag":                true,
		"manifest-server-username": true,
		"manifest-server-password": true,
		"fallback-to-git":          true,
		"wrapper-version":          true,
		"wrapper-path":             true,
		"repo-dir":                 true,
	}
	fl.Visit(func(f *pflag.Flag) {
		if !implementedFlags[f.Name] {
			log.Printf("warning: flag --%s is not implemented in abfs repo sync yet", f.Name)
		}
	})

	c.ExplicitManifest = c.manifestName != ""

	if c.Jobs == 0 {
		c.Jobs = runtime.NumCPU()
	}
	return c.exec(ctx, fl.Args())
}

// wrapperCommand returns the repo subcommand or alias name and its arguments
// from the arguments a repo wrapper passed after its own flags. Without a
// name, the arguments are for sync.
func wrapperCommand(args []string) (string, []string) {
	for i, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			return arg, append(slices.Clone(args[:i]), args[i+1:]...)
		}
	}
	return "sync", args
}

func (c *syncCmd) exec(ctx context.Context, projects []string) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}

	cleanup, err := c.setupCAS()
	if err != nil {
		return err
	}
	defer cleanup()

	opts := abfsrepo.RepoOpts{
		Store:            c.Store,
		Git:              c.casgit,
		CASFS:            c.casfs,
		Client:           c.client,
		PrefetchIndices:  c.Config.GitPrefetchIndices,
		PrefetchSymlinks: c.Config.GitPrefetchSymlinks,
	}
	repo, err := abfsrepo.NewRepo(opts, dir)
	if errors.Is(err, abfsrepo.ErrNotRepo) {
		return clierr.CLIErr(`error: command 'sync' requires repo to be installed first.
        Use "repo init" to install it here.`)
	}
	if err != nil {
		return err
	}
	c.repo = repo

	if err := repo.Load(ctx); err != nil {
		return err
	}

	if c.Config != nil {
		if len(c.SyncBranch) == 0 {
			c.SyncBranch = c.Config.SyncBranch
		}
		if c.Config.AuthType == instance.AuthTypeGCPSA {
			c.DisableDefaultSmartSync = true
		}
	}

	if err := repo.Sync(ctx, projects, c.SyncOpts); err != nil {
		return err
	}

	if err := c.writeABFSArgs(repo); err != nil {
		return fmt.Errorf("failed to write abfs args: %w", err)
	}

	if err := c.createMountDetailsSym(repo); err != nil {
		return fmt.Errorf("failed to create symlink for mount details file: %w", err)
	}

	if err := binding.PrefetchDirs(c.Config.SyncPrefetchDirs, c.Cacheman, binding.ContentPrefetchPriority); err != nil {
		log.Printf("Content prefetch failed: %v", err)
	}

	if c.Config.SyncAutoSetup {
		if err := c.autoSetup(ctx); err != nil {
			return clierr.CLIErr("auto-setup failed: %v", err)
		}
	}

	if err := c.client.TriggerKeepAliveScan(); err != nil {
		log.Printf("Failed to trigger keep-alive scan: %v", err)
	}

	if notice := repo.ManifestNotice(); notice != "" {
		fmt.Println()
		fmt.Println(notice)
	}

	fmt.Println("\nrepo sync has finished successfully.")

	return nil
}

func (c *syncCmd) autoSetup(ctx context.Context) error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"setup", "."}
	if c.client.Root() != c.repo.Root() {
		chroot, err := filepath.Rel(c.client.Root(), c.repo.Root())
		if err != nil {
			return err
		}

		args = append(args, "--chroot", chroot)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to auto-setup: %v", err)
	}
	fmt.Println("ABFS setup completed successfully.")
	return nil
}
