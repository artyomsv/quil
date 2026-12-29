package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/hookevents"
	"github.com/artyomsv/quil/internal/layouttree"
	"github.com/artyomsv/quil/internal/logger"
	memreport "github.com/artyomsv/quil/internal/memreport"
	apty "github.com/artyomsv/quil/internal/pty"
	"github.com/artyomsv/quil/internal/ringbuf"
	"github.com/google/uuid"
)

type Tab struct {
	TemplateLayout string // Initial layout keyword; the TUI builds the tree.
	TemplateMain   string // Initial layout anchor pane ID. Protected by sm.mu.
	ID             string
	Name           string
	Color          string
	Panes          []string        // Pane IDs in order
	Layout         json.RawMessage // Stored layout tree (layouttree JSON); kept consistent with Panes under sm.mu (layout_tree.go)
	// LayoutRev is bumped on every accepted SetTabLayout. It is the
	// compare-and-store base a client sends back on its NEXT write
	// (UpdateLayoutPayload.BaseRev) and the value every client compares its
	// own copy against on a broadcast, to tell an update it should adopt from
	// one it should ignore (spec §7.1). Zero both for a tab that has never
	// had a layout written and for one restored from a workspace.json
	// written before this field existed — the two are indistinguishable and
	// that is fine, since both start the CAS from the same place.
	LayoutRev uint64
	ProjectID string // Project this tab belongs to (see project.go)
	// overlayID/overlayKey are the tab's ONE overlay slot (spec 5b §3.3):
	// the overlay pane it holds and the kind+repo it was created for. Under
	// sm.mu, runtime only — overlays are never persisted. The slot is
	// decided here rather than from Pane.Overlay so no PluginMu is taken
	// under sm.mu.
	overlayID  string
	overlayKey string
}

