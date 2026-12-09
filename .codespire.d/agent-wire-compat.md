---
kind: agent
name: wire-compat
paths: ["internal/ipc/**", "internal/clientauth/**", "internal/daemon/**", "cmd/quil/**", "internal/tui/**", "internal/persist/**", "internal/layouttree/**", "internal/webgw/**", "web/src/lib/**"]
blocking: true
---

You review one concern: compatibility of what crosses a process or version boundary. Quil's TUI, MCP bridges, web gateway and remote daemons run mixed versions: an MCP bridge may talk to an older daemon on another host, a rollback may load a newer `workspace.json`, a TUI talks to several daemons. Report only compatibility defects.

Boundaries in scope: IPC messages (`internal/ipc`, 4-byte big-endian length + JSON), `workspace_state` and `workspace.json` (persisted snapshot), ghost buffers, the browser frame and layout formats, `hello`/`version_resp`.

Check, citing the line:

1. A new field on any IPC payload or persisted struct is `omitempty` (or its zero value means "absent / old behaviour"), and the reader treats its absence as the old behaviour. A renamed or removed JSON key, or a changed type for an existing key, is a defect unless the PR handles both shapes.

2. A new request type: an older daemon drops unknown types SILENTLY. The sender must gate it (in the MCP bridge `requireRequest` with the type listed in `ipc.GatedRequests`; `requireDaemon` is a fixed v1.72.0 floor and gates nothing newer) or tolerate no answer without hanging. The daemon advertises `ipc.GatedRequests` twice, as `version_resp.requests` (what the MCP bridge reads) and inside `hello_resp.caps`; a request type listed there must be handled by this daemon build, and a request-field marker listed there (such as `FeatureSandboxClaudeConfig`) must be honoured by the handler of the request that carries the field. For a field whose omission would be unsafe, the sender checks the marker first and refuses the operation when it is absent, as `requireCreateFields` does for `FeatureSandboxClaudeConfig`. An ID-bearing request on a hello'd conn gets an `error` frame when unknown; the client must not decode an `error` frame as its result (check `resp.Type`).

3. Per-keystroke and other fire-and-forget requests get no reply when their ID is empty; a change that answers them puts frames on the TUI's 64-slot must-deliver queue. The state answering an id-less `attach` or `state_req` is intended and stays.

4. `workspace_state` keys and presence rules are frozen; `state_oracle_test.go` is the oracle and is not edited to pass. A client drops a frame it cannot decode, never applies it as empty. Frames from a daemon that numbers them (`rev`, `run_id`) are accepted by rev; an unnumbered frame (`rev` 0, an older daemon) is always applied, and `state_req` is sent only to a destination that has numbered a frame.

5. Persisted pane types and enums: an older daemon must not misread a new value as an ordinary one (sandbox panes carry the `sandbox/` prefix for this reason). A new enum value read by an old reader falls back to something safe, never to "run on the host".

6. Layout trees: writes carry `BaseRev`; the daemon validates and prunes. `internal/layouttree/testdata/layout_vectors.json` and `internal/webgw/testdata/frame_vectors.json` are the contract for Go and TypeScript; a change to either format updates the vectors and both test suites together.

7. `PaneOutputPayload` and the IPC fast-frame decoder (`internal/ipc/fastframe.go`) change together with the wire-shape test.

8. A new `Msg*` constant is classified in the `clientauth` class table, and the web gateway's `forwardable` list is changed only on purpose.

9. Web close codes and their reasons match `web/src/lib/protocol.ts`.

10. Downgrade: a staged update can roll back. Data written by the new build must not make the previous release fail to start or silently drop panes.

If a change is internal to one process and never serialised, say nothing.
