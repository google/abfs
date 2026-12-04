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

# Gets an initialized ABFS client ready to mount: loads the casfs kernel
# module if needed, starts cacheman if it is not running (with or without a
# systemd user manager), then lets 'abfs doctor' judge the result.

set -euo pipefail

readonly LOG_FILE="${HOME}/.abfs/cacheman.log"

CHECK_ONLY=0
TIMEOUT_SECONDS=30

#######################################
# Print CLI usage information.
# Outputs:
#   Writes help text to stdout.
#######################################
usage() {
  cat <<'EOF'
Usage: ensure_abfs_ready.sh [OPTIONS]

Gets an initialized ABFS client ready to mount, then runs 'abfs doctor -v'.
Run 'abfs init' once before using this script (see SKILL.md).

Steps:
  1. Load the casfs kernel module with 'sudo -n modprobe casfs' if it is not
     registered.
  2. Start cacheman if 'abfs cacheman status' reports it is not running:
     'abfs cacheman restart' when a systemd user manager exists, otherwise
     'nohup abfs cacheman run' in the background.
  3. Run 'abfs doctor -v' and exit with its result.

Options:
  --check-only        Change nothing; only report (same as 'abfs doctor -v').
  --timeout <secs>    Seconds to wait for a cacheman started in the
                      background to answer (default: 30).
  -h, --help          Show this help message and exit.

Without systemd, cacheman's stdout and stderr go to ~/.abfs/cacheman.log.
Read cacheman's own logs with 'abfs cacheman tail'.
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
#   CHECK_ONLY, TIMEOUT_SECONDS
# Arguments:
#   Script CLI arguments.
#######################################
parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --check-only)
        CHECK_ONLY=1
        shift
        ;;
      --timeout)
        if [[ $# -lt 2 ]]; then
          err "--timeout requires a number of seconds."
          exit 2
        fi
        if [[ ! "$2" =~ ^[1-9][0-9]*$ ]]; then
          err "--timeout must be a positive integer."
          exit 2
        fi
        TIMEOUT_SECONDS="$2"
        shift 2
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
# Check whether the casfs kernel module is loaded.
# Returns:
#   0 if loaded, 1 otherwise.
#######################################
casfs_is_loaded() {
  [[ -d /sys/module/casfs ]] || grep -qw 'casfs' /proc/filesystems 2>/dev/null
}

#######################################
# Load the casfs kernel module if it is missing. A failure is only a
# warning here; 'abfs doctor' decides whether it matters.
# Globals:
#   CHECK_ONLY
#######################################
ensure_casfs_loaded() {
  if casfs_is_loaded; then
    return 0
  fi

  if (( CHECK_ONLY == 0 )) && command -v sudo >/dev/null 2>&1; then
    log_info "casfs is not loaded; trying 'sudo -n modprobe casfs'..."
    if sudo -n modprobe casfs 2>/dev/null && casfs_is_loaded; then
      log_info "Loaded the casfs kernel module."
      return 0
    fi
  fi

  log_warn "The casfs kernel module is not loaded (kernel $(uname -r))."
  log_warn "In a container the host node must provide casfs, and the"
  log_warn "container needs the privileges to load it. Do not build or"
  log_warn "install a kernel module inside the container."
}

#######################################
# Start cacheman. A failure is only a warning here; 'abfs doctor' reports
# the reason.
# Globals:
#   LOG_FILE, TIMEOUT_SECONDS
#######################################
start_cacheman() {
  if systemctl --user >/dev/null 2>&1; then
    log_info "Starting cacheman with 'abfs cacheman restart'..."
    if ! abfs cacheman restart; then
      log_warn "'abfs cacheman restart' failed."
    fi
    return 0
  fi

  log_info "No systemd user manager; starting 'abfs cacheman run'..."
  mkdir -p "$(dirname "${LOG_FILE}")"
  nohup abfs cacheman run >> "${LOG_FILE}" 2>&1 </dev/null &
  if ! abfs cacheman ping -t "${TIMEOUT_SECONDS}s"; then
    log_warn "cacheman did not answer within ${TIMEOUT_SECONDS}s."
    log_warn "See 'abfs cacheman tail' and ${LOG_FILE}."
  fi
}

main() {
  parse_args "$@"

  if ! command -v abfs >/dev/null 2>&1; then
    err "abfs is not on PATH. See references/troubleshooting.md."
    exit 1
  fi

  ensure_casfs_loaded

  if ! abfs cacheman status >/dev/null 2>&1; then
    if (( CHECK_ONLY == 1 )); then
      log_warn "cacheman is not running (--check-only: not starting it)."
    else
      start_cacheman
    fi
  fi

  if ! abfs doctor -v; then
    err "'abfs doctor' found a problem. Follow its suggestion above, or"
    err "see references/troubleshooting.md."
    exit 1
  fi
}

main "$@"