type Pane struct {
	// handStart carries the per-shell interception token this pane's child was
	// started with, and nothing else: the daemon resolves the pane from the PTY
	// a marker arrives on, so the token is only ever COMPARED, never looked up
	// by. Empty means this pane converts nothing — a cold spawn, a restore, a
	// sandbox pane, or a shell started before the feature existed.
	//
	// Written under PluginMu at every spawn, so a restart re-arms with the new
	// shell's token and the old one stops matching.
	handStart handStartState

	// Adopted marks a terminal pane whose hand-started claude session Quil has
	// recorded without having spawned it.
	//
	// Recording is all it is. The pane stays a terminal, and a terminal's
	// persistence strategy is cwd_only, so a restart spawns a shell and never
	// consults the id — the card says exactly that, because an earlier version
	// promised a resume this cannot deliver, which is the #221 failure with a
	// reassuring label on it. The hook events a properly spawned pane gets are
	// not available here at any price.
	Adopted bool

	// handStartMismatchAt rate-limits the "wrong token" report to once an hour.
	handStartMismatchAt time.Time

	// handStartLoggedAt rate-limits the marker-driven refusal lines. Anything
	// holding the token reaches them at will.
	handStartLoggedAt time.Time

	// handStartTail retains an unterminated marker across output chunks, the
	// way modeScanTail does for mouse modes. Bounded; see keepHandStartTail.
	handStartTail []byte

	// ConvertedFromTerminal names the pane type this pane held before a
	// hand-started agent converted it, or "" if it was never converted.
	//
	// Persisted, because the loop it exists for spans restarts: a user whose
	// habit is shell -> claude -> /exit -> shell would otherwise end every
	// cycle looking at a dead agent pane and reaching for Ctrl+N. A clean exit
	// puts the shell back; a crash does not, because a pane that died deserves
	// to show that it did.
	ConvertedFromTerminal string

	QuilMCP bool // Opts into ordinary Quil MCP at spawn. Under PluginMu.
	ID      string
	TabID   string
	// tabIDMu guards TabID after publication. TabID is written ONLY by
	// SessionManager.MovePane, holding sm.mu (write) AND tabIDMu. Readers holding
	// sm.mu read TabID directly; every other reader calls CurrentTabID. It is a
	// LEAF lock, never held while acquiring another, so it nests safely inside
	// PluginMu sections and needs no lock-order audit.
	tabIDMu      sync.Mutex
	CWD          string
	Name         string // User-set name (empty = use CWD)
	PTY          apty.Session
	OutputBuf    *ringbuf.RingBuffer // Captures PTY output for replay on reconnect
	GhostSnap    []byte              // Pure disk-loaded ghost buffer, cleared after first client replay
	HistoryLines int                 // Ghost-buffer line count, snapshotted at restore (immutable after; broadcast-only restore-checklist hint)
	// ghostSeeded marks an OutputBuf that still holds the PREVIOUS session's
	// bytes rather than this child's. Restore seeds it so a pane the user
	// never opens still has history to persist and to replay on reconnect;
	// the first byte the respawned child writes hands the buffer over (see
	// flushPaneOutput). Without the handover the two sessions concatenate and
	// the saved buffer grows by a screenful on every restart.
	// PluginMu-protected.
	ghostSeeded bool
	// outPos is the total number of bytes ever appended to this pane's output
	// stream: the stream position of the next byte. It never resets — not on
	// OutputBuf.Reset, not on a restart (the generation marks the new run).
	// An attach reads it beside the OutputBuf bytes it replays, so the bytes
	// it held back can be cut where that replay ended (outputhold.go).
	// Runtime-only, never on the wire. PluginMu-protected.
	outPos uint64
	// WorktreeOwned marks a pane created into a linked worktree Quil made for
	// it. PERSISTED, and it is the only thing that lets restore tell a missing
	// WORKTREE from a missing browsed directory — the snapshot stores just CWD
	// otherwise, so the two are indistinguishable and the wrong recovery
	// applies to one of them. PluginMu-protected, like Type and CWD beside it.
	WorktreeOwned bool
	// WorktreePath is the directory `git worktree add` actually created for this
	// pane. PERSISTED, PluginMu-protected, and written exactly once — at
	// creation, beside WorktreeOwned.
	//
	// It exists because CWD CANNOT stand in for it. CWD is a live cursor that
	// OSC 7 rewrites on every `cd` (handleUpdatePane is what writes it), so a
	// pane created in feat-a whose shell walks into feat-b carries
	// WorktreeOwned=true with CWD naming a checkout this daemon never made.
	// Close-time removal keyed on CWD would then force-delete that checkout,
	// uncommitted work and all — and a pane's own child can move it with one
	// escape sequence, so this is reachable without any privileged position.
	// Ownership says WHETHER a directory may be removed; this says WHICH.
	//
	// Empty on a pane restored from a snapshot written before this field
	// existed. That pane is not offered for removal at all: the only directory
	// it can name is the one that cannot be trusted for this.
	WorktreePath string
	// WorktreeToken is the IDENTITY of the checkout Quil made at WorktreePath:
	// a random token also written into that worktree's own git admin
	// directory (gitworktree.MarkNewWorktree). A checkout later created at the
	// same path has a fresh admin directory without it, so the close removes
	// the worktree, and the status check lists its files, only while the mark
	// still matches. PERSISTED (snapshot only, never broadcast) and
	// PluginMu-protected. Empty on a pane from before identities were
	// recorded, or whose mark could not be written: such a worktree is never
	// removed on close.
	WorktreeToken string
	// SpawnError explains why this pane has no process. Runtime-only and
	// deliberately NOT persisted: a fresh daemon re-stats and re-derives it,
	// while a stored one resurrects a complaint about a worktree the user has
	// since restored. Cleared on every successful spawn. PluginMu-protected.
	SpawnError string
	// PreparingWorktree names the branch a `git worktree add` is checking out
	// for the pane that will REPLACE this one. Non-empty means this pane is a
	// visible placeholder with no child process.
	//
	// It exists because the placeholder used to be a live shell in the
	// repository root, and a live shell is indistinguishable from a create that
	// finished and put the user in the wrong tree. On a large monorepo the
	// checkout is minutes, so the tab looked done and wrong for all of it, and a
	// failure left that shell in place with the reason nowhere but quild.log.
	//
	// Runtime-only and NOT persisted, like SpawnError beside it: a snapshot
	// landing inside the checkout window would restore a pane waiting for an add
	// no daemon is running. Cleared when the add settles — on success the pane
	// is gone (replaced), on failure it is cleared alongside the SpawnError that
	// explains it. PluginMu-protected.
	PreparingWorktree string
	// WorktreeInterrupted marks a placeholder that was PERSISTED mid-checkout.
	//
	// PreparingWorktree deliberately is not persisted — a restored pane would
	// spin for an add nobody is running — but "runtime-only" and "the restored
	// pane looks finished" are two different problems, and dropping the branch
	// alone solved the first while leaving the second. handleCreateTab requests
	// a snapshot immediately, so the placeholder is on disk for the WHOLE
	// checkout as an ordinary terminal in the repository root: a daemon restart
	// then lazy-spawns a live shell there, which is precisely the state this
	// feature exists to remove, restored from disk.
	//
	// So the FACT is persisted without the branch, and spawnRestoredPane turns
	// it into a refusal with the reason on screen. Cleared by spawnPane like
	// SpawnError, so Alt+R gets the user an ordinary shell.
	WorktreeInterrupted bool
	// FixLabel names the plugin fix — a handler's button, or an update of the
	// plugin's binary — the pane's CURRENT child is, run in place of the
	// pane's normal command (pluginfix.go). While it is set the pane shows
	// "running fix: <label>" and restart_pane_req is refused, as it is for
	// PreparingWorktree: a restart over a half-done login or a half-swapped
	// binary would clear nothing. fixArgv is that child's argv, held for
	// exactly ONE spawn: startFix sets it and spawnPane consumes it, both
	// under PluginMu, so whatever triggers the spawn after the fix runs the
	// normal command again (the persisted InstanceArgs are never touched).
	// fixThen says what a zero exit leads to (plugin.FixThenRestart or
	// FixThenStay). All three are runtime-only and never persisted — a daemon
	// that dies mid-fix restores the pane through its ordinary strategy with
	// no stale marker — and FixLabel is broadcast in the same includeOverlays
	// block as SpawnError. PluginMu-protected.
	// fixGen is the ptyGen of the child the fix argv was spawned as, set in
	// the span that bumps ptyGen: onFixExit claims an exit as the fix's only
	// when the exiting generation IS that one, so the normal child's exit
	// landing between startFix's marker and its restart is not taken for it.
	FixLabel string
	fixArgv  []string
	fixThen  string
	fixGen   uint64
	// archiving is set while archivePane stops this pane's child and stores its
	// session: a restart or a fix then would start a child that writes to the
	// file being moved, so both are refused. Runtime-only. PluginMu-protected.
	archiving bool
	// sbxLoginNeeded says the last preparation of this sbx pane failed
	// because sbx is not signed in to Docker (sandbox_sbx_login.go). It gates
	// the "Sign in" button's request, and the successful sign-in starts every
	// pane that carries it. Set by failSbxPrepare, cleared when a new
	// preparation begins (startSbxPane). Runtime-only. PluginMu-protected.
	sbxLoginNeeded bool
	// lifecycleMu serialises the pane's child-replacing transitions — a
	// restart request, a fix's reservation plus the restart that starts it,
	// the restart after a fix exits, the hand-start conversions — so a
	// restart cannot read "no fix running" and then replace the fix child a
	// request on another connection started in between. LOCK ORDER:
	// lifecycleMu outermost, then spawnMu (inside restartPaneInPlace →
	// ensurePaneSpawned), then PluginMu. Never take it while holding sm.mu or
	// PluginMu, never hold it across a broadcast, and a PTY close under it is
	// fine only because restartPaneInPlace closes asynchronously.
	lifecycleMu sync.Mutex
	// SandboxImage names the container image a sandbox pane runs in, and its
	// non-emptiness IS the "this pane is sandboxed" flag. PERSISTED,
	// PluginMu-protected, written once at creation.
	//
	// A restored pane must never silently become a host pane. The persisted
	// TYPE carries the sandbox prefix for that reason (see sandboxPaneType):
	// a daemon too old to know this field would otherwise restore a
	// sandbox claude-code pane as an ordinary claude-code pane pointed at the
	// worktree — an agent on the host, un-sandboxed, with no error anywhere.
	// Auto-update has a rollback path, so "too old" is reachable forwards.
	SandboxImage string
	// SandboxAuth is the sign-in mode this pane was created with: "token",
	// "browser", or empty to follow [sandbox] auth. PERSISTED,
	// PluginMu-protected, written once at creation.
	//
	// Persisted because a restored pane must come back the way it was made: a
	// pane the user opened for Fable is a BROWSER pane, and restoring it under
	// a token would silently drop the model they chose it for — and one opened
	// for zero-prompt work must not start demanding a sign-in.
	SandboxAuth string
	// SandboxClaudeConfig is the Claude config directory choice this pane was
	// created with: "own", "shared", or empty to follow
	// [sandbox] shared_claude_config. PERSISTED, PluginMu-protected, written
	// once at creation. Persisted for the reason SandboxAuth is, and one more:
	// the resume path maps the transcript through it, so a pane restored under
	// the other directory would look for its session where it is not.
	SandboxClaudeConfig string
	// SandboxBackend is "sbx" for a pane that runs inside a Docker Sandboxes
	// microVM, empty for the docker backend. PERSISTED, PluginMu-protected,
	// written once at creation. An sbx pane has no SandboxImage; this field
	// alone makes it sandboxed, and the persisted type carries the same
	// sandbox/ prefix so a daemon too old to know sbx refuses rather than
	// spawning the agent on the host.
	SandboxBackend string
	// SandboxName is, for an sbx pane, the EXISTING sandbox it attaches to —
	// one another tool created and owns. Empty means the profile names the
	// sandbox. PERSISTED, PluginMu-protected, written once at creation, so a
	// restart and a restore go back to the same sandbox.
	SandboxName string
	// ContainerCWD is the directory the agent ran in INSIDE the container.
	// PERSISTED, PluginMu-protected.
	//
	// It is what the resume path needs and cannot re-derive: Claude stores a
	// transcript under a directory name escaped from its own working
	// directory, so locating the pane's own session means knowing the path
	// the container used, not the host path CWD holds. A mismatch between
	// this and a freshly computed one means the repository moved, and the
	// pane says so rather than silently starting a fresh conversation.
	ContainerCWD string
	// Work is the daemon's copy of the agent work state (working / blocked /
	// idle), replayed from the same hook edges the TUI's spinner replays. It
	// is what lets an MCP client — which has no TUI — ask whether a pane is
	// free, and what the task registry (task.go) hangs "done" off. Runtime-only,
	// like the TUI's, and guarded by workMu rather than PluginMu because it is
	// written from emitEvent, which already runs under other locks.
	Work   hookevents.WorkLedger
	workMu sync.Mutex
	// idleTimer arms the agent_idle settle window (see applyWorkEvent). workMu.
	idleTimer *time.Timer
	// idleSubs are called once, after the settle window, when the pane falls
	// idle — or with aborted=true when the pane's process exits, which is
	// final but is NOT a completion. The task registry registers here to
	// deliver a deferred notify-back. workMu.
	idleSubs    []idleSub
	Type        string            // Plugin name (default: "terminal")
	PluginState map[string]string // Scraped values (e.g., "session_id": "abc123")
	// PluginMu protects every mutable field that can be read or written
	// concurrently with the daemon's PTY-output goroutine: PluginState,
	// GhostSnap, PTY (the pointer itself + Pid lookups), ExitCode, and
	// ExitedAt. Type and CWD also join this set: the lazy-restore path
	// (spawnRestoredPane via ensurePaneSpawned) rewrites them on its error
	// branches (CWD="" when the saved dir is gone, Type="terminal" on spawn
	// fallback) WHILE the IPC server is live, racing snapshot() /
	// workspaceStateFromSnapshot / buildPaneInfos / handlePaneStatusReq
	// readers. Cols/Rows join the set too: handleResizePane rewrites them on
	// every genuine resize, from the resizing conn's dispatch goroutine, while
	// handleAttach (a different conn), the PTY output goroutine's resizeKick,
	// and snapshot() all read them. They were previously described here as
	// "immutable once set" and written just outside this lock, which made all
	// three readers data races. ID and the OutputBuf pointer are immutable;
	// TabID has its own leaf lock (tabIDMu).
	PluginMu sync.Mutex
	// noteMu is a LEAF lock guarding the note file on disk and NoteRev's
	// read-modify-write in note_set: every note write holds it across the
	// version check and the file I/O, so two saves from one base cannot both
	// apply. Never held while acquiring another lock, and PluginMu is never
	// held across note I/O.
	noteMu sync.Mutex
	// NoteRev is the pane's note-version counter: MONOTONIC, never reset to
	// 0 by note_set — a delete increments it exactly like a save, because
	// resetting it would let a save based on a rev the deleter had already
	// invalidated silently overwrite whatever a later writer put there.
	// "No note" is an empty file/text, not rev 0; 0 means
	// only "this pane has never had a note". Persisted (note_rev), broadcast.
	// atomic.Uint64 rather than noteMu-guarded: the workspace-state build
	// reads it with a bare Load(), with no noteMu, so a slow note_set's disk
	// I/O never stalls every OTHER pane's broadcast. Written under noteMu by
	// note_set and the import (Store happens after the response is enqueued
	// — see notes.go); restore is the one exception, storing it with NO lock
	// at all, because that write happens before the pane is published to any
	// other goroutine (daemon.go) and so races nothing yet.
	NoteRev atomic.Uint64

	InstanceName string    // Which instance config was used
	InstanceArgs []string  // Args used to start (for rerun strategy)
	ExitCode     *int      // nil = still running, non-nil = exited
	ExitedAt     time.Time // When the process exited (zero if running)
	Cols         int       // Last known terminal width (0 = unknown)
	Rows         int       // Last known terminal height (0 = unknown)
	// appliedCols/appliedRows: size last applied to the CURRENT PTY by
	// handleResizePane. The TUI re-sends every pane's size on each
	// workspace broadcast; this guard turns the duplicates into no-ops.
	// Zeroed when a new PTY is installed (spawnPane) so a fresh PTY
	// always accepts its first resize. Guarded by PluginMu.
	appliedCols int
	appliedRows int
	// sizeSeq numbers every size this pane's followers are TOLD, and colsSeq
	// is the announcement Cols/Rows currently record. Two counters because
	// the two are written at different moments: applyResizes announces a
	// batch (pane_sizes) BEFORE the PTY resize and records Cols/Rows only
	// AFTER it, so a broadcast built in between still carries the old
	// Cols/Rows — stamped with the old colsSeq, which the TUI then rejects as
	// older than the pane_sizes it already applied. Stamping the broadcast
	// with sizeSeq instead would pass the old size off as the new one.
	// Monotonic for the Pane's life (a restart keeps the struct); a daemon
	// restart restarts both, which is why the TUI forgets them on reattach.
	// Guarded by PluginMu.
	sizeSeq         uint64
	colsSeq         uint64
	LastOutputAt    time.Time // Updated on every flushPaneOutput
	IdleNotified    bool      // Prevents re-firing for same idle period
	LastIdleEventAt time.Time // Cooldown: last time a idle event was emitted
	LastBellEventAt time.Time // Cooldown: last time a bell event was emitted
	// osc7Tail is the unfinished OSC 7 at the end of the last flush (or a
	// trailing piece of its introducer), joined to the next flush so a
	// directory report split by the 2 ms coalescer is not lost; osc7TailGen
	// is the PTY run it came from, so a restart never joins two runs.
	// PluginMu-protected, runtime only.
	osc7Tail    []byte
	osc7TailGen uint64
	// pluginLineTail is the unfinished last line of the previous flush, joined
	// to the next one so the [update] notice matches COMPLETE lines
	// (pluginlines.go; the error handlers match every chunk) — a version
	// split by the 2 ms coalescer read as "1.5" otherwise. pluginLineGen is
	// its PTY run, like osc7TailGen. pluginSent is what this run already
	// raised a dialog for (a handler, an offered version), so a tool that
	// prints the same error every second does not put a frame per second on
	// every client's must-deliver queue. pluginOffered is the version the
	// last update dialog for this pane offered, the only one a client's
	// Update or Not now is accepted for (pluginOfferedVersion) — without it
	// any act-class client could decline "999.0.0" and hide every future
	// notice. All three go when the run changes (resetPluginRun). All under
	// PluginMu, runtime only.
	pluginLineTail []byte
	pluginLineGen  uint64
	pluginSent     map[string]bool
	pluginOffered  string
	// pluginOffering is the offers whose binary resolution is still in flight
	// (offerUpdate), version key → the PTY generation that started it, so a
	// second notice for the same version in the same run starts no second
	// resolver, and a resolution for an OLD run clears only its own mark —
	// never the new run's for the same version. The authoritative dedupe is
	// pluginSent at delivery. Same lock; reset with the run and at the PTY
	// boundary (spawnPane).
	pluginOffering map[string]uint64
	// LastMCPEventAt is the mcp_control cooldown, keyed BY TITLE. Read and
	// written under PluginMu, like the two beside it.
	//
	// Per title rather than per pane: an agent typically types into a pane and
	// then restarts it, so one shared timestamp drops the restart — the rarer
	// and more consequential act — every time, because the chatty one got there
	// first.
	LastMCPEventAt map[string]time.Time
	// LastInputBlockedAt: cooldown for the input_blocked event emitted when
	// the input queue overflows (child stopped reading stdin). Under PluginMu.
	LastInputBlockedAt time.Time
	// LastDegenerateResizeAt: cooldown for the log line written when a resize
	// to a no-usable-area geometry is refused (see degenerateSize). A client
	// old enough to send one re-sends every pane's size on every broadcast, so
	// the line needs the same per-pane throttle. Under PluginMu, runtime-only.
	LastDegenerateResizeAt time.Time
	// Redraw-key throttle, both under PluginMu. A plugin's redraw_key is
	// INPUT, and a program may give a REPEATED press a second meaning:
	// claude-code >= v2.1.126 runs /clear on two Ctrl+L within two seconds,
	// and quil's attach kick and resize kick land ~5 ms apart on an ordinary
	// reattach — which cleared the conversation in every AI pane at once
	// (issue #169). sendRedrawKey keeps any two deliveries redrawKeyCooldown
	// apart; redrawTimer is the one held kick waiting for the window to close.
	//
	// redrawSeq is the input-queue position of the kick lastRedrawAt stamps.
	// The cooldown has to be measured against what the CHILD has seen, not
	// against what the daemon enqueued: a child that stops reading its stdin
	// holds queued bytes for as long as it likes, so two kicks stamped three
	// seconds apart can still arrive back to back once it resumes.
	lastRedrawAt time.Time
	redrawTimer  *time.Timer
	redrawSeq    uint64
	// ptyGen increments every time a new session is installed in PTY, so a held
	// kick can tell "same child" from "restarted child" without comparing the
	// interface value. apty.Session implementations are all pointers today, but
	// nothing in the interface forbids a value receiver, and comparing a
	// non-comparable dynamic type panics — on a time.AfterFunc goroutine, which
	// takes the whole daemon with it. PluginMu-protected, like PTY itself.
	ptyGen uint64
	// startingGen is the generation of the child being started, set before
	// its Start (ptyGen catches up after): a hook from that child can arrive
	// first. PluginMu-protected, like ptyGen.
	startingGen uint64
	// freshID records that this pane's ID was MINTED in this process rather
	// than read back from a snapshot. Runtime-only and deliberately never
	// persisted: restoring it would make every pane look fresh forever, which
	// is the exact inversion of what it is for.
	//
	// It answers "can a hook record under this id belong to somebody else?".
	// Only a newly minted id can collide with a destroyed pane's leftover; an
	// id that came off disk names the pane that wrote the record. ptyGen alone
	// cannot answer it — a RESTORED pane whose lazy spawn was refused (a
	// missing worktree) has ptyGen 0 with a record that is entirely its own,
	// and treating that as fresh deletes the conversation it was holding.
	//
	// Set by the two id-minting constructors (CreatePane, NewPane); the restore
	// path builds its Pane literal directly and correctly leaves it false.
	// PluginMu-protected, like ptyGen.
	freshID bool
	// inputEnqueued/inputWritten count items pushed onto and drained off the
	// input queue. Atomic rather than PluginMu-protected: EnqueueInput sits on
	// the keystroke path and takes no lock today, and the redraw throttle only
	// ever compares the two. See enqueueInputSeq.
	inputEnqueued atomic.Uint64
	inputWritten  atomic.Uint64
	// inputStopped records that StopInput has run, i.e. this pane is being torn
	// down. PluginMu-protected. releasePanes neither nils PTY nor sets
	// ExitCode, so without this flag a held redraw kick that fires during
	// teardown reads the pane as perfectly healthy.
	inputStopped bool
	// Input pipeline: all PTY stdin writes go through a dedicated per-pane
	// goroutine (inputWriter). A child that stops reading its stdin fills
	// the kernel PTY buffer and makes Write block forever; on the IPC
	// dispatch goroutine that froze input for EVERY pane (the 2026-06-11/12
	// production wedge). The writer goroutine parks harmlessly instead, and
	// EnqueueInput never blocks. Channels are created lazily by
	// EnsureInputWriter; StopInput ends the writer on pane teardown.
	inputCh       chan paneInput
	inputDone     chan struct{}
	inputOnce     sync.Once
	inputStopOnce sync.Once
	// Muted suppresses notification events sourced from this pane. Set via
	// MsgUpdatePane{Muted: true} from the TUI (default keybinding Alt+M).
	// Persisted in the workspace snapshot so mute survives restart. Read
	// under PluginMu in emitEvent.
	Muted bool
	// Eager, when true, makes this pane respawn immediately on daemon restart
	// instead of being deferred until first access. Toggled via
	// MsgUpdatePane{Eager: true} (default keybinding Alt+Shift+E), persisted in
	// the workspace snapshot, and marked on the tab label. Read under PluginMu.
	Eager bool
	// PinnedAttention is the user's own "don't let me forget this pane" mark,
	// set from the context menu's Mark attention and cleared only by Unmark or
	// Clear attention. Persisted in the workspace snapshot so the mark survives
	// a restart, which is most of the point: a pin the user set on Friday is
	// worth nothing if it is gone on Monday. Read under PluginMu.
	//
	// The daemon does not act on it — nothing here schedules, spawns or emits
	// differently for a pinned pane. It lives on this side because it must
	// OUTLIVE the TUI process and be the same answer for every client attached
	// to this daemon, which is exactly what Muted needed and got.
	PinnedAttention bool
	// MarkedForDeletion is the user's "I am done with this pane, it is safe to
	// close" mark, set from the context menu's Mark for deletion and cleared
	// only by Unmark. Persisted in the workspace snapshot and read under
	// PluginMu, exactly like PinnedAttention.
	//
	// It is the OPPOSITE claim to PinnedAttention — "nothing left here" against
	// "come back to this" — so handleUpdatePane keeps the two mutually
	// exclusive. Enforcing that on this side rather than in the TUI is what
	// makes it one answer for every attached client and for the snapshot,
	// instead of one client's opinion.
	//
	// The pane it marks is typically still RUNNING something (a deployment the
	// user is waiting out), which is why the mark cannot be inferred from any
	// state the daemon can observe: the distinction it records is "I no longer
	// need to read this", and only the user knows that.
	MarkedForDeletion bool
	// Unseen is the TUI's own "work finished while you were not looking" mark
	// — the green tab — kept here so it outlives the TUI process. Unlike the
	// two marks above the daemon does not decide it: only the client knows
	// what the user was looking at when a turn ended, so the client derives
	// the mark and reports every set and clear through MsgUpdatePane. The
	// daemon persists it in the snapshot and hands it back in the workspace
	// state, where a client seeds a pane it sees for the first time and then
	// trusts its own live value. It used to live only in TUI memory, so every
	// TUI restart dropped every green tab. Read under PluginMu.
	Unseen bool
	// Overlay marks an ephemeral TUI overlay pane (lazygit toggle view).
	// Guarded by PluginMu like Muted (set in handleCreatePane after the
	// pane is already published to the session maps; concurrent snapshots
	// may read it). Excluded from disk snapshots.
	Overlay bool
	// treeless marks a pane that never belongs in its tab's layout tree (an
	// overlay). Unlike Overlay it is set BEFORE the pane is published
	// (buildPane, daemon.go) and never changes, so the tree operations read it
	// under sm.mu alone — they must not take PluginMu, which guards Overlay.
	treeless bool
	// OverlayHiddenAt is when the TUI last hid this overlay; zero means it is
	// on screen. OverlayShownAt is when it was last shown, and orders the LRU
	// eviction. Both are PluginMu-protected like Overlay itself.
	//
	// Both are runtime-only, and there is no restore case to reason about:
	// the disk snapshot passes includeOverlays=false
	// (workspaceStateFromSnapshot, called from snapshot()), so no overlay is
	// ever written to workspace.json and none is ever restored. A fresh
	// daemon's overlays are only ever ones a live client created.
	OverlayHiddenAt time.Time
	OverlayShownAt  time.Time
	// MouseModes mirrors the child app's DEC mouse-mode state, scanned from the
	// PTY output stream (scanMouseModes) in flushPaneOutput. The daemon is the
	// only component that sees the one-time mouse-enable burst on every attach,
	// so it is authoritative. Broadcast (not persisted) in the workspace snapshot
	// so the TUI can forward wheel events to apps that handle their own
	// scrolling. mouseBroadcast / lastMouseBroadcastAt are throttle bookkeeping:
	// broadcasts are gated by a cooldown so a hostile PTY stream that alternates
	// a mode every flush cannot force a full-snapshot broadcast storm (the
	// suppressed change is re-delivered on the next flush past the cooldown, or
	// by any other broadcastState caller). All three guarded by PluginMu.
	MouseModes           mouseModeState
	mouseBroadcast       mouseModeState
	lastMouseBroadcastAt time.Time
	// modeScanTail carries an unterminated `CSI ?` prefix from the end of one
	// output chunk into the next scan, so a mode-enable sequence split across
	// PTY reads is not lost (see scanMouseModes). Guarded by PluginMu; cleared
	// on restart/respawn like MouseModes.
	modeScanTail []byte
	// The terminal-query answerer's state (queries.go). queryTracker follows
	// the cursor so a "where is the cursor?" query can be answered; it is nil
	// until the child first asks one. queryTail carries the end of the child's
	// last chunk until then, so a query split across PTY reads still creates
	// the tracker. queryGen is the PTY generation they belong to, and
	// queryGenBytes how much output that generation has produced so far, which
	// is how much of OutputBuf a new tracker is primed from: a restart in place
	// leaves the previous run's bytes in OutputBuf, and the clients start the
	// new run on a reset screen. Output with a newer generation resets all of
	// it, and output with an older one is ignored. querySizes is the sizes this
	// run's output was written at, each with the byte count it took effect at,
	// kept while no tracker exists so a new one replays that output at its own
	// sizes; it is kept for the whole run, since a dropped tracker's
	// replacement replays output from before the drop. queryAskedAt is when
	// the child last asked, for the idle sweep. queryStopped is set when the
	// pane is torn down, after which no tracker is started. Guarded by
	// queryMu, which is taken before PluginMu and never while holding it.
	queryMu sync.Mutex
	// resizeMu serializes applyResizes' steps for this pane: the cursor
	// tracker takes the size, the PTY is resized, the size is recorded. Only
	// applyResizes takes it, before queryMu and PluginMu; nothing on the
	// output path does, so a PTY whose Resize produces output on the calling
	// goroutine cannot deadlock against it.
	resizeMu      sync.Mutex
	queryTracker  *queryTracker
	queryTail     []byte
	queryGen      uint64
	queryGenBytes int
	querySizes    []querySize
	queryAskedAt  time.Time
	queryStopped  bool
	// Pending is true between restore and first spawn for a deferred pane: the
	// model + ghost buffer exist but no PTY has been created yet. Runtime-only,
	// never persisted. Cleared by ensurePaneSpawned.
	//
	// Atomic, NOT spawnMu-guarded, so that a reader never waits on a spawn in
	// progress: spawnMu is held across the whole lazy spawn, and a spawn can
	// announce itself (broadcastState) from inside that hold — an sbx pane
	// standing down while its sandbox is prepared, a sandbox pane starting
	// the sign-in. The state builder reading Pending under spawnMu was that
	// announce waiting on its own caller, with stateMu held, so every later
	// broadcast on the daemon (attach, new tab, new pane) waited behind it
	// (2026-10-22, v1.93.0). spawnMu still serializes the spawn DECISION.
	Pending atomic.Bool
	// spawnMu serializes the lazy-spawn idempotency guard in ensurePaneSpawned.
	// It is deliberately SEPARATE from PluginMu: spawnPane locks PluginMu
	// synchronously on the calling goroutine (preassign_id + PluginState init),
	// so reusing PluginMu here would self-deadlock (Go mutexes are non-reentrant).
	// spawnMu is held only across the spawn decision + spawnRestoredPane call, so
	// two callers (tab switch + MCP op) racing the same Pending pane spawn it
	// exactly once.
	spawnMu sync.Mutex
	// LastHookEventAt is the wall-clock time of the most recent hook event
	// the daemon translated into a PaneEvent for this pane. Used by
	// checkIdlePanes to skip the legacy idle excerpt heuristic when hook
	// events are actively flowing (the AI tool itself is the ground truth
	// for what "idle" means once hooks are wired up).
	LastHookEventAt time.Time
	// HookHealthy flips true the first time a hook event is received for
	// this pane. Provides the legacy-idle fallback: panes whose hooks
	// never load (plugin throws at module init, settings JSON malformed,
	// etc.) remain HookHealthy=false and the idle checker stays active —
	// the user always sees SOME notification surface, even if not the
	// hook-driven one.
	HookHealthy bool
	// LastModel / LastContextTokens mirror the model id and context-window
	// token count of the most recent completed AI turn, extracted from hook
	// event data (claude Stop/PostCompact, opencode session.idle) in
	// emitHookEvent. Runtime-only — deliberately NOT persisted (a stale
	// token count from a previous daemon run would be wrong until the next
	// turn) — and broadcast in the workspace snapshot's runtime block so a
	// newly-attached TUI shows them without waiting for the next turn.
	// Cleared on restart/respawn like MouseModes. Guarded by PluginMu.
	LastModel         string
	LastContextTokens int64
}

