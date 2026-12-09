---
name: abfs-client
description: Sets up, mounts, builds in, and troubleshoots Google's Another Build File Service (ABFS) and its CASFS (casfs) kernel filesystem on Linux hosts, VMs, CI runners, and containers such as Google Cloud Workstations and GKE CI build pods. Use for abfs CLI work (abfs init, abfs config, abfs doctor, abfs cacheman, abfs mount, abfs remount, abfs unmount, abfs setup, abfs hash, abfs inspect), virtualized Git/repo checkouts, AOSP/Android builds with Soong and ninjago, casfs module or cacheman problems, and experimental Bazel use. Do NOT use for Microsoft Azure Blob Filesystem or Azure Data Lake Storage (abfs:// or abfss://).
license: Apache-2.0
compatibility: Requires Linux with the casfs kernel module available (on Google Cloud Workstations the host node provides it), mount privileges (privileged container or CAP_SYS_ADMIN), the abfs CLI compatible with that casfs module, and gRPC connectivity to an ABFS server.
metadata:
  author: "@sce-taid"
  copyright: "Copyright 2026 Google LLC"
  version: "1.0.0"
  domain: "build-acceleration"
---

# Another Build File Service (ABFS) Client

> **Disambiguation:** This skill covers Google's **Another Build File Service (ABFS)** (formerly *Android Build Filesystem*) and its **CASFS** (`casfs`) filesystem for content-addressed Git/repo checkouts and builds. It does **not** cover Microsoft Azure Blob Filesystem or Azure Data Lake Storage (`abfs://` / `abfss://`).

## Overview

ABFS mounts massive Git/repo trees in seconds, reuses cached build steps so builds finish in minutes, and lets several branches sit side by side for developers and coding agents. Android (AOSP / AAOS via Soong + `ninjago`) is the main workload; Bazel support is experimental.

Client components:

- **`casfs`** (`google/abfs-casfs`): Linux kernel filesystem module. Directory metadata and Git-compatible SHA-1 content hashes (`casfs.hash` extended attribute) are available at once; file bytes load on demand over a Unix socket from user space.
- **`cacheman`**: long-lived local cache manager. It talks to the remote gRPC ABFS server (for example `abfs-server:50051`), fetches missing objects on demand, uploads build outputs, and evicts old entries (LRU) from the local cache (`blobs/`, `objects/`, `map/`).
- **`ninjago` and `tap`**: installed into the tree by `abfs setup`. They replace timestamp-based Ninja rebuilds with two-phase content-addressed caching:
  1. **Declared key lookup:** hash the command, environment, and declared input hashes to find candidate cached results.
  2. **Read-patch verification:** compare the file reads recorded by `tap` with current `casfs` hashes, so hidden or undeclared dependencies cannot produce a stale build.

Client state lives per instance under `~/.abfs/<instance>/` (`config`, `cache/`, `logs/`). The default instance is `default`, so the default paths are `~/.abfs/default/config` and `~/.abfs/default/cache`.

> **Script paths:** All `scripts/...` commands below are relative to the directory containing this `SKILL.md` (`<skill-dir>/scripts/...`). Resolve `<skill-dir>` from where you loaded this skill before running them.

## Guardrails

1. **Let `abfs doctor` decide compatibility.** The client and the `casfs` module must implement compatible interface versions, or mounts fail. Where you do not control the kernel module (containers, Cloud Workstations), keep the `abfs` client at a version `abfs doctor` accepts and never update it on your own.
2. **Never edit the cache directory by hand.** Deleting or changing files there corrupts the index and eviction state. Use `abfs cacheman clean`.
3. **Never stop `cacheman` under a running build.** While `cacheman` is down, every mount it serves refuses reads and writes, and pending uploads are lost. Stop, restart, or clean it only when no build is running.
4. **Mount where the builds you share a cache with mount.** The mount path is part of many build cache keys, so a build at another path gets no hits from CI or from peers. If your team or CI uses a fixed path (for example `/src` or `/work/src`), use the same one.

