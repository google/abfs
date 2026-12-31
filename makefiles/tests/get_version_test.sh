#!/bin/bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Tests makefiles/get_version.sh. Each case builds a throwaway tree in a
# temporary directory, so this needs no root, no ABFS mount and no network.

set -euo pipefail

SRC="$(realpath "$(dirname "$0")/../get_version.sh")"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com
export GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
unset VERSION

# A PATH without dpkg, as on non-Debian distributions.
NODPKG="$WORK/nodpkg-bin"
mkdir "$NODPKG"
for tool in bash git sort tail tr awk sed head printf dirname cat pwd; do
  ln -s "$(command -v "$tool")" "$NODPKG/$tool"
done

failures=0
n=0

# tree DIR [VERSION]: a minimal source tree with get_version.sh and,
# optionally, a VERSION file.
tree() {
  mkdir -p "$1/makefiles"
  cp "$SRC" "$1/makefiles/get_version.sh"
  if [[ -n "${2:-}" ]]; then
    echo "$2" > "$1/VERSION"
  fi
}

changelog() { # changelog DIR VERSION
  mkdir -p "$1/debian"
  printf 'abfs (%s) unstable; urgency=medium\n\n  * Test.\n\n -- t <t@example.com>  Thu, 01 Jan 2026 00:00:00 +0000\n' \
    "$2" > "$1/debian/changelog"
}

git_init() { # git_init DIR: commit everything in DIR
  git -C "$1" init -q
  git -C "$1" add -A
  git -C "$1" commit -q -m initial
}

tag() { # tag DIR TAG: annotated tag plus one more commit on top
  git -C "$1" tag -a "$2" -m "$2"
  git -C "$1" commit -q --allow-empty -m next
}

# expect NAME WANT DIR [nodpkg]: WANT is a bash regex anchored at both ends.
expect() {
  local name=$1 want=$2 dir=$3 path=$PATH got
  [[ "${4:-}" == nodpkg ]] && path=$NODPKG
  got=$(cd "$dir" && PATH=$path bash makefiles/get_version.sh 2>&1) || true
  n=$((n + 1))
  if [[ "$got" =~ ^${want}$ ]]; then
    echo "PASS: $name ($got)"
  else
    echo "FAIL: $name: got '$got', want '$want'"
    failures=$((failures + 1))
  fi
}

# VERSION overrides everything.
tree "$WORK/env" 0.2.0
got=$(cd "$WORK/env" && VERSION=9.9.9 bash makefiles/get_version.sh)
n=$((n + 1))
if [[ "$got" == 9.9.9 ]]; then echo "PASS: VERSION override"; else
  echo "FAIL: VERSION override: got '$got'"; failures=$((failures + 1)); fi

# Source tarball: no .git, no debian/.
tree "$WORK/tarball" 0.2.0
expect "tarball uses VERSION" '0\.2\.0' "$WORK/tarball"
expect "tarball uses VERSION without dpkg" '0\.2\.0' "$WORK/tarball" nodpkg
tree "$WORK/empty"
expect "no VERSION, no tag, no debian/ prints nothing" '' "$WORK/empty"

# Git checkout without tags (e.g. a shallow clone).
tree "$WORK/notag" 0.2.0
git_init "$WORK/notag"
expect "git without tags uses VERSION" '0\.2\.0' "$WORK/notag"

# A tag older than VERSION must not win.
tree "$WORK/git" 0.2.0
git_init "$WORK/git"
tag "$WORK/git" v0.1.23-oss
expect "stale tag loses to VERSION" '0\.2\.0' "$WORK/git"
expect "stale tag loses to VERSION without dpkg" '0\.2\.0' "$WORK/git" nodpkg

# A current tag wins, with the commit count and hash appended.
tag "$WORK/git" v0.2.0
expect "current tag plus one commit" '0\.2\.0\+git1\.g[0-9a-f]+' "$WORK/git"
expect "current tag plus one commit without dpkg" '0\.2\.0\+git1\.g[0-9a-f]+' "$WORK/git" nodpkg

# Pre-release tags map to Debian '~' versions and sort above the release.
git -C "$WORK/git" tag -a v0.2.1-rc1 -m rc
expect "rc tag" '0\.2\.1~rc1' "$WORK/git"
expect "rc tag without dpkg" '0\.2\.1~rc1' "$WORK/git" nodpkg

# Uncommitted changes are marked dirty.
echo change >> "$WORK/git/VERSION"
expect "dirty tree" '0\.2\.1~rc1\+dirty' "$WORK/git"
git -C "$WORK/git" checkout -q -- VERSION

# Works when run from another directory.
got=$(cd "$WORK/git/makefiles" && bash ./get_version.sh)
n=$((n + 1))
if [[ "$got" == 0.2.1~rc1 ]]; then echo "PASS: run from makefiles/"; else
  echo "FAIL: run from makefiles/: got '$got'"; failures=$((failures + 1)); fi

# debian/changelog takes precedence over VERSION and over older tags.
tree "$WORK/deb" 0.2.0
changelog "$WORK/deb" 0.3.0
git_init "$WORK/deb"
tag "$WORK/deb" v0.2.0
expect "changelog newer than tag wins" '0\.3\.0' "$WORK/deb"
expect "changelog newer than tag wins without dpkg" '0\.3\.0' "$WORK/deb" nodpkg

# A tarball unpacked inside another repository ignores that repository's tags.
git init -q "$WORK/parent"
git -C "$WORK/parent" commit -q --allow-empty -m parent
git -C "$WORK/parent" tag -a v9.9.9 -m parent
tree "$WORK/parent/abfs" 0.2.0
expect "tarball inside another repo uses VERSION" '0\.2\.0' "$WORK/parent/abfs"

echo "$((n - failures))/$n passed"
[[ $failures -eq 0 ]]
