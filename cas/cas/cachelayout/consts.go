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

package cachelayout

// Constants mirrored from the casfs kernel module. These form a contract with
// cache.c and casfs.h: if the kernel changes, this file must change with it,
// and LayoutSchema must be bumped
const (
	StorePrefixHexDigits = 3

	StorePrefixCount = 4096

	ScratchDirMask = 255
)

// Directory names, mirroring CAS_*_DIR in cache.c.
const (
	BlobsDir   = "blobs"
	ObjectsDir = "objects"
	ArisDir    = "aris"
	ScratchDir = "scratch"
)

// storeDirs are the content-addressed stores, each sharded by hash prefix.
var storeDirs = [...]string{BlobsDir, ObjectsDir, ArisDir}

const (
	// LayoutSchema is the version recorded in the marker file. Bump whenever
	// the topology changes in a way an older provisioner would get wrong.
	LayoutSchema = 1

	// MarkerName is written last, so a crashed provision is never mistaken
	// for a complete one.
	MarkerName = ".casfs_layout"

	// ScratchInstancePrefix is the per-mount instance naming
	ScratchInstancePrefix = "inst_"

	// DeadPrefix marks a tombstoned scratch instance. The prefix is itself
	// the liveness signal: anything carrying it is unreferenced by definition
	// and safe to remove without consulting the mount table.
	DeadPrefix = ".dead-"
)

// dirMode is the mode for every directory in the layout. The kernel force-sets
// 0755 via notify_change after mkdir; we set it explicitly for the same reason,
// bypassing the caller's umask.
const dirMode = 0o755
