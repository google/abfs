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

func versionsAll(v string) Versions {
	return Versions{
		ABFSCachemanImplementedVersion: v,
		ABFSCachemanRequiredVersion:    v,
		CachemanABFSImplementedVersion: v,
		CachemanABFSRequiredVersion:    v,
	}
}

func TestComputeGates(t *testing.T) {
	base := versionsAll("1.1.0")
	bumpClientReq := versionsAll("1.1.0")
	bumpClientReq.ABFSCachemanRequiredVersion = "1.2.0"
	bumpCachemanReq := versionsAll("1.1.0")
	bumpCachemanReq.CachemanABFSRequiredVersion = "1.2.0"
	// The base side requires more than HEAD implements, e.g. after a HEAD revert.
	olderClientImpl := versionsAll("1.1.0")
	olderClientImpl.ABFSCachemanImplementedVersion = "1.0.0"
	olderCachemanImpl := versionsAll("1.1.0")
	olderCachemanImpl.CachemanABFSImplementedVersion = "1.0.0"
	for _, tc := range []struct {
		name string
		head Versions
		want Gates
	}{
		{"unchanged", base, Gates{NewClientOldCacheman: false, OldClientNewCacheman: false}},
		{"client_requires_newer_cacheman", bumpClientReq, Gates{NewClientOldCacheman: true, OldClientNewCacheman: false}},
		{"cacheman_requires_newer_client", bumpCachemanReq, Gates{NewClientOldCacheman: false, OldClientNewCacheman: true}},
		{"head_client_implements_less_than_base_cacheman_requires", olderClientImpl, Gates{NewClientOldCacheman: true, OldClientNewCacheman: false}},
		{"head_cacheman_implements_less_than_base_client_requires", olderCachemanImpl, Gates{NewClientOldCacheman: false, OldClientNewCacheman: true}},
		{"both", versionsAll("1.2.0"), Gates{NewClientOldCacheman: true, OldClientNewCacheman: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ComputeGates(base, tc.head)
			if err != nil {
				t.Fatalf("ComputeGates() = %v, want nil error", err)
			}
			for _, d := range []Direction{NewClientOldCacheman, OldClientNewCacheman} {
				if got[d] != tc.want[d] {
					t.Errorf("ComputeGates()[%s] = %t, want %t", d, got[d], tc.want[d])
				}
			}
		})
	}

	badHead := versionsAll("1.1.0")
	badHead.ABFSCachemanRequiredVersion = "bad"
	if got, err := ComputeGates(base, badHead); err == nil {
		t.Errorf("ComputeGates(bad head version) = %v, nil; want error", got)
	}
	badBase := versionsAll("1.1.0")
	badBase.ABFSCachemanImplementedVersion = "bad"
	if got, err := ComputeGates(badBase, base); err == nil {
		t.Errorf("ComputeGates(bad base version) = %v, nil; want error", got)
	}
}

func TestRefusesItself(t *testing.T) {
	// A half-done bump: a required version raised above what the same tree implements.
	clientReq := versionsAll("1.1.0")
	clientReq.ABFSCachemanRequiredVersion = "1.2.0"
	cachemanReq := versionsAll("1.1.0")
	cachemanReq.CachemanABFSRequiredVersion = "1.2.0"
	for _, tc := range []struct {
		name string
		v    Versions
		want bool
	}{
		{"consistent", versionsAll("1.1.0"), false},
		{"client_requires_more_than_cacheman_implements", clientReq, true},
		{"cacheman_requires_more_than_client_implements", cachemanReq, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := refuses(tc.v, tc.v); err != nil || got != tc.want {
				t.Errorf("refuses(%+v, itself) = %t, %v; want %t, nil", tc.v, got, err, tc.want)
			}
		})
	}
}

func TestRemediationSuggestsNextMinor(t *testing.T) {
	base := versionsAll("1.1.0")
	head := versionsAll("1.1.0")
	head.CachemanABFSImplementedVersion = "1.2.0"
	for _, tc := range []struct {
		d    Direction
		want []string
	}{
		{NewClientOldCacheman, []string{versionFile, `CachemanABFSImplementedVersion = "1.3.0"`, `ABFSCachemanRequiredVersion = "1.3.0"`}},
		{OldClientNewCacheman, []string{versionFile, `ABFSCachemanImplementedVersion = "1.2.0"`, `CachemanABFSRequiredVersion = "1.2.0"`, "base client's interface-version check"}},
	} {
		got := Remediation(tc.d, base, head)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("Remediation(%s) = %q, want it to contain %q", tc.d, got, want)
			}
		}
	}
	if got := Remediation(Direction("unknown"), base, head); got != "" {
		t.Errorf("Remediation(unknown) = %q, want empty string", got)
	}
}
