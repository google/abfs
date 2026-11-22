# ABFS / System Admin

## High Level View

At its core, the ABFS remote service runs a Content-Addressable Storage (CAS) server. This server has all of the Android source code, build artifacts, and ABFS custom objects. We include the Android Source so that our ABFS objects can point to other valid objects in the CAS.

The source is pulled from your Gerrit (or other Git) host and pushed to the CAS server. Our component **Git-pusher** accomplishes this. It fetches new changes using git, pushes blobs, objects, refs, etc. to the CAS server, and sleeps before the next fetch. It supports horizontally scaling and is usually run with 3 pushers in the pool.

## First Time Setup

### Prerequisites

These instructions assume that you have installed ABFS on all of the machines you are working on. The client machine also needs CASFS installed. See the [main README doc](../../README.md) for installation instructions.

We suggest 5 machines total:

* 1 CAS server that needs a large disk. This will store a clone of your entire Android source history and also all build artifacts you produce. This initial release doesn’t contain any garbage collection features so this will need to be discarded when it is full. We run a 64 core VM with 512GB of RAM, but the CPU utilization is low and the minimum specs haven’t been tested here.  
* 3 git-pusher servers. We run 3 96 core VMs with 768GB of RAM, but again the CPU utilization is low. The initial run where they need to push your entire git history is more demanding than the maintenance running where only new changes are fetched and pushed. It’s possible to downsize the VMs after the initial push is complete, but the minimum has not been tested.  
* 1 client machine used for configuring and testing out the CAS server

<details>
<summary>CAS Server</summary>

