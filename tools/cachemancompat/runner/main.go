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

// Command runner drives a running cacheman through the client library of the tree it is
// built in. cachemancompat builds each tree's own runner (HEAD and the base release), so
// the scenarios of each version exercise the new client against an old cacheman and the
// old client (including the old workspace ref update sequence of mount daemons) against a
// new cacheman.
//
// It prints one JSON object per scenario: {"Scenario": name, "Err": message or ""}.
// Other versions of cachemancompat run this runner and read its output, so its flags
// (-cache-dir) and output fields are only ever added, never renamed or removed.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/google/abfs/binding"
	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/store"
	"github.com/google/abfs/workspaces"
)

const (
	remoteOkTimeout = 60 * time.Second
	// Each attempt references a new snapshot right after writing it. cacheman runs without
	// --eager-push, so the snapshot is uploaded only when the ref update needs it.
	wsAttempts = 5
)

type scenarioFunc func(ctx context.Context, cacheDir string) error

// scenarios is extended by the init functions of the other files.
var scenarios = map[string]scenarioFunc{
	"ping":                               ping,
	"remote-ok":                          remoteOK,
	"put-get-search-refs":                putGetSearchRefs,
	"workspace-ref-update-during-upload": workspaceRefUpdate,
}

// firstScenarios run before the others, which need cacheman connected to the remote.
var firstScenarios = []string{"ping", "remote-ok"}

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cacheDir := fs.String("cache-dir", "", "cache directory of the cacheman under test")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cacheDir == "" {
		_, _ = fmt.Fprintln(stderr, "--cache-dir is required")
		return 2
	}
	var rest []string
	for n := range scenarios {
		if !slices.Contains(firstScenarios, n) {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	names := append(slices.Clone(firstScenarios), rest...)
	enc := json.NewEncoder(stdout)
	ctx := context.Background()
	for _, n := range names {
		res := struct{ Scenario, Err string }{Scenario: n}
		if err := runOne(ctx, scenarios[n], *cacheDir); err != nil {
			res.Err = err.Error()
		}
		if err := enc.Encode(res); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
	}
	return 0
}

// runOne turns a panic (e.g. on an unexpected response shape from the other version) into
// a failure of that scenario, so the remaining scenarios still run and report.
func runOne(ctx context.Context, f scenarioFunc, cacheDir string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return f(ctx, cacheDir)
}

func ping(_ context.Context, cacheDir string) error {
	return cachemanclient.NewHTTPClient(cacheDir).Ping()
}

// remoteOK waits until cacheman reports its remote reachable and then until its sync
// client is ready: released cacheman (v0.1.25 to v0.1.27) answers /remote-ok before
// setupDAGSync stores the sync client, and until then WaitFor returns without waiting and
// PutRefs, XchgRef(s) and /sync/wait fail with "sync client not initialized" (503).
func remoteOK(ctx context.Context, cacheDir string) error {
	cl := cachemanclient.NewHTTPClient(cacheDir)
	deadline := time.Now().Add(remoteOkTimeout)
	if err := poll(ctx, deadline, cl.RemoteOK); err != nil {
		return fmt.Errorf("remote not reachable: %w", err)
	}
	syncReady := func() error {
		_, err := cl.WaitIdle(time.Second)
		return err
	}
	if err := poll(ctx, deadline, syncReady); err != nil {
		return fmt.Errorf("sync client not ready: %w", err)
	}
	return nil
}

// poll calls f until it succeeds, ctx is done (returning ctx.Err() joined with f's last
// error) or the remote-ok deadline passes (returning f's last error).
func poll(ctx context.Context, deadline time.Time, f func() error) error {
	for {
		err := f()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still failing after %s: %w", remoteOkTimeout, err)
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func putGetSearchRefs(ctx context.Context, cacheDir string) error {
	cl := cachemanclient.NewClient(cacheDir, time.Minute)
	defer func() { _ = cl.Close() }()
	st, err := store.NewCASStore(cacheDir, false, time.Minute)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	h, err := putObject(ctx, st)
	if err != nil {
		return err
	}
	// Upload before referencing, the way every release supports; the workspace scenario
	// covers the sequence the tree's own workspace code uses.
	if err := cl.WaitFor(time.Minute, 1.0, []entities.Hash{h}); err != nil {
		return fmt.Errorf("WaitFor upload: %w", err)
	}
	ref := "refs/abfs/compat/put-get"
	if err := cl.PutRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []entities.RefHash{{Ref: ref, Hash: h}}, true); err != nil {
		return fmt.Errorf("PutRefs: %w", err)
	}
	got, err := cl.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, []string{ref, ref + "-missing"})
	if err != nil {
		return fmt.Errorf("GetRefs: %w", err)
	}
	if len(got) != 2 || got[0] != h || !got[1].IsZero() {
		return fmt.Errorf("GetRefs = %v, want [%s %s] (the second ref was never written)", got, h, entities.ZeroHash)
	}
	found, err := cl.SearchRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, "refs/abfs/compat/", 0)
	if err != nil {
		return fmt.Errorf("SearchRefs: %w", err)
	}
	for _, r := range found {
		if r.Ref == ref && r.Hash == h {
			return nil
		}
	}
	return fmt.Errorf("SearchRefs = %v, missing %s", found, ref)
}

