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

package instance

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func configStr(c *Config) string {
	b := bytes.NewBuffer(nil)
	if err := c.Encode(b); err != nil {
		panic(err)
	}
	return b.String()
}

func TestConfigToConfig(t *testing.T) {
	require := require.New(t)

	// empty
	require.Equal(&Config{}, (&ConfigOptional{}).ToConfig())

	c1 := &Config{
		CacheDir:      "/etc/cache",
		FSType:        "kmod",
		LocalOnly:     true,
		RemoteServers: []string{"server1", "server2"},
	}

	c2 := c1.NonZeroToOverride().ToConfig()
	require.Equal(c1, c2)
}

func TestConfigSimple(t *testing.T) {
	require := require.New(t)

	require.Equal(``, configStr(&Config{}))

	require.Equal(`cache-dir: /tmp/cache
`, configStr(&Config{
		CacheDir: "/tmp/cache",
	}))

	require.Equal(`cache-dir: /tmp/cache
fs: kmod
`, configStr(&Config{
		CacheDir: "/tmp/cache",
		FSType:   "kmod",
	}))
}

func TestConfigClone(t *testing.T) {
	require := require.New(t)

	require.Equal(``, configStr((&Config{}).Clone()))

	require.Equal(`cache-dir: /tmp/cache
`, configStr((&Config{
		CacheDir: "/tmp/cache",
	}).Clone()))

	require.Equal(`cache-dir: /tmp/cache
fs: kmod
`, configStr((&Config{
		CacheDir: "/tmp/cache",
		FSType:   "kmod",
	}).Clone()))

	c := &Config{
		CacheDir:      "/tmp/cache",
		FSType:        "kmod",
		RemoteServers: []string{"server1", "server2"},
	}

	c2 := c.Clone()
	require.Equal(`remote-servers:
    - server1
    - server2
cache-dir: /tmp/cache
fs: kmod
`, configStr(c2))

	c.RemoteServers[0] = "server3"

	require.Equal(`remote-servers:
    - server1
    - server2
cache-dir: /tmp/cache
fs: kmod
`, configStr(c2))
}

func TestConfigUpdate(t *testing.T) {
	require := require.New(t)

	require.Equal(``, configStr((&Config{}).Clone()))

	c := &Config{
		FSType: "kmod",
	}

	c.Update(&Config{
		CacheDir: "/tmp/cache",
	})
	require.Equal(`cache-dir: /tmp/cache
fs: kmod
`, configStr(c))

	c.Update(&Config{
		CacheDir: "/tmp/cache2",
	})
	require.Equal(`cache-dir: /tmp/cache2
fs: kmod
`, configStr(c))

	c.Update(&Config{
		RemoteServers: []string{"server1", "server2"},
	})
	require.Equal(`remote-servers:
    - server1
    - server2
cache-dir: /tmp/cache2
fs: kmod
`, configStr(c))

	c.Update(&Config{
		RemoteServers: []string{"server3"},
	})
	require.Equal(`remote-servers:
    - server3
cache-dir: /tmp/cache2
fs: kmod
`, configStr(c))
}

func TestConfigWriteRead(t *testing.T) {
	require := require.New(t)
	f, err := os.CreateTemp("", "config-test-*")
	require.NoError(err)
	name := f.Name()
	require.NoError(f.Close())
	defer func() {
		require.NoError(os.Remove(name))
	}()

	c := &Config{
		CacheDir: "/tmp/cache",
		FSType:   "kmod",
	}

	require.NoError(WriteConfig(name, c, false))

	c2, err := ReadConfig[*Config](name)
	require.NoError(err)

	require.Equal(c, c2)
}