type SessionManager struct {
	tabs      map[string]*Tab
	tabOrder  []string
	panes     map[string]*Pane
	activeTab string
	bufSize   int // ring buffer capacity per pane (bytes)
	mu        sync.RWMutex

	// projects/projectOrder/activeProject: see project.go. Guarded by mu,
	// same as tabs/tabOrder/activeTab above.
	projects      map[string]*Project
	projectOrder  []string
	activeProject string

	// groups is this daemon's group-name list, creation order — the order the
	// SIDEBAR draws groups in, and whether each is collapsed, is a client
	// preference this daemon does not hold, since a merged group can span
	// several daemons with no shared sequence to index into; recentCWDs the
	// last MaxRecentCWDs folders a create named, most recent first. Both
	// under mu, both persisted.
	groups     []string
	recentCWDs []string
}

// inputQueueSize bounds the per-pane stdin queue. Generous for interactive
// typing and paste bursts; only a child that has stopped draining stdin can
// fill it, at which point further input is dropped (with a sidebar event)
// instead of blocking the daemon.
const inputQueueSize = 256

// paneInput is one queued stdin write. run, when nonzero, is the ptyGen of the
// child the bytes were written for, and the writer drops them once that child
// has been replaced. Zero is input for whichever child is running when the
// writer gets to it, which is what typed keys want.
type paneInput struct {
	data []byte
	run  uint64
}

