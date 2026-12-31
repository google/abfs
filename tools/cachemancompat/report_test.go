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
	"strings"
	"testing"
)

func TestResultPrint(t *testing.T) {
	head := versionsAll("1.1.0")
	head.CachemanABFSRequiredVersion = "1.2.0"
	pass := &Result{
		Base: "v0.1.26", Head: "head",
		BaseVersions: versionsAll("1.1.0"), HeadVersions: head,
		Gates: Gates{OldClientNewCacheman: true},
		Scenarios: []ScenarioResult{
			{Direction: NewClientOldCacheman, Scenario: "head client library: ping"},
			{Direction: OldClientNewCacheman, Scenario: "base client library: ping"},
		},
		Fixes: map[Direction]string{},
	}
	var out strings.Builder
	pass.Print(&out)
	for _, want := range []string{
		"client <-> cacheman interface: v0.1.26 (base) vs head (head)",
		"CachemanABFSRequiredVersion      1.1.0 -> 1.2.0",
		"new-client->old-cacheman   NOT refused by the version check",
		"old-client->new-cacheman   refused by the version check (bumped)",
		"ok   [new-client->old-cacheman] head client library: ping",
		"Note: old-client->new-cacheman is refused by the version check, but every scenario passes across versions (compatible despite the bump).",
		"\nPASS\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("Print(pass) = %q, want it to contain %q", out.String(), want)
		}
	}
	if pass.Failed() {
		t.Errorf("Failed(pass) = true, want false")
	}

	// A failure in a refused direction is a warning, not a failure.
	warn := &Result{
		Base: "v0.1.26", Head: "head",
		BaseVersions: versionsAll("1.1.0"), HeadVersions: head,
		Gates: Gates{OldClientNewCacheman: true},
		Scenarios: []ScenarioResult{
			{Direction: NewClientOldCacheman, Scenario: "head client library: ping"},
			{Direction: OldClientNewCacheman, Scenario: "base client library: wait", Err: "reported an idle sync"},
		},
		Fixes: map[Direction]string{},
	}
	out.Reset()
	warn.Print(&out)
	for _, want := range []string{
		"WARN [old-client->new-cacheman] base client library: wait\n       reported an idle sync",
		"Warnings (1), declared incompatible by the version bump; enforced only by `abfs doctor` / doctor.PreflightCheck, so running mount daemons and other unchecked paths will still break:\n  - [old-client->new-cacheman] base client library: wait\n",
		"\nPASS\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("Print(warn) = %q, want it to contain %q", out.String(), want)
		}
	}
	if strings.Contains(out.String(), "compatible despite the bump") {
		t.Errorf("Print(warn) = %q, want no compatible-despite-the-bump note for a direction with warnings", out.String())
	}
	if warn.Failed() {
		t.Errorf("Failed(warn) = true, want false")
	}

	fail := &Result{
		Base: "v0.1.26", Head: "head",
		BaseVersions: versionsAll("1.1.0"), HeadVersions: versionsAll("1.1.0"),
		Gates: Gates{},
		Scenarios: []ScenarioResult{
			{Direction: NewClientOldCacheman, Scenario: "head client library: xchg-ref", Err: "404 page not found", Log: "\n  log line"},
			{Direction: NewClientOldCacheman, Scenario: "head client library: xchg-refs", Err: "404 page not found", Log: "\n  log line"},
		},
		Fixes: map[Direction]string{NewClientOldCacheman: "bump the versions"},
	}
	out.Reset()
	fail.Print(&out)
	for _, want := range []string{
		"FAIL [new-client->old-cacheman] head client library: xchg-ref\n       404 page not found",
		"\nCacheman log of new-client->old-cacheman:\n  log line\n",
		"\nFAIL: ",
		"* new-client->old-cacheman: bump the versions",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("Print(fail) = %q, want it to contain %q", out.String(), want)
		}
	}
	if n := strings.Count(out.String(), "log line"); n != 1 {
		t.Errorf("Print(fail) shows the cacheman log %d times, want once per direction", n)
	}
	if strings.Contains(out.String(), "old-client->new-cacheman: ") {
		t.Errorf("Print(fail) = %q, want no remediation for the passing direction", out.String())
	}
	if !fail.Failed() {
		t.Errorf("Failed(fail) = false, want true")
	}

	// A warning in the refused direction does not hide a failure in the other one.
	mixed := &Result{
		Base: "v0.1.26", Head: "head",
		BaseVersions: versionsAll("1.1.0"), HeadVersions: versionsAll("1.1.0"),
		Gates: Gates{OldClientNewCacheman: true}, Fixes: map[Direction]string{},
	}
	classifyScenarios([]ScenarioResult{
		{Direction: NewClientOldCacheman, Scenario: "head client library: xchg-ref", Err: "404 page not found"},
		{Direction: OldClientNewCacheman, Scenario: "base client library: wait", Err: "reported an idle sync"},
	}, mixed)
	out.Reset()
	mixed.Print(&out)
	if _, ok := mixed.Fixes[OldClientNewCacheman]; !mixed.Failed() || len(mixed.Fixes) != 1 || ok ||
		!strings.Contains(out.String(), "Warnings (1)") || !strings.Contains(out.String(), "\nFAIL: ") {
		t.Errorf("mixed: Failed() = %t, Fixes = %v, Print = %q; want a failure fixed only for %s plus one warning",
			mixed.Failed(), mixed.Fixes, out.String(), NewClientOldCacheman)
	}

	// HEAD refusing its own cacheman fails even when every scenario passes.
	selfHead := versionsAll("1.1.0")
	selfHead.ABFSCachemanRequiredVersion = "1.2.0"
	self := &Result{
		Base: "v0.1.26", Head: "head",
		BaseVersions: versionsAll("1.1.0"), HeadVersions: selfHead,
		Gates: Gates{NewClientOldCacheman: true}, SelfRefused: true, Fixes: map[Direction]string{},
		Scenarios: []ScenarioResult{{Direction: NewClientOldCacheman, Scenario: "head client library: ping"}},
	}
	out.Reset()
	self.Print(&out)
	for _, want := range []string{
		"head-client->head-cacheman REFUSED: HEAD's client refuses HEAD's own cacheman",
		"\nFAIL: ",
		"* head-client->head-cacheman: HEAD's client refuses HEAD's own cacheman",
		`CachemanABFSImplementedVersion ("1.1.0") must be >= ABFSCachemanRequiredVersion ("1.2.0")`,
		versionFile,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("Print(self-refused) = %q, want it to contain %q", out.String(), want)
		}
	}
	if !self.Failed() {
		t.Errorf("Failed(self-refused) = false, want true")
	}
}