func TestConfigWriteAutoGen(t *testing.T) {
	require := require.New(t)
	f, err := os.CreateTemp("", "config-test-*")
	require.NoError(err)
	name := f.Name()
	require.NoError(f.Close())
	defer func() {
		require.NoError(os.Remove(name))
	}()

	c := &Config{
		CacheDir: "/tmp/cache",
		FSType:   "kmod",
	}

	require.NoError(WriteConfig(name, c, true))

	stat, err := os.Stat(name)
	require.NoError(err)
	require.Equal(os.FileMode(0400), stat.Mode())

	c2, err := ReadConfig[*Config](name)
	require.NoError(err)

	require.Equal(c, c2)
}
func TestConfigApplyKeyValues(t *testing.T) {
	require := require.New(t)

	c := &ConfigOptional{}

	// simple string field
	err := c.ApplyKeyValues([]string{"cache-dir=/tmp/foo"})
	require.NoError(err)
	require.Equal("/tmp/foo", *c.CacheDir)

	// simple int/time field
	err = c.ApplyKeyValues([]string{"fetch-timeout=5m"})
	require.NoError(err)
	require.Equal(5*time.Minute, *c.FetchTimeout)

	// slice of strings with multiple entries
	err = c.ApplyKeyValues([]string{"remote-servers=server1", "remote-servers=server2"})
	require.NoError(err)
	require.Equal([]string{"server1", "server2"}, *c.RemoteServers)

	// slice with clear (empty string)
	err = c.ApplyKeyValues([]string{"remote-servers="})
	require.NoError(err)
	require.Empty(*c.RemoteServers)

	// slice of strings with commas in one entry
	err = c.ApplyKeyValues([]string{"remote-servers=server1,server2"})
	require.NoError(err)
	// Comma separated strings are treated as a single element with a comma, given strings get quoted
	require.Equal([]string{"server1,server2"}, *c.RemoteServers)

	// slice of ints (TunnelPorts is []int)
	err = c.ApplyKeyValues([]string{"tunnel-ports=123,456"})
	require.NoError(err)
	// However, integers don't get quoted and this resolves to an array of integers in yaml
	require.Equal([]int{123, 456}, *c.TunnelPorts)

	// slice of ints with multiple entries
	err = c.ApplyKeyValues([]string{"tunnel-ports=123", "tunnel-ports=456"})
	require.NoError(err)
	require.Equal([]int{123, 456}, *c.TunnelPorts)

	// clear a slice of ints
	err = c.ApplyKeyValues([]string{"tunnel-ports="})
	require.NoError(err)
	require.Empty(*c.TunnelPorts)

	// overriding a value (takes last)
	err = c.ApplyKeyValues([]string{"local-only=false", "local-only=true"})
	require.NoError(err)
	require.NotNil(c.LocalOnly)
	require.True(*c.LocalOnly)

	// pointer fields
	err = c.ApplyKeyValues([]string{"enable-index=true"})
	require.NoError(err)
	require.NotNil(c.EnableIndex)
	require.True(*c.EnableIndex)

	// setup.skip-tap-soong-build via kebab-case
	err = c.ApplyKeyValues([]string{"setup.skip-tap-soong-build=true"})
	require.NoError(err)
	require.NotNil(c.SetupSkipTapSoongBuild)
	require.True(*c.SetupSkipTapSoongBuild)

	err = c.ApplyKeyValues([]string{"setup.skip-tap-soong-build=false"})
	require.NoError(err)
	require.NotNil(c.SetupSkipTapSoongBuild)
	require.False(*c.SetupSkipTapSoongBuild)

	// eager-push via kebab-case
	err = c.ApplyKeyValues([]string{"eager-push=true"})
	require.NoError(err)
	require.NotNil(c.EagerPush)
	require.True(*c.EagerPush)

	err = c.ApplyKeyValues([]string{"eager-push=false"})
	require.NoError(err)
	require.NotNil(c.EagerPush)
	require.False(*c.EagerPush)

	// disable-keep-alive-scan via kebab-case
	err = c.ApplyKeyValues([]string{"disable-keep-alive-scan=true"})
	require.NoError(err)
	require.NotNil(c.DisableKeepAliveScan)
	require.True(*c.DisableKeepAliveScan)

	err = c.ApplyKeyValues([]string{"disable-keep-alive-scan=false"})
	require.NoError(err)
	require.NotNil(c.DisableKeepAliveScan)
	require.False(*c.DisableKeepAliveScan)

	// disable-local-gc-sweep via kebab-case
	err = c.ApplyKeyValues([]string{"disable-local-gc-sweep=true"})
	require.NoError(err)
	require.NotNil(c.DisableLocalGCSweep)
	require.True(*c.DisableLocalGCSweep)

	err = c.ApplyKeyValues([]string{"disable-local-gc-sweep=false"})
	require.NoError(err)
	require.NotNil(c.DisableLocalGCSweep)
	require.False(*c.DisableLocalGCSweep)

	// invalid key
	err = c.ApplyKeyValues([]string{"invalid-key=val"})
	require.Error(err)
	require.Contains(err.Error(), "invalid config key")

	// invalid pair (no '=')
	err = c.ApplyKeyValues([]string{"invalid-pair"})
	require.Error(err)
	require.Contains(err.Error(), "invalid key-value pair")
}

