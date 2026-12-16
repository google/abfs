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

package collector

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// deleteCase is a cycle whose every delete precondition holds, at the
// production timings, unless a test changes it.
type deleteCase struct {
	r  *Report
	ev *deleteEvidence
	o  *DeleteOpts
}

func newDeleteCase() *deleteCase {
	snapshot := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	listSnapshot := snapshot.Add(-96 * time.Hour)
	complete := listSnapshot.Add(time.Hour)
	o := &DeleteOpts{CondemnOpts: DefaultCondemnOpts()}
	o.MinReplicas = 2
	var servers []gc.Server
	for _, id := range []string{"srv-0-aa", "srv-1-bb", "srv-2-cc"} {
		servers = append(servers, liveServer(id, snapshot))
	}
	return &deleteCase{
		r: &Report{SnapshotTime: snapshot, Consistency: ConsistencyReport{Ran: true}},
		ev: &deleteEvidence{
			snapshot: snapshot,
			holds:    &listHolds{records: map[int64]*ListRecord{4: {Cycle: 4, SnapshotTime: listSnapshot, CompleteTime: complete, CacheTTL: 6 * time.Hour}}},
			servers:  &serverEvidence{servers: servers, readTime: snapshot},
			instance: instanceEvidence{clusters: []string{"c1"}},
		},
		o: o,
	}
}

// stoppedServer is a server that stopped cleanly at stopped.
func stoppedServer(id string, stopped time.Time) gc.Server {
	s := liveServer(id, stopped)
	s.LastSeen, s.StoppedAt = stopped, stopped
	return s
}

func (c *deleteCase) addServer(s gc.Server) {
	c.ev.servers.servers = append(c.ev.servers.servers, s)
}

func liveMounts(count string, n int64) func(c *deleteCase) {
	return func(c *deleteCase) {
		m := &c.r.LiveMounts
		m.Live = n
		switch count {
		case "without_keepalive":
			m.WithoutKeepAlive = n
		case "without_local_write_check":
			m.WithoutLocalWriteCheck = n
		case "touch_interval_too_long":
			m.TouchIntervalTooLong = n
		}
		m.Samples = map[string][]MountSample{count: {{Details: "d1", Host: "host-a", User: "u"}}}
	}
}

