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
	"bytes"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestIsBinary(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
		want    bool
	}{
		{name: "empty", content: nil, want: false},
		{name: "utf8_text", content: []byte("normal utf8 text\n한글\n"), want: false},
		{name: "nul_byte", content: []byte("binary\x00content"), want: true},
		{
			name:    "nul_past_sniff_cutoff",
			content: append(bytes.Repeat([]byte{'a'}, binarySniffLen), 0x00),
			want:    false,
		},
		{name: "invalid_utf8_without_nul", content: []byte("text\xff\xfe"), want: true},
		{
			name:    "three_byte_rune_straddles_cutoff",
			content: append(bytes.Repeat([]byte{'a'}, binarySniffLen-1), []byte("한글 텍스트\n")...),
			want:    false,
		},
		{
			name:    "four_byte_rune_straddles_cutoff",
			content: append(bytes.Repeat([]byte{'a'}, binarySniffLen-1), []byte("😀 trailing\n")...),
			want:    false,
		},
		{
			name:    "truncated_rune_at_eof",
			content: []byte{'a', 0xe2, 0x82},
			want:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsBinary(tc.content))
		})
	}
}

func TestHashTokenLongAndInvalidUTF8(t *testing.T) {
	upper := bytes.Repeat([]byte{'A'}, maxTokenBytes+utf8.UTFMax+16)
	lower := bytes.Repeat([]byte{'a'}, maxTokenBytes+utf8.UTFMax+16)
	require.Equal(t, HashToken(lower), HashToken(upper))

	// Distinct invalid UTF-8 bytes are copied verbatim rather than collapsed.
	require.NotEqual(t, HashToken([]byte{'a', 0xff}), HashToken([]byte{'a', 0xfe}))
	_, ok := hashBoundedToken([]byte{'a', 'b', 0xff})
	require.False(t, ok)
}

func TestExtractContentIndexEmpty(t *testing.T) {
	tris, toks := ExtractContentIndex(nil)
	require.Nil(t, tris)
	require.Nil(t, toks)
}

func TestExtractContentIndexASCIIAndControlBytes(t *testing.T) {
	tris, toks := ExtractContentIndex([]byte("func SurfaceFlingerInit() {\n\treturn tailTok"))
	require.Contains(t, tris, [3]byte{'s', 'u', 'r'})
	require.Contains(t, tris, [3]byte{'\t', 'r', 'e'}, "tab must be kept inside trigram runs")
	require.NotContains(t, tris, [3]byte{'{', '\n', '\t'}, "newline must reset trigram run")
	require.Contains(t, toks, HashToken([]byte("SurfaceFlingerInit")))
	require.Contains(t, toks, HashToken([]byte("tailTok")))
	require.True(t, slices.IsSortedFunc(tris, compareTrigram))
	require.True(t, slices.IsSorted(toks))
	for i := 1; i < len(tris); i++ {
		require.NotEqual(t, tris[i-1], tris[i], "duplicate trigram")
	}
	for i := 1; i < len(toks); i++ {
		require.NotEqual(t, toks[i-1], toks[i], "duplicate token")
	}

	for _, sep := range []byte{'\r', 0x1f, 0x7f} {
		resetTris, _ := ExtractContentIndex([]byte{'a', sep, 'b'})
		require.Empty(t, resetTris, "control byte %#x must reset trigram run", sep)
	}
}

func TestExtractContentIndexUnicode(t *testing.T) {
	tris, toks := ExtractContentIndex([]byte("// 빌드 보드 초기화 및 École 설정\n"))
	require.Contains(t, tris, [3]byte{0xeb, 0xb9, 0x8c}) // "빌" (UTF-8: EB B9 8C)
	require.Contains(t, toks, HashToken([]byte("빌드")))
	require.Contains(t, toks, HashToken([]byte("초기화")))
	require.Contains(t, toks, HashToken([]byte("école")))
	require.Equal(t, HashToken([]byte("École")), HashToken([]byte("école")))
}