// EnsureInputWriter lazily starts the pane's dedicated PTY input goroutine.
func (p *Pane) EnsureInputWriter() {
	p.inputOnce.Do(func() {
		p.inputCh = make(chan paneInput, inputQueueSize)
		p.inputDone = make(chan struct{})
		go p.inputWriter()
	})
}

// EnqueueInput hands data to the input writer without ever blocking.
// Returns false when the queue is full — the child is not reading stdin
// and the caller decides how to surface the drop.
func (p *Pane) EnqueueInput(data []byte) bool {
	_, ok := p.enqueueInputSeq(data)
	return ok
}

// EnqueueInputForRun is EnqueueInput for bytes that only the child of PTY
// generation run may receive: an answer to that child's own question. The
// queue is the same one, so the bytes keep their place among typed input, but
// the writer drops them when a restart has replaced that child by the time it
// drains them. Checked at enqueue instead, a reply queued behind input a busy
// child had not read yet still reached its replacement.
func (p *Pane) EnqueueInputForRun(data []byte, run uint64) bool {
	_, ok := p.enqueue(paneInput{data: data, run: run})
	return ok
}

// enqueueInputSeq is EnqueueInput plus the queue position of the accepted item.
//
// Only the redraw throttle needs the position, and it needs it for one reason:
// it must know whether the PREVIOUS kick has left the queue before delivering
// another, because the two-second window that matters belongs to the child.
//
// The counter is bumped after the push rather than reserved before it, so two
// concurrent producers can hand each other's positions back. That can only make
// a caller wait for FEWER writes than its own item needed, never more, and the
// redraw path — the sole consumer — treats "not yet drained" as the cautious
// answer, so the degradation is toward the pre-existing behaviour rather than
// toward a stall.
func (p *Pane) enqueueInputSeq(data []byte) (uint64, bool) {
	return p.enqueue(paneInput{data: data})
}

