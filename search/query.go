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
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"unicode"
	"unicode/utf8"
)

// ErrInvalidQuery reports a search query that cannot be compiled.
var ErrInvalidQuery = errors.New("invalid search query")

// QueryOptions controls how BuildQueryPlan interprets a query pattern.
type QueryOptions struct {
	// IgnoreCase matches the pattern case-insensitively.
	IgnoreCase bool
	// FixedStrings treats the pattern as a literal string, not a regexp.
	FixedStrings bool
	// WordRegexp requires each match to be bounded by the start or end of the
	// text or by a rune that is not a Unicode letter, decimal digit, or '_'.
	WordRegexp bool
}

// QueryPlan holds a compiled RE2 matcher and the sorted, deduplicated trigram
// and whole-word token keys that every matching document must contain. Values
// must be constructed via BuildQueryPlan and are safe for concurrent reads.
type QueryPlan struct {
	re      *regexp.Regexp
	afterRe *regexp.Regexp // non-nil iff WordRegexp; drops \A for pos > 0 scans

	Trigrams [][3]byte
	Tokens   []uint64
}

// BuildQueryPlan compiles pattern into a QueryPlan and extracts the required
// trigrams and identifier token hash used for index pruning. Invalid queries
// return an error wrapping ErrInvalidQuery.
func BuildQueryPlan(pattern string, opts QueryOptions) (*QueryPlan, error) {
	if pattern == "" {
		return nil, fmt.Errorf("%w: query cannot be empty", ErrInvalidQuery)
	}
	if !utf8.ValidString(pattern) {
		return nil, fmt.Errorf("%w: query is not valid UTF-8", ErrInvalidQuery)
	}

	rawPattern := pattern
	var parsed *syntax.Regexp
	if opts.FixedStrings {
		rawPattern = regexp.QuoteMeta(rawPattern)
	} else {
		// Parse standalone first so unbalanced syntax like "foo)|(bar" cannot
		// accidentally compile once wrapped in an outer group for WordRegexp.
		var err error
		if parsed, err = syntax.Parse(pattern, syntax.Perl); err != nil {
			return nil, fmt.Errorf("%w %q: %v", ErrInvalidQuery, pattern, err)
		}
	}

	// Scope (?i:...) around the user pattern so case folding cannot affect the
	// surrounding non-word boundary class used by WordRegexp.
	scopedPattern := rawPattern
	if opts.IgnoreCase {
		scopedPattern = `(?i:` + rawPattern + `)`
	}

	var (
		re      *regexp.Regexp
		afterRe *regexp.Regexp
		err     error
	)
	if opts.WordRegexp {
		const nonWord = `[^\p{L}\p{Nd}_]`
		re, err = regexp.Compile(`(?:\A|` + nonWord + `)(` + scopedPattern + `)(?:\z|` + nonWord + `)`)
		if err != nil {
			return nil, fmt.Errorf("%w %q: %v", ErrInvalidQuery, pattern, err)
		}
		afterRe, err = regexp.Compile(nonWord + `(` + scopedPattern + `)(?:\z|` + nonWord + `)`)
		if err != nil {
			return nil, fmt.Errorf("%w %q: %v", ErrInvalidQuery, pattern, err)
		}
	} else {
		re, err = regexp.Compile(scopedPattern)
		if err != nil {
			return nil, fmt.Errorf("%w %q: %v", ErrInvalidQuery, pattern, err)
		}
	}

	triSet := make(map[[3]byte]struct{})
	if opts.FixedStrings {
		addTrigrams([]byte(pattern), triSet)
	} else {
		extractLiteralsFromSyntax(parsed.Simplify(), triSet, make(map[*syntax.Regexp]struct{}))
	}

	plan := &QueryPlan{
		re:      re,
		afterRe: afterRe,
	}
	if len(triSet) > 0 {
		plan.Trigrams = make([][3]byte, 0, len(triSet))
		for tri := range triSet {
			plan.Trigrams = append(plan.Trigrams, tri)
		}
		slices.SortFunc(plan.Trigrams, compareTrigram)
	}
	if opts.WordRegexp {
		if tok, ok := queryTokenHash(pattern, opts.IgnoreCase); ok {
			plan.Tokens = []uint64{tok}
		}
	}
	return plan, nil
}

// Match reports whether b matches the compiled query plan, respecting Unicode
// word boundaries when WordRegexp was enabled.
func (p *QueryPlan) Match(b []byte) bool {
	return p.re.Match(b)
}

