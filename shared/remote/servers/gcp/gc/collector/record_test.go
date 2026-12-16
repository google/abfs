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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/remote/servers/gcp/gc"
)

// A delete record reads back as written: the keys of every entry, and of an
// object the cells of its objects row with their times and the values of
// its edges, or none when it had no gc row. A read of the keys only stops
// before the rows. A record with bytes after its entries, or of format
// version 1, is not read.
func TestDeleteRecord_WriteRead(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	bucket := newTestBucket(t)
	h := testHashes(3)
	entries := []recordEntry{
		{kind: recordMapRow, key: h[0], mapTo: h[1]},
		{kind: recordObject, key: h[1], cells: []recordCell{
			{family: gc.ObjectsMetaFamily, column: "type", ts: 1000, value: []byte("blob")},
			{family: objectsDataFamily, column: objectsContentColumn, ts: 2000, value: []byte(`[{"size":40000,"depot":"bigtable","id":"x-u-0"}]`)},
		}, edges: []recordCell{
			{family: gc.EdgesFamily, column: gc.LinksColumn, value: gc.PackEdges([]Hash{h[2]})},
			{family: gc.EdgesFamily, column: gc.TypeColumn, value: []byte("tree")},
			{family: gc.EdgesFamily, column: gc.VersionColumn, value: versionBytes(gc.ExtractorVersion)},
		}},
		{kind: recordObject, key: h[2], cells: []recordCell{{family: gc.ObjectsMetaFamily, column: "type", ts: 3000, value: []byte("blob")}}},
	}
	hdr := &recordHeader{cycle: 5, runID: "collector#3", gcRowsAfter: time.UnixMicro(1000).UTC()}
	name := recordObjectName("default", 5, 1, 3, 0)
	require.Equal("abfsgc/deleted/default/5/1-3-0", name)
	size, err := writeRecord(ctx, writeBudget{deadline: DefaultWriteDeadline}, bucket, name, hdr, entries)
	require.NoError(err)
	attrs, err := bucket.Object(name).Attrs(ctx)
	require.NoError(err)
	require.Equal(attrs.Size, size)
	got, gotEntries, err := readRecord(ctx, bucket, name)
	require.NoError(err)
	require.Equal(hdr, got)
	require.Equal(entries, gotEntries)
	want, err := hdr.write(io.Discard)
	require.NoError(err)
	for _, e := range entries {
		want += e.size()
	}
	require.Equal(int64(want), size)
	typ, ok := gotEntries[1].edge(gc.TypeColumn)
	require.True(ok)
	require.Equal([]byte("tree"), typ)
	require.Equal(entries[1].cells[1].value, gotEntries[1].content())
	_, keys, err := readRecordKeys(ctx, bucket, name)
	require.NoError(err)
	for i, e := range keys {
		require.Equal(entries[i].kind, e.kind)
		require.Equal(entries[i].key, e.key)
		require.Equal(entries[i].mapTo, e.mapTo)
		require.Empty(e.cells)
	}
	_, err = writeRecord(ctx, writeBudget{deadline: DefaultWriteDeadline}, bucket, name, &recordHeader{runID: "other#1"}, nil)
	require.ErrorContains(err, `written by the GC run "collector#3"`)

	r, err := bucket.Object(name).NewReader(ctx)
	require.NoError(err)
	b, err := io.ReadAll(r)
	require.NoError(err)
	require.NoError(r.Close())
	longer := recordObjectName("default", 5, 1, 4, 0)
	w := bucket.Object(longer).NewWriter(ctx)
	_, err = w.Write(append(b, 0))
	require.NoError(err)
	require.NoError(w.Close())
	_, _, err = readRecord(ctx, bucket, longer)
	require.ErrorContains(err, "has more than the 3 entries its header counts")

	old := bucket.Object(recordObjectName("default", 4, 1, 0, 0)).NewWriter(ctx)
	_, err = old.Write(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32([]byte(recordMagic), 1), 4))
	require.NoError(err)
	require.NoError(old.Close())
	_, _, err = readRecord(ctx, bucket, recordObjectName("default", 4, 1, 0, 0))
	require.ErrorContains(err, "unsupported delete record format version 1")
}

// errReader fails every read with err.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// A delete record that is truncated, counts more entries or a longer value
// than its size holds, or has bytes after its entries fails to decode
// without a large allocation, and a read error at its end is returned as it
// is. Times decode in UTC.
func TestDecodeRecord_Malformed(t *testing.T) {
	require := require.New(t)
	h := testHashes(2)
	hdr := &recordHeader{cycle: 5, runID: "collector#3", gcRowsAfter: time.UnixMicro(1000)}
	var buf bytes.Buffer
	_, err := encodeRecord(&buf, hdr, []recordEntry{
		{kind: recordObject, key: h[0], cells: []recordCell{{family: "m", column: "t", ts: 1, value: []byte("v")}}},
		{kind: recordMapRow, key: h[0], mapTo: h[1]},
	})
	require.NoError(err)
	valid := buf.Bytes()
	hdrLen, err := hdr.write(io.Discard)
	require.NoError(err)
	// The count ends the header; the length of the value follows the key
	// section, the cell count, the family, the column and the time.
	countAt := hdrLen - 8
	valueLenAt := hdrLen + 2*(1+entities.HashSize) + entities.HashSize + 2 + 3 + 3 + 8
	patched := func(at int, v []byte) []byte {
		b := slices.Clone(valid)
		copy(b[at:], v)
		return b
	}
	got, entries, err := decodeRecord(bytes.NewReader(valid), int64(len(valid)), true)
	require.NoError(err)
	require.Len(entries, 2)
	require.Equal([]byte("v"), entries[0].cells[0].value)
	require.Equal(time.UTC, got.gcRowsAfter.Location())

	// A truncated record is read with the size of the whole one, as when a
	// download ends early, and else with its own size.
	tests := []struct {
		name string
		data []byte
		size int
		want string
	}{
		{"truncated header", valid[:hdrLen-3], len(valid), "failed to read the header"},
		{"negative count", patched(countAt, binary.BigEndian.AppendUint64(nil, 1<<63)), len(valid), "counts"},
		{"count past the size", patched(countAt, binary.BigEndian.AppendUint64(nil, 1<<40)), len(valid), "counts 1099511627776 entries"},
		{"keys past the size", valid[:hdrLen+30], hdrLen + 30, "counts 2 entries, but 30 bytes are left"},
		{"truncated keys", valid[:hdrLen+30], len(valid), "after 1 keys"},
		{"value past the size", patched(valueLenAt, binary.BigEndian.AppendUint32(nil, 1<<31)), len(valid), "longer than"},
		{"truncated row", valid[:len(valid)-1], len(valid), "failed to read the row"},
		{"extra byte", append(slices.Clone(valid), 0), len(valid) + 1, "more than the 2 entries its header counts"},
	}
	for _, tt := range tests {
		_, _, err := decodeRecord(bytes.NewReader(tt.data), int64(tt.size), true)
		require.ErrorContains(err, tt.want, tt.name)
	}
	_, entries, err = decodeRecord(bytes.NewReader(valid[:hdrLen+2*(1+entities.HashSize)+entities.HashSize]), int64(len(valid)), false)
	require.NoError(err, "the keys alone")
	require.Len(entries, 2)

	boom := errors.New("boom")
	_, _, err = decodeRecord(io.MultiReader(bytes.NewReader(valid), errReader{boom}), int64(len(valid)), true)
	require.ErrorIs(err, boom)
}
