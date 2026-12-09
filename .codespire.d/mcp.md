---
paths: ["cmd/quil/mcp*.go", "internal/daemon/create_req.go", "internal/daemon/task*.go", "internal/daemon/workstate*.go", "internal/daemon/screenshot*.go", "internal/daemon/mcp_spawn*.go", "docs/mcp.md"]
blocking: true
---

# MCP bridge (`quil mcp`)

- A tool that sends a request type newer than the oldest supported daemon calls `requireDaemon` / `requireDaemonAtLeast` with the release that added it, or `requireRequest` when the type was added on a branch. An older daemon drops unknown types silently; an ungated tool reads as a timeout.
- Version gates compare against `VersionRespPayload.Requests` when present; never infer support from the version string alone.
- `create_pane` / `create_tab` never accept raw program arguments from the agent. Options are plugin toggle NAMES resolved daemon-side by `resolveToggles`; unknown names and two names from one group are refused, never dropped.
- Worktree repo roots are resolved daemon-side from the CWD, never built by the bridge.
- `agent_state` empty means unknown; no code or tool text may treat it as idle.
- Typed input (`send_to_pane`, `delegate_task`, `send_keys enter`) ends with `\r`. Multi-line text to an AI pane is a bracketed paste followed by `\r` after the settle delay.
- `delegate_task` to a deferred AI pane boots it and refuses; it never pastes into an agent that has not loaded.
- Unscoped list tools skip a failing REMOTE host and record the error on the host; a failure of a named host or the local daemon fails the call.
- Values wrapped in `<<REDACT>>…<</REDACT>>` are stripped before reaching the pane and appear only as `[REDACTED]` in `mcp_log` output. A new tool that logs arguments goes through the same redaction.
- A new or renamed tool, or a changed parameter, updates `docs/mcp.md`, the server instructions in `cmd/quil/mcp.go`, and the tool count wherever it is stated.
- A tool waiting on the daemon checks `mcpBridge.dead` so a dropped link fails at once instead of timing out.
- `QuilMCP` on the pane is the only opt-in for injecting the quil MCP server into an agent's config.
