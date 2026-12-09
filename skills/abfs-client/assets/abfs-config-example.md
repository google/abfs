# ABFS Client Configuration Examples

The client config is a YAML file per instance. For the default instance it is `~/.abfs/default/config`. Write it with `abfs <flags> config -w` instead of editing it by hand, then check it:

```bash
abfs config       # effective config
abfs config -r    # config exactly as read from the file
```

Flags can differ between versions; confirm them with `abfs --help`.

---

## 1. Writing the Config

### Direct Network Access (Cloud Workstation in the Server's VPC)

`--tunnel-ports 0` turns SSH port-forwarding off:

```bash
abfs --remote-servers <ABFS_SERVER_HOST:50051> \
     --tunnel-ports 0 \
     --manifest-server android.googlesource.com \
     config -w
```

### Own Gerrit Server and a Cache on a Larger Disk

```bash
abfs --remote-servers <ABFS_SERVER_HOST:50051> \
     --tunnel-ports 0 \
     --manifest-server <GERRIT_HOST> \
     --manifest-project-name <manifest-project> \
     --cache-dir /mnt/disks/local-ssd/abfs-cache \
     --enable-index \
     --evict-threshold 100GB \
     config -w
```

### SSH-Tunneled Access (No Direct Route to Port 50051)

Give the local port to forward instead of `0`:

```bash
abfs --remote-servers <ABFS_SERVER_HOST:50051> \
     --tunnel-ports 50051 \
     --manifest-server android.googlesource.com \
     config -w
```

After a config change, restart `cacheman`: `abfs cacheman stop`, then `bash scripts/ensure_abfs_ready.sh`.

---

## 2. Example Config Files

### Direct Network Access

```yaml
remote-servers:
  - abfs-server.internal:50051
tunnel-ports:
  - 0
manifest-server: android.googlesource.com
manifest-project-name: platform/manifest
cache-dir: /mnt/disks/local-ssd/abfs-cache
fs: kmod
enable-index: true
evict-threshold: 100000000000
```

### SSH-Tunneled Access

```yaml
remote-servers:
  - abfs-server-01:50051
tunnel-ports:
  - 50051
manifest-server: partner-gerrit.example.com
manifest-project-name: platform/manifest
fs: kmod
enable-index: true
evict-threshold: 50000000000
```

---

## 3. Field Reference

| Field (YAML key) | Flag | Purpose |
| :--- | :--- | :--- |
| `RemoteServers` (`remote-servers`) | `--remote-servers` | ABFS server addresses, usually `host:50051`. |
| `ManifestServer` (`manifest-server`) | `--manifest-server` | Gerrit host that serves the repo manifest. Use `android.googlesource.com` for AOSP. |
| `ManifestProjectName` (`manifest-project-name`) | `--manifest-project-name` | Manifest project on that host. Use `platform/manifest` for AOSP. |
| `CacheDir` (`cache-dir`) | `--cache-dir` | Local cache directory managed by `cacheman`. Defaults to `~/.abfs/default/cache`. Move it to a larger disk when the home disk is small; never edit its contents. |
| `FSType` (`fs`) | `--fs` | Filesystem backend. `kmod` uses the `casfs` kernel module. |
| `EnableIndex` (`enable-index`) | `--enable-index` | Tracks cached objects in an index. Keep it `true` so eviction works. |
| `EvictThreshold` (`evict-threshold`) | `--evict-threshold` | Cache size at which eviction starts. **Defaults to `1 TiB`**, which will cause `ENOSPC` on 200–500 GB Cloud Workstation disks unless lowered explicitly (set to 60–75% of disk size with `--enable-index`). The file stores bytes; the flag accepts sizes such as `100GB`, and `abfs config` also prints it as `evict-threshold-human`. Zero means unbounded. It is not a percentage. |
| `AuthType` (`auth-type`) | `--auth-type` | Authentication mode for the ABFS server (e.g., `gcpuser`, `gcpsa`, or `none`). |
| `AuthAudience` (`auth-audience`) | `--auth-audience` | Audience for the auth token when required by the server. |
| `DisableTLS` (`disable-tls`) | `--disable-tls` | Disables TLS for remote server connections (plaintext servers only). |
| `RootCAFile` (`root-ca-file`) | `--root-ca-file` | Path to a custom root CA certificate file instead of system defaults. |
| `TunnelPorts` (`tunnel-ports`) | `--tunnel-ports` | Local ports for SSH port-forwarding to the servers. `0` means no forwarding. |
| `RemoteProject` (`remote-project`) | `--remote-project` | GCP project of the buildman Pub/Sub topics and subscriptions. Leave it unset unless your admin gives you a value. |
| `RemoteZone` (`remote-zone`) | `--remote-zone` | Deprecated and ignored by current clients. |
