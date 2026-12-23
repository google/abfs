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

package tapping

import (
	"bytes"
	"encoding/binary"
	iofs "io/fs"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/cas/fs"
	"github.com/google/abfs/cas/hash/hashers/sha1"
)

func encodeRawTapEntry(buf *bytes.Buffer, tapType fs.TapType, dirty, isARI bool, hashObj fs.Hash, ari string, size int64, osMode uint32, path, auxPath string) {
	buf.WriteByte(byte(tapType))
	if dirty {
		buf.WriteByte(1)
	} else {
		buf.WriteByte(0)
	}
	if isARI {
		buf.WriteByte(1)
		buf.WriteString(ari)
		buf.WriteByte(0)
	} else {
		buf.WriteByte(0)
		_, _ = hashObj.Write(buf)
	}
	_ = binary.Write(buf, binary.NativeEndian, size)
	_ = binary.Write(buf, binary.NativeEndian, osMode)
	buf.WriteString(path)
	buf.WriteByte(0)
	buf.WriteString(auxPath)
	buf.WriteByte(0)
}

func TestTapDecode_FetchFailure(t *testing.T) {
	hasher := sha1.NewHasher()
	blobHash, err := hasher.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)

	var wire bytes.Buffer
	wire.WriteByte(TapSeqVersion)
	encodeRawTapEntry(&wire, fs.TapFSFetchFailure, false, false, blobHash, "", 128, syscall.S_IFREG|0644, "/src/missing.c", "")
	encodeRawTapEntry(&wire, fs.TapFSFetchFailure, false, true, nil, "rbe:deadbeef:256", 256, syscall.S_IFREG|0755, "/prebuilt/tool", "")

	ch := make(chan *fs.TapFSEntry, 4)
	require.NoError(t, TapDecode(&wire, hasher, ch))
	close(ch)

	var entries []*fs.TapFSEntry
	for e := range ch {
		entries = append(entries, e)
	}
	require.Len(t, entries, 2)

	require.Equal(t, fs.TapFSFetchFailure, entries[0].Type)
	require.Equal(t, "fetch-failure", entries[0].Type.String())
	require.False(t, entries[0].IsARI)
	require.True(t, blobHash.Equals(entries[0].Hash))
	require.Equal(t, int64(128), entries[0].Size)
	require.Equal(t, iofs.FileMode(0644), entries[0].Mode)
	require.Equal(t, "/src/missing.c", entries[0].Path)

	require.Equal(t, fs.TapFSFetchFailure, entries[1].Type)
	require.True(t, entries[1].IsARI)
	require.Equal(t, "rbe:deadbeef:256", entries[1].ARI)
	require.Equal(t, int64(256), entries[1].Size)
	require.Equal(t, iofs.FileMode(0755), entries[1].Mode)
	require.Equal(t, "/prebuilt/tool", entries[1].Path)
}
