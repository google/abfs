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

	goversion "github.com/hashicorp/go-version"
)

// Direction is the mixed-version pairing that a change breaks.
type Direction string

const (
	// NewClientOldCacheman is a client built from HEAD talking to a cacheman from the base
	// release (e.g. right after a package upgrade, before cacheman restarts).
	NewClientOldCacheman Direction = "new-client->old-cacheman"
	// OldClientNewCacheman is a client (daemon, ninjago, CLI) from the base release talking
	// to a cacheman built from HEAD (e.g. cacheman restarted while old mounts are active).
	OldClientNewCacheman Direction = "old-client->new-cacheman"
)

// headSelf labels the pairing of HEAD's client with HEAD's own cacheman, which must never
// be refused (see SelfRemediation).
const headSelf = "head-client->head-cacheman"

// Gates records, per direction, whether HEAD's version constants already make the
// mixed-version pairing fail the interface-version check.
type Gates map[Direction]bool

// ComputeGates evaluates the version check that doctor.checkCachemanCompatibility of a
// client runs against a cacheman (see refuses) for both directions.
func ComputeGates(base, head Versions) (Gates, error) {
	a, err := refuses(head, base)
	if err != nil {
		return nil, err
	}
	b, err := refuses(base, head)
	if err != nil {
		return nil, err
	}
	return Gates{NewClientOldCacheman: a, OldClientNewCacheman: b}, nil
}

// refuses reports whether a client refuses a cacheman: when the cacheman's
// CachemanABFSImplementedVersion is older than the client's ABFSCachemanRequiredVersion,
// or when the client's ABFSCachemanImplementedVersion is older than the cacheman's
// CachemanABFSRequiredVersion.
func refuses(client, cacheman Versions) (bool, error) {
	a, err := newer(client.ABFSCachemanRequiredVersion, cacheman.CachemanABFSImplementedVersion)
	if err != nil || a {
		return a, err
	}
	return newer(cacheman.CachemanABFSRequiredVersion, client.ABFSCachemanImplementedVersion)
}

func newer(a, b string) (bool, error) {
	va, err := goversion.NewVersion(a)
	if err != nil {
		return false, err
	}
	vb, err := goversion.NewVersion(b)
	if err != nil {
		return false, err
	}
	return va.GreaterThan(vb), nil
}

// SelfRemediation explains how to fix HEAD constants that make HEAD's own client refuse
// HEAD's own cacheman (e.g. a required version bumped without the implemented one).
func SelfRemediation(head Versions) string {
	return fmt.Sprintf(
		"HEAD's client refuses HEAD's own cacheman, so after the upgrade every command that runs the interface-version check (mount, remount, unmount, ws mount) would refuse to run.\n"+
			"      Gate rule: CachemanABFSImplementedVersion (%q) must be >= ABFSCachemanRequiredVersion (%q), and ABFSCachemanImplementedVersion (%q) must be >= CachemanABFSRequiredVersion (%q).\n"+
			"      In %s, bump each implemented version together with the required version it is checked against.",
		head.CachemanABFSImplementedVersion, head.ABFSCachemanRequiredVersion,
		head.ABFSCachemanImplementedVersion, head.CachemanABFSRequiredVersion, versionFile,
	)
}

// Remediation explains how to fix an unprotected breaking direction.
func Remediation(d Direction, base, head Versions) string {
	switch d {
	case NewClientOldCacheman:
		baseImp := base.CachemanABFSImplementedVersion
		next := nextMinor(baseImp, head.CachemanABFSImplementedVersion)
		return fmt.Sprintf(
			"An upgraded ABFS client talking to a still-running base cacheman (CachemanABFSImplementedVersion = %q) would fail at runtime.\n"+
				"      Gate rule: HEAD ABFSCachemanRequiredVersion (currently %q) must be > base CachemanABFSImplementedVersion (%q) so new clients reject old cacheman with \"Please update or restart Cacheman.\"\n"+
				"      In %s, bump both constants to %q:\n"+
				"        CachemanABFSImplementedVersion = %q\n"+
				"        ABFSCachemanRequiredVersion = %q",
			baseImp, head.ABFSCachemanRequiredVersion, baseImp, versionFile, next, next, next,
		)
	case OldClientNewCacheman:
		baseImp := base.ABFSCachemanImplementedVersion
		next := nextMinor(baseImp, head.ABFSCachemanImplementedVersion)
		return fmt.Sprintf(
			"A base ABFS client (ABFSCachemanImplementedVersion = %q) talking to an upgraded HEAD cacheman would fail at runtime.\n"+
				"      Gate rule: HEAD CachemanABFSRequiredVersion (currently %q) must be > base ABFSCachemanImplementedVersion (%q) so the base client's interface-version check (`abfs doctor`, doctor.PreflightCheck) refuses the new cacheman with \"Please upgrade your ABFS client.\"\n"+
				"      In %s, bump both constants to %q:\n"+
				"        ABFSCachemanImplementedVersion = %q\n"+
				"        CachemanABFSRequiredVersion = %q",
			baseImp, head.CachemanABFSRequiredVersion, baseImp, versionFile, next, next, next,
		)
	}
	return ""
}

// nextMinor returns the next minor version above both inputs, which parseProbe has
// already validated.
func nextMinor(a, b string) string {
	va := goversion.Must(goversion.NewVersion(a))
	vb := goversion.Must(goversion.NewVersion(b))
	if vb.GreaterThan(va) {
		va = vb
	}
	seg := va.Segments()
	return fmt.Sprintf("%d.%d.0", seg[0], seg[1]+1)
}