// Each delete precondition stops the delete on its own, and the conditions
// that keep the evidence intact do not.
func TestDeleteBlockers(t *testing.T) {
	tests := []struct {
		name         string
		change       func(c *deleteCase)
		want         []string
		wantWarnings []string
	}{
		{"all hold", func(c *deleteCase) {}, nil, nil},

		// The list records; which lists are eligible is the plan's.
		{"list records not read", func(c *deleteCase) { c.ev.holds = &listHolds{err: errors.New("table not found")} }, []string{"the GC list records could not be read"}, nil},
		{"no complete list", func(c *deleteCase) { c.ev.holds = &listHolds{records: map[int64]*ListRecord{}} }, nil, nil},

		// The processes of the window. A crash or a lost touch refuses
		// nothing: the delete rule rests on no buffered touch.
		{"crashed predecessor within the grace", func(c *deleteCase) {
			s := liveServer("srv-0-old", c.ev.snapshot)
			s.LastSeen = c.ev.snapshot.Add(-10 * time.Hour)
			c.addServer(s)
		}, nil, nil},
		{"clean stop with losses 2 h ago", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-2*time.Hour))
			s.TouchLossTime = s.StoppedAt
			c.addServer(s)
		}, nil, nil},
		{"live server that lost touches and map row touches", func(c *deleteCase) {
			c.ev.servers.servers[1].TouchLossTime = c.ev.snapshot.Add(-time.Hour)
			c.ev.servers.servers[1].MapRowLossTime = c.ev.snapshot.Add(-time.Hour)
		}, nil, nil},
		{"server of an older version within the grace", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-2*time.Hour))
			s.Version = gc.ExtractorVersion - 1
			c.addServer(s)
		}, []string{"server srv-0-old: follows the GC rules of version 4, older than version 5 of this collector"}, nil},
		{"server of an older version before the window", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-73*time.Hour))
			s.Version = gc.ExtractorVersion - 1
			c.addServer(s)
		}, nil, nil},
		{"stopped server of the window with touch interval 0", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-2*time.Hour))
			s.TouchInterval = 0
			c.addServer(s)
		}, []string{"server srv-0-old: writes no touches"}, nil},
		{"stopped server of the window with TTL 0", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-2*time.Hour))
			s.CacheTTL = 0
			c.addServer(s)
		}, []string{"server srv-0-old: keeps cache entries without a TTL"}, nil},
		{"stopped server of the window with a TTL the grace does not cover", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-2*time.Hour))
			s.CacheTTL = 70 * time.Hour
			c.addServer(s)
		}, []string{"grace 72h0m0s is shorter than the cache TTL 70h0m0s of server srv-0-old plus the longest push 3h0m0s"}, nil},
		{"stopped server before the window with bad settings", func(c *deleteCase) {
			s := stoppedServer("srv-0-old", c.ev.snapshot.Add(-73*time.Hour))
			s.TouchInterval, s.CacheTTL, s.LinkValidation = 0, 0, false
			c.addServer(s)
		}, nil, nil},
		{"server without link validation", func(c *deleteCase) {
			c.ev.servers.servers[1].LinkValidation = false
		}, []string{"server srv-1-bb runs without link validation"}, nil},

		{"no server evidence", func(c *deleteCase) { c.ev.servers = nil }, []string{"the GC servers were not read"}, nil},

		// The Bigtable instance.
		{"two clusters", func(c *deleteCase) { c.ev.instance.clusters = []string{"c1", "c2"} }, []string{"has 2 clusters"}, nil},
		{"cluster listing denied", func(c *deleteCase) {
			c.ev.instance.clusters, c.ev.instance.clustersErr = nil, status.Error(codes.PermissionDenied, "denied")
		}, []string{"cannot list the clusters of the Bigtable instance (the collector needs bigtable.clusters.list)"}, nil},
		{"cluster listing failed", func(c *deleteCase) {
			c.ev.instance.clusters, c.ev.instance.clustersErr = nil, status.Error(codes.Unavailable, "try later")
		}, []string{"cannot list the clusters of the Bigtable instance: rpc error: code = Unavailable desc = try later"}, nil},
		{"profile without transactions", func(c *deleteCase) {
			c.ev.instance.probeErr = status.Error(codes.FailedPrecondition, "Single-row transactions are not allowed by this app profile")
		}, []string{"refused a conditional write"}, nil},
		{"profile refusal as invalid argument", func(c *deleteCase) {
			c.ev.instance.probeErr = status.Error(codes.InvalidArgument, "bad profile")
		}, []string{"refused a conditional write"}, nil},
		{"probe failed otherwise", func(c *deleteCase) {
			c.ev.instance.probeErr = status.Error(codes.Unavailable, "try later")
		}, []string{"the conditional write probe failed: rpc error: code = Unavailable desc = try later"}, nil},
		{"probe denied", func(c *deleteCase) {
			c.ev.instance.probeErr = status.Error(codes.PermissionDenied, "denied")
		}, []string{"the conditional write probe failed (the collector needs bigtable.tables.readRows and bigtable.tables.mutateRows)"}, nil},

		{"ref removal failed", func(c *deleteCase) { c.ev.refRemovalErr = errors.New("aborted") }, []string{"the removal of expired refs failed: aborted"}, nil},

		// Client caches.
		{"live mount without keep-alive, blobs allowed", liveMounts("without_keepalive", 1), []string{"1 live mounts run without the GC keep-alive, so their caches may hold the only copy of a blob, tree or eval object they wrote, for example details d1 of u@host-a; set gc-keepalive"}, nil},
		{"live mount without keep-alive, accepted", func(c *deleteCase) {
			liveMounts("without_keepalive", 1)(c)
			c.o.AcceptMountsWithoutKeepAlive = true
		}, nil, []string{"1 live mounts run without the GC keep-alive, so their caches may hold the only copy of a blob, tree or eval object they wrote, for example details d1 of u@host-a"}},
		{"live mount without keep-alive, accepted, after a map row loss", func(c *deleteCase) {
			liveMounts("without_keepalive", 1)(c)
			c.o.AcceptMountsWithoutKeepAlive = true
			c.ev.servers.servers[2].MapRowLossTime = c.ev.snapshot.Add(-time.Hour)
		}, nil, []string{"1 live mounts run without the GC keep-alive, so their caches may hold the only copy of a blob, tree or eval object they wrote, for example details d1 of u@host-a"}},
		{"live mount without keep-alive, commits only", func(c *deleteCase) {
			liveMounts("without_keepalive", 1)(c)
			c.o.Types = []string{"commit"}
		}, nil, nil},
		{"live mount without keep-alive, eval responses allowed", func(c *deleteCase) {
			liveMounts("without_keepalive", 1)(c)
			c.o.Types = []string{"commit", "eval-response"}
		}, []string{"1 live mounts run without the GC keep-alive"}, nil},
		{"keep-alive mount without the local write check, blobs allowed", liveMounts("without_local_write_check", 1), []string{"1 live mounts with the GC keep-alive run with a cacheman that does not keep locally written content"}, nil},
		{"keep-alive mount without the local write check, commits only", func(c *deleteCase) {
			liveMounts("without_local_write_check", 1)(c)
			c.o.Types = []string{"commit"}
		}, nil, nil},
		{"keep-alive mount with a 40 h touch interval", liveMounts("touch_interval_too_long", 1), []string{"1 live mounts touch their objects less often than the grace allows, for example details d1 of u@host-a"}, nil},
		{"server lost map row touches", func(c *deleteCase) { c.ev.servers.servers[2].MapRowLossTime = c.ev.snapshot.Add(-time.Hour) }, nil, nil},

		// Writers without --gc.
		{"too_new key without a gc row", func(c *deleteCase) {
			c.r.Consistency.TooNew = 2
			c.ev.tooNew = &TooNewReport{Keys: 2, WithoutGCRow: 1, Samples: []string{"ab12"}}
		}, []string{"1 objects without a gc row were written during the consistency scan, for example ab12: a server without --gc is running"}, nil},
		{"too_new keys with gc rows", func(c *deleteCase) {
			c.r.Consistency.TooNew = 2
			c.ev.tooNew = &TooNewReport{Keys: 2, Gone: 1}
		}, nil, nil},
		{"too_new keys not checked", func(c *deleteCase) { c.r.Consistency.TooNew = 2 }, []string{"were not checked"}, nil},
		{"too_new check failed", func(c *deleteCase) {
			c.r.Consistency.TooNew = 2
			c.ev.tooNewErr = errors.New("unavailable")
		}, []string{"cannot read the gc rows of the objects written during the consistency scan: unavailable"}, nil},
		{"many too_new keys with gc rows", func(c *deleteCase) {
			c.r.Consistency.TooNew = 2_000_000
			c.ev.tooNew = &TooNewReport{Keys: 2_000_000, NotHashes: 1, Gone: 300}
		}, nil, nil},
		{"too_new keys not all checked", func(c *deleteCase) {
			c.r.Consistency.TooNew = 2
			c.ev.tooNew = &TooNewReport{Keys: 1}
		}, []string{"only 1 of the 2 objects written during the consistency scan were checked for a gc row"}, nil},
		{"too_new key without a gc row before the check stopped", func(c *deleteCase) {
			c.r.Consistency.TooNew = 3
			c.ev.tooNew = &TooNewReport{Keys: 2, WithoutGCRow: 1, Samples: []string{"ab12"}}
		}, []string{"1 objects without a gc row were written during the consistency scan, for example ab12"}, nil},
		{"too_new key without a gc row before a read failed", func(c *deleteCase) {
			c.r.Consistency.TooNew = 3
			c.ev.tooNew = &TooNewReport{Keys: 2, WithoutGCRow: 1, Samples: []string{"ab12"}}
			c.ev.tooNewErr = errors.New("unavailable")
		}, []string{"1 objects without a gc row were written during the consistency scan, for example ab12"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newDeleteCase()
			tt.change(c)
			got, warnings := deleteBlockers(c.r, c.ev, c.o)
			require.Len(t, got, len(tt.want), "%q", got)
			for i, w := range tt.want {
				require.Contains(t, got[i], w)
			}
			require.Equal(t, tt.wantWarnings, warnings)
		})
	}
}

