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

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeProgram writes an executable shell script and returns its path.
func fakeProgram(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func testEnv(t *testing.T) *cachemanEnv {
	t.Helper()
	dir := t.TempDir()
	return &cachemanEnv{remote: &remoteServer{addr: "localhost:1"}, baseDir: dir, cacheDir: dir}
}

func TestGlobalArgs(t *testing.T) {
	args := testEnv(t).globalArgs()
	if i := slices.Index(args, "--instance"); i < 0 || i+1 >= len(args) || args[i+1] != "default" {
		t.Errorf("globalArgs() = %v, want --instance default", args)
	}
}

func TestRunnerSuite(t *testing.T) {
	tests := []struct {
		name      string
		script    string
		want      []string // "name=error" or "name=ok"
		wantFatal string   // if set, the trailing "<label>: runner" outcome must contain it
	}{
		{
			name:   "outcomes",
			script: `echo '{"Scenario":"ping","Err":""}'; echo '{"Scenario":"ws","Err":"missing: abc"}'`,
			want:   []string{"lib: ping=ok", "lib: ws=missing: abc"},
		},
		{name: "bad_line", script: `echo garbage`, wantFatal: "bad output line"},
		{name: "no_scenarios", script: `true`, wantFatal: "reported no scenarios"},
		{name: "runner_exit_error", script: `echo '{"Scenario":"ping","Err":""}'; echo boom >&2; exit 3`, want: []string{"lib: ping=ok"}, wantFatal: "boom"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := runnerSuite("lib", fakeProgram(t, tc.script))(t.Context(), testEnv(t))
			if tc.wantFatal != "" {
				if len(out) == 0 || out[len(out)-1].name != "lib: runner" || out[len(out)-1].err == nil {
					t.Fatalf("runnerSuite() = %v, want trailing failing lib: runner outcome", out)
				}
				if got := out[len(out)-1].err.Error(); !strings.Contains(got, tc.wantFatal) {
					t.Errorf("runnerSuite() fatal outcome = %q, want it to contain %q", got, tc.wantFatal)
				}
				out = out[:len(out)-1]
			}
			var got []string
			for _, o := range out {
				s := o.name + "=ok"
				if o.err != nil {
					s = o.name + "=" + o.err.Error()
				}
				got = append(got, s)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("runnerSuite() outcomes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCLISuite(t *testing.T) {
	outOK := cliSuite("base", fakeProgram(t, "exit 0"))(t.Context(), testEnv(t))
	if len(outOK) != 4 {
		t.Fatalf("cliSuite() = %v, want 4 outcomes", outOK)
	}
	for _, o := range outOK {
		if o.err != nil {
			t.Errorf("cliSuite(ok) outcome %s failed: %v", o.name, o.err)
		}
	}
	outFail := cliSuite("base", fakeProgram(t, "echo failed; exit 1"))(t.Context(), testEnv(t))
	for _, o := range outFail {
		if o.err == nil {
			t.Errorf("cliSuite(fail) outcome %s succeeded, want error", o.name)
		}
	}
}

func TestStartRemoteAndCachemanFailure(t *testing.T) {
	remote, err := startRemoteServer()
	if err != nil {
		t.Fatalf("startRemoteServer() = %v, want nil error", err)
	}
	defer remote.stop()
	// The error shows what cacheman printed, as the scratch directory may be gone.
	if _, err := startCacheman(t.Context(), fakeProgram(t, "echo cannot start; exit 1"), t.TempDir(), remote); err == nil ||
		!strings.Contains(err.Error(), "--- last 1 lines of the cacheman stdout/stderr ---\n  cannot start") {
		t.Errorf("startCacheman(immediate exit) = %v, want an error with the cacheman output", err)
	}
}
