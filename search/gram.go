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

// Package search provides trigram/token indexing, query planning, and posting
// list encoding primitives for ABFS code search.
package search

import (
	"bytes"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
)

const (
	// binarySniffLen is how many leading bytes IsBinary inspects.
	binarySniffLen = 8000

	// minTokenBytes and maxTokenBytes bound the case-folded UTF-8 byte length
	// of identifiers emitted into token postings. Shorter or longer identifiers
	// remain searchable through trigram postings.
	minTokenBytes = 3
	maxTokenBytes = 128
)

// IsBinary reports whether content looks like binary data (contains a NUL byte
// or invalid UTF-8 in its first 8000 bytes, extending up to 3 bytes if a valid
// multi-byte rune straddles the cutoff).
func IsBinary(content []byte) bool {
	end := len(content)
	if end > binarySniffLen {
		end = binarySniffLen
		for end < len(content) && end < binarySniffLen+utf8.UTFMax-1 && !utf8.RuneStart(content[end]) {
			end++
		}
	}
	sniff := content[:end]
	return bytes.IndexByte(sniff, 0) >= 0 || !utf8.Valid(sniff)
}

// HashToken computes the 64-bit xxhash of a case-folded identifier token
// (ASCII and UTF-8 Unicode). Unlike token extraction, it does not apply the
// [minTokenBytes, maxTokenBytes] length bounds.
func HashToken(tok []byte) uint64 {
	var buf [maxTokenBytes + utf8.UTFMax]byte
	folded, _ := appendFolded(buf[:0], tok, 0)
	return xxhash.Sum64(folded)
}

// ExtractContentIndex extracts sorted, deduplicated case-folded UTF-8 byte
// trigrams and identifier token hashes from content.
func ExtractContentIndex(content []byte) ([][3]byte, []uint64) {
	if len(content) == 0 {
		return nil, nil
	}

	triSet := make(map[[3]byte]struct{}, min(len(content), 4096))
	addTrigrams(content, triSet)
	tokSet := make(map[uint64]struct{}, 256)
	addTokens(content, tokSet)

	trigrams := make([][3]byte, 0, len(triSet))
	for tri := range triSet {
		trigrams = append(trigrams, tri)
	}
	slices.SortFunc(trigrams, compareTrigram)

	tokens := make([]uint64, 0, len(tokSet))
	for tok := range tokSet {
		tokens = append(tokens, tok)
	}
	slices.Sort(tokens)
	return trigrams, tokens
}

// hashBoundedToken case-folds tok and returns its xxhash if tok is valid UTF-8
// and the folded byte length falls within [minTokenBytes, maxTokenBytes].
// Checking bounds after folding guarantees that indexing and querying agree on
// runes whose UTF-8 encoding length changes under case folding (e.g. 'Ⱥ' <-> 'ⱥ',
// 'K' <-> 'k').
func hashBoundedToken(tok []byte) (uint64, bool) {
	var buf [maxTokenBytes + utf8.UTFMax]byte
	folded, valid := appendFolded(buf[:0], tok, maxTokenBytes)
	if !valid || len(folded) < minTokenBytes || len(folded) > maxTokenBytes {
		return 0, false
	}
	return xxhash.Sum64(folded), true
}

// appendFolded appends the case-folded UTF-8 encoding of src to dst, copying
// invalid UTF-8 bytes verbatim. When maxBytes > 0, folding stops once len(dst)
// exceeds maxBytes. The returned bool reports whether all processed bytes of
// src were valid UTF-8.
func appendFolded(dst, src []byte, maxBytes int) ([]byte, bool) {
	valid := true
	for i := 0; i < len(src); {
		b := src[i]
		if b < utf8.RuneSelf {
			dst = append(dst, asciiLower(b))
			i++
		} else {
			r, width := utf8.DecodeRune(src[i:])
			if r == utf8.RuneError && width <= 1 {
				valid = false
				dst = append(dst, b)
				i++
			} else {
				dst = utf8.AppendRune(dst, foldRune(r))
				i += width
			}
		}
		if maxBytes > 0 && len(dst) > maxBytes {
			return dst, valid
		}
	}
	return dst, valid
}

// addTrigrams adds the case-folded UTF-8 byte trigrams of text to out. Runs
// break at control bytes and invalid or replacement runes.
func addTrigrams(text []byte, out map[[3]byte]struct{}) {
	var (
		b0, b1 byte
		count  int
		rbuf   [utf8.UTFMax]byte
	)
	pushByte := func(b byte) {
		if !isIndexableTriByte(b) {
			count = 0
			return
		}
		switch count {
		case 0:
			b0 = b
			count = 1
		case 1:
			b1 = b
			count = 2
		default:
			out[[3]byte{b0, b1, b}] = struct{}{}
			b0, b1 = b1, b
		}
	}

	for i := 0; i < len(text); {
		b := text[i]
		if b < utf8.RuneSelf {
			pushByte(asciiLower(b))
			i++
			continue
		}
		r, width := utf8.DecodeRune(text[i:])
		// Break the trigram run on replacement characters as well as invalid bytes:
		// Go regexp decodes invalid UTF-8 bytes as U+FFFD, so requiring trigrams
		// across U+FFFD would skip files with raw invalid bytes past binarySniffLen.
		if r == utf8.RuneError {
			count = 0
			i += max(1, width)
			continue
		}
		n := utf8.EncodeRune(rbuf[:], foldRune(r))
		for j := 0; j < n; j++ {
			pushByte(rbuf[j])
		}
		i += width
	}
}

// addTokens adds the hashes of the identifier tokens in text to out. A token
// is a maximal run of identifier runes; tokens outside the token length bounds
// or containing invalid UTF-8 are skipped.
func addTokens(text []byte, out map[uint64]struct{}) {
	start := -1
	flushToken := func(end int) {
		if start < 0 {
			return
		}
		if h, ok := hashBoundedToken(text[start:end]); ok {
			out[h] = struct{}{}
		}
		start = -1
	}

	for i := 0; i < len(text); {
		b := text[i]
		if b < utf8.RuneSelf {
			if isIdentByte(b) {
				if start < 0 {
					start = i
				}
			} else {
				flushToken(i)
			}
			i++
			continue
		}
		r, width := utf8.DecodeRune(text[i:])
		if isIdentRune(r) {
			if start < 0 {
				start = i
			}
		} else {
			flushToken(i)
		}
		i += width
	}
	flushToken(len(text))
}

// foldRune maps r to a canonical representative of its unicode.SimpleFold
// equivalence class so case-folded trigrams and tokens agree with Go's regexp
// (?i) matching (e.g. 'Σ'/'σ'/'ς', 'µ'/'μ', 'ſ'/'s', 'K'/'k', 'Ⱥ'/'ⱥ').
func foldRune(r rune) rune {
	if r < utf8.RuneSelf {
		return rune(asciiLower(byte(r)))
	}
	minR := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < minR {
			minR = f
		}
	}
	if minR < utf8.RuneSelf {
		return rune(asciiLower(byte(minR)))
	}
	return unicode.ToLower(minR)
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isIndexableTriByte(b byte) bool {
	return (b >= ' ' && b <= '~') || b == '\t' || b >= utf8.RuneSelf
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isIdentRune(r rune) bool {
	if r < utf8.RuneSelf {
		return isIdentByte(byte(r))
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func compareTrigram(a, b [3]byte) int {
	return bytes.Compare(a[:], b[:])
}