// The second server read refuses when the evidence of the first read broke
// since, and when the live mounts touch too seldom for the servers that run
// now. It does not wait for heartbeats, and losses refuse nothing.
func TestCheckServersAgain(t *testing.T) {
	ctx := context.Background()
	c := newDeleteCase()
	snapshot := c.r.SnapshotTime
	evidence := func(change func(e *serverEvidence)) *serverEvidence {
		e := &serverEvidence{readTime: snapshot.Add(10 * time.Minute)}
		for _, id := range []string{"srv-0-aa", "srv-1-bb", "srv-2-cc"} {
			e.servers = append(e.servers, liveServer(id, snapshot.Add(10*time.Minute)))
		}
		if change != nil {
			change(e)
		}
		return e
	}
	check := func(e *serverEvidence) []string {
		t.Helper()
		reasons, err := checkServersAgain(ctx, func(context.Context) (*serverEvidence, error) { return e, nil }, c.r, c.o)
		require.NoError(t, err)
		return reasons
	}

	require.Empty(t, check(evidence(nil)))
	// Losses refuse nothing.
	require.Empty(t, check(evidence(func(e *serverEvidence) {
		e.servers[2].TouchLossTime = snapshot.Add(5 * time.Minute)
		e.servers[2].MapRowLossTime = snapshot.Add(5 * time.Minute)
	})))
	reasons, err := checkServersAgain(ctx, func(context.Context) (*serverEvidence, error) { return nil, errors.New("unavailable") }, c.r, c.o)
	require.NoError(t, err)
	require.Equal(t, []string{"the second read of the GC servers failed: unavailable"}, reasons)

	// A server of an older version seen only by the second read refuses.
	require.Equal(t, []string{"server srv-2-cc: follows the GC rules of version 4, older than version 5 of this collector", "replica srv-2-cc: follows the GC rules of version 4, older than version 5 of this collector"},
		check(evidence(func(e *serverEvidence) { e.servers[2].Version = gc.ExtractorVersion - 1 })))

	// The live hosts are counted again.
	require.Equal(t, []string{"1 server hosts write a GC heartbeat, but at least 2 are expected"}, check(evidence(func(e *serverEvidence) { e.servers = e.servers[:1] })))

	// The touch interval of the live mounts is checked against the servers
	// of this read: a server with a longer touch interval leaves a mount less
	// time between its touches, and so does one with a longer cache TTL,
	// whose answer may rest on a touch that old.
	c.r.LiveMounts.longestTouch = 35 * time.Hour
	settings := func(touch, ttl time.Duration) func(e *serverEvidence) {
		return func(e *serverEvidence) {
			for i := range e.servers {
				e.servers[i].TouchInterval, e.servers[i].CacheTTL = 30*time.Hour, time.Hour
			}
			e.servers[2].TouchInterval, e.servers[2].CacheTTL = touch, ttl
		}
	}
	require.Empty(t, check(evidence(settings(30*time.Hour, time.Hour))))
	tooSeldom := []string{"live mounts touch their objects every 35h0m0s, too seldom for the grace 72h0m0s less the longest touch interval and cache TTL of the servers that run now"}
	require.Equal(t, tooSeldom, check(evidence(settings(36*time.Hour, time.Hour))))
	require.Equal(t, tooSeldom, check(evidence(settings(30*time.Hour, 6*time.Hour))))

	// A map row loss no longer shortens the limit: a mount at 1.1 x 37 h
	// fits 72 h less 30 h, 1 h and a minute.
	c.r.LiveMounts.longestTouch = 37 * time.Hour
	require.Empty(t, check(evidence(func(e *serverEvidence) {
		settings(30*time.Hour, time.Hour)(e)
		e.servers[2].MapRowLossTime = snapshot.Add(-time.Hour)
	})))
	c.o.Types = []string{"commit"}
	require.Empty(t, check(evidence(settings(36*time.Hour, time.Hour))))
}

