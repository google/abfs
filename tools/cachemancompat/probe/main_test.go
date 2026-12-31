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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/abfs/shared/version"
)

func TestRun(t *testing.T) {
	var stdout, stderr strings.Builder
	if got := run(&stdout, &stderr); got != 0 {
		t.Fatalf("run() = %d, want 0 (stderr=%q)", got, stderr.String())
	}
	var got output
	dec := json.NewDecoder(strings.NewReader(stdout.String()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("run() printed %q: %v", stdout.String(), err)
	}
	if got.Versions.CachemanABFSRequiredVersion != version.CachemanABFSRequiredVersion {
		t.Errorf("run() Versions = %+v, want CachemanABFSRequiredVersion %q", got.Versions, version.CachemanABFSRequiredVersion)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestRunWriteError(t *testing.T) {
	var stderr strings.Builder
	if got := run(failingWriter{}, &stderr); got != 1 {
		t.Errorf("run(failing stdout) = %d, want 1", got)
	}
	if !strings.Contains(stderr.String(), "closed") {
		t.Errorf("run(failing stdout) stderr = %q, want the write error", stderr.String())
	}
}