// workspaceRefUpdate runs the tree's own workspace ref update (what mount daemons do on
// every sync) referencing a snapshot that was just written to the cache and is not
// uploaded yet, so the update reaches the remote before the object it references.
func workspaceRefUpdate(ctx context.Context, cacheDir string) error {
	cl := cachemanclient.NewClient(cacheDir, time.Minute)
	defer func() { _ = cl.Close() }()
	st, err := store.NewCASStore(cacheDir, false, time.Minute)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	ws := &workspaces.Workspaces{User: "cachemancompat", Store: st, Cacheman: cl}
	prev := entities.ZeroHash
	for i := 0; i < wsAttempts; i++ {
		snap, encoded, err := newSnapshot()
		if err != nil {
			return err
		}
		if err := st.PutObject(ctx, snap.Hash, encoded); err != nil {
			return fmt.Errorf("PutObject: %w", err)
		}
		h := snap.Hash
		if err := ws.PutSnapshotHash(ctx, "compat", h, prev); err != nil {
			return fmt.Errorf("attempt %d: PutSnapshotHash right after writing the snapshot: %w", i+1, err)
		}
		got, err := ws.SnapshotHash(ctx, "compat")
		if err != nil {
			return fmt.Errorf("attempt %d: SnapshotHash: %w", i+1, err)
		}
		if got != h {
			return fmt.Errorf("attempt %d: SnapshotHash = %s, want %s", i+1, got, h)
		}
		prev = h
	}
	return nil
}

// putObject writes a new link-free object and returns its hash.
func putObject(ctx context.Context, st *store.CASStore) (entities.Hash, error) {
	obj, encoded, err := newObject()
	if err != nil {
		return entities.ZeroHash, err
	}
	if err := st.PutObject(ctx, obj.Hash, encoded); err != nil {
		return entities.ZeroHash, fmt.Errorf("PutObject: %w", err)
	}
	return obj.Hash, nil
}

// newObject returns a new encoded link-free object without writing it. It is a
// build-request object because cacheman only syncs object types registered in
// objects.Factory (raw blobs fail with `no factory registered for type "blob"`).
func newObject() (*binding.BuildRequest, []byte, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	obj := &binding.BuildRequest{
		Version:      binding.CurrentBuildRequestVersion,
		RequestCtx:   binding.BuildRequestCtx{UserName: "cachemancompat"},
		BuildCommand: fmt.Sprintf("cachemancompat %x", nonce),
	}
	encoded, err := obj.EncodeBytes()
	if err != nil {
		return nil, nil, err
	}
	return obj, encoded, nil
}

// newSnapshot returns a new encoded workspace snapshot of an empty tree without writing
// it, so that the workspace refs hold what `abfs ws list` decodes. Its only link is the
// empty directory, which every remote has; Time makes each snapshot new.
func newSnapshot() (*binding.WSSnapshot, []byte, error) {
	obj := &binding.WSSnapshot{
		Version:  binding.CurrentWSSnapshotVersion,
		Time:     time.Now(),
		Snapshot: binding.Snapshot{Root: entities.EmptyDirHash},
	}
	encoded, err := obj.EncodeBytes()
	if err != nil {
		return nil, nil, err
	}
	return obj, encoded, nil
}