// The objects written during the consistency scan are read again: one that
// still has no gc row was written by a server without --gc, and one without
// a gc row or an objects row is gone. A read that stalls ends at the
// deadline of its attempt and is tried again.
func TestTooNewCheck(t *testing.T) {
	require := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var reads atomic.Int32
	stall := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		if strings.HasSuffix(method, "/ReadRows") {
			// Two of the reads, which the batches in flight share.
			if n := reads.Add(1); n == 1 || n == 3 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}
		return streamer(ctx, desc, cc, method, opts...)
	})
	client := newHooksTestBigtable(t, stall)
	put := func(table, key, family, column string) {
		mut := bigtable.NewMutation()
		mut.Set(family, column, bigtable.Now(), []byte("x"))
		require.NoError(client.Open(table).Apply(ctx, key, mut))
	}
	keys := testHashes(250)
	var all []string
	for i, k := range keys {
		all = append(all, k.String())
		if i%5 == 4 {
			continue // gone again
		}
		put(gc.ObjectsTable, k.String(), gc.ObjectsMetaFamily, "type")
		if i != 7 && i != 201 {
			put(gc.TableName, k.String(), gc.EdgesFamily, gc.LinksColumn)
		}
	}
	// A touch alone is not a gc row.
	put(gc.TableName, keys[7].String(), gc.TouchFamily, gc.TouchColumn)
	all = append(all, "abfs-setup-check")

	reads.Store(0)
	check := newTooNewCheck(client, writeBudget{deadline: 200 * time.Millisecond})
	check.start(ctx)
	for lo := 0; lo < len(all); lo += tooNewBatch {
		require.True(check.send(ctx, all[lo:min(lo+tooNewBatch, len(all))]))
	}
	rep, err := check.wait()
	require.NoError(err)
	require.Equal(&TooNewReport{Keys: 251, NotHashes: 1, Gone: 50, WithoutGCRow: 2, Samples: slices.Sorted(slices.Values([]string{keys[7].String(), keys[201].String()}))}, rep)
}