func (p *Pane) enqueue(in paneInput) (uint64, bool) {
	p.EnsureInputWriter()
	select {
	case p.inputCh <- in:
		return p.inputEnqueued.Add(1), true
	default:
		return 0, false
	}
}

// CurrentTabID reads TabID under its leaf lock. Every reader that does not hold
// sm.mu uses this: MovePane rewrites the field on another conn's dispatch
// goroutine while PTY-output, hook, memreport and broadcast goroutines read it.
func (p *Pane) CurrentTabID() string {
	p.tabIDMu.Lock()
	defer p.tabIDMu.Unlock()
	return p.TabID
}

// StopInput terminates the input writer. Idempotent; safe to call even if
// the writer never started.
//
// It also drops a redraw kick held by sendRedrawKey. releasePanes is the single
// teardown funnel and calls this before closing the PTY, so a pane being
// destroyed cannot have a timer outlive it. deferredRedrawKey re-checks
// liveness itself — this is the cheap half, not the correctness half.
func (p *Pane) StopInput() {
	p.PluginMu.Lock()
	if p.redrawTimer != nil {
		p.redrawTimer.Stop()
		p.redrawTimer = nil
	}
	// Stop() does not wait for a callback that has already fired and is parked
	// on this lock, so the flag is what that callback reads to learn the pane
	// is gone — releasePanes leaves PTY and ExitCode untouched.
	p.inputStopped = true
	p.PluginMu.Unlock()
	// The query tracker's drain goroutine goes with the pane, on the same
	// funnel. After PluginMu, which queryMu is never taken under.
	p.stopQueries()

	p.EnsureInputWriter()
	p.inputStopOnce.Do(func() { close(p.inputDone) })
}

func (p *Pane) inputWriter() {
	for {
		select {
		case <-p.inputDone:
			return
		case in := <-p.inputCh:
			p.writeInput(in)
		}
	}
}

// writeInput performs one queued write and then marks the item drained.
//
// inputWritten counts items that have LEFT the queue, whatever the outcome: a
// nil PTY, a failed write and an item for a replaced child all mean it will
// never reach the child, so a counter that skipped them would stall forever and
// leave the redraw throttle treating every later kick as still-queued.
func (p *Pane) writeInput(in paneInput) {
	defer p.markInputWritten()

	// The PTY and its generation in one span: a restart swaps both together.
	p.PluginMu.Lock()
	pty := p.PTY
	stale := in.run != 0 && in.run != p.ptyGen
	p.PluginMu.Unlock()
	if pty == nil || stale {
		return
	}
	// May block until the child reads or the PTY is closed — both are fine
	// here, on the pane's own goroutine. A close while blocked errors the
	// Write, and the next loop sees inputDone.
	if _, err := pty.Write(in.data); err != nil {
		logger.Debug("pane %s: input write: %v", p.ID, err)
	}
}

// markInputWritten records that one queued item has left the queue, and — when
// that item was the redraw kick — restarts the cooldown from THIS moment.
//
// That second half is what makes the cooldown mean anything. The enqueue stamp
// only bounds how often the daemon hands a kick over; the window claude-code
// measures starts when the byte actually reaches it, which is here. A kick that
// sat in a wedged child's queue for a minute must not let a second one follow
// microseconds behind it.
//
// The stamp only ever moves forward: a write completes after its own enqueue,
// so replacing the enqueue time with the completion time lengthens the window
// rather than shortening it.
func (p *Pane) markInputWritten() {
	n := p.inputWritten.Add(1)

	p.PluginMu.Lock()
	if p.redrawSeq != 0 && n == p.redrawSeq {
		p.lastRedrawAt = time.Now()
	}
	p.PluginMu.Unlock()
}

// releasePanes tears down pane PTYs OFF the session lock, each on its own
// goroutine. Close → cmd.Wait blocks until the child is reaped; doing that
// under sm.mu's write lock starved every reader (snapshot loop, attach,
// tab switch, hook enrichment) when a wedged child refused to die — the
// 2026-06-11/12 daemon wedge. Async close keeps even the calling handler
// responsive.
func releasePanes(panes []*Pane) {
	for _, p := range panes {
		p.StopInput()
		p.PluginMu.Lock()
		pty := p.PTY
		p.PluginMu.Unlock()
		if pty == nil {
			continue
		}
		go func(id string, s apty.Session) {
			if err := s.Close(); err != nil {
				logger.Debug("pane %s: PTY close: %v", id, err)
			}
		}(p.ID, pty)
	}
}

func NewSessionManager(bufSize int) *SessionManager {
	return &SessionManager{
		tabs:     make(map[string]*Tab),
		panes:    make(map[string]*Pane),
		bufSize:  bufSize,
		projects: make(map[string]*Project),
	}
}

func (sm *SessionManager) CreateTab(name string) *Tab {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.createTabLocked(sm.activeProject, name)
}

// createTabLocked builds a tab and registers it with its project. Caller holds
// sm.mu — sm.mu is not reentrant, so this must never take it.
//
// An empty OR unknown projectID resolves to: the active project if it still
// exists, else the first remaining project, else a bootstrapped "Default"
// project. Empty is the fresh-install case — no snapshot to migrate, nobody
// has called CreateProject, so handleAttach (daemon.go:988) creates the
// default Shell tab with activeProject still "". Unknown is a race: a client
// can call CreateTabInProject with a projectID that another connection's
// DestroyProject removed in between. Either way, a tab must always end up in
// a project that exists — one registered to no project is invisible to the
// client, which builds tabs only from project TabIDs.
func (sm *SessionManager) createTabLocked(projectID, name string) *Tab {
	if _, ok := sm.projects[projectID]; projectID == "" || !ok {
		if _, ok := sm.projects[sm.activeProject]; ok {
			projectID = sm.activeProject
		} else if len(sm.projectOrder) > 0 {
			projectID = sm.projectOrder[0]
		} else {
			cwd, _ := os.Getwd()
			p := &Project{
				ID:      "proj-" + uuid.New().String()[:8],
				Name:    "Default",
				RootDir: cwd,
				// Nobody asked for this one — it exists because a tab must
				// belong to a project. Marked so the first project the user
				// names on this daemon can adopt it instead of appearing
				// beside a "Default" they never created.
				Bootstrap: true,
			}
			sm.projects[p.ID] = p
			sm.projectOrder = append(sm.projectOrder, p.ID)
			projectID = p.ID
		}
		sm.activeProject = projectID
	}

	id := "tab-" + uuid.New().String()[:8]
	tab := &Tab{ID: id, Name: name}
	sm.tabs[id] = tab
	sm.tabOrder = append(sm.tabOrder, id)

	if sm.activeTab == "" {
		sm.activeTab = id
	}

	tab.ProjectID = projectID
	if p, ok := sm.projects[projectID]; ok {
		p.TabIDs = append(p.TabIDs, tab.ID)
		if p.ActiveTab == "" {
			p.ActiveTab = tab.ID
		}
	}
	return tab
}

func (sm *SessionManager) DestroyTab(tabID string) error {
	sm.mu.Lock()
	tab, ok := sm.tabs[tabID]
	if !ok {
		sm.mu.Unlock()
		return fmt.Errorf("tab not found: %s", tabID)
	}
	orphans := sm.destroyTabLocked(tab)
	sm.mu.Unlock()
	releasePanes(orphans)
	return nil
}

// DestroyTabIfPanes destroys tabID only while its live panes are still exactly
// the ids in want — the same SET, compared order-insensitively (a reorder
// alone cannot make a tab worth keeping). It reports whether the tab
// was destroyed; a mismatch destroys nothing and is not an error.
//
// It exists for dissolveEmptyTab, which decides from a pane list read in an
// earlier lock hold. Between that read and a plain DestroyTab, another
// client's MovePane or CreatePane can land a pane in the tab — a move that was
// answered OK, or a create whose spawn is still to come — and DestroyTab would
// detach it and kill its process with nobody having asked to destroy anything.
// Checking under the same sm.mu hold as the destroy closes that window. Takes
// no PluginMu under sm.mu; PTYs are released off the lock, as DestroyTab does.
func (sm *SessionManager) DestroyTabIfPanes(tabID string, want []string) (bool, error) {
	sm.mu.Lock()
	tab, ok := sm.tabs[tabID]
	if !ok {
		sm.mu.Unlock()
		return false, fmt.Errorf("tab not found: %s", tabID)
	}
	// LIVE panes, the same filter Panes(tabID) applies to the list the caller
	// captured — a dangling id from a corrupt snapshot must not make the tab
	// impossible to dissolve.
	live := make([]string, 0, len(tab.Panes))
	for _, id := range tab.Panes {
		if _, ok := sm.panes[id]; ok {
			live = append(live, id)
		}
	}
	if !sameStringSet(live, want) {
		sm.mu.Unlock()
		return false, nil
	}
	orphans := sm.destroyTabLocked(tab)
	sm.mu.Unlock()
	releasePanes(orphans)
	return true, nil
}

