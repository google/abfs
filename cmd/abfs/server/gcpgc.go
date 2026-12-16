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
	"fmt"
	"log"

	"github.com/spf13/pflag"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote/servers/gcp"
	"github.com/google/abfs/shared/remote/servers/gcp/gc/collector"
)

const appProfileUsage = "The GCP Bigtable App Profile ID (empty uses the instance default app profile). Give the GC commands their own profile with single-cluster routing, single-row transactions and priority low; the command checks it at the start and warns otherwise"

type gcpGCCmd struct {
	*root.RootCmd
}

func (c *gcpGCCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "gc",
		Usage: "<subcommand>",
		Desc:  `Garbage collection of a GCP-backed ABFS server.`,
		Subcommands: []cmd.ABFSCmd{
			&gcpGCBackfillCmd{RootCmd: c.RootCmd},
			&gcpGCRunCmd{RootCmd: c.RootCmd},
			&gcpGCUndoCmd{RootCmd: c.RootCmd},
			&gcpGCWalkCmd{RootCmd: c.RootCmd},
		},
	}
}

func (c *gcpGCCmd) RegisterFlags(fl *pflag.FlagSet) {}

func (c *gcpGCCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	return clierr.NoSubcommandErr(fl)
}

type gcServer struct {
	opts gcp.NewServerOpts
}

func (s *gcServer) registerFlags(fl *pflag.FlagSet, appProfileUsage string) {
	registerStoreFlags(fl, &s.opts.ProjectID, &s.opts.InstanceID, &s.opts.DatabaseID, &s.opts.BtInstance, &s.opts.BucketName)
	fl.StringVar(&s.opts.BtAppProfile, "bt-app-profile", "", appProfileUsage)
	fl.BoolVar(&s.opts.ClientMetrics, "gcp-client-metrics", false, clientMetricsUsage)
}

func (s *gcServer) setOpts() {
	s.opts.GC = true
	s.opts.GCReadOnly = true
	s.opts.MaxCachedHeaders = 1
	s.opts.MaxCachedContents = 1
	s.opts.SmallPools = true
}

func (s *gcServer) check() error {
	return requireStoreFlags(s.opts.ProjectID, s.opts.InstanceID, s.opts.BucketName)
}

// open creates a read-only server and returns it with its clients: a command's
// reads must not rescue or count as a use, or a command would keep what it reads.
func (s *gcServer) open(ctx context.Context) (*gcp.GCPServer, *gcp.GCClients, error) {
	s.setOpts()
	server, err := gcp.New(ctx, &s.opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create the ABFS GCP server: %w", err)
	}
	clients, err := server.GCClients()
	if err != nil {
		closeServer(server)
		return nil, nil, err
	}
	return server, clients, nil
}

func parseKeys(flag string, keys []string) ([]entities.Hash, error) {
	hashes := make([]entities.Hash, 0, len(keys))
	for _, k := range keys {
		if !entities.IsHash(k) {
			return nil, fmt.Errorf("invalid key %q for %s", k, flag)
		}
		hashes = append(hashes, entities.NewHash(k))
	}
	return hashes, nil
}

func checkAppProfile(ctx context.Context, o *gcp.NewServerOpts) *collector.ProfileReport {
	rep := collector.ReadAppProfile(ctx, o.ProjectID, o.BtInstance, o.BtAppProfile)
	for _, p := range rep.Problems {
		log.Printf("Warning: Bigtable app profile %s: %s", rep.ID, p)
	}
	if rep.Fix != "" {
		log.Printf("Warning: %s", rep.Fix)
	}
	return rep
}