// A read that fails after the check found an object without a gc row does
// not hide that object: the report keeps it with the error, and the delete
// is refused naming it.
func TestTooNewCheck_ReadFailsAfterWriterFound(t *testing.T) {
	require := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys := testHashes(2 * tooNewBatch)
	without := keys[0].String()
	// Every read of gc rows fails, except the one of the batch with the
	// object without a gc row.
	client := newHooksTestBigtable(t, readHook(func(ctx context.Context, req *bigtablepb.ReadRowsRequest) error {
		if strings.HasSuffix(req.GetTableName(), "/"+gc.TableName) && !slices.ContainsFunc(req.GetRows().GetRowKeys(), func(k []byte) bool { return string(k) == without }) {
			return status.Error(codes.PermissionDenied, "read refused by the test")
		}
		return nil
	}))
	put := func(table, key, family, column string) {
		mut := bigtable.NewMutation()
		mut.Set(family, column, bigtable.Now(), []byte("x"))
		require.NoError(client.Open(table).Apply(ctx, key, mut))
	}
	var all []string
	for _, k := range keys {
		all = append(all, k.String())
		put(gc.ObjectsTable, k.String(), gc.ObjectsMetaFamily, "type")
		if k.String() != without {
			put(gc.TableName, k.String(), gc.EdgesFamily, gc.LinksColumn)
		}
	}

	check := newTooNewCheck(client, writeBudget{deadline: time.Second})
	check.start(ctx)
	require.True(check.send(ctx, all[:tooNewBatch]))
	require.Eventually(func() bool {
		check.mu.Lock()
		defer check.mu.Unlock()
		return check.rep.Keys == tooNewBatch
	}, 5*time.Second, 5*time.Millisecond)
	require.True(check.send(ctx, all[tooNewBatch:]))
	rep, err := check.wait()
	require.ErrorContains(err, "failed to read the gc rows of the objects written during the scan")
	require.Equal(&TooNewReport{Keys: tooNewBatch, WithoutGCRow: 1, Samples: []string{without}}, rep)

	c := newDeleteCase()
	c.r.Consistency.TooNew = int64(len(all))
	c.ev.tooNew, c.ev.tooNewErr = rep, err
	reasons, _ := deleteBlockers(c.r, c.ev, c.o)
	require.Equal([]string{"1 objects without a gc row were written during the consistency scan, for example " + without + ": a server without --gc is running"}, reasons)
}

// The consistency scan of a delete cycle checks every object written during
// it, however many, and only those: with a gc row written after the scan of
// the table abfsgc, the delete goes ahead; one object without a gc row refuses
// it. A check that fails does not fail the scan, and refuses the delete.
func TestCheckConsistency_ChecksTooNewKeys(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	client := newHooksTestBigtable(t)
	old := bigtable.Time(time.Now().Add(-time.Hour))
	const n = 12_000
	keys := testHashes(n + 2)
	meta := func(ts bigtable.Timestamp) *bigtable.Mutation {
		mut := bigtable.NewMutation()
		mut.Set(gc.ObjectsMetaFamily, "type", ts, []byte("blob"))
		return mut
	}
	edges := func(ts bigtable.Timestamp) *bigtable.Mutation {
		mut := bigtable.NewMutation()
		mut.Set(gc.EdgesFamily, gc.LinksColumn, ts, gc.PackEdges(nil))
		mut.Set(gc.EdgesFamily, gc.TypeColumn, ts, []byte("blob"))
		mut.Set(gc.EdgesFamily, gc.VersionColumn, ts, versionBytes(gc.ExtractorVersion))
		return mut
	}
	bulk := func(table string, keys []Hash, mut func(bigtable.Timestamp) *bigtable.Mutation) {
		var rows []string
		var muts []*bigtable.Mutation
		for _, k := range keys {
			rows, muts = append(rows, k.String()), append(muts, mut(bigtable.Now()))
		}
		errs, err := client.Open(table).ApplyBulk(ctx, rows, muts)
		require.NoError(err)
		require.Nil(errs)
	}
	// One object with a gc row, and one without written before the scan.
	require.NoError(client.Open(gc.TableName).Apply(ctx, keys[0].String(), edges(old)))
	require.NoError(client.Open(gc.ObjectsTable).Apply(ctx, keys[0].String(), meta(old)))
	require.NoError(client.Open(gc.ObjectsTable).Apply(ctx, keys[1].String(), meta(old)))
	bulk(gc.ObjectsTable, keys[2:], meta)

	bounds, err := splitRange("", "", 4)
	require.NoError(err)
	bounds = prefixBounds(bounds)
	g, _, err := scanNodes(ctx, client.Open(gc.TableName), bounds, time.Now().Add(-72*time.Hour))
	require.NoError(err)
	// The gc rows of the new objects land after the scan of the table abfsgc, as
	// those of uploads during a cycle do; one object has none.
	without := keys[n/2].String()
	bulk(gc.TableName, slices.DeleteFunc(slices.Clone(keys[2:]), func(k Hash) bool { return k.String() == without }), edges)

	scanWith := func(b writeBudget) *consistencyScan {
		scan, err := checkConsistency(ctx, client.Open(gc.ObjectsTable), bounds, g, newBitmap(g.size()), time.Now().Add(-time.Minute), true, newTooNewCheck(client, b))
		require.NoError(err)
		require.Equal(int64(1), scan.report.MissingGCRows)
		require.Equal(int64(n), scan.report.TooNew)
		return scan
	}
	blockers := func(scan *consistencyScan) []string {
		c := newDeleteCase()
		c.r.Consistency = *scan.report
		c.ev.tooNew, c.ev.tooNewErr = scan.tooNew, scan.tooNewErr
		reasons, _ := deleteBlockers(c.r, c.ev, c.o)
		return reasons
	}

	scan := scanWith(writeBudget{deadline: time.Second})
	require.NoError(scan.tooNewErr)
	require.Equal(&TooNewReport{Keys: n, WithoutGCRow: 1, Samples: []string{without}}, scan.tooNew)
	reasons := blockers(scan)
	require.Len(reasons, 1)
	require.Contains(reasons[0], "1 objects without a gc row were written during the consistency scan, for example "+without)

	require.NoError(client.Open(gc.TableName).Apply(ctx, without, edges(bigtable.Now())))
	scan = scanWith(writeBudget{deadline: time.Second})
	require.Equal(&TooNewReport{Keys: n}, scan.tooNew)
	require.Empty(blockers(scan))

	expiring := &Lease{}
	expiring.expiry.Store(time.Now().Add(time.Minute).UnixNano())
	scan = scanWith(writeBudget{deadline: DefaultWriteDeadline, lease: expiring})
	require.Equal(&TooNewReport{}, scan.tooNew)
	require.ErrorIs(scan.tooNewErr, errLeaseExpiring)
	reasons = blockers(scan)
	require.Len(reasons, 1)
	require.Contains(reasons[0], "cannot read the gc rows of the objects written during the consistency scan")

	// A scan without a check, as in a dry run or a condemn cycle, reads
	// nothing more.
	scan, err = checkConsistency(ctx, client.Open(gc.ObjectsTable), bounds, g, newBitmap(g.size()), time.Now().Add(-time.Minute), false, nil)
	require.NoError(err)
	require.Nil(scan.tooNew)
	require.NoError(scan.tooNewErr)
}

