---
paths: ["internal/claudehook/**", "internal/opencodehook/**", "internal/codexhook/**", "internal/hookevents/**", "internal/claudesessions/**", "internal/shellinit/**", "internal/daemon/handstart*.go", "internal/daemon/sandbox_resume.go", "internal/daemon/sandbox_spool.go", "internal/daemon/sandbox_sbx_hooks.go", "internal/daemon/sandbox_sbx.go", "internal/tui/model.go", "internal/daemon/sandbox_sbx_resume.go", "internal/sbx/resume.go", "internal/tui/workstate.go", "internal/tui/modelinfo.go", "internal/daemon/workstate*.go", "internal/daemon/claude*.go", "internal/daemon/daemon.go", "cmd/quild/hook.go", "cmd/quild/main.go"]
blocking: true
---

# Agent hooks, sessions and work state

- `internal/hookevents/ledger.go` and `internal/tui/workstate.go` derive the same work state; a change to one switch is mirrored in the other.
- The daemon feeds the work ledger from `emitEvent` ahead of the mute and heartbeat bypasses.
- `agent_idle` is emitted only after the falling edge has held for `agentIdleSettle`; a raw `Stop` is not idle.
- Hook registration: a host claude pane uses the exec form (`ExecHook`) only when the probed claude version supports it (2.1.139+); an older, unknown or failed probe and every sandbox pane use the shell form. The version probe is bounded and cached by path, size and mtime.
- Claude hooks are a native `quild claude-hook` subcommand; no shell or PowerShell scripts.
- On Claude restart, a resume target the user picked explicitly keeps precedence until a hook records a different session; then the superseded pick is retired and the hook's session is the authoritative candidate. For automatic promotion via `locatedOwnSession`, use `--resume` only when the authoritative candidate's transcript is located and the pane claims it successfully; when another pane holds it, do not resume it. Never pass `--session-id` for an id that already has a `.jsonl` (claude exits 129). `session_id` and `transcript_path` are taken as one pair from the same candidate.
- Session-id records (`<data dir>/sessions/...`) live in the owning daemon's data dir. Daemon-side code resolves it with `config.QuilDir()`; native hooks (`cmd/quild/hook.go`) resolve it with `hookHomeDir()`, which reads `QUIL_HOOK_HOME` (set by the daemon in pane envs) before falling back to `config.QuilDir()`. Restore and restart resume through the shared `appendResumeTemplate`.
- Quil never attaches to an already-running agent process; hand-started agents are routed through the shell function seam.
