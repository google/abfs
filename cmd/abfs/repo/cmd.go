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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"github.com/google/abfs/abfsrepo"
	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/daemon"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/entities"
)

type repoCmd struct {
	*root.RootCmd
	*cmd.ConfigProvider
	*cmd.StoreProvider
	*cmd.CachemanProvider

	client *binding.Client
	casfs  bindcas.CASFS
	casgit *casgit.CASGit
}

func NewCmd(rootCmd *root.RootCmd) *repoCmd {
	return &repoCmd{
		RootCmd: rootCmd,
	}
}

func (c *repoCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:        "repo",
		Usage:       "<command> <args>...",
		Desc:        `Commands for managing workspaces`,
		Subcommands: c.subcommands(),
		RawArgs:     true,
	}
}

func (c *repoCmd) RegisterFlags(fl *pflag.FlagSet) {
}

func (c *repoCmd) subcommands() []cmd.ABFSCmd {
	return []cmd.ABFSCmd{
		newInitCmd(c),
		newSyncCmd(c),
	}
}

func (c *repoCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	if fl.NArg() == 0 || strings.HasPrefix(fl.Arg(0), "-") {
		return clierr.NoSubcommandErr(fl)
	}
	return c.execSubcommand(ctx, currentRepoRoot(), fl.Arg(0), fl.Args()[1:])
}

func currentRepoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	root, err := abfsrepo.FindRepoRoot(wd)
	if err != nil {
		return ""
	}
	return root
}

func (c *repoCmd) findSubcommand(name string) (cmd.ABFSCmd, cmd.CmdSpec) {
	for _, s := range c.subcommands() {
		spec := s.Spec()
		if spec.Name == name || slices.Contains(spec.Aliases, name) {
			return s, spec
		}
	}
	return nil, cmd.CmdSpec{}
}

func (c *repoCmd) parseSubcommand(repoRoot, name string, args []string) (cmd.ABFSCmd, *pflag.FlagSet, error) {
	sub, spec := c.findSubcommand(name)
	if sub == nil {
		value, ok := abfsrepo.LookupAlias(repoRoot, name)
		if !ok {
			return nil, nil, clierr.CLIErr("abfs repo: '%s' is not a repo command.", name)
		}
		subName, aliasArgs, err := abfsrepo.SplitAlias(value)
		if err != nil {
			return nil, nil, clierr.CLIErr("abfs repo: bad alias '%s' (%q): %v", name, value, err)
		}
		sub, spec = c.findSubcommand(subName)
		if sub == nil {
			return nil, nil, clierr.CLIErr("abfs repo: alias '%s' expands to '%s', which is not a repo command.", name, subName)
		}
		args = append(aliasArgs, args...)
	}

	fullName := "abfs repo " + spec.Name
	subFl := pflag.NewFlagSet(fullName, pflag.ContinueOnError)
	subFl.SetOutput(os.Stderr)
	subFl.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s %s\n\nDescription: %s\n", fullName, spec.Usage, spec.Desc)
		if subFl.HasFlags() {
			fmt.Fprintf(os.Stderr, "\n%s flags:\n%s", fullName, subFl.FlagUsages())
		}
	}
	sub.RegisterFlags(subFl)
	if err := subFl.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return nil, nil, err
		}
		return nil, nil, clierr.CLIUsage(subFl, "%v", err)
	}
	return sub, subFl, nil
}

func (c *repoCmd) execSubcommand(ctx context.Context, repoRoot, name string, args []string) error {
	sub, subFl, err := c.parseSubcommand(repoRoot, name, args)
	if errors.Is(err, pflag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	return sub.Exec(ctx, subFl)
}

func (c *repoCmd) setupCAS() (func(), error) {
	client, err := binding.NewClient(".", entities.ABFSSocketFileName, c.Config.CacheDir, c.Config.LocalOnly, c.Config.FetchTimeout)
	if err != nil {
		return nil, clierr.CLIErr("Current directory is not on a CASFS mount.")
	}
	c.client = client
	c.casgit = casgit.NewWithClient(client, c.Cacheman)
	c.casfs = bindcas.NewExternalCASFS(c.client.Root())
	return func() {
		err := client.Close()
		if err != nil {
			log.Printf("Failed to close client: %v", err)
		}
	}, nil
}

func (c *repoCmd) writeABFSArgs(repo *abfsrepo.Repo) error {
	data := map[string]string{
		"ABFS_INSTANCE": c.Instance.Name,
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	argsPath := filepath.Join(repo.Root(), ".repo", "repo", "abfs_args.json")
	if err := os.WriteFile(argsPath, b, 0644); err != nil {
		return err
	}
	return bindcas.SetExcluded(argsPath, true)
}

func (c *repoCmd) createMountDetailsSym(repo *abfsrepo.Repo) error {
	target, err := filepath.Abs(path.Join(c.client.Root(), daemon.MountDetailsFileName))
	if err != nil {
		return err
	}
	link := path.Join(repo.Root(), ".repo", "mount-details")
	if _, err := os.Lstat(link); err == nil {
		// Symlink already exists, no need to create it again.
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat existing mount details symlink: %w", err)
	}

	// Create a relative symlink from the repo directory to the mount details file in the CASFS root.
	target, err = filepath.Rel(path.Dir(link), target)
	if err != nil {
		return err
	}
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("failed to create symlink from %s to %s: %w", link, target, err)
	}
	return nil
}
