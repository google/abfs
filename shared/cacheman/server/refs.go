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

package server

import (
	"github.com/google/abfs/shared/entities"
)

type PendingRef struct {
	Server  string
	Project string
	Ref     string
	Current entities.Hash
	Desired entities.Hash
}

// Note: The persistent ref store does not replace the remote store. It is a
// temporary outbox holding un-synced writes that will re-push after crash
// or network interruption. Unless the local ref store can service the
// entire getRefs call, we still treat it as an error.
type RefsStore interface {
	// Open must be called on any store prior to use.
	Open() error

	// Put appends chained pending ref exchanges.
	Put(server, project string, refs []entities.RefXchg) error

	// Get retrieves the latest desired ref hashes from the local persistent store.
	Get(server, project string, refs []string) ([]entities.Hash, []bool, error)

	// Delete removes completed pending ref exchanges once confirmed synced to remote.
	Delete(server, project string, refs []entities.RefXchg) error

	// Discard removes permanently failed pending ref exchanges (and any downstream
	// updates chained on top of them) while preserving earlier still-in-flight updates.
	Discard(server, project string, refs []entities.RefXchg) error

	// AllPending returns all pending ref exchanges in order across all servers/projects.
	AllPending() ([]PendingRef, error)

	// CoalescePending collapses any multi-step chains (e.g. A->B, B->C => A->C)
	// in place and returns the resulting pending ref exchanges for startup replay.
	CoalescePending() ([]PendingRef, error)

	// Search returns matching local refs for a prefix.
	Search(server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error)

	// Close closes the store.
	Close() error
}

type Refs struct {
	refsStore RefsStore
}

func NewRefs(refsStore RefsStore) (*Refs, error) {
	refs := &Refs{
		refsStore: refsStore,
	}
	if err := refs.refsStore.Open(); err != nil {
		return nil, err
	}
	return refs, nil
}

func (r *Refs) Put(server, project string, refs []entities.RefXchg) error {
	return r.refsStore.Put(server, project, refs)
}

func (r *Refs) Get(server, project string, refs []string) ([]entities.Hash, []bool, error) {
	return r.refsStore.Get(server, project, refs)
}

func (r *Refs) Delete(server, project string, refs []entities.RefXchg) error {
	return r.refsStore.Delete(server, project, refs)
}

func (r *Refs) Discard(server, project string, refs []entities.RefXchg) error {
	return r.refsStore.Discard(server, project, refs)
}

func (r *Refs) AllPending() ([]PendingRef, error) {
	return r.refsStore.AllPending()
}

func (r *Refs) CoalescePending() ([]PendingRef, error) {
	return r.refsStore.CoalescePending()
}

func (r *Refs) Search(server, project, refPrefix string, limit int) ([]entities.ProjectRefHash, error) {
	return r.refsStore.Search(server, project, refPrefix, limit)
}

func (r *Refs) Close() error {
	return r.refsStore.Close()
}
