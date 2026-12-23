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

// Package cachelayout provisions and reclaims the on-disk topology of a CASFS
// cache directory.
//
// It operates on the backing store path, not on a mount point: it is used
// before any casfs mount exists, and again after one is gone. Nothing here
// requires a live casfs filesystem.
//
// # Layout
//
// <root>/
//
//	.casfs_layout            schema version marker, written last
//	blobs/   000/ .. fff/    content store, sharded by hash prefix
//	objects/ 000/ .. fff/    content store, compressed
//	aris/    000/ .. fff/    ARI content store
//	scratch/
//	  inst_<>/               per-mount instance
//	    0/ .. 255/           staging buckets, indexed by inode number
//	  .dead-<name>-<id>/     tombstoned instance, awaiting reclamation
//
// Shard directories are named with CAS_STORE_PREFIX_HEX_DIGITS lowercase hex
// digits, counting from zero. Scratch buckets are decimal, indexed by
// inum & CAS_STORE_SCRATCH_DIR_MASK.
//
// # Ownership
//
// The kernel module historically created this tree during fill_super. That
// work moves here so the kernel can validate rather than construct. Provision
// is idempotent and -EEXIST tolerant throughout, so a pre-created tree is
// indistinguishable to an unmodified module: it finds every directory and
// never calls its own mkdir path.
//
// # Lifecycle
//
// A mount allocates a scratch instance with CreateScratchInstance, whose
// O_EXCL mkdir is the allocation. An unmount either removes the instance
// directly (RemoveScratchInstance) or renames it out of the way in O(1)
// (TombstoneScratchInstance) and leaves reclamation to Sweep. Sweep is the
// correctness guarantee: instances are orphaned on routine paths, including
// when killing the serving daemon is what unmounts the filesystem, so callers
// must not rely on unmount-time cleanup having run.
//
// # Portability
//
// This package is transitional. The layout it implements is permanent and is
// specified above; this Go implementation is expected to be replaced by the
// C++ ccas library.
package cachelayout
