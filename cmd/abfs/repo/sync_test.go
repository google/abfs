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
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

const testRepoConfig = `[alias]
    s = sync -j20 -c -s
    sh = sync -j20 -c --no-smart-sync
    st = status
    up = upload
    ZZ = sync -j20 -s
    sync = sync -j99
[repo]
        superprojectChoiceExpire = 1792799748
        superprojectChoice = true
`

// writeTestRepoConfig writes testRepoConfig as the per-user repo config.
func writeTestRepoConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("REPO_CONFIG_DIR", dir)
	cfgPath := filepath.Join(dir, ".repoconfig", "config")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0755); err != nil {
		t.Fatalf("failed to create test config dir: %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte(testRepoConfig), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}
}

func TestSyncFlagsSmartSync(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantSmartSync *bool
		wantJobs      int
	}{
		{
			name:          "default",
			args:          []string{},
			wantSmartSync: nil,
			wantJobs:      0,
		},
		{
			name:          "short smart-sync",
			args:          []string{"-s", "-j20", "-c"},
			wantSmartSync: ptrTo(true),
			wantJobs:      20,
		},
		{
			name:          "no-smart-sync",
			args:          []string{"-j20", "-c", "--no-smart-sync"},
			wantSmartSync: ptrTo(false),
			wantJobs:      20,
		},
		{
			name:          "smart-sync overridden by no-smart-sync",
			args:          []string{"-j20", "-c", "-s", "--no-smart-sync"},
			wantSmartSync: ptrTo(false),
			wantJobs:      20,
		},
		{
			name:          "no-smart-sync overridden by smart-sync",
			args:          []string{"-j20", "-c", "--no-smart-sync", "-s"},
			wantSmartSync: ptrTo(true),
			wantJobs:      20,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newSyncCmd(&repoCmd{})
			fl := pflag.NewFlagSet("sync", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			if err := fl.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", tt.args, err)
			}
			if !reflect.DeepEqual(c.SmartSync, tt.wantSmartSync) {
				t.Errorf("SmartSync = %s, want %s", fmtBoolPtr(c.SmartSync), fmtBoolPtr(tt.wantSmartSync))
			}
			if c.Jobs != tt.wantJobs {
				t.Errorf("Jobs = %d, want %d", c.Jobs, tt.wantJobs)
			}
		})
	}
}

func TestWrapperArgsWithAliases(t *testing.T) {
	writeTestRepoConfig(t)

	tests := []struct {
		name          string
		cliArgs       []string
		wantSmartSync *bool
		wantJobs      int
		wantProjects  []string
		wantChanged   []string
		wantErr       bool
	}{
		{
			name: "alias s with extra -s",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"s",
				"-s",
			},
			wantSmartSync: ptrTo(true),
			wantJobs:      20,
			wantProjects:  []string{},
			wantChanged:   []string{"jobs", "current-branch", "smart-sync"},
		},
		{
			name: "alias sh with --no-smart-sync",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"sh",
			},
			wantSmartSync: ptrTo(false),
			wantJobs:      20,
			wantProjects:  []string{},
			wantChanged:   []string{"jobs", "current-branch", "no-smart-sync"},
		},
		{
			name: "uppercase alias ZZ with project arg",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"ZZ",
				"build/make",
			},
			wantSmartSync: ptrTo(true),
			wantJobs:      20,
			wantProjects:  []string{"build/make"},
			wantChanged:   []string{"jobs", "smart-sync"},
		},
		{
			name: "alias s overridden by --no-smart-sync",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"s",
				"--no-smart-sync",
			},
			wantSmartSync: ptrTo(false),
			wantJobs:      20,
			wantProjects:  []string{},
			wantChanged:   []string{"jobs", "current-branch", "smart-sync", "no-smart-sync"},
		},
		{
			name: "sync is not expanded as an alias",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"sync",
				"-j4",
			},
			wantSmartSync: nil,
			wantJobs:      4,
			wantProjects:  []string{},
			wantChanged:   []string{"jobs"},
		},
		{
			name: "no command name syncs",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"-j4",
			},
			wantSmartSync: nil,
			wantJobs:      4,
			wantProjects:  []string{},
			wantChanged:   []string{"jobs"},
		},
		{
			name: "non-sync alias fails",
			cliArgs: []string{
				"--wrapper-version=2.69",
				"--wrapper-path=/usr/bin/repo",
				"--",
				"st",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newSyncCmd(&repoCmd{})
			fl := pflag.NewFlagSet("sync", pflag.ContinueOnError)
			c.RegisterFlags(fl)
			if err := fl.Parse(tt.cliArgs); err != nil {
				t.Fatalf("initial Parse(%v) failed: %v", tt.cliArgs, err)
			}
			if !fl.Changed("wrapper-version") {
				t.Fatalf("expected wrapper-version to be marked changed")
			}

			name, args := wrapperCommand(fl.Args())
			sub, reparsed, err := c.parseSubcommand("", name, args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseSubcommand(%q, %v) error = %v, wantErr %v", name, args, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			c, ok := sub.(*syncCmd)
			if !ok {
				t.Fatalf("parseSubcommand(%q, %v) = %T, want *syncCmd", name, args, sub)
			}

			if !reflect.DeepEqual(c.SmartSync, tt.wantSmartSync) {
				t.Errorf("SmartSync = %s, want %s", fmtBoolPtr(c.SmartSync), fmtBoolPtr(tt.wantSmartSync))
			}
			if c.Jobs != tt.wantJobs {
				t.Errorf("Jobs = %d, want %d", c.Jobs, tt.wantJobs)
			}
			if !reflect.DeepEqual(reparsed.Args(), tt.wantProjects) {
				t.Errorf("Args() = %v, want %v", reparsed.Args(), tt.wantProjects)
			}
			for _, flagName := range tt.wantChanged {
				if !reparsed.Changed(flagName) {
					t.Errorf("expected flag %q to be Changed", flagName)
				}
			}
		})
	}
}

