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

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var makefileShellSepReplacer = strings.NewReplacer(
	"&&", " && ",
	"||", " || ",
	";", " ; ",
	"|", " | ",
)

// findGoFileBuildArgs scans Makefile content for `go build` and `go install`
// invocations and returns the total invocation count plus any violations where
// an invocation passes a `.go` file path or `*.go` glob instead of a package.
func findGoFileBuildArgs(makefile string) (int, []string) {
	var logicalLines []string
	var buf strings.Builder
	for _, rawLine := range strings.Split(makefile, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.HasSuffix(line, "\\") {
			buf.WriteString(strings.TrimSuffix(line, "\\"))
			buf.WriteByte(' ')
			continue
		}
		buf.WriteString(line)
		logicalLines = append(logicalLines, buf.String())
		buf.Reset()
	}
	if buf.Len() > 0 {
		logicalLines = append(logicalLines, buf.String())
	}

	foundGoCommands := 0
	var violations []string
	for _, line := range logicalLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(makefileShellSepReplacer.Replace(trimmed))
		for i := 0; i+1 < len(fields); i++ {
			tok := fields[i]
			if i == 0 {
				tok = strings.TrimLeft(tok, "@-+")
			}
			tok = strings.TrimLeft(tok, "(")
			if tok != "go" || (fields[i+1] != "build" && fields[i+1] != "install") {
				continue
			}
			foundGoCommands++
			for _, arg := range fields[i+2:] {
				if arg == ";" || arg == "&&" || arg == "||" || arg == "|" {
					break
				}
				cleaned := strings.Trim(strings.TrimRight(arg, ")"), `"'`)
				if strings.HasSuffix(cleaned, ".go") {
					violations = append(violations, fmt.Sprintf(
						"Makefile invokes `go %s` with .go file argument %q (use package path instead): %s",
						fields[i+1], arg, trimmed,
					))
				}
			}
		}
	}
	return foundGoCommands, violations
}

// TestMakefileBuildsPackagesNotGoFiles ensures every `go build` and
// `go install` command in the root Makefile builds a Go package path rather
// than individual `.go` files or `*.go` globs, which would omit sibling files
// such as `*.google.go` or break when `*_test.go` files exist.
func TestMakefileBuildsPackagesNotGoFiles(t *testing.T) {
	makefilePath := filepath.Join("..", "..", "Makefile")
	data, err := os.ReadFile(makefilePath)
	require.NoError(t, err)

	foundGoCommands, violations := findGoFileBuildArgs(string(data))
	require.Greater(t, foundGoCommands, 0, "expected to find go build/install invocations in Makefile")
	require.Empty(t, violations)
}

func TestFindGoFileBuildArgs(t *testing.T) {
	tests := []struct {
		name           string
		makefile       string
		wantCount      int
		wantViolations int
	}{
		{
			name:           "valid package paths and unrelated trailing command",
			makefile:       "abfs:\n\tgo build -o bin/abfs \\\n\t  ./cmd/abfs\n\tgo install ./cmd/abfs; echo note.go\n",
			wantCount:      2,
			wantViolations: 0,
		},
		{
			name:           "single go file",
			makefile:       "abfs:\n\tgo build -o bin/abfs cmd/abfs/abfs.go\n",
			wantCount:      1,
			wantViolations: 1,
		},
		{
			name:           "glob go files",
			makefile:       "abfsbox:\n\tgo build -o bin/abfsbox cmd/abfsbox/*.go\n",
			wantCount:      1,
			wantViolations: 1,
		},
		{
			name:           "make recipe prefix and attached shell separator",
			makefile:       "t:\n\t@go build cmd/foo/foo.go; fi\n\t(go install cmd/bar/bar.go)\n",
			wantCount:      2,
			wantViolations: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotCount, gotViolations := findGoFileBuildArgs(tc.makefile)
			require.Equal(t, tc.wantCount, gotCount)
			require.Len(t, gotViolations, tc.wantViolations)
		})
	}
}
