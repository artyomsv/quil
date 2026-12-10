---
paths: ["internal/daemon/**", "internal/ipc/**", "internal/persist/**", "internal/ringbuf/**", "cmd/quild/**"]
blocking: true
---

# Daemon, IPC queues and locks

## The dispatch goroutine never blocks
- PTY stdin is written only through `Pane.EnqueueInput` (the per-pane writer goroutine). A direct `pane.PTY.Write` from a handler or dispatch goroutine is a defect.
- `pane.PTY.Close()` (and anything that reaps a child) never runs while holding `sm.mu` or on a dispatch goroutine; detach under the lock, close via `releasePanes` or a goroutine.
- Work a handler does that can block (filesystem walks, git, gh, docker/sbx, network) never runs on the dispatch goroutine. It runs on a worker whose number is bounded (a daemon-wide single-flight slot, or the per-conn cap for a request that parks a goroutine on a TCP conn). Every worker has a deadline; in new code, a worker parked for a TCP conn also stops waiting when that conn closes (as `handleSandboxCapReq` does with `connContext`). Only a short step with its own bound (such as `lookPathWithin`) may run inline in dispatch.
- Anything that writes into a VT emulator must drain the emulator's reply pipe (see `renderScreenshot`) and stops the drain by closing the pipe's writer, not with `em.Close` (racy against the drain's read).
- While holding `stateMu`, new code never acquires `spawnMu` or another lock held by a caller that builds or broadcasts state. Spawn flags such as `Pending` are read atomically. Fields that `PluginMu` guards are copied under `PluginMu`, released before `buildWorkspaceState` or `broadcastState` is called.

## Queue pressure (64-slot must-deliver queue per conn)
- One `broadcastState` per pass, never one per item in a loop.
- No broadcast for a change the wire payload does not carry or nobody reads.
- Fire-and-forget requests (the TUI's per-keystroke `pane_input`, and other id-less sends of that kind) get no reply when `msg.ID` is empty, including no `error`. The `workspace_state` that answers `attach` and the state that answers `state_req` are sent to id-less callers too (the TUI attaches without an ID; the browser's recovery `state_req` has none) and must stay.
- Bulk unicast replay uses `SendBlocking`, not `Send` in a loop.
- `ipc.EncodeFrame` returns a fresh, never-pooled slice; no `sync.Pool` or buffer reuse there.

## Protocol and state
- `workspace_state` JSON keys and `omitempty` presence are frozen; a new field is `omitempty`. `state_oracle_test.go` is never edited to make a test pass.
- `buildWorkspaceState` holds `stateMu` for its whole body and bumps `stateRev` last.
- `handleHello` stays synchronous.
- A new `Msg*` type gets a class in the `clientauth` class table in the same PR; no second rights check inside a handler.
- A read-only conn's handler never spawns, writes, resizes, records a CWD or clears `GhostSnap`; a new view handler needs a read-only branch.
- Resize handlers refuse degenerate geometry and follower sends (`applyResizes`).
- Text typed into a pane ends with `\r`, never `\n`.

## Lifecycle
- The warm shell pool is built in `Start()` after plugin overrides load, never in `New()`; it is never used for restored, sandboxed or instance-arg panes.
- A restart (`restoring=false`) resumes a recorded session only when the pane owns the record (`ownsRecord`).
- Snapshot/ghost writes keep temp + rename; the daemon lock file is never deleted.
