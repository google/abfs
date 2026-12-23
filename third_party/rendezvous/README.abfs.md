# rendezvous

Rendezvous (highest random weight) hashing, used by ABFS to shard work such
as Git pushers and remote server connections.

- Based on: https://github.com/tysonmote/rendezvous, commit `8995dea`
  ("Remove a heap allocation", 2023-05-02)
- License: MIT, see [LICENSE](LICENSE)

## Local modifications

- `rendezvous.go` is a modified version of the upstream `rendezvous.go`:
  - Scores are the SHA-1 of node and key instead of CRC-32C, and are
    compared as byte strings.
  - The type is `Hasher` (upstream: `Hash`), with `Node`, `Key` and `Score`
    byte-slice types.
  - `GetN` sorts an index slice instead of reordering the nodes.
- `LICENSE.md` is renamed to `LICENSE`, and `rendezvous.go` carries a short
  copyright and SPDX header. The upstream tests are not included. The
  `METADATA` file records the upstream source and version.

`Chasher`, which picks the keys that belong to one worker out of a group, and
its `chash` command are not derived from upstream. They live outside this
directory under the Apache License 2.0.
