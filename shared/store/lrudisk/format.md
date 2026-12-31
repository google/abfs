# `lrudisk` Storage Format

This document specifies the on-disk directory layout and binary file formats
used by `shared/store/lrudisk` (analogous to Git's `Documentation/technical/*-format.txt`
specifications).

## General Conventions

- All multi-byte binary integers in `manifest.snap` and `manifest.wal` are
  encoded in **little-endian** byte order.
- Object keys are 20-byte raw SHA-1 digests (`entities.Hash`, `HashSize = 20`).
  In binary manifest files, keys are stored as 20 raw bytes. In filesystem paths
  under `objects/`, keys are formatted as 40 lowercase hexadecimal ASCII
  characters.
- Checksums use **IEEE CRC-32** (`hash/crc32.IEEE`, polynomial `0xedb88320`),
  stored as a 4-byte little-endian unsigned integer.
- Strings (`meta`) are UTF-8 byte sequences without a NUL terminator, prefixed
  by a 2-byte length.
- All file replacements that must be crash-atomic (`objects/*`, `manifest.snap`,
  `shards.meta`) are written to a temporary file in the same filesystem and
  moved into place via `rename(2)`.

---

## Directory Layout

A store rooted at `<Dir>` has two layouts depending on `Options.Shards` (a power
of 2 in `[1, 256]`):

### Single-Shard Layout (`Shards = 1`)

```text
<Dir>/
  store.lock          Exclusive flock(2) file preventing concurrent opens
  manifest.snap       Compacted binary snapshot (version 1)
  manifest.snap.tmp   Temporary staging file during snapshot compaction
  manifest.wal        Append-only binary write-ahead log
  tmp/                Staging directory for obj-* temporary files (wiped on open)
  objects/            Content-addressed object payload tree
```

### Multi-Shard Layout (`Shards = N`, `N ∈ {2, 4, 8, 16, 32, 64, 128, 256}`)

```text
<Dir>/
  store.lock          Single top-level exclusive flock(2) file for all shards
  shards.meta         Plaintext layout marker ("shards=<N>\n")
  shards.meta.tmp     Temporary staging file during initial creation
  shards/
    00/               Shard 0
      manifest.snap
      manifest.wal
      tmp/
      objects/
    01/               Shard 1
      ...
    <N-1 in %02x>/    Shard N-1
```

#### `shards.meta` Format

- A single ASCII line of the form:
  ```text
  shards=<N>\n
  ```
  where `<N>` is the base-10 shard count (power of 2 in `[2, 256]`).
- Written atomically via `shards.meta.tmp` (`fsync` + `rename(2)`) before shard
  subdirectories are initialized.
- On reopen, `New()` refuses to open a directory whose `shards.meta` disagrees
  with `Options.Shards`, refuses to open a `Shards = 1` directory (one with
  root `objects/`, `manifest.snap`, or `manifest.wal`) with `Shards > 1`, and
  refuses to open a directory containing `shards/` if `shards.meta` is missing.

#### Shard Routing

Each 20-byte key is assigned to a shard using the top `log2(N)` bits of its
first byte:

```text
shardIndex = uint(key[0]) >> (8 - log2(N))
```

For example, with `N = 16`, `shardIndex = key[0] >> 4` (the first hex nibble
`0`–`f`). Because object directories are also keyed on the leading hex characters
of the hash, each shard only populates its own slice of the directory prefix
space (e.g., shard `00` creates only `000`–`0ff` subdirectories), keeping the
total directory count bounded at 4,096 for `Levels = 2` rather than multiplying
by `N`.

---

## Object File Format (`objects/`)

Unlike Git loose objects (which prepend `<type> <size>\0` and zlib-compress the
payload), `lrudisk` stores **verbatim caller-supplied bytes** with no internal
header or framing:

- Path layout (where `hex` is the 40-char lowercase hex encoding of `key`):
  - `Levels = 2` (default): `objects/<hex[0:3]>/<hex[3:40]>`
  - `Levels = 3`: `objects/<hex[0:3]>/<hex[3:6]>/<hex[6:40]>`
- Content: exact payload bytes passed to `Put`, `PutAsync`, or `PendingPut`
  (in `GCPServer`, this is the encoded object stream matching the object's
  `meta` encoding string, such as `"zstd"` or `"raw"`).
- Write protocol:
  1. Create `tmp/obj-*` via `os.CreateTemp`.
  2. Write all payload bytes (calling `fsync(2)` if `Options.Fsync` is true).
  3. Close the file descriptor.
  4. `rename(2)` into the final path under `objects/` (creating parent shard
     directories as needed, and calling `fsync(2)` on the parent directory if
     `Options.Fsync` is true).
  5. Update the in-memory `lruIndex` and enqueue a `walOpPut` event.