// MatchString reports whether s matches the compiled query plan, respecting
// Unicode word boundaries when WordRegexp was enabled.
func (p *QueryPlan) MatchString(s string) bool {
	return p.re.MatchString(s)
}

// FindAllIndex returns the half-open byte spans [start, end) of all
// non-overlapping matches of the compiled query plan in b.
func (p *QueryPlan) FindAllIndex(b []byte) [][]int {
	if p.afterRe == nil {
		return p.re.FindAllIndex(b, -1)
	}
	var out [][]int
	prevNonEmptyEnd := -1
	for pos := 0; pos <= len(b); {
		searchFrom := pos
		re := p.re
		if pos > 0 {
			// Use afterRe (no \A) so start anchors cannot re-match at pos > 0,
			// and step back over a preceding non-word rune so afterRe can see
			// it as the left boundary of the next match.
			re = p.afterRe
			if prevRune, w := utf8.DecodeLastRune(b[:pos]); !isIdentRune(prevRune) {
				searchFrom = pos - w
			}
		}
		loc := re.FindSubmatchIndex(b[searchFrom:])
		if loc == nil {
			break
		}
		start, end := searchFrom+loc[2], searchFrom+loc[3]
		if end > start {
			out = append(out, []int{start, end})
			prevNonEmptyEnd = end
			pos = end
			continue
		}
		// Match regexp.FindAllIndex semantics: skip a zero-width match right
		// after a non-empty match ended at the same offset.
		if start != prevNonEmptyEnd {
			out = append(out, []int{start, end})
		}
		if start == len(b) {
			break
		}
		_, w := utf8.DecodeRune(b[start:])
		pos = start + max(1, w)
	}
	return out
}

// queryTokenHash returns a token posting hash when pattern is a single literal
// identifier whose folded byte length sits inside [minTokenBytes, maxTokenBytes].
// When ignoreCase is true, every rune's SimpleFold orbit must also consist only
// of identifier runes (e.g. Greek iota folds to combining mark U+0345, which
// ExtractContentIndex treats as a word separator).
func queryTokenHash(pattern string, ignoreCase bool) (uint64, bool) {
	for i := 0; i < len(pattern); {
		b := pattern[i]
		if b < utf8.RuneSelf {
			if !isIdentByte(b) {
				return 0, false
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(pattern[i:])
		if !isIdentRune(r) {
			return 0, false
		}
		if ignoreCase {
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				if !isIdentRune(f) {
					return 0, false
				}
			}
		}
		i += width
	}
	return hashBoundedToken([]byte(pattern))
}

// extractLiteralsFromSyntax walks a simplified regexp AST (so OpRepeat has
// already been expanded by parsed.Simplify()) and populates out with trigrams
// guaranteed to appear in every match.
func extractLiteralsFromSyntax(re *syntax.Regexp, out map[[3]byte]struct{}, seen map[*syntax.Regexp]struct{}) {
	if re == nil {
		return
	}
	if re.Op != syntax.OpLiteral {
		if _, ok := seen[re]; ok {
			return
		}
		seen[re] = struct{}{}
	}

	switch re.Op {
	case syntax.OpLiteral:
		addTrigrams([]byte(string(re.Rune)), out)
	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			extractLiteralsFromSyntax(re.Sub[0], out, seen)
		}
	case syntax.OpConcat:
		// Coalesce adjacent OpLiteral nodes to retain boundary trigrams.
		var run []rune
		flush := func() {
			if len(run) > 0 {
				addTrigrams([]byte(string(run)), out)
			}
			run = run[:0]
		}
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpLiteral {
				run = append(run, sub.Rune...)
			} else {
				flush()
				extractLiteralsFromSyntax(sub, out, seen)
			}
		}
		flush()
	case syntax.OpPlus:
		if len(re.Sub) > 0 {
			extractLiteralsFromSyntax(re.Sub[0], out, seen)
		}
	case syntax.OpAlternate:
		// Only trigrams required by every branch of an alternation are mandatory.
		if len(re.Sub) == 0 {
			return
		}
		var common map[[3]byte]struct{}
		for i, sub := range re.Sub {
			branchTris := make(map[[3]byte]struct{})
			extractLiteralsFromSyntax(sub, branchTris, make(map[*syntax.Regexp]struct{}))
			if i == 0 {
				common = branchTris
			} else {
				for k := range common {
					if _, ok := branchTris[k]; !ok {
						delete(common, k)
					}
				}
			}
			if len(common) == 0 {
				return
			}
		}
		for k := range common {
			out[k] = struct{}{}
		}
	}
}
