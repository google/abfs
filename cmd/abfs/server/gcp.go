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
	"math"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/spf13/pflag"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/remote/servers/gcp"
)

const (
	defaultDatabase              = "cas"
	defaultBtInstance            = "objects"
	defaultMaxCachedHeaders      = gcp.DefaultMaxCachedHeaders
	defaultMaxCachedContents     = gcp.DefaultMaxCachedContents
	defaultLinksContentThreshold = gcp.DefaultLinksContentThreshold
	defaultBtConnPool            = gcp.DefaultBtConnPool
	defaultLocalCacheMaxSize     = "500GiB"
	defaultLocalCacheShards      = gcp.DefaultLocalCacheShards
)

type gcpCmd struct {
	*serverCmd
	project                string
	instance               string
	database               string
	btInstance             string
	btAppProfile           string
	btConnPool             int
	bucket                 string
	maxCachedHeaders       int
	maxCachedContents      int
	linksContentThreshold  int64
	eagerWriteChunks       bool
	noHeaderMissCoalescing bool
	localCacheDir          string
	localCacheMaxSize      string
	localCacheMaxObjSize   string
	localCacheShards       int
	localCacheIncludeTypes []string
	localCacheExcludeTypes []string
}

func (c *gcpCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:    "gcp",
		Usage:   "[-p <port>] [--project <project>] [--instance <instance>] [--db <db>] [--bt-instance <instance>] [--bucket <bucket>] [--local-cache-dir <dir>] [--local-cache-max-size <size>]",
		Aliases: []string{},
		Desc:    `Run a GCP-backed ABFS server.`,
	}
}

func (c *gcpCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.StringVar(&c.project, "project", "", "The GCP Project which contains the databases")
	fl.StringVar(&c.instance, "instance", "", "The GCP Spanner Database Instance")
	fl.StringVar(&c.database, "db", defaultDatabase, "The GCP Spanner Database Name")
	fl.StringVar(&c.btInstance, "bt-instance", defaultBtInstance, "The GCP Bigtable Database Instance")
	fl.StringVar(&c.btAppProfile, "bt-app-profile", "", "The GCP Bigtable App Profile ID (empty uses the instance default app profile)")
	fl.IntVar(&c.btConnPool, "bt-conn-pool", defaultBtConnPool, fmt.Sprintf("Number of gRPC connections in the Bigtable client pool. A non-positive value uses %d. Avoid excessively high values (fd/memory pressure).", gcp.DefaultBtConnPool))
	fl.StringVar(&c.bucket, "bucket", "", "The GCS Bucket Name")
	fl.IntVarP(&c.maxCachedHeaders, "headers-cache", "", defaultMaxCachedHeaders, "The maximum number of cached objects' headers")
	fl.IntVarP(&c.maxCachedContents, "contents-cache", "", defaultMaxCachedContents, "The maximum number of cached objects' content")
	fl.Int64Var(&c.linksContentThreshold, "links-content-threshold", defaultLinksContentThreshold, "The threshold in bytes above which to return links content")
	fl.BoolVar(&c.eagerWriteChunks, "eager-write-chunks", false, "Write incoming PutObject chunks to depot before validating objects and links (disables pre-write validation for single-chunk objects)")
	fl.BoolVar(&c.noHeaderMissCoalescing, "no-header-miss-coalescing", false, "Disable in-flight coalescing of concurrent getHeaders cache misses")
	fl.StringVar(&c.localCacheDir, "local-cache-dir", "", "Directory for the optional local-disk LRU backing cache for objects (disabled when empty)")
	fl.StringVar(&c.localCacheMaxSize, "local-cache-max-size", defaultLocalCacheMaxSize, "Maximum total volume of the local-disk object cache (e.g., 100GB, 50GiB)")
	fl.StringVar(&c.localCacheMaxObjSize, "local-cache-max-object-size", "0", "Maximum size of a single cached object (e.g., 16MiB; 0 uses default)")
	fl.IntVar(&c.localCacheShards, "local-cache-shards", defaultLocalCacheShards, "Number of independent shards for the local-disk object cache (power of 2 between 1 and 256)")
	fl.StringSliceVar(&c.localCacheIncludeTypes, "local-cache-include-types", nil, "Comma-separated object types to include in the local-disk cache (e.g., tree,commit,blob; empty means all types)")
	fl.StringSliceVar(&c.localCacheExcludeTypes, "local-cache-exclude-types", nil, "Comma-separated object types to exclude from the local-disk cache (takes precedence over --local-cache-include-types)")
}

