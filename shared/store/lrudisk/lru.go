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

package lrudisk

import (
	"fmt"
	"math"

	"github.com/google/abfs/shared/entities"
)

const noSlot int32 = -1

// lruSlot is a pointer-free intrusive doubly-linked list node stored in a flat
// slice so even millions of cached entries incur negligible GC scan overhead.
type lruSlot struct {
	key    entities.Hash
	metaID uint16
	inUse  bool
	_      byte
	prev   int32 // toward MRU head (noSlot at head)
	next   int32 // toward LRU tail (noSlot at tail)
	size   int64
	gen    uint64
}

type snapEntry struct {
	key    entities.Hash
	size   int64
	metaID uint16
}

// lruIndex tracks cached objects in LRU order along with their total volume in bytes.
// Callers must hold the owning Store's mutex.
type lruIndex struct {
	index       map[entities.Hash]int32
	slots       []lruSlot
	head        int32 // most-recently-used
	tail        int32 // least-recently-used
	freeHead    int32 // singly-linked free list via slot.next
	totalBytes  int64
	nextGen     uint64
	metaToID    map[string]uint16
	metaStrings []string
}

func newLRUIndex() *lruIndex {
	return &lruIndex{
		index:       make(map[entities.Hash]int32),
		head:        noSlot,
		tail:        noSlot,
		freeHead:    noSlot,
		metaToID:    map[string]uint16{"": 0},
		metaStrings: []string{""},
	}
}

func (l *lruIndex) reset() {
	l.index = make(map[entities.Hash]int32)
	l.slots = nil
	l.head = noSlot
	l.tail = noSlot
	l.freeHead = noSlot
	l.totalBytes = 0
	l.metaToID = map[string]uint16{"": 0}
	l.metaStrings = []string{""}
}

func (l *lruIndex) reserve(n int) {
	if n <= 0 {
		return
	}
	if len(l.index) == 0 {
		l.index = make(map[entities.Hash]int32, n)
	}
	if cap(l.slots) < n {
		grown := make([]lruSlot, len(l.slots), n)
		copy(grown, l.slots)
		l.slots = grown
	}
}

func (l *lruIndex) internMeta(meta string) (uint16, error) {
	if id, ok := l.metaToID[meta]; ok {
		return id, nil
	}
	if len(l.metaStrings) >= math.MaxUint16 {
		return 0, fmt.Errorf("lrudisk: too many distinct metadata values")
	}
	id := uint16(len(l.metaStrings))
	l.metaStrings = append(l.metaStrings, meta)
	l.metaToID[meta] = id
	return id, nil
}

func (l *lruIndex) registerMeta(id uint16, meta string) {
	idx := int(id)
	if idx >= len(l.metaStrings) {
		grown := make([]string, idx+1)
		copy(grown, l.metaStrings)
		l.metaStrings = grown
	}
	l.metaStrings[idx] = meta
	l.metaToID[meta] = id
}

func (l *lruIndex) metaString(id uint16) string {
	idx := int(id)
	if idx < 0 || idx >= len(l.metaStrings) {
		return ""
	}
	return l.metaStrings[idx]
}

func (l *lruIndex) len() int64 {
	return int64(len(l.index))
}

func (l *lruIndex) has(key entities.Hash) bool {
	_, ok := l.index[key]
	return ok
}

func (l *lruIndex) allocSlot() int32 {
	if l.freeHead != noSlot {
		idx := l.freeHead
		l.freeHead = l.slots[idx].next
		return idx
	}
	idx := int32(len(l.slots))
	l.slots = append(l.slots, lruSlot{})
	return idx
}

func (l *lruIndex) freeSlot(idx int32) {
	l.slots[idx] = lruSlot{next: l.freeHead}
	l.freeHead = idx
}

func (l *lruIndex) linkHead(idx int32) {
	l.slots[idx].prev = noSlot
	l.slots[idx].next = l.head
	if l.head != noSlot {
		l.slots[l.head].prev = idx
	} else {
		l.tail = idx
	}
	l.head = idx
}