// The evidence of a delete carries the snapshot, the list records and the
// servers the cycle read.
func TestNewDeleteEvidence(t *testing.T) {
	start := time.Now()
	lease := &Lease{Cycle: 7, Start: start}
	servers := &serverEvidence{readTime: start}
	holds := &listHolds{records: map[int64]*ListRecord{}}
	ev := newDeleteEvidence(lease, &Result{servers: servers, holds: holds})
	require.Equal(t, &deleteEvidence{snapshot: start, holds: holds, servers: servers}, ev)
}

// readHook returns a dial option that runs hook before each ReadRows request
// of the client; an error it returns fails the read.
func readHook(hook func(ctx context.Context, req *bigtablepb.ReadRowsRequest) error) grpc.DialOption {
	return grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		s, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil || !strings.HasSuffix(method, "/ReadRows") {
			return s, err
		}
		return &hookedRead{ClientStream: s, hook: hook}, nil
	})
}

type hookedRead struct {
	grpc.ClientStream
	hook func(ctx context.Context, req *bigtablepb.ReadRowsRequest) error
	err  error
}

func (r *hookedRead) SendMsg(m any) error {
	if req, ok := m.(*bigtablepb.ReadRowsRequest); ok {
		r.err = r.hook(r.Context(), req)
	}
	return r.ClientStream.SendMsg(m)
}

func (r *hookedRead) RecvMsg(m any) error {
	if r.err != nil {
		return r.err
	}
	return r.ClientStream.RecvMsg(m)
}

// tooNewScan is a store of objects written just now without a gc row in the
// mark, split into four key ranges. Their gc rows are written after the mark,
// as those of uploads during a cycle are. Once on is set, gcRead runs before
// each read of the table abfsgc and objectsRange before each scan of a range of
// the table objects.
type tooNewScan struct {
	t            *testing.T
	client       *bigtable.Client
	bounds       []string
	g            *graph
	on           atomic.Bool
	gcRead       func(ctx context.Context) error
	objectsRange func(ctx context.Context, start string) error
}