---

## Step 1 — Preflight

```bash
bash scripts/ensure_abfs_ready.sh
```

The script loads `casfs` with `modprobe` when `modprobe` and `/lib/modules/<kernel>` are present, starts `cacheman` if it is not running (with or without systemd), and then runs `abfs doctor -v`. Pass `--check-only` to change nothing, or `--instance <name>` for a named instance. On a machine that was never initialized, do Steps 2 and 3 first.

To check by hand:

```bash
grep -w casfs /proc/filesystems   # on standalone hosts/VMs, load with: sudo modprobe casfs
abfs doctor -v                    # cacheman, casfs module, compatibility, server
abfs version --all                # client, cacheman, server, and kernel module
```

If `abfs` is missing or `abfs doctor` fails, see [references/troubleshooting.md](references/troubleshooting.md).

---

## Step 2 — Configure the Client

Check what is already configured before asking the user or writing config:

```bash
abfs config -r 2>/dev/null || true
df -h ~
```

If `remote-servers` is already set and matches the user's target server, keep it. Otherwise, **ask the user once** for any missing values rather than guessing:
- **ABFS server address** (`host:50051`) — required.
- **Connection and auth flags** — direct VPC (`--tunnel-ports 0`) or SSH tunnel, plus any admin-provided `--auth-type`, `--auth-audience`, `--disable-tls`, or `--root-ca-file`.
- **Manifest source** — confirm AOSP defaults (`android.googlesource.com` and `platform/manifest`) or ask for their Gerrit host and manifest project.
- **Cache sizing** — propose `--enable-index` and `--evict-threshold` set to 60–75% of the cache disk from `df -h` (the default is `1 TiB`, which can fill 200–500 GB workstation disks).

Write the client config:

```bash
abfs --remote-servers <ABFS_SERVER_HOST:50051> \
     --tunnel-ports 0 \
     --manifest-server <GERRIT_HOST> \
     --enable-index \
     --evict-threshold <SIZE> \
     config -w
```

Run `abfs config` to print the effective config. For auth/TLS flags, a custom cache directory, eviction, and SSH tunnel fields, see [assets/abfs-config-example.md](assets/abfs-config-example.md). Check flags for your version with `abfs <subcommand> --help`.

---

## Step 3 — Initialize and Start `cacheman`

```bash
abfs init
```

`abfs init` creates the local cache and, when a systemd user manager exists, starts `cacheman` as a user service. Without one (typical in containers) it prints a warning and does **not** start `cacheman`. Start it and verify:

```bash
bash scripts/ensure_abfs_ready.sh
```

The same by hand (use `setsid -f` so agent shell runners do not kill `cacheman` when the command returns):

```bash
if ! abfs cacheman status; then
  setsid -f abfs cacheman run >> ~/.abfs/default/logs/cacheman.log 2>&1 </dev/null
fi
abfs cacheman remote-ok
abfs test-client health-check
```

The health check must print `Service is up.`. Read `cacheman`'s own logs without blocking in follow mode: `abfs cacheman tail --all | tail -n 100`. Passing the Step 2 flags straight to `abfs ... init` does Steps 2 and 3 in one command.

---

## Step 4 — Mount Workspaces

Set the mount point once, then mount by branch, manifest file, or manifest hash:

```bash
MOUNT=~/aosp-main   # mount point; use your team's shared path if there is one
mkdir -p "${MOUNT:?}"

abfs mount -b <branch> "${MOUNT:?}"         # manifest branch
abfs mount -f <manifest.xml> "${MOUNT:?}"   # pinned manifest file
abfs mount -h <sha1> "${MOUNT:?}"           # pinned manifest blob hash
```

The steps below reuse `MOUNT`. It is a plain shell variable, not exported, so it stays out of the build's environment. Set it again in every new shell; `${MOUNT:?}` stops a command when it is unset.

