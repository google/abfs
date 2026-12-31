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
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/google/abfs/shared/entities"
)

// ErrCorruptPosting reports a posting value that cannot be decoded into a tree
// hash followed by strictly increasing uint32 file ordinals.
var ErrCorruptPosting = errors.New("corrupt posting value")

// EncodePostingValue encodes treeHash followed by delta-varint-encoded file
// ordinals. Unsorted or duplicate ordinals are sorted and deduplicated without
// modifying the caller's slice.
func EncodePostingValue(treeHash entities.Hash, ordinals []uint32) []byte {
	ordinals = normalizeOrdinals(ordinals)

	buf := make([]byte, entities.HashSize, entities.HashSize+len(ordinals)*2)
	copy(buf, treeHash[:])

	var prev uint32
	for _, ord := range ordinals {
		buf = binary.AppendUvarint(buf, uint64(ord-prev))
		prev = ord
	}
	return buf
}

// DecodePostingValue decodes a posting value produced by EncodePostingValue
// into its 20-byte tree hash and strictly increasing file ordinals. Malformed
// values return an error wrapping ErrCorruptPosting.
func DecodePostingValue(val []byte) (entities.Hash, []uint32, error) {
	if len(val) < entities.HashSize {
		return entities.Hash{}, nil, fmt.Errorf("%w: value too short (%d bytes)", ErrCorruptPosting, len(val))
	}
	var treeHash entities.Hash
	copy(treeHash[:], val[:entities.HashSize])
	rest := val[entities.HashSize:]

	ordinals := make([]uint32, 0, len(rest))
	var prev uint32
	for i := 0; len(rest) > 0; i++ {
		delta, n := binary.Uvarint(rest)
		// n <= 0 is a truncated or 64-bit-overflowing uvarint. A multi-byte
		// uvarint ending in 0x00 is a non-canonical encoding that
		// EncodePostingValue never produces.
		if n <= 0 || (n > 1 && rest[n-1] == 0) {
			return entities.Hash{}, nil, fmt.Errorf("%w: invalid uvarint at index %d", ErrCorruptPosting, i)
		}
		rest = rest[n:]
		if i > 0 && delta == 0 {
			return entities.Hash{}, nil, fmt.Errorf("%w: repeated ordinal at index %d", ErrCorruptPosting, i)
		}
		if delta > uint64(math.MaxUint32-prev) {
			return entities.Hash{}, nil, fmt.Errorf("%w: ordinal overflows uint32 at index %d", ErrCorruptPosting, i)
		}
		prev += uint32(delta)
		ordinals = append(ordinals, prev)
	}
	return treeHash, ordinals, nil
}

// IntersectUint32 returns the strictly increasing intersection of two strictly
// increasing uint32 slices.
func IntersectUint32(a, b []uint32) []uint32 {
	out := make([]uint32, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, a[i])
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return out
}

// normalizeOrdinals returns ordinals sorted and deduplicated. It returns the
// input slice directly when already strictly increasing and otherwise clones
// before sorting so the caller's slice is never mutated.
func normalizeOrdinals(ordinals []uint32) []uint32 {
	if len(ordinals) <= 1 {
		return ordinals
	}
	strictlyIncreasing := true
	for i := 1; i < len(ordinals); i++ {
		if ordinals[i] <= ordinals[i-1] {
			strictlyIncreasing = false
			break
		}
	}
	if strictlyIncreasing {
		return ordinals
	}
	out := slices.Clone(ordinals)
	slices.Sort(out)
	return slices.Compact(out)
}
