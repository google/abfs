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

package abfsrepo

import (
	"fmt"
	"strings"
)

// LookupAlias returns the value of alias.<name> from the repo config files.
func LookupAlias(repoRoot, name string) (string, bool) {
	return lookupRepoConfig(repoRoot, "alias."+name)
}

// SplitAlias splits an alias value into the subcommand name and its
// arguments, like git-repo: the first word is the subcommand and the rest is
// split with POSIX shell quoting rules.
func SplitAlias(value string) (string, []string, error) {
	name, rest, _ := strings.Cut(strings.TrimSpace(value), " ")
	if name == "" {
		return "", nil, fmt.Errorf("empty alias")
	}
	args, err := shellSplit(rest)
	if err != nil {
		return "", nil, err
	}
	return name, args, nil
}

func shellSplit(s string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	const (
		none = iota
		single
		double
	)
	quote := none
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch quote {
		case single:
			if r == '\'' {
				quote = none
			} else {
				word.WriteRune(r)
			}
		case double:
			switch {
			case r == '"':
				quote = none
			case r == '\\' && i+1 < len(runes) && strings.ContainsRune("\\\"$`\n", runes[i+1]):
				i++
				word.WriteRune(runes[i])
			default:
				word.WriteRune(r)
			}
		default:
			switch r {
			case ' ', '\t', '\n', '\r':
				if inWord {
					words = append(words, word.String())
					word.Reset()
					inWord = false
				}
			case '\'':
				quote = single
				inWord = true
			case '"':
				quote = double
				inWord = true
			case '\\':
				if i+1 >= len(runes) {
					return nil, fmt.Errorf("no escaped character")
				}
				i++
				word.WriteRune(runes[i])
				inWord = true
			default:
				word.WriteRune(r)
				inWord = true
			}
		}
	}
	if quote != none {
		return nil, fmt.Errorf("no closing quotation")
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}
