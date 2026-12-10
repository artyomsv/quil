---
paths: ["cmd/quil/mcp*.go", "internal/ipc/protocol.go", "internal/clientauth/rights.go", "internal/daemon/create_req.go", "internal/daemon/daemon.go", "internal/daemon/task*.go", "internal/daemon/workstate*.go", "internal/daemon/screenshot*.go", "internal/daemon/mcp_spawn*.go", "docs/mcp.md"]
blocking: true
---

# MCP bridge (`quil mcp`)

- A tool that sends a request type newer than v1.72.0 lists the type in `ipc.GatedRequests` and gates on `requireRequest(tool, reqType, minVersion)`, with the release that first handles it as the fallback floor. `requireDaemon(tool)` is a fixed v1.72.0 floor (`mcpDaemonMinVersion`) and gates only that feature set. An older daemon drops unknown types silently; an ungated tool reads as a timeout.
- `requireRequest` trusts the daemon's advertised request list when it is non-empty and falls back to the version only when it is empty; a new gate never infers support from the version string while that list is present.
- AI panes created by `create_pane` / `create_tab` take plugin toggle NAMES, resolved daemon-side by `resolveToggles`, and never raw `instance_args`; unknown names and two names from one group are refused, never dropped. Raw `instance_args` stay supported for non-AI plugins (such as SSH) behind the full-rights check.
- Worktree repo roots are resolved daemon-side from the CWD, never built by the bridge.
- `agent_state` empty means unknown; no code or tool text may treat it as idle.
- Enter is encoded as `\r`, never `\n` (`send_to_pane`, `delegate_task`, `send_keys enter`). A paste that is submitted is the bracketed paste first, then `\r` after a settle delay (`pasteEnterDelay` for `send_to_pane`; the daemon's own settle in `delegateTask`). `send_to_pane` honours `press_enter=false` (default true) and then sends no Enter, pasted or not.
- `delegate_task` to a deferred AI pane boots it and refuses; it never pastes into an agent that has not loaded.
- Unscoped list tools skip a failing REMOTE host and record the error on the host; a failure of a named host or the local daemon fails the call.
- `stripRedactMarkers` removes a matching `<<REDACT>>`/`<</REDACT>>` pair around a single-line value and delivers the enclosed text unchanged; `redactMarkerRe`'s `.` does not cross a newline, so a pair around a multi-line value reaches the pane as written. A change that claims multi-line support changes the regexp (`(?s)`) and its tests together. The MCP interaction log never carries the value: `send_to_pane` and `delegate_task` log a byte count and a redaction count. `mcpLogger.Log` passes only the detail field through `redactSecrets`; the tool name and pane ID are written unfiltered into the line, and the file name is `filepath.Base` of the pane ID. A new tool that logs argument text logs counts, not the text.
- A new or renamed tool, or a changed parameter, updates `docs/mcp.md`, the server instructions in `cmd/quil/mcp.go`, and the tool count wherever it is stated.
- `QuilMCP` on the pane is the only opt-in for injecting the quil MCP server into an agent's config.
