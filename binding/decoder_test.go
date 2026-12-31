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

package binding

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/objects/gitobjects"
)

func newEmpty(content []byte) (gitobjects.ObjectType, objects.Object, error) {
	return objects.Factory.NewEmpty(entities.ZeroHash, content)
}

func TestNewEmptyObject(t *testing.T) {
	require := require.New(t)

	ot, o, err := newEmpty([]byte("commit 0\x00"))
	require.NoError(err)
	require.Equal(gitobjects.ObjectTypeCommit, ot)
	_, ok := o.(*gitobjects.Commit)
	require.True(ok, "type check")

	ot, o, err = newEmpty([]byte("tree 0\x00"))
	require.NoError(err)
	require.Equal(gitobjects.ObjectTypeDir, ot)
	_, ok = o.(*gitobjects.Tree)
	require.True(ok, "type check")

	ot, o, err = newEmpty([]byte("env-vars 0\x00"))
	require.NoError(err)
	require.Equal(ObjectTypeEnvVars, ot)
	_, ok = o.(*EnvVars)
	require.True(ok, "type check")

	ot, o, err = newEmpty([]byte("eval-request 0\x00"))
	require.NoError(err)
	require.Equal(ObjectTypeEvalRequest, ot)
	_, ok = o.(*EvalRequest)
	require.True(ok, "type check")

	ot, o, err = newEmpty([]byte("eval-response 0\x00"))
	require.NoError(err)
	require.Equal(ObjectTypeEvalResponse, ot)
	_, ok = o.(*EvalResponse)
	require.True(ok, "type check")

	ot, o, err = newEmpty([]byte("patch 0\x00"))
	require.NoError(err)
	require.Equal(ObjectTypePatch, ot)
	_, ok = o.(*PatchObject)
	require.True(ok, "type check")

	ot, o, err = newEmpty([]byte("git-snap 0\x00"))
	require.NoError(err)
	require.Equal(ObjectTypeGitSnap, ot)
	_, ok = o.(*GitSnap)
	require.True(ok, "type check")
}

func newTestGitSnap() *GitSnap {
	return &GitSnap{
		Version:    CurrentGitSnapVersion,
		GitDir:     "{workdir}/.git",
		ObjectsDir: "{workdir}/.git/objects",
		PacksHash:  entities.NewHash("2222222222222222222222222222222222222222"),
		IndexHash:  entities.NewHash("4444444444444444444444444444444444444444"),
		GitDirHash: entities.NewHash("3333333333333333333333333333333333333333"),
		Refs: []entities.Hash{
			entities.NewHash("5555555555555555555555555555555555555555"),
			entities.NewHash("6666666666666666666666666666666666666666"),
		},
	}
}

func TestGitSnapEncodeDecodeLinks(t *testing.T) {
	require := require.New(t)

	gitSnap := newTestGitSnap()
	encoded, err := gitSnap.EncodeBytes()
	require.NoError(err)

	ot, obj, err := objects.Factory.Decode(gitSnap.Hash, encoded)
	require.NoError(err)
	require.Equal(ObjectTypeGitSnap, ot)
	decoded, ok := obj.(*GitSnap)
	require.True(ok, "type check")
	require.Equal(gitSnap.Hash, decoded.Hash)
	require.Equal(gitSnap.GitDir, decoded.GitDir)
	require.Equal(gitSnap.ObjectsDir, decoded.ObjectsDir)
	require.Equal(gitSnap.PacksHash, decoded.PacksHash)
	require.Equal(gitSnap.IndexHash, decoded.IndexHash)
	require.Equal(gitSnap.GitDirHash, decoded.GitDirHash)
	require.Equal(gitSnap.Refs, decoded.Refs)

	require.Equal([]Hash{
		gitSnap.PacksHash,
		gitSnap.GitDirHash,
		gitSnap.IndexHash,
		gitSnap.Refs[0],
		gitSnap.Refs[1],
	}, decoded.Links())
}