func TestConfigApply(t *testing.T) {
	require := require.New(t)

	c := &Config{
		RemoteProject: "project1",
		FSType:        "kmod",
		RemoteServers: []string{"server1"},
	}

	// Override nothing
	c.Apply(&ConfigOptional{})
	require.Equal("project1", c.RemoteProject)
	require.Equal(CASFSType("kmod"), c.FSType)
	require.Equal([]string{"server1"}, c.RemoteServers)

	// Override string and slice
	remoteProject := "project2"
	servers := []string{"server2", "server3"}
	c.Apply(&ConfigOptional{
		RemoteProject: &remoteProject,
		RemoteServers: &servers,
	})
	require.Equal("project2", c.RemoteProject)
	require.Equal(CASFSType("kmod"), c.FSType)
	require.Equal([]string{"server2", "server3"}, c.RemoteServers)

	// Override bool
	localOnly := true
	c.Apply(&ConfigOptional{
		LocalOnly: &localOnly,
	})
	require.True(c.LocalOnly)
}

func TestConfigNonZeroToOverride(t *testing.T) {
	require := require.New(t)

	c := &Config{
		RemoteProject: "project1",
		TunnelPorts:   []int{22000},
		LocalOnly:     true,
	}

	o := c.NonZeroToOverride()

	require.NotNil(o.RemoteProject)
	require.Equal("project1", *o.RemoteProject)

	require.NotNil(o.TunnelPorts)
	require.Equal([]int{22000}, *o.TunnelPorts)

	require.NotNil(o.LocalOnly)
	require.True(*o.LocalOnly)

	// Zero values should be nil in override
	require.Nil(o.RemoteZone)
	require.Nil(o.RemoteServers)

	// Test empty slice is treated as zero
	c2 := &Config{
		RemoteServers: []string{},
	}
	o2 := c2.NonZeroToOverride()
	require.Nil(o2.RemoteServers)
}

func TestConfigOptionalApply(t *testing.T) {
	require := require.New(t)

	c1 := &Config{
		RemoteProject: "project1",
		FSType:        "kmod",
		RemoteServers: []string{"server1"},
	}
	o1 := c1.NonZeroToOverride()

	c2 := &Config{
		RemoteProject: "project1",
		RemoteServers: []string{"server2"},
		FSType:        "kmod",
		LFS:           true,
	}
	o2 := c2.NonZeroToOverride()

	o1.Apply(o2)

	require.Equal(&Config{
		RemoteProject: "project1",
		FSType:        "kmod",
		RemoteServers: []string{"server2"},
		LFS:           true,
	}, o1.ToConfig())
}

func TestConfigOptionalRemoveUnchanged(t *testing.T) {
	require := require.New(t)

	c := &Config{
		RemoteProject: "project1",
		FSType:        "kmod",
		RemoteServers: []string{"server1"},
		LocalOnly:     true,
	}

	o := &ConfigOptional{
		RemoteProject: new(string),
		FSType:        new(CASFSType),
		RemoteServers: &[]string{"server1"},
		LocalOnly:     new(bool),
		TunnelPorts:   &[]int{123},
	}
	*o.RemoteProject = "project1"
	*o.LocalOnly = true

	o.RemoveUnchanged(c)

	// RemoteProject matches, so should be nil
	require.Nil(o.RemoteProject)

	// RemoteServers matches deeply, so should be nil
	require.Nil(o.RemoteServers)

	// LocalOnly matches, so should be nil
	require.Nil(o.LocalOnly)

	// TunnelPorts doesn't match (c has zero value), should be preserved
	require.NotNil(o.TunnelPorts)
	require.Equal([]int{123}, *o.TunnelPorts)
}

