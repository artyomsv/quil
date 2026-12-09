---
paths: ["internal/claudehook/**", "internal/opencodehook/**", "internal/codexhook/**", "internal/hookevents/**", "internal/claudesessions/**", "internal/tui/workstate.go", "internal/tui/modelinfo.go", "internal/daemon/workstate*.go", "internal/daemon/claude*.go"]
blocking: true
---

# Agent hooks, sessions and work state

- `internal/hookevents/ledger.go` and `internal/tui/workstate.go` derive the same work state; a change to one switch is mirrored in the other.
- The daemon feeds the work ledger from `emitEvent` ahead of the mute and heartbeat bypasses.
- `agent_idle` is emitted only after the falling edge has held for `agentIdleSettle`; a raw `Stop` is not idle.
- Hook registration: a host claude pane uses the exec form (`ExecHook`) only when the probed claude version supports it (2.1.139+); an older, unknown or failed probe and every sandbox pane use the shell form. The version probe is bounded and cached by path, size and mtime.
- Claude hooks are a native `quild claude-hook` subcommand; no shell or PowerShell scripts.
- A restart of a claude pane whose session transcript exists uses `--resume`, never `--session-id` for an id that already has a `.jsonl` (claude exits 129). `session_id` and `transcript_path` are taken as one pair from the same candidate.
- Session-id records (`$QUIL_HOME/sessions/...`) are read and written only through `QuilDir()`; restore and restart resume through the shared `appendResumeTemplate`.
- Quil never attaches to an already-running agent process; hand-started agents are routed through the shell function seam.