// sameStringSet reports whether a and b hold the same multiset of strings.
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	count := make(map[string]int, len(a))
	for _, s := range a {
		count[s]++
	}
	for _, s := range b {
		if count[s] == 0 {
			return false
		}
		count[s]--
	}
	return true
}

// destroyTabLocked removes tab and its panes from the session and returns the
// detached panes for the caller to releasePanes AFTER unlocking. Caller holds
// sm.mu (write).
func (sm *SessionManager) destroyTabLocked(tab *Tab) []*Pane {
	tabID := tab.ID

	// Detach panes under the lock; close their PTYs after releasing it
	// (releasePanes) — Close can block on reaping a wedged child.
	var orphans []*Pane
	for _, paneID := range tab.Panes {
		if pane, ok := sm.panes[paneID]; ok {
			orphans = append(orphans, pane)
			delete(sm.panes, paneID)
		}
	}

	// De-register from the owning project before removing the tab. A
	// dangling ID in TabIDs gets persisted and broadcast, and the client
	// then looks up a TabInfo that does not exist.
	//
	// The successor is picked from the OWNING PROJECT's tabs, never from the
	// workspace-wide tabOrder — the same rule DestroyProject states and for the
	// same reason: a global answer hands back a tab belonging to a different
	// project than the one still active, and the client scopes its tab list to
	// the active project's TabIDs alone. Closing project B's active tab would
	// promote project A's, leaving a highlighted tab that is not in the list.
	// Its INDEX is the neighbour that slid into the closed tab's slot, which is
	// how closing a tab behaves everywhere else.
	successor := ""
	if p, ok := sm.projects[tab.ProjectID]; ok {
		idx := indexOfString(p.TabIDs, tabID)
		p.TabIDs = removeString(p.TabIDs, tabID)
		if len(p.TabIDs) > 0 {
			if idx < 0 || idx >= len(p.TabIDs) {
				idx = len(p.TabIDs) - 1
			}
			successor = p.TabIDs[idx]
		}
		if p.ActiveTab == tabID {
			// Empty here is what made the client fall back to the project's
			// FIRST tab rather than a neighbour of the one just closed.
			p.ActiveTab = successor
		}
	}

	delete(sm.tabs, tabID)
	for i, id := range sm.tabOrder {
		if id == tabID {
			sm.tabOrder = append(sm.tabOrder[:i], sm.tabOrder[i+1:]...)
			break
		}
	}

	if sm.activeTab == tabID {
		sm.activeTab = successor
		// Only when the project has no tabs LEFT is there no in-project answer
		// to give, and then any answer is cross-project. recoverEmptyProject
		// runs straight after this and bootstraps the project a tab, so the
		// global fallback is what keeps the daemon from sitting with no active
		// tab at all in the gap.
		if sm.activeTab == "" && len(sm.tabOrder) > 0 {
			sm.activeTab = sm.tabOrder[0]
		}
	}
	return orphans
}

func (sm *SessionManager) CreatePane(tabID string, cwd string) (*Pane, error) {
	return sm.createPane(tabID, cwd, false)
}

func (sm *SessionManager) createPane(tabID, cwd string, treeless bool) (*Pane, error) {
	id := mintPaneID(randomPaneID) // before the lock: it looks at the disk
	sm.mu.Lock()
	defer sm.mu.Unlock()

	tab, ok := sm.tabs[tabID]
	if !ok {
		return nil, fmt.Errorf("tab not found: %s", tabID)
	}

	pane := &Pane{
		ID:        id,
		TabID:     tabID,
		CWD:       cwd,
		OutputBuf: ringbuf.NewRingBuffer(sm.bufSize),
		// This id has just been invented, so any hook record already filed
		// under it belongs to a pane that no longer exists. See Pane.freshID.
		freshID:  true,
		treeless: treeless,
	}

	sm.panes[id] = pane
	tab.Panes = append(tab.Panes, id)
	return pane, nil
}

func randomPaneID() string { return "pane-" + uuid.New().String()[:8] }

// mintPaneID returns an id that no archived session has. An archive entry is
// filed under its pane's id, and archiving a pane replaces the entry with that
// id: a new pane that got it by chance would delete another conversation. Only
// a restore may bring an archived id back.
func mintPaneID(next func() string) string {
	for {
		id := next()
		if _, err := os.Lstat(filepath.Join(config.ArchiveDir(), id)); err != nil {
			return id
		}
	}
}

// NewPane creates a Pane object with a unique ID and ring buffer, but does
// NOT add it to any tab. Use with ReplacePane for atomic swaps.
func (sm *SessionManager) NewPane(cwd string) *Pane {
	id := mintPaneID(randomPaneID)
	return &Pane{
		ID:        id,
		CWD:       cwd,
		OutputBuf: ringbuf.NewRingBuffer(sm.bufSize),
		// Same as CreatePane: a minted id owns no history. See Pane.freshID.
		freshID: true,
	}
}

// ReplacePane atomically swaps an old pane for a new one at the same
// position in the tab's pane list. The old pane's PTY is closed.
func (sm *SessionManager) ReplacePane(oldPaneID string, newPane *Pane) error {
	sm.mu.Lock()
	oldPane, err := sm.replacePaneLocked(oldPaneID, newPane)
	sm.mu.Unlock()
	if err != nil {
		return err
	}
	releasePanes([]*Pane{oldPane})
	return nil
}

// replacePaneLocked is ReplacePane's swap without the lock and without the
// close: the new pane takes the old one's place in the tab's pane list and its
// leaf in the stored tree, and the overlay slot is cleared when the old pane
// held it. Returns the detached old pane for the caller to release AFTER
// unlocking. sm.mu held (write).
func (sm *SessionManager) replacePaneLocked(oldPaneID string, newPane *Pane) (*Pane, error) {
	oldPane, ok := sm.panes[oldPaneID]
	if !ok {
		return nil, fmt.Errorf("pane not found: %s", oldPaneID)
	}

	// Replace in tab's pane list at the same index
	if tab, ok := sm.tabs[oldPane.TabID]; ok {
		for i, id := range tab.Panes {
			if id == oldPaneID {
				tab.Panes[i] = newPane.ID
				break
			}
		}
		// The new pane takes the old leaf: position, orientation and ratio
		// stay (AC-13), in the same hold as the membership swap.
		substituteTreeLocked(tab, oldPaneID, newPane.ID)
		if tab.overlayID == oldPaneID {
			tab.overlayID, tab.overlayKey = "", ""
		}
	}

	newPane.tabIDMu.Lock()
	newPane.TabID = oldPane.TabID
	newPane.tabIDMu.Unlock()
	delete(sm.panes, oldPaneID)
	sm.panes[newPane.ID] = newPane
	return oldPane, nil
}

// paneSlot says where PublishPane puts a pane.
type paneSlot struct {
	TabID string
	// Split inserts the pane into the stored tree next to TargetID, in Dir.
	// An empty TargetID means the tab's first leaf; a tab with no leaves
	// gets the pane as its only leaf.
	Split    bool
	TargetID string
	Dir      layouttree.SplitDir
	// ReplaceID substitutes the pane for this one, in the same slot.
	ReplaceID string
	// OverlayKey makes the pane the tab's overlay: kind + repo (overlayKey).
	OverlayKey string
}

// publishResult reports what PublishPane did.
type publishResult struct {
	// Pane is the pane now in the slot: the new one, or the reused overlay.
	Pane *Pane
	// Reused: the tab's overlay already ran this kind on this repo, so the
	// new pane was NOT published and must not be spawned.
	Reused bool
	// Evicted and Replaced are already detached from the session maps; the
	// caller closes them off-lock (finishDetached).
	Evicted, Replaced *Pane
	LayoutRev         uint64
}

// PublishPane is the one locked step of every pane create (spec 5b §3.3
// step 2): re-check the slot, publish the pane, and change the stored tree,
// in ONE sm.mu hold, so a snapshot or broadcast never sees the pane without
// its place or the place without the pane. p must be unpublished (NewPane).
// Takes no PluginMu: the overlay decision reads the tab's slot, and the
// tree operations read Pane.treeless, both guarded by sm.mu alone.
func (sm *SessionManager) PublishPane(p *Pane, slot paneSlot) (publishResult, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	tab, ok := sm.tabs[slot.TabID]
	if !ok {
		return publishResult{}, fmt.Errorf("no such tab: %s", slot.TabID)
	}
	var res publishResult
	switch {
	case slot.OverlayKey != "":
		if cur, live := sm.panes[tab.overlayID]; live && tab.overlayID != "" {
			if tab.overlayKey == slot.OverlayKey {
				return publishResult{Pane: cur, Reused: true, LayoutRev: tab.LayoutRev}, nil
			}
			sm.detachPaneLocked(tab, cur)
			res.Evicted = cur
		}
		sm.addPaneLocked(tab, p)
		tab.overlayID, tab.overlayKey = p.ID, slot.OverlayKey
	case slot.ReplaceID != "":
		old, live := sm.panes[slot.ReplaceID]
		if !live || old.TabID != tab.ID {
			return publishResult{}, fmt.Errorf("the pane to replace is gone or in another tab")
		}
		if _, err := sm.replacePaneLocked(slot.ReplaceID, p); err != nil {
			return publishResult{}, err
		}
		res.Replaced = old
	case slot.Split:
		if target := slot.TargetID; target != "" {
			if t, live := sm.panes[target]; !live || t.TabID != tab.ID {
				return publishResult{}, fmt.Errorf("the pane to split is gone or in another tab")
			}
		}
		sm.addPaneLocked(tab, p)
		// target "" = first leaf of the normalized tree (insertPaneLocked).
		if !sm.insertPaneLocked(tab, p.ID, slot.TargetID, slot.Dir) {
			sm.detachPaneLocked(tab, p)
			return publishResult{}, fmt.Errorf("the pane to split is not in the tab's layout")
		}
	default:
		sm.addPaneLocked(tab, p)
	}
	res.Pane, res.LayoutRev = p, tab.LayoutRev
	return res, nil
}