Any directory you own works. To share build cache hits, everyone has to mount at the same path (Guardrail 4). A shared path outside your home directory, such as `/src`, needs `sudo mkdir -p` and `sudo chown` once.

- **Workspaces:** each mount belongs to a workspace. By default, the workspace name is derived from the relative mount path (not just the directory basename) unless you pass `--ws <name>`; check existing names with `abfs ws list`. Source, git, and repo state are synced to the ABFS store; `out/` is not. Use `--tmp-ws` for a throwaway mount. A workspace is not permanent storage: push changes you care about to Gerrit.
- **Mount details:** mount logs `Saved Mount-Details started at <time> with hash <hash>`. Inspect it with `abfs inspect <hash>` (short: `abfs i <hash>`).
- **Several branches at once:** each mount takes seconds, which suits parallel agent tasks such as backports. Give each branch its own directory:
  ```bash
  mkdir -p ~/aosp-release
  abfs mount -b <release-branch> ~/aosp-release
  abfs mount --list
  ```
- **Failed mount:** it stays mounted. Run `abfs unmount -k "${MOUNT:?}"` before you retry.

---

## Step 5 — Prepare the Tree and Build

1. **Run setup** (skip it if your admin enabled automatic setup on mount):
   ```bash
   cd "${MOUNT:?}"
   abfs setup "$PWD"
   ```
   Setup creates `out` and `out/dist` with hash updates disabled, installs `ninjago`, `abfs-wrap`, `abfsbox`, `abfs-cmd-map`, `tap`, and `abfs-bazel-daemon` into `prebuilts/build-tools/linux-x86/bin/`, and writes `.ninjago.conf` and `vendor/abfs/vendorsetup.sh`.
2. **Check Soong prerequisites.** Android 17 and later support ABFS natively. Older trees (Android 14–16) need Soong patches; see [references/android-soong-prereqs.md](references/android-soong-prereqs.md):
   ```bash
   bash scripts/check_soong_prereqs.sh --mount-root "${MOUNT:?}"
   ```
3. **Build:**
   ```bash
   source build/envsetup.sh
   lunch <target>
   m droid
   ```
   The build banner must show `SOONG_NINJA=ninjago`; without `ninjago` the remote cache is not used.
4. **Inspect the build.** Near the end the build logs `Saved BuildInfo for <id> with hash <hash>`. Inspect it with `abfs inspect <hash>`. `abfs list-builds` shows recent builds.

---

## Step 6 — Files, Git, and Repo Inside CASFS

- **`git` and `repo`:** `git status`, `git diff`, `git commit`, and `git log` work as usual. The tree uses a patched `repo`; `repo sync` is accelerated by ABFS and `repo` auto-update is disabled.
- **Faster Git on huge trees:** use `abfs git <subcommand>` (`checkout`, `fetch`, `clone`) when plain `git` is slow.
- **Import outside directories:** `abfs importer <non-cas-src> <casfs-dst>` copies a normal directory into a mount concurrently.
- **Zero-copy duplication by hash:**
  ```bash
  abfs hash <path>                # or: getfattr -n casfs.hash <path>
  abfs hash --set <sha1> <path>   # also: abfs hash <path> --set <sha1>
  ```
  A hash can be set on regular files and directories only. The target directory must be empty, and the target file must have no pending writes. To read the attribute of a symlink itself, use `getfattr -h`.

---

## Step 7 — Unmount and Cache Hygiene

```bash
cd ~                                         # any process inside the mount blocks unmount
abfs unmount "${MOUNT:?}"                    # keeps the workspace
abfs unmount --all
abfs unmount --kill "${MOUNT:?}"             # also kills processes keeping it busy
abfs remount "${MOUNT:?}"                    # brings the workspace back
abfs remount "${MOUNT:?}" --ws <name>        # required if mounted with --ws <name>
```