func TestConfigReadValidation(t *testing.T) {
	require := require.New(t)

	writeTemp := func(content string) string {
		f, err := os.CreateTemp(t.TempDir(), "config-val-*")
		require.NoError(err)
		_, err = f.WriteString(content)
		require.NoError(err)
		require.NoError(f.Close())
		return f.Name()
	}

	// Unknown field should fail
	_, err := ReadConfig[*ConfigOptional](writeTemp("unknown-field: true\n"))
	require.Error(err)

	// Invalid fs type should fail
	_, err = ReadConfig[*ConfigOptional](writeTemp("fs: invalid_fs\n"))
	require.Error(err)

	// Invalid auth-type should fail
	_, err = ReadConfig[*ConfigOptional](writeTemp("auth-type: invalid_auth\n"))
	require.Error(err)

	// Valid config should pass
	cfg, err := ReadConfig[*ConfigOptional](writeTemp("cache-dir: /tmp/cache\nfs: kmod\n"))
	require.NoError(err)
	require.NotNil(cfg.CacheDir)
	require.Equal("/tmp/cache", *cfg.CacheDir)
	require.NotNil(cfg.FSType)
	require.Equal(CASFSTypeKmod, *cfg.FSType)
}

func TestIsTunneled(t *testing.T) {
	require := require.New(t)

	require.False((&Config{}).IsTunneled())
	require.False((&Config{TunnelPorts: []int{0, 0}}).IsTunneled())
	require.True((&Config{TunnelPorts: []int{0, 22000}}).IsTunneled())
}

func TestEffectiveRemoteServers(t *testing.T) {
	const url = "https://abfs.example.com:443/"
	for _, tc := range []struct {
		name   string
		config *Config
		want   []string
	}{{
		name:   "direct URL is dialed as host:port",
		config: &Config{RemoteServers: []string{url}},
		want:   []string{"abfs.example.com:443"},
	}, {
		name:   "zero tunnel port is direct",
		config: &Config{RemoteServers: []string{url}, TunnelPorts: []int{0}},
		want:   []string{"abfs.example.com:443"},
	}, {
		name:   "tunneled server dials the local tunnel",
		config: &Config{RemoteServers: []string{url}, TunnelPorts: []int{22000}},
		want:   []string{"localhost:22000"},
	}, {
		name:   "mixed tunneled and direct",
		config: &Config{RemoteServers: []string{url, "https://server2:8443"}, TunnelPorts: []int{22000, 0}},
		want:   []string{"localhost:22000", "server2:8443"},
	}, {
		name:   "local only has no remotes",
		config: &Config{RemoteServers: []string{url}, LocalOnly: true},
		want:   nil,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			raw := slices.Clone(tc.config.RemoteServers)
			require.Equal(t, tc.want, tc.config.EffectiveRemoteServers())
			// Tunnel setup needs the original URL.
			require.Equal(t, raw, tc.config.RemoteServers)
		})
	}
}

func TestEffectiveCachemanRemoteConnsPerServer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *Config
		want   int
	}{{
		name:   "unset and direct pools by default",
		config: &Config{RemoteServers: []string{"server1"}},
		want:   DefaultCachemanRemoteConnsPerServer,
	}, {
		name:   "unset and tunneled uses a single connection",
		config: &Config{RemoteServers: []string{"server1"}, TunnelPorts: []int{22000}},
		want:   1,
	}, {
		name:   "unset with a zero tunnel port is not tunneled",
		config: &Config{RemoteServers: []string{"server1"}, TunnelPorts: []int{0}},
		want:   DefaultCachemanRemoteConnsPerServer,
	}, {
		// The explicit value wins: we assume the user knows their tunnel.
		name:   "explicit wins over the tunnel heuristic",
		config: &Config{CachemanRemoteConnsPerServer: 4, TunnelPorts: []int{22000}},
		want:   4,
	}, {
		name:   "explicit can opt out of pooling",
		config: &Config{CachemanRemoteConnsPerServer: 1},
		want:   1,
	}, {
		// Remote overrides skip Validate, so the bound is enforced here too.
		name:   "above max is clamped",
		config: &Config{CachemanRemoteConnsPerServer: MaxCachemanRemoteConnsPerServer * 10},
		want:   MaxCachemanRemoteConnsPerServer,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.config.EffectiveCachemanRemoteConnsPerServer())
		})
	}
}

func TestCachemanRemoteConnsPerServerValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   int
		wantErr bool
	}{
		{name: "unset", value: 0},
		{name: "no pooling", value: 1},
		{name: "default", value: DefaultCachemanRemoteConnsPerServer},
		{name: "max", value: MaxCachemanRemoteConnsPerServer},
		{name: "negative", value: -1, wantErr: true},
		{name: "above max", value: MaxCachemanRemoteConnsPerServer + 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range []configer{
				&Config{CachemanRemoteConnsPerServer: tc.value},
				&ConfigOptional{CachemanRemoteConnsPerServer: &tc.value},
			} {
				err := c.Validate()
				if tc.wantErr {
					require.ErrorContains(t, err, "cacheman.remote-conns-per-server", "%T", c)
					continue
				}
				require.NoError(t, err, "%T", c)
			}
		})
	}

	// An unset field in an override layer is valid.
	require.NoError(t, (&ConfigOptional{}).Validate())
}

