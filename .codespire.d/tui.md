---
paths: ["internal/tui/**", "internal/keymap/**", "internal/clipboard/**", "internal/textsafe/**"]
blocking: true
---

# TUI (Bubble Tea v2)

- Every `MsgPaneInput` is produced through `Model.enqueueInput`. Input (keys, wheel, paste) is never sent from a `tea.Cmd`: Cmds run on separate goroutines with no ordering and swap keystrokes.
- A pane's destination (`destOfPane`) is resolved on the Update goroutine, never inside a Cmd or another goroutine.
- `MsgResizePane`/`MsgResizePanes` are produced only by `resizeAllPanes`, `diffResizes`/`sendDiffedResizes` and `overlayResizeCmd`, gated on `terminalPaintable()` and not being a follower for that destination. A new producer is a defect.
- `MsgUpdateLayout` is sent only after this client's own user changed the tree (`markLayoutChanged`), carries `BaseRev`, and never for a provisional tree. Never send it because the stored tree differs from the local one.
- A `workspace_state` frame that fails to decode is dropped, never applied as empty state. A numbered frame is accepted by `rev` per `(dest, run_id)`, never by content comparison; an unnumbered frame (`rev` 0, from an older daemon) is always applied (`acceptStateRev`). `requestStateFor` asks `state_req` only of a destination that has numbered a frame.
- Text from a daemon, remote host, agent or file (paths, names, errors, session titles, hook strings) is passed through `textsafe.Strip` / `sanitizeRemoteText` before it is drawn. Raw values stay in state; sanitising happens at render.
- Width is measured in cells (`lipgloss.Width` or `ansi.StringWidth`); `uniseg` finds cluster boundaries, never width. Never count runes or bytes as cells.
- Filesystem questions (browse, exists, home, `filepath.Abs`, git discovery) are asked of the daemon, never the local disk: the daemon may be remote.
- A one-shot request whose key can repeat (repo scan, browse, worktrees) carries a `nextReqGen` generation in `Message.ID`, and its answer is matched on key plus generation, never on content alone.
- Project, pane and group identity is `(Dest, ID)`, never the ID alone; hover/drag state is a key, never a row index.
- Bubble Tea v2 API only: `charm.land/bubbletea/v2`, `charm.land/lipgloss/v2`, `View()` returns `tea.View`, `tea.KeyPressMsg`, split mouse messages, `tea.Quit` as a value.
- The TUI's terminals answer no terminal queries (DA/DSR); replies would become input to the pane.
- The agent work-state switch in `internal/tui/workstate.go` stays in step with `internal/hookevents/ledger.go`; a change to one without the other is a defect.
- A new keybinding is an action in the `internal/keymap` registry with a dispatch tier, not a hard-coded key match in `Update`.
- Clipboard access goes through `internal/clipboard`. Text pasted into a pane is wrapped in bracketed-paste sequences only when the pane's app enabled the mode (`BracketedPasteEnabled()`, see `pastePayload`); otherwise it is sent raw.
