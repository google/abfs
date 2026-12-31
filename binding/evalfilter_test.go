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

package binding

import (
	"testing"

	"github.com/google/abfs/shared/entities"
)

func TestTransformReadPatchEntryTempPath(t *testing.T) {
	hash := entities.NewHash("a385a087aee79c5b052d5c75584ac505c4cc1a6b")
	tests := []struct {
		name       string
		entry      *entities.PatchEntry
		revalidate bool
		wantNil    bool
	}{
		{
			name: "temp_file_excluded_on_validate",
			entry: &entities.PatchEntry{
				Path:  "out/soong/.temp/scratch.txt",
				Mode:  entities.FileModeRegular,
				Hash:  hash,
				State: entities.PatchEntryInfoTempPath,
			},
			revalidate: false,
			wantNil:    true,
		},
		{
			name: "temp_dir_excluded_on_revalidate",
			entry: &entities.PatchEntry{
				Path:  "out/custom_tmp/sbox",
				Mode:  entities.FileModeDir,
				Hash:  hash,
				State: entities.PatchEntryInfoTempPath,
			},
			revalidate: true,
			wantNil:    true,
		},
		{
			name: "regular_input_kept",
			entry: &entities.PatchEntry{
				Path:  "src/foo.cc",
				Mode:  entities.FileModeRegular,
				Hash:  hash,
				State: entities.PatchEntryStateIn,
			},
			revalidate: false,
			wantNil:    false,
		},
		{
			name: "metrics_aggregation_excluded_only_on_revalidate",
			entry: &entities.PatchEntry{
				Path:  "out/soong/metrics_aggregation/data.pb",
				Mode:  entities.FileModeRegular,
				Hash:  hash,
				State: entities.PatchEntryStateExtraWrite,
			},
			revalidate: true,
			wantNil:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := TransformReadPatchEntry(tc.entry, tc.revalidate)
			if (got == nil) != tc.wantNil {
				t.Errorf("TransformReadPatchEntry(%+v, %v) = %+v, wantNil=%v", tc.entry, tc.revalidate, got, tc.wantNil)
			}
		})
	}
}

func TestProcessRespAndFilterPreservesAndSkipsTempPath(t *testing.T) {
	req := &EvalRequest{
		Targets: []string{"out/target.o"},
		InputPatch: entities.Patch{
			{Path: "src/in.cc"},
		},
	}
	resp := &EvalResponse{
		ReadPatch: entities.Patch{
			{Path: "chroot/src/in.cc", Mode: entities.FileModeRegular},
			{Path: "chroot/out/soong/.temp/read.tmp", Mode: entities.FileModeRegular, State: entities.PatchEntryInfoTempPath},
		},
		WritePatch: entities.Patch{
			{Path: "chroot/out/target.o", Mode: entities.FileModeRegular},
			{Path: "chroot/out/soong/.temp/write.tmp", Mode: entities.FileModeRegular, State: entities.PatchEntryInfoTempPath},
		},
	}

	ProcessResp(EvalPostProcess{
		Req:           req,
		Resp:          resp,
		ChrootToStrip: "chroot",
	})

	if resp.ReadPatch[0].State != entities.PatchEntryStateIn {
		t.Errorf("ReadPatch[0].State = %v, want %v", resp.ReadPatch[0].State, entities.PatchEntryStateIn)
	}
	if resp.ReadPatch[1].State != entities.PatchEntryInfoTempPath {
		t.Errorf("ReadPatch[1].State = %v, want %v", resp.ReadPatch[1].State, entities.PatchEntryInfoTempPath)
	}
	if resp.WritePatch[0].State != entities.PatchEntryStateOut {
		t.Errorf("WritePatch[0].State = %v, want %v", resp.WritePatch[0].State, entities.PatchEntryStateOut)
	}
	if resp.WritePatch[1].State != entities.PatchEntryInfoTempPath {
		t.Errorf("WritePatch[1].State = %v, want %v", resp.WritePatch[1].State, entities.PatchEntryInfoTempPath)
	}

	filter := NewReadPatchFilter()
	filteredReads, err := filter.Filter(resp.ReadPatch, false)
	if err != nil {
		t.Fatalf("Filter(ReadPatch, false) unexpected error: %v", err)
	}
	if len(filteredReads) != 1 || filteredReads[0].Path != "src/in.cc" {
		t.Errorf("Filter(ReadPatch, false) = %+v, want only src/in.cc", filteredReads)
	}

	revalidateCombined := append(append(entities.Patch(nil), resp.ReadPatch...), resp.WritePatch...)
	filteredRevalidate, err := filter.Filter(revalidateCombined, true)
	if err != nil {
		t.Fatalf("Filter(revalidateCombined, true) unexpected error: %v", err)
	}
	if len(filteredRevalidate) != 2 {
		t.Fatalf("Filter(revalidateCombined, true) len = %d, want 2 (%+v)", len(filteredRevalidate), filteredRevalidate)
	}
	if filteredRevalidate[0].Path != "src/in.cc" || filteredRevalidate[1].Path != "out/target.o" {
		t.Errorf("Filter(revalidateCombined, true) paths = [%q, %q], want [\"src/in.cc\", \"out/target.o\"]", filteredRevalidate[0].Path, filteredRevalidate[1].Path)
	}
}
