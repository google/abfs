# ABFS / System Admin / GCP server garbage collection

Garbage collection removes objects that nothing needs anymore from the tables and the bucket of a [GCP server](GCP_SERVER.md). This page explains how it works, how to turn it on, and how to run, troubleshoot, and remove it. The exact rules, record formats, and server and cacheman mechanics are in the [collector design notes](../../shared/remote/servers/gcp/gc/README.md).

## How garbage collection works

Garbage collection is off by default. When it is on, three components take part:

* The collector, `abfs server gcp gc run`, is a job that runs one cycle at a time on a schedule, such as once a day.
* The servers, started with `--gc`, record which objects are used and keep a condemned object that a client uses again.
* The clients, with the client option `gc-keepalive`, keep their mounts and the content they wrote visible to the collector.

Each server stores, for every object it adds, a row in the Bigtable table `abfsgc` with the objects it links (its GC edges). A cycle reads every ref at one snapshot time, scans the `abfsgc` table, and marks in memory everything a root reaches. It does not read object content. The roots are the refs of all projects, the refs that clients write for mounts, workspaces, snapshots, and builds, cached map results within their retention, and every object written or used within the grace period `--grace` (default `72h`, and never less). See [Root classes](#root-classes).

The grace covers objects that are in use but not linked yet: an upload stores the children of a commit before the ref that links it, clients reuse hashes they hold, and a server records a use of an object at most once every 36 hours.

An unreachable object is not deleted in the cycle that finds it:

```
cycle N     mark; condemn: write list N, set marker N on each unreachable object
            a server that reads a marked object clears the marker (rescue)
cycle D     mark again; once the hold of list N has ended, delete each object that
            is still unreachable and still has marker N; write a delete record first
cycle D+8   delete the chunks of the objects deleted in cycle D, once the record
            is 7 days old (the undo window)
```

* The hold is `--grace` plus 16 hours at the default settings: 88 hours at `--grace 72h`. At one cycle a day, the objects of list N are deleted in cycle N+4, or in cycle N+5 when the list took more than about 8 hours to complete.
* The delete is a conditional write on the marker, so an object that a server rescued is not deleted.
* Large objects keep their content in chunks in the table `chunks` and in the bucket. The chunks are deleted 7 days after the delete record, so `gc undo` can bring an object back within that window.

Turn garbage collection on in three modes, each after the one before ran clean: `--dry-run` only reports, `--condemn` also marks, and `--delete` also deletes.

## Commands

All `gc` commands are subcommands of `abfs server gcp gc` and take `--project`, `--instance`, `--bucket`, `--db`, `--bt-instance`, and `--bt-app-profile` as the server does.

| Command | What it does | When to run it |
| --- | --- | --- |
| `abfs server gcp init --gc` | Creates the garbage collector tables and columns | Once, and with each new release before its servers start |
| `abfs server gcp --gc` (server flag) | Writes `abfsgc` rows, touches, rescues, and heartbeats; deletes nothing | On every server while garbage collection is on |
| `gc backfill` | Writes the `abfsgc` rows that objects lack or that have outdated edge rules | After every server runs with `--gc`, and after an upgrade of the edge rules |
| `gc run --dry-run` | Runs one cycle that only reports | Before condemn mode, and whenever you want a report |
| `gc run --condemn` | A dry run that also lists and marks the unreachable objects | On the job's schedule, after clean dry runs |
| `gc run --delete` | A condemn cycle that first deletes the objects whose hold has ended, deletes chunks, and removes expired refs | On the job's schedule, after clean condemn cycles |
| `gc undo` | Writes back what delete cycles deleted, from their delete records | After a wrong delete, with the delete job stopped |
| `gc walk` | Tells whether keys are in the checkouts of mounts, from object content | To explain a key that a client used after it was condemned |

## Where the data goes

| Data | Service |
| --- | --- |
| The GC edges of each object and its last touch | Bigtable table `abfsgc` |
| The condemn marker of an object | Bigtable family `objects:abfsgc` |
| The lease and cycle state of the collector | Spanner table `AbfsGcState` |
| The record of each condemned list: its completion time, the largest cache TTL of the servers, and the number of markers | Spanner table `AbfsGcLists` |
| Server heartbeats | Spanner table `AbfsGcServers` |
| Condemned lists and their `.live` objects | bucket, `abfsgc/condemned/default/` |
| Delete records | bucket, `abfsgc/deleted/default/` |
| Ref records | bucket, `abfsgc/refs/default/` |

## Resources and permissions

### Create the resources

With `--gc`, `abfs server gcp init` also creates the garbage collector resources: the Bigtable table `abfsgc`, the column family `abfsgc` of `objects`, and the Spanner tables `AbfsGcState`, `AbfsGcServers`, and `AbfsGcLists`. Running it again with `--gc` adds them to an existing deployment. `init` creates missing tables and does not change existing ones. The statements are in `shared/remote/servers/gcp/casdb/gcschema.sql`, and each can be applied again without effect.

Run it with the new release before you start servers of that release. A server with `--gc` checks `AbfsGcState` and `AbfsGcServers` at start and refuses to start without them. When `AbfsGcLists` is missing, the condemn and delete modes fail with an error that names `init --gc`, and a dry run reports the error in `delete.plan_error`. The `gc` commands refuse to run without the garbage collector resources.

A server with `--gc` rescues condemned objects with conditional writes, so its app profile must use single-cluster routing and allow single-row transactions. At start it checks this with one conditional write and stops when Bigtable refuses it. The default app profile of an instance created with one cluster allows them. For another profile, run:

```sh
gcloud bigtable app-profiles update <profile> --instance=<bt-instance> --route-to=<cluster> --transactional-writes
```

Multi-cluster routing cannot allow them.

### Collector app profile

The scans and writes of the collector are batch work. Give the `gc` commands their own Bigtable app profile with single-cluster routing, single-row transactions, and low priority, and pass it with `--bt-app-profile`. The servers keep their own profile at high priority.

```sh
gcloud bigtable app-profiles create abfs-gc --instance=<bt-instance> --route-to=<cluster> --transactional-writes --priority=PRIORITY_LOW --description="ABFS GC collector"
```

`gc backfill`, `gc run`, and `gc undo` read the profile at start. `gc run --delete` fails before it scans when the profile cannot be read or lacks one of these settings. The other modes and commands only warn. Every report records the profile in `app_profile`.

With `--gcp-client-metrics` (off by default, as on the server), the `gc` commands export the metrics of the client libraries, so the attempt latencies and retries of the collector show per app profile in Cloud Monitoring.

### Collector permissions

The service account that runs the `gc` commands needs:

| Permission | Granted by | Needed for |
| --- | --- | --- |
| Read and write of `AbfsGcState`, `AbfsGcServers`, `AbfsGcLists`, and `Refs`, read of `Projects`, DML deletes | `roles/spanner.databaseUser` on the database | the lease, the heartbeats, the list records, ref removal |
| `bigtable.tables.readRows`, `bigtable.tables.mutateRows` | `roles/bigtable.user` | scans, markers, conditional deletes, and the conditional write probe |
| `bigtable.appProfiles.get` | `roles/bigtable.user` | the app profile check at start; delete mode fails without it |
| `bigtable.clusters.list` | `roles/bigtable.user` | the cluster count |
| `monitoring.timeSeries.create` | `roles/bigtable.user`, also in `roles/storage.objectUser` | client library metrics (`--gcp-client-metrics`) |
| `storage.objects.get`, `list`, `create`, `delete`, `update` | `roles/storage.objectUser` on the bucket | lists and records, generation reads and chunk deletes, the `chunks-done` flag, and the `abfs-undo` stamp |
| `storage.buckets.get` | not in `roles/storage.objectUser`; `roles/storage.legacyBucketReader` on the bucket, or a custom role | the versioning, retention, and hold checks of the chunk step |

Role contents: [Bigtable roles](https://docs.cloud.google.com/iam/docs/roles-permissions/bigtable) and [Cloud Storage roles](https://docs.cloud.google.com/iam/docs/roles-permissions/storage). A missing permission on a delete check refuses the deletes of the cycle and names the permission. Without `storage.buckets.get`, the chunk step deletes no chunks.

Run `gc undo` with this service account too. It takes the lease and writes rows and bucket metadata, so a read-only identity, such as one with `roles/storage.objectViewer`, cannot run it. From a workstation, have the Application Default Credentials impersonate the account, which needs `roles/iam.serviceAccountTokenCreator` on it:

```sh
gcloud auth application-default login --impersonate-service-account=<collector-service-account>
```

## Enable garbage collection

Garbage collection is off unless it is turned on, on the servers and on the clients. Turn it on in this order:

1. Run `abfs server gcp init --gc` to add the garbage collector resources (see [Create the resources](#create-the-resources)).
2. Restart every server with `--gc`. From then on, each new object gets its `abfsgc` row.
3. Run `abfs server gcp gc backfill` for the objects added before (see [Fill the abfsgc table](#fill-the-abfsgc-table)). Start it after the last server was restarted with `--gc`.
4. Turn on the client option `gc-keepalive`, for all clients at once in the central client configuration (`abfs edit config:clients/configs`, see the [System Admin doc](README.md)) with `gc-keepalive: true` under `config:`, or per client with `abfs config`. Set it in the configuration that cacheman starts from as well as in the one the mounts start from. Mounts started after the change rewrite their mount ref every 15 minutes and send the hashes of what they hold to the server every 18 hours.
5. Run `abfs server gcp gc run --dry-run` on the job's schedule while seeding and builds run (see [Dry run](#dry-run)). Each report must show no `replicas.warnings`, no `consistency.missing_gc_rows`, and no `objects.outdated_rows`. Check the dangling edges and roots.
6. When the dry runs are clean, run `abfs server gcp gc run --condemn` on the same schedule instead (see [Condemn mode](#condemn-mode)).
7. Prepare delete mode: a Bigtable instance with one cluster, the [collector app profile](#collector-app-profile), the [collector permissions](#collector-permissions), and a bucket with versioning off, no retention policy, and no default event-based hold.
8. When the condemn cycles have run clean for a week or more under real use, check the last condemn reports:
   * `app_profile.problems` is empty;
   * the `delete.plan` counts per type and their samples are explained;
   * `live_mounts.without_keepalive` and `live_mounts.without_local_write_check` are 0;
   * `condemn.cleared` and `previous_list` show no rescued or live key without an explanation (see [Explain a key](#explain-a-key)).

   Then run `abfs server gcp gc run --delete` on the same schedule instead (see [Delete mode](#delete-mode)), starting with the first of the [delete type stages](#delete-type-stages). The other [delete checks](#delete-refusals), such as the cluster count and the link validation of the servers, run only in delete mode. A failed one shows first in the first delete cycle, which lists it in `delete.refused`, only condemns, and exits 4. The first deletes come a hold after the first complete list: at daily cycles, 4 cycles later, or 5 when a cycle takes more than about 8 hours to complete its list.

Snapshots taken before `gc-keepalive` was on have no snapshot ref. The first delete cycles delete each one that no named workspace holds, together with the work tree content that only it holds. Before the first delete cycle, have users restore every such snapshot they want to keep into a spare workspace, such as a new `--tmp-ws` mount, with `abfs ws snapshot --restore <hash> <path>`, which writes its ref. A restore replaces the work tree at `<path>`, so never restore into a workspace with work in it.

To turn garbage collection off, see [Disable garbage collection](#disable-garbage-collection).

### Fill the abfsgc table

A server with `--gc` writes the `abfsgc` row of each object it adds. Objects added before that, or while garbage collection was off, have none. `gc backfill` scans the `objects` table and writes the missing rows and the rows whose edge rules are outdated for their object type. It reads every such object that is not a blob.

```sh
abfs server gcp gc backfill --project <project> --instance <spanner-instance> --bucket <bucket> [--dry-run] [--rate 2000] [--shards 16]
```

* Each row it writes carries the time of the object row, so `--grace` counts from the upload of the object, not from the backfill.
* `--dry-run` only counts the rows to write. `--rate` limits the object rows scanned per second (0 means no limit).
* The scan can stop at any time. It prints a key to continue from with `--start`. Running it again skips the rows that are already current.
* Do not run it while delete cycles run: stop the collector job, or run the collector without `--delete`, until the backfill has finished. A delete cycle checks that each object written during its scan has an `abfsgc` row, which only a server with `--gc` writes. A backfill that writes such a row in between hides a server without `--gc`.

## Run the collector

`gc run` takes exactly one of `--dry-run`, `--condemn`, and `--delete`. It writes a JSON report as one line to stdout or to `--report`, and logs a one-line summary. The fields of the report are listed in the [design notes](../../shared/remote/servers/gcp/gc/README.md#report).

Only one collector runs at a time: a cycle takes a lease in `AbfsGcState`, and the command fails while another process holds it. The collector does not take the schedule as a setting. A late or missed cycle delays only its own deletes.

### Dry run

```sh
abfs server gcp gc run --dry-run --project <project> --instance <spanner-instance> --bucket <bucket> [--report gc-report.json] [--explain <key>[,<key>]]
```

A dry run deletes and marks nothing. It writes only the `AbfsGcState` row and removes old rows of `AbfsGcServers`. It warns about each live server whose settings break the timing rules, and when `--grace` is shorter than the largest cache TTL of the servers plus the longest push (3 hours). The warnings are in `replicas.warnings` and the log, and the condemn and delete modes refuse to run with any of them.

The report counts refs and roots per class, objects and edges per type with samples of unreachable keys, dangling edges and roots, map rows, and the objects without an `abfsgc` row. Objects without a row that were written during the scan are counted separately in `too_new`; they are not an error. `delete.plan` shows what a delete cycle would remove now. The sections `live_mounts`, `workspaces`, and `snapshots` count the pins of clients, with up to 20 samples per count that name the host and user.

### Root classes

| Class | Roots | Retention |
| --- | --- | --- |
| Source | every ref outside the classes below, such as branches, tags, and `HEAD`; `abfs/project-status`, `abfs/pushed-packs`, `config`, and `acl` are counted separately | while the ref exists |
| Workspaces | `refs/abfs/ws/...` of the project `abfs-meta`, and the revisions of the pinned manifest of the mount each snapshot was taken from | while the ref exists |
| Snapshots | `refs/abfs/snapshot/...` of `abfs-meta`, and the revisions of the pinned manifest of the mount each snapshot was taken from | 30 days since the ref was written |
| Mounts | `refs/abfs/mount/...` of `abfs-meta`, and for live mounts the revisions of their pinned manifests | while the client rewrote the ref within 14 days; an ended mount until its unmount ref passes `--retention`, or 14 days after its last write, whichever comes first |
| Unmount records | `refs/abfs/unmount/...` of `abfs-meta`: the unmount details and the mount details they link | `--retention` since the ref was written |
| Builds | `refs/abfs/build/...` and `refs/abfs/build-start/...` of `abfs-meta` | `--retention` (default `720h`) since the ref was written |
| Eval map rows | the request and the result | `--retention` since the row was written or used |
| Deep tree and digest map rows | the request and the result | while the tree of the request is reachable |
| LFS map rows | the request and the result | always |
| Recent objects | objects whose `abfsgc` row was written or touched within `--grace` before the snapshot | `--grace` |
| Empty objects | the empty file and the empty directory, which every server writes at start | always |

Map rows with request types not listed are kept. A ref past its retention is not a root, and delete mode removes it (see [Ref removal](#ref-removal)).

A mount ref without an unmount ref of the same name is a live mount. `abfs unmount` writes the unmount ref, which ends the mount: an ended mount keeps only its mount details and counts in none of the `live_mounts` checks. A mount that ended without `abfs unmount`, such as a crashed client or a deleted pod, stays live for 14 days after its last ref write (see [Stale live mounts](#stale-live-mounts)). A workspace keeps the revisions of its mount through its workspace ref, so ending the mount does not affect it.

### Condemn mode

```sh
abfs server gcp gc run --condemn --expected-replicas <hosts> --project <project> --instance <spanner-instance> --bucket <bucket> [--report gc-report.json] [--explain <key>[,<key>]]
```

A condemn cycle runs a dry run, then writes the list of the unreachable objects to the bucket and sets a marker on each one that does not already have the marker of a complete list. It deletes nothing. It also clears the markers of objects that are live again, so they get a full hold when they are condemned again. A cycle that stops midway leaves markers without a complete list record, and the next cycle writes them again. The report section `condemn` counts the objects marked, per type, and their bytes. The cycle refuses when its report is not clean (see [Condemn refusals](#condemn-refusals)).

`--expected-replicas` counts host names, not processes, because each server process writes its own heartbeat row (`<host>-<random>`):

* VMs keep their host names over a restart. On Kubernetes, run the servers as a StatefulSet, so that a restarted pod keeps its name. A Deployment pod gets a new name, so a crashed pod counts as one more host for about 11 minutes, and a cycle in that time refuses to condemn and to delete.
* For a fleet whose size changes, such as an autoscaled one, pass `--min-replicas` instead: the autoscaler minimum minus the servers a disruption budget lets stop at once. Leave `--max-replicas` unset, since a stopping server keeps its heartbeat until it stopped, so a rollout can show more live hosts than the autoscaler maximum.
* Give each server enough time to stop: the time the platform allows before it kills a server must cover the server's own drain plus 10 seconds to write its buffered touches and 30 seconds to record its stop.

### Delete mode

```sh
abfs server gcp gc run --delete --expected-replicas <hosts> --project <project> --instance <spanner-instance> --bucket <bucket> --bt-app-profile abfs-gc [--report gc-report.json] [--delete-types <type>[,<type>]] [--deadline <duration>]
```

A delete cycle runs a condemn cycle that first deletes what earlier cycles condemned, whose hold has ended, and that is still unreachable. In order, it:

1. runs the checks of a condemn cycle; a condemn refusal stops the whole cycle;
2. removes the refs past their retention (see [Ref removal](#ref-removal));
3. runs the delete checks; when one fails, it lists the reason in `delete.refused` and continues as a condemn cycle;
4. deletes the chunks of the delete records past the undo window (the chunk step), even in a cycle whose deletes were refused;
5. deletes the map rows and then the objects, each object after its parents, and writes a delete record to the bucket before each batch;
6. condemns what is still unreachable and completes its list.

A crashed or stopped delete cycle needs no cleanup: the next cycle plans again from the markers.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--expected-replicas`, `--min-replicas`, `--max-replicas` | | As in condemn mode; one of the first two is required |
| `--delete-types` | every type | Object types, separated by commas, that the cycle may delete. Others are kept, with every object they link |
| `--accept-mounts-without-keepalive` | off | Delete blobs, trees, and eval objects while live mounts run without `gc-keepalive`; the check then only warns |
| `--deadline` | no limit | The time from the start of the command by which the run must end, such as the `activeDeadlineSeconds` of its Kubernetes Job; longer than 10 minutes |
| `--retention` | `720h` | As in the dry run; delete mode removes the build, build-start, and unmount refs and the eval map rows past it |
| `--gcp-client-metrics` | off | Export the client library metrics to Cloud Monitoring |

Only `--delete` takes `--delete-types`, `--accept-mounts-without-keepalive`, and `--deadline`. The other modes reject them.

#### Time budget

A cycle that runs as a Job with a deadline must write its list before the Job is stopped. Set `--deadline` to the deadline of the Job. The chunk and delete steps then stop in time to condemn and complete the list. Keys not sent keep their markers and are deleted by a later cycle, and the run exits 7. A backlog larger than one run, as in the first delete cycles on an old store or after `--delete-types` was widened, takes several cycles: the sum of `delete.step.not_sent` and `delete.step.blocked` falls from one cycle to the next. When it does not, the store gets more garbage a day than one run deletes, about 2,000 objects per second of budget, and the Job needs a longer deadline.

### Delete type stages

Widen `--delete-types` from the top of the graph down, so that each stage deletes what the stage before set free. Each stage keeps the types of the stage before and adds new ones. Move to the next stage after clean cycles:

1. `commit`, `tag`, `symref`, `project-status`, `pack-files`, `build-info`, `build-request`, `build-result`, `build-start`, `mount-details`, `unmount-details`, `ws-snapshot`, `index-snap-object`, `lfs-request`, `lfs-result`, `deeptree-request`, `digestmap-request`, `digestmap`;
2. then also `tree`, `deeptree`, `eval-response`, `eval-request`, `env-vars`, `patch`;
3. then also `blob`, which is every type, as without the flag.

`blob`, `tree`, `eval-request`, and `eval-response` need every live mount on `gc-keepalive` with a cacheman that checks local writes (see [Client cache checks](#client-cache-checks)). A map row is deleted only when its request and its result are of allowed types, or have no `abfsgc` row.

### Ref removal

Each delete cycle that passes the condemn checks removes the refs that were past their retention at its snapshot:

| Class | Removed when not written within |
| --- | --- |
| mount refs | 14 days; the ref of an ended mount is also removed together with its unmount ref |
| build, build-start, and unmount refs | `--retention` |
| snapshot refs | 30 days |

It first writes them to `abfsgc/refs/default/<cycle>` in the bucket, as JSON, and removes each ref only while it still has the update time and target of the snapshot. A ref record is kept for about 25 days at the defaults. To put a ref back while its target exists, send its line again. This writes a new update time, so the ref is a root for its whole retention. With ACLs, the operator needs write access to the ref's project (`abfs-meta` for client refs):

```sh
echo "<target> <ref>" | abfs test-client put-ref -s <host> -p <project>
```

### Exit status

`gc run` writes the report, then exits with the status of the first cause in this table. A dry run exits 0, 1, or 2.

| Status | Cause | Modes |
| --- | --- | --- |
| 0 | Nothing refused, stopped, or skipped | all |
| 1 | The cycle failed: flag values the command rejects, such as a flag of another mode, app profile, backend, lease, a list not completed (`condemn.not_completed`), or the report could not be written | all |
| 2 | A flag did not parse, such as an unknown flag or a value of the wrong type; the usage is on stderr, and no cycle ran and no report was written | all |
| 3 | The cycle refused to condemn (`condemn.refused`) | condemn, delete |
| 4 | The cycle refused to delete and only condemned (`delete.refused`) | delete |
| 5 | A worker error stopped the delete step (`delete.step.error`); the next cycle deletes the keys it did not reach | delete |
| 6 | The chunk step deleted no chunks of a delete record past the undo window (`delete.chunks.skipped`, `records_skipped`), could not list the records (`list_failed`), or left a record without its flag a day past the undo window (`unflagged`; the cause is in `errors`, `error_sample`, `record_errors`, `delete_refused`, or `unknown_depot`) | delete |
| 7 | The time budget of `--deadline` ran out before the chunk step or the delete step finished (`delete.budget.out_of_time`); the cycle condemned and completed its list, and the next cycle continues | delete |

A chunk step that skips while every record is younger than the undo window, as in the first 7 days of delete mode, exits 0.

### Sizing

The collector holds the graph in memory: about 35 bytes per object, 4 bytes per edge, and 16 bytes per map row (`keys_bytes`, `edges_bytes`, and `map_rows_bytes` in the report). The heap grows to about twice that unless `GOMEMLIMIT` is set to about 1.2 times it. A table of 10^8 objects, 2x10^9 edges, and 10^7 map rows needs about 12 GB of data: give the job 16 GB with `GOMEMLIMIT=14GiB`, or about 24 GB without it. A delete cycle also holds up to 10 million keys of old delete records during its chunk step, about 0.4 to 0.75 GB.

Planning figures, on one Bigtable node with autoscaling to 3:

* A condemn or delete cycle over about 71 million objects takes about 7 to 14 minutes.
* The delete step removes at most 2,000 objects per second: 10^6 candidates take at least about 8 minutes. A dropped branch of 10,000 commits needs about 10,000 levels and an estimated 13 to 20 minutes.
* A delete cycle reads one row per object written during its scan. A seed or a large git-pusher catch-up during the scan can make the cycle fall behind and refuse its deletes; deletes resume in a later cycle with fewer writes.
* The delete records hold the deleted rows, about 3 KB per object, for about 14 days: at 5 million deleted objects a day, about 15 GB a day and 210 GB in all. Deleted chunks are billed for the 7 days of the undo window.

## Troubleshooting

### Condemn refusals

A cycle condemns only when its own report is clean. Otherwise it writes no marker and no list, lists the reasons in `condemn.refused`, and exits 3. It refuses when:

* `replicas.warnings` has a warning (see [Server warnings](#server-warnings));
* the number of distinct host names among the live servers (`replicas.hosts`) differs from `--expected-replicas`, or is outside `--min-replicas` and `--max-replicas` (see [Condemn mode](#condemn-mode));
* the consistency check did not run, or found objects without an `abfsgc` row: a server ran without `--gc`. The cycle first deletes the list records of earlier cycles (`condemn.records_cleared`), so no old marker counts for a delete. Find the server, restart it with `--gc`, and run the backfill;
* `abfsgc` rows have outdated or newer edge rules (`objects.outdated_rows`, `objects.newer_rows`): run the backfill, or upgrade the collector;
* `live_mounts.errors`, `workspaces.errors`, or `snapshots.errors` is not 0: a pin that could not be read may hide commits that a mount needs;
* a root in the classes `source`, `project-status`, `pushed-packs`, `config`, `acl`, `workspace`, `snapshot`, `mount`, or `permanent` has no `abfsgc` row. Dangling `pinned-revisions` roots, for example of projects a mount skipped with `--ignore-missing-projects`, do not refuse; check them in `dangling_revisions`.

### Server warnings

A dry run warns, and condemn and delete cycles refuse, when a server that may have run within the grace breaks a rule. The collector reads each server's settings from its heartbeat row.

| Warning | What to do |
| --- | --- |
| A touch interval of 0 or longer than half of `--grace` | Run the server with the default `--gc-touch-interval`, or raise `--grace` |
| A cache TTL of 0 | Run the server with the default `--cache-ttl` |
| GC rules older than the collector's | Upgrade the server, or stop it |
| `--grace` shorter than the largest cache TTL of the servers plus the longest push (3 hours) | Raise `--grace`, or lower the servers' cache TTL |
| No server wrote a heartbeat within the grace | Check that the servers run with `--gc` and can write to `AbfsGcServers` |

A warning about a server that has stopped clears once it stopped `--grace` plus a minute ago.

### List not completed

A condemn or delete cycle that exits 1 with `condemn.not_completed` wrote its markers but did not complete its list, so they do not count for a delete yet. A later cycle writes them again. The reasons name a server that may have run within the grace before the snapshot and that runs without `--gc`, has a cache TTL of 0, or follows an older version of the GC rules, or say that no server wrote a heartbeat row. Fix the server as for a [server warning](#server-warnings). The next cycle whose window no longer contains it completes its list.

### Chunk step skipped

A delete cycle that exits 6 deleted no chunks, or left a delete record without its flag. Check `delete.chunks`:

* `skipped` names a bucket setting: turn off Object Versioning, remove the retention policy, or turn off the default event-based hold. When it says the bucket settings cannot be read, grant `storage.buckets.get` (see [Collector permissions](#collector-permissions)).
* `list_failed`: the collector could not list the records; check its access to the bucket.
* `delete_refused`: the bucket refused a chunk delete, usually because of the retention of that object, which the collector cannot check in advance.
* `record_errors` and `error_sample` name a record whose keys could not be read; `unknown_depot` counts chunks in a chunk store the collector does not know.

The records wait for the next cycle, so the chunks are deleted once the cause is fixed.

### Delete refusals

Each reason in `delete.refused` stops the deletes of that cycle only. The cycle still condemns and completes its list, and exits 4. A cycle with no list past its hold deletes nothing and refuses nothing.

| Reason | What to do |
| --- | --- |
| The list records in `AbfsGcLists` cannot be read | Check the collector's access to Spanner, and that `init --gc` created `AbfsGcLists` |
| A server of an older version of the GC rules may have run within the grace | Stop it; deletes wait until it stopped `--grace` plus a minute ago |
| A server runs without link validation | Restart it without `--no-link-validation` |
| A server's settings break the timing rules | Fix the setting; deletes wait until the server with the old setting stopped `--grace` plus a minute ago |
| `--grace` is shorter than the largest cache TTL of the servers in the window plus the longest push | Raise `--grace`, or lower the servers' cache TTL; deletes wait until the server with the longer TTL stopped `--grace` plus a minute ago |
| The number of live server hosts does not match, on the second read of the servers | As for a [condemn refusal](#condemn-refusals) |
| The Bigtable instance has more than one cluster, or its clusters cannot be listed | Delete mode needs an instance with one cluster: conditional writes sent to different clusters can both succeed |
| The app profile refused a conditional write, or the probe failed | Use a profile with single-cluster routing and single-row transactions; check the [collector permissions](#collector-permissions) |
| The removal of expired refs failed | The next cycle tries again |
| Live mounts run without `gc-keepalive`, with a cacheman that does not check local writes, or with a keep-alive interval too long for the grace | See [Client cache checks](#client-cache-checks) |
| Objects written during the consistency scan have no `abfsgc` row; the reason names up to 10 of them | A server without `--gc` writes to the store; find and stop it |
| The `abfsgc` rows of the objects written during the consistency scan cannot be read | Check the collector's access to Bigtable and the load of its app profile; the next cycle checks again |
| Only some of the objects written during the consistency scan were checked | Nothing; deletes resume in a later cycle with fewer writes during its scan |

A crash, an out-of-memory kill, a preemption, a pause, or a lost touch of a server does not refuse deletes. A server records lost touches in its heartbeat row and counts them in `abfs.gcp.gc.touches`. Alert on them: a lost touch can make a condemn mark an object that is still used, which its next read then rescues.

### Client cache checks

A client cache can hold the only copy of content a client wrote, such as build outputs equal to an old, unreachable blob. A cacheman with `gc-keepalive` keeps such content out of eviction until a server confirms it holds the object, and pushes it when the server lacks it. When `--delete-types` allows blobs, trees, eval requests, or eval responses, a delete cycle refuses its deletes while:

* a live mount runs without `gc-keepalive`, or with one of its intervals `0` (`live_mounts.without_keepalive`). Turn `gc-keepalive` on as step 4 of [Enable garbage collection](#enable-garbage-collection) says. `--accept-mounts-without-keepalive` turns this check into a warning, and content that such mounts wrote and their cache evicted is then lost once deleted;
* a live mount with `gc-keepalive` runs with a cacheman that does not check local writes (`live_mounts.without_local_write_check`): an older cacheman, or one started with `gc-keepalive` off. Upgrade cacheman or restart it with `gc-keepalive` on, then restart the mount;
* a live mount touches its objects less often than the grace allows (`live_mounts.touch_interval_too_long`). At the defaults the limit is about 30 hours, and the keep-alive interval of 18 hours fits it.

### Stale live mounts

A mount that ended without `abfs unmount`, such as one of a deleted pod, counts as live for 14 days after its last mount ref write and refuses deletes that long. The refusal names at most 3 such mounts and `live_mounts.samples` at most 20. To list all of them, query the refs in Spanner (read access to the database is enough) with the rule of the collector: a mount ref of `abfs-meta`, written within `--mount-idle` (`settings.mount_idle_hours`, 336 by default; use it for both `336`), without an unmount ref of the same name in the same project. Then read the mount details of each:

```sh
gcloud spanner databases execute-sql <db> --instance=<spanner-instance> --priority=low --format=json --sql="
  SELECT p.Host, m.Ref, m.Target, m.UpdateTime, TIMESTAMP_ADD(m.UpdateTime, INTERVAL 336 HOUR)
  FROM Refs AS m JOIN Projects AS p ON p.ProjectId = m.ProjectId
  WHERE p.Project = 'abfs-meta' AND STARTS_WITH(m.Ref, 'refs/abfs/mount/') AND m.Target IS NOT NULL
    AND m.UpdateTime > TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 336 HOUR)
    AND NOT EXISTS (SELECT 1 FROM Refs AS u WHERE u.ProjectId = m.ProjectId AND u.Target IS NOT NULL
      AND u.Ref = CONCAT('refs/abfs/unmount/', SUBSTR(m.Ref, 17)))
  ORDER BY m.UpdateTime" | jq -r '.rows[] | join(" ")' > live-mounts.txt
while read -r host ref details updated until; do
  abfs test-client get-object --blob=false "$details" | tr '\0' '\n' | tail -n 1 |
    jq -rs --arg m "$host $ref $details $updated $until" '.[0] // {} | .Config as $c | [$m, .HostName, .UserName,
      .StartTime, "keepalive=\($c.GCKeepAlive == true and $c.GCKeepAliveRefInterval > 0 and $c.GCKeepAliveTouchInterval > 0)",
      "touch=\(($c.GCKeepAliveTouchInterval // 0) / 3600e9)h", "local_write_check=\(.GCLocalWriteCheck == true)"] | join(" ")'
done < live-mounts.txt > live-mount-details.txt
```

Each line of `live-mount-details.txt` is one live mount, oldest ref write first: the server name the ref is stored under, the mount ref, its mount details, the last write of the ref, and the time the mount stops counting as live, then the host, user, and start time of the client and the fields of the [client cache checks](#client-cache-checks). `keepalive=false` counts in `without_keepalive`, `keepalive=true` with `local_write_check=false` in `without_local_write_check`, and a touch interval over the limit in `touch_interval_too_long`. An empty host, user, and start time mean that the mount details could not be read.

When the client of a mount is gone permanently, end the mount as `abfs unmount` would, with an unmount ref of the same name that points at the same mount details. Copy the lines of these mounts to `gone.txt` and write their unmount refs, once for each server name in the first column:

```sh
awk -v h=<server> '$1 == h {sub("^refs/abfs/mount/", "refs/abfs/unmount/", $2); print $3, $2}' gone.txt |
  abfs test-client put-ref -s <server> -p abfs-meta
```

Run the `abfs` commands with a client configuration that reaches the servers of the store. With ACLs, write access to `abfs-meta` is needed. The next cycle counts these mounts as ended (`refs.mount.ended`). Do this only for a mount whose client no longer runs: an ended mount pins no revisions and is not counted in the checks, so content that only its cache holds can be deleted.

### Explain a key

A key that a server rescued, or that a condemn cycle found live again, needs an explanation, such as a ref moved back to an old target, a touch since the condemn, or a read by a client. A key without one points to a root that the mark misses.

* `--explain <key>[,<key>]` on `gc run` adds an `explain` section with, per key: whether it has an `abfsgc` row and its type, whether it is reachable, the root that reached it first (`first_root`), the write and touch times of its `abfsgc` row, and the cycle number of its condemn marker.
* A condemn cycle writes the keys that had a marker and are live again to `abfsgc/condemned/default/<cycle>.live`, gzipped JSON lines with the key, its type, the root that reached it first, and the marker it had. `condemn.live_list` names the object. The report section `previous_list` counts the keys of the previous list that are still unreachable, live per root class, and rescued.
* Each server logs every rescue with the call, the client address, and the client version (see [Rescue log](#rescue-log)). Each sample in `delete.step.not_matched` should have a rescue log line.
* `gc walk` tells whether keys are in the checkouts of mounts, from object content. It does not read the `abfsgc` table, so it finds a key under an `abfsgc` row that lacks an edge, which `--explain` cannot:

  ```sh
  abfs server gcp gc walk --mount-details <hash>[,<hash>] --key <key>[,<key>] --project <project> --instance <spanner-instance> --bucket <bucket>
  ```

  It prints, per key, `inside` with its type, the first path that reached it, the pinned revision, and the mount details, or `outside`. For a chroot mount, pass the mount details of the parent mount too. It fails when the walk is incomplete, and a key reported `outside` may then be inside. It writes nothing. See [gc walk](../../shared/remote/servers/gcp/gc/README.md#gc-walk) for what it follows.

### Undo

`gc undo` writes back every object and map row that the delete cycles in a range deleted, from their delete records. It restores everything those cycles deleted, not only the wrong objects. What is still garbage is condemned again after `--grace` and deleted a hold later.

The undo window is 7 days, counted for each key from the newest delete record that names it. Within the window, the undo restores the object with its chunks. After that, the chunk step has deleted the chunks: an undo then restores only the objects whose content is inline (up to 32 KiB, most trees and commits) and the map rows, while the records exist, about 14 days.

1. Stop the delete job.
2. Run the undo from the first wrong cycle through the last cycle that ran. A later cycle can delete the children of an object that an earlier cycle deleted, so an undo of one cycle alone can miss them:

   ```sh
   abfs server gcp gc undo --cycle <n> [--through <m>] --project <project> --instance <spanner-instance> --bucket <bucket> --bt-app-profile abfs-gc
   ```

3. When it reports objects blocked by a child (`blocked_by_child`), undo the cycle it names too, or run the same undo again. The command fails while anything was not restored. Run a failed undo again, or the chunks it kept for an object it did not finish stay in the store permanently.
4. Undo restores no refs. It prints every ref record up to `--through` as a `ref record:` line, including those of cycles long before `--cycle`. Put back the refs that were removed by mistake with `test-client put-ref` (see [Ref removal](#ref-removal)).
5. Fix the cause of the wrong delete before the delete job runs again.

The undo fails when a cycle in the range has pruned records. It restores no object, and nothing that links it, whose chunk is gone (`missing_chunks`). Objects restored with a child that no record names are counted in `absent_child`. Most of these are expected, since a build-info or build-start can be written without the logs and trees it names.

Bigtable backups play no part in this. They are disaster recovery for the loss of a table, on a schedule of their own. Restoring one loses every write since the backup.

## Upgrading

* Run `init --gc` of the new release before you start its servers.
* Use the same or a newer release for the collector than for the servers. An `abfsgc` row with an object type the collector does not know, or with newer edge rules, stops the condemn.
* Each server records the version of the GC rules it follows in its heartbeat row. A collector refuses to delete while a server of a lower version may have run within the grace, and does not complete its list while such a server may have run within the grace before its snapshot. So after an upgrade that raises the version, deletes start once no server of an older version ran within the grace and a list completed after that has passed its hold.
* When a release raises the edge rules of an object type, the dry run counts the old rows in `objects.outdated_rows` and warns about each server that still writes them. Run `gc backfill` again once the last server is upgraded. It rewrites only the rows of the types whose rules changed.
* Raise `--grace` only with care. Run condemn cycles instead of delete cycles until the increase has passed since the last cycle with the old grace, since a delete cycle with a larger grace needs heartbeat rows that earlier cycles may have removed. Lowering it needs no wait.

## Disable garbage collection

Stop the collector job, restart the servers without `--gc`, and turn `gc-keepalive` off. A server without `--gc` reads and writes only what a server without garbage collection does, and a client without `gc-keepalive` sends nothing extra. The garbage collector resources can stay in place.

Before you turn it on again, [remove garbage collection](#remove-garbage-collection) and follow the steps of [Enable garbage collection](#enable-garbage-collection) from step 1. Objects added while it was off have no `abfsgc` row. Markers that condemn cycles wrote stay on their rows while it is off, and servers without `--gc` do not rescue them, so a marked object used while it was off keeps a marker whose hold may have ended.

When the state stays, the collector covers the case in which objects were added while it was off. A condemn or delete cycle that finds an object without an `abfsgc` row deletes the list records of earlier cycles before it writes any marker (`condemn.records_cleared`), so no old marker counts for a delete. For that, run one condemn cycle after step 2 and before the backfill; it refuses because of the missing rows. The collector cannot detect an off period in which no object was added.

## Remove garbage collection

Removal deletes the garbage collector resources and all their state, the delete records included, so `gc undo` is impossible afterwards. The chunks of delete records without the `chunks-done` flag stay in the bucket and the `chunks` table permanently. Refs and snapshot refs stay. Without garbage collection, a snapshot ref is an ordinary ref.

1. Stop the collector job and let a running `gc backfill` finish. `SELECT LeaseExpiry FROM AbfsGcState` must return no time in the future.
2. Restart every server without `--gc`. Wait until no server with `--gc` is live, 11 minutes 30 seconds at the default heartbeat. This query must return 0:

   ```sh
   gcloud spanner databases execute-sql <db> --instance=<spanner-instance> --sql="SELECT COUNT(*) FROM AbfsGcServers WHERE StoppedAt IS NULL AND LastSeen > TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 12 MINUTE)"
   ```

3. Turn `gc-keepalive` off in the configurations where step 4 of [Enable garbage collection](#enable-garbage-collection) turned it on. A mount keeps it until it is mounted again, and cacheman keeps its local write check until it restarts.
4. Delete the column family `abfsgc` of `objects`, the table `abfsgc`, and the collector app profile. gcloud cannot delete a column family, so use `cbt`. When `objects` has deletion protection, turn it off for the family delete and on again afterwards.

   ```sh
   cbt -project <project> -instance <bt-instance> deletefamily objects abfsgc
   gcloud bigtable instances tables delete abfsgc --instance=<bt-instance> --quiet
   gcloud bigtable app-profiles delete abfs-gc --instance=<bt-instance> --force --quiet
   ```

   A deployment that manages its Bigtable tables with a tool such as Config Connector or Terraform removes the family, the table, and the profile there instead, or the tool creates them again.
5. Drop the Spanner tables. Spanner backups keep them until the backups expire.

   ```sh
   gcloud spanner databases ddl update <db> --instance=<spanner-instance> --ddl='DROP TABLE IF EXISTS AbfsGcLists; DROP TABLE IF EXISTS AbfsGcServers; DROP TABLE IF EXISTS AbfsGcState'
   ```

6. Delete the bucket objects. On a store where no condemn or delete cycle ran, the prefix is empty, and the command exits 1 with `matched no objects`.

   ```sh
   gcloud storage rm --all-versions "gs://<bucket>/abfsgc/**"
   ```

7. Remove the roles of a separate collector account (see [Collector permissions](#collector-permissions)). Keep those of the server account.

After the removal, `objects` has the families `data` and `meta`, the instance has the tables `chunks`, `maps`, and `objects`, the database has no `AbfsGc` table, and a server without `--gc` starts and reads the store. Do not undelete the table `abfsgc` to turn garbage collection on again, since its edges are stale.

## Server-side behavior

With `--gc`, the server records which objects are used and keeps condemned objects that clients use again. Nothing in the server deletes data. Without `--gc`, none of this happens.

### Server flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `--gc` | off | Run the server side of the garbage collector. It needs the resources of `abfs server gcp init --gc`. Off, the server reads and writes only what a server without garbage collection does |

With `--gc`, the server:

* writes the `abfsgc` row of each new object before its object row, one Bigtable write per upload; a failed write fails the upload;
* reads the marker with every object row it reads and clears it when the object is used (a rescue);
* records a use of each object and map row at most once every 36 hours (a touch), in batches;
* reads cached object headers and content again from Bigtable after the cache TTL of 6 hours, so every server sees a marker long before the object is deleted;
* writes a heartbeat row to `AbfsGcServers` every 5 minutes. A server that cannot write its first heartbeat within a minute fails to start, and a server whose last successful heartbeat is older than 10 minutes 30 seconds answers `Unavailable` until the next one succeeds;
* fails a call with `Unavailable` when its writes would end more than 2 minutes after its link validation, or when a call that answers that objects are present takes 2 minutes or more, as after a VM suspend. The client retries.

When it stops, the server writes the touches left in its buffer for up to 10 seconds, logs one line `GC touches at stop: ...` with the touches written, dropped, and failed, and records the stop in its heartbeat row.

The cost is one Bigtable write per object and map row used, per server and touch period, batched; one touch and one conditional write per rescue; and one Spanner read and write per heartbeat.

The [design notes](../../shared/remote/servers/gcp/gc/README.md#server-side) describe each mechanism.

### Rescue log

Each call that rescued an object, or failed to, logs lines that name the call and the client:

| Line | Limit |
| --- | --- |
| `Rescued <n> condemned objects of <m> read in <call>, <f> failed: request <id>, peer <address>, x-forwarded-for "<addresses>", client-version "<version>"` | 100 a minute per server |
| `Rescued <type> <key> in <call>, condemned by GC cycle <n>: request <id>` | 100 a minute per server |
| `Condemned object <key> was deleted before it could be rescued in <call>: request <id>, peer <address>, x-forwarded-for "<addresses>", client-version "<version>"` | none |
| `Left out the lines of <n> calls with rescues in the minute from <time>`, `Left out the lines of <n> rescued objects in the minute from <time>` | logged in the next minute that logs a rescue, and at the stop, when a limit left lines out |

* `GetObject` reads one object per call, so each condemned file a client reads counts as one call.
* The object lines and the call line of one call share the request id, a random one per call. A traced call adds `, trace <trace ID>` after it, which the calls of one client operation can share.
* Behind a load balancer the peer is the proxy. An internal Application Load Balancer appends the client's address and then its own to `x-forwarded-for`.
* `MapResults` also rescues the request of the results it returns. When the request was deleted, it leaves out deep tree and digest map results, and the client builds them again. A rescue of such a request is expected and needs no explanation.

### Changes that apply when garbage collection is off

Each of these makes a missing object a recoverable case instead of a failure:

* `GetObject` over gRPC reports an object that disappears while it is read as not found (`NotFound`) instead of an unknown error. This applies to every server type.
* A cached map result whose object is missing is skipped as a miss: `maps.MapExisting` tries the next result and stores its input again when none is left, and ninjago treats a missing eval response as a cache miss.
* The git-pusher forgets the LFS objects it pushed for a project after a push of that project fails, so the next push checks them against the server again. It also forgets a cached deep tree that the server reports missing, and computes it again.
* Cacheman serves a `/remote-headers` request, used only by the client keep-alive.
* Cacheman drops the upload of a map result or an eager push when an object it needs has been in no local store, and missing on the server, for 2 minutes. Before, it retried without end.
* A GCP server uses version 1.58.0 of the Bigtable client.

## Metrics

The server metrics are OpenTelemetry counters and one histogram. Over OTLP they keep their dotted names: Cloud Monitoring stores them as they arrive, for example `prometheus.googleapis.com/abfs.gcp.gc.rescues/counter` through the Ops Agent OTLP receiver, so a PromQL query names them with `__name__`: `sum by (call, type) ({__name__="abfs.gcp.gc.rescues"})`. On a Prometheus `/metrics` endpoint, the dots become underscores and the counter names end in `_total`, for example `abfs_gcp_gc_rescues_total`. The histogram keeps its name, `abfs_gcp_gc_answer_seconds`, with the series `abfs_gcp_gc_answer_seconds_bucket`, `abfs_gcp_gc_answer_seconds_sum`, and `abfs_gcp_gc_answer_seconds_count`.

| Metric | Labels | Counts |
| --- | --- | --- |
| `abfs.gcp.gc.rescues` | `call`, `type` | Marked objects rescued, by call: `headers`, `validation`, `put_object`, `get_object`, `map_results`, and by object type, `other` for a type the server does not know |
| `abfs.gcp.gc.rescues_lost` | `call` | Marked objects that the collector deleted before the call could rescue them |
| `abfs.gcp.gc.rescue_failures` | `call` | Rescues that failed, including those whose touch failed; each failed its call |
| `abfs.gcp.gc.touches` | `kind`, `result` | Touches of an `object` or a `map_row`, `written`, `dropped` because the buffer was full (80% full for the touches of `Headers` and `MapResults`, about half full for map rows), or `failed` |
| `abfs.gcp.cache.ttl_expiries` | `cache` | Cache lookups of `headers` or `content` that found an entry older than the cache TTL |
| `abfs.gcp.gc.map_results_dropped` | | Map results left out because their object is missing, or because the request of a deep tree or digest map result is missing |
| `abfs.gcp.gc.heartbeat_failures` | | Failed heartbeat writes |
| `abfs.gcp.gc.answer_seconds` | `call` | Histogram of the seconds from the start of a call that can answer that objects are present to its answer, by call: `headers`, `put_object`, `get_object`, `map_results`; a call of 2 minutes or more fails |

`gc run` sets three gauges once, at the end of its cycle. In builds that include the `otel` metrics provider, it exports them only with both `--kv metrics-provider=otel` and `--kv record-client-metrics=true`. No provider is set by default. Their names have no dots and no unit, so OTLP and a Prometheus endpoint export them under the same name, for example `prometheus.googleapis.com/abfs_gc_cycle_keys/gauge`. Each run is a new series.

| Metric | Labels | Value |
| --- | --- | --- |
| `abfs_gc_cycle_end_timestamp_seconds` | `mode`, `result` | The end of the cycle in seconds since the epoch; `result` is `ok`, `condemn_refused`, `delete_refused`, `delete_stopped`, `chunks_skipped`, `delete_out_of_time` (status 3 to 7) or `error` (status 1, or a signal) |
| `abfs_gc_cycle_keys` | `mode`, `action` | `condemned`: `condemn.condemned`, in condemn and delete mode; `deleted`: `delete.step.deleted`, in delete mode |
| `abfs_gc_cycle_chunks_deleted` | `depot` | `bigtable`: `delete.chunks.chunk_rows_deleted`; `bucket`: `delete.chunks.bucket_objects_deleted`; delete mode only |

Alert on a `result` other than `ok`, on a missing cycle, and on `abfs.gcp.gc.touches` with `result` `dropped` or `failed`.

## Known limitations

The design notes list [every limit](../../shared/remote/servers/gcp/gc/README.md#limits). The ones an operator plans around:

* Only clients with `gc-keepalive` keep their mounts alive. A mount of a client without it, or of an older client, is protected only by the refs it was mounted from, and by its mount ref until it is unmounted or for 14 days after it started. A mount in remote read-only mode writes no mount ref, so only the refs it was mounted from protect it. What it loaded can be deleted once those refs move and `--grace` has passed.
* A mount pins the revisions of its manifest when it starts. No pin is recorded for a mount without `-b`, with `--smart-sync` or `--smart-tag`, or when a project of the manifest does not resolve on the server; the report counts these in `live_mounts.without_pinned_manifest`. A branch that moves between the pin and `repo sync`, or a later `repo sync`, checks out commits that only their branch keeps. A force push or a deleted branch can then leave them unreachable after `--grace`.
* A workspace snapshot with a snapshot ref is kept for 30 days after its last `ws snapshot` or `--restore`. One without a ref (taken without `gc-keepalive` or by an older client) is kept only for `--grace` after its last use. Use named workspaces for work that must stay.
* `abfs unmount` stops only the processes of the user who runs it. A container running as root with a bind mount of the workspace outlives the unmount, and what it reads afterwards is protected only by the other roots and `--grace`. Stop such containers and other users' processes before `abfs unmount`.
* A server without `--gc` writes no heartbeat, touches nothing, and rescues nothing. The condemn and delete modes see it only through the host count and the objects it writes without an `abfsgc` row.
* A client that holds only a hash, not the content, and uses it more than about 7 to 8 days after its last server read (at the defaults and daily cycles) gets not found once the object is deleted.
* A mount whose keep-alive did not run for more than about 82 hours at the defaults, such as a workspace unmounted for days or a stopped cacheman, can lose content it wrote that its cache evicted.
* After a restart, cacheman keeps cached content that the server lacks for 96 hours, waiting for a mount to name it. A workspace unmounted across a cacheman restart for longer than that can lose content its cache then evicts. The 96 hours are fixed and do not follow `--grace`.
* `abfs rerun`, `abfs file-access`, and `abfs export` can fail on a missing eval response near the end of a build's `--retention`.
* A collector that lost its lease, a late map touch, or a failed undo can leave orphaned rows or chunks. They are left for a later orphan sweep.
