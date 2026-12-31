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
	"regexp/syntax"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildQueryPlanErrors(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		opts    QueryOptions
	}{
		{name: "empty", pattern: ""},
		{name: "empty_fixed", pattern: "", opts: QueryOptions{FixedStrings: true}},
		{name: "invalid_utf8", pattern: "foo\xffbar"},
		{name: "invalid_utf8_fixed", pattern: "\xff", opts: QueryOptions{FixedStrings: true}},
		{name: "bad_regexp", pattern: "[invalid"},
		{name: "unbalanced_word_regexp", pattern: "foo)|(bar", opts: QueryOptions{WordRegexp: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildQueryPlan(tc.pattern, tc.opts)
			require.ErrorIs(t, err, ErrInvalidQuery)
		})
	}
}

func TestBuildQueryPlanTrigrams(t *testing.T) {
	// Ensure afoobar|bfoobaz stays OpAlternate (regexp/syntax factors leading
	// prefixes like foobar|foobaz into fooba[rz]).
	parsedAlt, err := syntax.Parse("afoobar|bfoobaz", syntax.Perl)
	require.NoError(t, err)
	require.Equal(t, syntax.OpAlternate, parsedAlt.Simplify().Op)

	tests := []struct {
		name       string
		pattern    string
		opts       QueryOptions
		wantTris   [][3]byte
		forbidTris [][3]byte
		wantEmpty  bool
		wantTokens []uint64
	}{
		{
			name:     "fixed_strings_literal",
			pattern:  "a.b+c",
			opts:     QueryOptions{FixedStrings: true},
			wantTris: [][3]byte{{'a', '.', 'b'}, {'.', 'b', '+'}, {'b', '+', 'c'}},
		},
		{
			name:     "identifier_without_word_regexp",
			pattern:  "SurfaceFlinger",
			wantTris: [][3]byte{{'s', 'u', 'r'}, {'g', 'e', 'r'}},
		},
		{
			name:     "non_identifier_with_word_regexp",
			pattern:  "foo.bar",
			opts:     QueryOptions{WordRegexp: true, FixedStrings: true},
			wantTris: [][3]byte{{'f', 'o', 'o'}, {'b', 'a', 'r'}},
		},
		{
			name:       "korean_whole_word",
			pattern:    "빌드",
			opts:       QueryOptions{WordRegexp: true},
			wantTris:   [][3]byte{{0xeb, 0xb9, 0x8c}}, // "빌"
			wantTokens: []uint64{HashToken([]byte("빌드"))},
		},
		{
			name:       "token_too_short",
			pattern:    "ab",
			opts:       QueryOptions{WordRegexp: true},
			wantEmpty:  true,
			wantTokens: nil,
		},
		{
			name:       "token_min_bytes",
			pattern:    "abc",
			opts:       QueryOptions{WordRegexp: true},
			wantTris:   [][3]byte{{'a', 'b', 'c'}},
			wantTokens: []uint64{HashToken([]byte("abc"))},
		},
		{
			name:       "token_max_bytes",
			pattern:    strings.Repeat("c", maxTokenBytes),
			opts:       QueryOptions{WordRegexp: true},
			wantTris:   [][3]byte{{'c', 'c', 'c'}},
			wantTokens: []uint64{HashToken([]byte(strings.Repeat("c", maxTokenBytes)))},
		},
		{
			name:       "token_over_max_bytes",
			pattern:    strings.Repeat("d", maxTokenBytes+1),
			opts:       QueryOptions{WordRegexp: true},
			wantTris:   [][3]byte{{'d', 'd', 'd'}},
			wantTokens: nil,
		},
		{
			name:       "kelvin_shrinks_below_min_bytes",
			pattern:    "\u212a",
			opts:       QueryOptions{WordRegexp: true, IgnoreCase: true},
			wantEmpty:  true,
			wantTokens: nil,
		},
		{
			name:       "expanded_rune_meets_min_bytes",
			pattern:    "Ⱥ",
			opts:       QueryOptions{WordRegexp: true, IgnoreCase: true},
			wantTris:   [][3]byte{{0xe2, 0xb1, 0xa5}},
			wantTokens: []uint64{HashToken([]byte("ⱥ"))},
		},
		{
			name:       "expanded_rune_at_max_bytes",
			pattern:    strings.Repeat("Ⱥ", 42) + "ab", // 42*3 + 2 == 128
			opts:       QueryOptions{WordRegexp: true, IgnoreCase: true},
			wantTokens: []uint64{HashToken([]byte(strings.Repeat("ⱥ", 42) + "ab"))},
		},
		{
			name:       "expanded_rune_over_max_bytes",
			pattern:    strings.Repeat("Ⱥ", 43), // 43*3 == 129
			opts:       QueryOptions{WordRegexp: true, IgnoreCase: true},
			wantTokens: nil,
		},
		{
			name:       "alternation_intersection_common_trigrams",
			pattern:    "afoobar|bfoobaz",
			wantTris:   [][3]byte{{'f', 'o', 'o'}, {'o', 'o', 'b'}, {'o', 'b', 'a'}},
			forbidTris: [][3]byte{{'a', 'f', 'o'}, {'b', 'a', 'r'}, {'b', 'f', 'o'}, {'b', 'a', 'z'}},
		},
		{
			name:      "disjoint_alternation",
			pattern:   "foo|bar",
			wantEmpty: true,
		},
		{
			name:      "empty_branch_alternation",
			pattern:   "foo|",
			wantEmpty: true,
		},
		{
			name:     "plus_requires_inner_literal",
			pattern:  "(foo)+",
			wantTris: [][3]byte{{'f', 'o', 'o'}},
		},
		{
			name:      "star_and_quest",
			pattern:   "(foo)*(bar)?",
			wantEmpty: true,
		},
		{
			name:      "optional_repeat",
			pattern:   "foo{0,2}",
			wantEmpty: true,
		},
		{
			name:     "bounded_repeat_expands_literals",
			pattern:  "a{3}",
			wantTris: [][3]byte{{'a', 'a', 'a'}},
		},
		{
			name:       "nested_repeat_shared_dag",
			pattern:    "((?:afoobar|bfoobaz){10}){10}",
			wantTris:   [][3]byte{{'f', 'o', 'o'}, {'o', 'o', 'b'}, {'o', 'b', 'a'}},
			forbidTris: [][3]byte{{'a', 'f', 'o'}, {'b', 'a', 'r'}, {'b', 'f', 'o'}, {'b', 'a', 'z'}},
		},
		{
			name:     "inline_case_flag_skips_token",
			pattern:  "(?i)foo",
			opts:     QueryOptions{WordRegexp: true},
			wantTris: [][3]byte{{'f', 'o', 'o'}},
		},
		{
			name:     "non_capturing_repeat_merges_boundary",
			pattern:  "(?:foo){2,3}",
			wantTris: [][3]byte{{'f', 'o', 'o'}, {'o', 'o', 'f'}, {'o', 'f', 'o'}},
		},
		{
			name:     "capturing_repeat_inner_literal",
			pattern:  "(foo){2,3}",
			wantTris: [][3]byte{{'f', 'o', 'o'}},
		},
		{
			name:     "adjacent_literal_flags_merge",
			pattern:  "(?i)ab(?-i)cd",
			wantTris: [][3]byte{{'a', 'b', 'c'}, {'b', 'c', 'd'}},
		},
		{
			name:       "large_repeat_shared_dag",
			pattern:    "(afoobar|bfoobaz){1000}",
			wantTris:   [][3]byte{{'f', 'o', 'o'}, {'o', 'o', 'b'}, {'o', 'b', 'a'}},
			forbidTris: [][3]byte{{'a', 'f', 'o'}, {'b', 'a', 'r'}, {'b', 'f', 'o'}, {'b', 'a', 'z'}},
		},
		{
			name:    "combining_iota_ignore_case_skips_token",
			pattern: "ιαβ",
			opts:    QueryOptions{IgnoreCase: true, WordRegexp: true},
		},
		{
			name:       "combining_iota_case_sensitive_keeps_token",
			pattern:    "ιαβ",
			opts:       QueryOptions{WordRegexp: true},
			wantTokens: []uint64{HashToken([]byte("ιαβ"))},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := BuildQueryPlan(tc.pattern, tc.opts)
			require.NoError(t, err)
			require.True(t, slices.IsSortedFunc(plan.Trigrams, compareTrigram))
			if tc.wantEmpty {
				require.Empty(t, plan.Trigrams)
			}
			for _, tri := range tc.wantTris {
				require.Contains(t, plan.Trigrams, tri)
			}
			for _, tri := range tc.forbidTris {
				require.NotContains(t, plan.Trigrams, tri)
			}
			require.Equal(t, tc.wantTokens, plan.Tokens)
		})
	}
}