func TestExtractContentIndexFoldByteExpansion(t *testing.T) {
	// U+023A 'Ⱥ' (2 bytes: C8 BA) folds to U+2C65 'ⱥ' (3 bytes: E2 B1 A5).
	tris, toks := ExtractContentIndex([]byte("Ⱥ"))
	require.Equal(t, [][3]byte{{0xe2, 0xb1, 0xa5}}, tris)
	require.Equal(t, []uint64{HashToken([]byte("ⱥ"))}, toks)
}

func TestExtractContentIndexTokenLengthBounds(t *testing.T) {
	tooShort := bytes.Repeat([]byte{'a'}, minTokenBytes-1)
	shortest := bytes.Repeat([]byte{'b'}, minTokenBytes)
	longest := bytes.Repeat([]byte{'c'}, maxTokenBytes)
	tooLong := bytes.Repeat([]byte{'d'}, maxTokenBytes+1)
	// 'K' (U+212A, 3 raw bytes) folds to 'k' (1 byte < minTokenBytes).
	kelvin := []byte("\u212a")
	// 43 copies of 'Ⱥ' (86 raw bytes) fold to 43 * 'ⱥ' (129 bytes > maxTokenBytes).
	expandedTooLong := []byte(strings.Repeat("Ⱥ", 43))

	content := bytes.Join([][]byte{tooShort, shortest, longest, tooLong, kelvin, expandedTooLong}, []byte(" "))
	_, toks := ExtractContentIndex(content)
	require.NotContains(t, toks, HashToken(tooShort))
	require.Contains(t, toks, HashToken(shortest))
	require.Contains(t, toks, HashToken(longest))
	require.NotContains(t, toks, HashToken(tooLong))
	require.NotContains(t, toks, HashToken(kelvin))
	require.NotContains(t, toks, HashToken(expandedTooLong))
}

func TestExtractContentIndexReplacementCharBreaksRun(t *testing.T) {
	tris, _ := ExtractContentIndex([]byte("a\ufffdb"))
	require.Empty(t, tris)
	tris, _ = ExtractContentIndex([]byte("a\xffb"))
	require.Empty(t, tris)
}

func TestFoldRuneMatchesSimpleFold(t *testing.T) {
	// Every rune in the same unicode.SimpleFold orbit must map to the exact same
	// folded rune, matching RE2 (?i) equivalence across all of Unicode.
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		got := foldRune(r)
		if !utf8.ValidRune(got) {
			t.Fatalf("foldRune(%U) returned invalid rune %U", r, got)
		}
		next := unicode.SimpleFold(r)
		if nextFold := foldRune(next); nextFold != got {
			t.Fatalf("foldRune(%U) = %U, foldRune(SimpleFold(%U)=%U) = %U", r, got, r, next, nextFold)
		}
	}

	// Spot-check classic multi-way folds where unicode.ToLower alone diverges.
	require.Equal(t, HashToken([]byte("Σ")), HashToken([]byte("σ")))
	require.Equal(t, HashToken([]byte("σ")), HashToken([]byte("ς")))
	require.Equal(t, HashToken([]byte("µs")), HashToken([]byte("μs")))
	require.Equal(t, HashToken([]byte("fast")), HashToken([]byte("faſt")))
	require.Equal(t, HashToken([]byte("kelvin")), HashToken([]byte("\u212aelvin")))
}

func TestIsIdentRuneMatchesRegexpClass(t *testing.T) {
	wordRe := regexp.MustCompile(`^[\p{L}\p{Nd}_]$`)
	for _, r := range []rune{'a', 'Z', '0', '_', '-', ' ', '\n', '한', 'é', '٢', '\u0345', utf8.RuneError} {
		got := isIdentRune(r)
		want := wordRe.MatchString(string(r))
		if got != want {
			t.Errorf("isIdentRune(%U) = %v, want %v", r, got, want)
		}
	}

	// queryTokenHash skips the SimpleFold orbit loop for ASCII identifier bytes,
	// relying on every ASCII ident byte folding exclusively to identifier runes.
	for b := byte(0); b < utf8.RuneSelf; b++ {
		if !isIdentByte(b) {
			continue
		}
		r := rune(b)
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			require.True(t, isIdentRune(f), "ASCII ident %q folds to non-ident %U", r, f)
		}
	}
}