func TestGitSnapSameState(t *testing.T) {
	require := require.New(t)

	a := newTestGitSnap()
	b := newTestGitSnap()
	b.Refs = nil
	require.True(a.SameState(b), "refs are derived from the git-dir hash and are not compared")

	for _, mutate := range []func(*GitSnap){
		func(g *GitSnap) { g.GitDir = "other" },
		func(g *GitSnap) { g.ObjectsDir = "other" },
		func(g *GitSnap) { g.PacksHash = entities.EmptyDirHash },
		func(g *GitSnap) { g.IndexHash = entities.EmptyDirHash },
		func(g *GitSnap) { g.GitDirHash = entities.EmptyDirHash },
	} {
		c := newTestGitSnap()
		mutate(c)
		require.False(a.SameState(c))
	}
}

func TestWSSnapshotLinks(t *testing.T) {
	require := require.New(t)

	rootHash := entities.EmptyDirHash
	workDirHash1 := entities.NewHash("1111111111111111111111111111111111111111")
	gitSnapHash := entities.NewHash("7777777777777777777777777777777777777777")
	workDirHash2 := entities.NewHash("8888888888888888888888888888888888888888")
	packsHash := entities.NewHash("2222222222222222222222222222222222222222")
	gitDirHash := entities.NewHash("3333333333333333333333333333333333333333")
	indexHash := entities.NewHash("4444444444444444444444444444444444444444")
	mountDetails1 := entities.NewHash("9999999999999999999999999999999999999999")
	mountDetails2 := entities.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	now := time.Now().Truncate(time.Second)
	wsSnap := &WSSnapshot{
		Version:      CurrentWSSnapshotVersion,
		UUID:         "123e4567-e89b-12d3-a456-426614174000",
		MountDetails: mountDetails1,
		Mounts: []WSMount{
			{
				MountDetails: mountDetails1,
				Host:         "host1",
				Path:         "/mnt/ws1",
				LastChange:   now,
				LastSync:     now,
			},
			{
				MountDetails: mountDetails2,
				Host:         "host2",
				Path:         "/mnt/ws2",
				LastChange:   now.Add(-time.Hour),
				LastSync:     now.Add(-time.Hour),
			},
		},
		Snapshot: Snapshot{
			Root: rootHash,
			GitRepos: []GitRepoSnapshot{
				{
					WorkDir:     "repo1",
					WorkDirHash: workDirHash1,
					GitSnap:     gitSnapHash,
				},
				{
					// Created before GitSnap existed.
					WorkDir:     "repo2",
					WorkDirHash: workDirHash2,
					PacksHash:   packsHash,
					GitDirHash:  gitDirHash,
					IndexHash:   indexHash,
				},
			},
		},
	}
	encoded, err := wsSnap.EncodeBytes()
	require.NoError(err)
	require.Equal([]Hash{mountDetails1, mountDetails2, rootHash, workDirHash1, gitSnapHash, workDirHash2, packsHash, gitDirHash, indexHash}, wsSnap.Links())
	require.NotContains(string(encoded), "ClonedFrom")

	// ClonedFrom is included in Links() and round-trips through JSON encoding.
	parentSnapHash := entities.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	wsSnap.ClonedFrom = parentSnapHash
	encoded, err = wsSnap.EncodeBytes()
	require.NoError(err)
	require.Equal([]Hash{mountDetails1, mountDetails2, parentSnapHash, rootHash, workDirHash1, gitSnapHash, workDirHash2, packsHash, gitDirHash, indexHash}, wsSnap.Links())

	var decoded WSSnapshot
	require.NoError(decoded.Decode(wsSnap.Hash, encoded))
	require.Equal(parentSnapHash, decoded.ClonedFrom)

	active := wsSnap.ActiveMounts(now)
	require.Len(active, 1)
	require.Equal("host1", active[0].Host)
	require.Equal("host1:/mnt/ws1", active[0].HostPath())

	last, ok := MostRecentMount(active)
	require.True(ok)
	require.Equal("host1:/mnt/ws1", last.HostPath())
}

