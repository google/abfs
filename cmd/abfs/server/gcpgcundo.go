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

type gcpGCUndoCmd struct {
	*root.RootCmd
	server gcServer
	opts   collector.UndoOpts
}

func (c *gcpGCUndoCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "undo",
		Usage: "--cycle <n> [--through <m>] --project <project> --instance <instance> --bucket <bucket> [--db <db>] [--bt-instance <instance>]",
		Desc: `Write back the objects and map rows that the delete cycles n to m deleted, from the
delete records of those cycles in the bucket, which hold the rows they deleted. Restores
the newest cycle first and the children of an object before it. For each object whose row
is absent: its chunks must exist, its bucket chunks get the metadata abfs-undo and its
chunk rows a new cell, its gc row is written again with a touch, so that it is recent for
the grace, and its objects row comes last, without the condemn marker. Map rows come back
with a new time. Objects and map rows that are present stay as they are. The chunk step
deletes the chunks of a deleted object 7 days after its delete; an object whose chunks are
gone is not restored, nor is anything that links it, and the command names the chunks.
Takes the GC lease, in the phase undo, and waits before its first write until a collector
that lost the lease has stopped writing. Fails when something was not restored.`,
	}
}

func (c *gcpGCUndoCmd) RegisterFlags(fl *pflag.FlagSet) {
	c.opts = collector.DefaultUndoOpts()
	c.server.registerFlags(fl, appProfileUsage)
	fl.Int64Var(&c.opts.Cycle, "cycle", 0, "The first delete cycle whose deletes are undone (required)")
	fl.Int64Var(&c.opts.Through, "through", 0, "The last delete cycle whose deletes are undone (default: --cycle)")
}

func (c *gcpGCUndoCmd) checkOpts() error {
	if c.opts.Cycle == 0 {
		return errors.New("pass --cycle")
	}
	return c.opts.Validate()
}

func (c *gcpGCUndoCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)
	if err := c.checkOpts(); err != nil {
		return err
	}
	if err := c.server.check(); err != nil {
		return err
	}
	checkAppProfile(ctx, &c.server.opts)
	server, clients, err := c.server.open(ctx)
	if err != nil {
		return err
	}
	defer closeServer(server)
	rep, err := collector.Undo(ctx, clients.Spanner, clients.Bigtable, clients.Storage.Bucket(c.server.opts.BucketName), &c.opts)
	if rep != nil {
		printUndo(rep)
	}
	if err != nil {
		return err
	}
	if n := rep.NotRestored(); n > 0 {
		return fmt.Errorf("%d objects and map rows were not restored", n)
	}
	return nil
}

func printUndo(rep *collector.UndoReport) {
	fmt.Printf("Read %d delete records of cycles %d to %d after a wait of %.0f s.\n", rep.Records, rep.FirstCycle, rep.LastCycle, rep.FenceWaitSeconds)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "\tRESTORED\tPRESENT\tMISSING CHUNKS\tNO GC ROW\tINVALID\tBLOCKED")
	fmt.Fprintf(w, "objects\t%d\t%d\t%d\t%d\t%d\t%d\n", rep.Restored, rep.Present, rep.MissingChunks, rep.WithoutGCRow, rep.InvalidContent, rep.BlockedByChild)
	fmt.Fprintf(w, "map rows\t%d\t%d\t-\t-\t-\t%d\n", rep.MapRowsRestored, rep.MapRowsPresent, rep.MapRowsBlocked)
	_ = w.Flush()
	for _, s := range rep.NotRestoredSample {
		fmt.Printf("  not restored: %s\n", s)
	}
	if rep.AbsentChild > 0 {
		fmt.Printf("Restored %d objects that link an absent object.\n", rep.AbsentChild)
	}
	for _, s := range rep.AbsentChildSample {
		fmt.Printf("  absent child: %s\n", s)
	}
	for _, name := range rep.RefRecords {
		fmt.Printf("  ref record: %s\n", name)
	}
}