On startup, `tmp/` is unconditionally removed and recreated, discarding any
partial temp files from an earlier crash without scanning `objects/`.

---

## Snapshot File Format (`manifest.snap`)

`manifest.snap` is a self-contained binary image of a shard's metadata string
table and its full LRU list at a point-in-time sequence number `snapSeq`.

```text
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                magic = "ALRU" (4 bytes)                       |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                version = 1 (uint32, LE)                       |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                snapSeq (uint64, LE, low 32)                   |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                snapSeq (uint64, LE, high 32)                  |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|      numMetas (uint16, LE)    |  meta[0] len (uint16, LE) ... |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
| ... meta[0] bytes ... meta[numMetas-1] len & bytes ...        |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                numEntries (uint64, LE, 8 bytes)               |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
| entry[0] (30 bytes: key[20] | size[8] | metaID[2])            |
| ...                                                           |
| entry[numEntries-1] (30 bytes, ordered LRU -> MRU)            |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                CRC-32 IEEE over all preceding bytes (4 bytes) |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
```

### Section-by-Section Specification

- **Header (18 bytes):**
  - 4-byte signature: ASCII `'A'`, `'L'`, `'R'`, `'U'` (`0x41 0x4C 0x52 0x55`).
  - 4-byte format version number (`uint32`): must be `1`.
  - 8-byte snapshot sequence number (`uint64`, `snapSeq`): the shard's monotonic
    `seq` counter at the moment the in-memory snapshot was captured. During
    startup recovery, WAL mutations with `seq <= snapSeq` are ignored.
  - 2-byte metadata table count (`uint16`, `numMetas`): number of interned
    metadata strings that follow (`0 <= numMetas <= 65535`).

- **Metadata String Table (`numMetas` variable-length records):**
  Repeated for each `id` from `0` to `numMetas - 1` (ID `0` is always the empty
  string `""`):
  - 2-byte byte length (`uint16`, `metaLen`).
  - `metaLen` bytes of UTF-8 metadata string content.

- **Entry Count (8 bytes):**
  - 8-byte unsigned count (`uint64`, `numEntries`).
  - Readers reject any snapshot where `numEntries > fileSize / 30` before
    pre-allocating the in-memory map and slot slice.

- **Object Entries (`numEntries` fixed 30-byte records):**
  Ordered strictly from **least-recently-used (LRU tail)** at index `0` to
  **most-recently-used (MRU head)** at index `numEntries - 1`. Replaying these
  records sequentially with `lruIndex.put()` restores the exact doubly-linked
  list order without storing pointers or timestamps on disk.

  Each 30-byte record consists of:
  - 20-byte object key (`entities.Hash`, raw SHA-1 digest).
  - 8-byte object size (`uint64` interpreted as `int64`; must be `>= 0`).
  - 2-byte interned metadata ID (`uint16`, `metaID`), indexing into the
    Metadata String Table above.

- **Trailer (4 bytes):**
  - 4-byte `crc32.IEEE` checksum computed over every byte from byte `0`
    (`magic`) through the last byte of `entry[numEntries - 1]`.
  - No trailing bytes are permitted after the 4-byte checksum; any extra bytes
    invalidate the snapshot.

### Snapshot Persistence & Corruption Behavior

- Compaction writes to `manifest.snap.tmp`, flushes its `bufio.Writer`, always
  calls `f.Sync()`, closes the file, and atomically `rename(2)`s it over
  `manifest.snap` (syncing the parent directory when `Options.Fsync` is true).
- On startup, any leftover `manifest.snap.tmp` is removed before loading.
- If `manifest.snap` is corrupted (invalid magic/version, truncated read,
  impossible entry count, negative size, CRC mismatch, or trailing garbage),
  the shard logs a warning, resets its in-memory LRU index to empty, and deletes
  both `manifest.snap` and `manifest.wal`.

---

## Write-Ahead Log Format (`manifest.wal`)

`manifest.wal` is an append-only stream of zero or more self-framed,
individually checksummed records appended between snapshot compactions.

### Record Framing (`7 + payloadLen` bytes)

```text
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|  op (1 byte)  |    payloadLen (uint16, LE)    |  payload ...  |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                      ... payload (payloadLen bytes) ...       |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|            CRC-32 IEEE over [op, payloadLen, payload]         |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
```

- 1-byte opcode (`op`).
- 2-byte payload length (`uint16`, `payloadLen`, `<= 65535`).
- `payloadLen` bytes of opcode-specific payload.
- 4-byte `crc32.IEEE` checksum computed over the 3-byte record header (`op` +
  `payloadLen`) concatenated with `payload`.

### Record Types

#### Opcode `1`: `walOpPut` (Insert / Replace)

`payloadLen` MUST be `38` (45 bytes total on disk):

