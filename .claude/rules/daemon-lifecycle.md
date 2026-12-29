---
description: Daemon startup, shutdown, restore, snapshots, IPC queues, event queue lock discipline, and ghost buffers. Load when touching the daemon, the IPC layer, or persistence.
paths:
  - "**/internal/daemon/**"
  - "**/internal/ipc/**"
  - "**/internal/persist/**"
  - "**/internal/ringbuf/**"
  - "**/internal/shellinit/**"
  - "**/cmd/quild/**"
---

# Daemon Lifecycle

Extracted verbatim from `.claude/CLAUDE.md`. Loaded only when the files above are in play.

## IPC transport queues

### `internal/ipc/`

Length-prefixed JSON protocol (4-byte big-endian uint32 + JSON). Each `Conn` owns TWO 64-slot queues — `critCh` (must-deliver: state, responses, ghost replay, lifecycle) and `outCh` (droppable: live `MsgPaneOutput` broadcast frames) — drained by a priority `sendLoop` (critical-first). `Conn.Send`/`sendFrame` are non-blocking (this is the DAEMON-side path; `ipc.Client.Send` is not — see below); `SendBlocking` (unicast bulk: ghost replay + attach event replay, which routinely exceed 64 frames — two full 256 KB ghost buffers = 64 chunks) waits for `critCh` to drain below half capacity (`sendHeadroom`) instead of tripping the overflow close — backpressure slows only that client's replay, the reserved half keeps concurrent broadcast criticals from hitting a replay-saturated queue, and it aborts on conn close (`ErrConnClosed`) or a caller cancel channel (`ErrSendCanceled`, daemon shutdown). `Broadcast` marshals once and fans the SAME frame out via `enqueue(frame, droppable)` where `droppable = msg.Type == MsgPaneOutput` — there is no clone, and the comment at `server.go:610` is the contract: `EncodeFrame` returns a **freshly allocated, never-pooled** slice on every call, so all per-conn `sendLoop`s can share it read-only. That freshness is relied on by `Send`, `SendBlocking` and the `Broadcast` fan-out at once, and it is also what makes the decode side's payload aliasing safe — so `EncodeFrame` must never grow a `sync.Pool` or any other buffer reuse, which is the next optimization someone reaches for and would break all four at the same time. **The same ban applies to `ReadMessage`'s read buffer, for a different reason**: `parseEnvelope` returns `Message.Payload` as a slice ALIASING that buffer rather than copying it (the `json.Unmarshal` fallback copies, so the two decode paths have different lifetime semantics — check which one ran before reasoning about a retained payload). `data` is `make([]byte, length)` per call and `io.ReadFull` copies out of the `bufio.Reader`, so no alias ever points at shared state today; pooling or reusing it would turn into cross-frame payload corruption with nothing else failing. `TestReadMessage_PayloadsDoNotShareBackingArrays` pins it. The alias is confined to `pane_output` — every other type goes through `json.Unmarshal`, which is why the long-lived `tab.Layout = layout` that `handleUpdateLayout` stores through `SessionManager.SetTabLayout` is structurally out of reach of it; `Send` (unicast: ghost replay, MCP responses) is always must-deliver. A full `outCh` DROPS the frame silently (tracked via `Dropped()`) — the conn survives (lossy live output, cosmetically superseded by the next frame). A full `critCh` trips a CAS-guarded overflow (`ErrSendOverflow`), logs once, and spawns `go c.Close()` — only a genuinely wedged peer is disconnected; other clients are never blocked. `sendLoop` also enforces a 30 s `SetWriteDeadline` per frame as a belt-and-suspenders catch for kernel-buffer wedges — and that deadline is a **PROGRESS window, not a patience limit**, which is the correction the 2026-08-11 incident forced. `write` used to return false on any error and let `sendLoop` exit, documented as "the read side detects the matching error + runs `handleConn`'s defer cleanup": true for a peer disconnect, FALSE for a deadline, which is a LOCAL timeout on a live socket the reader sees nothing wrong with. `sendLoop` is the only drainer of `critCh`, so its silent exit produced a conn that read forever and could never write again — the daemon kept accepting requests and queueing must-deliver answers for FOUR MINUTES until `critCh` hit 64/64 and the overflow path finally closed it, while a TUI holding 33 tabs sat starved behind "the local daemon is gone — its panes are lost" over a daemon that was healthy throughout (its snapshot loop never missed a 30 s tick). Two documented contracts depended on the close that never came: `SendBlocking`'s own comment ("deadline trips → conn closes → done fires → this returns" — it instead spun on its 2 ms poll, so a ghost-replay attach into a stalled conn would spin until daemon shutdown) and `Flush`'s, since `pending` stops decrementing the moment `sendLoop` is gone, burning the full timeout on every TUI exit. **`write` now closes the conn itself** (DIRECT, never `go c.Close()` — `closed` must be true before `sendLoop` exits, or `SendBlocking`'s guard still passes against a dead drainer, which is the window the CLIENT-side half of the incident lived in: five hours of every send paying the full `clientSendTimeout`), with `defer c.Close()` at the top of `sendLoop` as the structural backstop so no future return path can leave the conn open. **A deadline expiry WITH PROGRESS is not a failure and does not close**: the deadline bounds one `Write` call, not the peer's health, and a large state frame into a nearly-full buffer can legitimately outlast the window while the peer drains continuously — exactly the slow-but-alive TUI that got dropped. Zero bytes in a whole window is the wedge; anything else is backpressure, and the enqueue-side overflow close remains the bound on a peer merely too slow to keep up. The retry MUST resume at `frame[n:]` — `Write` reports what it placed before giving up, so re-sending the prefix desynchronises a length-prefixed stream, i.e. corruption rather than a drop. **A REFUSED write deadline is reported once per conn** (`reportDeadlineRefused`) rather than discarded: `stdioConn` answers `os.ErrNoDeadline` for every frame, so remote conns have no ceiling at all and the overflow close is their only bound — a real gap that used to be discoverable only by reading the transport. Once per conn because `SetWriteDeadline` runs before EVERY write and every one of them fails over ssh; `DEBUG` for `ErrNoDeadline` (a documented property of a supported transport) and `WARN` for anything else (a Unix socket refusing what it should support). The write window is a **per-conn field** set at construction (`newConnWithWriteWindow`), never a mutable package var — every live `sendLoop` reads it, including ones outliving the parallel test that made them, which is a race the detector catches only sometimes; `TestNewConn_UsesTheProductionWriteWindow` pins the production wiring, because every other test in that file constructs conns through the seam and would not notice `newConn` drifting off `writeDeadline` (verified by mutation: a 1 s window leaves the package green). Regression tests in `conn_writestall_test.go` drive **real** deadlines over `net.Pipe` rather than a fake `net.Conn`, because a fake returning `os.ErrDeadlineExceeded` from `Write` keeps passing even if `SetWriteDeadline` is never called — and the ssh transport is exactly that case in production, since `stdioConn` answers `os.ErrNoDeadline` and remote conns run with the overflow close as their only bound. `Server.ConnCount()` exposes the live count for tests. **`ipc.Client.Send` (every TUI→daemon frame: input, resize, layout, requests) routes through `SendBlocking` with a `clientSendTimeout` grace period, NOT through the non-blocking `Conn.Send`** — the overflow→`Close` policy exists so a daemon can drop one wedged peer rather than stall its fan-out, and a client has no fan-out to protect, so on a client it only ended the session (2026-08-09: 69 must-deliver frames from one broadcast on a 64-slot queue, three self-inflicted disconnects in 70 seconds). On expiry the conn is closed and `ErrSendOverflow` returned, i.e. the pre-existing behaviour with a grace period in front of it — an undelivered must-deliver frame must surface as a link error rather than be reported as accepted. **The bound is load-bearing, not defensive**: deferring to `sendLoop`'s 30 s write deadline instead would park `inputForwarder` for 30 s, and since `inputForwardBuffer` is 1024 deep and `enqueueInput` blocks rather than drop a keystroke, a filled buffer blocks the Update goroutine — the whole TUI, not just input. `inputDrainTimeout` (2 s) is deliberately shorter, so exit out-waits nothing. Daemon-side per-event size caps (4 KiB Message, 1 KiB per Data value — fits a multi-line excerpt in `data.excerpt`, front-truncated with `…[truncated]` marker, reserved `_quil_truncated` flag) live in `internal/daemon/event.go:toPaneEventPayload`

### Protocol base: hello, error replies, numbered typed state (ADR-32)