// TestCachemanRemoteConnsPerServerPlumbing checks the field is wired into the
// reflection based helpers, which is all that --kv and the remote config
// overrides need to reach it.
func TestCachemanRemoteConnsPerServerPlumbing(t *testing.T) {
	require := require.New(t)

	// --kv cacheman.remote-conns-per-server=4
	o := &ConfigOptional{}
	require.NoError(o.ApplyKeyValues([]string{"cacheman.remote-conns-per-server=4"}))
	require.NotNil(o.CachemanRemoteConnsPerServer)
	require.Equal(4, *o.CachemanRemoteConnsPerServer)

	// Overrides (local or remote) are applied onto the config.
	c := DefaultConfig(t.TempDir())
	c.Apply(o)
	require.Equal(4, c.CachemanRemoteConnsPerServer)

	// And a non-default value round trips back out.
	require.Equal(4, *c.NonZeroToOverride().CachemanRemoteConnsPerServer)
}

func TestSyncBranchPlumbing(t *testing.T) {
	require := require.New(t)

	o := &ConfigOptional{}
	require.NoError(o.ApplyKeyValues([]string{
		"sync.branch=main=main-warmup",
		"sync.branch=other:git_other-abfs",
	}))
	require.NotNil(o.SyncBranch)
	expected := map[string]string{
		"main":  "main-warmup",
		"other": "git_other-abfs",
	}
	require.Equal(expected, *o.SyncBranch)

	c := DefaultConfig(t.TempDir())
	c.Apply(o)
	require.Equal(expected, c.SyncBranch)

	require.Equal(expected, *c.NonZeroToOverride().SyncBranch)

	// Explicitly clearing sync.branch via --kv sync.branch= overrides a previously set value.
	clearOpt := &ConfigOptional{}
	require.NoError(clearOpt.ApplyKeyValues([]string{"sync.branch="}))
	require.NotNil(clearOpt.SyncBranch)
	require.Empty(*clearOpt.SyncBranch)

	c.Apply(clearOpt)
	require.Empty(c.SyncBranch)
	require.Nil(c.NonZeroToOverride().SyncBranch)

	// Duplicate map keys keep the last value.
	dupOpt := &ConfigOptional{}
	require.NoError(dupOpt.ApplyKeyValues([]string{
		"sync.branch=main=first",
		"sync.branch=main=second",
	}))
	require.Equal(map[string]string{"main": "second"}, *dupOpt.SyncBranch)

	// Invalid map entries return an error.
	badOpt := &ConfigOptional{}
	require.Error(badOpt.ApplyKeyValues([]string{"sync.branch=missing-separator"}))
	require.Error(badOpt.ApplyKeyValues([]string{"sync.branch==empty-key"}))
}

func TestMaxMountsPlumbing(t *testing.T) {
	require := require.New(t)

	c := DefaultConfig(t.TempDir())
	require.Equal(uint64(MaxActiveMounts), c.MaxMounts)

	// Override via --kv max-mounts=25
	o := &ConfigOptional{}
	require.NoError(o.ApplyKeyValues([]string{"max-mounts=25"}))
	require.NotNil(o.MaxMounts)
	require.Equal(uint64(25), *o.MaxMounts)

	c.Apply(o)
	require.Equal(uint64(25), c.MaxMounts)
	require.Equal(uint64(25), *c.NonZeroToOverride().MaxMounts)

	// Override with 0 (unlimited) overrides the default of 10 and survives Clone
	zeroOpt := &ConfigOptional{}
	require.NoError(zeroOpt.ApplyKeyValues([]string{"max-mounts=0"}))
	require.NotNil(zeroOpt.MaxMounts)
	require.Equal(uint64(0), *zeroOpt.MaxMounts)

	c.Apply(zeroOpt)
	require.Equal(uint64(0), c.MaxMounts)
	require.Equal(uint64(0), c.Clone().MaxMounts)
}