- 8-byte sequence number (`uint64`, `seq`).
- 20-byte object key (`entities.Hash`).
- 8-byte object size (`uint64` interpreted as `int64`; must be `>= 0`).
- 2-byte metadata ID (`uint16`, `metaID`).

Applied during replay only if `seq > snapSeq`; inserts or updates the entry and
moves it to the MRU head.

#### Opcode `2`: `walOpTouch` (Promote to MRU)

`payloadLen` MUST be `28` (35 bytes total on disk):

- 8-byte sequence number (`uint64`, `seq`).
- 20-byte object key (`entities.Hash`).

Applied during replay only if `seq > snapSeq`; moves `key` to the MRU head if
present (no-op if absent). Touch events are best-effort and may be dropped under
heavy load if `touchCh` is full.

#### Opcode `3`: `walOpDelete` (Remove Entry)

`payloadLen` MUST be `28` (35 bytes total on disk):

- 8-byte sequence number (`uint64`, `seq`).
- 20-byte object key (`entities.Hash`).

Applied during replay only if `seq > snapSeq`; removes `key` from the LRU index
if present. Emitted by `Delete()`, background LRU eviction, and stale-entry
self-healing on `Open()`.

#### Opcode `4`: `walOpMetaDef` (Define Metadata String)

`payloadLen` MUST be `12 + strLen` (`19 + strLen` bytes total on disk):

- 8-byte sequence number (`uint64`, `seq`).
- 2-byte metadata ID (`uint16`, `metaID`).
- 2-byte string length (`uint16`, `strLen`).
- `strLen` bytes of UTF-8 metadata string.

Emitted automatically by `manifestLoop` immediately before the first `walOpPut`
that references a `metaID` not yet persisted in the current snapshot or WAL.
During replay, `walOpMetaDef` records are registered unconditionally (regardless
of `snapSeq`) so subsequent `walOpPut` records can resolve their `metaID`.

---

## Recovery, Compaction, and Crash Semantics

### Startup Sequence (Per Shard, Executed in Parallel Across Shards)

1. Remove any leftover `manifest.snap.tmp` and wipe `tmp/`.
2. Read and verify `manifest.snap` (if present), pre-allocating `lruIndex` for
   `numEntries` and recording `snapSeq`.
3. Sequentially read `manifest.wal` from offset `0`:
   - For each record, verify header completeness, payload completeness,
     `crc32.IEEE`, and opcode/length validity.
   - Apply valid records (respecting `seq > snapSeq` for `Put`/`Touch`/`Delete`).
   - Track `validOffset` (byte offset immediately after the last valid record)
     and `maxSeq`.
   - On the first truncated, corrupt, or invalid record, stop scanning and
     truncate `manifest.wal` via `ftruncate(2)` to `validOffset`.
4. Set the shard's `seq = max(snapSeq, maxSeq)` and open `manifest.wal` with
   `O_CREATE | O_RDWR | O_APPEND`.
5. Start `manifestLoop`, `evictLoop`, and `writeWorker` goroutines. If
   `totalBytes > maxBytes` (e.g., `MaxBytes` was lowered between restarts),
   signal immediate background eviction.

### Runtime Compaction

1. `manifestLoop` buffers WAL appends in a 256 KiB `bufio.Writer`, flushing
   every `Options.FlushInterval` (default `1s`; calling `walFile.Sync()` if
   `Options.Fsync` is true).
2. When `walBytes >= Options.CompactThreshold` (default `16 MiB` per shard) —
   and during `Close()` — `manifestLoop` captures a point-in-time snapshot of
   `s.seq` and `lruIndex.snapshotLRUtoMRU()`, writes and atomically renames
   `manifest.snap`, then closes and truncates `manifest.wal` (`O_TRUNC`) back to
   `0` bytes.
3. If the process crashes *between* renaming `manifest.snap` and truncating
   `manifest.wal`, restart loads the new snapshot (`snapSeq`) and skips all
   already-included WAL entries with `seq <= snapSeq`.

### Divergence Between `objects/` and Manifest After Ungraceful Crashes

Because startup never scans `objects/` and WAL flushing is asynchronous by
default (`Fsync: false`, `FlushInterval: 1s`):

- **Tracked in manifest, missing or truncated on disk** (e.g., deleted/evicted
  right before a crash before `walOpDelete` flushed, or a renamed file left
  empty/truncated on a host crash with `Fsync: false`): **self-heals lazily** on
  `Open()`, which checks `os.ErrNotExist` and `fstat(2)` size against the
  recorded manifest size, removes the stale slot (and deletes the truncated file
  if still at the same generation), emits a `walOpDelete`, and reports a cache
  miss.
- **Present on disk, absent from manifest** (e.g., written right before a crash
  before the `walOpPut` flushed, or remaining after a corrupt snapshot reset):
  remains uncounted on disk until a future `Put` of the same hash atomically
  overwrites it and re-tracks it in the manifest.