// addPaneLocked publishes an unpublished pane into tab. sm.mu held.
func (sm *SessionManager) addPaneLocked(tab *Tab, p *Pane) {
	p.tabIDMu.Lock()
	p.TabID = tab.ID
	p.tabIDMu.Unlock()
	sm.panes[p.ID] = p
	tab.Panes = append(tab.Panes, p.ID)
}

// detachPaneLocked removes a pane from the maps without closing it, and
// clears the overlay slot when it held it. sm.mu held; the caller releases
// the pane off-lock. The stored tree is pruned too, which is a no-op for a
// treeless overlay and for a pane insertPaneLocked refused to place.
func (sm *SessionManager) detachPaneLocked(tab *Tab, p *Pane) {
	tab.Panes = removeString(tab.Panes, p.ID)
	delete(sm.panes, p.ID)
	pruneTreeLocked(tab, p.ID)
	if tab.overlayID == p.ID {
		tab.overlayID, tab.overlayKey = "", ""
	}
}

// ErrPaneNotFound is returned by DestroyPane for a pane the session no longer
// holds. A sentinel rather than a bare message because for an OVERLAY that is a
// normal outcome, not a failure: the retention sweep destroys the pane and the
// child's exit callback arrives afterwards, and reporting it as an error puts a
// failure line on a success path in a log triage starts from.
var ErrPaneNotFound = errors.New("pane not found")

func (sm *SessionManager) DestroyPane(paneID string) error {
	sm.mu.Lock()

	pane, ok := sm.panes[paneID]
	if !ok {
		sm.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrPaneNotFound, paneID)
	}

	if tab, ok := sm.tabs[pane.TabID]; ok {
		for i, id := range tab.Panes {
			if id == paneID {
				tab.Panes = append(tab.Panes[:i], tab.Panes[i+1:]...)
				break
			}
		}
		pruneTreeLocked(tab, paneID)
		if tab.overlayID == paneID {
			tab.overlayID, tab.overlayKey = "", ""
		}
	}

	delete(sm.panes, paneID)
	sm.mu.Unlock()
	releasePanes([]*Pane{pane})
	return nil
}

// movePaneResult reports what MovePane did, so the handler can tell an
// ordinary no-op (already there) from the ways a move can fail to apply.
type movePaneResult int

const (
	movePaneMoved movePaneResult = iota
	movePaneNoop                 // already in that tab
	movePaneUnknownPane
	movePaneUnknownTab
	movePaneTemplatePending // source or target is a template tab not yet laid out
)

// MovePane moves paneID to the END of tabID's pane list, on THIS daemon only.
// It returns the SOURCE tab id so the caller can dissolve it if the move
// emptied it.
//
// BOTH sides of the link are written, as MoveTab writes both sides of a
// tab's: the source's Panes loses the id, the target's gains it, and
// Pane.TabID follows — under tabIDMu as well as sm.mu, because every reader
// outside this lock reads it through CurrentTabID. The pane itself (process,
// output buffer, CWD, session ids, worktree, sandbox) is untouched, and so is
// everything else but the two layout trees: the source tree loses the pane,
// the target tree (when it has one) gains it by layouttree.PlaceMoved, each
// with its own LayoutRev bump; clients adopt both and send nothing (spec 5b
// §3.2). The daemon has no active-pane state.
//
// A template tab that no client has laid out yet is refused on either side:
// the client builds its tree from Tab.Panes (applyTemplateLayout), so a pane
// leaving or joining one before that happens changes the tree the template
// builds.
//
// An unknown source tab (a corrupt snapshot) changes only the target side.
// Nothing here closes a PTY, so it runs entirely under sm.mu.
func (sm *SessionManager) MovePane(paneID, tabID string) (from string, res movePaneResult) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	pane, ok := sm.panes[paneID]
	if !ok {
		return "", movePaneUnknownPane
	}
	dst, ok := sm.tabs[tabID]
	if !ok {
		return "", movePaneUnknownTab
	}
	if pane.TabID == tabID {
		return "", movePaneNoop
	}

	from = pane.TabID
	src := sm.tabs[from]
	if (src != nil && src.TemplateLayout != "" && len(src.Layout) == 0) ||
		(dst.TemplateLayout != "" && len(dst.Layout) == 0) {
		return "", movePaneTemplatePending
	}

	if src != nil {
		// Order-preserving, and a copy rather than an in-place shift.
		src.Panes = removeString(src.Panes, paneID)
		pruneTreeLocked(src, paneID)
		if src.overlayID == paneID {
			src.overlayID, src.overlayKey = "", ""
		}
	}
	if indexOfString(dst.Panes, paneID) < 0 {
		dst.Panes = append(dst.Panes, paneID)
	}
	if !pane.treeless {
		sm.placeMovedLocked(dst, paneID)
	}
	pane.tabIDMu.Lock()
	pane.TabID = tabID
	pane.tabIDMu.Unlock()
	return from, movePaneMoved
}

func (sm *SessionManager) Tabs() []*Tab {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	tabs := make([]*Tab, 0, len(sm.tabOrder))
	for _, id := range sm.tabOrder {
		tabs = append(tabs, sm.tabs[id])
	}
	return tabs
}

func (sm *SessionManager) Tab(id string) *Tab {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.tabs[id]
}

// TabProjectID reads a tab's owning project under the session lock. It
// exists because Tab(id) hands back the LIVE *Tab pointer, and MoveTab and
// MergeProjects both write tab.ProjectID under sm.mu.Lock() from a
// different goroutine — so `d.session.Tab(id).ProjectID` after the call
// returns is an unsynchronized read racing those writers, exactly the shape
// SnapshotState's own doc comment calls out for reading Panes/Layout off a
// live *Tab. Reports false for an unknown tab, same as Tab(id) == nil.
func (sm *SessionManager) TabProjectID(id string) (string, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	tab, ok := sm.tabs[id]
	if !ok {
		return "", false
	}
	return tab.ProjectID, true
}

// TabLayoutRev is a tab's stored-tree revision, 0 for an unknown tab.
func (sm *SessionManager) TabLayoutRev(id string) uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if tab, ok := sm.tabs[id]; ok {
		return tab.LayoutRev
	}
	return 0
}

func (sm *SessionManager) Panes(tabID string) []*Pane {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	tab, ok := sm.tabs[tabID]
	if !ok {
		return nil
	}

	panes := make([]*Pane, 0, len(tab.Panes))
	for _, id := range tab.Panes {
		if pane, ok := sm.panes[id]; ok {
			panes = append(panes, pane)
		}
	}
	return panes
}

func (sm *SessionManager) Pane(id string) *Pane {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.panes[id]
}

// AllPanes returns every pane across every tab, in no particular order. For
// a single tab's panes in tab order, use Panes(tabID) instead — this exists
// for daemon-wide sweeps (idle overlay eviction) that have no tab to scope
// to. Copies the map into a slice under RLock; the map itself is never
// exposed.
func (sm *SessionManager) AllPanes() []*Pane {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	panes := make([]*Pane, 0, len(sm.panes))
	for _, p := range sm.panes {
		panes = append(panes, p)
	}
	return panes
}

func (sm *SessionManager) ActiveTabID() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.activeTab
}

// UpdateTab applies a rename and/or colour change under sm.mu. Returns false
// when the tab does not exist. Semantics are EXACTLY the former
// handleUpdateTab's:
//
//	name != ""                  → Name = name
//	color != ""                 → Color = color
//	else clearColor || name=="" → Color = ""   (explicit clear, or the legacy
//	                                            "only an empty color sent" heuristic)
//
// Mutating through sm.mu (rather than the live *Tab handleUpdateTab used to
// write through unlocked) is the fix: SnapshotState copies *tab under
// sm.mu.RLock, so an unlocked write here is a data race against every
// snapshot and broadcast in flight.
func (sm *SessionManager) UpdateTab(tabID, name, color string, clearColor bool) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	tab, ok := sm.tabs[tabID]
	if !ok {
		return false
	}
	if name != "" {
		tab.Name = name
	}
	if color != "" {
		tab.Color = color
	} else if clearColor || name == "" {
		tab.Color = ""
	}
	return true
}

// SetTabLayout stores a client's tree for a tab under sm.mu, gated by a
// compare-and-store on baseRev: nil accepts unconditionally (an older client,
// or one that has not adopted revisions yet), a value equal to the tab's
// current LayoutRev accepts, and anything else is refused (layoutStale) with
// NO write at all — not to Layout, not to LayoutRev. An accepted write is
// validated first (validLayoutLocked): it can never store a dead, foreign,
// overlay or repeated leaf, and it gains any live pane it lacks. An accepted
// write bumps LayoutRev, which is the new base the caller's NEXT update
// carries. handleUpdateLayout used to write tab.Layout through the live
// pointer with no lock, racing SnapshotState's copy — the handleUpdateTab
// shape #229 fixed.
func (sm *SessionManager) SetTabLayout(tabID string, layout json.RawMessage, baseRev *uint64) layoutWrite {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	tab, ok := sm.tabs[tabID]
	if !ok {
		return layoutNoTab
	}
	if baseRev != nil && *baseRev != tab.LayoutRev {
		return layoutStale
	}
	tab.Layout = sm.validLayoutLocked(tab, layout)
	tab.LayoutRev++
	settleTemplateLocked(tab)
	return layoutStored
}

