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

// Package pathinterposer builds the PATH list that sandboxed and remote builds
// use for $OUT_DIR/.path_interposer_origpath.
package pathinterposer

import (
	"path"
	"strings"
)

var (
	// vendorDirs are extra source tree directories, inserted after the
	// prebuilt tool directories.
	vendorDirs []string
	// hostDirs are extra host directories, inserted before the standard
	// system directories.
	hostDirs []string
)

// Dirs returns the PATH entries written to
// $OUT_DIR/.path_interposer_origpath for sandboxed and remote builds.
// outDir is the output directory relative to the source root.
// FIXME Remove after b/355444810 is resolved.
func Dirs(outDir string) []string {
	dirs := []string{
		"/src/prebuilts/jdk/jdk21/linux-x86/bin",
		path.Join("/src", outDir, "host/linux-x86/bin"),
		"/src/prebuilts/clang/host/linux-x86/llvm-binutils-stable",
		"/src/prebuilts/asuite/acloud/linux-x86",
		"/src/prebuilts/asuite/aidegen/linux-x86",
		"/src/prebuilts/asuite/atest/linux-x86",
		"/src/prebuilts/jdk/jdk21/linux-x86/bin",
	}
	dirs = append(dirs, vendorDirs...)
	dirs = append(dirs,
		"/src/build/soong/bin",
		"/src/build/bazel/bin",
		"/src/development/scripts",
		"/src/prebuilts/devtools/tools",
		"/src/prebuilts/misc/linux-x86/dtc",
		"/src/prebuilts/misc/linux-x86/libufdt",
		"/src/prebuilts/android-emulator/linux-x86_64",
	)
	dirs = append(dirs, hostDirs...)
	dirs = append(dirs,
		"/usr/local/sbin",
		"/usr/local/bin",
		"/usr/sbin",
		"/usr/bin",
		"/sbin",
		"/bin",
	)
	return dirs
}

// Content returns the content of $OUT_DIR/.path_interposer_origpath:
// Dirs joined with ":".
func Content(outDir string) string {
	return strings.Join(Dirs(outDir), ":")
}
