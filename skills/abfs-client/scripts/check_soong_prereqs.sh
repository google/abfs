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

# Reports which known AOSP baselines are ancestors of an Android tree's
# build/soong HEAD, to help decide whether a pre-Android 17 branch needs
# the ABFS Soong reference patches.

set -euo pipefail

readonly AOSP_SOONG_URL="https://android.googlesource.com/platform/build/soong"
readonly PATCH_TRACKER_URL="https://android-review.googlesource.com/q/hashtag:abfs_reference_patches"
readonly CHANGE_URL="https://android-review.googlesource.com/c/platform/build/soong/+"

# Baselines, newest first. aosp_EOL is the last commit on the public AOSP
# main branch and has no tag; the others are AOSP release tags.
readonly -a BASELINES=(
  "aosp_EOL"
  "android-15.0.0_r36"
  "android-15.0.0_r1"
  "android-14.0.0_r27"
)

# Commit of each baseline (the parent of its reference patch). It is used
# when the tag is not present locally.
readonly -A BASELINE_COMMIT=(
  ["aosp_EOL"]="d046c2afef086a35d24222b09f4d2c4914e8a2a5"
  ["android-15.0.0_r36"]="333d2b3687b3a337dbcca9d65000bca186795e39"
  ["android-15.0.0_r1"]="3fe78dc9b32f1ac3f7eb279ae9376d7037b18452"
  ["android-14.0.0_r27"]="84317c337e2561dfe449046165b507cf929e8cf8"
)

# Gerrit change with the reference patch for each baseline.
readonly -A PATCH_CHANGE=(
  ["aosp_EOL"]="3821923"
  ["android-15.0.0_r36"]="3821943"
  ["android-15.0.0_r1"]="3821924"
  ["android-14.0.0_r27"]="3821945"
)

MOUNT_ROOT="."
VERBOSE=0

#######################################
# Print CLI usage information.
# Outputs:
#   Writes help text to stdout.
#######################################
usage() {
  cat <<'EOF'
Usage: check_soong_prereqs.sh [OPTIONS]

Checks <mount_root>/build/soong with 'git merge-base --is-ancestor' against
known AOSP baselines (aosp_EOL, android-15.0.0_r36, android-15.0.0_r1,
android-14.0.0_r27) and prints the newest one that HEAD contains, with the
ABFS Soong reference patch for it. Also checks for an existing SOONG_NINJA
hook. Use this for branches older than Android 17. aosp_EOL is the last
commit on the public AOSP main branch.

Options:
  --mount-root <path>   Android tree root (default: current directory).
  --verbose             Also print missing local baselines and git fetch
                        hint even when a baseline already matched.
  -h, --help            Show this help message and exit.

Exit status: 0 when the check ran, 1 when build/soong is not a Git
repository, 2 on a usage error.
EOF
}

log_info() {
  printf '[INFO]  %s\n' "$*"
}

log_warn() {
  printf '[WARN]  %s\n' "$*" >&2
}

err() {
  printf '[ERROR] %s\n' "$*" >&2
}

#######################################
# Parse command-line arguments.
# Globals:
#   MOUNT_ROOT, VERBOSE
# Arguments:
#   Script CLI arguments.
#######################################
parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --mount-root)
        if [[ $# -lt 2 ]]; then
          err "--mount-root requires a path."
          exit 2
        fi
        MOUNT_ROOT="$2"
        shift 2
        ;;
      --verbose)
        VERBOSE=1
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        err "Unknown argument: $1"
        usage >&2
        exit 2
        ;;
    esac
  done
}

#######################################
# Check whether build/soong already references SOONG_NINJA.
# Arguments:
#   Path to the build/soong repository.
# Returns:
#   0 if found, 1 otherwise.
#######################################
has_soong_ninja_hook() {
  local soong_dir="$1"
  if [[ -d "${soong_dir}/ui/build" ]]; then
    git -C "${soong_dir}" grep -q 'SOONG_NINJA' -- ui/build 2>/dev/null
  else
    git -C "${soong_dir}" grep -q 'SOONG_NINJA' 2>/dev/null
  fi
}

#######################################
# Print which baselines are ancestors of build/soong HEAD.
# Globals:
#   VERBOSE
# Arguments:
#   Path to the build/soong repository.
# Outputs:
#   Writes one line per baseline and a summary to stdout.
#######################################
check_ancestors() {
  local soong_dir="$1"
  local head_sha
  local label
  local resolved_ref
  local ref
  local newest_match=""
  local -a missing_refs=()

  if ! git -C "${soong_dir}" rev-parse --git-dir >/dev/null 2>&1; then
    err "${soong_dir} is not a Git repository."
    exit 1
  fi

  head_sha="$(git -C "${soong_dir}" rev-parse --short HEAD)"
  log_info "Checking ${soong_dir} HEAD (${head_sha})..."

  if has_soong_ninja_hook "${soong_dir}"; then
    log_info "Found SOONG_NINJA hook in build/soong (ABFS Soong support" \
      "appears present)."
  else
    log_info "No SOONG_NINJA hook found in build/soong."
  fi

  for label in "${BASELINES[@]}"; do
    resolved_ref=""

    for ref in "${label}" "${BASELINE_COMMIT[${label}]}"; do
      if git -C "${soong_dir}" rev-parse --verify --quiet \
        "${ref}^{commit}" >/dev/null; then
        resolved_ref="${ref}"
        break
      fi
    done

    if [[ -z "${resolved_ref}" ]]; then
      missing_refs+=("${label}")
      printf '  [SKIP]  %s (not found locally)\n' "${label}"
      continue
    fi

    if git -C "${soong_dir}" merge-base --is-ancestor \
      "${resolved_ref}" HEAD; then
      printf '  [MATCH] %s is an ancestor of HEAD\n' "${label}"
      if [[ -z "${newest_match}" ]]; then
        newest_match="${label}"
      fi
    else
      printf '  [NO]    %s is not an ancestor of HEAD\n' "${label}"
    fi
  done

  printf '\n'
  if [[ -n "${newest_match}" ]]; then
    log_info "Newest matching baseline: ${newest_match}"
    log_info "Reference patch: ${CHANGE_URL}/${PATCH_CHANGE[${newest_match}]}"
    log_info "Skip the patch on Android 17 or later, or if already applied."
  else
    log_warn "No listed baseline is an ancestor of HEAD."
  fi

  if (( ${#missing_refs[@]} > 0 )) \
    && [[ -z "${newest_match}" || "${VERBOSE}" -eq 1 ]]; then
    log_warn "Baselines not found locally: ${missing_refs[*]}"
    log_warn "Fetch them with:"
    log_warn "  git -C ${soong_dir} fetch ${AOSP_SOONG_URL} main --tags"
  fi

  log_info "All reference patches: ${PATCH_TRACKER_URL}"
}

main() {
  parse_args "$@"
  check_ancestors "${MOUNT_ROOT}/build/soong"
}

main "$@"
