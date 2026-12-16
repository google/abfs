# GCP server garbage collector: design notes

These notes give the exact rules of the garbage collector of the GCP server, the formats it writes, and what the servers and cacheman do for it. The operator guide, with setup, commands, refusals, and undo steps, is [doc/sysadmin/GCP_GC.md](../../../../../doc/sysadmin/GCP_GC.md). Read it first.

This package holds what a server with `--gc` runs: the edges, touches, rescues and heartbeat. The collector, which only the `gc` commands run, is package [collector](collector). The server does not import it.

## Cycle

A cycle of `gc run` in every mode:

1. Takes the lease in `AbfsGcState`, increments the cycle number, and records the start and snapshot times. While another process holds a valid lease, the command fails. The lease (5 minutes) is renewed while the cycle runs, and the cycle stops itself if the lease is lost or cannot be renewed in time.
2. Reads the list records in `AbfsGcLists` and the server heartbeats in `AbfsGcServers` (see [Live servers and the window](#live-servers-and-the-window)).
3. Reads every ref at one snapshot time, with low priority, and sorts the refs into retention classes.
4. Reads the pins of live mounts, workspace refs, and snapshot refs (see [Pins](#pins)).
5. Scans the `abfsgc` table twice in 16 key ranges: first keys, types, and times, then the edges, and the keys of the `maps` table. It reads no object content.
6. Marks in memory everything the roots reach. It walks the roots one at a time in a fixed order, so that the report can name the root that reached an object first: the refs of the classes source, workspaces, snapshots, mounts, and unmount records, then the pinned revisions, builds, other `abfs-meta` refs, empty objects, recent objects, and map rows. Edges to objects without an `abfsgc` row are skipped and counted. An `abfsgc` row with an object type the binary does not know stops the run.
7. Scans the `meta` family and the newest condemn marker of the `objects` table (the consistency scan). It checks that every object has an `abfsgc` row, sums the sizes (`meta:size`) of reachable and unreachable objects, and reads the marker of each. This reads every object row once. In a delete cycle the scan also checks each object written during it (see [Objects written during the scan](#objects-written-during-the-scan)).
8. Condemn and delete mode continue with the steps below. Then the cycle writes the JSON report as one line to stdout or to `--report`, and logs a one-line summary.

The `gc` commands do not change the garbage collector state through their own reads of objects: they rescue and touch nothing, so the collector does not keep an object because it read it.

### Live servers and the window

A live server is one that did not record a stop and whose last heartbeat is within its serve limit: two heartbeat intervals, 30 seconds, and a minute of clock skew, 11 minutes 30 seconds at the default interval. A server stops serving 10 minutes 30 seconds after its last successful heartbeat, so a crashed server stops counting as live soon after.

The window of a cycle starts `--grace` plus a minute before its snapshot. A server may have run in the window while it did not record a stop and its last heartbeat is less than 30 minutes before the start of the window, or when it stopped after that start. The checks of the servers cover every server process that may have run in the window.

The cycle warns about each live server whose settings break the timing rules:

* a touch interval of 0 or longer than half of `--grace`;
* a cache TTL of 0;
* GC rules older than the command's.

It also warns when `--grace` is shorter than the largest cache TTL of the servers that may have run in the window plus the longest push, and when no such server wrote a heartbeat. `settings.cache_ttl_hours` reports that largest TTL. The report counts the distinct host names among the live servers (`replicas.hosts`, the part of each ID before its last `-`) and their live rows per host (`replicas.rows_per_host`). Two live rows of one host, as after a crash and a restart under the same name, count once. A server that stops cleanly records the stop in its row, which then no longer counts as live (`replicas.stopped`).

The cycle deletes the `AbfsGcServers` rows whose last heartbeat and stop are older than the longest of: a day, the largest `--grace` of any condemn or delete cycle plus 10 hours, and its own `--grace` plus 10 hours (`replicas.servers_removed`). The 10 hours are an hour plus the 9 hours before the window in which a lost map row touch is still reported (`replicas.map_row_loss_time`). Because of this, a delete cycle with a larger grace than earlier cycles can lack rows from further back, which is why a raised `--grace` needs condemn cycles first.

### Timing rules

The collector reads the touch interval and the cache TTL of each server from its heartbeat row. Condemn and delete cycles refuse when:

* `--grace` is less than twice the touch interval of a server (36 hours, so `--grace` must be at least `72h`);
* `--grace` is shorter than the largest cache TTL of the servers that may have run in the window plus the longest push, 3 hours for the longest git-pusher push or build upload.

A mount's keep-alive touch interval plus 10% must be shorter than `--grace` minus the longest touch interval and cache TTL of the servers and a minute (`live_mounts.touch_interval_too_long`). At the defaults the limit is about 30 hours. A mount within it keeps what it holds recent, so the condemn does not mark it and no read needs a rescue.

### Pins

For each live mount, the cycle reads its mount details and its pinned manifest, and keeps the project revisions that are object hashes: the commits the mount reads, and the workspace trees that a mount pins in the project annotation `abfs.dir.hash.tag` and uses in place of a commit's tree. For each workspace ref and each snapshot ref, it reads the workspace snapshot, the mount details it was taken from, and their pinned manifest, and keeps their revisions the same way: the commits the workspace is based on, which the snapshot does not link. Other revisions, such as branch names, are counted and ignored.

The mount refs of live mounts, workspace refs, and snapshot refs keep the commits that the pinned manifest of their mount names. The mount ref of a mount that `abfs unmount` ended keeps only its mount details.

How clients pin:

* With `gc-keepalive`, `abfs ws mount-repo -b <branch>` (used by `abfs mount --ws` and `--tmp-ws`) pins `default.xml` of the branch when it mounts and records the pinned manifest in the mount details. `abfs ws mount` and a mount of a snapshot pass on the pin of the mount the snapshot was taken from, and mounts made from a manifest hash or a manifest file pin it.
* This version resolves `-b <name>` for the pin as `refs/heads/<name>`, then `refs/tags/<name>`, then as the full ref `<name>`. A version whose pin resolves only `refs/heads/<name>` records no pin for a tag or a full ref name, which the mount still checks out.
* No pin is recorded when a project of the manifest, in any group, does not resolve on the server, with `--smart-sync` or `--smart-tag`, or for a snapshot whose mount had none. The mount goes on and logs a warning. A mount without `-b`, which checks out the HEAD of the manifest project, gets no pin either and logs nothing.

### Mounts and unmounts

A mount writes the ref `refs/abfs/mount/<prefix>/<start>` when it starts, where `<prefix>` is its `--ref-prefix` (default `user/<user>`) and `<start>` is its start time in nanoseconds. A client with `gc-keepalive` rewrites it every 15 minutes, a fixed interval that the mount details record. `abfs unmount` writes `refs/abfs/unmount/<prefix>/<start>` after it stopped the processes that used the mount point (the mount daemon among them), unmounted it, and, with `--rm`, removed the workspace. A failed or refused unmount writes none, and neither does an unmount that cannot read the mount details at the mount point or runs with `--no-mount-details`.

* A mount ref without an unmount ref of the same name in the same project is a live mount. The revisions of its pinned manifest are roots, the client cache checks count it, and it stays live while the client rewrote the ref within `--mount-idle` (14 days).
* A mount ref with such an unmount ref is an ended mount. It stays a root of its mount details, but its revisions are not roots, and it counts in none of the `live_mounts` fields. The report counts these refs in `refs.mount.ended`. Delete mode removes the mount ref together with its unmount ref once that ref is past `--retention`, or when the mount ref was not written for 14 days, whichever comes first.
* A later mount of the same workspace or revision writes its own mount ref.

### Snapshot refs

Only clients with `gc-keepalive` write a snapshot ref: `refs/abfs/snapshot/user/<user>/<hash>` in `abfs-meta`, on `abfs ws snapshot` and again after a successful `abfs ws snapshot --restore <hash>`, which moves its update time. Local-only clients and cacheman in remote read-only mode write none. The name falls under the ACL rule `refs/abfs/*/user/<user>/*`: `<user>` is the local user name, and with ACLs it must equal the part of the user's email before `@`, or the server refuses the write.

Cacheman writes the ref only after the snapshot and the content it links are on the server. The command waits for this for at most 30 seconds. When the write fails or is not confirmed in that time, the command logs a warning and still succeeds: the snapshot is stored, and a write still queued in cacheman usually lands later.

* The ref keeps the snapshot, its mount details, their pinned manifest, and the pinned commits for 30 days after its last write.
* Delete mode then removes the ref and records it in `abfsgc/refs/default/<cycle>`, and a hold later deletes what only the ref reached.
* A snapshot taken without `gc-keepalive`, or by an older client, has no ref and is deleted once it is garbage. A `--restore` of it before the delete creates its ref.
* A read error on a snapshot's pins, or a snapshot ref whose target has no `abfsgc` row, stops a condemn.

## Condemn

A condemn cycle, after the dry run steps:

1. Reads the list that `AbfsGcState.ListLocation` names, the list of the last condemn cycle, for the report only, and has the mark record the root that first reaches each of its keys. A list that is gone or cannot be read is reported in `previous_list.error`.
2. Deletes the markers of the objects that the consistency scan read with a marker and the mark found live, and writes every such key to `abfsgc/condemned/default/<cycle>.live` (see [The .live object](#the-live-object)). So an object that a root reaches again, or that was used, gets a full hold when it is condemned again. `condemn.cleared` counts them, and `condemn.live_list` names the object.
3. Deletes the rows of `AbfsGcLists` older than the previous cycle whose marker no object has (`condemn.records_removed`).
4. Writes the list of the objects it condemns to `abfsgc/condemned/default/<cycle>`: the unreachable objects without a marker, and those whose marker is of a cycle without a complete record, such as a cycle that stopped midway. An object whose marker has a complete record keeps it (`condemn.kept`): that value is what a later delete of the object matches. It records the list in `AbfsGcState` (`ListLocation`, `ListSnapshotTime`, `ListComplete` false) and inserts its row in `AbfsGcLists` without a completion time.
5. Writes the markers of the objects of the list, in key order, in batches of 2,000, at most 5,000 per second. A marker is the cell `abfsgc:condemned` of the `objects` row, set to the cycle number, 8 bytes big-endian. It marks only objects whose `objects` row the consistency scan read, so it never creates a row.
6. Reads `AbfsGcServers` again after the last marker batch returned and takes the largest cache TTL of the servers that may have run within the grace before its snapshot. When one of them runs without the garbage collector hooks, has a cache TTL of 0, or follows an older version of the GC rules, or when none wrote a row, the cycle does not complete its list: it lists the reasons in `condemn.not_completed` and fails, and a later cycle writes those markers again. Otherwise it sets `ListComplete` and the completion time in `AbfsGcState`, and the completion time (a commit time), the TTL, and the number of markers in `AbfsGcLists`. `condemn.cache_ttl_hours` reports the TTL.
7. Removes the list and `.live` objects of all but the newest 7 cycles.

The list and its row in `AbfsGcLists` are written before any marker, and only a complete row makes a marker count for a delete. So a cycle that stops midway leaves markers without a complete record, which the next cycle writes again with its own number. A marker of a complete list is never written again, so an object that stays unreachable keeps the number of the cycle that first condemned it.

A condemn or delete cycle that finds objects without an `abfsgc` row, or an object written during its scan by a server without `--gc`, deletes every row of `AbfsGcLists` before it writes any marker (`condemn.records_cleared`). No old marker then counts for a delete, and each is written again with a full hold.

### List format and size

The list is a binary object: a header with the cycle, the snapshot time, the run, and the type names, then per object its 20-byte key, its type, and its size, in key order, 29 bytes per object. A cycle reads the previous list once and writes one list and one `.live` object. A list of 10 million objects is about 290 MB. Besides the memory of the dry run, the collector holds the keys of the previous list with one map entry for each, and the marker of each unreachable object, which fits the room of the existing entry.

### The .live object

The `.live` object holds gzipped JSON lines, one per object that the scan read with a marker and the mark found live, with:

* the key and its type;
* the root that reached it first (`root`, as for `--explain`), for the keys of the previous list;
* the cycle number of the marker it had (`marker`).

A key that a server read since its condemn has no marker left and is not in the `.live` object. The report section `previous_list` counts the keys of the previous list per type: in the list, still unreachable, live per root class with up to 20 keys per class, and rescued (the live keys without a marker). `rescued` is counted only for a list whose cycle wrote all its markers.

## Delete

### Delete conditions

Cycle D deletes an object only when all of these are true:

* the consistency scan of cycle D read its `objects` row with the marker of a cycle N as the newest cell;
* the list of cycle N has a complete record in `AbfsGcLists`, and the snapshot of cycle D is at least the [hold](#the-hold) of that list after its completion;
* the mark of cycle D finds it unreachable and not recent;
* every map row that names it was deleted first (see [Map rows](#map-rows));
* every parent of it in the mark's graph whose `objects` row the scan read was deleted earlier in the same step. A parent that is not live and not deleted, such as one written or used after the marker of the object, keeps it until the parent's own marker has held;
* its newest cell still has marker N. The delete itself checks this: it is a conditional write on the `objects` row with the value the scan read for that object, so one cycle can delete the objects of several lists. A server that used the object since the scan cleared the marker, so the delete does not match;
* every delete check passed.

So an object is deleted at the earliest a hold after the list that condemned it was completed, and only when it was unreachable and older than `--grace` both at the condemn and at the delete.

### The hold

A delete cycle deletes the objects that have the marker of a list only when its snapshot is at least the hold of that list after the list was completed. The hold is the longer of:

* `--grace` plus 16 hours;
* the cache TTL recorded with the list, plus 2 minutes, plus the longest time a client relies on an answer that an object is present, plus a minute of clock skew. That time is the longest push (3 hours) or, when longer, 8 hours (cacheman reuses map results that long), plus the longest keep-alive touch interval of the live mounts of the delete cycle and 10% of it, plus an hour for the keep-alive pass.

A server answers present from information read before a marker landed for at most its cache TTL and 2 minutes after the list was completed, and a client relies on such an answer for at most the time above. So no client relies on an object once its hold has ended. The hold does not depend on any touch that a server buffers, which is why a lost touch does not refuse deletes. The cache TTL recorded with a list is the largest of the servers that may have run within the grace before its snapshot, read after its last marker was written. The 16 hours also cover the outputs of a map result that a mount without `gc-keepalive` applies, under `--accept-mounts-without-keepalive`, at a cache TTL of up to 6 hours 39 minutes.

At the defaults (a cache TTL of 6 hours, a keep-alive touch interval of 18 hours), the second term is about 34 hours 51 minutes, so the hold is `--grace` plus 16 hours: 88 hours at `--grace 72h`. `delete.plan.lists` reports the hold of each list and when it ends. At one cycle a day, the objects of list N are deleted in cycle N+4 when the list was completed within about 8 hours of its snapshot, otherwise in cycle N+5. Any cycle after the hold deletes, so a late or missed cycle costs only its own deletes.

### Delete cycle steps

1. Runs the steps of a condemn cycle up to its checks. A condemn refusal stops the whole cycle, as in condemn mode.
2. Removes the refs past their retention (see [Ref removal](#ref-removal)).
3. Runs the delete checks. When one fails, the cycle lists the reason in `delete.refused`, logs `GC cycle <n> does not delete and only condemns: <reason>`, skips step 6, and still condemns and completes its list.
4. Clears the markers of the live objects, as a condemn cycle does.
5. Runs the [chunk step](#chunk-step) for the delete records of earlier cycles, even in a cycle whose deletes were refused. With `--deadline`, steps 5 and 6 stop when their [time budget](#time-budget) runs out.
6. Reads the heartbeats again; the checks of the servers must pass again on this read. Then it deletes: the map rows first, then the objects level by level, each object after its parents. Before the deletes of each batch of up to 2,000 keys, it writes a [delete record](#delete-records) to the bucket. The `abfsgc` row of each deleted object is deleted too, unless the object was written again since the start of the grace. A key whose delete had no clear outcome is read again at the end of the step, and one that is still present keeps its marker. A read that fails stops the cycle before its list; the next cycle plans from the markers and deletes.
7. Condemns what is still unreachable, was not deleted, and has no marker of a complete list, as a condemn cycle does, and completes its list.
8. Removes the lists, delete records, and ref records of old cycles.

A delete step that the collector left, by a crash or a lost lease, needs no special care: the next cycle plans again from the markers, and a late delete of the old run matches only an object that still has the marker that run read.

Fixed rates: the delete step deletes at most 2,000 objects per second, with 32 conditional deletes in flight over the 16 key ranges. The chunk step deletes at most 500 chunks per second, and only those of records at least 7 days old, far longer than the 10-minute lifetime of signed chunk URLs. It repeats the `abfsgc` row deletes of a record from 15 minutes after the record. One attempt of a Bigtable write has a deadline of 30 seconds, and one of a list object has 30 seconds plus its size at 8 MiB/s.

A delete step removes about 24,000 objects in about 19 seconds on one Bigtable node, about 0.8 ms per object. Writing the markers of about 27,000 objects takes about 6 seconds. The step runs one level per link in a chain of unreachable objects: a dropped branch of 10,000 commits gives about 10,000 levels, an estimated 13 to 20 minutes of delete step, and tens of thousands of delete records, which the next chunk step reads.

### Delete checks

Which objects a cycle may delete (those whose list has passed its hold) is not a check but the plan. The delete checks are listed in the operator guide. Their details:

* The cluster count: conditional writes sent to different clusters can both succeed, so delete mode needs an instance with one cluster.
* The conditional write probe: a delete of the cell `abfsgc:condemned` of the absent row `abfs-setup-check`. The server runs the same probe at start; it retries it on a transient error and stops when Bigtable refuses it or it still fails.
* The servers' versions, link validation, and timing settings are read twice, before the deletes and on the second read of step 6.
* The client cache checks (`live_mounts`) apply when `--delete-types` allows `blob`, `tree`, `eval-request`, or `eval-response`.
* A crash, an out-of-memory kill, a preemption, a pause of a VM, or a lost touch of a server refuses no deletes.

### Objects written during the scan

Objects without an `abfsgc` row that were written after the scan of the `abfsgc` table started, minus a minute, are counted separately in `consistency.too_new`. An upload during the scans lands there when its `abfsgc` row was written after the scan passed its key, so the count grows with the upload rate. `abfsgc` rows without an object row (uploads in flight) are counted too.

A delete cycle checks each such object while the scan runs: it reads the object's `abfsgc` row, and its `objects` row only when the `abfsgc` row is missing, in batches of 100 keys with 8 batches in flight, and keeps only counts and the batches in flight in memory. That is one row read per object. Bigtable rates one SSD node at up to 17,000 row reads per second ([performance](https://docs.cloud.google.com/bigtable/docs/performance)), so on a node with no other load than the collector, 1 million objects written during a scan take about 1 minute of reads, and 10 million about 10 minutes, less with more nodes. The collector reads at low priority, so a node busy with a seed checks slower.

When the checks fall behind, the scan waits for them, at most 15 minutes summed over its key ranges. The wait makes a delete cycle up to about 15 minutes longer than a condemn cycle (about the length of one more cycle at 71 million objects), and about 1 minute longer when all 16 key ranges wait at once. The checks share the node with the scan, so they also slow it. Past that wait, the scan stops checking, cancels the reads in flight, finishes at full speed, and the cycle refuses its deletes.

The result is in `delete.too_new`: `keys` checked (equal to `consistency.too_new` unless the scan stopped waiting), `not_hashes`, `gone` (deleted again before the check), and `without_gc_row` with up to 10 `samples`, which are a sample and not the lowest keys. When the check failed, it counts the objects checked before, and the reason is in `refused`.

### Map rows

Before the objects, the step deletes the map rows that name a candidate, and the eval rows past `--retention` whose request stays live and whose result stays live or has no `abfsgc` row.

* Each delete is conditional: a row written or used since the start of the grace (for an expired eval row, since `--retention` before the snapshot) is kept, and a row that is kept keeps both its request and its result.
* A row is deleted only when both its request and its result are of types `--delete-types` allows. A request or result without an `abfsgc` row counts as allowed. Otherwise the row is kept with its request and result, so a cycle limited to some types drops no cached result of the others.
* Readers that miss a deleted eval row compute the result again.

### Delete records

Each batch of the delete step writes the object `abfsgc/deleted/default/<cycle>/<level>-<range>-<batch>` before any of its deletes. It holds a header with the cycle, the run, and the start of the grace, then the 20-byte key of each object and the keys of the request and result of each map row, then per object the newest cell of each column of the families `meta` and `data` of its `objects` row, with its time, and the values of the family `e` of its `abfsgc` row. A record holds at most 16 MiB. A larger batch goes into several records, and the report counts their size in `delete.step.record_bytes`. The records hold about 3 KB per object on average plus 20 bytes per edge. The chunk step and `gc undo` read them.

When every key of a record is done, the chunk step sets the custom metadata `chunks-done=<cycle>` on it. The cycle keeps the records of the newest 7 cycles that have records, and every record flagged within 7 days, so a record lives about 14 days. Before it removes the records of a cycle, it writes `abfsgc/deleted/default/<cycle>/pruned`, so that a `gc undo` of that cycle fails instead of restoring nothing. A record without the flag is never removed. `delete.chunks.unflagged` counts those older than 8 days (past the 7 days every record waits) and gives the age of the oldest; while it is above 0, the cycle exits 6. A record that waits only for a younger record inside the undo window does not count there, and lives until that window has passed.

A batch writes its record before its deletes, so a record can name a key that its cycle did not delete: the delete step stopped, the marker of the key changed, or the outcome of the delete stayed unknown. A later cycle deletes that key. The chunk step then holds the key under the older record until the undo window of the later cycle's record has passed (`keys_held`), so an undo of the later cycle has its whole window.

### Chunk step

In each delete cycle, even one whose deletes were refused, the chunk step reads the delete records without the flag. It runs before the delete step of its cycle, so the records a cycle writes show first in the chunk step of the next cycle. From 15 minutes after a record was created, it repeats the `abfsgc` row deletes of its objects without a row, which a delete step that stopped can leave, and sets `gc-rows-done=<cycle>` on it (`records_gc_rows_done`). From 7 days after (the undo window), it deletes the chunks, and repeats the `abfsgc` row deletes of a record without `gc-rows-done`. Younger records count in `records_waiting`. For each object of a record:

| Object row | Outcome | Count |
| --- | --- | --- |
| present with the recorded descriptor | the delete did not happen; the chunks are kept | `kept_row_present` |
| present with another descriptor | a client wrote the object again after the delete; the recorded chunks are deleted | `reput_after_delete` |
| absent | the recorded chunks are deleted, and the `abfsgc` row, unless the object was written again since | `row_absent` |
| absent, and a record inside the undo window names it | nothing is deleted: a later cycle deleted the object again, and the chunks are in the undo window of its record; the record keeps no flag until that window has passed | `keys_held` |

A record whose keys are done or held counts in `records_held` and not in `unflagged`. To find the held keys, the step reads the keys of the records without the flag, about 21 bytes per key, and keeps the keys of the records past the undo window in memory, about 40 to 75 bytes per key. It reads at most 10 million such keys per cycle; the records past that wait for the next cycle and count in `records_not_reached`. A record whose keys cannot be read counts in `record_errors` and waits. When it is inside the undo window, no record deletes chunks in that cycle, since it may name their keys. `error_sample` names the record.

A chunk row is deleted only when it has no cell newer than the record, such as the cell `gc undo` writes. A bucket object is deleted only under the generation and metageneration read just before the delete, so an object written again or stamped by `gc undo` is kept (`restored_after_record`). A delete the bucket refuses (`delete_refused`) or an error leaves the record without the flag, for the next cycle.

The step deletes no chunks, and lists why in `delete.chunks.skipped`, when the bucket settings cannot be read or the bucket has:

* Object Versioning on: a delete would keep a noncurrent version;
* a retention policy or a default event-based hold: each can refuse a delete.

The `abfsgc` row deletes run either way. `records_skipped` counts the records past the undo window whose chunks it skipped. When the records cannot be listed, the step does nothing and reports `list_failed`. Either makes the cycle exit 6, as does a record that `unflagged` counts. The gRPC API the servers use does not report object retention, so the step cannot check it; a delete that the retention of an object refuses counts in `delete_refused`. Bucket soft delete plays no part: a bucket with it on works as one without it.

### Ref removal

The cycle writes the expired refs to `abfsgc/refs/default/<cycle>` as JSON with the project ID, host, project, ref, update time, and target of each. Then it removes them in Spanner transactions of up to 500 refs, expired mount refs first, so that a removal that stops halfway leaves no ended mount live again: the ref of an ended mount is removed before its unmount ref. It removes each ref only while its update time and target are still the ones of the snapshot; a ref written since stays a root. The report counts per class in `delete.refs.classes` the refs recorded, `removed`, `changed` (written since), and `gone`. A failed removal refuses the deletes of the cycle, and the next cycle tries again. The mark of the cycle does not count these refs as roots, so the cycle condemns what only they reached, and a cycle after its hold deletes it.

A ref record is kept, counted from its write, for `--grace`, the hold, the 7 days of the undo window, the 7 days the cycle keeps a flagged delete record, and a day for each of these four waits for the next cycle: about 25 days at the defaults. After that, it is kept while a delete record of its cycle or a later one, written within that time of the ref record, is kept. So it outlives the delete records of the cycles that delete what only its refs reached, even when those deletes come late, as after a backlog cut by `--deadline`, or when their records stay without the flag because the chunk step does not finish them. The ref records of the newest 7 cycles that wrote one are kept as well. A cycle that deletes what its refs reached more than about 25 days after the ref record, for example because deletes stayed refused that long, can find the ref record gone.

`gc undo` prints every ref record up to `--through`, including those of cycles long before `--cycle`, because a cycle deletes what removed refs reached a hold or more after their removal, and every run of the collector, the undo included, counts a cycle.

### Time budget

With `--deadline`, the chunk step and the delete step share one budget: they stop before the deadline by 10 minutes plus the time to write the list and the markers of the objects the cycle condemns, at 8 MiB/s and 5,000 markers per second. The 10 minutes cover the start of the pod, the batches in flight when the steps stop, and the steps after the markers. Ref removal and the steps before the chunk step have no budget of their own; their time counts against it. Without a deadline, a cycle that does not finish before its Job is stopped writes no list, and no cycle condemns anything new until the backlog of deletes fits into one run.

When the budget runs out, the steps start no more batches and no more records, and the cycle condemns and completes its list as after a full step:

* the delete step checks the budget between batches: a batch whose delete record is written is sent in full, so every key a record names is deleted by the cycle that wrote it, and the chunk step deletes its chunks no earlier than 7 days after that record;
* keys not sent (`not_sent`) and map rows not sent (`map_rows_not_sent`), with the keys below them or named by such a map row (`blocked`), keep their markers and are deleted by a later cycle;
* delete records that the chunk step did not finish keep no flag and count in `delete.chunks.records_not_reached`; such a record counts in `unflagged` only when one of its keys failed before the stop;
* when the stop left any of this work, `delete.budget.out_of_time` is true, the log has `GC cycle <n> ran out of its time budget of <s> s and leaves <r> delete records, <m> map rows and <k> keys not sent to the next cycle`, and the run exits 7. A budget that runs out after the last work the steps could do leaves the outcome as it was.

The report has `delete.budget` with the `deadline`, the `reserve_seconds`, the budget in `seconds`, and `out_of_time`. No cycle ends with the result `ok` until a backlog is gone.

## Undo

* It fails when a cycle in the range has pruned records. When a restored object links an absent object, it reads the keys of the records of every cycle from `--cycle` on. A cycle deletes an object only after its present parents, so an earlier cycle deleted no child that an object the undo restores was written with.
* It takes the lease in the phase `undo`, which does not raise the largest grace, and lists the records again then, so that no collector removes them meanwhile. A range it refuses fails before the lease and leaves the GC state as it was. Before its first write, it waits until a collector that lost the lease has stopped writing: the expiry of that lease, or the time of its own lease when that lease was released, plus two write attempts of 30 seconds each and a minute.
* It restores the newest cycle first, and in each cycle the deepest level first, so children come back before their parents.
* For each object whose row is absent: its chunks must exist; its bucket chunks get the custom metadata `abfs-undo=<cycle>` and its chunk rows a cell `data:undo` with a new time, so that a chunk step that read them earlier cannot delete them; its `abfsgc` row is written from the record with a new time and a touch, so it is recent for `--grace`; and its `objects` row comes last, with the cells and times of the record, without the marker.
* An object is not restored, nor anything that links it, when a chunk is gone (`missing_chunks`; the log names the chunk), when it had no `abfsgc` row when it was deleted (`without_gc_row`), or when it links an absent object that this run did not restore and that a delete record of a cycle from `--cycle` on names, or, when the records of such a cycle were pruned, any absent object (`blocked_by_child`).
* An object that links an absent object that no record from `--cycle` on names is restored, as it was before its delete, and counted in `absent_child`. The output lists up to 20 of them as `absent child:` lines, and the log names each. When an earlier cycle deleted the child, an undo from that cycle restores it.
* Map rows come back with a new time. A map row is not restored when its request or result was not restored, or is absent under the same rules as a linked object (`map_rows_blocked`; the log names it). What is present is left unchanged.

## gc walk

`gc walk` reads each mount details object it is given, such as the targets of a client's mount refs, and its pinned manifest, and walks the commit and the trees of every pinned revision from object content.

* A chroot mount pins the tree of its parent workspace for a project in the annotation `abfs.dir.hash.tag` and mounts that tree. The walk follows it as well and reports what it found there with the type prefixed `dir-hash-`. That tree holds the parent workspace's files, so pass the details of the parent mount too.
* A manifest can pin a project at an annotated tag, as release manifests do. The walk follows the tag, and a tag of a tag, up to 10 deep, to the commit, and reports a key it found as a tag with the type `tag`. A pinned revision that cannot be read or is neither a commit nor a tag is reported with the type `revision`, and such a target of a tag with the type `tag-target`.
* It does not read the `abfsgc` table, so it finds a key under an `abfsgc` row that lacks an edge, which an `--explain` of the same cycle cannot.
* It reads trees only to list their entries, so a blob need not exist to be found.
* It prints, per key, `inside` with its type, the first path that reached it (project path, then the path in the project, in manifest order), the pinned revision in the column `COMMIT` (a tag when the manifest pins one), and the mount details, or `outside`.
* Its reads rescue and touch nothing; it takes no lease and writes nothing.
* It fails when the walk is incomplete: mount details without a pinned manifest, revisions or annotated trees that are not hashes, objects it could not read, objects of an unexpected type, such as a tag of a tree, or more than 10 nested tags.
* It reads every tree of the pinned revisions once per revision, 16 revisions at a time.

## Report

The report counts:

* per class, the refs, tombstones, roots, and refs past their retention (`refs_to_tombstone` in total), and for mounts the roots that belong to ended mounts (`ended`);
* roots whose object has no `abfsgc` row (dangling roots);
* objects and edges per type, reachable and unreachable, with up to 20 unreachable keys per type (`unreachable_sample`), and dangling edges with a few examples;
* map rows live and expired per class;
* the consistency result with the first objects missing an `abfsgc` row, `too_new`, `consistency.marked` (objects with a marker), and `consistency.marked_live` (those the mark found live);
* the time of each step and the peak heap;
* `delete.plan`: what a delete cycle would remove now, from the markers the scan read and the list records. `lists` gives, per list whose marker an unreachable object has, its completion time, the cache TTL recorded with it, its hold, when the hold ends (`eligible_time`), and whether it has ended. `held` counts the unreachable objects whose list is still held, and `unrecorded` those whose marker has no complete record, which the next condemn writes again. Then come the candidates and `would_delete` per type with their bytes, the levels, and the map rows. `delete.plan_error` says why the list records could not be read.

The sections `live_mounts`, `workspaces`, and `snapshots` report the pins:

| Field | Counts |
| --- | --- |
| `live` | the mount refs of live mounts, the workspace refs, or the snapshot refs |
| `without_pinned_manifest` | mount details without a pinned manifest, and workspace snapshots without mount details |
| `without_keepalive` | mount details of clients without `gc-keepalive` or with one of its intervals `0` |
| `without_local_write_check` | mount details with `gc-keepalive` whose cacheman does not keep locally written content until a server confirms it |
| `touch_interval_too_long` | mount details whose keep-alive touch interval plus 10% is not shorter than `--grace` minus the longest touch interval and cache TTL of the servers and a minute |
| `pinned_manifests`, `revisions`, `ignored_revisions` | the pinned manifests parsed, the revisions kept, and the revisions that are not hashes |
| `dangling_revisions` | kept revisions without an `abfsgc` row |
| `not_found` | snapshots, mount details, or manifests that do not exist; they pin nothing |
| `errors` | those that could not be read; a read error may hide a pin, so only read errors stop a condemn |

`samples` names up to 20 mount details per count, with the workspace snapshot, host, and user. The report also counts the snapshot refs in `refs.snapshot` and records `settings.snapshot_retention_hours`.

`--explain` reads two rows per key. Its `first_root` gives the class and object of the root, and the project, ref, and update time of a ref root, the mount details, host, and user of a pinned revision, or the result of a map row. It also tells whether the key has an `objects` row.

The section `delete` of a delete cycle holds:

| Field | Content |
| --- | --- |
| `refused`, `warnings` | why the cycle did not delete, and the checks that options turned into warnings |
| `too_new` | the check of the objects written during the consistency scan (see [Objects written during the scan](#objects-written-during-the-scan)) |
| `plan` | what the cycle planned to delete |
| `step` | the record prefix; the objects deleted per type and their bytes; `not_matched` with samples, each of which should have a rescue log line of a server; `gone`; `blocked` (below a key that was not deleted); `type_not_allowed`; `not_sent` and `map_rows_not_sent` (left by the time budget); keys of unknown outcome; `abfsgc` rows and map rows deleted and kept; the time of the first 100 levels per key range |
| `chunks` | the chunk step |
| `budget` | with `--deadline`: the deadline, the reserve for the list and the markers, the budget of the chunk and delete steps in seconds, and `out_of_time` when it ran out |
| `refs` | the ref removal |
| `records_removed` | the delete records removed |

## Memory

The data of the mark takes about 35 bytes per object (key, type, edge index, and bitmaps, with room the key arrays keep while they fill), 4 bytes per edge, and 16 bytes per map row. The scans read rows faster than Go's garbage collector frees them, so with the default settings the heap grows to about twice the data: 1.5 million objects and 30 million edges take about 170 MB of data and 360 MB of heap. With `GOMEMLIMIT` at about 1.2 times the data, the heap stays near it (about 190 MB for the same table). The scans read the whole `abfsgc` table, the `maps` keys, and the `meta` family of `objects`.

## Server side

### GC edges

`PutObject` writes the `abfsgc` row of each new object, with the GC edges, before its object row. A failed `abfsgc` row write fails the upload. The server writes the version of the GC rules it follows into the table `abfsgc` as well. A row is current when its version of the edge rules is at least the one its object type requires. Each deep tree has an edge to every deep tree nested in it: a directory with 1,000 or more entries below it is stored as a deep tree of its own, which only deep trees link.

### Rescue

The collector marks an object it plans to delete with the cell `abfsgc:condemned` of its `objects` row. The server reads that cell with every object row it reads: in `Headers`, the existence check of `PutObject`, the link checks of `PutObject`, `PutRefs`, `XchgRefs`, and `AddMapResult`, `GetObject`, and `MapResults`. On a marked row it:

1. writes a touch;
2. clears the marker, but only while the marker still has the value it read;
3. answers as for any other object.

The link checks of `PutObject` also read the GC edges of the new object that are not links, such as the mount details, trees, and logs that a build-start or build-info names, and rescue a marked one in the same way. They accept such an edge when it is absent, since a client may upload it later or never.

`MapResults` also reads the request of the results it returns and rescues a marked one in the same way, since a deep tree or a digest map keeps the files of its tree only through its request.

A rescue whose touch fails fails the call and leaves the marker, so that the client's retry rescues it again. A condemn write that is retried or lands late can set the marker again after a clear, and then only the touch keeps the next cycle from finding the object unreachable. When the collector deleted the row first, the object is missing, and a client that writes it stores it again. The touch is left behind as an `abfsgc` row with only the touch.

Rescue has no switch of its own: with `--gc`, every header read includes the family `abfsgc`. Only condemn and delete cycles write markers; until one runs, this costs only the wider read. Up to 32 rescues of one call run in parallel. A failed rescue does not stop the others. The call fails with the first error once all have run, so a retry finds only the objects whose rescue failed still marked.

The report of the next condemn cycle counts the rescued keys of the previous list in `previous_list`.

### Touches

When a call finds an object (`Headers`, `GetObject`, the existence check of `PutObject`, the link checks, and the request and the results of `MapResults`), the server writes the cell `t:touch` of the object's row in the table `abfsgc`, with a Bigtable server timestamp.

* Each server writes at most one touch per object in each touch interval of 36 hours, so an object in use has a touch younger than the interval. The `abfsgc` row of an upload and the touch of a rescue, both written before the call answers, count as the touch of their period, so the next hit in that period writes none. The periods count from the server start, shifted for each object by an offset taken from its key, so the periods of different objects end at different times and their next touches spread over the interval.
* `MapResults` also writes the cell of each map row it returns again, with the same limit, so the timestamp of a map row is the time it was last used. Map results therefore come back in the order of their last use, oldest first, instead of the order they were added. ninjago tries the newest result first, so builds are not affected.
* Each server remembers the last touch of up to 4,000,000 map rows, so that it rewrites each at most once per touch interval. A server that returns more distinct rows per touch period touches a row again once it was forgotten, so its map row touches follow the rate of `MapResults` calls rather than the period. The memory grows with the rows returned, about 225 bytes per row and 900 MB when full.

Touches wait in a buffer of 100,000, and four workers write them in batches of up to 1,000, at least once a second:

* When the buffer is 80% full, `Headers` and `MapResults` (the calls of the client keep-alive and of builds) wait up to half a second per object touch for room below that mark. A burst, such as the keep-alive of a large mount, is slowed to the rate the workers write instead of losing touches.
* When a wait times out, touches are dropped and counted, without waiting, until the buffer is below 80% again. So with `--gc` the latency of `Headers` and `MapResults` depends on the table `abfsgc`: while the buffer is 80% full they run at the rate the workers write, and when the writes stall, the first of them waits half a second.
* `GetObject`, the existence check of `PutObject`, and the link checks never wait for room. They may use the whole buffer, so they find room during a burst of `Headers` or `MapResults`. When the buffer is full, they drop the touch and count it. The next use of a dropped object writes its touch.
* Map row touches never wait either, and are queued only while the buffer is less than half full, so they take at most about half of it and leave the rest to object touches. The next use of a row whose touch was dropped writes its touch.
* A touch is written or counted as lost within 251 seconds of the use. A touch whose write starts later, because the process was frozen or starved, is written and also counted as failed.

Every dropped or failed touch of an object is recorded in the server's heartbeat row and counted in the metrics. Touches decide only what a condemn marks: an object whose touch was lost can be marked while it is still used, and its next read rescues it. Map row touches are counted and recorded separately: a map row touch keeps an eval map row, and through it the outputs of its result, within `--retention`.

### Cache TTL and write bound

The header and content caches keep an entry for the cache TTL, 6 hours, and then read it again from Bigtable, so that every server sees a marker well before the collector deletes the object. The TTL counts from the start of the Bigtable read that loaded the entry, on a clock that keeps running while the VM is suspended. A read that itself took the cache TTL or longer is not used: the call fails with `Unavailable`, and the client retries.

After a call validated the links of a new object, ref, or map result, the writes that record it must end within 2 minutes of the start of the validation. An interceptor on the server's Bigtable and Spanner connections checks this before each attempt, the retries of the client libraries included, on the clock that keeps running while the VM is suspended. A write attempt later than that is not sent; the call fails with `Unavailable`, and the client sends it again, which validates again.

A call that answers that objects are present (`Headers`, `GetObject` before it returns the content, `MapResults`, and `PutObject` for an object that exists) fails with `Unavailable` when 2 minutes or more passed on that clock since the call started, as after a suspend between the lookup and the answer. The hold counts on both bounds. `abfs.gcp.gc.answer_seconds` records the time of each such call. A `Headers` call of many keys with many rescues that runs out of time is retried and finds the markers cleared.

### Missing map results and chunks

* `MapResults` leaves out results whose object does not exist, and deep tree and digest map results whose request does not exist, with one header lookup for the request and all results, from the cache where it can. So `MapResults` can fail with a Bigtable error from the table `objects`. When the request is gone, the client builds the deep tree or digest map result again from the tree.
* When a chunk of an object is missing while the server streams it, the server drops the object from its caches and reads the object row again. If the row is gone, the read fails as a missing object. If the row still lists the chunk, the content is lost, and the read fails with an error that is not "missing".

### Heartbeat

Each server writes its row in the Spanner table `AbfsGcServers` before it serves and then every 5 minutes. The row holds:

* an ID made of the host name and a random suffix, logged at start;
* the version of the GC rules the server follows (version 5 in this release), and `GcEnabled`, always true;
* its touch interval, cache TTL, and heartbeat interval;
* `LinkValidation`, false with `--no-link-validation`;
* `LastSeen`, the commit time;
* `TouchLossTime`, set by a heartbeat or the stop that records a loss: object touches dropped or failed since the last heartbeat, a pause of the process (the wall clock ran more than 10 seconds ahead of the monotonic clock, as in a VM suspend), or a gap between heartbeat attempts longer than the interval plus 251 seconds;
* `MapRowLossTime`, set the same way when map row touches were dropped or failed since the last heartbeat;
* `StoppedAt`, set by a clean stop.

The collector uses the rows to see which servers ran in the window of a cycle, with which version of the GC rules and settings, and to take the cache TTL it records with a list. Losses are reported, and they do not refuse deletes. A server that cannot write its first heartbeat within a minute fails to start. A later failed write is logged and counted. Once the last successful one is older than two intervals plus 30 seconds (10 minutes 30 seconds), every call answers `Unavailable` until the next one succeeds, so that the collector sees every server that serves.

When the server stops, it writes the touches left in its buffer, for up to 10 seconds, and logs one line `GC touches at stop: ...` with the object touches written, dropped, and failed during the stop and since the start, and the map row touches written, dropped, and failed since the start, because its metrics are no longer exported by then. Then it records the stop in its row, with `TouchLossTime` when it lost object touches and `MapRowLossTime` when it lost map row touches since its last heartbeat. The row stays. A row without `StoppedAt` whose last heartbeat is past its serve limit marks a crash, a kill, a preemption, or a stop whose record failed. It no longer counts as a live host, and it counts for the window of a cycle, its cache TTL, and its version until its last heartbeat is 30 minutes before the start of the grace.

A server killed before it wrote its buffered touches and its stop leaves a row without a stop, which refuses nothing, but its lost touches can make the next condemn mark objects that are still used; their reads then rescue them.

## Client side

### Keep-alive

A mount of a client with `gc-keepalive` rewrites its mount ref every 15 minutes and sends the hashes of what it holds to the server every 18 hours (`gc-keepalive-touch-interval`), at most 10,000 hashes per second, which keeps them used. A pass over 10 million hashes takes about 17 minutes. A send that fails is tried again after 5 minutes, then after twice the previous wait, up to 9 hours, until one works. The keep-alive does not touch files under `.git` and `.ctrl` directories.

The longest touch interval of the live mounts counts in the [hold](#the-hold): cacheman answers map lookups from its own copy of the results a server returned for up to 8 hours, so a build can put the outputs of a result in the mount that long after a server returned it, and the next keep-alive pass names them up to the touch interval and 10% later, plus an hour for the pass itself.

### Local write check

A cacheman with `gc-keepalive` on in its own configuration keeps content a client wrote out of eviction until a server confirmed the object after the write, and pushes it when the server lacks it and a write or the keep-alive of a mount names it. The mount records in its mount details that its cacheman does this. A cacheman restarted with `gc-keepalive` off under a live mount checks no local writes from the restart on. The mount's field still shows true until its next keep-alive tick, up to 15 minutes later, turns it false permanently.

### Start pass and parking

At each start, cacheman runs a start pass: it goes through every entry it may evict, oldest first and at most 10,000 entries per second, and asks the server about the blobs, trees, and objects among them. The pass asks the server to record no use: the server writes no touch, rescues nothing, and answers a condemned object it reads as missing. A header the server cached before the condemn still answers present until its cache TTL ends. A start does not use the content, so it keeps nothing alive. Older servers ignore the request and touch and rescue as for any other call. A cache of 10 million entries takes about 17 minutes. Until the pass ends, eviction takes only the entries the pass has checked; a cache at its eviction threshold with none of those left evicts unchecked entries. ARI entries, RBE CAS blobs, and entries whose file is gone are not checked; eviction takes them as it does without `gc-keepalive`.

The start pass parks each entry the server lacks: the entry leaves the eviction order and is not pushed. Most such entries are garbage the collector deleted; a few can be content a client wrote that cacheman never indexed.

* A mount that holds the content names it in its next keep-alive pass. When the server lacks it, cacheman pushes it; when the server has it, the entry goes back to the eviction order as used now. A local write of the content ends the park the same way.
* A maintenance run of cacheman, at each start after the start pass has read the eviction order and every 3 hours, returns entries parked for 96 hours to their place in the eviction order before the park, so that eviction takes them first.
* Until such an entry is used, a later start pass that finds it missing does not park it again. It moves it to the young end of the eviction order, as a push does, so that a mount can still name it.
* Parked entries count toward the eviction threshold. Once no other entry is left, eviction takes parked entries, oldest park first, until the cache is down to 80% of its threshold, where each eviction run stops.
* The cacheman calls `/wait-for` and `/is-object-remote` treat a parked entry as missing on the server, so a build that waits for a parked output pushes it, or finds it on the server and returns it to the eviction order as used now.

Cacheman reports its checks in `remote_checks` of its stats:

* `skipped` counts the entries the checks left out, and `restored` counts such entries that an older cacheman kept out of eviction and that a start returned to it; the start logs up to 10 of their hashes. Both include blobs, trees, and objects whose file is gone, which cacheman cannot tell from RBE CAS blobs.
* `parked` counts the entries parked, `parked_size` gives the bytes parked now, `released` counts the entries returned to the eviction order after 96 hours, and `evicted_parked` those evicted.
* `evicted_unchecked`, `lost_before_index`, and `dropped` are described under [Limits](#limits).

## Trial settings

Some settings are flags hidden from the help, for tests and trials only. Operators leave them at their defaults. They must keep these rules:

* the server's `--cache-ttl` (`6h`) above 0, and its `--gc-touch-interval` (`36h`) above 0 and at most half of `--grace`;
* the collector's `--longest-push` (`3h`) plus the largest cache TTL of the servers at most `--grace`;
* `--mount-idle` (`336h`) at least `1h`, four times the 15 minutes at which clients rewrite their mount ref;
* `--snapshot-retention` (`720h`) above 0;
* the client key `gc-keepalive-touch-interval` (`18h`; `0` turns the keep-alive sends off) plus 10% shorter than `--grace` minus the touch interval and cache TTL of the servers and a minute.

For a trial on a small store, servers at `--cache-ttl 5m --gc-touch-interval 30m`, clients at `gc-keepalive-touch-interval: 45m`, and the collector at `--grace 90m --longest-push 20m` fit these rules. Run the servers with these settings for at least `--grace` and a minute before the first condemn cycle, 30 minutes more when a server with the defaults ended without a clean stop: the collector reads the heartbeat row of every server that may have run in that window, and a server that ran there with the defaults makes the cycle refuse. The margin of 16 hours is fixed, so the first deletes come 17.5 hours after the first complete list.

## Limits

Mounts and pins:

* A mount is kept alive only by a client with `gc-keepalive`. Mounts of clients without it, or of older clients, and mounts in remote read-only mode, which write no mount ref, are protected only by the refs they were mounted from and, for a mount that wrote its ref, until it was unmounted or for 14 days after it started, whichever comes first. What they loaded can be deleted once those refs move and `--grace` has passed. A mount without keep-alive writes its mount ref only when it starts, so after it ended without `abfs unmount`, deletes of blobs, trees, and eval objects wait up to 14 days.
* A mount without a pin keeps only its mount details through its mount ref, so the commits and trees it reads are kept only while the branch reaches them or within `--grace`. A force push or a deleted branch can leave them unreachable. The report counts these mounts in `live_mounts.without_pinned_manifest`.
* The pin does not follow the checkouts: a branch that moves between the pin and `repo sync`, and a later `repo sync` in the workspace, check out commits that only their branch keeps.
* The pin of a mount holds the revisions of the projects in its manifest, not the commit of the manifest project itself. When the manifest branch is force-pushed, the manifest commit the mount checked out is kept only by the manifest branch and by `--grace`.
* A workspace snapshot without a snapshot ref is kept, with work tree content that only it holds, only for `--grace` after its last use. For such a snapshot, the commits its mount was pinned to stay pinned by the mount ref only until `abfs unmount` ends the mount.
* A snapshot restored while a delete cycle runs, after its ref passed its 30 days, can lose the commits its mount was pinned to. Restore well within the retention.
* An ended mount pins nothing from the time its unmount ref is written. `abfs unmount` sees and stops only the processes of the user who runs it, so a copy of the mount in another mount namespace that only processes of other users use, such as a container running as root with a bind mount of the workspace, outlives it. Those processes go on reading through cacheman. What they read is then protected only by the other roots and `--grace`, and each read touches what it reads.
* The collector matches a mount ref and an unmount ref by name: two mounts with the same `--ref-prefix` started in the same nanosecond share one name, and the unmount of either ends both.

Servers:

* A server started without `--gc` writes no heartbeat row, so the collector cannot see it: it does not touch or rescue what its clients use, and the dry run gives no warning about it. The condemn and delete modes check the number of server hosts, which is how they see such a server. Delete mode also refuses when an object written during its consistency scan has no `abfsgc` row; objects written before show as missing `abfsgc` rows. A server without `--gc` that only reads, or writes objects that exist, leaves no trace.
* A condemned object read from a server's cache is not rescued, and neither are reads that never reach a server: cacheman's local content, signed URL reads within their 10 minutes, and ninjago's input checks from local attributes. Object touches that a server dropped or failed to write, and touches in its buffer when it crashed or was killed, are lost the same way. A lost touch does not refuse deletes: the next condemn can mark such an object, and a read of it during the hold rescues it.
* A pause of a server process under 10 seconds is not recorded.

Clients:

* A client that holds only a hash, not the content, and uses it more than `--grace`, a cycle, and the hold after its last server read (about 7 to 8 days at the defaults and daily cycles) gets not found once the object is deleted.
* With `--accept-mounts-without-keepalive`, content that a mount without keep-alive wrote and its cache evicted is lost once deleted. The outputs of a map result such a mount applies are kept by the eval map row, or, when a server lost the touch of that row, by the 16 hours of the hold beyond the grace.
* A mount whose keep-alive did not touch for longer than about the hold minus the cache TTL, 82 hours at the defaults, such as a workspace unmounted for days or a stopped cacheman, can lose content it wrote that its cache evicted.
* A cacheman start parks cached content the server lacks for 96 hours. A mount that holds such content and does not name it in a keep-alive pass within that time, such as a workspace unmounted across a cacheman restart, can lose it once its cache evicts it. The 96 hours are fixed and do not follow `--grace`: with a longer grace the limit above grows past them, and this one comes first.
* Cacheman can evict a blob between casfs storing it and cacheman indexing it; it counts this in `remote_checks.lost_before_index` with the hash. A write whose notification casfs dropped is never indexed and is not protected.
* Cacheman cannot push back a cached tree or eval response the server lacks when one of its children, at any depth, is in no local store, such as a child a lazy mount never read. It drops such a push at the first retry of that child once the child has been missing for 30 minutes, up to about two minutes after that, and counts this once per entry in `remote_checks.dropped`. The entry is parked as at a start, and the next keep-alive pass that names it pushes it again. It does not drop the push while a wait or a ref update needs the same child.
* Cacheman drops the upload of a map result, and with `eager-push` of an object, at the first retry of a child it needs once that child has been in no local store for 2 minutes and the server lacks it, about 20 seconds later, as when a mount builds a deep tree from cached trees that name a file the server deleted. Until then, `cacheman wait` fails. When a push of the item above waits for the same child, the drop comes with that push, after 30 minutes. The local map row stays. A wait or a ref update that needs the same child is not dropped. While a mount is connected and the child stays missing, each keep-alive cycle can queue the push again, which then waits and is dropped again.
* A cache that reaches its eviction threshold during the start pass evicts entries the pass has not checked when it fills faster than the pass goes through its entries, or when the server cannot be reached; cacheman counts them in `remote_checks.evicted_unchecked`.
* A cache whose eviction finds no other entry left evicts parked entries, oldest park first, down to 80% of its threshold, including content a mount has not named yet; cacheman counts them in `remote_checks.evicted_parked`.
* An entry that a start finds missing after its park ended, and that was not used since, goes to the young end of the eviction order instead of a new park. When it is content a mount wrote that cacheman never indexed, the cache can still evict it if it turns over entirely before the mount's next keep-alive pass names it.
* A local write the server lacks that cacheman cannot push, because it is over the offline threshold or marked not to be pushed, or because cacheman is remote read-only, is not parked: it keeps its check marker and stays out of eviction permanently, and each start asks the server about it again.
* After a server lost a map row touch, the outputs of a map result that a build applied up to 8 hours after a server returned it are kept by the hold until the next keep-alive pass names them, for a pass that reaches them up to the longest touch interval of the live mounts, 10%, and an hour after the answer. A longer keep-alive outage, such as a stopped cacheman or a server that cannot be reached, can lose them. Without a lost map row touch, the eval map row keeps them for `--retention`.
* Cacheman keeps map results for 8 hours for every mount it serves, and its start pass confirms entries before mounts connect, so a mount that starts after the snapshot of a delete cycle can apply a result while its touch interval does not count in that cycle's hold. The next cycle counts it. At the defaults, any touch interval within the keep-alive limit fits the 53 hours by which the 88-hour hold exceeds what it needs.

Builds and records:

* `abfs rerun`, `abfs file-access`, and `abfs export` read eval responses that only their eval map rows keep. A response is deleted at the earliest a hold after its map row passed `--retention`, 88 hours at the defaults, and the last recorded use of a map row can be up to 44 hours before a build applied its result: a server records a use of a map row at most once per touch interval of 36 hours, and cacheman reuses map results for 8 hours without asking a server. So at the defaults the responses of a build outlast its build ref, unless a server lost the touch of the last use of a map row, or the build ended more than about 44 hours after it applied the result. These commands can then fail on a missing eval response near the end of the build's `--retention`.
* A map row touch that a server dropped or failed to write leaves the row's last use earlier, so an eval map row in use can expire earlier than `--retention` after its last use. A build then runs the step again.

Leaks, left for a later orphan sweep:

* A collector that lost its lease and deletes late can leave a row with only a condemn marker, or an `abfsgc` row without an object row.
* A map touch that a server wrote after the delete of its row writes the row again.
* An undo that failed after it kept the chunks of an object it did not finish leaves those chunks, unless it is run again.
