---
paths: ["internal/sandbox/**", "web/src/components/CreatePaneDialog.svelte", "internal/daemon/paste_image.go", "internal/daemon/hello.go", "internal/ipc/hello.go", "internal/daemon/clients.go", "internal/config/config.go", "web/src/lib/dialog.ts", "web/src/components/dialog/SetupStep.svelte", "internal/config/settings.go", "internal/ipc/protocol.go", "internal/tui/dialog.go", "internal/tui/sandbox_field.go", "internal/daemon/create_req.go", "internal/daemon/split_req.go", "cmd/quil/mcp_tools.go", "cmd/quil/mcp_tools_projects.go", "internal/sbx/**", "internal/daemon/sandbox*.go", "internal/daemon/daemon.go", "cmd/quil/sandbox*.go", "internal/claudetoken/**", "internal/userenv/**", "internal/clientauth/**", "internal/ipc/auth.go", "internal/ipc/acl*.go", "internal/ipc/token.go", "internal/ipc/server.go", "internal/daemon/auth*.go", "internal/daemon/audit*.go", "internal/daemon/rights*.go", "internal/daemon/tokens*.go", "internal/webgw/**", "cmd/quil/web*.go", "cmd/quil/clients.go", "cmd/quil/dialtcp*.go", "web/src/lib/app.svelte.ts", "web/src/lib/connection.ts", "web/src/lib/login.ts", "web/src/components/Login.svelte", "web/src/lib/storage.ts", "web/src/lib/client.ts", "web/src/lib/files.ts", "web/src/lib/protocol.ts", "internal/debugserver/**", "cmd/quil/main.go", "cmd/quild/main.go", "docker/sandbox/**"]
blocking: true
---

# Security boundaries: sandbox panes, client auth, web gateway, pprof

## Sandbox panes
- A sandbox pane never falls back to a host spawn. An unavailable engine or an unsafe mapping fails the spawn with `SpawnError` on the pane.
- The docker mount set is the boundary: no `--privileged`, `--cap-add`, `--network` or extra mounts. The read-only Git pins hold, including against replacing a parent directory of a pin. Only the active linked worktree's own admin directory is writable (for its index and HEAD), with its `config.worktree` and `gitdir` pinned read-only. `objects`, `hooks`, `config`, `modules` and the other worktrees' admin directories stay read-only, and an ordinary checkout's `config.worktree` is pinned read-only too, even when the file is absent.
- Containment checks run on symlink-resolved paths; a string-prefix check on unresolved paths is a defect. `$QUIL_HOME` inside a mounted path is refused.
- A new or changed daemon-side read of agent-writable content (any host directory a sandbox pane mounts read-write, such as `$QUIL_HOME/sandbox/panes/<id>`, the shared Claude config `$QUIL_HOME/sandbox/claude` or the sbx hook tree `$QUIL_HOME/sandbox/sbx/<sandbox>`) never leaves that pane's or sandbox's own tree: it goes through an `os.Root` opened at that tree's trusted root (for per-pane Claude config, the pane mount root), never a shared ancestor such as `$QUIL_HOME/sandbox`, and reaches agent-controlled subdirectories relative to it. Where the tree's own root is agent-replaceable, resolution rejects any link that crosses it.
- Persisted sandbox pane types keep the `sandbox/` prefix.
- A Docker claude-code pane refuses to spawn without a hook binary. Hook setup for an sbx pane is best effort.
- Quil never stores its own copy of a Claude credential (the OS user environment holds the token); only Codex's `auth.json` is copied, into the pane's own `CODEX_HOME`. The sandbox token sign-in flow runs only on an explicit `token` choice: an unset or unrecognised `sandbox.auth` resolves to `browser`.
- Quil publishes no sandbox image; the user builds one from `docker/sandbox/Dockerfile`. No code or default adds a `docker pull` or an image name on a registry.
- Every non-interactive `sbx` call (create, mount, probes, copy, stop) goes through the client's `Runner`. Only the interactive ones start on the pane's PTY: the pane's own `sbx exec -it` (`ExecArgs`) and the user-triggered `sbx login` (`startSbxLogin`), which needs the pane's terminal for its device flow. A new profile file that decides what runs on the host or what the cage allows is covered by `PinnedFiles`; a pane whose pinned files no longer match the trusted digest is refused, never run anyway.

## Client auth (TCP listener, tokens)
- Refuse TCP attaches that name a live client ID or a known-principal grace reservation belonging to a different principal. The local socket can reclaim an ID. A TCP client naming a restart reservation with an unknown principal can attach as an ordinary client while the slot stays reserved for the local principal.
- `admitRequest` is the one rights check point. A new `Msg*` constant needs a class in the class table; an unclassified type is admin. `TestClassTable_MatchesSpec` is updated, never loosened, to pass.
- Never log a token, key, nonce, proof or login code; log a token by id only. `QUIL_TOKEN` is never read from argv.
- Known-answer vectors in `clientauth/scram_test.go` are never changed to make a test pass.
- Store callbacks under the store lock never call back into the Store.
- The TCP listener binds only a loopback IP literal (`localhost` and names refused), checked before bind and after.

## Web gateway
- An addition to the `forwardable` allow-list ships with the UI that uses it; token, shutdown, kill, create or destroy types need an explicit decision in the PR.
- The daemon reader in `bridge.run` is never paused.
- The login code and key never appear in a URL, argv or a log. The key is checked in `web_open` before any daemon dial.
- Host is loopback only and the CSP is exactly the one in `checks.go`. WebSocket upgrades, login and API writes require the page's exact Origin; API GETs may omit Origin but must match it when present. The API's fetch-metadata, session and key checks stay.
- WebSocket close codes are a contract with `web/src/lib/protocol.ts`; change both together.
- `frame_vectors.json` and `layout_vectors.json` are changed together with both the Go and TypeScript tests.

## pprof (`internal/debugserver`)
- Listens only when `QUIL_PPROF` is set, only on a loopback literal (a name is never resolved), on a private mux, with `?seconds=` clamped.
