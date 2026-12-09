# ABFS and CASFS Troubleshooting

Start with the built-in diagnostics:

```bash
abfs doctor -v                          # stops at the first failing check and suggests a fix
abfs version --all                      # client, cacheman, server, and kernel module versions
abfs cacheman tail --all | tail -n 100  # recent cacheman logs (bare 'tail' blocks in follow mode)
abfs sysreport                          # report to attach to a bug
```

`abfs doctor` runs these checks in order: `cacheman-status`, `cacheman-compatibility`, `cacheman-remote`, `casfs-module`, `casfs-compatibility`, `casfs-upstream`, and `server`. Skip one with `--skip <check>`.

---

## 1. Client and `casfs` Are Incompatible

**Symptoms:** mounts fail, and `abfs doctor` reports `CASFS implemented interface version is older than ABFS required version` or `ABFS client implemented interface version is older than CASFS required version`.

**Cause:** the client and the kernel module each require a minimum interface version from the other. Release numbers do not have to be equal, so compare with `abfs doctor`, not by eye.

**Fix:**

- **Containers and Google Cloud Workstations:** the host node fixes the `casfs` module, so change the client. Never build or install a kernel module inside the container. Rebuild the client from a tag or commit that `abfs doctor` accepts on that node (section 5), keep the container image on it, then restart `cacheman` when no build is running:
  ```bash
  abfs cacheman stop
  bash scripts/ensure_abfs_ready.sh
  ```
- **Standalone Linux VMs:** update whichever side `abfs doctor` names, reload the module if you changed it, and run `abfs cacheman restart`.

---

## 2. Mount Fails with `Operation not permitted` (`EPERM`)

1. **Check the mount helper's file capabilities.** The client's `make` grants `casfs-mounter` `CAP_SYS_ADMIN` and `CAP_SYS_MODULE`:
   ```bash
   getcap "$(command -v casfs-mounter)"
   ```
   If the output does not list `cap_sys_admin`, the binary was built with `SKIP_SETCAP=1` or copied without its capabilities. Run `make` again, or set them yourself:
   ```bash
   sudo setcap CAP_SYS_ADMIN,CAP_SYS_MODULE+ep "$(command -v casfs-mounter)"
   ```
   `getcap` and `setcap` come from `libcap2-bin`. If missing (common on `code-oss` Cloud Workstations images), install it with `sudo apt-get update && sudo apt-get install -y libcap2-bin`.
2. **Check container privileges.** File capabilities only take effect when the container allows them:
   ```bash
   grep -E '^(CapBnd|NoNewPrivs):' /proc/self/status
   ```
   `CapBnd` must include `CAP_SYS_ADMIN` (decode it with `capsh --decode=<value>`), and `NoNewPrivs` must be `0`. On Cloud Workstations this means a privileged container. That is part of the workstation configuration and cannot be changed from inside the container.
3. **`casfs` module not loaded on Cloud Workstations.** In a privileged container, try `sudo /usr/sbin/modprobe casfs` (`/usr/sbin` is often omitted from `PATH`). If `modprobe` is absent in the container image or fails, load `casfs` on the host VM via `WorkstationConfig` (`host.gceInstance.startupScriptUri` running `modprobe casfs`). Never build or install a kernel module inside the container.

**Unmount fails because the mount is busy:** any process inside the mount blocks it, even a shell. Leave the directory, or let ABFS kill the processes (`MOUNT` is the mount point, as set in SKILL.md Step 4):

```bash
cd ~
abfs unmount --kill "${MOUNT:?}"
```

---

## 3. `abfs test-client health-check` Fails, Mount Hangs, or `ENETDOWN`

A healthy check prints `Service is up.`.

1. **Is `cacheman` running?**
   ```bash
   abfs cacheman status
   abfs cacheman tail --all | tail -n 100
   ```
   Without systemd (containers, Cloud Workstations), nothing starts `cacheman` after a restart. Start it with `bash scripts/ensure_abfs_ready.sh` (which uses `setsid -f` so agent tool runners do not kill it on return). Its stdout and stderr are in `${ABFS_BASE_DIR:-~/.abfs}/<instance>/logs/cacheman.log`.

   If commands fail with `dial unix <path>/cache/socket: connect: invalid argument`, the cache directory path is too long for a Unix socket (the limit is about 100 characters). Use a shorter `cache-dir`.