func TestQueryPlanFixedStrings(t *testing.T) {
	p, err := BuildQueryPlan("a.b", QueryOptions{FixedStrings: true})
	require.NoError(t, err)
	require.True(t, p.Match([]byte("x a.b y")))
	require.False(t, p.Match([]byte("x axb y")))
	require.Equal(t, [][]int{{2, 5}, {6, 9}}, p.FindAllIndex([]byte("x a.b a.b")))
	require.Nil(t, p.FindAllIndex(nil))
}

func TestQueryPlanIgnoreCase(t *testing.T) {
	p, err := BuildQueryPlan("SurfaceFlinger", QueryOptions{IgnoreCase: true})
	require.NoError(t, err)
	require.True(t, p.MatchString("surfaceflinger"))
	require.False(t, p.MatchString("other"))
}

func TestQueryPlanWordBoundaries(t *testing.T) {
	kor, err := BuildQueryPlan("빌드", QueryOptions{WordRegexp: true})
	require.NoError(t, err)
	require.True(t, kor.MatchString("// 빌드 보드"))
	require.False(t, kor.MatchString("// 빌드시스템"))

	caf, err := BuildQueryPlan("caf", QueryOptions{WordRegexp: true})
	require.NoError(t, err)
	require.False(t, caf.MatchString("École / café"))

	// IgnoreCase must not fold Greek combining mark U+0345 into the word boundary class.
	ign, err := BuildQueryPlan("foo", QueryOptions{WordRegexp: true, IgnoreCase: true})
	require.NoError(t, err)
	require.True(t, ign.MatchString("foo\u0345"))
}