func newTooNewScan(t *testing.T, n int) *tooNewScan {
	t.Helper()
	ctx := context.Background()
	s := &tooNewScan{t: t}
	s.client = newHooksTestBigtable(t, readHook(func(ctx context.Context, req *bigtablepb.ReadRowsRequest) error {
		if !s.on.Load() {
			return nil
		}
		switch {
		case strings.HasSuffix(req.GetTableName(), "/"+gc.TableName) && s.gcRead != nil:
			return s.gcRead(ctx)
		case strings.HasSuffix(req.GetTableName(), "/"+gc.ObjectsTable) && len(req.GetRows().GetRowRanges()) > 0 && s.objectsRange != nil:
			return s.objectsRange(ctx, string(req.GetRows().GetRowRanges()[0].GetStartKeyClosed()))
		}
		return nil
	}))
	bulk := func(table string, set func(mut *bigtable.Mutation)) {
		var rows []string
		var muts []*bigtable.Mutation
		for _, k := range testHashes(n) {
			mut := bigtable.NewMutation()
			set(mut)
			rows, muts = append(rows, k.String()), append(muts, mut)
		}
		errs, err := s.client.Open(table).ApplyBulk(ctx, rows, muts)
		require.NoError(t, err)
		require.Nil(t, errs)
	}
	bulk(gc.ObjectsTable, func(mut *bigtable.Mutation) { mut.Set(gc.ObjectsMetaFamily, "type", bigtable.Now(), []byte("blob")) })
	bounds, err := splitRange("", "", 4)
	require.NoError(t, err)
	s.bounds = prefixBounds(bounds)
	s.g, _, err = scanNodes(ctx, s.client.Open(gc.TableName), s.bounds, time.Now().Add(-72*time.Hour))
	require.NoError(t, err)
	bulk(gc.TableName, func(mut *bigtable.Mutation) {
		mut.Set(gc.EdgesFamily, gc.LinksColumn, bigtable.Now(), gc.PackEdges(nil))
		mut.Set(gc.EdgesFamily, gc.TypeColumn, bigtable.Now(), []byte("blob"))
		mut.Set(gc.EdgesFamily, gc.VersionColumn, bigtable.Now(), versionBytes(gc.ExtractorVersion))
	})
	return s
}

// check returns a check whose reads attempt for at most deadline.
func (s *tooNewScan) check(deadline time.Duration) *tooNewCheck {
	return newTooNewCheck(s.client, writeBudget{deadline: deadline})
}

func (s *tooNewScan) run(ctx context.Context, check *tooNewCheck) (*consistencyScan, error) {
	s.on.Store(true)
	defer s.on.Store(false)
	return checkConsistency(ctx, s.client.Open(gc.ObjectsTable), s.bounds, s.g, newBitmap(s.g.size()), time.Now().Add(-time.Minute), false, check)
}

// blockers returns the reasons why a delete cycle with scan refuses.
func (s *tooNewScan) blockers(scan *consistencyScan) []string {
	c := newDeleteCase()
	c.r.Consistency = *scan.report
	c.ev.tooNew, c.ev.tooNewErr = scan.tooNew, scan.tooNewErr
	reasons, _ := deleteBlockers(c.r, c.ev, c.o)
	return reasons
}

// stall makes reads wait until their context ends and counts the reads that
// wait and those that ended.
type stall struct {
	waiting, ended atomic.Int32
}

func (s *stall) read(ctx context.Context) error {
	s.waiting.Add(1)
	defer s.ended.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

// When the checks fall behind the scan, the scan waits for them, and every
// object is still checked.
func TestCheckConsistency_TooNewBackpressure(t *testing.T) {
	require := require.New(t)
	const n = 4000
	s := newTooNewScan(t, n)
	s.gcRead = func(ctx context.Context) error {
		time.Sleep(20 * time.Millisecond)
		return nil
	}
	check := s.check(time.Second)
	scan, err := s.run(context.Background(), check)
	require.NoError(err)
	require.Equal(int64(n), scan.report.TooNew)
	require.NoError(scan.tooNewErr)
	require.Equal(&TooNewReport{Keys: n}, scan.tooNew)
	require.Positive(check.waited)
	require.Empty(s.blockers(scan))
}

// When the scan has waited for the checks as long as the check allows, it
// stops checking and finishes, and the delete is refused because not every
// object was checked.
func TestCheckConsistency_TooNewWaitUsedUp(t *testing.T) {
	require := require.New(t)
	const n = 4000
	s := newTooNewScan(t, n)
	s.gcRead = func(ctx context.Context) error {
		time.Sleep(300 * time.Millisecond)
		return nil
	}
	check := s.check(time.Second)
	check.maxWait = 50 * time.Millisecond
	start := time.Now()
	scan, err := s.run(context.Background(), check)
	require.NoError(err)
	require.Less(time.Since(start), 3*time.Second)
	require.Equal(int64(n), scan.report.TooNew)
	require.NoError(scan.tooNewErr)
	require.Less(scan.tooNew.Keys, int64(n))
	require.GreaterOrEqual(check.waited, check.maxWait)
	reasons := s.blockers(scan)
	require.Len(reasons, 1)
	require.Contains(reasons[0], fmt.Sprintf("only %d of the %d objects written during the consistency scan were checked for a gc row", scan.tooNew.Keys, n))
}

// When the scan uses up its wait while the reads of the check hang, the check
// stops at once: the reads in flight are cancelled and their errors ignored,
// and the batches still queued are not read. The delete is refused because
// not every object was checked.
func TestCheckConsistency_TooNewWaitUsedUpStopsReads(t *testing.T) {
	require := require.New(t)
	const n = 4000
	s := newTooNewScan(t, n)
	var reads stall
	s.gcRead = reads.read
	check := s.check(time.Minute)
	type result struct {
		scan *consistencyScan
		err  error
	}
	done := make(chan result, 1)
	go func() {
		scan, err := s.run(context.Background(), check)
		done <- result{scan, err}
	}()
	require.Eventually(func() bool {
		return reads.waiting.Load() == tooNewReadsInFlight && len(check.batches) == cap(check.batches)
	}, 5*time.Second, 5*time.Millisecond)
	check.mu.Lock()
	check.maxWait = 0
	check.mu.Unlock()
	var res result
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		require.FailNow("the scan did not return after its wait was used up")
	}
	require.NoError(res.err)
	scan := res.scan
	require.Equal(int64(n), scan.report.TooNew)
	require.NoError(scan.tooNewErr)
	require.Equal(&TooNewReport{}, scan.tooNew)
	require.Equal(int32(tooNewReadsInFlight), reads.waiting.Load())
	require.Equal(reads.waiting.Load(), reads.ended.Load())
	reasons := s.blockers(scan)
	require.Len(reasons, 1)
	require.Contains(reasons[0], fmt.Sprintf("only 0 of the %d objects written during the consistency scan were checked for a gc row", n))
}

