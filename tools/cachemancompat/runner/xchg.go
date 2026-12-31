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
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/store"
)

func init() {
	scenarios["xchg-refs"] = xchgRefs
}

// xchgRefs checks the compare-and-swap ref updates, including that a stale current hash is
// rejected with a typed *entities.ErrRefMismatch (409), which callers rely on to retry.
func xchgRefs(ctx context.Context, cacheDir string) error {
	cl := cachemanclient.NewClient(cacheDir, time.Minute)
	defer func() { _ = cl.Close() }()
	st, err := store.NewCASStore(cacheDir, false, time.Minute)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	h1, err := putObject(ctx, st)
	if err != nil {
		return err
	}
	h2, err := putObject(ctx, st)
	if err != nil {
		return err
	}
	if err := cl.WaitFor(time.Minute, 1.0, []entities.Hash{h1, h2}); err != nil {
		return fmt.Errorf("WaitFor upload: %w", err)
	}
	srv, prj := entities.ABFSMetaServer, entities.ABFSMetaProject
	a, b := "refs/abfs/compat/xchg-a", "refs/abfs/compat/xchg-b"
	if err := cl.XchgRef(ctx, srv, prj, a, h1, entities.ZeroHash, true); err != nil {
		return fmt.Errorf("XchgRef create: %w", err)
	}
	if err := wantRefMismatch(cl.XchgRef(ctx, srv, prj, a, h2, entities.ZeroHash, true), a, h1); err != nil {
		return fmt.Errorf("XchgRef with a stale current hash: %w", err)
	}
	// One stale entry rejects the whole batch.
	err = cl.XchgRefs(ctx, srv, prj, []entities.RefXchg{
		{Ref: b, Current: entities.ZeroHash, Desired: h1},
		{Ref: a, Current: entities.ZeroHash, Desired: h2},
	}, true)
	if err := wantRefMismatch(err, a, h1); err != nil {
		return fmt.Errorf("XchgRefs with a stale current hash: %w", err)
	}
	if err := wantRefs(ctx, cl, []string{a, b}, []entities.Hash{h1, entities.ZeroHash}); err != nil {
		return fmt.Errorf("after the rejected XchgRefs: %w", err)
	}
	if err := cl.XchgRefs(ctx, srv, prj, []entities.RefXchg{
		{Ref: a, Current: h1, Desired: h2},
		{Ref: b, Current: entities.ZeroHash, Desired: h1},
	}, true); err != nil {
		return fmt.Errorf("XchgRefs: %w", err)
	}
	return wantRefs(ctx, cl, []string{a, b}, []entities.Hash{h2, h1})
}

func wantRefMismatch(err error, ref string, actual entities.Hash) error {
	var mismatch *entities.ErrRefMismatch
	if !errors.As(err, &mismatch) {
		return fmt.Errorf("got error %v, want an *entities.ErrRefMismatch", err)
	}
	if mismatch.Ref != ref || mismatch.Actual != actual {
		return fmt.Errorf("got mismatch on %q (actual %s), want %q (actual %s)", mismatch.Ref, mismatch.Actual, ref, actual)
	}
	return nil
}

func wantRefs(ctx context.Context, cl *cachemanclient.Client, refs []string, want []entities.Hash) error {
	got, err := cl.GetRefs(ctx, entities.ABFSMetaServer, entities.ABFSMetaProject, refs)
	if err != nil {
		return fmt.Errorf("GetRefs: %w", err)
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("GetRefs(%v) = %v, want %v", refs, got, want)
	}
	return nil
}
