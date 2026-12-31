# dagsync Internal Architecture

This document describes the internal workings of the `dagsync` package, intended for contributors.

## Core Concepts

### Files Map

- `dagsync.go`: Main logic, `DAGSync` struct, state transitions (`transit`), execution loop (`run`, `runNext`), and event handling (`handle`).
- `requests.go`: Defines `Request` interface and implementations (`PutObjectRequest`, `AddMapRequest`, `PutRefsRequest`, `PhonyRequest`).
- `queue.go`: `PriorityQueue` implementation for scheduling nodes.
- `messages.go`: Internal message types sent via `Mailbox`.
- `mailbox.go`: Unbounded channel implementation to prevent blocking sends.

### Node State Machine

Each node (`node` struct) moves through various states:

1.  **HolderState**: Initial state. Represents an object that is not requested explicitly and not mentioned by the server as a missing link, but is a dependency of another object.
2.  **InitialLinkBuildingState**: We are resolving the node's links (dependencies).
3.  **FailedLinkBuildState**: Resolving the links failed; it is retried after a cooldown.
4.  **QueuedState**: Node is ready to be executed (degree is 0, meaning all dependencies are satisfied).
5.  **RunningState**: Node is currently being executed by a worker.
6.  **BlockedState**: Node has dependencies that are not yet uploaded (degree > 0).
7.  **FixingLinkValidationState**: Server rejected the upload due to missing links; dagsync is attempting to resolve them.
8.  **FailedState**: Upload failed; waiting for cooldown before retry.

### Dependency Graph

- `deps`: Map of dependencies (nodes this node depends on).
- `revDeps`: Map of reverse dependencies (nodes that depend on this node).
- `degree`: Number of unsatisfied dependencies. When `degree` reaches 0, the node can be moved to `QueuedState`.

## Critical logic

### Execution Loop (`run`)

The `run` method is the main event loop. It listens for messages from the `mailbox` and processes them sequentially in `handle`. After handling messages, it attempts to schedule jobs via `runNext`.

### Missing Link Handling

When the server returns `remote.ErrObjectLinkValidation` (often inside `PutObject` or `AddMapResult`), it means we tried to upload an object but the server rejected it because it doesn't know about some children/dependencies.

`dagsync` handles this by:
1.  Parsing the missing links.
2.  Creating new nodes for them (if they don't exist).
3.  **Crucially**, linking these new nodes as dependencies to the failed node (`deps`/`revDeps` updates).
4.  Retrying the node after the new dependencies are processed.

### Maintenance

The `maintain` method runs periodically (`MaintenanceRunInterval`). It cleans up `HolderState` nodes that are orphaned (no deps, no revDeps) and have not been touched for `PlaceholderNodeTimeout`. It also removes nodes that failed permanently, after a hold time. This prevents memory leaks from unused nodes.

## Testing

Tests use `shared/remote/servers/inmemory` to mock the remote server behavior.
- Use `waitForObjects(t, updater, count, timeout)` to wait for async uploads to complete.
- Use `d.State(tag)` to inspect internal node state.

## Gotchas

- **Blocking**: `dagsync` relies on `degree` counting. If you add a dependency but don't properly update the `degree` of the parent when the dependency is completed, the parent will hang in `BlockedState`.
- **Concurrency**: `DAGSync` is thread-safe for public methods, but internal state is protected by a single `lock`.
- **Placeholders**: A node can be created as a "placeholder" (HolderState) when referenced by another node. It stays a placeholder until explicitly requested (e.g. `PutObject`).
