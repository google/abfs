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

package ws

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mergestat/timediff"
	"github.com/spf13/pflag"
	"golang.org/x/sync/errgroup"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/args"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/workspaces"
)

type listCmd struct {
	*wsCmd
	long          bool
	out           io.Writer
	errOut        io.Writer
	localMountsFn func() []string
	readStatusFn  func(string) (binding.WorkspaceStatus, error)
	readTimeout   time.Duration
}

const localMountReadTimeout = time.Second

type wsEntry struct {
	name string
	hash entities.Hash
	snap *binding.WSSnapshot
	err  error
}

type localSyncErr struct {
	wsName string
	mount  string
	err    string
}

func localABFSMounts() []string {
	var mounts []string
	for _, fsType := range []string{"casfs", "fuse.abfs"} {
		if pts, err := bindcas.MountPointsForType(fsType); err == nil {
			mounts = append(mounts, pts...)
		}
	}
	return mounts
}

func newListCmd(c *wsCmd) *listCmd {
	return &listCmd{wsCmd: c}
}

func (c *listCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:    "list",
		Usage:   "",
		Aliases: []string{"ls"},
		Desc:    `List the workspaces for this user`,
	}
}

func (c *listCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.BoolVarP(&c.long, "long", "l", false, "List workspaces in long format")
}

func (c *listCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	c.initWorkspaces()

	args.EnsureNoArgs(fl)

	return c.exec(ctx)
}

func (c *listCmd) exec(ctx context.Context) error {
	wsMap, err := c.workspaces.List()
	if err != nil {
		return err
	}

	entries := make([]wsEntry, 0, len(wsMap))
	for wsName, hash := range wsMap {
		entries = append(entries, wsEntry{name: wsName, hash: hash})
	}

	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i := range entries {
		if entries[i].hash == entities.ZeroHash {
			continue
		}
		g.Go(func() error {
			entries[i].snap, entries[i].err = c.workspaces.FetchSnapshotByHash(ctx, entries[i].hash)
			return nil
		})
	}
	_ = g.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	healthy, failed := make([]wsEntry, 0, len(entries)), []wsEntry(nil)
	for _, e := range entries {
		if e.err != nil {
			failed = append(failed, e)
		} else if e.snap != nil {
			healthy = append(healthy, e)
		}
	}

	slices.SortFunc(healthy, func(a, b wsEntry) int {
		if cmp := -a.snap.Time.Compare(b.snap.Time); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.name, b.name)
	})
	slices.SortFunc(failed, func(a, b wsEntry) int {
		return strings.Compare(a.name, b.name)
	})

	out, errOut := c.out, c.errOut
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}

	var w *tabwriter.Writer
	if c.long {
		w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	}

	now := time.Now()
	for _, e := range healthy {
		if c.long {
			activeMounts := e.snap.ActiveMounts(now)
			mountStr := "0 mounts"
			if last, ok := binding.MostRecentMount(activeMounts); ok {
				if len(activeMounts) == 1 {
					mountStr = fmt.Sprintf("1 mount (%s)", last.HostPath())
				} else {
					mountStr = fmt.Sprintf("%d mounts (%s)", len(activeMounts), last.HostPath())
				}
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\tLast changed %s\t%s\n", e.name, e.hash, timediff.TimeDiff(e.snap.Time), mountStr)
		} else {
			_, _ = fmt.Fprintf(out, "%s\n", e.name)
		}
	}
	if w != nil {
		_ = w.Flush()
	}

	for _, se := range c.localSyncErrors(ctx, entries) {
		_, _ = fmt.Fprintf(errOut, "WARNING: workspace %q (%s): sync error: %s\n", se.wsName, se.mount, se.err)
	}

	if len(failed) > 0 {
		for _, e := range failed {
			if entities.IsNotExist(e.err) {
				_, _ = fmt.Fprintf(errOut, "WARNING: workspace %q (%s): snapshot object missing (ref may not have persisted or CAS object lost)\n", e.name, e.hash)
			} else {
				_, _ = fmt.Fprintf(errOut, "WARNING: workspace %q: %v\n", e.name, e.err)
			}
		}
		return clierr.CLIErr("failed to read %d workspace snapshot(s); run `abfs doctor` or `abfs cacheman tail` for details", len(failed))
	}
	return nil
}

func (c *listCmd) localSyncErrors(ctx context.Context, entries []wsEntry) []localSyncErr {
	byName := make(map[string]wsEntry, len(entries))
	for _, e := range entries {
		if e.hash != entities.ZeroHash {
			byName[e.name] = e
		}
	}
	if len(byName) == 0 {
		return nil
	}
	mountsFn := c.localMountsFn
	if mountsFn == nil {
		mountsFn = localABFSMounts
	}
	readStatusFn := c.readStatusFn
	if readStatusFn == nil {
		readStatusFn = workspaces.ReadStatus
	}
	mounts := mountsFn()
	if len(mounts) == 0 {
		return nil
	}
	timeout := c.readTimeout
	if timeout <= 0 {
		timeout = localMountReadTimeout
	}

	type mountStatus struct {
		mount string
		st    binding.WorkspaceStatus
		err   error
	}
	ch := make(chan mountStatus, len(mounts))
	for _, mnt := range mounts {
		go func() {
			st, err := readStatusFn(mnt)
			ch <- mountStatus{mount: mnt, st: st, err: err}
		}()
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var errs []localSyncErr
collect:
	for range mounts {
		select {
		case res := <-ch:
			if res.err != nil || res.st.Name == "" || res.st.LastSyncError == "" {
				continue
			}
			e, ok := byName[res.st.Name]
			if !ok {
				continue
			}
			if e.snap != nil && res.st.UUID != "" && e.snap.UUID != "" {
				if res.st.UUID != e.snap.UUID {
					continue
				}
			} else if res.st.LastSnapshot != e.hash && res.st.PendingSnapshot != e.hash {
				continue
			}
			errs = append(errs, localSyncErr{wsName: res.st.Name, mount: res.mount, err: res.st.LastSyncError})
		case <-ctx.Done():
			break collect
		case <-timer.C:
			break collect
		}
	}
	slices.SortFunc(errs, func(a, b localSyncErr) int {
		if cmp := strings.Compare(a.wsName, b.wsName); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.mount, b.mount)
	})
	return errs
}