func TestMostRecentMount(t *testing.T) {
	require := require.New(t)

	_, ok := MostRecentMount(nil)
	require.False(ok)

	now := time.Now().Truncate(time.Second)
	mounts := []WSMount{
		{Host: "host1", Path: "/mnt/1", LastChange: now.Add(-10 * time.Minute), LastSync: now},
		{Host: "host2", Path: "/mnt/2", LastChange: now.Add(-5 * time.Minute), LastSync: now.Add(-5 * time.Minute)},
		{Host: "host3", Path: "/mnt/3", LastChange: now.Add(-5 * time.Minute), LastSync: now.Add(-2 * time.Minute)},
		{Host: "host4", Path: "/mnt/4", LastSync: now.Add(time.Minute)},
	}

	got, ok := MostRecentMount(mounts)
	require.True(ok)
	require.Equal("host3:/mnt/3", got.HostPath())

	// When no mount has recorded a change, fall back to the latest LastSync.
	passiveMounts := []WSMount{
		{Host: "host1", Path: "/mnt/1", LastSync: now.Add(-2 * time.Minute)},
		{Host: "host2", Path: "/mnt/2", LastSync: now},
	}
	got, ok = MostRecentMount(passiveMounts)
	require.True(ok)
	require.Equal("host2:/mnt/2", got.HostPath())
}

func TestWSMountStatusAndReasons(t *testing.T) {
	require := require.New(t)
	now := time.Now().Truncate(time.Second)

	// Legacy active mount (Status == "")
	legacyActive := WSMount{Host: "h1", Path: "/mnt/1", LastSync: now.Add(-5 * time.Minute)}
	require.True(legacyActive.IsActive(now))
	require.Equal(WSMountStatusActive, legacyActive.EffectiveStatus(now))
	require.Empty(legacyActive.EffectiveInactiveReason(now))
	require.Equal(WSMountStatusActive, legacyActive.NormalizeAt(now).Status)

	// Legacy stale mount (Status == "", LastSync > WSMountStaleTimeout ago)
	staleSync := now.Add(-(WSMountStaleTimeout + 10*time.Minute))
	legacyStale := WSMount{Host: "h2", Path: "/mnt/2", LastSync: staleSync}
	require.False(legacyStale.IsActive(now))
	require.Equal(WSMountStatusInactive, legacyStale.EffectiveStatus(now))
	require.Equal(WSMountInactiveReasonStale, legacyStale.EffectiveInactiveReason(now))
	normStale := legacyStale.NormalizeAt(now)
	require.Equal(WSMountStatusInactive, normStale.Status)
	require.Equal(WSMountInactiveReasonStale, normStale.InactiveReason)
	require.True(staleSync.Add(WSMountStaleTimeout).Equal(normStale.InactiveTime))

	// Explicitly unmounted mount (recent LastSync, but Status == inactive)
	unmountTime := now.Add(-2 * time.Minute)
	rebooted := WSMount{
		Host:           "h3",
		Path:           "/mnt/3",
		Status:         WSMountStatusInactive,
		InactiveReason: WSMountInactiveReasonReboot,
		InactiveTime:   unmountTime,
		LastSync:       now.Add(-3 * time.Minute),
	}
	require.False(rebooted.IsActive(now))
	require.Equal(WSMountStatusInactive, rebooted.EffectiveStatus(now))
	require.Equal(WSMountInactiveReasonReboot, rebooted.EffectiveInactiveReason(now))
	normReboot := rebooted.NormalizeAt(now)
	require.Equal(rebooted, normReboot)

	// Non-stale inactive mount with missing InactiveTime uses now (not LastSync + WSMountStaleTimeout).
	detachedNoTime := WSMount{
		Host:           "h4",
		Path:           "/mnt/4",
		Status:         WSMountStatusInactive,
		InactiveReason: WSMountInactiveReasonDetach,
		LastSync:       now.Add(-2 * time.Minute),
	}
	normDetached := detachedNoTime.NormalizeAt(now)
	require.Equal(WSMountStatusInactive, normDetached.Status)
	require.Equal(WSMountInactiveReasonDetach, normDetached.InactiveReason)
	require.True(now.Equal(normDetached.InactiveTime))

	// Explicitly inactive mount with recent LastSync and empty reason clamps InactiveTime to now (never future).
	inactiveRecent := WSMount{
		Host:     "h5",
		Path:     "/mnt/5",
		Status:   WSMountStatusInactive,
		LastSync: now.Add(-5 * time.Minute),
	}
	normInactiveRecent := inactiveRecent.NormalizeAt(now)
	require.Equal(WSMountStatusInactive, normInactiveRecent.Status)
	require.Equal(WSMountInactiveReasonStale, normInactiveRecent.InactiveReason)
	require.True(now.Equal(normInactiveRecent.InactiveTime))

	wsSnap := &WSSnapshot{
		Version: CurrentWSSnapshotVersion,
		Mounts:  []WSMount{legacyActive, legacyStale, rebooted},
	}
	active := wsSnap.ActiveMounts(now)
	require.Len(active, 1)
	require.Equal("h1", active[0].Host)

	inactive := wsSnap.InactiveMounts(now)
	require.Len(inactive, 2)
	require.Equal("h2", inactive[0].Host)
	require.Equal(WSMountInactiveReasonStale, inactive[0].InactiveReason)
	require.Equal("h3", inactive[1].Host)
	require.Equal(WSMountInactiveReasonReboot, inactive[1].InactiveReason)

	// JSON round-trip preserves Status, InactiveReason, InactiveTime and omits them on active mounts.
	encoded, err := ObjectJSONEncodeBytes(wsSnap, ObjectTypeWSSnapshot)
	require.NoError(err)
	var decoded WSSnapshot
	require.NoError(decoded.Decode(wsSnap.Hash, encoded))
	require.Equal(WSMountStatusInactive, decoded.Mounts[2].Status)
	require.Equal(WSMountInactiveReasonReboot, decoded.Mounts[2].InactiveReason)
	require.True(unmountTime.Equal(decoded.Mounts[2].InactiveTime))

	// Validation helpers.
	for _, r := range WSMountUnmountReasons {
		reason := WSMountInactiveReason(r)
		require.True(reason.IsValid())
		require.True(reason.IsValidUnmountReason())
	}
	for _, reason := range []WSMountInactiveReason{WSMountInactiveReasonDetach, WSMountInactiveReasonStale, WSMountInactiveReasonShutdown} {
		require.True(reason.IsValid())
		require.False(reason.IsValidUnmountReason())
	}
	require.False(WSMountInactiveReason("invalid").IsValid())
	require.False(WSMountInactiveReason("invalid").IsValidUnmountReason())
}

