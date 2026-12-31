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

# This script returns the ABFS version with a priority system:
# 1. If the VERSION environment variable is set, that is used.
# 2. If 'git describe' returns a version >= the release version, use that.
# 3. Otherwise the release version is used.
#
# The release version comes from debian/changelog, or from the top-level
# VERSION file when debian/ is not present (e.g. in the open source export).

set -e

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# From ENV variable.
if [[ -n "$VERSION" ]]; then
  echo -n "$VERSION"
  exit 0
fi

# Release version, from debian/changelog or the VERSION file.
RELEASE_VERSION=""
if [[ -f "$ROOT/debian/changelog" ]]; then
  if command -v dpkg-parsechangelog >/dev/null 2>&1; then
    RELEASE_VERSION=$(dpkg-parsechangelog -l "$ROOT/debian/changelog" -S Version)
  else
    RELEASE_VERSION=$(head -n 1 "$ROOT/debian/changelog" | awk '{print $2}' | sed 's/[()]//g')
  fi
elif [[ -f "$ROOT/VERSION" ]]; then
  RELEASE_VERSION=$(tr -d '[:space:]' < "$ROOT/VERSION")
fi

# version_ge A B: true if version A >= version B. Uses dpkg when available,
# otherwise GNU sort -V, which orders '~' pre-releases the same way.
version_ge() {
  if command -v dpkg >/dev/null 2>&1; then
    dpkg --compare-versions "$1" ge "$2"
  else
    [[ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -n 1)" == "$1" ]]
  fi
}

# From Git. Only if this directory is itself a git checkout, so a source
# tarball unpacked inside another repository doesn't pick up its tags.
GIT_VERSION=""
if [[ -e "$ROOT/.git" ]]; then
  GIT_VERSION=$(git -C "$ROOT" describe HEAD 2> /dev/null || true)
fi
if [[ -n "$GIT_VERSION" ]]; then
  if [[ ! "$GIT_VERSION" =~ v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
    echo "Error: $GIT_VERSION does not follow semantic versioning with a leading 'v'" >&2
    exit 1
  fi

  GIT_VERSION=$(echo "${GIT_VERSION}" | sed 's/^v//' | sed -E 's/^([0-9]+\.[0-9]+\.[0-9]+)[-_]((rc|alpha|beta|pre|dev)[0-9.]*)/\1~\2/' | sed -E 's/-([0-9]+)-g([0-9a-f]+)$/+git\1.g\2/')
  if ! git -C "$ROOT" diff --quiet -- ':!debian/control' ':!debian/changelog' ':!debian/rules'; then
    if [[ "$GIT_VERSION" == *"+git"* ]]; then
      GIT_VERSION="${GIT_VERSION}.dirty"
    else
      GIT_VERSION="${GIT_VERSION}+dirty"
    fi
  fi

  # Use GIT_VERSION unless the release version has already been bumped past it.
  if [[ -z "$RELEASE_VERSION" ]] || version_ge "$GIT_VERSION" "$RELEASE_VERSION"; then
    echo -n "$GIT_VERSION"
    exit 0
  fi
fi

echo -n "$RELEASE_VERSION"