The current release stores all source code, developer code changes, intermediate and build artifacts, etc. on a single server. This will need to be periodically wiped and started over since the contents are not garbage collected. The plan is to make this smoother in upcoming releases. There is a warning for developers in [WORKSPACES.md](../android-dev/WORKSPACES.md#not-for-permanent-source-control) that their changes should be merged or backed up to a different source control system since the ABFS server won't live forever.

Depending on your Android history, the full git-pusher source code run could take 2 TB or more. An initial full Android build can add around 150 GB with all intermediates, images, and zip files. If another ABFS build is done with the same exact source, it will take close to 0 GB incremental storage and just store some user metadata. As the source code changes, ABFS will deduplicate all of the intermediates that it can. But full builds on top of changed source code will still lead to changed images and zips. So you can still expect 25-40 GB of new data per full build that has source code changes.


</details>

### CAS server

Start the main CAS gRPC server with an existing backing directory.

> [!WARNING]
> This release is missing authentication and authorization. Anyone who has network access to the CAS server can read and write any data. Please ensure it is firewalled appropriately.

#### Choose a transport mode

You should choose a transport mode that satisfies your company's security requirements. You might choose to go without TLS if you are running everything inside the same isolated network. 

| | **With TLS** | **Without TLS** |
| --- | --- | --- |
| Traffic between clients, git-pushers, and CAS server | Encrypted and clients verify the server's identity | Plaintext |
| Setup | A server certificate (ideally from a CA your clients already trust) | No certificates |
| Client authentication/authorization | **None** (TLS doesn't identify clients) | **None** |

Based on your selection, you will need to provide different initialization instructions to your developers or anyone else using an ABFS client. So you should decide before onboarding clients because existing clients would all need to modify their configuration.

If you run a reverse proxy or other similar service that terminates TLS, you would still need to instruct clients to use the "With TLS" setup regardless of if you run TLS on the CAS server itself or not.

<details>
<summary>With TLS</summary>

**Get a server certificate**

ABFS clients will trust the operating system's CA store by default. If you use a server certificate that your client machines already trust, you won't need to distribute a certificate to all of the clients. Common sources:

* Your company's internal CA (if your clients already trust it)
* A public CA such as Let's Encrypt

If none of these are available, you can use a private CA and distribute a certificate to all of your clients.

Whichever option you use, the certificate must:

* Include the hostname that clients will use in their `--remote-servers` client configuration to connect to the CAS server. It's easiest to use a fully qualified name that all clients can use instead of a short name that only works within a specific network segment.
* Be a PEM file containing the server certificate followed by any intermediate certificates, plus a PEM private key.

**Start the CAS Server with TLS**

Fill in empty env vars and start the server:

```sh
TLS_CERT_FILE=
TLS_KEY_FILE=
SERVER_DIR=
mkdir -p "$SERVER_DIR"
# sample rate of 1 will log every request
LOG_SAMPLE_RATE=.01
# Can use any available port, 50051 is just an example
abfs server --port 50051 --log-sample-rate $LOG_SAMPLE_RATE --tls-cert-file "$TLS_CERT_FILE" --tls-key-file "$TLS_KEY_FILE" file-based --local-dir "$SERVER_DIR"
```

The output should include "TLS enabled." If you pass an empty `TLS_CERT_FILE` or `TLS_KEY_FILE`, it will fall back to running without TLS.

The server only reads certificates at startup so it needs to be restarted when the certificates are renewed.
</details>

<details>
<summary>Without TLS</summary>

> [!WARNING]
> This server has no TLS/authentication/authorization enabled

Fill in `SERVER_DIR` and start the server:

```sh
SERVER_DIR=
mkdir -p "$SERVER_DIR"
# sample rate of 1 will log every request
LOG_SAMPLE_RATE=.01
# Can use any available port, 50051 is just an example
abfs server --port 50051 --log-sample-rate $LOG_SAMPLE_RATE file-based --local-dir "$SERVER_DIR"
```

</details>

### Configuration

Some configuration of ABFS is still done through command-line flags, but we are trying to move everything to use configuration stored in the CAS itself for dynamic update purposes. We call this feature Hashpaths and you can read more in the [Hashpath code comments](../../shared/hashpath/README.md).

#### Set up a client

The bootstrapping process could use some improvements here, but you currently need an abfs client configured to write these hashpaths. So start by running `init` on your client machine to set up the background cache manager (cacheman) systemd service:

<details>
<summary>With TLS</summary>

If you used a private CA, also pass `--root-ca-file` with the absolute path to the certificate file before the `init` part of the command.

```sh
SERVER= # must match a name in the certificate
abfs --remote-servers $SERVER:50051 init
```

</details>
<details>
<summary>Without TLS</summary>

```sh
SERVER=
abfs --remote-servers $SERVER:50051 --disable-tls init
```

</details>

Ensure the below exits successfully, which shows that it has a connection to the CAS server. It prints `retrying...` while cacheman is still starting.

```sh
abfs cacheman remote-ok
# 0 exit code means connected
echo $?
```

If there are issues, you need to inspect `abfs cacheman tail` and debug.

#### Create required Hashpaths

This is run on the client you set up above.

Create the main config ref for storing hashpaths

```sh
abfs edit --add config:.
```

Replace the default values in the YAML below and then run this command to create the git-pusher config. Read about the many configuration options in the [git-pusher doc](../../gitpusher/README.md).

> [!WARNING]
> By default, git-pusher sleeps for 1 minute between runs of `git fetch` for every project in your manifest file. Ensure your Gerrit host can handle this increase in traffic.

* **port**: Git-pusher assumes it is running inside of a firewalled network, and will listen on the specified `port` below on all interfaces without TLS. Exclude the port and it won't listen on HTTP.
* **fetch-ref-spec**: By default, git-pusher will fetch and push all refs for every project in the provided manifest file. This is great if you want a complete history and the ability to mount based on any branch, tag, or change. But it isn't great if you only care about limited branches and minimizing disk usage by the CAS Server. See the comment in the YAML below if you want to include a **fetch-ref-spec** to limit the branches fetched and pushed.

```sh
abfs edit -a --stdin config:git-pusher/default << 'EOF'
name: default
pushers-count: 3 # replace with your count
defaults:
    port: 9998 # HTTP listening port for info and debug

pushers:
  - name: pusher-0 # each pusher's --instance name (defaults to `hostname` output)
  - name: pusher-1
  - name: pusher-2

repos:
  - manifest:
      url: https://android.googlesource.com/platform/manifest
      files:
        - branch: android-latest-release
          file: default.xml
    # uncomment the below 3 lines and use your manifest's default revision instead of "android17-release" if you only want limited branches pushed
    # project-defaults:
    #   fetch-ref-spec:
    #     - +refs/heads/android17-release:refs/heads/android17-release
EOF
```

### Git-pusher servers

This is run on each of the git-pusher servers.

#### Authentication with git

For authentication, git-pusher will use the git binary at `/usr/bin/git` (this can be changed with the `--git-bin` flag). This binary needs to be able to read your git repos via your global git configuration. So ensure you have set it up and run a test `git clone` to see if that works.

For example, to authenticate against a Gerrit instance as a Google user, you would visit the `/new-password` page e.g. https://android.googlesource.com/new-password. It then gives you a command to write a `~/.gitcookies` file and configures `git` to use it.

#### Run git-pusher

On each of your git-pusher servers, run the following:

<details>
<summary>With TLS</summary>

If you used a private CA, also pass `--root-ca-file` with the certificate path before the `git-pusher` part of the command.

```sh
PUSHER_DIR=
SERVER= # must match a name in the certificate
mkdir -p "$PUSHER_DIR"
# pass --instance <name> after `git-pusher` if you don't want to use the default of `hostname` output
# this will produce a lot of logs
abfs --remote-servers $SERVER:50051 git-pusher --storage-path $PUSHER_DIR
```

</details>
<details>
<summary>Without TLS</summary>

```sh
PUSHER_DIR=
SERVER=
mkdir -p "$PUSHER_DIR"
# pass --instance <name> after `git-pusher` if you don't want to use the default of `hostname` output
# this will produce a lot of logs
abfs --remote-servers $SERVER:50051 --disable-tls git-pusher --storage-path $PUSHER_DIR
```

</details>

### Default Client Configuration

This is run on the client you set up above.

Every client running abfs has their own configuration file. This is written by their initial `abfs init` and can be viewed and edited with `abfs config` flags and subcommands. However, most clients connected to your CAS server should be using the same configuration, so we have this feature to manage most of the configuration centrally.

Don't put `disable-tls` or `root-ca-file` into this central configuration. Clients must already set these flags with correct values locally to be able to connect to the server and download this config.

Replace the `manifest-server:` and any other needed values below for your setup. On your client machine, run the following:

```sh
abfs edit --add --stdin config:clients/configs << 'EOF'
# Applies to all clients
- select:
  config:
    manifest-scheme: https
    # replace with your gerrit host if not using AOSP
    manifest-server: android.googlesource.com
    manifest-project-name: platform/manifest
    git-prefetching: false
    concurrent-uploads: 200
    sync.auto-setup: true
    force-workspaces: true
    setup.psi-mem: 0
    # shouldn't be needed with 26Q4 release when build/soong/soong.environment.available is more deterministic
    ignore-soong-env-avail: true
EOF
```

This can always be changed later interactively with `abfs edit config:clients/configs`.

### Push repo

This is run on the client you set up above.

To enable faster source control operations, ABFS requires a slightly patched version of the [`repo` tool](https://gerrit.googlesource.com/git-repo). The patches enable `repo` to use the content-addressable feature of ABFS to speed up some operations. We store the patched version of `repo` inside the ABFS CAS server so that it can be cloned when developers mount a workspace. This will guide you through the initial seeding steps to patch `repo` and push it into the CAS.

1. Clone `repo` and apply the ABFS patches to it:

    ```sh
    abfs repo-setup
    ```

    It prints the directory of the patched clone, e.g. `Repository patched successfully in /tmp/repo-setup-1234567890`, followed by the commands for the next step.

2. Enter the `REPO_DIR` value below. Then push the patched clone to the CAS server and point `stable-abfs` at it:

    ```sh
    REPO_DIR= # the directory printed by abfs repo-setup
    abfs --no-local-cache push -r "$REPO_DIR"
    echo "$(git -C "$REPO_DIR" rev-parse HEAD) refs/heads/stable-abfs" | abfs test-client put-ref -s gerrit.googlesource.com -p git-repo
    ```

3. Check that the ref is there. This prints the commit hash followed by `refs/heads/stable-abfs`:

    ```sh
    echo refs/heads/stable-abfs | abfs test-client get-ref -s gerrit.googlesource.com -p git-repo
    ```

To update `repo` later, repeat these steps.

### Metrics

ABFS exports metrics with OpenTelemetry. Export is off by default. It is on for the `abfs` commands and daemons and for the standalone `cacheman` binary only when the instance config has both of these keys; any other `metrics-provider` leaves it off:

* `metrics-provider: otel`
* `record-client-metrics: true`

Set them for one command with the global `--kv` flag, or write them to the instance config file:

```sh
abfs --kv metrics-provider=otel --kv record-client-metrics=true config -w
```

`OTEL_METRICS_EXPORTER` picks the exporters, as one name or a comma-separated list:

* `otlp` (the default) sends OTLP to a collector. `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` or `OTEL_EXPORTER_OTLP_PROTOCOL` sets the protocol, `http/protobuf` (the default) or `grpc`. `OTEL_EXPORTER_OTLP_ENDPOINT` and the other `OTEL_EXPORTER_OTLP_*` variables apply.
* `prometheus` serves `/metrics` on `OTEL_EXPORTER_PROMETHEUS_HOST` (default `localhost`) and `OTEL_EXPORTER_PROMETHEUS_PORT` (default `9464`). It answers in the OpenMetrics format, which carries exemplars, when the scraper asks for it. Only the daemons serve it: `abfs server`, `abfs git-pusher` and cacheman. Other commands skip it. Each process needs its own port, so give each daemon on a host a different `OTEL_EXPORTER_PROMETHEUS_PORT`. If the port is busy, the daemon logs a warning and runs without the Prometheus exporter; the other exporters keep working.
* `console` writes JSON to standard output, which helps to check the setup.
* `none` exports nothing.

An unknown name, a name listed twice or an unknown OTLP protocol turns metrics off with a warning. `OTEL_SDK_DISABLED=true` turns them off as well. `OTEL_METRIC_EXPORT_INTERVAL` sets the export interval in milliseconds (60000 by default).

Each process describes itself with these resource attributes:

* `service.name`: `abfs-server`, `abfs-git-pusher`, `abfs-cacheman`, or `abfs` for the other commands.
* `service.instance.id`: for a daemon, the host name and the ABFS instance name, for example `buildhost/default`, which stays the same across restarts. For other commands, a random UUID per process, so two commands that run at once write separate series.
* `service.version`, `host.name`, `abfs.instance`, and `abfs.username` (a hash of the user name).
* `telemetry.sdk.name`, `telemetry.sdk.language` and `telemetry.sdk.version`.

`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override these attributes, except `telemetry.sdk.*`, and add others. A collector can add the attributes of the platform it runs on.

Things to know:

* A command that is not a daemon, such as `abfs mount`, starts an exporter only when it creates its first metric instrument. It then waits up to 15 seconds at exit for its final export. With `otlp` that export comes at least 5 seconds after the previous one, since some backends reject a point less than 5 seconds after the previous point of the same series.
* Each metric keeps at most 2000 attribute sets for the life of the process (the exporters use cumulative temporality by default). Measurements with a new attribute set past that go to one series with the attribute `otel.metric.overflow=true`. Over `otlp` and `console`, histograms keep at most 500.
* The cacheman service that `abfs init` sets up runs under `systemd` and does not see `OTEL_*` variables set in a shell. Set them in a drop-in with `systemctl --user edit cacheman@default` (replace `default` with the instance name), for example:

  ```ini
  [Service]
  Environment=OTEL_EXPORTER_OTLP_PROTOCOL=grpc
  Environment=OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317
  ```

  Then run `abfs cacheman restart`.
* The server records `rpc.server.call.duration` for each gRPC method and status code, with buckets from 50 microseconds to 1 hour. gRPC health checks and reflection are not recorded.

Cacheman records the metrics below. Each line gives the OpenTelemetry name, the Prometheus name, the kind, the unit and the attributes. Gauges and up-down counters are read when the metrics are collected.

The build metrics come from `abfsbox build-finished` at the end of a build and carry `build_goal`, `status` and `android_target`. Cacheman maps `build_goal` to one of `dist`, `otapackage`, `target-files-package`, `checkbuild`, `droid`, `sdk`, `platform`, `general-tests`, `nothing`, `soong` (the build stopped at the Soong bootstrap file), `other` or `unknown`. A `run_type` or `reason` value that cacheman does not know becomes `other`.

* `abfs.build.steps` (`abfs_build_steps_total`): counter, `{step}`, `run_type` (`local`, `local-no-tap`, `fallback-busy`, `fallback-error`, `remote`, `cached`, `delayed-cached`). Steps that completed.
* `abfs.build.cache.lookup_misses` (`abfs_build_cache_lookup_misses_total`): counter, `{step}`, `reason` (`no_result`, `skipped`, `mismatch`, `apply_failed`). Steps executed because the cache had no usable response.
* `abfs.build.steps.not_looked_up` (`abfs_build_steps_not_looked_up_total`): counter, `{step}`, `reason` (`cache_off`, `phony_output`). Steps executed without a cache lookup.
* `abfs.build.cache.rejected_responses` (`abfs_build_cache_rejected_responses_total`): counter, `{response}`, `reason` (`skipped`, `mismatch`, `apply_failed`). Cached responses that the build did not use.
* `abfs.build.step.time` (`abfs_build_step_time_seconds_total`): counter, `s`, `source` (`cache`, `executed`, `not_looked_up`). Step run time; for `cache` it is the time measured by the builds that produced the cached steps.
* `abfs.build.cache.saved_cpu_time` (`abfs_build_cache_saved_cpu_time_seconds_total`): counter, `s`. User and system CPU time of the steps taken from the cache.
* `abfs.build.cache.time_hit.ratio` (`abfs_build_cache_time_hit_ratio`): histogram, `1`. Share of the step run time of a build taken from the cache. A build whose looked-up steps took no time records none.

The fetch metrics cover the requests that cacheman queues for the ABFS server:

* `abfs.cacheman.fetch.wait_time` (`abfs_cacheman_fetch_wait_time_seconds`): histogram, `s`, `type` (`blob`, `tree`, `object`, `ari`, `cas_blob`, `map`, `other`). Time a request waited in the queue.
* `abfs.cacheman.fetch.duration` (`abfs_cacheman_fetch_duration_seconds`): histogram, `s`, `type`, `result` (`ok`, `not_found`, `error`). Time a worker took to fetch the item and store it.
* `abfs.cacheman.server_rpc.oldest.age` (`abfs_cacheman_server_rpc_oldest_age_seconds`): gauge, `s`. Age of the oldest RPC open to the ABFS server, 0 when none is open.

Running ninja processes report their progress to cacheman every 15 seconds. Cacheman drops a run after 3 missed reports. A ninja process stops reporting when cacheman was started without `record-client-metrics: true`.

* `abfs.build.active_ninja_runs` (`abfs_build_active_ninja_runs`): up-down counter, `{run}`. Ninja runs on the node that report their progress.
* `abfs.build.progress.stall` (`abfs_build_progress_stall_seconds`): gauge, `s`, `builders` (`idle`, `busy`). Longest time a run has gone without progress, split by whether any of its builders runs a step; 0 when no run is in that class.
* `abfs.build.cache.active_checks` (`abfs_build_cache_active_checks`): up-down counter, `{check}`, `phase` (`prepare`, `lookup`, `clean`). Cache checks open in the ninja runs on the node.

### Traces

ABFS traces with OpenTelemetry when `OTEL_TRACES_EXPORTER` names an exporter, as one name or a comma-separated list. Case does not matter. Tracing is off when the variable is empty or `none`, and when `OTEL_SDK_DISABLED=true`. It does not depend on `metrics-provider` or `record-client-metrics`. The exporters are:

* `otlp` sends OTLP to a collector. `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` or `OTEL_EXPORTER_OTLP_PROTOCOL` sets the protocol, `http/protobuf` (the default) or `grpc`. `OTEL_EXPORTER_OTLP_ENDPOINT` and the other `OTEL_EXPORTER_OTLP_*` variables apply.
* `console` writes spans as JSON to standard output.

An unknown name (`prometheus` included), a name listed twice or an unknown OTLP protocol turns traces off with a warning; metrics stay on.

Sampling follows the caller. When `OTEL_TRACES_SAMPLER` is empty, a process records a call only when the caller sent a sampled trace. Only git-pusher starts traces of its own, one per project push: for the first push of each project after git-pusher starts, and for the later pushes at the ratio in `OTEL_TRACES_SAMPLER_ARG` (`0.01` by default). Every project is pushed again each minute with the default push interval, so a ratio of `1` makes a trace per project per minute. A standard `OTEL_TRACES_SAMPLER` value replaces this default; an unknown value logs a warning and keeps it. So set the variables for git-pusher and the server. On cacheman and the CLI they cost a little on every call and record nothing.

gRPC calls between ABFS processes carry the W3C `traceparent` header, and `baggage` when the caller set baggage. With tracing on, each process makes its tracer provider and this propagator the global OpenTelemetry ones, so libraries that trace through the globals add their spans to the same traces.

A push trace has a `push` span with the attributes `abfs.project` and `abfs.push.first`. Its children are one span per push state, named after the state: `created` (first push only), `fetch`, `diff`, `push-blobs`, `push-objects` and `push-packs`, with the child spans `missing-hashes`, `lfs` and `tree-helpers`. The state spans carry the object, blob and ref counts, `abfs.process.remote_wait_seconds` (time spent waiting for `max-remote-pushes`) and `abfs.process.remote_bytes_sent`. These two count all pushes that run in the process at the same time. The per-object calls `PutObject`, `GetObject`, `AddMapResult` and `MapResults` get no span and send no `traceparent`, so a push of millions of objects stays a trace of tens of spans.

Things to know:

* Spans carry the same resource attributes as metrics.
* gRPC health checks and reflection are not traced.
* At exit, spans flush in parallel with metrics within the same 15 seconds. A push that is still running at exit loses its spans.
* Spans are dropped without a log when the export queue is full (`OTEL_BSP_MAX_QUEUE_SIZE`, 2048 by default).
* cacheman under `systemd` needs the variables in its drop-in, as described under Metrics.

## First Mount

Unfortunately git-pusher does not yet have a great way to tell when it is complete and ready for clients to start mounting the source code. This is an area we need to improve. It could take a few days for the push to complete depending on the size of your git history and the number and size of your git-pusher servers.

The easiest way is usually just to try it out on your client machine and see which projects are still missing:

```sh
MOUNT=mnt
mkdir $MOUNT
abfs mount --branch android-latest-release --tmp-ws $MOUNT
```

Projects that haven't been pushed yet are reported as `project <name>: remote branch <revision> not found in upstream <server>/<name>`, followed by a `Failing projects:` list.

A failed mount stays mounted, so unmount it before you try again:

```sh
abfs unmount -k $MOUNT
```

If you want more details, each git-pusher exposes an HTTP `/info` endpoint that returns JSON on the port we set in the git-pusher config above. You can use `jq` (`sudo apt-get install jq` or see https://jqlang.org/download/) to summarize the project info with something like below run on **each** of the git-pushers:

```sh
curl -s localhost:9998/info | jq '{
  total:   (.AllProjects | length),
  done:    ([.Projects[] | select(.State=="sleep" and .LastError=="")] | length),
  failed:  [.Projects[] | select(.LastError!="") | {Name, LastError}],
  repos:   [.Repos[] | {Name, State, LastSuccess, LastError}]
}'
```

Then it's ready when `done == total`, `failed` is empty and every repo has a `LastSuccess`.

Once your mount succeeds, you are ready to move to the [Android Developer docs](../android-dev/README.md) and try out a build before sharing with your other developers.
