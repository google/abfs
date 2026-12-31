# cachemancompat

Fails when an `abfs` client and a cacheman daemon built from two checkouts (`-base` and
`-head`) cannot work together **and** the virtual interface versions in
`shared/version/version.go` do not make them refuse each other.

After every package upgrade, clients and cacheman run with mixed versions: cacheman
keeps running the previous binary until it restarts, while new mounts, `ninjago` and CLI
commands use the new one. The interface-version check (`abfs doctor`,
`doctor.PreflightCheck`) refuses such pairings only if the versions were bumped. This
tool makes a missed bump fail in CI instead of in the field.

Scope: this is a first step. It catches the regressions its scenarios exercise, not every
possible client <-> cacheman incompatibility.

## Usage

```sh
# Build base and head and run the cacheman scenarios across versions (minutes):
go run ./tools/cachemancompat -base /path/to/base-checkout -head .
```

Run it from the `-head` checkout (see Limits). `-base-abfs` / `-head-abfs` reuse prebuilt
`abfs` binaries; `-keep-tmp` keeps the scratch directory (binaries, cacheman logs) for
debugging. A failure report includes the last lines of the cacheman debug log and output,
so it stays useful after the scratch directory is deleted. The checkouts are only read:
everything is built into the scratch directory.

Each checkout builds its own `abfs`, `tools/cachemancompat/runner` and
`tools/cachemancompat/probe`, so the base must contain this tool. Until a release does
(the first one that includes it), the tool prints that the base predates it and exits `0`
without checking. A `-head` without them, or a `-base` that is not an abfs checkout (no
`shared/version/version.go`), is a harness error.

Exit status: `0` compatible (possibly with warnings) or skipped because the base predates
this tool, `1` incompatible, `2` tool or harness error, or interrupted. Linux only.

## How it decides

The client <-> cacheman contract lives in imperative code (HTTP paths, status codes,
client shims for older responses), so the verdict comes from exercising the API across
versions, not from comparing source.

1. **Probe** (`probe/`): each checkout's own probe prints its four interface version
   constants as JSON. This tool reads the probe output of other versions, so fields are
   only ever added to it, never renamed or removed.
2. **Version gates**: a client's interface-version check refuses a cacheman whose
   `CachemanABFSImplementedVersion` is older than the client's
   `ABFSCachemanRequiredVersion`, or whose `CachemanABFSRequiredVersion` is newer than the
   client's `ABFSCachemanImplementedVersion`. This is evaluated for *new-client->old-cacheman*
   (HEAD client, base cacheman) and *old-client->new-cacheman* (base client, HEAD cacheman).
   If HEAD's client refuses HEAD's own cacheman (a required version bumped above what the
   same tree implements), the check fails: every mount would refuse after the upgrade.
3. **Cross-version scenarios**:
   - Each checkout's own scenario runner (`runner/`) is built, so a release runs its own
     scenarios. Other versions of this tool run it, so its flags (`-cache-dir`) and its
     output (one JSON object per line with `Scenario` and `Err`) are only ever added to.
   - For each direction, the client side's runner and CLI commands (`cacheman ping`,
     `cacheman remote-ok`, `cacheman wait`, `ws list`) first run against a cacheman built
     from the same tree; if that fails the tool exits `2`.
   - The same runner and CLI commands then run against a cacheman built from the other
     tree. A runner that crashes, exits with an error or times out counts as a failed
     scenario.
   - In a direction the versions do not refuse, a failed scenario fails the check, with
     the constants to bump. In a direction the versions refuse, it is a warning: the bump
     declares the pairing incompatible, but only `abfs doctor` / `doctor.PreflightCheck`
     enforce it, so running mount daemons and other unchecked paths still break. A refused
     direction without failures is reported as compatible despite the bump.

## Limits

- Behavioral changes are caught only as far as the scenarios reach. For example,
  `workspace-ref-update-during-upload` covers a workspace ref update that references a
  snapshot not uploaded yet (cacheman runs without `--eager-push`, so the update
  triggers the upload), not uploads racing with other traffic.
- The in-process remote server and the registry of object types it decodes come from the
  checkout the tool runs from, not from `-base` or `-head`; run it from `-head`.
- A bump protects only the commands that run the interface-version check
  (`doctor.PreflightCheck`: mount, remount, unmount, ws mount); other clients such as
  `ninjago` do not check it. The tool does not check that the bump is enforced.
- The CLI <-> mount daemon interface (`.abfs.sock`) is a separate interface and is not
  covered.