func TestManifestBranchPlumbing(t *testing.T) {
	c := DefaultConfig(t.TempDir())
	if c.ManifestBranch != DefaultManifestBranch {
		t.Errorf("DefaultConfig().ManifestBranch = %q, want %q", c.ManifestBranch, DefaultManifestBranch)
	}

	// Override via --kv manifest-branch=master.
	o := &ConfigOptional{}
	kvs := []string{"manifest-branch=master"}
	if err := o.ApplyKeyValues(kvs); err != nil {
		t.Fatalf("ApplyKeyValues(%v) failed: %v", kvs, err)
	}
	if o.ManifestBranch == nil || *o.ManifestBranch != "master" {
		t.Fatalf("ApplyKeyValues(%v) set ManifestBranch = %v, want %q", kvs, o.ManifestBranch, "master")
	}

	c.Apply(o)
	if c.ManifestBranch != "master" {
		t.Errorf("Config.Apply(%+v) ManifestBranch = %q, want %q", o, c.ManifestBranch, "master")
	}
	gotOverride := c.NonZeroToOverride().ManifestBranch
	if gotOverride == nil || *gotOverride != "master" {
		t.Errorf("Config.NonZeroToOverride().ManifestBranch = %v, want %q", gotOverride, "master")
	}
}

func TestInstanceConcurrentConfigAccess(t *testing.T) {
	tempDir := t.TempDir()
	inst := NewInstance("default", tempDir, tempDir, "abfs", &ConfigOptional{}, DefaultFlavor)
	defer func() {
		require.NoError(t, inst.Close())
	}()

	var callbackCount atomic.Int64
	inst.RegisterConfigChange(func(cfg *Config) {
		_ = cfg.RemoteProject
		_ = inst.GetConfig()
		_ = inst.GetRemoteConfig()
		callbackCount.Add(1)
	})
	require.NoError(t, inst.StartWatchingConfigFile())

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				proj := fmt.Sprintf("proj-%d-%d", id, j)
				inst.RegisterConfigChange(func(cfg *Config) {
					_ = cfg.RemoteProject
				})
				inst.NewRemoteConfig(&ConfigOptional{RemoteProject: &proj})
				inst.SetNewRemoteConfig(&ConfigOptional{RemoteProject: &proj})
				_ = inst.GetConfig()
				_ = inst.GetRemoteConfig()
				if j%5 == 0 {
					if err := inst.WriteConfig(); err != nil {
						t.Errorf("WriteConfig: %v", err)
					}
				}
			}
		}(i)
	}
	wg.Wait()
	require.Greater(t, callbackCount.Load(), int64(0))

	diskRemote, err := ReadConfig[*ConfigOptional](inst.RemoteConfigFile)
	require.NoError(t, err)
	inst.lock.RLock()
	gotChecksum := inst.RemoteConfigChecksum
	inst.lock.RUnlock()
	require.Equal(t, gotChecksum, diskRemote.Checksum())
}

func TestInstanceCallbackLifecycleAndRemoteChecksum(t *testing.T) {
	tempDir := t.TempDir()
	inst := NewInstance("default", tempDir, tempDir, "abfs", &ConfigOptional{}, DefaultFlavor)

	projA, projB := "proj-a", "proj-b"
	inst.SetNewRemoteConfig(&ConfigOptional{RemoteProject: &projA})
	inst.NewRemoteConfig(&ConfigOptional{RemoteProject: &projB})
	require.Equal(t, projB, inst.GetConfig().RemoteProject)

	// NewRemoteConfig invalidates RemoteConfigChecksum so restoring projA is not skipped.
	inst.SetNewRemoteConfig(&ConfigOptional{RemoteProject: &projA})
	require.NotNil(t, inst.GetRemoteConfig().RemoteProject)
	require.Equal(t, projA, *inst.GetRemoteConfig().RemoteProject)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	var finished atomic.Bool

	inst.RegisterConfigChange(func(cfg *Config) {
		_ = inst.GetConfig()
		_ = inst.GetRemoteConfig()
		inst.RegisterConfigChange(func(*Config) {})
		enteredOnce.Do(func() {
			close(entered)
			<-release
			finished.Store(true)
		})
	})
	require.NoError(t, inst.StartWatchingConfigFile())
	require.NoError(t, inst.WriteConfig())

	<-entered
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- inst.Close()
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before in-flight watcher callback finished (err=%v)", err)
	default:
	}

	close(release)
	require.NoError(t, <-closeDone)
	require.True(t, finished.Load())
}