// A check whose every read fails does not stop the scan, reads none of the
// batches still queued, and refuses the delete.
func TestCheckConsistency_TooNewReadsFail(t *testing.T) {
	require := require.New(t)
	const n = 4000
	s := newTooNewScan(t, n)
	var reads atomic.Int32
	release := make(chan struct{})
	s.gcRead = func(ctx context.Context) error {
		reads.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return status.Error(codes.PermissionDenied, "read refused by the test")
	}
	check := s.check(time.Minute)
	type result struct {
		scan *consistencyScan
		err  error
	}
	done := make(chan result, 1)
	go func() {
		scan, err := s.run(context.Background(), check)
		done <- result{scan, err}
	}()
	require.Eventually(func() bool {
		return reads.Load() == tooNewReadsInFlight && len(check.batches) == cap(check.batches)
	}, 5*time.Second, 5*time.Millisecond)
	close(release)
	var res result
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		require.FailNow("the scan did not return after the reads failed")
	}
	require.NoError(res.err)
	scan := res.scan
	require.Equal(int64(n), scan.report.TooNew)
	require.Equal(int32(tooNewReadsInFlight), reads.Load())
	require.Equal(&TooNewReport{}, scan.tooNew)
	require.ErrorContains(scan.tooNewErr, "failed to read the gc rows of the objects written during the scan")
	reasons := s.blockers(scan)
	require.Len(reasons, 1)
	require.Contains(reasons[0], "cannot read the gc rows of the objects written during the consistency scan")
}

// A scan that is cancelled while the check's reads hang and the scan waits
// for room returns at once, and every read of the check has ended.
func TestCheckConsistency_TooNewCancelled(t *testing.T) {
	require := require.New(t)
	s := newTooNewScan(t, 4000)
	var reads stall
	s.gcRead = reads.read
	check := s.check(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.run(ctx, check)
		done <- err
	}()
	require.Eventually(func() bool {
		return reads.waiting.Load() == tooNewReadsInFlight && len(check.batches) == cap(check.batches)
	}, 5*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.True(errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled, "%v", err)
	case <-time.After(2 * time.Second):
		require.Fail("the scan did not return after it was cancelled")
	}
	require.Equal(reads.waiting.Load(), reads.ended.Load())
}

// A key range whose scan fails while the other ranges wait for room ends the
// scan with its error, and every read of the check has ended.
func TestCheckConsistency_TooNewRangeFails(t *testing.T) {
	require := require.New(t)
	s := newTooNewScan(t, 4000)
	var reads stall
	s.gcRead = reads.read
	release := make(chan struct{})
	failing := s.bounds[1]
	s.objectsRange = func(ctx context.Context, start string) error {
		if start != failing {
			return nil
		}
		<-release
		return status.Error(codes.PermissionDenied, "scan refused by the test")
	}
	check := s.check(time.Minute)
	done := make(chan error, 1)
	go func() {
		_, err := s.run(context.Background(), check)
		done <- err
	}()
	require.Eventually(func() bool {
		return reads.waiting.Load() == tooNewReadsInFlight && len(check.batches) == cap(check.batches)
	}, 5*time.Second, 5*time.Millisecond)
	close(release)
	select {
	case err := <-done:
		require.ErrorContains(err, fmt.Sprintf("failed to scan the table objects from %q", failing))
		require.Equal(codes.PermissionDenied, status.Code(err))
	case <-time.After(2 * time.Second):
		require.Fail("the scan did not return after a range failed")
	}
	require.Equal(reads.waiting.Load(), reads.ended.Load())
}
