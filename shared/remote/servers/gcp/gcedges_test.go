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

package gcp

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// createGCTable creates the table abfsgc in the in-process Bigtable of
// createTestServerWithCASDB.
func createGCTable(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	adm, err := bigtable.NewAdminClient(ctx, "test-proj", "test-bt")
	require.NoError(t, err)
	defer adm.Close()
	require.NoError(t, adm.CreateTable(ctx, gc.TableName))
	require.NoError(t, adm.CreateColumnFamily(ctx, gc.TableName, gc.EdgesFamily))
	require.NoError(t, adm.CreateColumnFamily(ctx, gc.TableName, gc.TouchFamily))
}

func readGCRow(t *testing.T, s *GCPServer, key entities.Hash) *gc.Row {
	t.Helper()
	row, err := s.casdb.BTClient().Open(gc.TableName).ReadRow(context.Background(), key.String(), bigtable.RowFilter(bigtable.LatestNFilter(1)))
	require.NoError(t, err)
	if len(row) == 0 {
		return nil
	}
	r, err := gc.ParseRow(row)
	require.NoError(t, err)
	return r
}

func putRaw(s *GCPServer, key entities.Hash, data []byte) error {
	return s.PutObject(context.Background(), key, remote.NewContentReader(io.NopCloser(bytes.NewReader(data)), remote.EncodingRaw))
}

// treeOf returns a tree object with one file entry for each blob.
func treeOf(blobs ...entities.Hash) (entities.Hash, []byte) {
	var body []byte
	for i, b := range blobs {
		body = append(body, fmt.Appendf(nil, "100644 f%d\x00", i)...)
		body = append(body, b[:]...)
	}
	data := append(fmt.Appendf(nil, "tree %d\x00", len(body)), body...)
	return entities.Hash(sha1.Sum(data)), data
}

func TestPutObject_WritesGCRowBeforeObject(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s, _ := createTestServerWithCASDB(t)
	createGCTable(t)
	s.gcEdges = gc.NewEdgeWriter(s.casdb.BTClient())
	s.addObject = func(ctx context.Context, hdr *ObjectHeader, content *ObjectContent) error {
		require.NotNil(readGCRow(t, s, hdr.Id), "object row written before its gc row")
		return s.casdb.AddObject(ctx, hdr, content)
	}

	blob := objects.HashBlobBytes([]byte("hello"))
	require.NoError(putRaw(s, blob, []byte("blob 5\x00hello")))
	treeKey, treeData := treeOf(blob, blob)
	require.NoError(putRaw(s, treeKey, treeData))
	start := &binding.BuildStart{BuildStartData: binding.BuildStartData{RootBegin: treeKey.String(), PreviousBuild: blob.String()}}
	require.NoError(start.Encode())
	require.NoError(putRaw(s, start.Hash, start.Encoded))

	tests := []struct {
		key       entities.Hash
		wantType  string
		wantEdges []entities.Hash
	}{
		{blob, "blob", []entities.Hash{}},
		{treeKey, "tree", []entities.Hash{blob}},
		{start.Hash, "build-start", []entities.Hash{treeKey}},
	}
	for _, tt := range tests {
		r := readGCRow(t, s, tt.key)
		require.NotNil(r, tt.wantType)
		require.Equal(tt.wantType, r.Type)
		require.Equal(int64(gc.ExtractorVersion), r.Version)
		require.Equal(tt.wantEdges, r.Edges, tt.wantType)
	}

	// A second put of an existing object leaves its gc row as it is.
	before := readGCRow(t, s, treeKey).Written
	time.Sleep(2 * time.Millisecond)
	require.NoError(putRaw(s, treeKey, treeData))
	require.Equal(before, readGCRow(t, s, treeKey).Written)
	hdrs, err := s.Headers(ctx, []entities.Hash{blob, treeKey, start.Hash})
	require.NoError(err)
	for _, h := range hdrs {
		require.NotZero(h.Type)
	}
}