2. **Stale or disconnected mounts (`ENETDOWN`):** If `cacheman` was killed or restarted while mounts were active, accesses fail with `ENETDOWN` (`disconnected -100`) even though `abfs doctor -v` may still exit `0` after `cacheman` restarts. Clear the stale mount before remounting:
   ```bash
   cd ~
   abfs unmount --kill "${MOUNT:?}"   # or if stuck: sudo umount -l "${MOUNT:?}"
   ```
3. **High-concurrency socket `EAGAIN` during Ninja builds (e.g., `-j64`):** The default Linux listen backlog (`net.core.somaxconn`) can overflow when many build workers connect to `cacheman`'s Unix socket at once. Raise it if the container/host allows sysctl writes:
   ```bash
   sudo sysctl -w net.core.somaxconn=8192
   ```
4. **Mount limit (`casfs_max_mounts`):** If mounting fails after opening many workspaces, check the module limit and active mounts:
   ```bash
   cat /sys/module/casfs/parameters/casfs_max_mounts
   abfs mount --list
   ```
   Unmount unused workspaces with `abfs unmount <path>`.
5. **Does `cacheman` reach the server?**
   ```bash
   abfs cacheman remote-ok
   abfs config
   nc -zv <ABFS_SERVER_HOST> 50051
   ```
   Check that the VPC, firewall, and load balancer let the client subnet reach `abfs-server:50051`. If `tunnel-ports` is not `0`, check the SSH tunnel as well.
6. **Does the TLS setting match the server?** A client needs `--disable-tls` for a plaintext server, or `--root-ca-file <path>` for a private CA.
7. **Is the server process up?** A refused connection means nothing is listening at that address. Ask your ABFS admin to check the server.
8. **Is the branch still being seeded?** The server-side git-pusher can take a long time to import a new branch. Until it finishes, `abfs mount` reports `project <name>: remote branch <revision> not found in upstream ...` followed by `Failing projects:`. On the server, the pusher logs `still uploading` for projects in progress. Wait and retry. A failed mount stays mounted, so run `abfs unmount -k "${MOUNT:?}"` first. Older material names the pusher `abfs gerrit upload-daemon`; the current command is `abfs git-pusher`.

---

## 4. Local Disk Full (`ENOSPC`)

Never delete or edit files inside the cache directory (`blobs/`, `objects/`, `map/`). That corrupts the index and eviction state.

**Free space** (when no build is running, because the clean stops `cacheman`):

```bash
abfs unmount --all
abfs cacheman clean -af
bash scripts/ensure_abfs_ready.sh
```

The clean stops `cacheman`. Without systemd it stays stopped (the clean prints `could not start cacheman`), and the second command starts it again.

**Move the cache to a larger disk** (common on Cloud Workstations, where `~/.abfs` is on the bounded home disk):

```bash
cd ~
abfs unmount --all
abfs cacheman stop
abfs --cache-dir /mnt/disks/local-ssd/abfs-cache \
     --enable-index \
     --evict-threshold 100GB \
     config -w
abfs init
bash scripts/ensure_abfs_ready.sh
```

`evict-threshold` is a size, not a percentage. See [../assets/abfs-config-example.md](../assets/abfs-config-example.md).

---

## 5. Installing the Client from Source

Upstream installs the client by building it:

```bash
sudo apt-get install build-essential golang-go git libcap2-bin
git clone https://github.com/google/abfs.git
cd abfs
make
export PATH="$PATH:$(go env GOPATH)/bin"
which abfs
```

- `make` asks for `sudo` to run `setcap` on `casfs-mounter`, `casfuse-mounter`, and `abfs-resources`. Set `SKIP_SETCAP=1` to skip that and set the capabilities yourself.
- The binaries go to `$(go env GOPATH)/bin` (usually `~/go/bin`), or to `$GOBIN` if it is set. Add the `export` line to your shell startup file.
- `go.mod` names the Go version the build needs. Go downloads that version by itself unless `GOTOOLCHAIN` is pinned; then the build stops with `go.mod requires go >= <version>`.
- To stay on a known version, check out a release tag or a commit before `make`.
- After an update, restart `cacheman` when no build is running: `abfs cacheman stop`, then `bash scripts/ensure_abfs_ready.sh`.

**Containers and Google Cloud Workstations:** build only the client into the image. Skip upstream's "Install CASFS" step, because the node provides the module. Choose a client version that `abfs doctor` accepts on the target node.

**Standalone machines:** also build and insert the kernel module from https://github.com/google/abfs-casfs for the running kernel:

```bash
git clone https://github.com/google/abfs-casfs.git
cd abfs-casfs
make
sudo insmod casfs.ko
```

An inserted module does not survive a reboot.