func TestGitRepoSnapshotResolveGitSnap(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()

	stored := newTestGitSnap()
	encoded, err := stored.EncodeBytes()
	require.NoError(err)
	store := newFakeDigestStore()
	store.objects[stored.Hash] = encoded

	got, err := GitRepoSnapshot{WorkDir: "repo1", GitSnap: stored.Hash}.ResolveGitSnap(ctx, store)
	require.NoError(err)
	require.Equal(stored.Hash, got.Hash)
	require.Equal(stored.GitDirHash, got.GitDirHash)
	require.Equal(stored.Refs, got.Refs)

	_, err = GitRepoSnapshot{WorkDir: "repo1", GitSnap: entities.EmptyDirHash}.ResolveGitSnap(ctx, store)
	require.Error(err)

	// Snapshots created before GitSnap existed are converted without the store.
	legacy := GitRepoSnapshot{
		WorkDir:    "repo1",
		GitDir:     stored.GitDir,
		ObjectsDir: stored.ObjectsDir,
		PacksHash:  stored.PacksHash,
		GitDirHash: stored.GitDirHash,
		IndexHash:  stored.IndexHash,
	}
	got, err = legacy.ResolveGitSnap(ctx, nil)
	require.NoError(err)
	require.True(got.Hash.IsZero())
	require.True(stored.SameState(got))
	require.Empty(got.Refs)

	// A missing repo (zero value) resolves to an empty GitSnap.
	got, err = GitRepoSnapshot{}.ResolveGitSnap(ctx, nil)
	require.NoError(err)
	require.True(got.GitDirHash.IsZero())
}

