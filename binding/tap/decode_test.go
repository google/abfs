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

package tap

import (
	"bytes"
	"encoding/binary"
	"io/fs"
	"syscall"
	"testing"

	"github.com/google/abfs/shared/entities"
)

func encodeRawTapEntry(buf *bytes.Buffer, tapType entities.TapType, dirty, isARI bool, hash entities.Hash, ari string, size int64, osMode int32, path, auxPath string) {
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
		buf.Write(hash[:])
	}
	_ = binary.Write(buf, binary.NativeEndian, size)
	_ = binary.Write(buf, binary.NativeEndian, osMode)
	buf.WriteString(path)
	buf.WriteByte(0)
	buf.WriteString(auxPath)
	buf.WriteByte(0)
}

func TestTapDecode_FetchFailure(t *testing.T) {
	blobHash := entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	var wire bytes.Buffer
	wire.WriteByte(TapSeqVersion)
	encodeRawTapEntry(&wire, entities.TapFSFetchFailure, false, false, blobHash, "", 128, syscall.S_IFREG|0644, "/src/missing.c", "")
	encodeRawTapEntry(&wire, entities.TapFSFetchFailure, false, true, entities.ZeroHash, "rbe:deadbeef:256", 256, syscall.S_IFREG|0755, "/prebuilt/tool", "")

	ch := make(chan *entities.TapFSEntry, 4)
	if err := TapDecode(&wire, ch); err != nil {
		t.Fatalf("TapDecode() unexpected error: %v", err)
	}
	close(ch)

	var entries []*entities.TapFSEntry
	for e := range ch {
		entries = append(entries, e)
	}
	if len(entries) != 2 {
		t.Fatalf("decoded %d entries, want 2", len(entries))
	}

	if entries[0].Type != entities.TapFSFetchFailure {
		t.Errorf("entries[0].Type = %v, want %v", entries[0].Type, entities.TapFSFetchFailure)
	}
	if got := entries[0].Type.String(); got != "fetch-failure" {
		t.Errorf("entries[0].Type.String() = %q, want %q", got, "fetch-failure")
	}
	if entries[0].IsARI {
		t.Errorf("entries[0].IsARI = true, want false")
	}
	if entries[0].Hash != blobHash {
		t.Errorf("entries[0].Hash = %s, want %s", entries[0].Hash, blobHash)
	}
	if entries[0].Size != 128 {
		t.Errorf("entries[0].Size = %d, want 128", entries[0].Size)
	}
	if entries[0].Mode != fs.FileMode(0644) {
		t.Errorf("entries[0].Mode = %v, want %v", entries[0].Mode, fs.FileMode(0644))
	}
	if entries[0].Path != "/src/missing.c" {
		t.Errorf("entries[0].Path = %q, want %q", entries[0].Path, "/src/missing.c")
	}

	if entries[1].Type != entities.TapFSFetchFailure {
		t.Errorf("entries[1].Type = %v, want %v", entries[1].Type, entities.TapFSFetchFailure)
	}
	if !entries[1].IsARI {
		t.Errorf("entries[1].IsARI = false, want true")
	}
	if entries[1].ARI != "rbe:deadbeef:256" {
		t.Errorf("entries[1].ARI = %q, want %q", entries[1].ARI, "rbe:deadbeef:256")
	}
	if entries[1].Size != 256 {
		t.Errorf("entries[1].Size = %d, want 256", entries[1].Size)
	}
	if entries[1].Mode != fs.FileMode(0755) {
		t.Errorf("entries[1].Mode = %v, want %v", entries[1].Mode, fs.FileMode(0755))
	}
	if entries[1].Path != "/prebuilt/tool" {
		t.Errorf("entries[1].Path = %q, want %q", entries[1].Path, "/prebuilt/tool")
	}
}
