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

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/pflag"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

type gcpGCWalkCmd struct {
	*root.RootCmd
	server  gcServer
	opts    collector.WalkOpts
	details []string
	keys    []string
}

func (c *gcpGCWalkCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "walk",
		Usage: "--mount-details <hash>[,<hash>] --key <hash>[,<hash>] --project <project> --instance <instance> --bucket <bucket> [--db <db>] [--bt-instance <instance>]",
		Desc: `Tell whether keys are in the content of the checkouts of mounts. Reads each mount
details object and its pinned manifest, and walks the commit and the trees of every
pinned revision from object content, without the abfsgc table, so a gap in the GC edges
does not hide a key. Prints, per key, whether the walk reached it and the first path
that did. It reads trees only to list their entries, so a blob need not exist to be
found. Its reads rescue and touch nothing; it takes no lease and writes nothing. Fails
when the walk is incomplete: mount details without a pinned manifest, revisions that
are not hashes, or objects it could not read; a key outside may then be inside.`,
	}
}

func (c *gcpGCWalkCmd) RegisterFlags(fl *pflag.FlagSet) {
	c.server.registerFlags(fl, "The GCP Bigtable App Profile ID (empty uses the instance default app profile)")
	fl.StringSliceVar(&c.details, "mount-details", nil, "The mount details, separated by commas, whose pinned revisions are walked: the targets of the mount refs of a client (required)")
	fl.StringSliceVar(&c.keys, "key", nil, "The object keys, separated by commas, to look for (required)")
}

func (c *gcpGCWalkCmd) checkOpts() error {
	if len(c.details) == 0 || len(c.keys) == 0 {
		return errors.New("pass --mount-details and --key")
	}
	var err error
	if c.opts.MountDetails, err = parseKeys("--mount-details", c.details); err != nil {
		return err
	}
	c.opts.Keys, err = parseKeys("--key", c.keys)
	return err
}

func (c *gcpGCWalkCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)
	if err := c.checkOpts(); err != nil {
		return err
	}
	if err := c.server.check(); err != nil {
		return err
	}
	server, _, err := c.server.open(ctx)
	if err != nil {
		return err
	}
	defer closeServer(server)
	res, err := collector.Walk(ctx, server, &c.opts)
	if err != nil {
		return err
	}
	printWalk(res)
	return res.Err()
}

func printWalk(res *collector.WalkResult) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "KEY\tCLOSURE\tTYPE\tPATH\tCOMMIT\tMOUNT DETAILS")
	for _, k := range res.Keys {
		if !k.Reached {
			fmt.Fprintf(w, "%s\toutside\t-\t-\t-\t-\n", k.Key)
			continue
		}
		path, commit := "-", "-"
		if k.Path != "" {
			path = k.Path
		}
		if !k.Commit.IsZero() {
			commit = k.Commit.String()
		}
		fmt.Fprintf(w, "%s\tinside\t%s\t%s\t%s\t%s\n", k.Key, k.Type, path, commit, k.MountDetails)
	}
	_ = w.Flush()
	fmt.Printf("Walked %d mount details, %d pinned manifests, %d revisions, %d trees and %d entries of files and submodules.\n",
		res.MountDetails, res.PinnedManifests, res.Revisions, res.Trees, res.Entries)
	if res.Incomplete > 0 {
		fmt.Printf("Incomplete, so a key outside may be inside: %d mount details, revisions or objects could not be read or followed, such as:\n", res.Incomplete)
		for _, s := range res.IncompleteSamples {
			fmt.Printf("  %s\n", s)
		}
	}
}