func TestGitRepoSnapshotJSON(t *testing.T) {
	require := require.New(t)

	gitSnapHash := entities.NewHash("7777777777777777777777777777777777777777")
	b, err := json.Marshal(GitRepoSnapshot{
		WorkDir:     "repo1",
		WorkDirHash: entities.NewHash("1111111111111111111111111111111111111111"),
		GitSnap:     gitSnapHash,
	})
	require.NoError(err)
	require.JSONEq(`{"WorkDir":"repo1","WorkDirHash":"1111111111111111111111111111111111111111","GitSnap":"7777777777777777777777777777777777777777"}`, string(b))

	// Snapshots created before GitSnap existed still decode.
	var legacy GitRepoSnapshot
	require.NoError(json.Unmarshal([]byte(`{"WorkDir":"repo1","GitDir":"{workdir}/.git","ObjectsDir":"{workdir}/.git/objects","WorkDirHash":"1111111111111111111111111111111111111111","PacksHash":"2222222222222222222222222222222222222222","GitDirHash":"3333333333333333333333333333333333333333","IndexHash":"4444444444444444444444444444444444444444"}`), &legacy))
	require.True(legacy.GitSnap.IsZero())
	require.Equal("{workdir}/.git", legacy.GitDir)
	require.Equal(entities.NewHash("3333333333333333333333333333333333333333"), legacy.GitDirHash)
}

func TestSnapshotV1V2(t *testing.T) {
	require := require.New(t)

	require.True((&WSSnapshot{Version: WSSnapshotVersionV1}).IsV1())
	require.False((&WSSnapshot{Version: CurrentWSSnapshotVersion}).IsV1())
	require.False((&WSSnapshot{}).IsV1())

	gitSnap := newTestGitSnap()
	require.NoError(gitSnap.Encode())
	workDirHash := entities.NewHash("1111111111111111111111111111111111111111")
	v2Repo := GitRepoSnapshot{WorkDir: "repo1", WorkDirHash: workDirHash, GitSnap: gitSnap.Hash}
	v1Repo := GitRepoSnapshot{
		WorkDir:     "repo1",
		WorkDirHash: workDirHash,
		GitDir:      gitSnap.GitDir,
		ObjectsDir:  gitSnap.ObjectsDir,
		PacksHash:   gitSnap.PacksHash,
		GitDirHash:  gitSnap.GitDirHash,
		IndexHash:   gitSnap.IndexHash,
	}
	snap := func(r GitRepoSnapshot) Snapshot {
		return Snapshot{Root: entities.EmptyDirHash, GitRepos: []GitRepoSnapshot{r}}
	}

	// v1 and v2 snapshots of the same state are always different, so that a
	// v1 snapshot gets rewritten in v2.
	require.False(snap(v1Repo).Equals(snap(v2Repo)))
	require.False(snap(v2Repo).Equals(snap(v1Repo)))
	require.True(snap(v1Repo).Equals(snap(v1Repo)))
	require.True(snap(v2Repo).Equals(snap(v2Repo)))
}

func TestDecodeObject_EmptyDir(t *testing.T) {
	require := require.New(t)

	ot, o, err := objects.Factory.Decode(entities.EmptyDirHash, entities.EmptyDirContent)
	require.NoError(err)
	require.Equal(gitobjects.ObjectTypeDir, ot)
	tree, ok := o.(*gitobjects.Tree)
	require.True(ok, "type check")

	require.Empty(tree.GitTree().Entries)
}

// TestOldEvalReqDecode ensures that the old 0.8.1 format of eval requests can be decoded by the server once
// 0.9.0 is introduced that deprecates the `Inputs` field. This test can be deleted when the `Inputs` field is deleted.
func TestOldEvalReqDecode(t *testing.T) {
	require := require.New(t)
	req := &EvalRequest{
		Version: "0.8.1",
		// if Inputs is deleted, delete this test also
		Inputs: map[string]entities.Hash{
			"fakepath": entities.EmptyFileHash,
		},
	}
	encoded, err := req.EncodeBytes()
	require.NoError(err)

	ty, obj, err := objects.Factory.Decode(req.Hash, encoded)
	require.NoError(err)
	require.Equal(ObjectTypeEvalRequest, ty)
	_, ok := obj.(*EvalRequest)
	require.True(ok)
}