func TestPutObject_FailedGCRowFailsPut(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	s, rec := newRecordingServer(t)
	// The table abfsgc does not exist, so its row cannot be written.
	s.gcEdges = gc.NewEdgeWriter(s.casdb.BTClient())
	added := false
	s.addObject = func(ctx context.Context, hdr *ObjectHeader, content *ObjectContent) error {
		added = true
		return s.casdb.AddObject(ctx, hdr, content)
	}

	key := objects.HashBlobBytes([]byte("no edges"))
	err := putRaw(s, key, []byte("blob 8\x00no edges"))
	require.ErrorContains(err, "gc row")
	// The client must not read a missing table as a missing object.
	require.False(entities.IsNotExist(err))
	require.False(added)
	hdrs, err := s.Headers(ctx, []entities.Hash{key})
	require.NoError(err)
	require.Zero(hdrs[0].Type)
	require.Eventually(func() bool { return rec.removedCount() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestPutObject_GCOffWritesNoGCRow(t *testing.T) {
	require := require.New(t)
	s, _ := createTestServerWithCASDB(t)
	createGCTable(t)

	key := objects.HashBlobBytes([]byte("old server"))
	require.NoError(putRaw(s, key, []byte("blob 10\x00old server")))
	require.Nil(readGCRow(t, s, key))
}

func TestNew_GCOption(t *testing.T) {
	require := require.New(t)
	s := newEmulatorServer(t, &NewServerOpts{GC: true, CacheTTL: time.Hour, GCTouchInterval: time.Hour})
	require.NotNil(s.gcEdges)
	// New adds the empty file and directory through PutObject.
	for _, key := range []entities.Hash{entities.EmptyFileHash, entities.EmptyDirHash} {
		r := readGCRow(t, s, key)
		require.NotNil(r)
		require.Empty(r.Edges)
	}

	s = newEmulatorServer(t, nil)
	require.Nil(s.gcEdges)
	require.False(s.gcHooks.on)
	for _, key := range []entities.Hash{entities.EmptyFileHash, entities.EmptyDirHash} {
		require.Nil(readGCRow(t, s, key))
	}
}

// buildObjects returns a build-start and a build-info that name each of the 12
// keys once, in the fields that are GC edges but not links.
func buildObjects(t *testing.T, k []entities.Hash) []binding.Object {
	t.Helper()
	start := &binding.BuildStart{Version: binding.CurrentBuildInfoVersion, BuildStartData: binding.BuildStartData{BuildID: "b", MountDetails: k[0].String(), RootBegin: k[1].String()}}
	info := &binding.BuildInfo{
		Version:        binding.CurrentBuildInfoVersion,
		BuildStartData: binding.BuildStartData{BuildID: "b", MountDetails: k[2].String(), RootBegin: k[3].String()},
		RootEnd:        k[4].String(),
		NinjaLog:       k[5].String(),
		WrapLog:        k[6].String(),
		CmdMapLog:      k[7].String(),
		MismatchesLog:  k[8].String(),
		NinjaRunInfo: []binding.NinjaRunInfo{{
			NinjaStats:  &binding.NinjaStats{Failures: []binding.NinjaFailure{{Req: k[9].String(), Resp: k[10].String()}}},
			BuildsFiles: map[string]string{"out/build.ninja": k[11].String()},
		}},
	}
	objs := []binding.Object{start, info}
	for _, o := range objs {
		require.NoError(t, o.Encode())
		_, obj, err := objects.Factory.Decode(o.GetHash(), o.GetEncoded())
		require.NoError(t, err)
		require.Empty(t, obj.Links())
	}
	return objs
}

// A new build-start or build-info rescues the condemned objects that its GC
// edges name, though they are not links, as link validation rescues links.
func TestPutObject_RescuesUnlinkedGCEdges(t *testing.T) {
	require := require.New(t)
	s := newGCHooksServer(t, &NewServerOpts{})
	keys := make([]entities.Hash, 12)
	for i := range keys {
		keys[i] = putBlob(t, s, fmt.Sprintf("edge %d", i))
		condemnObject(t, s, keys[i], 3)
	}
	for _, obj := range buildObjects(t, keys) {
		require.NoError(putRaw(s, obj.GetHash(), obj.GetEncoded()))
	}
	for _, k := range keys {
		require.False(isCondemned(t, s, k), "%s", k)
		require.True(objectTouched(t, s, k), "%s", k)
	}
	require.Equal(int64(len(keys)), rescuesOf(s, pathValidation))
}

// Absent GC edges that are not links do not fail the upload. Only a server with
// GC hooks and link validation reads them.
func TestPutObject_UnlinkedGCEdgesMayBeAbsent(t *testing.T) {
	keys := make([]entities.Hash, 12)
	for i := range keys {
		keys[i] = objects.HashBlobBytes(fmt.Appendf(nil, "absent %d", i))
	}
	tests := []struct {
		name      string
		gc        bool
		noLinks   bool
		wantReads int64
	}{
		{"gc", true, false, int64(len(keys))},
		{"gc without link validation", true, true, 0},
		{"no gc", false, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			var s *GCPServer
			if tt.gc {
				s = newGCHooksServer(t, &NewServerOpts{})
			} else {
				s, _ = createTestServerWithCASDB(t)
			}
			s.validateLinks = !tt.noLinks
			before := s.headersReqCount.Load()
			for _, obj := range buildObjects(t, keys) {
				require.NoError(putRaw(s, obj.GetHash(), obj.GetEncoded()))
				if tt.gc {
					require.NotEmpty(readGCRow(t, s, obj.GetHash()).Edges)
				}
			}
			require.Equal(tt.wantReads, s.headersReqCount.Load()-before)
		})
	}
}

// A build-info written between the scan and the delete step of a delete cycle
// names the condemned details of its mount, a GC edge that is not a link. Its
// validation rescues the details, so the cycle keeps them.
func TestDeleteGC_BuildInfoDuringTheCycleKeepsItsChild(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	details, pinned := f.mountDetails([]string{"1111111111111111111111111111111111111111"})
	f.delete(nil)
	require.Equal([][]byte{marker(1)}, f.markerCells(details))
	f.age()

	require.NoError(f.s.enableGCHooks(ctx, &NewServerOpts{GCTouchInterval: time.Hour}))
	t.Cleanup(f.s.stopGCHooks)
	var parent entities.Hash
	f.checks.hook = func() {
		// The header cached before the marker has expired.
		f.s.forget(details)
		bi := &binding.BuildInfo{Version: binding.CurrentBuildInfoVersion, BuildStartData: binding.BuildStartData{BuildID: "b1", MountDetails: details.String()}}
		require.NoError(bi.Encode())
		parent = bi.GetHash()
		require.NoError(putRaw(f.s, parent, bi.GetEncoded()))
		f.ref(entities.ABFSMetaProject, "refs/abfs/build/user/u/b1", parent, time.Now())
	}
	res := f.deletes(nil)
	require.Zero(res.Report.Delete.Step.Deleted)
	require.Equal(int64(1), res.Report.Delete.Step.NotMatched)
	require.Equal(int64(1), rescuesOf(f.s, pathValidation))
	f.requirePresent(parent, details, pinned)
}

// A map lookup between the mark and the delete step rescues the request of a
// deep tree with the deep tree. When the touch of the map row has not landed,
// the step deletes the row, but the request it could not delete keeps the
// tree and the file that the deep tree names.
func TestDeleteGC_MapLookupKeepsTheTreeOfItsRequest(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	f := newDeleteFixture(t)
	old := f.old
	file := f.blob("file of a deep tree", old)
	tree := f.tree(old, file)
	req := f.object(&objects.DeepTreeRequest{Version: objects.CurrentDeepTreeRequestVersion, Tree: tree}, old)
	dt := f.object(&gitobjects.DeepTreeObject{DeepTree: entities.DeepTree{Entries: []*entities.DeepEntry{{Name: "f0", Mode: entities.FileModeRegular, Hash: file}}}}, old)
	f.mapRow(req, dt, old)
	f.delete(nil)
	f.age()

	require.NoError(f.s.enableGCHooks(ctx, &NewServerOpts{GCTouchInterval: time.Hour}))
	t.Cleanup(f.s.stopGCHooks)
	f.s.gcHooks.toucher.Close()
	f.s.gcHooks.toucher = &fakeToucher{}
	f.checks.hook = func() {
		// The headers cached before the markers have expired.
		f.s.forget(req)
		f.s.forget(dt)
		results, err := f.s.MapResults(ctx, req)
		require.NoError(err)
		require.Equal([]entities.Hash{dt}, results)
	}
	res := f.deletes(nil)
	step := res.Report.Delete.Step
	require.Equal(int64(1), step.MapRowsDeleted)
	require.Zero(step.Deleted)
	require.Equal(int64(2), step.NotMatched)
	require.Equal(int64(2), rescuesOf(f.s, pathMapResults))
	f.requirePresent(req, dt, tree, file)
}
