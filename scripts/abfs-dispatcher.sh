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

# ABFS Dispatcher
# Resolves the active version of ABFS and dispatches execution to the corresponding
# versioned binary in <LIB_PARENT_DIR>/abfs-<version>/bin/.
#
# Build-Time Substitution (stamped during `make` / `dpkg-buildpackage`):
#   LIB_PARENT_DIR     - Default parent directory containing abfs-<version>/bin/
#                        (/usr/lib for Debian packages, $GOBIN for local `make`).
#
# Runtime Environment Variables:
#   ABFS_VERSION       - Overrides the active version (e.g. "0.1", "0.2"), taking
#                        precedence over /etc/abfs/default_version.
#   ABFS_LIB_DIR       - Overrides LIB_PARENT_DIR at runtime.
#   ABFS_QUIET_UPGRADE - If non-empty, suppresses the stderr notice when a newer
#                        staged ABFS version is installed.

set -e

# Use build/debian substitution
LIB_PARENT_DIR="#LIB_PARENT_DIR#"

if [[ -n "${ABFS_LIB_DIR:-}" ]]; then
  LIB_PARENT_DIR="${ABFS_LIB_DIR}"
elif [[ -z "$LIB_PARENT_DIR" || "$LIB_PARENT_DIR" == "#""LIB_PARENT_DIR#" ]]; then
  LIB_PARENT_DIR="/usr/lib"
elif ! compgen -G "${LIB_PARENT_DIR}/abfs-*/bin" >/dev/null 2>&1; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd || true)"
  if [[ -n "$SCRIPT_DIR" ]] && compgen -G "${SCRIPT_DIR}/abfs-*/bin" >/dev/null 2>&1; then
    LIB_PARENT_DIR="$SCRIPT_DIR"
  fi
fi

CMD_NAME="$(basename "$0")"

# Resolution precedence:
# 1. ABFS_VERSION environment variable
# 2. System-wide configuration: /etc/abfs/default_version
# 3. Highest installed version under ${LIB_PARENT_DIR}/abfs-*/bin/
ACTIVE_VER="${ABFS_VERSION:-}"

if [[ -z "$ACTIVE_VER" && -f "/etc/abfs/default_version" ]]; then
  ACTIVE_VER="$(tr -d '[:space:]' < "/etc/abfs/default_version" 2>/dev/null || true)"
fi

LATEST_INSTALLED="$(ls -d "${LIB_PARENT_DIR}"/abfs-*/bin/"${CMD_NAME}" 2>/dev/null | sed -E 's|.*/abfs-([^/]+)/bin/.*|\1|' | sort -V | tail -n 1 || true)"

# If no version was configured (or the configured version is not installed),
# fall back to the highest installed version.
if [[ -z "$ACTIVE_VER" || ! -x "${LIB_PARENT_DIR}/abfs-${ACTIVE_VER}/bin/${CMD_NAME}" ]]; then
  ACTIVE_VER="${LATEST_INSTALLED:-0.1}"
fi

TARGET_BIN="${LIB_PARENT_DIR}/abfs-${ACTIVE_VER}/bin/${CMD_NAME}"
if [[ ! -x "$TARGET_BIN" ]]; then
  echo "ERROR: ABFS executable '${CMD_NAME}' not found for version '${ACTIVE_VER}'." >&2
  echo "Expected location: ${TARGET_BIN}" >&2
  echo "Installed versions in ${LIB_PARENT_DIR}:" >&2
  ls -d "${LIB_PARENT_DIR}"/abfs-* >&2 2>/dev/null || echo "  (none found)" >&2
  exit 1
fi

# Only Debian installs use 'abfs upgrade' to activate a staged version.
if [[ -t 2 && "$LIB_PARENT_DIR" == /usr/lib && -f /etc/abfs/default_version &&
      -z "${ABFS_QUIET_UPGRADE:-}" && "${1:-}" != "upgrade" && "${1:-}" != "completion" ]]; then
  if [[ -n "$LATEST_INSTALLED" && "$LATEST_INSTALLED" != "$ACTIVE_VER" && "$(printf '%s\n%s\n' "$ACTIVE_VER" "$LATEST_INSTALLED" | sort -V | tail -n 1)" == "$LATEST_INSTALLED" ]]; then
    echo "[abfs] Notice: ABFS version ${LATEST_INSTALLED} is installed (active: ${ACTIVE_VER}). Run 'abfs upgrade apply' when idle." >&2
  fi
fi

# Ensure the selected version's bin directory precedes PATH so helper binaries
# (e.g., casfs-mounter, *-no-cgo) are resolved from the same ABFS version.
export PATH="$(dirname "$TARGET_BIN"):${PATH}"

exec "$TARGET_BIN" "$@"