`abfs unmount --rm` deletes the workspace and its unsubmitted changes, and prompts interactively (`[y/N]`) — ask for explicit user confirmation before running it.

Free local cache space only through `cacheman`, never with `rm -rf` inside the cache directory. Do it when no build is running, after unmounting:

```bash
abfs unmount --all
abfs cacheman clean -af
bash scripts/ensure_abfs_ready.sh
```

The clean stops `cacheman`. Without systemd it stays stopped, and the second command starts it again.

---

## Runtime-Specific Notes

### Containers and Google Cloud Workstations

- **The host node owns `casfs`.** Container-Optimized OS nodes provide the module for the node kernel. Never build or install a kernel module inside the container, and never touch host GRUB or Secure Boot. On Cloud Workstations, `modprobe` and `/lib/modules/<kernel>` are absent inside the container, so `casfs` must be loaded on the host VM via `WorkstationConfig` (`host.gceInstance.startupScriptUri`). Only generic privileged containers with host `/lib/modules/<kernel>` bind-mounted and `modprobe` installed can run `sudo modprobe casfs`.
- **The node fixes the `casfs` version.** Build the `abfs` client in the container image from a tag or commit that `abfs doctor` accepts on that node; do not update it blindly.
- **No systemd as PID 1.** `abfs init` does not start `cacheman`, and nothing restarts it after the workstation restarts. Run `bash scripts/ensure_abfs_ready.sh` before mounting.
- **Privileges.** `fs: kmod` mounts need a privileged container or `CAP_SYS_ADMIN`. The client's `make` grants the mount helper `casfs-mounter` the file capabilities it needs (`CAP_SYS_ADMIN`, `CAP_SYS_MODULE`) with `setcap` from `libcap2-bin`.
- **Disk.** `~/.abfs` is on the bounded home disk. Move `cache-dir` to larger storage with `enable-index` and `evict-threshold` (see [assets/abfs-config-example.md](assets/abfs-config-example.md)).

### CI Build Pods on GKE

In the ABFS-on-GKE deployment (`deploy/gke` in the ABFS repository), each CI node already runs `casfs` and one `cacheman` for all build pods. Steps 1 to 3 do not apply there:

- **Do not initialize or manage `cacheman` in a build pod.** Do not run `abfs init`, `scripts/ensure_abfs_ready.sh`, or any `abfs cacheman` command that starts, stops, or cleans it. Use the tools the node provides.
- **Follow the build pod contract and build steps** in `deploy/gke/docs/ci-job.md`. For failures, see `deploy/gke/docs/troubleshooting.md`.
- **Installing or operating the deployment** is outside this skill. Use `deploy/gke/AGENTS.md` and `deploy/gke/docs/`.

### Standalone Linux VMs

- **systemd.** `abfs init` sets up `cacheman` as a systemd user service. Manage it with `abfs cacheman restart`, `stop`, `status`, and `tail`. If `systemctl --user` does not work (common over SSH), `abfs init` prints the fix.
- **You own `casfs`.** Build and load the module for the running kernel yourself (see [references/troubleshooting.md](references/troubleshooting.md)), and update whichever side `abfs doctor` names when the two disagree.

---

## Bundled Resources

- [scripts/ensure_abfs_ready.sh](scripts/ensure_abfs_ready.sh) — loads `casfs`, starts `cacheman` if it is down, then runs `abfs doctor -v`.
- [scripts/check_soong_prereqs.sh](scripts/check_soong_prereqs.sh) — reports which AOSP baselines a pre-Android 17 `build/soong` contains.
- [references/troubleshooting.md](references/troubleshooting.md) — playbooks for incompatible versions, `EPERM` mounts, failed health checks, a full disk, and installing the client from source.
- [references/android-soong-prereqs.md](references/android-soong-prereqs.md) — Soong patch requirement for trees older than Android 17.
- [assets/abfs-config-example.md](assets/abfs-config-example.md) — `abfs config -w` invocations and config fields for direct and tunneled setups.
