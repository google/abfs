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

package search

import (
	"encoding/binary"
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
)

func TestPostingValueRoundTrip(t *testing.T) {
	treeHash := entities.NewHash("1111111111111111111111111111111111111111")

	tests := []struct {
		name     string
		ordinals []uint32
		want     []uint32
	}{
		{name: "empty", ordinals: nil, want: []uint32{}},
		{name: "zero_ordinal", ordinals: []uint32{0}, want: []uint32{0}},
		{name: "zero_and_sorted", ordinals: []uint32{0, 1, 1024}, want: []uint32{0, 1, 1024}},
		{name: "unsorted_with_duplicates", ordinals: []uint32{19, 3, 7, 3, 1024}, want: []uint32{3, 7, 19, 1024}},
		{name: "sorted_with_duplicates", ordinals: []uint32{3, 3, 7}, want: []uint32{3, 7}},
		{name: "max_uint32", ordinals: []uint32{0, math.MaxUint32}, want: []uint32{0, math.MaxUint32}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := slices.Clone(tc.ordinals)
			encoded := EncodePostingValue(treeHash, tc.ordinals)
			// EncodePostingValue must never mutate or reorder the caller's slice.
			require.Equal(t, orig, tc.ordinals)

			gotTree, gotOrds, err := DecodePostingValue(encoded)
			require.NoError(t, err)
			require.Equal(t, treeHash, gotTree)
			require.Equal(t, tc.want, gotOrds)
		})
	}
}

func TestEncodePostingValueBytes(t *testing.T) {
	// Pins the stored format: tree hash, then uvarint deltas 3, 4, 293.
	treeHash := entities.NewHash("1111111111111111111111111111111111111111")
	want := append(append([]byte{}, treeHash[:]...), 0x03, 0x04, 0xa5, 0x02)
	require.Equal(t, want, EncodePostingValue(treeHash, []uint32{3, 7, 300}))
}

func TestDecodePostingValueErrors(t *testing.T) {
	treeHash := entities.NewHash("1111111111111111111111111111111111111111")
	uvarint64Overflow := append(append([]byte{}, treeHash[:]...),
		0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02)

	tests := []struct {
		name string
		val  []byte
	}{
		{name: "empty", val: nil},
		{name: "short", val: make([]byte, entities.HashSize-1)},
		{name: "truncated_uvarint", val: append(append([]byte{}, treeHash[:]...), 0x80)},
		{name: "overlong_uvarint_zero", val: append(append([]byte{}, treeHash[:]...), 0x80, 0x00)},
		{name: "overlong_uvarint_one", val: append(append([]byte{}, treeHash[:]...), 0x81, 0x00)},
		{name: "uvarint64_overflow", val: uvarint64Overflow},
		{name: "repeated_ordinal", val: append(append([]byte{}, treeHash[:]...), 0x05, 0x00)},
		{name: "first_ordinal_overflows_uint32", val: binary.AppendUvarint(append([]byte{}, treeHash[:]...), uint64(math.MaxUint32)+1)},
		{name: "delta_overflows_uint32", val: binary.AppendUvarint(append(append([]byte{}, treeHash[:]...), 0x01), math.MaxUint32)},
		{name: "uint64_wraparound", val: binary.AppendUvarint(append(append([]byte{}, treeHash[:]...), 0x05), math.MaxUint64)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTree, gotOrds, err := DecodePostingValue(tc.val)
			require.ErrorIs(t, err, ErrCorruptPosting)
			require.Equal(t, entities.Hash{}, gotTree)
			require.Nil(t, gotOrds)
		})
	}
}

func TestIntersectUint32(t *testing.T) {
	tests := []struct {
		name string
		a, b []uint32
		want []uint32
	}{
		{name: "both_empty", a: nil, b: nil, want: []uint32{}},
		{name: "one_empty", a: []uint32{1, 2}, b: nil, want: []uint32{}},
		{name: "disjoint", a: []uint32{1, 3, 5}, b: []uint32{2, 4, 6}, want: []uint32{}},
		{name: "identical", a: []uint32{0, 7, 42}, b: []uint32{0, 7, 42}, want: []uint32{0, 7, 42}},
		{name: "partial_overlap", a: []uint32{1, 3, 7, 19, 1024}, b: []uint32{3, 8, 19, 2000}, want: []uint32{3, 19}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IntersectUint32(tc.a, tc.b))
		})
	}
}