func TestQueryPlanFindAllIndexWordRegexp(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		input   []byte
		want    [][]int
	}{
		{name: "nil_input", pattern: `foo`, input: nil, want: nil},
		{name: "no_match", pattern: `foo`, input: []byte("foobar baz"), want: nil},
		{name: "start_anchor_matches_once", pattern: `^\s*func`, input: []byte("func func"), want: [][]int{{0, 4}}},
		{name: "empty_anchor_then_word", pattern: `^|func`, input: []byte(" func"), want: [][]int{{0, 0}, {1, 5}}},
		{name: "alternation_longest_match", pattern: `set|setup`, input: []byte("call setup()"), want: [][]int{{5, 10}}},
		{name: "multiple_words", pattern: `set|setup`, input: []byte("set setup"), want: [][]int{{0, 3}, {4, 9}}},
		{name: "end_anchor_once", pattern: `$`, input: []byte("ab "), want: [][]int{{3, 3}}},
		{name: "no_trailing_empty_greedy", pattern: `.*`, input: []byte("foo "), want: [][]int{{0, 4}}},
		{name: "no_trailing_empty_space", pattern: ` *`, input: []byte("  foo"), want: [][]int{{0, 1}}},
		{name: "multibyte_separator", pattern: `a`, input: []byte("a·a"), want: [][]int{{0, 1}, {3, 4}}},
		{name: "adjacent_multibyte_non_word", pattern: `·`, input: []byte("··"), want: [][]int{{0, 2}, {2, 4}}},
		{name: "multiline_end_anchor", pattern: `(?m)foo$`, input: []byte("foo\nfoo"), want: [][]int{{0, 3}, {4, 7}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := BuildQueryPlan(tc.pattern, QueryOptions{WordRegexp: true})
			require.NoError(t, err)
			require.Equal(t, tc.want, p.FindAllIndex(tc.input))
		})
	}
}

func TestIndexPruningSoundness(t *testing.T) {
	// Whenever a QueryPlan matches a document, every required trigram and token
	// hash in the plan MUST be produced by ExtractContentIndex(doc).
	tests := []struct {
		name    string
		doc     string
		pattern string
		opts    QueryOptions
	}{
		{name: "ascii_case_fold", doc: "init_SurfaceFlinger", pattern: "init_surfaceflinger", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "greek_sigma_fold", doc: "λόγος", pattern: "ΛΌΓΟΣ", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "greek_micro_vs_mu", doc: "10µs", pattern: "10μs", opts: QueryOptions{IgnoreCase: true}},
		{name: "latin_long_s", doc: "faſt", pattern: "fast", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "kelvin_query_vs_ascii_k", doc: "foo k bar", pattern: "\u212a", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "kelvin_word_fold", doc: "kelvin", pattern: "\u212aelvin", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "two_byte_to_three_byte_fold", doc: "Ⱥ", pattern: "ⱥ", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "long_expanded_token_over_cap", doc: strings.Repeat("ⱥ", 43), pattern: strings.Repeat("Ⱥ", 43), opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "angstrom_vs_aring", doc: "foo å bar", pattern: "\u212b", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "ohm_vs_omega", doc: "foo ω bar", pattern: "\u2126", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "combining_greek_iota_fold", doc: " \u0345αβ ", pattern: "ιαβ", opts: QueryOptions{IgnoreCase: true, WordRegexp: true}},
		{name: "fixed_string_punctuation", doc: "arr[0] = foo.bar + 1", pattern: "foo.bar", opts: QueryOptions{FixedStrings: true}},
		{name: "regex_alternation", doc: "bfoobaz", pattern: "afoobar|bfoobaz"},
		{name: "replacement_char_matches_raw_invalid_byte", doc: "a\xffb", pattern: "\ufffd"},
		{name: "replacement_char_inside_literal_vs_raw_byte", doc: "foo\xffbar", pattern: "foo\ufffdbar"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := BuildQueryPlan(tc.pattern, tc.opts)
			require.NoError(t, err)
			require.True(t, plan.MatchString(tc.doc), "test setup expects query %q to match %q", tc.pattern, tc.doc)

			tris, toks := ExtractContentIndex([]byte(tc.doc))
			for _, reqTri := range plan.Trigrams {
				_, ok := slices.BinarySearchFunc(tris, reqTri, compareTrigram)
				require.True(t, ok, "missing trigram %x for query %q against %q", reqTri, tc.pattern, tc.doc)
			}
			for _, reqTok := range plan.Tokens {
				_, ok := slices.BinarySearch(toks, reqTok)
				require.True(t, ok, "missing token %#x for query %q against %q", reqTok, tc.pattern, tc.doc)
			}
		})
	}
}