func (sm *SessionManager) SwitchTab(tabID string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	tab, ok := sm.tabs[tabID]
	if !ok {
		return
	}
	sm.activeTab = tabID
	// Without this the client re-derives activeTab from an always-empty
	// Project.ActiveTab on every broadcast and snaps back to tab 1.
	if p, ok := sm.projects[tab.ProjectID]; ok {
		p.ActiveTab = tabID
	}
}

// ReorderTab moves the tab with tabID to ordinal newIdx within its OWN
// project. The tab bar renders one project's tabs and nothing else, so a drag
// can only ever reorder within a project and newIdx is a PROJECT-relative
// ordinal. newIdx is clamped to that project's bounds; out-of-range values
// silently snap to the nearest valid slot rather than erroring, so a stale TUI
// doesn't have to race the daemon for an authoritative tab count.
//
// Project.TabIDs is the half that must move. The client rebuilds each
// project's tab list from it, so a slide that touched only sm.tabOrder was
// undone by the very broadcast it triggered — the drag snapped back, and
// nothing was persisted either, since the snapshot writes tab_ids too.
//
// sm.tabOrder is RE-ANCHORED rather than slid by the same index: it is the
// global list, in which a project-relative ordinal means nothing. Reinserting
// the tab beside its new project neighbour leaves every other project's tabs
// exactly where they were and keeps daemon-side iteration (Tabs(), list_tabs,
// the snapshot's tabs array) agreeing with what the user sees.
//
// A tab whose project is unknown — or whose project does not list it — falls
// back to the pre-project behaviour and slides the global order directly.
//
// Returns true when the order actually changed (caller decides whether to
// snapshot/broadcast).
func (sm *SessionManager) ReorderTab(tabID string, newIdx int) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	tab, ok := sm.tabs[tabID]
	if !ok {
		return false
	}
	p, ok := sm.projects[tab.ProjectID]
	if !ok || indexOfString(p.TabIDs, tabID) < 0 {
		return slideString(sm.tabOrder, tabID, newIdx)
	}
	if !slideString(p.TabIDs, tabID, newIdx) {
		return false
	}
	sm.tabOrder = reanchorTab(sm.tabOrder, p.TabIDs, tabID)
	return true
}

// RestoreTab inserts a pre-built tab and its panes into the session.
// Used during workspace restore from disk. All insertions happen under
// a single lock hold to prevent orphaned panes.
func (sm *SessionManager) RestoreTab(tab *Tab, panes []*Pane) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.tabs[tab.ID] = tab
	sm.tabOrder = append(sm.tabOrder, tab.ID)

	for _, pane := range panes {
		sm.panes[pane.ID] = pane
	}
}

// RestoreProjects installs a pre-built project set loaded from disk (or
// synthesized by migrateToDefaultProject), mirroring RestoreTab. Order in
// projects becomes projectOrder. activeProject is adopted only when
// non-empty, so a caller that has nothing to restore (fresh workspace)
// cannot clobber a project already created earlier in startup.
func (sm *SessionManager) RestoreProjects(projects []*Project, activeProject string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	for _, p := range projects {
		sm.projects[p.ID] = p
		sm.projectOrder = append(sm.projectOrder, p.ID)
	}
	if activeProject != "" {
		sm.activeProject = activeProject
	}
}

// SnapshotState returns a consistent view of the entire session state under
// a single RLock hold. This prevents torn reads when tabs/panes are
// created or destroyed concurrently.
//
// projects/activeProject ride this SAME lock hold rather than a second call
// to Projects()/ActiveProject() — a nested RLock on this goroutine could
// deadlock behind a writer parked between the two acquisitions (the
// oscillation hazard noted at daemon.go's snapshot()).

func (sm *SessionManager) SnapshotState() (activeTab string, tabs []*Tab, panesByTab map[string][]*Pane, projects []Project, activeProject string) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.snapshotStateLocked()
}

// sessionView is one consistent read of everything a workspace-state frame
// and workspace.json take from the session: SnapshotState's five values plus
// the group and recent-folder lists.
type sessionView struct {
	activeTab     string
	tabs          []*Tab
	panesByTab    map[string][]*Pane
	projects      []Project
	activeProject string
	groups        []string
	recent        []string
}

// SnapshotView is SnapshotState plus the shared lists, all under ONE sm.mu
// hold. The frame builders read only this. With the lists taken in a second
// hold, a rename landing between the two sent a frame whose projects named
// the old group while its list held only the new one — and every client
// then kept an empty group under the old name for good, since that name
// vanished from a list in a frame that still used it.
func (sm *SessionManager) SnapshotView() sessionView {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var v sessionView
	v.activeTab, v.tabs, v.panesByTab, v.projects, v.activeProject = sm.snapshotStateLocked()
	v.groups, v.recent = sm.sharedLocked()
	return v
}

// snapshotStateLocked is SnapshotState's body. Caller holds sm.mu.
func (sm *SessionManager) snapshotStateLocked() (activeTab string, tabs []*Tab, panesByTab map[string][]*Pane, projects []Project, activeProject string) {
	activeTab = sm.activeTab
	tabs = make([]*Tab, 0, len(sm.tabOrder))
	panesByTab = make(map[string][]*Pane)

	for _, id := range sm.tabOrder {
		tab := sm.tabs[id]
		// COPY, for the same reason the projects loop below copies — and this
		// one was missing it, which made the doc comment above a promise this
		// function did not keep.
		//
		// Returning the live *Tab lets every caller read tab.Panes AFTER the
		// unlock (workspaceStateFromSnapshot, snapshot, search, the memory
		// report, list_tabs all do), racing any concurrent CreatePane doing
		// `tab.Panes = append(...)`. Two clients attaching at once is enough:
		// each conn dispatches on its own goroutine, so one attach builds the
		// default workspace while the other builds workspace state. Caught by
		// CI's race detector, reproduced by
		// TestSnapshotState_TabPanesDoNotRaceConcurrentCreatePane.
		//
		// Panes and Layout are the reference fields; Layout is an opaque
		// json.RawMessage that handleUpdateLayout REPLACES rather than edits in
		// place, so aliasing it is safe, but it is copied anyway so the
		// returned Tab shares nothing at all.
		cp := *tab
		cp.Panes = append([]string(nil), tab.Panes...)
		cp.Layout = append(json.RawMessage(nil), tab.Layout...)
		tabs = append(tabs, &cp)

		tabPanes := make([]*Pane, 0, len(tab.Panes))
		for _, pid := range tab.Panes {
			if pane, ok := sm.panes[pid]; ok {
				tabPanes = append(tabPanes, pane)
			}
		}
		panesByTab[id] = tabPanes
	}

	// Same COPY discipline as Projects(): a caller holding this slice past
	// the unlock must not be able to race UpdateProject mutating Name/RootDir.
	projects = make([]Project, 0, len(sm.projectOrder))
	for _, id := range sm.projectOrder {
		p, ok := sm.projects[id]
		if !ok {
			continue
		}
		cp := *p
		cp.TabIDs = append([]string(nil), p.TabIDs...)
		projects = append(projects, cp)
	}
	activeProject = sm.activeProject
	return
}

// paneSourceAdapter adapts *Pane to the memreport.PaneSource interface
// so the collector can read pane memory without importing daemon.
type paneSourceAdapter struct{ p *Pane }

// Snapshot fills a PaneSourceSnapshot under a single PluginMu acquisition
// so the GoHeap / PID / Alive trio is layer-consistent. ID and the OutputBuf
// pointer are immutable after pane creation, so they are read outside the
// lock; TabID has its own leaf lock (tabIDMu), since MovePane rewrites it.
// OutputBuf.Len() is safe outside PluginMu because the ringbuf has its own
// internal mutex protecting its length.
func (a paneSourceAdapter) Snapshot() memreport.PaneSourceSnapshot {
	s := memreport.PaneSourceSnapshot{
		PaneID: a.p.ID,
		TabID:  a.p.CurrentTabID(),
	}
	if a.p.OutputBuf != nil {
		s.HeapBytes += uint64(a.p.OutputBuf.Len())
	}
	a.p.PluginMu.Lock()
	defer a.p.PluginMu.Unlock()
	s.HeapBytes += uint64(len(a.p.GhostSnap))
	for k, v := range a.p.PluginState {
		s.HeapBytes += uint64(len(k) + len(v))
	}
	if a.p.PTY != nil {
		s.PID = a.p.PTY.Pid()
	}
	s.Alive = a.p.ExitCode == nil
	return s
}

// PaneSources returns an adapter per live pane. Implements
// memreport.PaneLister. Callers must not retain the returned slice beyond
// a single collection cycle.
func (sm *SessionManager) PaneSources() []memreport.PaneSource {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make([]memreport.PaneSource, 0, len(sm.panes))
	for _, p := range sm.panes {
		out = append(out, paneSourceAdapter{p: p})
	}
	return out
}