func TestParseSubcommand(t *testing.T) {
	writeTestRepoConfig(t)

	tests := []struct {
		name     string
		cmdName  string
		args     []string
		wantCmd  string
		wantJobs int
		wantArgs []string
		wantErr  bool
	}{
		{name: "subcommand", cmdName: "sync", args: []string{"-j4", "build/make"}, wantCmd: "sync", wantJobs: 4, wantArgs: []string{"build/make"}},
		{name: "alias", cmdName: "s", args: []string{"build/make"}, wantCmd: "sync", wantJobs: 20, wantArgs: []string{"build/make"}},
		{name: "alias args are overridden by args", cmdName: "s", args: []string{"-j4"}, wantCmd: "sync", wantJobs: 4, wantArgs: []string{}},
		{name: "unknown", cmdName: "missing", wantErr: true},
		{name: "alias to unknown subcommand", cmdName: "up", wantErr: true},
		{name: "bad flag", cmdName: "s", args: []string{"--bogus"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &repoCmd{}
			sub, fl, err := c.parseSubcommand("", tt.cmdName, tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseSubcommand(%q, %v) error = %v, wantErr %v", tt.cmdName, tt.args, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got := sub.Spec().Name; got != tt.wantCmd {
				t.Errorf("subcommand = %q, want %q", got, tt.wantCmd)
			}
			if s, ok := sub.(*syncCmd); ok && s.Jobs != tt.wantJobs {
				t.Errorf("Jobs = %d, want %d", s.Jobs, tt.wantJobs)
			}
			if !reflect.DeepEqual(fl.Args(), tt.wantArgs) {
				t.Errorf("Args() = %v, want %v", fl.Args(), tt.wantArgs)
			}
		})
	}
}

func TestRepoExecHelp(t *testing.T) {
	for _, arg := range []string{"-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			fl := pflag.NewFlagSet("repo", pflag.ContinueOnError)
			usageCalled := false
			fl.Usage = func() { usageCalled = true }
			err := fl.Parse([]string{arg})
			assert.ErrorContains(t, err, "help requested")
			if !usageCalled {
				t.Errorf("Exec(%q) did not print usage", arg)
			}
		})
	}
}

func ptrTo[T any](v T) *T {
	return &v
}

func fmtBoolPtr(b *bool) string {
	if b == nil {
		return "unset"
	}
	return strconv.FormatBool(*b)
}