`internal/ipc/hello.go` adds `hello`/`hello_resp`/`error`/`state_req` under
`ProtocolVersion = 1`, sent fire-and-forget from the same funnel as the
pre-existing `client_hello` — `sendClientHello` (`cmd/quil/hello.go`), every
durable dial (TUI, every MCP bridge, a redial). Nothing in this phase blocks
waiting on `hello_resp`: making it mandatory now would refuse a fleet the
version gate already tolerates a mix of. **Error replies go only to an
ID-BEARING request on a conn whose `hello` registered `proto >= 1`**
(`helloRegistry.protoOf`, `internal/daemon/procreport.go`; the send side is
`Daemon.replyError`/`sendError`, `internal/daemon/hello.go`, which checks
`msg.ID == ""` first) — an id-less send (the TUI's own per-keystroke
messages) gets nothing whatever the conn's protocol, the same silence it
always had. A pre-3a MCP bridge's
`requestWithTimeout` matched a response to its request by correlation id ALONE
and never checked `resp.Type`, so handing it an `error` frame for a request it
does not know would have it decode the error payload as if it were the tool's
own result. Any conn that never says hello (an old build, a bare probe like
`quil status`) sees exactly the old silence: an unknown or malformed request
is dropped with no reply. **For a conn that HAS said hello, only `unknown_type`
is universal** — the default dispatch arm (`daemon.go`'s message-type switch)
sends it for any `Type` the switch has no case for. `bad_payload` answers
exactly two handlers so far, `handlePaneHistoryReq`/`handlePaneHistoryEntryReq`
(plus `handleHello`'s own malformed-hello case, which runs before the conn is
even registered) — every OTHER handler still decodes a payload it cannot read
the pre-3a way, its own typed error field or a log, unchanged by this phase.
`handleHello` must stay synchronous — frames on one conn dispatch in order,
which is the only thing guaranteeing a request sent right after `hello` is
already seen as non-legacy.

`internal/ipc/state.go` replaces the old `map[string]any` `workspace_state`
builder with typed `WorkspaceState`/`TabState`/`PaneState`/`ProjectState`,
keeping the SAME JSON keys and the SAME presence rules (`omitempty` only where
the map wrote conditionally) — a frozen copy of the old builder
(`internal/daemon/state_oracle_test.go`) is compared field-for-field against
the typed one, so do not "fix" that file to make a test pass; if the two
disagree the typed builder is what is wrong. `buildWorkspaceState`
(`daemon.go`) takes `Daemon.stateMu` for its WHOLE body and bumps `d.stateRev`
**last**, immediately before returning: rev order must equal content order, or
a client applying frames by number could adopt a lower rev that actually
describes newer state. `RunID` is minted once per daemon process, so a client
tells a restart (rev restarting at 1) from a stale frame of the same run.
`state_req` (`handleStateReq`, `internal/daemon/staterev.go`) answers with the
current state numbered like any other frame and needs no attach — a script or
bridge can ask cold.

Client side (`internal/tui/staterev.go`): a `workspace_state` this client
cannot DECODE is never applied as an empty state (that would reconcile every
tab away for one malformed frame) — it is dropped, and for a destination that
has already applied at least one numbered frame (so the daemon is known to
answer `state_req`), exactly one `state_req` goes out: single-flighted per
destination, an 8 s timeout, generation-guarded so a late timeout cannot clear
a newer request's own bookkeeping. A frame that DOES decode is refused only by
number (`acceptStateRev`) — `rev <= ` the highest already applied for that
`(dest, run_id)` — never by comparing content, because every frame is a full
snapshot and there is nothing to reconcile a skipped number against.
`forgetStateMark` runs on reattach (`internal/tui/reconnect.go`): a restarted
daemon's numbering starts over, so what this client has "seen" for that
destination must be forgotten outright, not merely superseded. `refused`
(`ipc.ErrCodeRefused`) answers a request the conn's rights do not allow
(phase 4) — see `.claude/rules/client-auth.md`. Full context and the wire-format table: ADR-32,
`docs/architecture.md`.

### Shared data (ADR-33): groups, recent folders, notes

Project groups, recent folders and pane notes moved from client files onto
the daemon that owns the projects and panes they describe. `WorkspaceState.SharedData`
(`shared_data`, broadcast-only) is `true` on every frame a 3b daemon sends, so a
client decides PER DESTINATION whether that daemon answers for its own
groups/recent/notes or the client still keeps its own files for it.
Both frame builders (`buildWorkspaceState`, `snapshot()`) take the group and
recent lists from the SAME `sm.mu` hold as the projects (`SnapshotView` →
`workspaceStateFromView`): read in a second hold, a rename between the two
sent projects naming a group their own frame's list lacked, and every client
kept that old name as an empty group for good.

Five new id-bearing request types, all in `internal/ipc/shared.go`:
`set_project_group` and `group_op` (create/rename/delete) mutate
`SessionManager.groups` (`Project.Group` plus the daemon's own group-name
list — `internal/daemon/shared.go`) and are answered with `OpRespPayload`
through `answerOp`, exactly like the pre-existing project mutations: no ID on
the request, no answer. `note_get`/`note_set` (`internal/daemon/notes.go`)
read and write `QUIL_HOME/notes/<pane-id>.md` on the daemon's own machine.
`shared_import` (`internal/daemon/shared_import.go`) is the one-time pull of
a client's old files.

**Note I/O never runs on the dispatch goroutine.** `handleNoteGet` and
`handleNoteSet` each spawn a worker; every read and write of a pane's note
holds `Pane.noteMu`, a LEAF lock scoped to that one pane, across the revision
check and the file write together, so two saves racing the same base cannot
both apply. `PluginMu` is never held across the I/O and nothing already
holding it calls in. `NoteRev` is an `atomic.Uint64` rather than
`noteMu`-guarded specifically so the workspace-state build (a bare `Load()`,
no lock) never waits behind a slow save's disk I/O. It is MONOTONIC: a
delete increments it exactly like a save (never resets to 0), so "no note
right now" is an empty file at a nonzero revision and only 0 itself means
"this pane has never had a note" — resetting on delete would let a save based
on a revision the delete had already invalidated silently overwrite whatever
a later writer put there. **`handleNoteSet` answers before it stores the
bumped revision or asks for a broadcast** — `respondTo` runs first, `Store`
and `requestBroadcast` after, on the same goroutine — so a state frame
carrying the new `note_rev` can only reach the wire behind the save's own
answer on that conn's ordered queue, never ahead of it; without that order a
client's own save could race its own frame and misread itself as a conflict.
Restore adopts a pane with no persisted `note_rev` but an existing note file
as revision 1 (this daemon's own pre-3b local note), stored once before the
pane is published to any other goroutine, so no lock is needed there.

**`ImportShared` is one check-and-apply under `sm.mu`, never a merge.**
Groups apply only while the daemon holds no group and no grouped project;
recent applies only while its own list is empty — so of several clients
importing at once, at most one actually changes anything, and the rest find
the first one's data already there. The notes half of an import runs on a
worker like any other note write, per pane under that pane's `noteMu`,
applied only while the pane has NO note history: `NoteRev` still 0 AND no
note file on disk. The rev check under `noteMu` is the guard that keeps a
deleted note deleted. The client (`internal/tui/sharedimport.go`) offers only
panes its frame showed at `NoteRev == 0`, but that frame can be old by the
time the worker runs — another client can save and then delete the note in
between, leaving no file and a nonzero rev (a delete never resets it). The
file check covers a note on disk that no rev records yet.

**The client sends a note only when its pane id is on that daemon and on no
other connected one** (a copied workspace can give two daemons the same pane
id). So a destination's notes kind WAITS (`notesWaiting`) while any other
connected destination has not sent a workspace frame yet
(`paneInventoryMissing`); its groups and recent folders go at once, and the
notes follow in a notes-only import once every pane id is known
(`sendWaitingNotes`, run on every applied frame), built from the waiting
destination's NEWEST frame. "Known" means a frame on the CURRENT connection:
a lost link or a reattach forgets that destination's pane ids
(`forgetImportFor`), so an old connection's list never opens the wait.
**A parked host keeps the wait closed, deliberately** (#247 N-3): its last
known pane list is not used to open it, so while one connected host sits
parked with no frame on its current connection, every other host's notes
wait — on a long outage, until the next launch. Speed is the only cost; a
note sent to the wrong daemon cannot be taken back, and the parked host may
come back holding the same pane id. A note file `LoadNotes` cannot read keeps
the notes kind pending in `shared-import.json`, like one the request budget
left out, so the next launch reads it again.

**Recent folders are recorded from the request, never guessed.**
`RecordRecentCWD` is called only for a directory the request itself named and
that actually resolved — `resolveRequestedCWDRecording` wraps
`resolveRequestedCWD` for `handleCreatePane`/`handleCreateTab`'s first pane
and the MCP `create_pane_req` path, and `recordRequestedCWD` covers the
browsed directory of a worktree create (whose pane itself lands in the new
checkout, not the browsed folder). A defaulted, empty, or template-derived
CWD is never recorded, and there is no pruning tick — the list is capped at
`ipc.MaxRecentCWDs` (5) and the client still filters it through `dirs_exist`
when the pick list opens.

Caps enforced daemon-side (`internal/ipc/shared.go`): 256 KiB per note (a
note stored before the cap existed may be larger; a save up to its stored
size is accepted, so it stays editable but cannot grow), group
names 1–32 runes validated through `internal/textsafe` (moved out of
`internal/tui/remotetext.go` so the daemon can apply the identical rule to a
name from any IPC client), 64 groups per daemon, 5 recent folders, 8 MiB per
`shared_import` request.

### Broadcast subscription (`MsgSubscribe`)

`Broadcast` consults `Conn.wantsFrame(msg.Type)` BEFORE `enqueue`, so the
fan-out described above skips a conn entirely rather than queueing to it. Only
`MsgPaneOutput` is ever filtered — `wantsFrame` returns true for every other
type, because a client excusing itself from PTY bytes still needs workspace
state, its own request responses, ghost replay and lifecycle frames.

**The flag is inverted so the ZERO VALUE means subscribed** (`Conn.noPaneOutput`,
an `atomic.Bool` because the opt-out arrives on the conn's read goroutine while
`Broadcast` reads it from whichever goroutine is emitting). A client that never
sends `MsgSubscribe` — every TUI, and any build predating the message — receives
exactly what it did before. `SubscribePayload.PaneOutput` is a `*bool` for the
same reason one level up: absent means "leave it alone", so the message stays
extensible without every sender having to restate every flag.

The only producer of the opt-out today is the **MCP bridge** (`cmd/quil/mcp.go`),
whose `readLoop` discarded every broadcast (`if msg.ID == "" { continue }`) after
paying a socket write daemon-side and a frame decode locally — multiplied by
however many bridges are attached (17 observed in one session). It sends the
message best-effort at startup: an older daemon ignores the unknown type and
keeps sending everything, which is the previous behaviour.

`handleSubscribe` (`daemon.go`) writes only the ARRIVING conn's flag — there is
no lookup by client id, so one client cannot alter another's subscription — and
logs only on a real change, because any process that can open the socket can
loop the message and would otherwise churn `quild.log` through its rotation.
Wiring is pinned by `TestHandleSubscribe_DispatchArmStopsPaneOutputForThatClientOnly`
(real socket, two clients) rather than by a direct handler call, and the
transport half by `TestBroadcast_SkipsPaneOutputForOptedOutConnOnly`.

### ATTACHED clients vs CONNECTED conns

`Server.ConnCount()` counts every IPC connection; it does **not** count clients.
Every live MCP bridge holds a conn for its whole lifetime and those outlive the
TUI, so in an ordinary session (21 conns observed, mostly bridges) `ConnCount()
== 0` essentially never happens. Anything that means "nobody is driving this
daemon any more" must therefore ask a different question. `Daemon.clients`
(`internal/daemon/clients.go`, a `clientRegistry` with its own leaf mutex, never
`sm.mu`) is the set of conns that have sent `MsgAttach` — grown from a bare
`attachedConns` set into a full record per client (id, conn, `attachedAt`, raw
`cols`/`rows`, `cwd`, `lastInputAt`, overlay claims) once several TUIs on one
daemon needed to elect a size master among them; see "Multi-client" below.
`registerClient`/`attachClient` add on `handleAttach`, `forgetAttachedClient`
removes a LOST link from `onClientDisconnect`, `detachClient` removes a clean
exit (`MsgDetach`, before the conn closes). A bridge that never attaches is
correctly not a client. Shipped once against the raw conn count and it was
inert in exactly the case it was written for.

`onClientDisconnect` runs from `handleConn`'s defer, which calls `removeConn`
BEFORE invoking it — so the set is already exclusive of the client that just
left and needs no self-filtering. That ordering is load-bearing; check it before
relying on a count read inside the callback.

### Multi-client: registry, size master, output hold, layout rev

Several TUIs can attach to one daemon and see the same workspace (projects,
tabs, panes, layout, the active tab of each project). What changes is only
where clients would otherwise conflict: who sets a PTY's size, what a freshly
attaching client's live output does to its history replay, and which client an
untargeted MCP command reaches.

**Client identity.** `AttachPayload.ClientID` is minted once per TUI PROCESS
(`uuid.NewString()`) and sent on every attach and reattach to every
destination — never persisted, so two TUIs on one machine never share it. An
attach with no id (an older client, a test) gets `anon-<uuid>`, scoped to that
conn. Ids are bounded (`maxClientIDLen`, `truncateField`) and used only as a
map key and a display value.

**Master election (`clientRegistry.electLocked`, `internal/daemon/clients.go`).**
Each PTY has one size, so exactly one attached client — the size master — may
set it: the OLDEST attached client with a PAINTABLE RAW geometry
(`eligible`: `cols >= daemonMinClientCols && rows >= daemonMinClientRows`,
40×10, the daemon-side mirror of the TUI's `terminalPaintable` floor — the two
MUST move together, since a daemon floor below the TUI's would elect a window
the TUI itself refuses to size panes from). The RAW value matters: a
console-less client attaches at 0×0, and electing it on `handleAttach`'s
80×24-defaulted `clientSize` is the 1×1 incident
([[headless-attach-reflows-all-panes]]) coming back through a new door — a
shrink below the floor (`setGeometry`, fed by `MsgClientGeometry`) drops
eligibility and re-elects AT ONCE, with no grace, because the client is still
attached and the daemon knows immediately.

**Raw means the WINDOW, and the attach carries it separately.**
`AttachPayload.Cols`/`Rows` are the first pane's SPAWN size — the pane
interior `attachMessage` computes (window minus sidebar, chrome and border).
The raw window rides beside them in `WinCols`/`WinRows` (`win_cols`/`win_rows`,
omitempty; 0x0 below the paintable floor exactly like `client_geometry`), and
`attachWindowSize` (`clients.go`) feeds the registry — eligibility and
`list_clients` — from that pair, falling back to `Cols`/`Rows` only when it is
absent (an older client). Electing on the interior made a paintable window
near the floor ineligible (80x12 sends a 78x8 interior, under 40x10); the
first `WindowSizeMsg`'s `client_geometry` hid that on launch, but a reconnect
or runtime host attach (`attachToDest`) sends no geometry after it, so a
returning master lost its slot to a follower
(`TestClientDispatch_ReattachNearTheFloorKeepsTheSlot`,
`TestAttach_ReconnectCarriesTheRawWindow`).

A master whose LINK IS LOST (no `MsgDetach`) keeps its slot for
`master_grace_minutes` (`[daemon]`, default 3, clamped 0–60, `internal/config`;
0 = no grace) — but ONLY while another client that was attached at the moment
of loss is still attached (`reservation.protects`): the grace exists to protect
FOLLOWERS from a resize while the master might still come back, and with no
follower left to protect it would only make a relaunched TUI (a new id, since
the id is per-process) wait for nothing. A clean exit sends `MsgDetach` (from
`closeClient`, riding the existing `Flush`, not a `tea.Cmd` — the Update loop
is already gone on the exit path) and skips the grace entirely: `detach` elects
with no reservation. `take_control` (`MsgTakeControl`, no payload, keymap
action `client.take_control`, no default key, plus a palette command) makes
the sender master at once if it is attached and eligible, overriding any
reserved slot; an ineligible or unattached sender is ignored with a debug log,
never an error.

**After a daemon restart**, the registry is runtime-only, so `size_master`
(the master's id) is also written to `workspace.json` (top level, omitempty)
on every snapshot. Restore turns it into a reservation with no `protects`
condition, for `min(grace, 30s)` (`restartReserveCap`) — TUIs reattach with
their SAME process id within seconds of a restart, so the previous master
reclaims its slot (`attach` hands the reservation's `attachedAt` back to the
returning record, so it stays the oldest) and nothing resizes.
`AttachPayload.Reattach` separates those reconnects from a COLD start: the
TUI sets it once THIS PROCESS has attached to that destination before
(`Model.attachedOnce`, written by both attach paths and never cleared) — not
by which path sends it, because a destination unreachable at launch gets its
first attach from `finishReconnect`. After an unclean
stop (reboot, kill) the next TUI is a new process with a new id, and a first
attach (`Reattach` false) from a different id that is the ONLY attached client
clears the restart reserve and is elected at once — otherwise it would be a
follower for 30 s with nobody to protect. Reconnecting clients still wait, and
so does an attach with NO `ClientID`: a TUI older than this feature sends
neither field, so its reconnect is indistinguishable from a cold start.

**Size authority (`applyResizes`, `internal/daemon/daemon.go`).** `resize_pane`
and `resize_panes` share one implementation. A resize applies only from the
master conn (`isMasterConn`), with one exception: while there is no master
AND no reserved slot (`sizeAuthorityOpen`), any attached client's resize
applies — today's single-client behaviour. A refused resize is dropped with no
log line, because a follower on an older build sends one on every broadcast.
`resize_panes` is the BATCHED form clients send for a window resize or a
split-drag release across many panes; the plan's per-resize `pane_size` frame
was replaced with one `pane_sizes` frame per APPLIED batch, sent to every
OTHER attached conn on the must-deliver queue BEFORE any `pty.Resize` call —
`sendLoop` drains that queue ahead of pane output, so a follower's VT holds the
new size before the child's own repaint at that size arrives; without it the
repaint lands in the OLD-sized VT and is reflowed, the unpaired-resize
corruption `ResizeVT`'s contract forbids. One frame per BATCH, never per pane,
because a resize burst across 40+ panes would otherwise put 40+ must-deliver
frames on a follower's 64-slot queue at once (the 2026-08-09 shape, again).

**Stale-broadcast races are closed with a per-pane size generation, not a
lock across record-and-send.** Every applied resize numbers the pane
(`Pane.sizeSeq`, bumped before the `pane_sizes` frame leaves, so the frame and
the later-recorded `Cols`/`Rows` share the number) and stamps it on the wire in
both `PaneInfo.SizeSeq` (workspace-state broadcasts) and `ResizePanePayload`
(`pane_sizes` frames, field `SizeSeq`); a follower TUI's `PaneModel.adoptDaemonSize`
adopts only `seq >= daemonSizeSeq`, so a workspace-state broadcast racing a
`pane_sizes` frame from the same batch can never undo it, and reattach resets
the counter (a fresh daemon incarnation renumbers from zero). A failed
`pty.Resize` sends a second `pane_sizes` with the PREVIOUS size and a newer
seq — a rollback is a newer announcement, not an undo, and `Cols`/`Rows` stay
at whatever the syscall actually left the PTY at.

**Accepted gap: a follower attaching INSIDE a batch.** `sendPaneSizes` picks
its recipients before the `pty.Resize` calls, and `Cols`/`Rows` are recorded
after them. A follower whose FIRST attach lands between the two misses the
frame, and its attach state can still carry the pre-batch size. Its VT then
takes the new size from the next broadcast (seconds later) with no PTY redraw
to pair it: one unpaired correction, once, on that pane. Accepted as rare
(it needs a master resize and a new follower in the same instant); the cost
is a one-time garble, not a lasting one.

**Output hold (`internal/daemon/outputhold.go`).** A client attaching while
panes are writing must receive each pane's history replay and its live output
EXACTLY ONCE, in order — without a hold, a live broadcast frame can land in
the middle of the replay, or bytes written between the snapshot and the replay
finishing arrive twice. `handleAttach` calls `beginOutputHold(conn)` BEFORE
building the state frame: it sets `ipc.Conn.holdPaneOutput` (an atomic bool
`Broadcast`'s `wantsFrame` already checks, the same shape as `noPaneOutput`)
and then waits (`holdDrainTimeout`, 2s, polled every 2ms) for any live frames
already queued on the conn's droppable `outCh` to drain — those bytes are
already covered by the replay snapshot about to be taken, so without the wait
a busy client received them again, behind the state frame. `Pane.outPos`
(runtime-only, never on the wire) is the total bytes ever appended to a pane's
stream; `flushPaneOutputGeneration` reads `start := pane.outPos` in the SAME
`PluginMu` span as the `OutputBuf` write, so a hold entry's position and the
replay's `OutputBuf` snapshot can never disagree about what has been sent.
Every flush during a hold is copied into that conn's hold (`holdOutput`,
keyed by `*ipc.Conn` under the daemon's `holdMu` leaf lock) BEFORE the ordinary
broadcast. Two locks, always taken `holdGate` → `holdMu`: `holdGate` (an
`RWMutex`) makes "publish to `OutputBuf`, append to the hold, then broadcast"
one step against setting or clearing the conn's flag (a flush holding it for
READ; every hold that starts or ends holding it for WRITE) — without it a flush
could append and broadcast to a conn whose flag flipped in between, either
duplicating the bytes or losing them. **The read lock is taken BEFORE the
`OutputBuf` write and `outPos` advance, not after them**: taken after, a whole
`handleAttach` fitted between publication and broadcast — its replay already
carried the bytes (`end = outPos`), its hold never saw the flush, and the
resumed broadcast sent them again to the now-unheld conn (`ONEONEEND`,
`TestHold_AttachInsideAPublishedFlushGetsItsBytesOnce`, seam
`afterFlushPublish`). So the flush takes `holdGate` → `PluginMu`, and nothing
anywhere takes `holdGate` while holding a `PluginMu` (`beginOutputHold`,
`finishOutputHold`, `dropOutputHold` and `handleAttach`'s replay span all keep
the two apart). The gated span does no I/O and spawns nothing, which is why
the mouse-mode `broadcastState` (decided inside the `PluginMu` span, sent
after the gate because it builds the whole workspace — `sendLoop` prefers the
must-deliver queue only when both queues hold a frame at once, so an idle one
usually writes the chunk BEFORE the state frame; enabling is unaffected since
the TUI's emulator sees `?1000h` in the chunk and tracking is local OR daemon,
while disabling leaves a few-millisecond window where the daemon flag is still
true after the chunk cleared the local one, so a wheel notch can type SGR
mouse escapes into a program that just turned tracking off — accepted as far
smaller than the existing 250 ms `mouseModeBroadcastCooldown` gap) and the bell / hand-start / OSC 133 /
plugin detectors run AFTER it: the hand-start conversion restarts the pane,
and a flush re-entered from there would ask for the read lock again behind a
waiting writer.

On release, held chunks are deduped against `end[paneID]` (the replay's own
stream-position snapshot, read in the same `PluginMu` span as the `OutputBuf`
bytes it replayed): a chunk fully covered by the replay is dropped, one
straddling `end` is re-encoded from the overlap point, and the rest are sent
in order through `SendBlocking` (must-deliver, so nothing sent after the flag
clears can overtake them). Each hold is bounded at 4 MiB
(`outputHoldLimit`) per conn; a pane that would pass it loses ALL its held
bytes for that conn (never a partial pane) and gets one `redrawKick` at
release instead — the conn itself is never closed for this. `finishOutputHold`
rechecks under both locks before clearing the flag, because a flush can append
between an empty-batch check and the finish; the recheck is what sends it
round again rather than losing it. `onClientDisconnect` (`dropOutputHold`)
discards a conn's hold without sending — `SendBlocking` would return
`ErrConnClosed` and the drain loop stops anyway.

**Layout revision (`Tab.LayoutRev`, spec §7).** Each tab's stored tree carries
a `uint64` revision, persisted as `layout_rev` (omitempty) and put on the wire
in every broadcast's per-tab entry. `SetTabLayout` (`SessionManager.SetTabLayout`,
`internal/daemon/session.go:1124`, under `sm.mu`, unchanged lock) now takes
`UpdateLayoutPayload.BaseRev *uint64`: a nil `BaseRev` (an older client) or one
equal to the tab's current revision stores, bumps the revision and
broadcasts; a stale one is refused — no store, no broadcast, a debug log
only. **The `// No broadcastState() — avoids feedback loop` note is
retired**: a layout write now broadcasts, because clients no longer re-send
on mere disagreement (they only send a change their OWN user made — see
`tui-rendering.md`'s Layout sync), so the loop the old comment guarded
against is now structurally impossible, not merely avoided by omission.

The broadcast goes through its OWN trailing-edge coalescer,
`requestBroadcast` (`internal/daemon/broadcast_coalesce.go`, 50 ms,
single-flighted under its own `broadcastMu` — modeled on the snapshot
debounce's shape, but a separate timer, not a reuse of it). A burst it needs
to fold does not come from a border-drag release or an arrangement action —
`finishSplitDrag` and `applyTabArrangement` each call `markLayoutChanged` for
the ONE tab they changed, and there is no `sendAllLayouts` sweep any more.
It comes from `rebuildTabs` calling `markLayoutChanged` for SEVERAL tabs
within one broadcast-processing pass on the SAME client (each an empty
stored layout describing itself, or an awaiting-panes condition just
satisfied — see "Layout sync between clients" in `tui-rendering.md`), and
from several different clients each accepting a write inside the same
window. `sendDiffedLayouts` sends one `MsgUpdateLayout` frame PER TAB (unlike
the resize batching above), so those land as separate `handleUpdateLayout`
calls moments apart; the coalescer is what turns them back into one
broadcast rather than one per accepted write.

**MCP unicast targets (`internal/daemon/mcp_targets.go`).** `close_tui` and
`set_active_pane`'s focus frame used to broadcast to every attached TUI; both
now reach exactly ONE conn, via `targetConn(clientID)` — an explicit,
attached `client` id, or (empty) whichever client typed most recently, falling
back to the OLDEST attached client when nobody has typed yet. `targetConn`
does not delegate to `mostRecentlyActiveConn`'s own "nobody typed" answer (the
newest attached client) because the two callers want different defaults for
that state. The implicit pick skips read-only viewers (and so does
`mostRecentlyActiveConn`, which `defaultCWD` reads); an explicit id is honoured
as asked, viewer or not. With no attached non-viewer client (headless, or only viewers), `close_tui`
sends nothing and logs, and `set_active_pane` still switches the shared active
tab and broadcasts state — only the unicast focus frame has nobody to reach.
`list_clients` (`handleListClientsReq` → `listClients`, `clients.go`) reports
every attached client — id, `attached_at` (RFC 3339), raw `cols`/`rows`,
whether it holds size master, `last_input_at` — merged with the hello
registry's `role`/`pid`/`exe` by conn, read AFTER `clients.mu` is released
since each registry keeps its own leaf lock.

**`defaultCWD(conn)` chain** (`daemon.go`): the requesting conn's own recorded
`cwd` (when it is an attached client) → the master's `cwd` → the most
recently active client's `cwd` → the daemon's own `os.Getwd()`. Every step
shares ONE probe deadline (`spawnDirProbeTimeout`) and skips a candidate
directory string already tried, so the ordinary single-TUI case — where every
step names the same client — cannot pay the dead-directory timeout more than
once. `conn` is nil for every restore/recovery caller, which starts at step 2
(the master). An MCP bridge never attaches, so `create_pane` with no CWD
resolves through steps 2–3, keeping today's behaviour of opening in a TUI's
directory rather than the daemon's frozen one.

**A split follows the pane it is split from first** (`splitSourceCWD`, 2026-10-22):
the TUI's `create_pane` carries `FromPaneID`, and when it picks no folder (a
plugin with no setup step — terminal, k9s, lazysql) the new pane opens in THAT
pane's live `Pane.CWD`, tmux's rule. The folder is validated like any
client-supplied one and NOT recorded as recent (the user picked nothing); when
it is gone, or the source is a SANDBOX pane (its CWD is a path inside the cage,
which may also exist on the host — `/tmp` — so it is never consulted), the fallback is
`projectCWD` — the project root, as a new tab gets — and only then the chain
above. A pane in another tab, or an unknown id, is ignored. MCP and the
browser send no `FromPaneID` and keep the chain above unchanged.

### A per-pane broadcast is a queue-pressure decision, not a detail

Two rules the overlay retention work had to learn, both instances of the
2026-08-09 critical-queue shape and both general beyond overlays:

- **Batch the broadcast to the PASS, not the item.** An eviction sweep can
  reclaim several panes on one tick; `publishOverlayEvictions` emits one
  `broadcastState` for however many went, and `destroyOverlay` deliberately
  emits none. N back-to-back full workspace-state frames onto a 64-slot
  must-deliver queue is the documented force-disconnect shape, and each frame
  also drives a full `applyWorkspaceState` reconciliation on every attached
  client.
- **Do not broadcast a change the payload does not carry.** A visibility-only
  `MsgUpdatePane` skips both the broadcast and the snapshot request: neither
  overlay timestamp is on the wire or in the snapshot
  (`includeOverlays=false`), so the frame carried zero changed state — on a
  path that now fires on every tab switch.
- **Do not broadcast a change nobody will read.** An unseen-only
  `MsgUpdatePane` (the TUI reporting its green "finished while you were away"
  mark, see `hooks-and-sessions.md`) skips the broadcast and keeps only the
  debounced snapshot request: the client that sent it owns the live value and
  seeds from the daemon's copy exactly once, at attach — and it sends one of
  these per completion, dozens in a burst while the attach replay re-derives
  marks across a large workspace. `updateTouchesBroadcastState` omits `Unseen`
  on purpose; the field is on the wire and on disk, just not worth a frame. The
  two quiet fields share ONE exit in `handleUpdatePane`, gated on a quiet field
  being PRESENT and the predicate false — so a payload carrying both cannot slip
  past either half, and a new field nobody has listed still broadcasts. An OLDER
  daemon has no such exit and broadcasts a full frame per report; unreachable
  from a release TUI (the version gate demands an exact match per destination),
  reachable only when a non-release TUI skips the gate.

The overlay-specific side of this (per-client visibility claims, the LRU cap,
the policy clamp) lives in `plugins.md`, which is scoped to
`internal/tui/overlay.go`; it is not repeated here.

## Startup and readiness

### Daemon single-instance guard

`cmd/quild/main.go` calls `daemonAlreadyHealthy(config.SocketPath())` (`cmd/quild/guard.go`) BEFORE `daemon.Start()` — if a healthy daemon is serving the socket, it logs and exits cleanly (`quild already running`) instead of proceeding. Without this, `ipc.Server.Start()` unconditionally `os.Remove`s the socket and re-listens, so every redundant `quild --background` spawn would steal the socket from the running daemon and orphan it (kept alive headless, holding `quild.log` open — breaking rotation — and leaking RAM). The check is a real `MsgVersionReq`/`MsgVersionResp` handshake (`daemonAlreadyHealthyWithin`, 2 s), NOT a bare `ipc.NewClient` dial: a **wedged** daemon (accepts connections but never processes IPC — see `snapshotWatchdog`/`wedge_regression_test.go`) or a foreign process squatting the path would both accept a dial, and deferring to either would wrongly refuse a legitimate startup. Only a genuinely healthy daemon defers the spawn; a stale/wedged/foreign socket is left for `Server.Start` to reclaim. Residual TOCTOU: two daemons that both fail the handshake before either listens can still race (availability-only, same-UID; proper fix is a cross-platform advisory lock — deferred)

**The advisory lock now exists.** `cmd/quild/lock.go`'s `acquireStartupLock` takes an exclusive OS lock on `<QUIL_HOME>/quild.lock` before the handshake probe runs, held for the daemon's whole life and released by the OS on exit or crash — closing the TOCTOU two daemons starting together could hit (measured 2026-09-26: two concurrent `daemon start` over ssh produced two daemons, eight pane processes each). A starting daemon waits up to `startupLockWait` (10s) for a predecessor's lock rather than failing at once, covering a `quil restart`/upgrade still shutting down. The lock file is never deleted — removing it races the next opener.

### Daemon readiness wait

every client-side spawn path (TUI auto-start, `quil daemon start`, `quil restart`, upgrade-restart in `version_gate.go`, MCP bridge) waits via `waitForDaemonReady(sock, pid)` → `waitForDaemonReadyWithin` (`cmd/quil/daemonctl.go`), polling the socket up to `daemonReadyTimeout` (30 s) with `daemonReadyPoll` (100 ms). It is **crash-aware**: when `pid > 0` and `processProbe(pid)` reports the spawned daemon dead, it aborts immediately rather than blocking the full budget — a genuine crash is reported fast, a slow-but-healthy restore is tolerated. The 30 s budget replaces an old fixed 2 s retry loop that produced false `daemon did not come up` failures on heavy restores: the daemon spawns the active tab's panes AND every `Eager`-flagged pane **serially** before it listens (`respawnPanes`, `daemon.go` — `tab.ID == active || pane.Eager`), so N eager `claude --resume` panes cost ~N×200-300 ms of pre-listen time. `startDaemon` returns the spawned pid (0 ⇒ a daemon was already listening) so the wait can watch it

## Warm shell pool

### `internal/daemon/warmshell.go` — pre-spawned shells for instant `Ctrl+N`

`Daemon.shellPool` (`*warmShellPool`) is a small pool of already-running, shell-integration-armed shells that `spawnPane` can **claim** instead of spawning fresh, for `terminal`-type panes only (issue #142). Deliberately **not** wired into workspace restore: `spawnPane`'s eligibility gate is `!restoring && typ == "terminal" && !sandboxed && p.Command.ShellIntegration && d.shellPool.servesShell(p.Command.Cmd) && len(p.Command.Env) == 0 && !p.Command.RecordHistory && !hasInstanceArgs` — restore's `restoring=true` calls never touch it, so the pool speeds up interactive `Ctrl+N`/`Ctrl+T`/`create_pane`/Alt+R only. `warm_shell_pool_size` (`DaemonConfig`, default 1) controls it; `newWarmShellPool` clamps anything above `maxWarmShellPoolSize` (8) rather than trusting a hand-edited `config.toml`, and `0`/negative disables it (no goroutine, no channels — `TryClaim`/`Stop` are nil-safe, mirroring the `d.broadcast` nil-guard for `d.server`).

**Construction is in `Start()`, never `New()`, and the ordering is load-bearing.** `New()` only has `plugin.NewRegistry()`'s built-ins; user TOML overrides (`~/.quil/plugins/terminal.toml`) load later via `d.registry.LoadFromDir` inside `Start()` (`daemon.go:344`). `newShellPoolFor(cfg, registry)` runs right after `DetectAvailability()` and before `restoreWorkspace()` — before this point, so it exists ahead of every `spawnPane` call in the daemon's life; after the override load, so it reflects the shell the user actually configured rather than freezing on the built-in default. **A `MsgReloadPlugins` that changes the `terminal` shell does NOT rebuild the pool** — deliberately out of scope for #142 — so `servesShell(cmd)` compares the *current* `p.Command.Cmd` against what the pool was built from and refuses a stale-shell claim, which is the difference between "reload silently keeps handing out the old binary forever" (the actual defect, caught in review) and "reload's new shell just isn't pooled until restart" (the accepted limitation).

**The CWD relocation is the whole feature's hard part, and it happens over PTY input, never `SetCWD`.** `SetCWD`/`SetEnv` only take effect at `Start()` (both `internal/pty` implementations just store the value in a struct field `Start` consumes once) — a parked shell is already running, so claiming it writes `cd '<cwd>'\r` (POSIX, `'\''`-escaped) or `Set-Location -LiteralPath '<cwd>'\r` (pwsh/powershell) as INPUT, never `\n` (the same "Enter is CR" invariant `send_to_pane`/`delegate_task` rely on). **The PowerShell quoting must escape five characters, not one**: PowerShell's tokenizer treats U+2018/U+2019/U+201A/U+201B ("smart quotes") as string delimiters exactly like ASCII `'`, so a directory literally named with one of them breaks out of a naively-`''`-doubled `-LiteralPath` argument and runs whatever follows as a second statement — measured as real command execution against both pwsh 7 and Windows PowerShell 5.1 in review, fixed by doubling all five (`warmPowerShellQuotes`, a package-level `strings.NewReplacer`). `cwd == ""` and any C0/DEL byte are refused before the command is ever built — CR/LF in particular would submit a partial command to the shell.

**Confirmation, not a timer, decides a hit.** `readWarmPrompt` requires `OSC 133;A` (prompt ready) followed by a *matching* `OSC 7` (the shell reports it actually moved) before treating the relocation as done, discarding a zsh `chpwd`-triggered OSC 7 that can arrive *before* the `A` (see `internal/shellinit/scripts/zsh-init.sh`) — a mismatch or timeout is a claim FAILURE, not a degraded success, because a pane silently opened in the wrong directory is worse than the fallback. The matched OSC 7 sequence itself is **replayed** to the pane (prepended to whatever else was read), not swallowed — it's the only mechanism the TUI has for learning a pane's live CWD (`WorkingDirectory` → `MsgUpdatePane` → `pane.CWD`, which feeds the next `Ctrl+N`'s directory pre-fill), so dropping it left a warm-claimed pane's CWD blank until the user's next command. A claimed shell is also `Resize`d to the pane's actual dimensions (read under `PluginMu` alongside `CWD`) before the relocation command is written, matching what `newPaneSession` already does for a cold spawn — skipping this left every pooled pane at the pool's neutral 80×24, silently, forever, for a hidden-tab/MCP-created pane with no TUI to trigger a later resize.

**Closing a pool session is asynchronous everywhere, on purpose.** `Session.Close()` on Windows does not kill the child — `WaitExit()` is an unbounded `WaitForSingleObject`, no deadline in the interface at all — so `warmPoolSession.Close()` kicks off the real close+reap on its own goroutine rather than joining it inline, exactly the discipline `pane.PTY.Close()` already requires elsewhere in this file (`releasePanes` async, `handleRestartPaneReq` closes in a goroutine): a warm shell that refuses to exit must not wedge `spawnPane` (which runs under `spawnMu`) or block `Daemon.Stop()` ahead of the pane-PTY-close loop. `Stop()` still tries to wait for every pool session to actually finish closing (`p.cleanup`, a second `sync.WaitGroup` alongside the fill/claim-admission one) but bounds that wait at `stopTimeout` (1 s) — past it, shutdown proceeds anyway and the reap finishes in the background. A discarded/failed shell is always retired through `retire()`, never a bare `Close()`, so `Stop()` can actually join it; the one exception is the narrow TryClaim race where a claim wins a `ready` receive in the same instant `Stop()` is closing — that path calls `Close()` directly (already async, so still non-blocking) and is simply not join-tracked, an accepted imprecision rather than a hazard.

### Pane restart

`restart_pane` keybinding (default `alt+r`) opens a confirm dialog (`confirmKindRestartPane`) and sends `MsgRestartPaneReq` — the same request the MCP `restart_pane` tool uses, so the daemon-side kill+respawn (resume strategy, session ids) is shared. Daemon replies `MsgRestartPaneResp` unicast (respondTo works with an empty `Message.ID`); the TUI listener logs it via an explicit case. Confirm labels resolve through `paneDisplayName` (name → CWD → truncated id), shared with the Ctrl+W close confirm. Exempt in notes mode via `notesKeyExempt`

**A restart of a `session_scrape` pane (codex, opencode) resumes its recorded session too, and that arm had to be added separately (2026-09-11).** `handleRestartPaneReq` spawns with `restoring=false`, and only `preassign_id` was handled on that branch — so Alt+R and the MCP `restart_pane` tool respawned a codex pane with NO `resume` argument and silently started a new conversation, abandoning the live one with nothing to get back to it. The record was on disk the whole time (`$QUIL_HOME/sessions/codex-<paneID>.id`); the restore path reads it and the restart path never asked. Observed in a production log on 2026-09-11: two codex panes restarted a minute apart, both `restoring=false` with no `resume`, their id files sitting beside them. `resolveSpawnArgs` now runs `resumeTemplateFor` on the `!restoring && ownsRecord && session_scrape` branch as well, through the shared `appendResumeTemplate` — extracted so the restore and restart branches differ in WHEN they resume and never in how a template becomes argv. **`ownsRecord` is the whole safety argument and is NOT optional**: EIGHT call sites reach `spawnPane` with `restoring=false` — pane creation, both replace paths, the tab-bootstrap spawns, the sandbox sign-in respawn and the restart — so an ungated branch would have a BRAND-NEW pane read the hook record under its own id, and pane ids are 32 bits with nothing ever deleting those files, so a freshly minted id colliding with a destroyed pane's leftover would silently open a stranger's conversation. That is a worse bug than the one being fixed, in the opposite direction. **`preassign_id`'s `hadSession` could not be reused**: it reads `PluginState["session_id"]`, whose only writer for a `session_scrape` pane is `refreshPluginStateFromHooks`, which runs at SHUTDOWN — so a codex pane created and conversed with inside one daemon lifetime still has it empty, and that guard would skip the resume in precisely the reported case. **`ownsRecord` is `pane.ptyGen > 0 || !pane.freshID`, captured in `spawnPane` under `PluginMu` BEFORE the counter is incremented for this spawn, and BOTH halves are load-bearing.** `ptyGen` counts PTY installs on this pane OBJECT, so >0 means a child of this pane wrote whatever is under the id. `freshID` (runtime-only, set by the two id-MINTING constructors `CreatePane`/`NewPane`, left false by the restore path's `Pane` literal) says the id was invented here rather than read off a snapshot. **`ptyGen` alone was wrong, and the failure was DATA LOSS rather than a missed resume**: a RESTORED pane whose lazy spawn was refused — `spawnRestoredPane` returns early on `refuseMissingWorktree`, and `ensurePaneSpawned` clears `Pending` anyway — sits at `ptyGen` 0 holding a record that is entirely its own, so Alt+R once the directory came back both skipped the resume AND retired the record, destroying the conversation instead of merely failing to reopen it. **Ownership also has to be ESTABLISHED rather than inferred from order**: a fresh spawn ignores a leftover record but still increments `ptyGen`, so a child that dies before its `SessionStart` hook fires (a crash, a missing binary, a login prompt the user closes) would leave the NEXT restart reading a record the pane never wrote. `spawnPane` therefore RETIRES any record under the pane's id when the pane owns nothing (`retireSessionRecord` → `codexhook.RemovePersistedSession` / `opencodehook.RemovePersistedSession`, both package vars so tests never touch `$QUIL_HOME/sessions/`), which is what makes `ownsRecord` true by construction rather than by luck. Safe by the same uniqueness that creates the hazard — ids are unique among LIVE panes, so a record under a pane that has never run can only belong to one that no longer exists. Never on a RESTORE, a RESTART, or a restored pane retrying its first spawn — all three reach a pane whose record is its own, and deleting there would throw away the conversation the branch exists to keep. It is best-effort (logged, spawn proceeds) because refusing to start a pane over a read-only stale file trades a narrow wrong-session risk for a certain no-pane-at-all. The restore path benefits identically — a snapshot restored under a recycled id can no longer find a stranger's session either. The fallback is unchanged and still the safe one: nothing recorded expands to the plugin's own `ResumeArgs`, which `codex.toml` deliberately leaves empty, so the pane starts fresh rather than guessing with `resume --last` (codex's most-recent-session-in-CWD lookup, which on a multi-pane workspace finds a SIBLING's conversation). Pinned at the call site by `TestHandleRestartPaneReq_CodexResumesItsRecordedSession`, because every helper on the path already had a green test while the handler reached none of them.

**A restart of a claude pane whose session has a transcript must `--resume` it, and `spawnPane` promotes that itself (`locatedOwnSession`, 2026-09-04).** `handleRestartPaneReq` spawns with `restoring=false`, the branch that hands the pane's own id to `--session-id` — and claude refuses an id whose `<id>.jsonl` already exists ("Session ID … is already in use", exit 129), so every Alt+R on a pane that had exchanged a message died on that error screen; the production log shows it on 2026-08-11, -19, -28 before anyone noticed. The promotion runs the same candidate walk restore uses (`claudeResumeCandidatesFrom` → hook record first, then workspace state, on the ONE hook read `spawnPane` already made) through the same occupancy claim, so `session_id`/`transcript_path` stay one pair — but it is STRICTER than `claudeResumeTemplate` in two ways. Only the TOP candidate is considered, and only when it is `candidateLocated`: restore also resumes an UNLOCATED id, and taking "the first located one anywhere in the list" instead is the silent swap the restore comment rules out, with a concrete shape here — after `/clear` the hook names the new session, whose transcript does not exist until the first exchange, while workspace state still names the cleared one, whose transcript does, so the wider rule reopened the conversation the user just cleared. The alternative differs too — restore's is `--continue` (the hijack), a restart's is `--session-id` with the same id, which claude ACCEPTS for a session it never persisted (a restart on the trust screen) and refuses for one it did — so only positive evidence may flip the args, and a wrong promotion fails with "No conversation found". Two gates make the shared create/restart branch safe: the hook record's id is adopted into `session_id` (with its path, as one pair) and consulted at all only when the pane ALREADY HAD a session (`hadSession`), because a hook file under a brand-new pane's id can only be a leftover from a destroyed pane that drew the same id — nothing deletes those files; and a user-chosen resume target (`resume_session_id`, the picker) still takes precedence. Pinned by `TestSpawnPane_RestartResumesASessionThatHasATranscript`, its boundary twin `…KeepsItsPreassignedID`, `…RestartAfterClearKeepsTheNewSession`, `…FreshPaneIgnoresAStaleHookRecord`, the occupancy-claim, unlocated-id and picker-precedence tests beside them.

### Daemon restart/stop CLI

`quil restart` (stop + fresh daemon + TUI), `quil daemon stop|restart`, AND the version-gate upgrade restart (`restartDaemonForUpgrade`, `cmd/quil/version_gate.go`) share `stopDaemonEscalating` (`cmd/quil/daemonctl.go`) — bounded escalation IPC `MsgShutdown` (5s) → SIGTERM (3s, Unix only) → SIGKILL (2s), then stale sock/pid cleanup. The upgrade path ABORTS when that stop returns an error rather than spawning a replacement: it used to send a bare `MsgShutdown`, wait 5 s, then delete the socket + PID file and spawn anyway, which left the old daemon running detached with every pane PTY attached and no bookkeeping to find it by (the PID file the stop path reads had just been erased), while the new daemon restored the same snapshot into a DUPLICATE set of panes — re-resuming already-resumed claude sessions and pinning the old binary so no later update could clear it. Works against a wedged daemon (deadlocked dispatch). Prints `environment: production|dev (<dir>)` first (dev = `QUIL_HOME` set, mirrors the TUI `[dev]` indicator). PID-reuse guard: `processProbe` (`procctl_unix.go` / `procctl_windows.go`: `ps -o comm=` / `OpenProcess` + `QueryFullProcessImageName`, mapping in `procprobe.go`) must report a `quild*` image name (`isQuildName`) or the PID is treated as stale and never signaled. It was `tasklist` until that printed `ERROR: Access denied` with exit 0 for a standard user over ssh and read as "no such process", so `quil --stdio` reported the daemon it had just spawned dead at once; `ERROR_ACCESS_DENIED` now reads alive with an EMPTY name (never quild), and only `ERROR_INVALID_PARAMETER` reads dead. IPC-tier subtlety: `Conn.Send` only queues the frame and `Close` discards queued frames — the CLI keeps the conn open while polling for daemon exit, else the shutdown message is silently dropped (the historical `quil daemon stop` flakiness)

## Restore and snapshots

### Workspace restore

On daemon start, `restoreWorkspace()` loads `~/.quil/workspace.json`, reconstructs tabs/panes, loads ghost buffers from `~/.quil/buffers/`, then `respawnPanes()` spawns processes per plugin type with saved CWD and resume strategy. Lazy restore: `respawnPanes` runs BEFORE the IPC server starts listening (happen-before guarantee) and spawns ONLY the active tab's panes plus any `Eager`-flagged panes; the rest are marked `Pane.Pending = true` (runtime-only, never persisted). Pending panes are spawned on first access via `ensurePaneSpawned` (single pane, guarded by `Pane.spawnMu`) or `ensureTabSpawned` (all panes in a tab, called from `handleSwitchTab`/`handleSwitchTabReq` on tab switch, from `switch_project`, and from MCP pane ops). `spawnMu` is separate from `PluginMu` because `spawnPane` locks `PluginMu` on the calling goroutine — reusing it would self-deadlock. A third per-pane lock, `Pane.lifecycleMu`, serialises the child-REPLACING transitions (`handleRestartPaneReq`, `startFix`, `onFixExit`, the hand-start conversion and return-to-shell — every `restartPaneInPlace` caller): **lock order `lifecycleMu` → `spawnMu` → `PluginMu`**, never taken under `sm.mu` or `PluginMu`, never held across a broadcast; a PTY close under it is fine only because `restartPaneInPlace` closes asynchronously. See `plugins.md`. **`Pane.Pending` is an `atomic.Bool`, read by the state builders with NO lock, and `spawnMu` guards only the spawn DECISION** (2026-10-22, v1.93.0): `ensurePaneSpawned` holds `spawnMu` across the whole spawn, and a spawn announces itself from inside that hold — an sbx pane standing down while its sandbox is prepared (`beginSbxPrepare` → `announce` → `broadcastState`), a sandbox pane starting the sign-in. While `buildWorkspaceState` read `Pending` under `spawnMu`, that announce waited on its own caller with `stateMu` held, and every later broadcast on the daemon (attach, new tab, new pane) waited behind it — a `switch_project` onto a deferred sbx pane froze the daemon for every client while the snapshot loop, which takes neither lock, kept reporting it healthy. Never put `spawnMu` back under a state builder. Regression test: `internal/daemon/sandbox_sbx_lazy_test.go`. Deferred panes report `Running=false`/`Pending=true` in `list_panes`/`get_pane_status`. `Pane.Type` and `Pane.CWD` are also `PluginMu`-protected (the lazy-spawn path can rewrite them on error branches while IPC readers are live). All `d.server.Broadcast` calls go through a nil-guarded `d.broadcast` helper since `d.server` is nil during `respawnPanes`

### Snapshot triggers

centralized event queue via `snapshotCh` channel — `requestSnapshot()` sends non-blocking request, `Wait()` loop debounces with 500ms `time.AfterFunc`. Triggers: create/destroy tab/pane, switch tab, update layout, update pane, update tab, reorder tab, reorder project, move tab, move pane, client disconnect. Both reorder handlers first ask whether the order actually CHANGED (`ReorderTab` via `slideString`, `ReorderProject` by comparing the id's index before and after) and return without broadcasting or snapshotting when it did not — a no-op reorder is an ordinary drag, since the sidebar interleaves several daemons' projects and dragging a local one past a remote row changes the sidebar without changing this daemon's rank. Periodic timer (30s) as safety net. Final flush on daemon stop

### Layout tree and `split_pane_req` (ADR-36)

The daemon keeps every tab's stored tree consistent with its panes. `internal/layouttree` is the pure id-based core (`Parse`, `SplitLeaf`, `Substitute`, `Prune`, `PlaceMoved`, `Sanitize`, `Normalize`, `Template`); `internal/daemon/layout_tree.go` applies it under ONE `sm.mu` hold so `SnapshotState` and every broadcast see membership and tree agree:

- `insertPaneLocked` (normalize the stored tree against the live non-overlay panes, split the target leaf, store, `LayoutRev++`); `ReplacePane` swaps membership and `Substitute`s once (no prune); `DestroyPane`, tab destroy and `MovePane`'s source `Prune`; `MovePane`'s target is placed by `placeMovedLocked` (`PlaceMoved`: geometry-free spiral, without the TUI's cell-size flip). A tree that prunes to nothing is stored empty.
- **`update_layout` is validated** after the revision check (`validLayoutLocked`): leaves must be live, non-overlay panes of that tab, no duplicates (`Sanitize` removes duplicate leaves in validation only; `Normalize` stays equal to the TUI's `DisplayLayout` so the shared vectors hold). Dead or foreign leaves are pruned and missing live panes placed. **When validation changes nothing the client's bytes are stored unchanged**, so the TUI's structural echo test still recognises its own write. An unversioned (`base_rev` nil) write keeps working but can no longer resurrect a closed pane. An ID-bearing write refused by the revision check, or aimed at a gone tab, is answered `error{code:"stale"}` (`ipc.ErrCodeStale`), because the browser would otherwise wait 10 s. `revalidateRestoredLayout` runs the same validation on restore, also for snapshots written before this existed.
- **`split_pane_req` -> `split_pane_resp{pane_id, tab_id, layout_rev, preparing, notice, error}`** (`split_req.go`). `error` means nothing was created; a pane that exists but failed to start (or began a fresh session) carries its reason in `notice` with `error` empty — otherwise the page reads it as refused, keeps the dialog open, and a retry makes a second pane (or replaces the failed one). Placements `right`, `below`, `replace`, `new_tab`, `overlay`. The tab is derived from `target_pane_id`, never trusted from `tab_id` when a target is given; refused by name: unknown target, an overlay target, a preparing-worktree placeholder as a `replace` target, a gone tab. Order, so no slow work runs under the lock: (1) validate and resolve options outside it (toggles by NAME through `resolveToggles`, sandbox through `applySandboxSpec`, the resume id's format and existence); (2) one hold re-checks the target, publishes the pane (or a `PreparingWorktree` placeholder) and inserts or substitutes it, `LayoutRev++`; (2b) claim the resume session with `claimResumeSessionID` straight after the publish, so a concurrent create for one session sees the claim; (3) `newPaneSession`/`spawnPane` outside the lock; (4) one coalesced broadcast and snapshot, before any output of the new pane; (5) the answer. `constructPaneAt` is now these steps, its other callers (TUI create, MCP, templates) unchanged; `createTabIn` calls `buildPane` itself so it can pass `StrictResume` for the new-tab placement (`create_tab_req` passes false and is unchanged). **A resume claim lost after the publish destroys the pane and refuses for split and new tab (a new tab is destroyed with its pane — `createTabIn` runs `buildPane` with `StrictResume` and removes its own tab through `DestroyTabIfPanes`); for a replace it starts a fresh session with a notice.** The worktree arms (split, new tab, replace) are the exception: their pane is built by `worktreeAddAndCreate` after the answer has gone, so their claim is lenient — a session taken meanwhile starts fresh, since there is no request left to refuse.
- **Worktree**: the placeholder takes the slot and the answer is `preparing:true`; completion runs `ReplacePane`; failure clears `PreparingWorktree`, writes `SpawnError`, and queues a `worktree_failed` sidebar event (`daemon.go`, class System). A destroy or move of the placeholder meanwhile makes completion close the new pane: no orphan, no spawn after cancel. A dialog REPLACE with a new branch keeps the target until git succeeds (no placeholder), as the TUI always did; the failed-replace card is skipped only when the swap happened AND the tab was recovered. A split into a template tab with no stored tree normalizes and stores one.
- **One overlay slot per tab, owned by the daemon**, enforced in the shared construction step so it binds every overlay create including `create_pane{overlay}` from a TUI: same kind and repo returns the existing id; another kind or repo destroys the old overlay and returns the new id; never two. No tree change. Visibility is per client (`update_pane{overlay_visible}`).
- **`destroy_pane_req.remove_worktree`** is handled as on `destroy_pane`. **The attach answer carries the attach request's id** (`handleAttach`); the TUI sends none and the MCP bridge never attaches.
- **Rights**: `split_pane_req` is `ClassAct`; a `carriers` arm refuses non-empty `instance_args` and `placement:"overlay"` from a standard conn; `split_pane_resp` is in `neverAccepted`.

### Moving a pane between tabs (`MsgMovePane`)

`SessionManager.MovePane` moves one pane to the END of another tab's pane list,
on THIS daemon only — pane and tab ids mean nothing off the daemon that minted
them. The pane itself is untouched: process, output buffer, CWD, session ids,
worktree, sandbox. So are projects, the active tab and project, `tabOrder`,
both `Layout`s and both `TemplateMain`s. The daemon has no active-pane state
(that is per-client TUI state), and it stores no layout for the arrival: every
client places the pane itself and re-sends both trees through `diffLayouts`.

**Both sides of the link are written**: the source's `Panes` loses the id
(order-preserving `removeString`), the target's gains it (never twice), and
`Pane.TabID` follows. Restore builds panes from each tab's list, so a snapshot
missing either side brings the pane back in the wrong tab.

**`Pane.TabID` is now MUTABLE, and it used to be documented immutable.** It
was read with no lock from the memreport collector, every `emitEvent`
producer on PTY-output and hook goroutines, the destroy paths, `set_active_pane`,
`newPaneSession`, the worktree replace checks and the broadcast builder. The
rule: `MovePane` writes it holding `sm.mu` (write) AND `Pane.tabIDMu`; code
holding `sm.mu` (methods in `session.go`/`project.go`) reads it directly;
every other reader calls `CurrentTabID()`. Construction before publication
(`CreatePane`, `NewPane`, restore, `ReplacePane`'s new pane) still assigns it
directly. `tabIDMu` is a LEAF lock — nothing is acquired while holding it — so
it nests inside any `PluginMu` section without a lock-order audit, which is why
it is not `PluginMu`. `TestMovePane_DoesNotRacePaneSources` fails under
`-race` against a plain write or against `paneSourceAdapter` reading the field.

**The broadcast's pane `tab_id` is the tab that LISTS the pane**
(`workspaceStateFromSnapshot` writes `tab.ID`), never `pane.TabID` read after
`SnapshotState` returned. A move between the two made them disagree within one
frame, and the TUI's `applyTemplateLayout` bails on exactly that mismatch.

**A move never refills.** Moving a tab's last normal pane out runs
`dissolveEmptyTab`, NOT `ensureTabNotEmpty`: the latter's replacement shell is
right after a CLOSE and wrong after a MOVE — the user took the pane somewhere,
and a fresh shell in its place is a pane they never asked for. Overlays left
behind get `cleanupPaneArtifacts` and go down with the tab (`DestroyTab`
releases PTYs off the lock), in `handleDestroyTab`'s order. When the source
was its project's only tab, `recoverEmptyProject` runs on the source project
(read with `TabProjectID` BEFORE the destroy de-registers the tab), exactly as
after `DestroyTab` and `MoveTab`. The handler then spawns every selection the
move touched — the target when it is its project's `ActiveTab` (a Pending pane
moved into a tab someone is looking at), the source project's new `ActiveTab`
after a dissolve, and `ActiveTabID()` — then ONE broadcast and a snapshot. A
same-tab move is a no-op: no broadcast, no snapshot.

**Refusals, each outside `sm.mu`, none broadcasting or snapshotting:**
- an **overlay** pane — it belongs to its tab's per-tab overlay slot;
- a pane whose **worktree is still being prepared** (`PreparingWorktree`) —
  the checkout goroutine replaces it in whatever tab it is in when the add
  settles;
- a **worktree add targeting the source or the target** tab
  (`worktreeAddTab`, an `atomic.Pointer[string]` recorded right after
  `beginWorktreeAdd` succeeds and cleared in the same defer as
  `endWorktreeAdd`; `worktreeAdding` makes it single-valued) — a pane arriving
  would be swallowed by the requesting client's placeholder, and the pane
  leaving may be the replace target;
- a target holding the **new-tab worktree placeholder**
  (`tabPreparingWorktree`) — that tab is claimed by its add;
- a **template tab not yet laid out** on either side (`TemplateLayout != ""`
  and no `Layout`, checked inside `MovePane` under `sm.mu`) — the client builds
  that tree from `Tab.Panes`, so a pane leaving or joining first changes it.

These checks are TOCTOU and that is accepted, and only ever cleared afterwards
— but neither `Overlay` nor `PreparingWorktree` is set BEFORE publication, as
an earlier version of this note claimed. `CreatePane` publishes the pane into
the session maps first; only afterwards do `constructPaneAt` and
`constructPreparingPane` take `PluginMu` and set `pane.Overlay = true` /
`pane.PreparingWorktree = branch` respectively (`daemon.go`). So there is a
real window, on the CREATING goroutine, where the pane is published with
neither flag set yet. It is harmless because nothing outside that one call can
reach the pane's id during the window: it is not on any wire yet (no
broadcast, no `create_pane_resp`), and no other IPC connection's dispatch
goroutine has any way to learn it, so no concurrent `MovePane` can name it. The
window closes before this pane's own create response — the only place the id
first leaves the daemon — is sent. A worktree add that
BEGINS between the check and the move is caught daemon-side only for a
REPLACE whose target just left: `worktreeAddAndCreate`'s post-add re-check
("the pane to replace moved to another tab") abandons and removes the
checkout. **The target side has a gap the daemon cannot close**: a plain
worktree add into the move's TARGET tab that starts after the check is not
caught, because the requesting client's placeholder exists before the daemon
add starts. The client-side guard covers it — the TUI never fills a worktree
placeholder with a moved pane.

**The dissolve is conditional** (`SessionManager.DestroyTabIfPanes`):
`dissolveEmptyTab` reads the pane list in one lock hold and destroys in
another, and a plain `DestroyTab` there would kill a pane another client moved
or created into the tab in between — a move answered OK, detached with its
process killed and its artifacts never cleaned, or a create whose `spawnPane`
then installs a PTY into a detached pane. It destroys only while the tab's
LIVE panes are the same SET (order-insensitive) as the list read, under the
same `sm.mu` hold as the destroy, taking no `PluginMu` there; on a mismatch it
destroys nothing and `recoverEmptyProject` does not run.

**`SetTabLayout`** replaces `handleUpdateLayout`'s unlocked write through the
live `*Tab`, which raced `SnapshotState`'s copy (the `handleUpdateTab` shape
#229 fixed) and now also `MovePane`'s template check. An accepted write now
broadcasts, through the 50 ms coalescer (see "Layout revision" above).
Events already queued keep the `TabID` they were emitted with; TUI navigation
is by pane id, so only MCP `get_notifications` reports a stale tab.

### Ghost buffer dimming

`PaneOutputPayload.Ghost` flag distinguishes replay from live output. Panes show muted border + "restored" label until first live output clears the flag. Controlled by `GhostBufferConfig.Dimmed` (default true)

### GhostSnap restore

`Pane.GhostSnap` stores pure disk-loaded ghost data separately from `OutputBuf` (live ring buffer). `handleAttach` prefers GhostSnap for first client after restore (prevents respawned shell init output from contaminating history replay), falls back to OutputBuf for reconnects. Cleared after first replay.

**`claude-code` ships `ghost_buffer = true` as of 2026-08-01 (schema_version 11)** — the founding assumption that replaying a full-screen app yields garbage was MEASURED FALSE: claude-code writes to the MAIN screen and scrolls normally (which is why it is scrollable while attached), so its stream replays into coherent history. Both paths were confirmed on a real link — in-memory after a TUI quit, and from disk after a daemon restart, the latter landing under a freshly respawned `--resume` process. The schema bump is load-bearing: a user's own `~/.quil/plugins/claude-code.toml` OVERRIDES the embedded default, so without it an existing install keeps `false` forever and never sees the change. `redraw_key` is KEPT, because `handleAttach` still falls through to `redrawKick` when the buffer is empty (a fresh pane, or one whose buffer was lost). `opencode` stays `false` deliberately — its value was never the reset's fault, and it is the plugin that behaves OPPOSITE to claude-code on redraw triggers, so it needs its own measurement rather than an inference from this one.

**That measurement was about the CLASSIC renderer, and `ghost_buffer` is now a DEFAULT that the pane's live alternate-screen state overrides** (`handleAttach`, via `mouseModeState.altScreen`). Claude Code's fullscreen renderer is an alt-screen app and became the default for every install first run on or after 2026-05-06, which made the shipped value wrong for most new users in the direction of a CORRUPTED replay rather than a missing one (issue #172). Measured 2026-08-19 by replaying real captured buffers through the client emulator (`PaneModel.AppendOutput` + `vtRow`, the `ghost_scrollout_grid_test.go` harness): a fullscreen buffer cut at an arbitrary point renders `[H` and `6;101m✔ Update installed…` as literal text with 25 of 30 rows blank, while the same treatment of a classic-renderer buffer gives clipped-but-coherent history. **The mechanism is not only the mid-escape-sequence cut** — fullscreen transmits ONLY the cells that changed between frames (several repaints grew the buffer ~900 bytes), so any suffix of that stream is a handful of deltas against a blank screen and can never reconstruct a frame. A whole, unwrapped buffer replays fine, which is why this looks harmless for the first minutes of a pane's life and is broken for the rest of it — the ring is 256 KB and an AI pane spends that fast. The second-order fact is what makes it worth code rather than tolerance: a pane that receives a replay receives NO `redrawKick`, and claude-code paints on its own input-driven render tick, so the torn frame persists until the user types. Detection beats configuration here for three reasons — a user's own plugin TOML overrides the embedded default (so flipping the value reaches no existing install), the value stays correct for the classic renderer, and `/tui fullscreen` relaunches a session in place so the answer changes mid-pane. **The override is GATED on the plugin declaring a `redraw_key`, and that gate is load-bearing rather than conservative**: dropping a replay only helps where something can then repaint, and `redrawKick`'s fallback for a key-less plugin is a resize jiggle that a SHELL ignores. `terminal` and `ssh` are exactly that shape (`ghost_buffer = true`, no `redraw_key`), and `altScreen` is STICKY — a program killed without emitting rmcup (SIGKILL, segfault, dropped ssh) leaves it true for the pane's life. Ungated, a user whose `vim` was killed would get a BLANK pane on every reattach forever, escapable only by restarting their shell; a torn replay beats that. **The claude-code case is covered on both paths, but by two different mechanisms**: `outputbuf` (live reconnect) by this override, `ghostsnap` (first attach after a restore) by the pre-existing `restoresOwnHistory` skip. Do not read that as general — `ssh` and `stripe` are `ghost_buffer = true` with strategy `rerun`, so they restore-replay a possibly-torn alt-screen snapshot, and `MouseModes` is deliberately NOT persisted (it starts zero and is only true once this incarnation's child re-emits its enable), so the override cannot see it on that first attach. That gap is pre-existing behaviour rather than a regression, and it is tracked separately. The mode rides `scanMouseModes` for the reason bracketed paste already does — the daemon sees a pane's stream from spawn while a later-attaching client never sees the one-time enable.

**That "from disk under a freshly respawned `--resume` process" half was wrong, and the GhostSnap path now SKIPS the replay for it (2026-08-03).** A session-resume strategy hands the respawned child its own transcript, which the child paints back from the top — so replaying Quil's copy as well puts the conversation in the grid twice, and the join is corrupted rather than merely redundant: the child starts writing wherever the replay left the cursor, so its banner lands in the middle of the saved prompt line (`passE:\Projects\Stukans\monorepoo cycle)` is a working-directory line rendered through a permissions line). Lazy restore makes the gap arbitrarily wide — a deferred pane's replay arrives at attach and its child spawns when the user reaches the tab, 17 s later in the reported case. `restoresOwnHistory` asks the **resume strategy**, not the plugin name: `preassign_id` and `session_scrape` are exactly the two `resolveSpawnArgs` expands into `--resume <id>` / `--session <id>`, while `rerun` re-runs a command that starts from nothing and `cwd_only` respawns a shell that reprints not one word of its scrollback — both of those still need the replay, and dropping a terminal's would lose the user's history outright. **The scoping is the whole correctness argument**: GhostSnap non-nil means first-attach-after-restore, i.e. the child is NEW; the OutputBuf path is a reattach to a LIVE child that will not repaint anything, which is the case `ghost_buffer = true` was actually measured against and is untouched. A welcome side effect: with nothing replayed the pane is genuinely blank, so `showRestoreIndicator` finally fires for claude-code panes — the restore checklist had been suppressed ever since `ghost_buffer` was flipped, because it gates on `screenBlank()`. That side effect now holds only for a child that has NOT yet painted: once it has, the `child-stream` replay below makes the screen non-blank and the checklist is suppressed again — which costs nothing, since a painted child has finished the boot the checklist narrates. Call site pinned by `TestHandleAttach_SkipsGhostReplayWhenTheChildRepaints` (integration tag) with a terminal pane in the same attach as the control, so a fix that skips everything cannot pass.

**What that skip drops is the PREVIOUS session's bytes; the child's OWN stream is replayed (`source=child-stream`, 2026-09-04).** Once the respawned child has written, `flushPaneOutput` has handed `OutputBuf` over to it (`ghostSeeded` cleared), so the buffer holds exactly what a reattach would replay — the child's own byte stream, which reproduces the screen it already has. Sending nothing there and leaning on `redrawKick` left the pane BLACK whenever that screen ignores Ctrl+L: claude's first-run setup, its login prompt, a startup error. The proctoring pane sat on the theme picker behind an empty rectangle for two hours (a `/logout` in another claude had flipped `hasCompletedOnboarding` while the eager respawn was starting), and nothing on screen said so — `read_pane_output` did. The decision is `!ghostSeeded && OutputBuf.Len() > 0`, read in the same PluginMu span as `GhostSnap`; a child that has not painted keeps the skip, because the only bytes on hand are the ones it is about to repaint. **`flushPaneOutput` resets the buffer INSIDE the same PluginMu span as the flag flip**, or the attach could observe the flag already false with the previous session's bytes still in the buffer and replay those as the child's own — the corrupted join again, now with no scroll-out. `Reset` is an index write under the ring's own mutex, not I/O, so the never-hold-a-mutex-across-I/O rule is untouched. The alt-screen override above still applies (a fullscreen child's cut stream is torn, and the kick remains the better of the two there), and there is no scroll-out, which exists for a DIFFERENT session's screen. `TestHandleAttach_ReplaysTheChildsOwnStreamAfterARestore` (integration tag) drives a painted pane, an unpainted one and a shell through one attach.

**The panes that KEEP their replay put it in SCROLLBACK, never on the visible screen (`ghostScrollOut`, 2026-08-03).** A respawned child paints with ABSOLUTE cursor positioning against a screen it believes it owns — PSReadLine redrawing an input line emits `CSI 1;30H`, row 1 column 30, one past a 29-character prompt — so a replayed session left on screen does not merely look stale, it gets painted THROUGH: the fresh prompt appears at the top of the pane with the previous session's rows below it. No repair at the join can fix that, because the child's row 1 and ours are different screens; an earlier attempt to terminate the replay at a line boundary (`terminateGhostLine`) addressed only the visible symptom of one prompt landing on another and was superseded. `handleAttach` therefore follows a **ghostsnap** replay with `rows` × `\r\n`, which scrolls it off the screen into the emulator's scrollback where the child cannot reach it — LF at the bottom row preserves the line, `CSI 2J` would erase it. Full-screen over-scroll is deliberate: the daemon cannot know how many rows the replay occupied on the client (wrapping), and blank scrollback is cosmetic where an under-scroll is the bug returning. Gated on `source == "ghostsnap"` for the same reason as the skip — the **outputbuf** path is the child's OWN byte stream, so replaying it reproduces the screen the child already thinks it has. **The trailing HOME is the other half and scrolling alone shipped broken**: blanking the screen leaves the cursor on the BOTTOM row, so the child's prompt is drawn there while its own model still has it on row 1 — the prompt sat at the bottom of the pane and typing appeared at the top. Homing makes our origin and the child's the same row, which is what the absolute positioning was asserting all along. `internal/tui/ghost_scrollout_grid_test.go` is the load-bearing test here rather than the daemon's byte-shape one: both mistakes were about what the sequence DOES TO THE GRID, which only the emulator can answer, so it drives the bytes through a real `PaneModel` and asserts the prompt and a `CSI 1;13H` redraw land on the same row — with a companion test that pins the stranded-prompt state the home prevents.

**`Pane.ghostSeeded` fixes the persistence half.** `restoreWorkspace` seeds `OutputBuf` with the loaded buffer so a pane the user never opens still has history to persist and to replay on reconnect — but `OutputBuf` is also what the next snapshot writes back, so without a handover the restored bytes and the new child's concatenate and the saved buffer grows on every restart (measured 3387 → 3512 bytes across one restore). `flushPaneOutput` resets the buffer on the child's FIRST byte, so an opened pane's buffer holds that child's stream alone and an unopened pane's keeps its restored history. The handover must fire exactly once — firing per flush would drop the child's own scrollback continuously — which is what `TestFlushPaneOutput_ChildTakesOverTheSeededBuffer` pins.

**Consequence for the restore checklist:** `showRestoreIndicator` gates on `screenBlank()`, and `restoreSettled` clears `resuming` once the screen is non-blank past `restoreMinDisplay` — so a replay landing milliseconds after pane creation settled the pane instantly and the checklist was unreachable for every `ghost_buffer = true` pane. With the replay in scrollback the screen is blank again, so the checklist is visible while a deferred pane waits to be opened, and briefly while a fast child boots.

**The TUI preserves the VT on the ghost→live transition for EVERY pane type** (`model.go`'s `PaneOutputMsg` arm). It used to reset specifically for `claude-code`, on the theory that replayed ANSI pollutes cursor state — a branch written in the SAME commit that introduced `ghost_buffer` and set claude-code to `false`, so nothing could ever satisfy it (`Pane.ghost` is only set by a ghost frame, and that plugin receives none). It named the one plugin that could not reach it, and sat dead until the flag was flipped experimentally on 2026-07-31 — whereupon it destroyed exactly what the flag exists to restore: `ResetVT` installs a FRESH EMULATOR, and the emulator's scrollback is where replayed history lives, so the pane came back with its history and lost it on the first keystroke (the reset fires on the live frame, and typing is what produces one). `ghost_buffer = true` already states that a pane's replayed content is wanted, so a type name in the TUI cannot outrank the plugin's own setting; cursor state is self-correcting, since the live frame triggering the transition IS the child painting. A second hazard rode along: `Pane.ghost` is only set when `GhostBuffer.Dimmed` is on, so the reset was gated on a COSMETIC knob and turning dimming off silently preserved history — `TestGhostToLive_ScrollbackSurvivesRegardlessOfDimming` pins that the coupling cannot return. That preservation is scoped to the ghost→live moment and is unchanged by reconnect: `resetForReattach` (`internal/tui/reconnect.go`) resets **every** pane including terminals, deliberately, because it runs BEFORE the attach that replays them — nothing respawns there and the content is about to arrive again, so the skip's rationale (protecting restored content from a respawned shell's init output) does not apply.

**`redrawKick` (`daemon.go`) covers the panes that get NO replay** — `ghost_buffer = false` means nothing is sent on attach, so the rectangle stays blank until the child writes, and a full-screen program has no reason to write unprompted. There are TWO mechanisms and **neither is universal, which is the entire point**: a declared `Persistence.RedrawKey` is written to stdin (opt-in per plugin because it is INPUT — a program reading its own stdin for data receives it as data, so a plain terminal at a password prompt or in `cat > file` must never get one), otherwise a resize jiggle, which needs no opt-in because SIGWINCH cannot be misread as data. The first version concluded from claude-code alone that resize "does not work" and shipped the key as the ONLY mechanism, leaving opencode and lazygit (`ghost_buffer = false`, no key) blank on every reattach — locally as well as remotely.

**Measured 2026-07-31 against real panes: opencode emits ~8 KB on SIGWINCH and 0 bytes on Ctrl+L; claude-code is the exact inverse.** So `redraw_key = "\f"` on opencode — the obvious fix, the one the schema invites — would have been a no-op. Declaring a key now MEANS "I ignore SIGWINCH" and suppresses the jiggle. `resizeKick`'s own zero-size guard is what stops a pane whose first `resize_pane` has not arrived from being resized to 0×0

**Every redraw-key delivery goes through `sendRedrawKey` (`internal/daemon/redraw.go`), never `pane.EnqueueInput` directly.** A `redraw_key` is INPUT, so its meaning belongs to the receiving program — and claude-code v2.1.126 gave a REPEATED Ctrl+L a second one: in fullscreen rendering (the default for anyone whose first run was on or after 2026-05-06) two within TWO SECONDS run `/clear` and start a new conversation. `redrawKick` (attach, on a pane whose replay was skipped because the child restores its own history) and `repaintAfterResize` (the attaching client's first resize, which the same-size guard cannot suppress because a restored pane's `appliedCols/appliedRows` are zero) fire **~5 ms apart** on an ordinary restore-attach, so the pair discarded the conversation in every AI pane at once, unattended — issue #169, reproduced end to end 2026-08-19 against claude-code v2.1.235. The throttle is LEADING-EDGE IMMEDIATE, because the attach kick exists for a pane that is blank right now, with ONE coalesced trailing kick, because the suppressed one can be the one that mattered: a resize kick dropped after an attach kick leaves the pane painted at the old width, which is the overlapping banner `repaintAfterResize` was added for. The held kick compares the PTY it captured at arm time against the pane's current one — a restart swaps `pane.PTY` on the same `*Pane` and the fresh child gets its own attach and resize kicks, so delivering a stale one would pair with THOSE. `redrawKeyCooldown` must stay ABOVE the receiver's window (3 s against claude's 2 s) and `TestRedrawKeyCooldown_ExceedsClaudeClearWindow` pins it, because the number IS the fix. **The cooldown alone is not sufficient, and the reason is the same one that makes this bug exist at all: the window belongs to the CHILD, not to the daemon.** `sendRedrawKey` stamps at ENQUEUE, while the byte reaches the child whenever `inputWriter` drains it — and a child that has stopped reading its stdin (the documented 2026-06-11/12 wedge) parks that write for as long as it likes, so two kicks stamped three seconds apart still arrive back to back the moment it resumes. Two mechanisms close that, and BOTH are needed. First, `deferredRedrawKey` checks `inputWritten >= redrawSeq` (`Pane`'s atomic drain counters) and **DROPS** the held kick while the earlier one is still queued, rather than re-arming: the queued byte is itself the repaint and will be read at the child's current geometry, since the resize that asked for it already reached the PTY as a SIGWINCH. Second — and this is the half that is easy to miss — knowing the earlier kick LEFT the queue is not the same as knowing when: `markInputWritten` restamps `lastRedrawAt` at the moment the kick's write completes, so the cooldown runs from the child's receipt rather than from our enqueue, and `deferredRedrawKey` re-arms for the remainder when the stamp moved under it. Without that, a wedge that clears just before the timer fires delivers the pair ~100 ms apart from the child's point of view while every daemon-side clock reads three seconds. `TestSendRedrawKey_ImmediateKickSkippedWhileTheEarlierOneIsStillQueued` is built around exactly that divergence — an earlier version of it passed against code with the restamp deleted, which is why the timing in it is deliberate rather than incidental. The queued state gates SENDING only, never ARMING: a kick enqueued microseconds ago is still queued in the ordinary case, so skipping there would drop the resize kick on every reattach and bring back the stale-width paint permanently. `inputStopped` is in the same staleness test because `releasePanes` nils neither `PTY` nor `ExitCode`, so a kick firing during teardown otherwise reads a perfectly healthy pane. `spawnPane` clears `lastRedrawAt`/`redrawSeq` in the span that already zeroes `appliedCols/appliedRows`, for the same reason those are zeroed — a fresh child inheriting the old stamp sits blank for up to a cooldown in front of a live process. Note the fix could not live in `claude-code.toml`: a user's own copy overrides the embedded default, so a TOML change reaches no existing install — the same property documented above for the `ghost_buffer` schema bump. **Residual, deliberately accepted**: one kick still arms claude's "press again to /clear" hint, so a user's OWN Ctrl+L within two seconds of a reattach still clears. Removing that needs a repaint trigger with no keyboard semantics (claude enables focus reporting, `?1004h`), which is measured work, not a guess.

## Session archive (`archive.go`, `internal/archive/`)

`archive_pane_req` stores an agent pane's session under
`$QUIL_HOME/archive/<pane id>/` and closes the pane; `archive_restore_req`
rebuilds it under the SAME pane id through `savedPane`, the builder
`restoreWorkspace` uses. Notes, history and session records are keyed by pane
id, so nothing is translated. A field added to `PaneState` must go through
`savedPane`, or both restores lose it.

- **Order is the safety.** Stop the agent, copy, read back, compare, flush,
  publish by rename, close the pane, `saveWorkspaceNow`, and only then delete the
  session records and originals. An earlier failure keeps the pane, with the
  reason in `SpawnError`; a failed save keeps the originals. A restore is:
  extract, spawn, live for `archiveResumeSettle`, answer. `requestSnapshot` is no
  substitute for `saveWorkspaceNow`: it only queues a save.
- **Only the agent's own report ends an entry.** `removeWhenResumed` waits for a
  SessionStart record of this session that is newer than the start, then flushes
  the codex record and the workspace, then deletes. A live process proves
  nothing. With no report the entry stays, which is safe: it cannot be opened
  twice, and archiving the pane again replaces it.
- **Originals go all together or not at all** (`RemoveOriginals`): moved aside,
  then checked for another process that has one open (`openElsewhere`: a write
  lease on Linux, which sees every account and container where `/proc` does not;
  an exclusive open on Windows), then deleted. Codex keeps its rollout open, so a
  codex in another terminal would write into a deleted file. "Cannot tell" counts
  as open. **macOS can never tell, so it always keeps the originals**
  (`ErrCannotCheck`, before anything is moved): `lsof` shows this account only,
  and a lease needs an entitlement. Do not bring back a check by process name.
- **A disk that cannot flush a directory keeps both copies.** `fsync.Up` flushes a
  directory and all above it. When the filesystem has no such call, `Put` and
  `Extract` succeed with `ErrNotDurable`: the archive keeps the originals, and
  the restore keeps the entry for good. `Put` over an older entry is refused
  there (`ErrKeepsOld`), because replacing deletes the older one.
  Two Windows traps, both met on a real PC and not in CI: a program can hold any
  folder above ours without sharing (tried again for `busyWait`, then "cannot"),
  and a flush of a drive's top folder writes out the whole drive (18 s measured
  on a busy one), so `Up` does it once per folder in it (`topNames`).
- `workspaceSaveMu` covers "read the session, write workspace.json" for both
  `snapshot` and `saveWorkspaceNow`, so an older view cannot land last.
- `Pane.archiving` makes restart, plugin fix and the lazy spawn refuse: a child
  started then would write to the file being moved. Set under
  `lifecycleMu` → `spawnMu` → `PluginMu`. An agent that outlives
  `archiveStopTimeout` keeps the pane reserved until it exits.
- An unknown work state is refused with `work_unknown`; only the user's second
  answer (`stop_unknown`) stops such an agent.
- The transcript path comes from a file the pane's child wrote and is DELETED in
  the end: its name must end in `<session id>.jsonl` and it must be inside
  `agentSessionRoot` with links resolved. `internal/archive` takes a `Place`
  (root + relative path) and does every access through `os.Root`. The manifest
  stores the relative path, so a moved `CODEX_HOME` still restores.
- Nothing is ever replaced on a restore: `publish` hard-links into place, or
  renames with the no-replace flag, or fails; it never copies to the real name. A
  failed restore leaves what it published: an agent can have opened it. The
  directory beside the session file is an `os.Root` of its own. A file that STARTS with the archived
  content is the same session, continued, and is kept.
- **An entry's id is the pane's, so it comes back.** A restore and a delete carry
  the `rev` of the row the user saw, and a newer entry is refused (`ErrStale`).
  The id is also random, so a new pane can have an archived one's: `Put` replaces
  an entry only when agent and session id are the same (`ErrOtherSession`).
- Only the FIRST resume candidate is archived. A later one is an older session.
- Codex needs its hook record written before the spawn (`codexResumeTemplate`
  reads nothing else); Claude resumes from `PluginState`. A codex `Stop` puts
  a rollout path that `SessionStart` did not have in
  `codex-<pane>.<session>.transcript`, never in the record: hooks have no lock,
  and a late Stop of an older session must not touch the current one.
- The restored pane continues the old `ptyGen` (`archivedGens`): the old child's
  stream is matched by pane id and number.
- One archive action at a time (`archiveBusy`), bounded by `archiveOpTimeout`;
  listing has its own slot, pages of `MaxArchiveList` and `archiveListTimeout`.
  A change does its long reads first, into temporary names, then commits
  (`Store.Commit` → `commitArchive`), then changes what others see. Work that
  hangs in a disk call before its commit loses the slot `archiveSlotGrace` after
  the deadline, at most `maxArchiveStuck` times. After its commit it keeps the
  slot until the call returns: a late rename beside a second writer could take
  away a newer entry, the only copy. A listing waits for `archiveReady`.

## Terminal queries (`queries.go`)

**The daemon answers DSR 6 (cursor position, `CSI 6n`) and DSR 5 (status, `CSI 5n`) for every pane, once; no client answers anything.** The TUI drains its emulators' replies (`drainVTResponses`) and the browser swallows them (`web/src/lib/queries.ts`) because each client is one view of several and also parses replayed history, so a client's reply is input the program never asked that view for (the `.codespire.d/tui.md` rule). Unanswered, a program waits out its own timeout: atuin's inline search failed with "The cursor position could not be read within a normal duration" in any pane taller than its `inline_height` (default 40). `answerQueries` runs from `flushOutput` for every chunk, AHEAD of the detectors (`detectHandStart` can restart the pane, and an answer must never reach the replacement child). **An answer is queued tagged with the asking run's `ptyGen` (`EnqueueInputForRun`, the same queue and writer as `EnqueueInput`), and `writeInput` drops it when that run has been replaced**: the check reads `PTY` and `ptyGen` in one `PluginMu` span, because a check at enqueue time let an answer that waited behind input the child had not read yet reach the child that replaced it. Typed input is untagged and goes to whichever child is running. **The tracker follows the sizes the PTY is given, in the order it is given them** (`noteQueryResizeLocked`): the child reads its size from the PTY, and `applyResizes` records the size a PTY was actually given as the pane's. Per pane, `applyResizes` holds `resizeMu` across three steps: the tracker takes the size (under `queryMu`, briefly), the PTY is resized, the size is recorded. The tracker therefore has the size before the child is told, so whatever the child writes in answer is read at it, and two overlapping resizes (two conns while control changes hands) reach the tracker in the order the PTY takes them; if the PTY refuses the size, the tracker is given the old one back. **`queryMu` is never held across the PTY call**: a PTY whose `Resize` produces output on the calling goroutine reaches `answerQueries` and would wait on itself. The probe in `TestPaneSizes_ArriveBeforeRepaintOutput` does exactly that; holding `queryMu` there once leaked that test's deadlocked dispatch goroutine unnoticed, because the repaint it waits for is broadcast before `answerQueries` runs. Only `applyResizes` takes `resizeMu` (before `queryMu`, before `PluginMu`). A resize that finishes after a restart replaced its PTY records nothing (`ptyGen` checked under `PluginMu`): recorded, the same-size guard would skip the client's next re-send to the new child. `resizeKick`'s PTY-only nudge is not followed, since it records nothing. **A tracker created on the first query replays the run's earlier output at the sizes it was written at**: each size the run is given is logged against its byte count for the whole run (`querySizes`, coalescing a burst with no output between into one entry that keeps the smallest size it passed through, capped at 64), since a tracker dropped and rebuilt replays output written before the drop, and the primer is fed in segments with each logged resize between them. Output written at a size too large to track is skipped, starting after the last such size. When the ring has lost the bytes just before the triggering chunk, the saved tail (the first half of a split query) stands in. **A tracker is bounded and dropped when idle**: `maxQueryTrackerCells` (131072, a 4K screen at a 6-pixel font) refuses larger sizes, because clients can size a pane to 65535x65535 and an emulator costs about 240 bytes a cell; a tracker asked to grow past it is dropped and queries go unanswered until the pane is smaller. An x/vt emulator also allocates a 4 MB parser buffer up front, with no way to ask for less, so each tracker keeps about 4.7 MB however small the pane; `sweepIdleQueryTrackers` drops one the child has not asked through for `queryTrackerIdle` (1 minute) from `idleChecker`'s existing tick, and the next query rebuilds it from `OutputBuf` and the size log. **Detection reads queries as the handler does** (`queryAsked`): ESC `[`, digits and semicolons (13 bytes at most), `n`, first parameter 5 or 6 with any leading zeros; the chunk is searched in place, and only the few bytes either side of a read boundary are copied, to the stack. **Output from a replaced run is ignored**, not used to start the state over: `flushOutput` checks the run under `PluginMu`, and `answerQueries` runs after that lock is gone, so a late chunk from the old run's output goroutine can arrive after the new run's. **Only `flushChildOutput` (the PTY stream) is answered**; text the daemon itself writes into a pane (`flushPaneOutputGeneration`: plugin notices, the sandbox sign-in) moves the tracked cursor but a query in it is never answered, so nothing the daemon shows can type into a pane. The cursor is followed by a per-pane `queryTracker` (an `x/vt` emulator, no scrollback), created on the child's first DSR and primed from the CURRENT RUN's bytes of `OutputBuf` (`queryGenBytes`): a restart in place leaves the previous run's output in `OutputBuf` while every client starts the new run on a reset screen, so priming from the whole buffer answers for a screen nobody shows. Any newer generation, injected text included, resets the tracker and the size log. A pane that never asks costs nothing. **The tracker drains its emulator's reply pipe on a goroutine of its own, as `renderScreenshot` does (the `.codespire.d/daemon.md` rule), and `close` stops the drain by closing the pipe's writer**, never with `em.Close`, whose flag the drain's `Read` would race. Every place a tracker goes away calls it: a new run, the idle sweep, a size past the cap, a failed priming, and teardown: `stopQueries`, from `StopInput` (the `releasePanes` funnel) and `Daemon.Stop`, which also sets `queryStopped` so a late chunk starts no new tracker. The answers are built from the cursor alone, never copied from the emulator: DSR 5 is the VT100 `CSI 0n` (x/vt's own reply is the DEC `CSI ? 0n`). Feature queries (DA1, XTVERSION, OSC colours, kitty `CSI ? u`) stay unanswered on purpose; answering DA1 would change what every Claude Code pane detects at startup. `queryMu` is taken before `PluginMu` and never under it.

## Events and idle

### Notification center

`internal/daemon/event.go` — bounded event queue (mutex-protected, not channel) survives TUI disconnects and replays on attach. `connWatcher` one-shot pub/sub for `watch_notifications` MCP tool. Events emitted by: process exit, OSC 133 command completion, bell detection (30s cooldown), smart idle analysis, MCP-driven pane control (`mcp_control`, 30 s cooldown keyed BY TITLE — one timestamp per pane dropped "restarted this pane" whenever the agent had typed there in the previous 30 s, which is the ordinary sequence; gated on `helloRegistry.roleOf(conn) == "bridge"`, a self-declared role that makes this an awareness signal rather than an audit control, which is why it also logs), the four pane marks (`pane_pinned`/`pane_unpinned`/`pane_marked_deletion`/`pane_unmarked_deletion` — four explicit types rather than two with a bool, because the queue aggregates by (PaneID, Title) and a pin must not merge with an unpin; emitted only on a REAL change, with the `changed` flag read INSIDE `PluginMu` beside the write, since CI runs `-race`), `pane_destroyed` (called from BOTH destroy paths — they share no funnel, since `handleDestroyPane` takes no `conn` and `handleDestroyPaneReq` does — carrying the actor in `Data["by"]` resolved from `roleOf` rather than from which handler ran, emitted only AFTER `DestroyPane` succeeds so a card cannot claim a close that failed, and never for an overlay pane, whose auto-destroy on exit is ordinary lifecycle), `worktree_ready` (the single success return of `worktreeAddAndCreate`; a failed add for a create that HAS a placeholder — a split or a new tab — surfaces as `SpawnError` in that placeholder), and `worktree_failed` (`notifyWorktreeFailed`, split_pane_req's worktree REPLACE only: it has no placeholder — the target stays on screen until git succeeds — and its `preparing` answer has already gone, so the failure is a card on the pane the request named, git's reason in `Message` capped at 400 bytes; skipped when the swap happened, the new pane failed to start and `recoverEmptyTab` left a pane showing the reason — `CreatePaneRespPayload.RecoveredTab`, worker-local like `InvalidSubdir` — because then the reason is already on screen). **`Pane.Name` is bounded at the IPC boundary (`maxPaneNameField`) and written under `PluginMu`**: every emitter copies it into `PaneEvent.PaneName`, and the per-event wire caps in `event.go` bound `Message` and `Data` values but NOT `PaneName`, so an unbounded name would be retained across the whole queue and re-broadcast in every frame. LOCK DISCIPLINE: `emitEvent` locks the pane's `PluginMu` for the mute check, so NO emit site may call it while holding that pane's `PluginMu` (non-reentrant — `detectBellEvent` did and self-deadlocked the whole daemon on every Claude attention-bell until 2026-06-12; regression tests in `bell_event_test.go`). `internal/tui/notification.go` — sidebar toggled via Alt+N (3-state: hidden → visible+unfocused → visible+focused → hidden), F3 focuses sidebar. The sidebar is a compositor OVERLAY (`overlayRight` in `internal/tui/compose.go`): it draws over the tab content's right edge and reserves no layout width, so toggling it never resizes a pane/PTY (resize churn made claude-code panes repaint and garble scrollback — 2026-07-04 fix; `sidebarOverlayWidth`/`sidebarSwallowsMouse` in model.go gate rendering and mouse). Drawn in focus mode too. Pane history stack with Alt+Backspace navigation. Related: `handleResizePane` skips same-size PTY resizes (`Pane.appliedCols/appliedRows`, zeroed on PTY install), and AI panes render on a window-sized canvas (`[display] wide_canvas`, preview renderer in `internal/tui/pane_preview.go`) so grid/zoom/sidebar changes never resize their PTY — preview defaults to left-edge crop, `toggle_wrap` (Alt+Shift+W) switches the active pane to soft-wrap. A wide_canvas pane renders **natively** (PTY sized to its rect) once its inner width ≥ `[display] min_native_cols` (default 80, `paneVTSize` in `canvas.go` is the sole decision point); below the threshold it uses the window canvas + preview. Because `previewMode()` derives from `innerW < vt.Width()`, native panes report `previewMode()==false` and get mouse+keyboard selection for free; narrow preview panes get **mouse** selection via `previewPosAt` (inverse of the `locate` layout) with the highlight drawn in `renderPreview`. Keyboard selection stays native/zoom-only.

### Smart idle analysis

`idleChecker()` goroutine ticks 1s, `checkIdlePanes()` reads last 4KB of ring buffer at idle (5s no output), strips ANSI, matches against plugin `[[idle_handlers]]` patterns. 30s cooldown per pane via `LastIdleEventAt`. Single `PluginMu` lock span for read+conditional write (race fix). The same tick also runs `sweepIdleOverlays` (`internal/daemon/overlay.go`), which destroys lazygit overlay panes hidden past `[overlay] idle_timeout_minutes` — an unrelated policy riding the existing 1 s cadence rather than a second ticker

## Logging

### Diagnostic logging

daemon logs IPC dispatch (excluding high-frequency input/resize/layout), client attach/disconnect, snapshot metrics (tabs, panes, buffer bytes, duration), ghost replay details (source, bytes), spawn commands, tab/pane lifecycle. TUI logs ghost transitions, workspace state, layout restore. IPC server logs connection count on connect/disconnect.

**Leveled logging**: `internal/logger/` wraps Go's stdlib `slog` and bridges the existing 152 `log.Printf` call sites at info level. Configure via `[logging] level = "debug|info|warn|error"` in `~/.quil/config.toml`. Use `logger.Debug(...)` for verbose traces (clipboard pipeline, per-key handler, etc.) that should be off by default. Both daemon (`cmd/quild/main.go`) and TUI (`cmd/quil/main.go`) load config FIRST then call `logger.Init(cfg.Logging.Level, file)` so legacy and new log paths share one filter.

**Log rotation**: `quild.log`/`quil.log` rotate via `internal/logger/rotate.go` (`RotatingWriter`). Config knobs: `[logging] max_size_mb` (default 5) / `max_files` (default 10). When the active file would exceed `max_size_mb`, it is renamed to a timestamped archive (`stem-YYYYMMDD-HHMMSS.log`); the newest `max_files` archives are kept (pruned by modification time). On a failed rename (Windows file-lock), writing continues to the original path and rotation is suppressed until another `max_size_mb` bytes accumulate (back-off prevents a per-write hot-loop)



## Hand-started agents (#221)

Hand-started agents (#221): a terminal pane's shell SHADOWS `claude`/`codex`/`opencode` with a function (`internal/shellinit/scripts/*`, armed only when the daemon supplies both `QUIL_INTERCEPT` and `QUIL_INTERCEPT_TOKEN`). It emits `OSC 7770` carrying the exact argv, `$PWD` and the NAMES of agent env vars, then reads EXACTLY 8 bytes with a 1 s deadline — no terminator, because LF is not Enter under ConPTY and a late terminated reply would submit itself as a prompt. Fields are percent-encoded (`%`, `;`, `,`): `$PWD` sits between fixed fields and a directory holding a `;` would shift every field after it. The token is per SHELL, not per pane — the warm pool's env is captured pane-less at daemon start, so a pane-keyed value cannot exist there; `spawnPane` binds whatever the claimed shell carries and the daemon resolves the pane from the PTY the marker arrived on. A token is only ever COMPARED. Daemon side is `internal/daemon/handstart*.go`; `detectHandStart` runs BEFORE `detectOSC133Exit` and conversion runs SYNCHRONOUSLY on the output goroutine, so the shell's post-return `133;D` lands on a superseded generation. Conversion retires the pane's session records and sets a one-shot `disownRecords`: `ownsRecord` means "a child of this pane wrote the record under its id", and a converting pane raised `ptyGen` by running a SHELL, which wrote nothing. **Quil never attaches to a running agent** — `--settings` is argv, read once; adoption only WRITES DOWN a session id read off disk. Fish is uncovered (`shellinit.Configure` returns nil for it)

## Client authentication (phase 4)

`ipc.Server` has a second, loopback-only TCP listener; every TCP conn logs in with a token before it reaches `handleMessage`'s switch, and every request of every conn passes `admitRequest` first. Local conns are unchanged (full, no token). The rules — pre-login caps, the proof, atomic revoke, read-only no-side-effects, principal-bound client ids — are in `.claude/rules/client-auth.md`.
