# Git-Pusher

Git-Pusher is an ABFS component which is responsible for pushing the source code from git repositories to the ABFS remote server.

Git-Pusher reads its configuration from the ABFS remote server and updates its internal states based on the config so that changes can be made without restarting the processes.

It supports multiple manifest-based repositories and multiple independent git projects.

## Git-Pusher Architecture

Git-Pusher provides flexibility and scalability by supporting the concept of a pool of pusher servers. Each server is an independent process that can push a subset of projects defined in that pool. The subset is calculated using a consistent hashing algorithm ([`Rendezvous Hashing`](https://en.wikipedia.org/wiki/Rendezvous_hashing)) based on the hash of the project name and the number of servers in the pool.

## Git-Pusher Configuration

The Git-Pushers is configured via a YAML format on the remote server for the entire pool. It contains information about the pool size, the list of pushers inside the pool, list of manifests for repos, and the configuration for each project.

The config can be accessed or edited using a hashpath ([see hashpath docs](../shared/hashpath/README.md)). By default, the pool is `default` so the config can be edited using:

```shell
abfs edit config:git-pusher/default # Use --add/-a for the first time
```

The format of the config is as follows. The root object is the `GitPusherPoolConfig`. 

Here is a sample config:
```yaml
$ abfs cat config:git-pusher/default

name: default
pushers-count: 3
defaults:
    port: 9998

pushers:
  - name: pusher-0
  - name: pusher-1
  - name: pusher-2

repos:
  - manifest:
      url: https://android.googlesource.com/platform/manifest
      files:
        - branch: main
          file: default.xml
    overrides:
      - name: "^device/"
        regex: true
        push-interval: 10m

projects:
  - url: github.com/bazil/fuse
  - url: android.googlesource.com/platform/build/soong
    push-interval: 5s
```

### Root Configuration (`GitPusherPoolConfig`)

| Field | Type | Description |
|---|---|---|
| `name` | string | Name of the pusher pool. |
| `defaults` | [`GitPusherDefaultsConfig`](#gitpusherdefaultsconfig) | Default configuration for pushers. |
| `pushers-count` | int | Total number of pushers in the pool. |
| `pushers` | list of [`GitPusherConfig`](#gitpusherconfig) | Configuration for individual pushers. |
| `repos` | list of [`RepoConfig`](#repoconfig) | Configuration for repositories to watch (manifests). |
| `projects` | list of [`ProjectConfig`](#projectconfig) | Configuration for individual projects. |

### `GitPusherDefaultsConfig`

Defines default configuration for pushers. These can be overridden per pusher.

| Field | Type | Default | Description |
|---|---|---|---|
| `name-pattern` | string | - | Name for pushers that don't set `name`: `{index}` is replaced by the pusher's index, e.g. `pusher-{index}`. |
| `port` | int | - | Listening port of the Git pusher. If unset, it won't open an http server. |
| `max-remote-pushes` | int | 100 | Maximum concurrent pushes to the remote. |
| `max-projects-syncs` | int | 10 | Maximum concurrent project syncs. |
| `max-memory-usage` | float64 | 0 | Memory pressure (0-100, `some avg10` in `/proc/pressure/memory`) above which new project syncs wait. 0 means no limit. |

### `GitPusherConfig`

Defines a specific pusher instance.

| Field | Type | Default | Description |
|---|---|---|---|
| `name` | string | - | Unique name of the pusher. |
| `index` | int | The position of the item. | Index of this pusher (0 to `pushers-count` - 1). |
| `inactive` | bool | `false` | If true, this pusher is disabled. |
| `url` | string | - | URL of the Git pusher. |
| `port` | int | - | Listening port of the Git pusher. |
| `max-remote-pushes` | int | 100 | Maximum concurrent pushes to the remote. |
| `max-projects-syncs` | int | 10 | Maximum concurrent project syncs. |
| `max-memory-usage` | float64 | 0 | Memory pressure (0-100, `some avg10` in `/proc/pressure/memory`) above which new project syncs wait. 0 means no limit. |


### `RepoConfig`

Defines a repository to watch, typically a manifest repository that points to other projects.

| Field | Type | Description |
|---|---|---|
| `manifest` | [`ManifestConfig`](#manifestconfig) | Configuration for the manifest file. |
| `project-defaults` | [`FetchConfig`](#fetchconfig) | Default fetch settings for projects found in the manifest. |
| `overrides` | list of [`OverrideFetchConfig`](#overridefetchconfig) | Config overrides for matching projects, applied in order (non-zero values replace project-defaults) |

### `ManifestConfig`

| Field | Type | Default | Description |
|---|---|---|---|
| `url` | string | - | URL of the manifest repository. |
| `server` | string | - | Server address (if URL is not full). |
| `project` | string | - | Project path (if URL is not full). |
| `files` | list of [`ManifestFile`](#manifestfile) | branch `main`, file `manifest.xml` | List of manifest files to include. |
| `check-interval` | duration | 60s | Interval to check for manifest updates. |

### `ManifestFile`

| Field | Type | Description |
|---|---|---|
| `branch` | string | Branch to look for the manifest file. |
| `file` | string | Path to the manifest XML file. |

### `ProjectConfig`

Defines an individual project to sync.

| Field | Type | Description |
|---|---|---|
| `server` | string | Server address. |
| `project` | string | Project path. |
| `url` | string | Full URL (alternative to server/project). |
| *(inline)* | [`FetchConfig`](#fetchconfig) | Inherits all fields from FetchConfig. |

### `OverrideFetchConfig`

| Field | Type | Default | Description |
|---|---|---|---|
| `name` | string | - | Project name to match, or a regex if `regex` is true. |
| `exclude` | bool | `false` | If true, this project will be excluded. |
| `regex` | bool | `false` | If true, `name` is a regex ([RE2 syntax](https://github.com/google/re2/wiki/Syntax)) that can match anywhere in the project name. Use `^` and `$` to match the whole name. |
| *(inline)* | [`FetchConfig`](#fetchconfig) | Inherits all fields from FetchConfig. |

### `FetchConfig`

Shared configuration for fetching and syncing settings.

| Field | Type | Default | Description |
|---|---|---|---|
| `fetch-ref-spec` | list of string | `refs/*:refs/*` | Refspecs to fetch. Entries starting with `^` (with no `:`) are negative refspecs that exclude matching refs, e.g. `^refs/changes/*`. |
| `push-interval` | duration | 60s | Interval between pushes/syncs. |
| `pack-push-interval` | duration | 30m | Interval between pushing the git pack files. |
| `lfs` | bool | `false` | Enable LFS support. |
| `workers` | int | 20 | Number of workers for DAG sync. |
| `packing-strategy` | none, commits, trees, blobs-list, blobs | trees | The strategy for pushing the git pack files. |

## Notes

- **Durations**: strings like "60s", "1m", "1h".
- **URLs**: If `url` is missing, it is constructed from `defaultProtocol` (https) + `server` + `project`.

## Running a local git-pusher

These steps run a CAS server, cacheman and a single git-pusher on one machine,
for testing. If the project you push is on a Gerrit server that requires
authentication, put its cookies in `~/.gitcookies` and run
`git config --global http.cookiefile "$HOME/.gitcookies"` first.

### Run a CAS server

Use the file-based server, since git-pusher usually pushes millions of objects.
It runs in the foreground until killed.

```shell
# Use a real disk: tmpfs is usually too small.
SERVER_DIR=~/abfsserver-test
mkdir -p "$SERVER_DIR"
# Any free port works.
abfs server -p 50054 file-based -d "$SERVER_DIR"
```

### Run cacheman

git-pusher doesn't need cacheman, but writing the hashpaths below does.

```shell
# Creates and starts a cacheman systemd service for the new instance.
abfs instance create gitpusher-test
# Cacheman reloads the new config automatically.
abfs --instance gitpusher-test -s localhost:50054 -t 0 --disable-tls config -w
# Wait until cacheman is connected to the server.
abfs -i gitpusher-test cacheman remote-ok
```

### Write the config hashpaths

Write the client config that cacheman reads; otherwise cacheman logs errors
trying to read it:

```shell
abfs -i gitpusher-test edit -a config:.
abfs -i gitpusher-test cacheman wait
abfs -i gitpusher-test edit -a --stdin config:clients/configs << 'EOF'
# Applies to all clients
- select:
  config:
    manifest-scheme: https
    manifest-server: android.googlesource.com
    manifest-project-name: platform/manifest
    git-prefetching: false
    concurrent-uploads: 200
EOF
abfs -i gitpusher-test cacheman wait
```

Write the git-pusher config. This is where you choose the projects or the
manifest to push (see [Git-Pusher Configuration](#git-pusher-configuration)):

```shell
# Unquoted EOF so that $HOSTNAME is expanded.
abfs -i gitpusher-test edit -a --stdin config:git-pusher/default << EOF
name: default

pushers-count: 1

defaults:
  port: 8086
  max-remote-pushes: 5000
  max-projects-syncs: 1000

pushers:
  - name: $HOSTNAME

projects:
  - url: https://android.googlesource.com/platform/art
EOF
```

### Run git-pusher

It runs in the foreground until killed and logs a lot, so save the logs to a
file:

```shell
PUSHER_DIR=~/gitpusher-test
LOG_FILE=~/gitpusher.log
mkdir -p "$PUSHER_DIR"
abfs -s localhost:50054 -t 0 --lfs false --disable-tls git-pusher --storage-path "$PUSHER_DIR" |& tee "$LOG_FILE"
```

### Check git-pusher

Besides the logs, git-pusher serves a few HTTP endpoints on its port:

```shell
curl localhost:8086/info
```

Once dagsync is running for a project, you can validate and dump its state.
Take the project name from `/info`:

```shell
PROJECT=android.googlesource.com/platform/art
curl --get --data-urlencode "project=$PROJECT" localhost:8086/sync/validate
curl --get --data-urlencode "project=$PROJECT" localhost:8086/sync/dump
```

### Clean up

Stop git-pusher and the CAS server with Ctrl+C in their terminals, then run:

```shell
abfs -i gitpusher-test cacheman stop
abfs instance rm -f gitpusher-test
rm -rf ~/gitpusher-test ~/gitpusher.log ~/abfsserver-test
```
