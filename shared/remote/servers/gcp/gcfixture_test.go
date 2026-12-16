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
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// gcFixture stores objects with gc rows of a chosen first write time, and refs
// and map rows of a chosen time, on the emulators.
type gcFixture struct {
	t   *testing.T
	s   *GCPServer
	now time.Time
	// old is older than every retention of the default options.
	old time.Time
	// bucket holds the condemned lists, which a dry run reads when it is set.
	bucket string
}

func newGCFixture(t *testing.T) *gcFixture {
	t.Helper()
	s := newEmulatorCASDBServer(t)
	now := time.Now()
	return &gcFixture{t: t, s: s, now: now, old: now.Add(-1000 * time.Hour)}
}

// put stores an object and writes its gc row, first written at the given time.
func (f *gcFixture) put(key entities.Hash, data []byte, at time.Time) entities.Hash {
	f.t.Helper()
	require.NoError(f.t, putRaw(f.s, key, data))
	typ, obj := entities.ObjectTypeBlob, objects.Object(nil)
	if !bytes.HasPrefix(data, []byte("blob ")) {
		var err error
		typ, obj, err = objects.Factory.Decode(key, data)
		require.NoError(f.t, err)
	}
	edges, _, err := gc.Edges(string(typ), obj)
	require.NoError(f.t, err)
	f.gcRow(key, string(typ), edges, at)
	return key
}

func (f *gcFixture) gcRow(key entities.Hash, typ string, edges []entities.Hash, at time.Time) {
	f.t.Helper()
	writeGCRow(f.t, f.s, key, typ, edges, bigtable.Time(at), gc.ExtractorVersion)
}

func (f *gcFixture) blob(content string, at time.Time) entities.Hash {
	return f.put(objects.HashBlobBytes([]byte(content)), fmt.Appendf(nil, "blob %d\x00%s", len(content), content), at)
}

func (f *gcFixture) commit(tree entities.Hash, msg string, at time.Time, parents ...entities.Hash) entities.Hash {
	body := fmt.Appendf(nil, "tree %s\n", tree)
	for _, p := range parents {
		body = fmt.Appendf(body, "parent %s\n", p)
	}
	body = fmt.Appendf(body, "author A <a@example.com> 0 +0000\ncommitter A <a@example.com> 0 +0000\n\n%s\n", msg)
	data := append(fmt.Appendf(nil, "commit %d\x00", len(body)), body...)
	return f.put(entities.Hash(sha1.Sum(data)), data, at)
}

func (f *gcFixture) object(obj objects.Object, at time.Time) entities.Hash {
	f.t.Helper()
	require.NoError(f.t, obj.Encode())
	return f.put(obj.GetHash(), obj.GetEncoded(), at)
}

// mountDetails stores the details of a mount that pinned the revisions.
func (f *gcFixture) mountDetails(revisions []string) (details, pinned entities.Hash) {
	f.t.Helper()
	pinned = f.blob(pinnedManifest(revisions...), f.old)
	details = f.object(&binding.MountDetails{
		Version:            binding.CurrentMountDetailsVersion,
		MetaRefPrefix:      "user/u",
		HostName:           "host-a",
		UserName:           "u",
		PinnedManifestHash: pinned,
	}, f.old)
	return details, pinned
}

// writeGCRow writes a gc row as a server of the given extractor version does.
func writeGCRow(t *testing.T, s *GCPServer, key entities.Hash, typ string, edges []entities.Hash, ts bigtable.Timestamp, version int64) {
	t.Helper()
	mut := bigtable.NewMutation()
	mut.Set(gc.EdgesFamily, gc.LinksColumn, ts, gc.PackEdges(edges))
	mut.Set(gc.EdgesFamily, gc.TypeColumn, ts, []byte(typ))
	mut.Set(gc.EdgesFamily, gc.VersionColumn, ts, binary.BigEndian.AppendUint64(nil, uint64(version)))
	require.NoError(t, s.casdb.BTClient().Open(gc.TableName).Apply(context.Background(), key.String(), mut))
}

func pinnedManifest(revisions ...string) string {
	s := "<manifest>\n<remote name=\"origin\" fetch=\"https://example.com\"/>\n<default revision=\"main\" remote=\"origin\"/>\n"
	for i, r := range revisions {
		if r == "" {
			s += fmt.Sprintf("<project name=\"p%d\" path=\"p%d\"/>\n", i, i)
			continue
		}
		s += fmt.Sprintf("<project name=\"p%d\" path=\"p%d\" revision=\"%s\"/>\n", i, i, r)
	}
	return s + "</manifest>\n"
}
