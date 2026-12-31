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
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeABFSEnv makes the test binary act as `abfs cacheman run` (see fakeABFS) for the
// given side.
const fakeABFSEnv = "CACHEMANCOMPAT_FAKE_ABFS"

func TestMain(m *testing.M) {
	if side := os.Getenv(fakeABFSEnv); side != "" {
		os.Exit(fakeABFS(side, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeABFS stands in for `abfs cacheman run` of one side: it records the side in
// <cache>/side, writes a debug log where cacheman does and answers /ping on
// <cache>/http.socket until interrupted.
func fakeABFS(side string, args []string) int {
	i := slices.Index(args, "-c")
	if i < 0 || i+1 >= len(args) {
		fmt.Fprintln(os.Stderr, "fake abfs: no -c <cache dir>")
		return 2
	}
	cacheDir := args[i+1]
	if err := os.WriteFile(filepath.Join(cacheDir, "side"), []byte(side), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	logDir := filepath.Join(os.Getenv("ABFS_BASE_DIR"), "default", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(logDir, "cacheman"), []byte("fake "+side+" cacheman debug log\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ln, err := net.Listen("unix", filepath.Join(cacheDir, "http.socket"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "true") }))
	}()
	<-ctx.Done()
	return 0
}

// fakeSideABFS returns an executable that acts as the abfs of side: `cacheman run` runs the
// test binary as fakeABFS, other commands succeed right away.
func fakeSideABFS(t *testing.T, side string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return fakeProgram(t, fmt.Sprintf(`case " $* " in *" run "*) %s=%s exec %q "$@";; esac`, fakeABFSEnv, side, self))
}

// fakeRunner returns a runner with one scenario "s" that fails against a cacheman of
// failSide ("" never fails).
func fakeRunner(t *testing.T, failSide string) string {
	t.Helper()
	return fakeProgram(t, fmt.Sprintf(`if [ "$(cat "$2/side")" = %q ]; then
  echo '{"Scenario":"s","Err":"broken"}'
else
  echo '{"Scenario":"s","Err":""}'
fi`, failSide))
}

func TestRunScenarios(t *testing.T) {
	for _, tc := range []struct {
		name           string
		headRunnerFail string
		want           []string // "<direction> <scenario>=ok|FAIL"
		wantErr        string
	}{
		{
			name: "compatible",
			want: []string{
				"new-client->old-cacheman head client library: s=ok",
				"new-client->old-cacheman head: abfs cacheman ping=ok",
				"new-client->old-cacheman head: abfs cacheman remote-ok=ok",
				"new-client->old-cacheman head: abfs cacheman wait=ok",
				"new-client->old-cacheman head: abfs ws list=ok",
				"old-client->new-cacheman base client library: s=ok",
				"old-client->new-cacheman base: abfs cacheman ping=ok",
				"old-client->new-cacheman base: abfs cacheman remote-ok=ok",
				"old-client->new-cacheman base: abfs cacheman wait=ok",
				"old-client->new-cacheman base: abfs ws list=ok",
			},
		},
		{
			name:           "skew_fails",
			headRunnerFail: "base",
			want: []string{
				"new-client->old-cacheman head client library: s=FAIL",
				"new-client->old-cacheman head: abfs cacheman ping=ok",
				"new-client->old-cacheman head: abfs cacheman remote-ok=ok",
				"new-client->old-cacheman head: abfs cacheman wait=ok",
				"new-client->old-cacheman head: abfs ws list=ok",
				"old-client->new-cacheman base client library: s=ok",
				"old-client->new-cacheman base: abfs cacheman ping=ok",
				"old-client->new-cacheman base: abfs cacheman remote-ok=ok",
				"old-client->new-cacheman base: abfs cacheman wait=ok",
				"old-client->new-cacheman base: abfs ws list=ok",
			},
		},
		{
			name:           "control_fails",
			headRunnerFail: "head",
			wantErr:        "fails even without version skew, fix the harness or the tree first: broken\n  --- last 1 lines of the cacheman debug log ---\n  fake head cacheman debug log",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bins := Binaries{
				HeadABFS:   fakeSideABFS(t, "head"),
				BaseABFS:   fakeSideABFS(t, "base"),
				HeadRunner: fakeRunner(t, tc.headRunnerFail),
				BaseRunner: fakeRunner(t, ""),
			}
			results, err := RunScenarios(t.Context(), bins, t.TempDir())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("RunScenarios() = %v, %v; want error containing %q", results, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("RunScenarios() = %v, want nil error", err)
			}
			var got []string
			for _, r := range results {
				state := "ok"
				if r.Err != "" {
					state = "FAIL"
					// The failure carries the end of the log of the cacheman it ran
					// against, not a path into the scratch directory.
					if r.Err != "broken" || !strings.Contains(r.Log, "fake base cacheman debug log") {
						t.Errorf("RunScenarios() failed result = %+v, want Err \"broken\" and the base cacheman log", r)
					}
				}
				got = append(got, fmt.Sprintf("%s %s=%s", r.Direction, r.Scenario, state))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("RunScenarios() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRunScenariosInterrupted checks that an interrupt, which kills the runner in the
// middle of a scenario, is reported as such and not as a harness failure or an
// incompatibility.
func TestRunScenariosInterrupted(t *testing.T) {
	headABFS, baseABFS := fakeSideABFS(t, "head"), fakeSideABFS(t, "base")

	t.Run("before_the_control_run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		bins := Binaries{HeadABFS: headABFS, BaseABFS: baseABFS, HeadRunner: fakeRunner(t, ""), BaseRunner: fakeRunner(t, "")}
		if results, err := RunScenarios(ctx, bins, t.TempDir()); !errors.Is(err, context.Canceled) || results != nil {
			t.Errorf("RunScenarios(canceled) = %v, %v; want context.Canceled and no results", results, err)
		}
	})

	t.Run("during_the_skew_run", func(t *testing.T) {
		// The head runner signals when it runs against the base cacheman and then hangs
		// until it is killed.
		started := filepath.Join(t.TempDir(), "started")
		headRunner := fakeProgram(t, fmt.Sprintf(`if [ "$(cat "$2/side")" = base ]; then
  touch %q
  exec sleep 60
fi
echo '{"Scenario":"s","Err":""}'`, started))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for {
				if _, err := os.Stat(started); err == nil {
					cancel()
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}()
		bins := Binaries{HeadABFS: headABFS, BaseABFS: baseABFS, HeadRunner: headRunner, BaseRunner: fakeRunner(t, "")}
		results, err := RunScenarios(ctx, bins, t.TempDir())
		if !errors.Is(err, context.Canceled) || results != nil {
			t.Errorf("RunScenarios(interrupted during skew) = %v, %v; want context.Canceled and no results", results, err)
		}
		if _, err := os.Stat(started); err != nil {
			t.Errorf("head runner never ran against the base cacheman: %v", err)
		}
	})
}