func (l *lruIndex) unlink(idx int32) {
	p := l.slots[idx].prev
	n := l.slots[idx].next
	if p != noSlot {
		l.slots[p].next = n
	} else {
		l.head = n
	}
	if n != noSlot {
		l.slots[n].prev = p
	} else {
		l.tail = p
	}
	l.slots[idx].prev = noSlot
	l.slots[idx].next = noSlot
}

func (l *lruIndex) moveToHead(idx int32) bool {
	if l.head == idx {
		return false
	}
	l.unlink(idx)
	l.linkHead(idx)
	return true
}

func (l *lruIndex) put(key entities.Hash, size int64, metaID uint16) (gen uint64, replaced bool) {
	if idx, ok := l.index[key]; ok {
		l.totalBytes += size - l.slots[idx].size
		l.slots[idx].size = size
		l.slots[idx].metaID = metaID
		l.nextGen++
		l.slots[idx].gen = l.nextGen
		l.moveToHead(idx)
		return l.slots[idx].gen, true
	}

	idx := l.allocSlot()
	l.nextGen++
	l.slots[idx] = lruSlot{
		key:    key,
		metaID: metaID,
		inUse:  true,
		prev:   noSlot,
		next:   noSlot,
		size:   size,
		gen:    l.nextGen,
	}
	l.linkHead(idx)
	l.index[key] = idx
	l.totalBytes += size
	return l.slots[idx].gen, false
}

func (l *lruIndex) touch(key entities.Hash) (meta string, size int64, gen uint64, moved bool, ok bool) {
	idx, exists := l.index[key]
	if !exists {
		return "", 0, 0, false, false
	}
	moved = l.moveToHead(idx)
	s := l.slots[idx]
	return l.metaString(s.metaID), s.size, s.gen, moved, true
}

func (l *lruIndex) removeSlot(idx int32) int64 {
	s := l.slots[idx]
	delete(l.index, s.key)
	l.unlink(idx)
	l.totalBytes -= s.size
	l.freeSlot(idx)
	return s.size
}

func (l *lruIndex) remove(key entities.Hash) (int64, bool) {
	idx, ok := l.index[key]
	if !ok {
		return 0, false
	}
	return l.removeSlot(idx), true
}

func (l *lruIndex) removeIfGen(key entities.Hash, gen uint64) (int64, bool) {
	idx, ok := l.index[key]
	if !ok || l.slots[idx].gen != gen {
		return 0, false
	}
	return l.removeSlot(idx), true
}

func (l *lruIndex) peekTail() (key entities.Hash, size int64, gen uint64, ok bool) {
	if l.tail == noSlot {
		return entities.Hash{}, 0, 0, false
	}
	s := l.slots[l.tail]
	return s.key, s.size, s.gen, true
}

// removeTailIfGen removes the current tail entry only if it matches key and gen.
func (l *lruIndex) removeTailIfGen(key entities.Hash, gen uint64) (int64, bool) {
	if l.tail == noSlot {
		return 0, false
	}
	s := l.slots[l.tail]
	if s.key != key || s.gen != gen {
		return 0, false
	}
	return l.removeSlot(l.tail), true
}

// snapshotLRUtoMRU copies all entries ordered from least-recently-used to
// most-recently-used along with a copy of the metadata string table.
func (l *lruIndex) snapshotLRUtoMRU() ([]snapEntry, []string) {
	metas := make([]string, len(l.metaStrings))
	copy(metas, l.metaStrings)

	entries := make([]snapEntry, 0, len(l.index))
	for idx := l.tail; idx != noSlot; idx = l.slots[idx].prev {
		s := l.slots[idx]
		entries = append(entries, snapEntry{
			key:    s.key,
			size:   s.size,
			metaID: s.metaID,
		})
	}
	return entries, metas
}