func parseByteSize(flagName, raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	v, err := humanize.ParseBytes(s)
	if err != nil {
		return 0, fmt.Errorf("invalid --%s value %q: %w", flagName, raw, err)
	}
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("invalid --%s value %q: exceeds max int64", flagName, raw)
	}
	return int64(v), nil
}

func normalizeTypeList(raw []string) []string {
	var out []string
	for _, t := range raw {
		t = strings.TrimSpace(t)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (c *gcpCmd) buildServerOpts() (*gcp.NewServerOpts, error) {
	var localCacheMaxBytes int64
	var localCacheMaxObjBytes int64
	var localCacheShards int
	var localCacheIncludeTypes []string
	var localCacheExcludeTypes []string
	if c.localCacheDir != "" {
		var err error
		localCacheMaxBytes, err = parseByteSize("local-cache-max-size", c.localCacheMaxSize)
		if err != nil {
			return nil, err
		}
		if localCacheMaxBytes <= 0 {
			return nil, fmt.Errorf("--local-cache-max-size must be greater than 0 when --local-cache-dir is set")
		}
		localCacheMaxObjBytes, err = parseByteSize("local-cache-max-object-size", c.localCacheMaxObjSize)
		if err != nil {
			return nil, err
		}
		if c.localCacheShards < 1 || c.localCacheShards > 256 || (c.localCacheShards&(c.localCacheShards-1)) != 0 {
			return nil, fmt.Errorf("invalid --local-cache-shards value %d: must be a power of 2 between 1 and 256", c.localCacheShards)
		}
		localCacheShards = c.localCacheShards
		localCacheIncludeTypes = normalizeTypeList(c.localCacheIncludeTypes)
		localCacheExcludeTypes = normalizeTypeList(c.localCacheExcludeTypes)
	}

	return &gcp.NewServerOpts{
		ProjectID:              c.project,
		InstanceID:             c.instance,
		DatabaseID:             c.database,
		BtInstance:             c.btInstance,
		BtAppProfile:           c.btAppProfile,
		BtConnPool:             c.btConnPool,
		BucketName:             c.bucket,
		MaxCachedHeaders:       c.maxCachedHeaders,
		MaxCachedContents:      c.maxCachedContents,
		LinksContentThreshold:  c.linksContentThreshold,
		EagerWriteChunks:       c.eagerWriteChunks,
		NoHeaderMissCoalescing: c.noHeaderMissCoalescing,
		LocalCacheDir:          c.localCacheDir,
		LocalCacheMaxBytes:     localCacheMaxBytes,
		LocalCacheMaxObjBytes:  localCacheMaxObjBytes,
		LocalCacheShards:       localCacheShards,
		LocalCacheIncludeTypes: localCacheIncludeTypes,
		LocalCacheExcludeTypes: localCacheExcludeTypes,
	}, nil
}

func (c *gcpCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	args.EnsureNoArgs(fl)
	return c.run(ctx)
}

func (c *gcpCmd) validate() error {
	var missing []string
	for _, f := range []struct{ name, value string }{
		{"--project", c.project},
		{"--instance", c.instance},
		{"--bucket", c.bucket},
	} {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required flag(s): %s", strings.Join(missing, ", "))
	}
	return nil
}

func (c *gcpCmd) run(ctx context.Context) error {
	if err := c.validate(); err != nil {
		return err
	}
	opts, err := c.buildServerOpts()
	if err != nil {
		return err
	}
	server, err := gcp.New(ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to create the ABFS GCP server: %w", err)
	}
	return c.Serve(ctx, gcp.NewFilterServer(server, nil))
}

// StandaloneGCPServerCmd provides a standalone command runner for the GCP server with flat flags.
type StandaloneGCPServerCmd struct {
	serverCmd *serverCmd
	gcpCmd    *gcpCmd
}

func NewStandaloneGCPServerCmd(rootCmd *root.RootCmd) *StandaloneGCPServerCmd {
	sc := &serverCmd{RootCmd: rootCmd}
	gc := &gcpCmd{serverCmd: sc}
	return &StandaloneGCPServerCmd{
		serverCmd: sc,
		gcpCmd:    gc,
	}
}

func (s *StandaloneGCPServerCmd) RegisterFlags(fl *pflag.FlagSet) {
	s.serverCmd.RegisterFlags(fl)
	s.gcpCmd.RegisterFlags(fl)
}

func (s *StandaloneGCPServerCmd) Run(ctx context.Context) error {
	return s.gcpCmd.run(ctx)
}
