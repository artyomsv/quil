package tui

import (
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"

	"github.com/artyomsv/quil/internal/changelog"
	"github.com/artyomsv/quil/internal/claudesessions"
	"github.com/artyomsv/quil/internal/clipboard"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/keymap"
	"github.com/artyomsv/quil/internal/kubediscover"
	"github.com/artyomsv/quil/internal/logger"
	"github.com/artyomsv/quil/internal/memreport"
	"github.com/artyomsv/quil/internal/notify"
	"github.com/artyomsv/quil/internal/plugin"
)

// chromeHeight is the vertical space consumed by tab bar (1) + status bar (1).
const chromeHeight = 2

// Minimum terminal dimensions for rendering.
const (
	minTermWidth  = 40
	minTermHeight = 10
)

// Messages from daemon
type PaneOutputMsg struct {
	PaneID     string
	Data       []byte
	Ghost      bool
	Generation uint64
}

type WorkspaceStateMsg struct {
	ActiveTab string
	Tabs      []TabInfo
	Panes     []PaneInfo
	// Projects is the sending daemon's project grouping, in its own order;
	// ActiveProject is the project that daemon considers current. A broadcast
	// is the FULL state of ONE daemon, so both describe that daemon only.
	Projects      []ProjectInfo
	ActiveProject string
	// Dest is the destination this broadcast arrived on — client-side only,
	// empty for the local daemon. It has to ride the message because
	// listenForMessages returns the parsed state directly as the tea.Msg, so
	// Update, not the parse site, is where applyWorkspaceState is called.
	Dest string
	// Update is the daemon's announced newer release (nil when up to date).
	Update *ipc.UpdateInfo
	// SizeMaster is this destination's size-master client id, or "" when it
	// has none. Clients is the number of clients currently attached to it
	// (bridges excluded). Both ride every broadcast (buildWorkspaceState),
	// which is what keeps Model.sizeMaster/clientCount current with no
	// dedicated round trip — see isFollower.
	SizeMaster string
	Clients    int
	// DaemonLimited is true when this destination's daemon runs outside its
	// desktop session (Windows session 0): no saved credentials, no visible
	// windows. See daemon.Daemon.limited.
	DaemonLimited bool
	// Rev and RunID number this frame within its daemon's process lifetime —
	// 0/"" from an older daemon that numbers nothing. See acceptStateRev.
	Rev   uint64
	RunID string
	// SharedData: this destination's daemon owns groups, recent folders and
	// notes. Groups is its group-name list; RecentCWDs its recent folders,
	// most recent first. Absent from an older daemon.
	SharedData bool
	Groups     []string
	RecentCWDs []string
}

// ProjectInfo is one daemon-side project as broadcast. TabIDs carries the
// project's own tab ORDER — the tab bar renders it verbatim — and ActiveTab is
// the tab that project was last left on (the daemon keeps it in sync with the
// global active tab for the active project, so it needs no special casing).
type ProjectInfo struct {
	ID        string
	Name      string
	RootDir   string
	TabIDs    []string
	ActiveTab string
	// Bootstrap is the daemon saying it invented this project rather than a
	// user naming it — see daemon.Project.Bootstrap. It is what makes naming a
	// project on a fresh host adopt the host's tabs instead of leaving a
	// "Default" beside them.
	Bootstrap bool
	// Group is the daemon's group name for this project, "" = ungrouped.
	Group string
}

type TabInfo struct {
	ID   string
	Name string
	// ProjectID is the owning project as the TAB records it. Project.TabIDs is
	// what a rebuild iterates; this is the tab's own answer to the same
	// question, used to reject a stale TabIDs entry that would otherwise build
	// one TabModel into two projects at once.
	ProjectID      string
	Color          string
	Panes          []string
	Layout         json.RawMessage
	TemplateLayout string
	TemplateMain   string
	// LayoutRev is the daemon's revision of Layout: bumped on every stored
	// write, 0 for a tab no client has described. See layoutsync.go.
	LayoutRev uint64
}

type PaneInfo struct {
	ID    string
	TabID string
	CWD   string
	Name  string
	Type  string
	Muted bool
	Eager bool
	// PinnedAttention is the user's "don't let me forget" mark. Daemon-owned
	// like Muted, so it survives a TUI restart and reads the same on every
	// client attached to that daemon.
	PinnedAttention bool
	// MarkedForDeletion is the user's "done with this pane" mark, daemon-owned
	// for the same reasons as PinnedAttention and mutually exclusive with it
	// (the daemon enforces that, so both fields here are simply reported).
	MarkedForDeletion bool
	// Unseen is the daemon's copy of this client's own "work finished while
	// you were not looking" mark. It seeds a pane the client sees for the
	// first time (a TUI restart) and is otherwise ignored: the client owns the
	// live value, and reports every change back so the copy stays current.
	Unseen  bool
	Overlay bool
	// NoteRev is the daemon's monotonic note version for this pane. A delete
	// bumps it rather than resetting it, so 0 means only "never had a note",
	// never "no note right now".
	NoteRev      uint64
	Pending      bool // deferred restore — not yet lazy-spawned
	SessionID    string
	HistoryLines int
	// MouseTracking/MouseSGR are daemon-authoritative (scanned from the PTY
	// stream): the child app has enabled mouse tracking, so wheel events
	// should be forwarded to it. Mirrored onto PaneModel for the wheel handler.
	MouseTracking bool
	MouseSGR      bool
	// BracketedPaste is daemon-authoritative (scanned from the PTY stream):
	// the child app has enabled bracketed paste (?2004), so pasted text should
	// be wrapped in \x1b[200~/\x1b[201~ markers. Mirrored onto PaneModel for
	// the paste paths.
	BracketedPaste bool
	// Git state is daemon-authoritative and broadcast-only: the daemon holds
	// the disk the repository lives on, which is the whole point when that
	// daemon is on another machine. GitUpstream distinguishes "in sync" from
	// "nothing to compare against" — without it, 0/0 would claim the first
	// when it means the second.
	// SpawnError explains why a pane has no process — today, a worktree-owned
	// pane whose directory is gone. Daemon-authoritative and runtime-only.
	SpawnError string
	// PreparingWorktree names the branch a `git worktree add` is checking out
	// for the pane that will replace this one. Daemon-authoritative and
	// runtime-only, like SpawnError beside it — and mutually exclusive with it,
	// since the daemon clears one as it writes the other.
	PreparingWorktree string
	// FixLabel is the label of the plugin fix running in the pane, empty
	// otherwise. Daemon-authoritative and runtime-only like the two above: a
	// daemon that dies mid-fix restores the pane with no stale label.
	FixLabel string
	// Exited says the pane's child exited and nothing replaced it: a fix
	// that failed, as opposed to one whose restart is starting. RunGen is
	// that child's output generation (0 from an older daemon).
	Exited      bool
	RunGen      uint64
	GitBranch   string
	GitDetached bool
	GitWorktree bool
	// GitWorktreeName names the linked worktree the pane's CWD is in. Derived
	// daemon-side: path separators belong to the machine holding the disk, so
	// a Windows daemon's path split by a Linux client's filepath.Base returns
	// the whole string.
	GitWorktreeName string
	GitUpstream     bool
	GitAhead        int
	GitBehind       int
	GitStale        bool
	// GitChildRepos is how many direct child checkouts the git fields
	// summarise, for a pane whose folder is not a checkout itself; 0 when
	// the folder is one. With GitBranch empty it is what the row shows.
	GitChildRepos int
	// PRNumber/PRStatus/PRStale are the branch's pull request as the daemon's
	// gh probe last saw it; 0 means none known. Status is a closed set the
	// row maps to a color, anything unknown rendering as open.
	PRNumber int
	PRStatus string
	PRStale  bool
	// WorktreeOwned marks a pane this daemon created a linked worktree for.
	// GitWorktree beside it says only that the CWD is IN one, which a pane the
	// user made by hand also satisfies — the close dialog offers deletion on
	// this field alone, because the offer is a claim that the checkout is
	// Quil's to remove.
	WorktreeOwned bool
	// WorktreePath is the directory git created for this pane, as the daemon
	// recorded it at creation. The close dialog prices and names THIS, never
	// CWD: CWD is rewritten by OSC 7 on every `cd`, so pricing it would show
	// the user one worktree's dirty count while the daemon deleted another.
	// Empty for a pane restored from a snapshot older than the field, which is
	// what makes such a pane un-offerable on both sides.
	WorktreePath string
	// SandboxKind is sandboxKindDocker, sandboxKindSbx or "" (not sandboxed),
	// derived from the daemon's sandbox_image / sandbox_backend.
	SandboxKind string
	// Model/ContextTokens are daemon-authoritative (extracted from hook event
	// data at turn boundaries): the model id and context-window token count of
	// the pane's last completed AI turn. Empty/zero for non-AI panes.
	Model         string
	ContextTokens int64
	// Cols/Rows are the last resize payload the daemon ACCEPTED for this pane
	// (daemon.Pane.Cols/Rows, written only by handleResizePane). They are the
	// same quantity resizeAllPanes computes, which is what lets the broadcast
	// stand in for a client-side "what did I last send" cache: a pane whose
	// reported size already equals the one we would send needs no frame.
	// Zero means the daemon has never applied a size — always send then.
	Cols uint16
	Rows uint16
	// SizeSeq numbers Cols/Rows among every size the daemon announced for
	// this pane (daemon Pane.colsSeq). A pane_sizes frame carries the same
	// counter, so a broadcast built before a resize was recorded — older
	// Cols/Rows, lower SizeSeq — cannot undo the frame a follower already
	// applied. 0 from a daemon that predates it: always adopted.
	SizeSeq uint64
}

// paneSettleRepaintMsg fires shortly after a pane's first live output and
// forces a full repaint. The child reflows its UI right after the daemon's
// spawn-time resize kick; when the host terminal disagrees with the renderer
// about glyph widths (Claude Code's logo on Windows fonts), that redraw
// leaves stale cells only a full repaint clears.
type paneSettleRepaintMsg struct{}

// sizePollMsg fires on a fixed interval and re-queries the terminal size.
// conhost coalesces/drops WINDOW_BUFFER_SIZE_EVENTs during rapid resize →
// maximize, so the final WindowSizeMsg can simply never arrive; the poll
// closes the gap. Unchanged sizes no-op in the WindowSizeMsg handler.
type sizePollMsg struct{}

// sizePollInterval balances recovery latency against poll cost (one
// terminal-size query per tick — a single syscall).
const sizePollInterval = 1 * time.Second

func sizePollTick() tea.Cmd {
	return tea.Tick(sizePollInterval, func(time.Time) tea.Msg { return sizePollMsg{} })
}

// sizePollProbe runs the conhost grid fixup (no-op off Windows / when the
// grid already fits) and then asks Bubble Tea to re-query the terminal
// size. One command instead of a batch so the fixup is guaranteed to run
// before the query.
func sizePollProbe() tea.Msg {
	fixupConsoleGrid()
	return tea.RequestWindowSize()
}

// resizeTickMsg fires after the debounce delay; seq tracks freshness.
type resizeTickMsg struct {
	seq int
}

// PluginErrorMsg is received when the daemon detects a plugin error pattern,
// or the plugin's update notice. Dest is the destination it arrived on
// (msg.Origin; empty for the local daemon), so the dialog's replies go back
// to the daemon that owns the pane. Fixes and Update are absent from an
// older daemon, which gives today's text-only dialog (pluginfix.go).
type PluginErrorMsg struct {
	PaneID  string
	Dest    string
	Title   string
	Message string
	Plugin  string
	Fixes   []ipc.PluginFixInfo
	Update  *ipc.PluginUpdateInfo
}

// setActivePaneMsg is sent when MCP requests focus on a specific pane.
type setActivePaneMsg struct {
	PaneID string
}

// paneSizesMsg carries a daemon's pane_sizes frame: the sizes its master just
// applied, sent to this follower BEFORE the PTY resize, so it precedes the
// child's repaint on the same ordered connection. dest is the frame's Origin
// — sizes describe one daemon's panes and nobody else's.
type paneSizesMsg struct {
	dest  string
	sizes []ipc.ResizePanePayload
}

// paneEventMsg delivers a notification event from the daemon.
type paneEventMsg ipc.PaneEventPayload

// eventDismissedMsg is the daemon's broadcast that a notification was
// dismissed (event_dismissed, spec §8.4), reaching every attached client —
// this client's own dismissal included. dest is the daemon that sent it:
// DismissByID removes one card by id, and a dismiss-all (empty eventID)
// removes only that daemon's cards from the shared sidebar list.
type eventDismissedMsg struct {
	dest    string
	eventID string // "" = dismiss every card
}

// paneSeenMsg is the daemon's broadcast that a pane's unseen mark was cleared
// by SOME attached client (pane_seen, spec §8.4). This client clears its own
// local copy of the mark and reports nothing back — reporting would echo the
// clear it was just told about, forever.
type paneSeenMsg struct {
	dest   string
	paneID string
}

// pasteRefreshMsg triggers a re-render after paste so the cursor updates.
type pasteRefreshMsg struct{}

// clipboardPastedMsg carries text read from the system clipboard back to the
// Update goroutine. Reading the clipboard blocks, so it must happen in a
// tea.Cmd — but the resulting PTY write must NOT, or paste becomes a second
// producer racing the keystroke path into inputCh (and reads pane/dest state
// off its owning goroutine). The Cmd therefore does I/O only and returns this;
// Update does the enqueue. See enqueueInput.
//
// paneID is the pane that was active when the user ASKED to paste, captured on
// the Update goroutine at that moment. Resolving the target at completion time
// instead would deliver into whatever pane happened to be active by then —
// clipboard contents are exactly the payload you least want landing in the
// wrong pane, and the image path (DIB decode → PNG encode → disk write) leaves
// a wide enough window to switch panes in.
//
// KNOWN AND DELIBERATE: the paste enters the queue when the READ finishes, so a
// key typed during a slow read is queued ahead of it. Closing that would mean
// reserving the paste's slot at request time, which makes a slow clipboard read
// head-of-line block every keystroke behind it — trading a rare, self-inflicted
// interleave for a visible freeze of the whole input stream on the image path.
// The pane binding above is the half that actually matters, because delivering
// to the wrong pane is silent while a mis-ordered paste is not.
//
// passthrough is set when the clipboard gave Quil nothing to paste — no text
// and no image it could read. Update then sends the raw Ctrl+V byte instead
// (pasteKeyByte), so the app in the pane can run its OWN paste: Claude Code
// reads an image off the clipboard itself on Ctrl+V (#261).
type clipboardPastedMsg struct {
	text        string
	paneID      string
	passthrough bool
}

// pasteKeyByte is Ctrl+V as a terminal sends it (SYN, 0x16).
const pasteKeyByte = "\x16"

// sidebarTickMsg triggers a periodic sidebar re-render to update relative timestamps.
type sidebarTickMsg struct{}

// PaneRef stores a pane location for navigation history. ProjectID names the
// project the location was recorded under — a bare TabIndex is only
// meaningful relative to ITS OWN project's tab list, so restoring one
// without first resolving the project it belongs to can reinterpret it
// against whichever project happens to be active at pop time.
type PaneRef struct {
	ProjectID string
	TabIndex  int
	PaneID    string
}

// highlightPaneMsg triggers an orange border highlight on a pane for MCP interactions.
type highlightPaneMsg struct {
	PaneID string
}

// clearHighlightMsg clears the orange border highlight after the timer expires.
// Seq must match the pane's current sequence to avoid clearing a renewed highlight.
type clearHighlightMsg struct {
	PaneID string
	Seq    int
}

// spinnerTickMsg advances the resuming spinner animation for a pane.
type spinnerTickMsg struct {
	paneID string
	frame  int
}

// workSpinnerTickMsg advances the shared work-in-progress spinner animation.
type workSpinnerTickMsg struct{}

// dialogPasteMsg delivers clipboard content to the active dialog input field.
type dialogPasteMsg string

var tabColors = []string{
	"",    // default (no custom color)
	"1",   // red
	"2",   // green
	"3",   // yellow
	"4",   // blue
	"5",   // magenta
	"6",   // cyan
	"208", // orange
}

// tabColorLabel names a tabColors entry for the tab context menu's colour
// list. Every tabColors value MUST have a name here — pinned by
// TestTabColorLabel_CoversThePalette — or a colour row silently renders "".
func tabColorLabel(c string) string {
	switch c {
	case "":
		return "Default"
	case "1":
		return "Red"
	case "2":
		return "Green"
	case "3":
		return "Yellow"
	case "4":
		return "Blue"
	case "5":
		return "Magenta"
	case "6":
		return "Cyan"
	case "208":
		return "Orange"
	}
	return ""
}

type dialogScreen int

const (
	dialogNone dialogScreen = iota
	dialogAbout
	dialogSettings
	dialogShortcuts
	dialogConfirm
	dialogCreatePane
	dialogCreatePaneSetup
	dialogPluginError
	dialogInstanceForm
	dialogPlugins
	dialogTOMLEditor
	dialogLogViewer
	dialogDisclaimer
	dialogPluginMigration
	dialogProcesses
	dialogGitRepoPick // Alt+G repo picker (Task 12 fills handler/render)
	dialogCommandHistory
	dialogUpdateNotice
	dialogCommandPalette
	dialogProjectNew     // Alt+Shift+N: create a project (Task 13)
	dialogProjectRename  // sidebar context menu: rename a project (Task 13)
	dialogProjectPick    // Alt+P: fuzzy project picker (Task 14)
	dialogWhatsNew       // post-upgrade highlights; also F1 → What's New
	dialogNotifySettings // F1 → Settings → Notifications: toasts + sidebar event groups
	dialogNewTemplate
	dialogTabPick   // pane context menu's "Move to tab…" picker — see tabpicker.go
	dialogGroupName // New group… / Rename group name editor — see projectgroups_input.go
	// F1 → Settings → Sandbox: the Ctrl+N sandbox defaults — see
	// dialog_sandboxsettings.go
	dialogSandboxSettings
	// F1 → Settings → Keys: preset and prefix, applied live — see
	// dialog_keysettings.go
	dialogKeySettings

	// agentwt_dialog.go
	dialogAgentWorktrees

	// archive_dialog.go
	dialogArchive
)

// tuiClient is the subset of *ipc.Client the TUI uses on the Model. Defined
// at the consumer (here) so tests can inject a fake — e.g. for the Stop-
// daemon confirm — without depending on a real Unix socket. *ipc.Client
// satisfies this interface, so the assignment in NewModel needs no change.
type tuiClient interface {
	Send(*ipc.Message) error
	Receive() (*ipc.Message, error)
}

// Client is the exported spelling of tuiClient, so callers outside this package
// can write a RedialFunc: cmd/quil builds the reconnect dialer and cannot name
// an unexported type.
//
// An alias rather than a second interface declaration — the two are the same
// type, so no conversion exists at any boundary and the internal name stays
// the one used throughout this file.
type Client = tuiClient

type Model struct {
	templateUI templateDialogState
	// projects owns every tab. There is no flat tab list: activeProject
	// selects the project, and that project's own activeTab selects the tab
	// within it, so switching projects restores the tab each was left on.
	projects      []*ProjectModel
	activeProject int
	// prevProject is the ID of the project switchProject moved AWAY from —
	// the bounce target for the last-project toggle.
	//
	// An ID, not an index. m.projects is rebuilt on every broadcast and can
	// legitimately grow, shrink or (for a brand-new project) gain an entry at
	// the end, so an index survives as a NUMBER while silently coming to mean
	// a different project — and Alt+O would then move the user to another
	// daemon's work without touching a key that says so. An ID that no longer
	// resolves is a visible no-op, which is the honest failure.
	prevProject string
	width       int
	height      int
	client      tuiClient
	// inputCh is the ordered PTY-input queue feeding inputForwarder. Wire order
	// is fixed when bytes are pushed here (synchronously, on the Update
	// goroutine), NOT when they reach the socket — see forwardInputBytes.
	// inputDone stops the forwarder on TUI exit (StopInputForwarder), and
	// inputIdle is how the forwarder reports that it has finished draining, so
	// the exit path can wait for the queue to reach the socket before the
	// connection is closed out from under it.
	inputCh       chan paneInput
	inputDone     chan struct{}
	inputIdle     chan struct{}
	clientGen     int          // bumped on every client swap; see linkLostMsg for why
	closeClientFn func(Client) // releases a connection; see SetClientCloser
	cfg           config.Config
	// keymap resolves key presses to registry actions; keyConflicts is
	// surfaced in F1 -> Shortcuts.
	keymap       *keymap.Keymap
	keyConflicts []keymap.Conflict
	// bindings is the bindings.toml SetBindings last applied; F1 → Settings →
	// Keys starts its draft from it.
	bindings config.Bindings
	// pendingSeq holds the chords typed so far in a multi-step binding; empty
	// means the machine is idle. pendingGen is bumped on every state change so
	// a cancelled sequence's in-flight timeout tick cannot clear a sequence
	// started after it. seqFlash reports a dropped sequence in the status bar
	// and is cleared by the next keypress rather than by a timer.
	pendingSeq  []keymap.Chord
	pendingGen  int
	pendingPane string
	seqFlash    string
	// seqTimeout drops a pending sequence after this long. Zero = off, which
	// is the shipped default and matches tmux.
	seqTimeout time.Duration
	// keyDraft is the F1 → Settings → Keys selection not yet saved;
	// keyStatus is that page's last result line.
	keyDraft  keyDraft
	keyStatus string
	version   string
	sized     bool            // the terminal has reported its geometry at least once
	attached  map[string]bool // destinations already attached — see attachAllDests
	// attachedOnce records every destination this PROCESS has sent an attach
	// to, and is never cleared (attached is, on disconnect). It is the
	// AttachPayload.Reattach flag: a destination unreachable at launch gets its
	// first attach through finishReconnect, and that one must still say
	// "first", or the lone TUI after that host's unclean restart waits out the
	// restart reserve as a follower.
	attachedOnce map[string]bool
	// offlineWoken records which offline destinations have had their ladder
	// started, so the wake-up fires once rather than on every resize.
	offlineWoken map[string]bool
	// pausedDests holds the remote destinations whose automatic reconnects the
	// user paused (linkpause.go). On the Model rather than in reconnectState
	// because handleLinkLost and finishReconnect overwrite that struct wholesale
	// and disconnectDest deletes it — a pause must survive a drop.
	pausedDests map[string]bool
	// allPaused is the session-wide pause of every remote host's automatic
	// reconnects (remote.pause_all, linkbulk.go). Session only: never written
	// to the config, so every launch starts with it off. destPaused ORs it in.
	allPaused bool
	// pausedAt is when each host's own pause began, and allPausedAt when the
	// session-wide one did: a resume after a long pause restarts that host's
	// ladder from the first rung (resetAfterLongPause, linkpause.go).
	pausedAt    map[string]time.Time
	allPausedAt time.Time
	// coveredSince is, for a host whose own pause ended while the
	// session-wide one went on, when its continuous pause really began (its
	// own start, earlier than allPausedAt). Overlapping pauses are one pause
	// to the host, so the session-wide resume measures from here.
	coveredSince map[string]time.Time
	// reconnectPlateau and reconnectMaxAttempts are [reconnect] as resolved at
	// launch (NewModel → resolveReconnect). The zero values are the ladder as
	// it was before the table existed — the default plateau and no attempt
	// limit — which is what every Model literal a test builds gets.
	reconnectPlateau     time.Duration
	reconnectMaxAttempts int
	// listenCountFn is a test seam: production leaves it nil. It exists because
	// the failure it guards — a SECOND reader of the router's channel — has no
	// error to assert on, only reordering.
	listenCountFn func()
	// sizedOnce records panes this connection has sent at least one resize
	// for (batched into MsgResizePanes). A broadcast-driven resize is
	// suppressed when the reported size already matches, but the FIRST one
	// is always sent: the daemon's duplicate guard is
	// appliedCols/appliedRows, which it zeroes on every PTY install, and
	// repaintAfterResize's redraw kick for a restored pane rides that first
	// client resize. Cleared by armReattachReset, since a reattach is
	// exactly when the daemon's guard may have been zeroed, and pruned by
	// applyWorkspaceState when a pane stops existing.
	//
	// Keyed by sizedKey(dest, paneID), not by pane id alone: this decides
	// whether a pane's FIRST resize ships, so a shared key would let one
	// daemon's pane consume another's kick and let armReattachReset for one
	// dest clear the other's flag. Two daemons minting the same UUID is not a
	// realistic accident, but the invariant should not rest on that.
	sizedOnce map[string]bool
	// stateSeen records, per destination, the newest state frame this client
	// has APPLIED (rev/run_id) — acceptStateRev's drop rule. Forgotten on
	// reattach (forgetStateMark), since a restarted daemon's numbering starts
	// over and a kept mark would refuse its first frame as stale.
	stateSeen map[string]stateMark
	// stateReqGen records an outstanding state_req per destination — non-nil
	// entry means "single-flighted, awaiting an applied frame or a timeout".
	// See requestStateFor/endStateReq.
	stateReqGen map[string]uint64
	// stateGenSeq mints requestStateFor's generation numbers, process-wide.
	stateGenSeq uint64
	// clientID identifies this PROCESS across reconnects — minted in NewModel
	// with uuid.NewString(), sent on every attach (attachMessage), and
	// overridden in production right after NewModel returns
	// (model.SetClientID(processClientID), cmd/quil/main.go) so hello and
	// attach name the same process identically. It is never persisted to
	// disk: two TUIs on one machine would then share it, and each is a
	// distinct client to the daemon's master election.
	clientID string
	// homeDest is the destination this client was started against: "" for a
	// local start, the ssh destination under `quil --remote <host>`. The
	// sidebar names a project's host only when it differs from this one
	// (appendProjectRows) — under --remote every project of the start host
	// would otherwise carry the same host row.
	homeDest string
	// sizeMaster records, per destination, the master client's id reported by
	// the last broadcast ("" = no master on that destination). isFollower
	// derives from it: this client is a follower of dest whenever sizeMaster
	// names someone else. Updated in applyWorkspaceState from
	// WorkspaceStateMsg.SizeMaster.
	sizeMaster map[string]string
	// destRights is each destination's rights level from its hello_resp
	// ("" = full: the local socket and ssh). Only --connect sets it today.
	destRights map[string]string
	// followProject is, per read-only destination, the project its daemon
	// last reported active — where a viewer arriving from another
	// destination's project lands (switchProject).
	followProject map[string]string
	// clientCount records, per destination, the last broadcast's attached-
	// client count (bridges excluded) — what renderStatusBar's role marker
	// and D9's "most recent input" default both key off of at the TUI layer.
	clientCount map[string]int
	// daemonLimited records, per destination, the last broadcast's
	// DaemonLimited — renderStatusBar reads it for the active destination to
	// show [limited]. limitedFlashed tracks which destinations have already
	// had the explanation flashed since their last attach, so it shows once
	// per attach rather than on every broadcast; armReattachReset clears a
	// destination's entry on reattach, since it may reach a different daemon.
	daemonLimited  map[string]bool
	limitedFlashed map[string]bool
	// requestedTab records, per (dest, project) key (requestedTabKey), THIS
	// client's own in-flight switchTab/switchTabBy/sendCreateTab request.
	// applyTabMoveGuard consults it to tell this client's own switch landing
	// apart from a change some OTHER client made (typing guard, spec §8.1): a
	// broadcast whose adopted ActiveTab equals pendingSwitch.target is this
	// client's own request landing (the entry is cleared); one naming
	// pendingSwitch.from within the stale window is a network-ordering
	// leftover from before the request and is rejected outright; anything
	// else is remote and arms remoteSwitchAt/guardPaneID/remoteFocusUnacked.
	requestedTab map[string]pendingSwitch
	// remoteSwitchAt is m.clock() at the last REMOTE active-tab change this
	// client observed for its active project — the typing guard's window
	// (remoteSwitchGuardWindow) is measured from here.
	remoteSwitchAt time.Time
	// guardPaneID is the pane that was active, on THIS client, immediately
	// before a remote tab switch moved focus elsewhere. Key-originated input
	// (typed keys and paste — never mouse) arriving within the guard window
	// retargets here instead of the pane the remote switch made active, since
	// the user was mid-keystroke in THIS pane, not the one another client
	// picked. Cleared implicitly once the window elapses or the pane stops
	// existing (guardedInputTarget checks both, live, rather than expiring the
	// field itself).
	guardPaneID string
	// remoteFocusUnacked is true from the moment a remote switch focuses a
	// pane on this client until this client's own next key or mouse click.
	// While set, ackFocusedPane skips its unseen-clearing report — a pane
	// must not read as "seen" on every attached client just because one of
	// them switched tabs, whether or not anyone actually looked.
	remoteFocusUnacked bool
	// now is the typing guard's clock seam: time.Now in NewModel, a fixed
	// function in tests. Read through Model.clock(), never directly, since a
	// Model literal built by a test (the common shape in this package) leaves
	// it nil.
	now                func() time.Time
	renaming           bool
	renameInput        string
	renamingPane       bool
	paneRenameInput    string
	groupEdit          groupEditState // the dialogGroupName editor's data (projectgroups_input.go)
	pendingWidth       int
	pendingHeight      int
	resizeSeq          int
	pendingSplit       map[string]*LayoutNode // tabID → placeholder node awaiting pane from daemon
	pendingOverlayShow map[string]bool        // tabID → show overlay on its first arrival; set by the Alt+G overlay sender (wired in a follow-up commit); reads/deletes are nil-map-safe
	pendingOverlayAsk  map[string]overlayAsk  // tabID → the tool + folder createOverlay asked for; becomes tab.overlayAskedCWD only when that overlay arrives
	dialog             dialogScreen           // active dialog screen
	dialogCursor       int                    // highlighted item in dialog
	listFilter         listFilter             // the one "/" filter every long list shares (listfilter.go)
	listFilterOwner    string                 // the scope (listFilterScope) the filter was last seen under
	shortcutsCursor    int                    // scroll position in the Shortcuts list
	shortcutsScroll    int                    // window origin for the Shortcuts list
	notifyScroll       int                    // window origin for the F1 → Settings → Notifications list
	logViewerReturn    dialogScreen           // dialog to return to when the read-only log/text viewer closes (default About)
	dialogEdit         bool                   // editing a settings value
	dialogInput        string                 // text input buffer for editing
	confirmKind        string                 // "pane" or "tab"
	confirmID          string                 // ID of pane/tab to delete
	confirmName        string                 // display name for confirmation
	confirmDetail      string                 // extra remote-sourced line (upgrade/apply-update confirm); sanitized+bounded at render
	confirmOfflineKind OfflineKind            // which provisioning ask this is (upgrade vs first install); decides the confirm's body
	pendingApplyVer    string                 // version to apply when the in-flight MsgStageUpdateReq answers; set only by a press meaning APPLY (see applyStageUpdateResp)
	updateReqInFlight  bool                   // a MsgStageUpdateReq is unanswered; a second press must not queue a second one (see sendStageUpdateReq)
	applyConfirmReturn dialogScreen           // where Esc on the apply confirm goes: About when the press came from there, else back to the panes
	// confirmWorktrees holds the worktrees this close would delete, empty for
	// every close that would delete none — which is what keeps an ordinary
	// close dialog byte-identical to what it has always been.
	//
	// confirmRemoveWorktree is the toggle and is ALWAYS false on open: the
	// destructive half must be something the user reached for. All three are
	// cleared by resetConfirmWorktrees on every route out of the dialog.
	confirmWorktrees      []confirmWorktree
	confirmRemoveWorktree bool
	confirmWorktreeGen    string // in-flight status request; "" = none
	// The branch rows under the worktree row (worktree_rows.go). Off on every
	// open like the worktree toggle, and cleared by resetConfirmWorktrees.
	confirmDeleteBranch bool
	confirmRow          int // 0 worktree, 1 local branch
	confirmFileScroll   int // first file row shown
	confirmFileFocus    int // which worktree's files show when a tab holds several
	// confirmFileRowsFixed pins the file list's height for one render; only a
	// probe copy sets it (confirmFileRows), to measure the rest of the box.
	confirmFileRowsFixed int
	confirmFileRowsSet   bool
	// confirmRowCapFixed pins how many worktree rows one render draws; only
	// a probe copy sets it (confirmRowCap).
	confirmRowCapFixed int
	confirmRowCapSet   bool
	// agentWT is the Worktrees… view (agentwt_dialog.go).
	agentWT        agentWTView
	archive        archiveView
	archivePaneGen string                       // the archive_pane_req in flight, "" when none
	archiveTarget  archiveTarget                // the pane the archive confirm is about
	archiveTabs    map[string]archiveTabRequest // by restore generation
	upgradeQueue   []upgradePrompt              // hosts waiting to be ASKED about provisioning; see enqueueUpgradePrompt
	devMode        bool                         // true when QUIL_HOME is set
	pluginRegistry *plugin.Registry             // plugin registry (shared with daemon)
	// destAvail records what each REMOTE daemon said about its OWN registry,
	// keyed by destination. Absent means "that machine has not answered for
	// itself" and falls back to the local registry's own detection — see
	// pluginAvailableFor. The LOCAL daemon never has an entry at all:
	// applyPluginList refuses a "" answer, because this client re-detects far
	// more often than the daemon does about that same machine.
	//
	// The registry itself therefore describes exactly ONE machine, the one
	// running this client, and no answer from anywhere else may write into it.
	// It used to be the single store for every destination: a remote daemon's
	// answer overwrote it wholesale, so adding a remote host with no `claude`
	// installed greyed out Claude Code in the LOCAL project's Ctrl+N while
	// claude ran fine on the laptop (2026-09-03). Nothing repaired it either,
	// because DetectAvailability only ever sets availability TRUE.
	//
	// Written and read on the one Bubble Tea goroutine (Update and View). Every
	// Model copy shares the same map header, so a tea.Cmd closure calling
	// pluginAvailableFor would read it from another goroutine — no caller does,
	// and none should start: resolve the answer in Update and capture the bool.
	// disconnectDest drops a destination's entry with the rest of its tables.
	destAvail map[string]map[string]bool
	// destSandbox files each daemon's "can I run a container" answer under
	// its OWN destination, for the same reason destAvail does — the answer
	// describes the machine that sent it. Same goroutine discipline: written
	// and read only in Update and View.
	destSandbox map[string]ipc.SandboxCapRespPayload
	// sandboxDialogAvail pins the answer the create dialog OPENED with.
	//
	// The capability is answered asynchronously and the daemon re-probes on a
	// timer, so an answer landing mid-dialog would change the field count and
	// kind under a live cursor and shift the dialog's own chrome height. The
	// destination is pinned at open for the same reason.
	sandboxDialogAvail bool
	// sandboxDialogReason pins WHY the row is absent, so a dialog that hides
	// it can say so instead of leaving the user to guess whether the feature
	// exists. Pinned alongside the answer above and for the same reason: the
	// line it draws occupies a row, so a late arrival would shift the chrome.
	sandboxDialogReason string
	// sandboxOn and sandboxImage are the create dialog's own row state.
	sandboxOn    bool
	sandboxImage string
	// sandboxBackend is the row's backend: config.SandboxBackendDocker or
	// config.SandboxBackendSbx. Set when the dialog opens; ←/→ on the row
	// switches it when the destination offers both.
	sandboxBackend string
	// sandboxDialogDocker and sandboxDialogSbx pin WHICH backends the
	// destination offered when the dialog opened; sandboxDialogAvail is
	// their OR.
	sandboxDialogDocker bool
	sandboxDialogSbx    bool
	// sandboxSbxName is the EXISTING sbx sandbox the row attaches to, picked
	// with ←/→ from the ones the daemon listed; "" uses the project profile.
	sandboxSbxName string
	// sbxOrderDir is the folder the attach choices are ordered against once
	// followSbxAttachFolder has moved the dialog's folder (sbxOrderPinned).
	// Ordering against the LIVE folder would reorder the cycle on every
	// arrow, and two sandboxes would swap places forever.
	sbxOrderDir    string
	sbxOrderPinned bool
	// sandboxImages remembers the last image per destination (nil functions
	// = no memory; see SetSandboxImageStore).
	sandboxImages sandboxImageStore
	// sandboxSignIn is the sign-in CHOICE for this pane — "browser", "shared"
	// or "token" — and "" until the user touches the row, which displays the
	// configured default (defaultSandboxSignIn). A choice, not an auth mode:
	// sandboxSignInFields maps it onto the two wire fields.
	sandboxSignIn string
	// sandboxErr is why the last Continue was refused, drawn on the row
	// itself.
	//
	// Its own field rather than worktreeErr, which is where the refusal used
	// to land: that message is drawn ONLY while the worktree name editor is
	// open, so a sandbox refusal on a dialog with a settled worktree was set
	// and never painted — Enter did nothing, said nothing, and read as a dead
	// key. An error belongs beside the field that caused it.
	sandboxErr       string
	lastWidth        int        // last known window width (for persistence)
	lastHeight       int        // last known window height (for persistence)
	createPaneStep   int        // 0=category, 1=plugin, 2=instance form, 3=split direction
	createPaneTarget paneTarget // where the pane goes: into this tab (Ctrl+N) or a new one (Ctrl+T)
	// createPaneDest pins the destination the dialog was OPENED against.
	//
	// Resolving it at submit instead would read whichever project is active by
	// then, and this dialog stays open for as long as the user takes — MCP
	// set_active_pane moves the active project with no keyboard involved. Every
	// value in the form describes the open-time daemon's disk (the browse and
	// git-discovery listings were answered by it), so submitting against a
	// different one hands, at worst, a WorktreeSpec.RepoRoot describing machine
	// A to machine B's `git worktree add`.
	createPaneDest string
	// createPanePinned says createPaneDest was pinned at open. Without it ""
	// is ambiguous: the LOCAL daemon (pinned) or a startup window (not pinned,
	// the router picks). Read both through createPanePin.
	createPanePinned bool
	// newTabWorktrees tracks branches asked for by a NEW-TAB create, keyed by
	// newTabWorktreeKey (destination + branch) because such a create owns no
	// tab id yet — the daemon mints it. It is the staleness key that lets
	// applyCreatePaneResp report a failed add on that path without also
	// reporting one belonging to another client, or to another daemon that
	// happens to have a branch of the same name.
	newTabWorktrees      map[string]bool
	selectedCategory     int    // selected category index in create pane dialog
	selectedPlugin       string // selected plugin name in create pane dialog
	pluginDialogs        map[string]*pluginDialog
	pluginDialogOpen     string // pane id of the plugin dialog on screen; the map holds held + open ones (pluginfix.go)
	pluginBootReqs       map[string]string
	fixBootSeen          map[string]string
	fixBootSeeded        map[string]bool
	instanceStore        InstanceStore // saved plugin instances (loaded from instances.json)
	instanceFormValues   []string      // form field values (indexed by FormField position)
	instanceFormCursor   int           // active field in instance form
	selectedInstanceArgs []string      // args of the selected plugin INSTANCE (ssh/stripe forms) — full rights only over TCP
	selectedInstanceName string        // name from selected instance (for IPC)
	// selectedToggles and selectedKubeContext are the setup dialog's NAMED
	// choices. They go to the daemon as names, never folded into
	// selectedInstanceArgs, which a standard-rights token may not send.
	selectedToggles     []string
	selectedKubeContext string
	// Setup-dialog state. selectedCWD is the value committed at submit time
	// (a snapshot of cwdBrowseDir) and is what handleCreatePaneSplit reads
	// for CreatePanePayload.CWD. The two fields exist separately so that the
	// browser can navigate freely without dirtying the "to be sent" value
	// until the user actually presses Continue.
	repoCandidates     []string               // git repos offered by the setup dialog (discover="git"); nil = plain browser
	repoPickCandidates []string               // candidates for dialogGitRepoPick (Alt+G / Alt+H, multiple repos)
	repoPickPlugin     string                 // overlay tool the picker will spawn on Enter (lazygit / hunk)
	kubeContexts       []kubediscover.Context // contexts offered by the setup dialog (discover="kube"); nil = none
	kubeCursor         int                    // row cursor in the kube field: 0 = Default context, 1.. = kubeContexts
	kubeScan           kubeScanState          // in-flight kube-context request (zero value = none); see kubeScanState.gen
	recentScan         recentScanState        // in-flight recent-directory existence check (zero value = none)
	kubeTruncated      bool                   // the daemon capped this listing — what is shown is not all there is
	lastSelectedCWD    string                 // remembers previous CWD selection across pane creations
	recentCWDs         []string               // last N committed CWDs (persisted; scoped per remote host — see config.RecentCWDsPath)
	recentCandidates   []string               // recent CWDs offered by the setup dialog; nil = not in recent-pick mode
	selectedCWD        string                 // CWD chosen in dialogCreatePaneSetup (empty = daemon default)
	cwdInputError      string                 // validation error shown under CWD input (empty = ok)
	toggleStates       []bool                 // checkbox states; one entry per plugin's Toggles slice, same indexing
	setupFieldCursor   int                    // focused field in setup dialog: 0 = CWD (if PromptsCWD), then toggles, then Continue
	cwdBrowseDir       string                 // current dir shown in the setup dialog's directory browser ("" = showing the root list)
	cwdBrowseEntries   []string               // browser listing: ".." (if not at root) + sorted subdirs
	cwdBrowseCursor    int                    // selected entry index in cwdBrowseEntries
	cwdBrowseScroll    int                    // scroll offset (top index) for the visible window of cwdBrowseEntries
	// The daemon's own answers for "what is above cwdBrowseDir". Kept rather
	// than recomputed: separators and the set of filesystem roots belong to the
	// machine holding the disk, so filepath.Dir here would answer for the wrong
	// one whenever the daemon is remote.
	cwdBrowseParent    string   // parent of cwdBrowseDir; "" when it is a filesystem root
	cwdBrowseRoots     []string // filesystem roots, reported only when at a root (Windows drives; empty on Unix)
	cwdBrowseTruncated bool     // the daemon capped this listing — what is shown is not all there is
	// Held separately from cwdBrowseTruncated because the two describe different
	// listings and only one of them is on screen at a time: this one applies once
	// showRootsList promotes the roots to BE the listing.
	cwdBrowseRootsTruncated bool     // the daemon gave up part-way through enumerating roots
	browseCandidates        []string // remaining pre-fill candidates for the setup browser's start-up chain
	// Session-picker state (plugins with [command] sessions = "claude"). Rows
	// are scoped to sessionScanCWD; when the browser moves to a different
	// directory the rows AND selectedSessionID are discarded, since a session
	// recorded under another project is not a meaningful resume target.
	// selectedSessionID is what handleCreatePaneSplit reads for
	// CreatePanePayload.ResumeSessionID; empty means "start a fresh session".
	sessionRows      []ipc.ClaudeSessionInfo // listing for sessionScanCWD, newest first
	sessionCursor    int                     // row cursor: 0 = "New session", 1.. = sessionRows
	sessionScroll    int                     // scroll offset for the visible window of the expanded list
	repoScan         repoScanState           // in-flight git discovery — Alt+G overlay or setup-dialog pick list (zero value = none)
	browse           browseState             // in-flight directory-browser request (zero value = none)
	worktrees        worktreeState           // create-pane dialog's worktree listing
	selectedWorktree string                  // chosen worktree PATH; "" = off (spawn in the CWD field's directory)
	// worktreeNewBranch is the branch a NEW worktree will be created on.
	// Non-empty and selectedWorktree empty means "create"; the two are
	// mutually exclusive, and both handlers clear the other.
	worktreeNewBranch string
	// worktreeNaming is true while the name is being typed. It swallows the
	// list's j/k, which are letters a branch name may contain.
	worktreeNaming bool
	// worktreeErr is the validation message shown beside the name field.
	worktreeErr string
	// worktreeCreates holds the tabs with a worktree create in flight, each
	// holding a layout placeholder only the response can retire.
	//
	// A MAP, not a scalar: the setup dialog closes on submit, so a second
	// Ctrl+N create can start while the first is still checking out — and the
	// daemon's single-flight rejects the second IMMEDIATELY, so its response
	// routinely arrives BEFORE the first's. A single slot is overwritten by
	// the second and then cleared, stranding the first tab's placeholder
	// permanently: every later pane created in that tab is swallowed by the
	// dead leaf, with no error anywhere.
	worktreeCreates map[string]string
	// worktreeReplaced holds, per tab, the pane a worktree-backed REPLACE
	// detached but has not destroyed yet.
	//
	// An ordinary replace disposes the old pane at send time: the daemon
	// destroys it the moment it handles the message, so there is nothing to go
	// back to. A worktree replace is ANSWERED, and the answer can be a failure
	// seconds later — the daemon creates the worktree BEFORE it touches the
	// pane, so on failure the old pane is still alive on both sides. Holding
	// the model here is what lets applyCreatePaneResp put it back rather than
	// costing the user a live pane over a branch name git refused.
	//
	// Cleared on every settling path — success disposes it (the swap really
	// happened), failure and timeout restore it — so an entry can never outlive
	// the request that armed it.
	worktreeReplaced map[string]*PaneModel
	// createReqIDs holds, per tab, the request id of an ORDINARY create sent
	// from the create-pane dialog. The daemon answers such a create only when
	// it refuses it (an `error` frame naming that id; success is the next
	// broadcast), so the id is what lets the refusal find the placeholder it
	// has to unwind. replaceHeld is the pane an ordinary REPLACE detached,
	// kept until the create settles so a refusal can put it back. Both are
	// settled by settleOrdinaryCreates once the tab's reservation is gone.
	createReqIDs      map[string]string
	replaceHeld       map[string]*PaneModel
	worktreeCursor    int                // row cursor in the worktree field's expanded list; row 0 = "off"
	worktreeScroll    int                // scroll offset for the visible window of the expanded worktree list
	worktreeFilter    string             // type-to-search text narrowing the worktree list; "" = the whole list
	reqGen            int                // monotonic instance id source for repoScan/browse/worktrees; see nextReqGen
	pasteImageReqs    map[string]string  // paste_image_req id → pane id awaiting the path; see paste_image.go
	sessionScanCWD    string             // directory sessionRows belong to
	sessionState      sessionScanState   // request lifecycle for the session field
	sessionError      string             // daemon-reported error (sessionScanFailed)
	sessionTruncated  bool               // daemon capped the listing
	selectedSessionID string             // committed resume target (empty = fresh session)
	sessionDetail     sessionDetailPanel // the picker's "i" panel (zero value = closed)

	// Project New/Rename dialog state (Task 13). Shared by both dialogs —
	// m.dialog tells them apart, and Rename pre-fills projectFormID/Name from
	// the target project. The root-dir field reuses the SAME cwdBrowse* /
	// browse fields the pane-setup dialog's CWD field uses (they hold
	// whatever the currently open dialog put there — see projectdialog.go):
	// its committed value at submit time is simply m.cwdBrowseDir, exactly
	// like submitSetupDialog's selectedCWD capture.
	projectFormID     string // "" for New; the project ID being edited for Rename
	projectFormName   string // Name field's live text
	projectFormCursor int    // focused row: 0 = name, 1 = root dir, 2 = submit button
	projectFormErr    string // the one message line under the form (e.g. "name required")
	// projectFormMsgKind colours that line by what it MEANS — a failure, work
	// under way, a success, or a consequence awaiting confirmation. Written only
	// through setFormError/Busy/OK/Warn, whose doc comment says why assigning
	// the string alone is a bug.
	projectFormMsgKind projectFormMsgKind
	// projectFormMerge is the fold the NEXT Enter performs on a host that
	// already holds projects — nil when nothing is armed. It stores the plan it
	// described so the second Enter can verify the description still holds
	// rather than trusting that every edit path remembered to disarm it.
	projectFormMerge *projectMergePlan
	// projectFormHost is the Host field's live text — an ssh destination, or
	// empty for the local daemon. projectFormDialing holds the host a dial is
	// currently in flight for, so a result arriving for a host the user has
	// since retyped is discarded rather than applied to the wrong form.
	projectFormHost    string
	projectFormUser    string
	projectFormDialing string
	// projectFormInstalling holds the host a remote install is running for,
	// so its result is matched the same way a dial's is.
	projectFormInstalling string
	// upgradingDests records hosts an in-tool upgrade is provisioning RIGHT NOW,
	// so destInstalledMsg can be routed to the offer's completion path.
	//
	// Not projectFormInstalling: that field belongs to the New Project dialog
	// and is the filter destInstalledMsg was written around. The upgrade confirm
	// never set it, so its completion message matched nothing and was dropped —
	// which meant a successful push STOPPED the remote daemon (runRemoteSetup
	// does) and then nothing ever dialled the host again, so nothing ran the
	// `quil --stdio` that would have started a new one. Observed on a real host:
	// binaries updated, daemon shut down, panes gone, and the project stuck on
	// "upgrading…" for an hour and a half.
	upgradingDests map[string]bool

	// installedDests records hosts this session has already provisioned, so a
	// dial that still reports the binary missing afterwards reports instead of
	// installing again.
	installedDests map[string]bool
	// projectFormRemote gates the ssh rows. A local project is the common
	// case, so User/Host are hidden until this is on — and turning it off
	// clears them, because a hidden field that still decided where the project
	// landed would be the worst of both.
	projectFormRemote bool
	// projectFormDest is the daemon the root-dir browser asks — the OWNING
	// project's dest for Rename (which may not be the active project; the
	// sidebar context menu can target a background one), the active dest for
	// New. Unlike the pane-setup dialog's CWD field, this can't rely on
	// requestBrowseDir's unstamped-resolves-to-active-dest fallback.
	projectFormDest string

	// projectPick is the fuzzy project picker's (Alt+P) query buffer, result
	// list, and cursor — same shape as paletteState (zero value = empty,
	// m.dialog is the sole open/closed authority). See projectpicker.go.
	projectPick projectPickState

	// tabPick is the pane context menu's "Move to tab…" picker state — a
	// sibling of projectPick rather than a mode of it (see tabpicker.go's doc
	// comment for why). Same zero-value/m.dialog contract: m.dialog ==
	// dialogTabPick is the sole open/closed authority.
	tabPick tabPickState

	tomlEditor       *TextEditor // active TOML editor (nil when not editing)
	templateEditor   bool        // return this TOML editor to Settings on close
	selection        *Selection  // active text selection (nil when none)
	mouseDown        bool        // true while left mouse button is held
	mouseStartX      int         // screen X of mouse press
	mouseStartY      int         // screen Y of mouse press
	lastClickAt      time.Time   // previous left press, for double-click detection
	clickCount       int         // presses in the current same-cell run; 0 = none
	lastClickX       int         // screen X of that press
	lastClickY       int         // screen Y of that press
	configChanged    bool        // true when config needs saving on exit
	disclaimerTipIdx int         // random tip index for disclaimer dialog

	// pendingDests are changes of [[destinations]] that are not in config.toml
	// yet, in order (changeDestination).
	pendingDests []config.DestinationOp

	// whatsNew holds the release window the What's New dialog renders. Nil
	// when the dialog has never been opened this session.
	whatsNew         *changelog.Window
	whatsNewExpanded bool         // fixes list expanded rather than collapsed to a count
	whatsNewScroll   int          // first rendered row, when the body overflows
	whatsNewReturn   dialogScreen // dialog to restore on dismissal (About, or none)

	// termFocused tracks whether the terminal window has focus, from
	// tea.FocusMsg/BlurMsg (DEC 1004).
	//
	// Initialised TRUE. A terminal that does not implement focus reporting
	// sends neither message, so this keeps its initial value for the life of
	// the process — and the two possible defaults fail in opposite directions.
	// True means desktop toasts silently never fire there; false means they
	// fire constantly while the user is looking straight at the screen.
	// Quiet-and-diagnosable beats loud-and-wrong, so this starts true and
	// focusEverReported exists to explain the silence.
	termFocused bool

	// focusEverReported records that at least one focus event arrived, i.e.
	// that the terminal really does implement DEC 1004. Without it, "no toasts
	// ever appear" has no distinguishable cause.
	focusEverReported bool

	// termFg/termBg are the terminal's own default colors, as reported by
	// OSC 10 / OSC 11 (tea.ForegroundColorMsg / BackgroundColorMsg). Nil until
	// the terminal answers, and nil forever on one that does not.
	//
	// They exist for the unfocused dim, which blends every color toward the
	// background: getting that target from the terminal is what makes the pass
	// fade INTO the surrounding window rather than toward an assumed black.
	// The fallbacks (dimFallbackFg/Bg) assume a dark theme, which is safe
	// precisely because the dim is gated on a DEC 1004 blur — a terminal
	// modern enough to report focus reports its colors too, so the fallback
	// covers a corner rather than the common case.
	termFg color.Color
	termBg color.Color

	// notifier raises desktop toasts. Nil on every platform but Windows, and
	// nil on Windows until the user has run `quil notify setup` — so every
	// call site is a single nil check rather than a platform branch.
	//
	// notifyOpts is stored rather than re-derived from m.devMode: that field is
	// QUIL_HOME != "", which is also true for a PROD binary run against a
	// custom QUIL_HOME, and would then read the dev AUMID that `quil notify
	// setup` never wrote. The variant is a property of the BUILD, resolved by
	// cmd/quil and passed in.
	//
	// There is deliberately NO cached DesktopConfig here. raiseAttentionToast
	// reads m.cfg.Notification.Desktop directly — the same field the Settings
	// row's setter writes — so the toggle applies live by construction rather
	// than by remembering to sync two copies. Two copies of one value with
	// independent writers is the shape behind both the applyBrowseDir
	// staleness bug and the PinnedAttention local-write bug.
	notifier   desktopNotifier
	notifyOpts notify.Options
	notifyPID  int

	// outstandingToasts maps a pane id to the KIND of live toast it has.
	// The kind is load-bearing, not bookkeeping — see toastKind.
	outstandingToasts map[string]toastKind

	// lastFocusedPaneID is the previous value of focusedPaneID(), so Update can
	// notice the user moved away from a pane without walking the workspace.
	lastFocusedPaneID string

	mcpHighlights   map[string]bool     // pane IDs with active MCP highlight
	mcpHighlightSeq map[string]int      // sequence number for highlight timer reset
	notifications   *NotificationCenter // notification sidebar
	paneHistory     []PaneRef           // navigation history (bounded, 20 max)
	sidebarFocused  bool                // true when notification sidebar has keyboard focus
	// sidebarOpen/sidebarWidth control the PROJECT sidebar (internal/tui/sidebar.go)
	// — not to be confused with the notification sidebar above. Unlike that one
	// (a compositor overlay, zero layout width), the project sidebar is a real
	// reserved left column: its width is subtracted in the layout path
	// (paneAreaWidth/resizeTabs) so pane rects and PTY sizes always agree with
	// what gets painted. A screen property, not a session one — loaded from
	// UIConfig at startup (NewModel), never workspace.json, so a workspace saved
	// with it open can't fight a narrower terminal on restore.
	sidebarOpen  bool
	sidebarWidth int
	// sidebarScroll is the PANES section's scroll offset in rows. The PROJECTS
	// block is pinned and never scrolls. Written only by scrollSidebar /
	// scrollSidebarToPane; sidebarVisibleRows clamps a local copy, because it
	// runs on the render path and a render that writes model state is how a
	// paint and a hit test come to disagree.
	sidebarScroll     int
	notesMode         bool         // true when pane notes editor is open for the active pane
	notesEditor       *NotesEditor // active notes editor (nil when notesMode is false)
	notesPaneFocused  bool         // true when keyboard input goes to the bound pane (PTY) instead of the notes editor
	notesEnteredFocus bool         // true when toggleNotesMode was the one that turned the tab's focus mode on (so exit reverts)
	notesMouseDown    bool         // true while a left-button drag is in progress inside the notes editor
	notesAnchorRow    int          // document row where a notes-editor drag began (resolved once on click)
	notesAnchorCol    int          // document col where a notes-editor drag began (resolved once on click)
	viewerMouseDown   bool         // true while a left-button drag is in progress inside the read-only full-screen viewer
	viewerAnchorRow   int          // document row where a viewer drag began (resolved once on click)
	viewerAnchorCol   int          // document col where a viewer drag began (resolved once on click)

	// Shared notes (sharednotes.go).
	pendingNoteSaves map[string]pendingNoteSave // remote saves unanswered by the daemon, by request id; outlive the editor
	noteLoadID       string                     // the open editor's in-flight note_get id
	noteLoadDiscards bool                       // that note_get is a confirmed Ctrl+R reload, the one load allowed to replace edits
	noteLoadSnapshot string                     // the buffer the user confirmed discarding; edits after it are kept
	noteLoadSnapSave uint64                     // noteSavesTaken at that confirmation; a save answered since moves it
	noteSavesTaken   uint64                     // accepted saves the open editor took; a client counter, since a daemon restart can reuse a rev
	noteSaveID       string                     // the open editor's in-flight note_set id; "" once the editor closed
	quitWaiting      bool                       // app.quit is waiting for pendingNoteSaves (requestQuit)

	// Scrollbar click-and-drag. Set on a left-click that hits a pane's
	// rightmost content column (the scrollbar track). While
	// scrollDragPaneID is non-empty, every MouseMotionMsg with the left
	// button held maps Y → scrollback position on that pane regardless of
	// where the cursor lands — matches GUI scrollbar UX. The rect is
	// captured once at click time so layout changes (e.g. window resize
	// mid-drag) don't drift the mapping; on release the state is cleared.
	scrollDragPaneID string
	scrollDragRect   PaneRect

	// Tab drag-and-drop. tabDragFromIdx == -1 means no drag in progress.
	// On left-click at Y=0 over a tab we record the index; subsequent
	// motion events at Y=0 swap the dragged tab into the hovered slot
	// (one slot at a time, slide semantics — other tabs shift, the
	// dragged tab moves through positions). Each swap fires an
	// MsgReorderTab IPC so the daemon's state stays authoritative and
	// the next workspace_state broadcast is a no-op.
	tabDragFromIdx int

	// Manual tab-bar scroll (reorder.go: tabBarLayout, scrollTabBar).
	// tabScrollAnchor == "" means auto mode: the window is centered on the
	// active tab, same as before this existed. A non-empty anchor is in
	// effect ONLY while it equals the active tab's ID — any tab switch
	// (keyboard, project switch, create/destroy, MCP) therefore falls back
	// to auto mode with no reset call needed at those sites, because the
	// active tab's ID no longer matches what the wheel last set.
	// tabScrollFirst is the first visible tab's index while in manual mode;
	// tabBarLayout re-clamps it against the CURRENT tab count on every read,
	// so a stale value from before a tab closed never paints past the end.
	tabScrollFirst  int
	tabScrollAnchor string

	// Sidebar reorder drags: a project row or a tab heading pressed in the
	// project sidebar (reorder.go). A bool beside the index rather than
	// tabDragFromIdx's -1 sentinel, so a Model built directly by a test — the
	// zero value — reads as "no drag" without a constructor having to seed it.
	projectDragging bool
	// projectDragKey is the dragged project's (Dest, ID), NOT an index: a
	// broadcast can rebuild m.projects mid-drag, and an index then names a
	// neighbour — the release regrouped and saved the wrong project.
	// projectDragIndex re-resolves it at every use.
	projectDragKey    groupMember
	projectDragMoved  bool // the pointer left the press row: only a MOVED drag regroups (finishProjectDrag)
	projectDragPressY int  // the press row; motion on it (sideways jitter) is not a drag
	// projectDrop is where the moved project drag would land if released now,
	// painted light green (projectDropFor, sidebar_hover.go). A KEY — a group
	// name or "no group" — never an index; clearDragState resets it.
	projectDrop        projectDrop
	sidebarTabDragging bool
	sidebarTabDragIdx  int

	// Project groups (projectgroups*.go) — the sidebar's client-side grouping
	// of projects. groupsPath "" means persistence is off, which is every Model
	// a test builds directly; groupsWriter serialises the saves a tea.Cmd runs,
	// in groupsSeq order.
	groups       projectGroups
	groupsPath   string
	groupsWriter *groupsWriter
	groupsSeq    uint64
	// Shared data, per destination, from every frame's shared_data: true
	// means that daemon owns groups, recents and notes for its projects
	// and panes; a destination never seen true keeps today's client files.
	// Not forgotten on reattach — a release daemon does not downgrade.
	sharedData   map[string]bool
	daemonGroups map[string][]string // each shared destination's group-name list, from its last frame
	daemonRecent map[string][]string // each shared destination's recent folders, from its last frame
	// sharedCapLogged: which (destination, list) already logged a frame over
	// its cap, so an oversized frame logs once rather than per broadcast.
	sharedCapLogged map[string]bool
	// vanishedGroups: the names the frame being applied dropped from its
	// destination's previous list (noteSharedData), read once by
	// rebuildGroupsView — the only evidence a group was deleted elsewhere.
	vanishedGroups []string
	// pendingGroupOps correlates an id-bearing set_project_group/group_op with
	// the host it went to, so a refusal can be flashed naming it.
	pendingGroupOps map[string]pendingGroupOp
	// groupRenames: this client's group renames that a daemon has not
	// settled yet (sharedgroups.go, groupRename).
	groupRenames []*groupRename
	// groupNamesSent: per destination, the group names this client's own
	// create/rename sends put there (recordGroupNameSent) — the targets of a
	// follow-up rename or delete made before that daemon's next frame.
	groupNamesSent map[string][]string
	// One-time import (sharedimport.go): "" = off; asked once per destination
	// per connection (a lost link or an error reply asks again); id → the
	// pending request for the answer; groupsImported = the destinations whose
	// groups import is answered (marker or this session), which opens group
	// sends and makes the frame authoritative; deferredGroupOps = the group
	// sends held until then, replayed in order on the answer; importNames =
	// the group names each unanswered daemon will list once they land;
	// importErrors = error replies per destination on its current connection;
	// paneInventory = the destinations whose workspace frame was applied on
	// their CURRENT connection, so their pane ids are known (a lost link or a
	// reattach forgets it, forgetImportFor); notesWaiting =
	// the destinations whose notes import waits for another destination's
	// pane ids, with the panes of their own first frame.
	importMarkerPath string
	paneInventory    map[string]bool
	notesWaiting     map[string][]PaneInfo
	importAsked      map[string]bool
	pendingImports   map[string]pendingImport
	groupsImported   map[string]bool
	deferredGroupOps map[string][]deferredGroupOp
	importNames      map[string][]string
	importErrors     map[string]int
	// A press on a group header. The release TOGGLES the group only when
	// groupDragMoved is still false; a drag reorders the groups instead.
	groupDragging  bool
	groupDragName  string // the dragged group's NAME: a frame can insert or remove a group while a drag is armed
	groupDragMoved bool
	// sidebarHover names the PROJECTS row under a buttonless pointer, painted
	// light grey (sidebar_hover.go). A KEY, not a row index: a broadcast can
	// rebuild the rows under a pointer that has not moved.
	sidebarHover sidebarHoverKey

	// Split-border drag-resize. splitDragNode is non-nil while a border
	// drag is in progress; splitDragRect captures the owning node's region
	// at click time so mid-drag layout changes can't drift the ratio math.
	// PTY resize + layout persistence are deferred to release
	// (finishSplitDrag) — mid-drag only the local tree and VT change.
	splitDragNode *LayoutNode
	splitDragRect BorderHit
	// splitDragRatio is the node's Ratio when the drag armed, so a release
	// that moved nothing stores nothing (finishSplitDrag).
	splitDragRatio float64

	// paneDrag is an Alt+drag of a whole pane (panedrag.go). Zero value = no
	// drag. Rides clearDragState like every other drag.
	paneDrag paneDragState

	// closeRequested holds the panes THIS client's user confirmed closing.
	// The broadcast that prunes one is a user change this client stores; any
	// other prune waits for whoever asked (layoutsync.go). Keyed by
	// closeKey(dest, paneID); a reattach drops that dest's entries.
	closeRequested map[string]bool

	// Project-sidebar edge drag. sidebarDragging is set while a drag is in
	// flight; sidebarDragW is the PENDING width, painted as a preview rule and
	// committed to sidebarWidth only on release.
	//
	// The split is not cosmetic. View() calls tab.Resize on every frame, and
	// ResizeVT's contract pairs every emulator resize with a PTY redraw — so
	// moving the real width per motion event replays the 2026-07-15 corruption
	// bug, where unpaired intermediate-width rewraps permanently garble
	// content at the narrowest width crossed. Same deferral, same reason, as
	// finishSplitDrag.
	sidebarDragging bool
	sidebarDragW    int

	// ctxMenu is the pane context menu overlay (right-click / quick_actions).
	// Zero value = closed. Not a dialogScreen — see ctxmenu.go.
	ctxMenu ctxMenuState

	// palette is the command-palette state (dialogCommandPalette). Zero value
	// = empty; m.dialog is the sole open/closed authority. See palette.go.
	palette paletteState

	// Event-loop performance stats. Pointer so mutations persist across
	// Bubble Tea's value-receiver copies.
	perfStats *eventLoopStats

	// viewCache holds the last built frame so a message that provably changed
	// nothing visible can reuse it. Pointer for the same reason perfStats is
	// one: View has a value receiver, so it cannot write back to the Model
	// Bubble Tea will hand to the next Update.
	//
	// Nil is a supported state and simply disables reuse — the many tests that
	// build Model{} directly keep rendering every time.
	viewCache *viewCacheBox

	// skipRender marks the message just handled as inert: the frame cannot
	// have moved, so View may return the cached one.
	//
	// The default is FALSE — render — and Update resets it on every message.
	// Only branches audited as inert set it, so an unexamined branch (or a new
	// one) behaves exactly as it did before coalescing existed. Getting this
	// backwards would trade a performance win for stale pixels.
	skipRender bool

	// skipHidden narrows skipRender: set when this message was inert because it
	// carried output from a pane the user cannot see. Read only by View, which
	// is the sole place that knows a skip HAPPENED rather than was intended —
	// Update can set skipRender and still be rebuilt if the cache is invalid.
	skipHidden bool

	// mouseTail drops the key presses that finish an SGR mouse report the
	// terminal reader split in two (see mouseTailGuard).
	mouseTail mouseTailGuard

	// Plugin migration dialog state
	migrationPlugins    []plugin.StalePlugin // stale plugins needing migration
	migrationIdx        int                  // active plugin tab index
	migrationLeft       *TextEditor          // user config (editable)
	migrationRight      *TextEditor          // new default (read-only)
	migrationRightFocus bool                 // true when right pane has keyboard focus
	migrationError      string               // validation error message

	// Processes dialog state
	//
	// lastResourceResp feeds the status-bar total. Updated on every report
	// whether or not the Processes dialog is open.
	lastResourceResp *ipc.ResourceReportRespPayload
	// proc is the Processes dialog's own state.
	proc processesState
	// killPID and killStartMS carry the confirm's target across the confirm
	// dialog. The start time travels with it so the daemon can refuse a PID
	// that has been recycled since the user was shown the row.
	killPID     int
	killStartMS int64

	// Input-history modal state (dialogCommandHistory)
	history historyState

	// Work-in-progress indicators. Derived TUI-side from the hook event
	// stream (see internal/tui/workstate.go). workSpinnerFrame is the shared
	// braille frame for the tab + pane spinners; workTickRunning guards
	// against starting multiple animation tick loops.
	workSpinnerFrame int
	workTickRunning  bool

	// sidebarTickRunning and notesTickRunning guard against stacking multiple
	// self-perpetuating tick chains (one immortal chain per unguarded schedule
	// call). Each chain clears its flag when it decides not to reschedule,
	// allowing a fresh chain to start on the next trigger.
	sidebarTickRunning bool
	notesTickRunning   bool

	// flashText is a transient status-bar message shown until flashUntil.
	// No dedicated timer is needed — the 1 s sizePollTick already repaints,
	// and the status-bar renderer checks flashUntil on every frame.
	flashText  string
	flashUntil time.Time
	// copyResultSeq is the newest clipboard write whose result Update has
	// applied, and copiedSel the selection marked copied by it, if any (see
	// takeCopyResult, clipboardChanged).
	copyResultSeq uint64
	copiedSel     *Selection
	// flashErr marks the live flash as a refusal or failure (setErrorFlash):
	// it lasts longer, and a routine setFlash does not replace it.
	flashErr bool

	// paneCountByDest is each destination's pane count from its last broadcast.
	// Summed by setDestPaneCount into the workspace size the adaptive scrollback
	// depth divides — a broadcast reports ONE host, this process holds all of them.
	paneCountByDest map[string]int

	// updateInfos maps a destination to the newer release ITS daemon
	// announced; drives the status-bar segment, the About row, and the
	// startup notice. Keyed rather than a single field because a client can
	// hold several daemons and each announces its own version — one field is
	// whatever broadcast last, so the status bar could describe a remote host
	// while a LOCAL project is on screen. Read through updateInfoFor /
	// activeUpdateInfo, never indexed directly at a call site.
	updateInfos map[string]*ipc.UpdateInfo

	// sawFirstState gates the once-per-launch update notice to the FIRST
	// WorkspaceStateMsg after attach — every broadcast thereafter (switch
	// tab, create pane, etc.) also carries the update key and would
	// otherwise reopen the dialog mid-session. The daemon re-announces its
	// update info to every newly-attached client, so the first broadcast is
	// exactly the "startup" moment the notice's spec calls for; the
	// status-bar segment already covers mid-session discovery.
	sawFirstState bool

	// applyUpdateOnExit signals cmd/quil/main.go to run the staged-update
	// swap after tea.Program returns (set by the apply confirm).
	applyUpdateOnExit bool

	// links holds ONE reconnectState per destination, keyed the way everything
	// else in this client is keyed: "" is the daemon a single connection routes
	// to, a host name is one of several. Absent means "never dropped" — linkOf
	// reads that as the zero value, so a session that never loses a link
	// allocates nothing. A map rather than a field is the whole point: one
	// daemon reconnecting leaves every other entry, and every other project's
	// input, untouched.
	//
	// redialFns is the matching dialer table. A destination with no dialer never
	// reconnects, which is what local sessions get and what keeps a dead local
	// daemon fatal — its panes died with it, so retrying would hide the loss.
	links     map[string]*reconnectState
	redialFns map[string]RedialFunc
	// cachedRemote is the last project set WRITTEN for each destination, so a
	// broadcast that changed nothing costs no disk write. In memory only.
	cachedRemote map[string][]CachedProject
	// saveRemoteProjectsFn is the cache writer, a seam so a test can count
	// writes without a temp dir per case. nil means SaveRemoteProjects.
	saveRemoteProjectsFn func(path string, list []CachedProject) error
	// dialDestFn connects a destination that is not in the table yet, and
	// redialDestFn builds the reconnect ladder for one once it is. Both are
	// supplied by cmd/quil (the ssh transport lives there); a Model without
	// them keeps working with the destinations it was constructed with, which
	// is every test Model.
	dialDestFn    DialFunc
	installDestFn InstallFunc
	redialDestFn  func(dest string) RedialFunc
}

// RemoteMode reports whether the daemon behind the ACTIVE project lives on
// another host.
//
// The active project's Dest is now the WHOLE answer. It used to be the union of
// that and a session-wide remoteDest field, because `quil --remote <host>`
// routed everything unstamped and stamped no project — so activeDest() read ""
// for a session that was entirely remote. That union had a known expiry, and
// this is it: once a client can hold a local daemon beside a remote one, a live
// session-wide flag answers "remote" for a LOCAL project the user is looking
// at, which is the wrong answer for every caller — the update controls it
// suppresses are wired to local disk, and the plugin availability it swaps out
// describes the wrong machine. --remote now keys its own connection by host, so
// its project carries a Dest like any other and nothing is lost.
func (m *Model) RemoteMode() bool { return m.remoteModeFor(m.activeDest()) }

// remoteModeFor reports whether dest names a daemon on another host — the
// per-destination counterpart to RemoteMode, for a call site that already knows
// which daemon it is asking about rather than defaulting to the active one.
//
// Trivial by construction, and kept as a named function anyway: "" means the
// local daemon EVERYWHERE in this client (a project's Dest, a tab's, the
// router's key, the Origin a local pump stamps), and this is where that
// convention is written down rather than re-derived at each call site.
func (m *Model) remoteModeFor(dest string) bool { return dest != "" }

// SetRecentCWDs replaces the remembered working-directory list.
//
// Exists because the list is scoped per remote destination while NewModel —
// which runs before the destination is known — can only load the local one.
// Kept as an explicit setter rather than a side effect inside SetRemoteDest:
// that setter is called from ~46 tests which build a Model directly and never
// set QUIL_HOME, and a disk read there would point every one of them at the
// developer's real ~/.quil.
func (m *Model) SetRecentCWDs(list []string) { m.recentCWDs = list }

// SetDestPaused records, before the program starts, that a destination's
// reconnects are paused ([[destinations]] paused = true). A pure setter for
// the SetRecentCWDs reason: it persists nothing — the value came from disk.
func (m *Model) SetDestPaused(dest string, paused bool) {
	if dest == "" {
		return
	}
	if !paused {
		delete(m.pausedDests, dest)
		delete(m.pausedAt, dest)
		return
	}
	if m.pausedDests == nil {
		m.pausedDests = map[string]bool{}
	}
	m.pausedDests[dest] = true
	// When the pause began, kept from the first call: pausing a paused host
	// again does not restart the clock.
	if _, ok := m.pausedAt[dest]; !ok {
		if m.pausedAt == nil {
			m.pausedAt = map[string]time.Time{}
		}
		m.pausedAt[dest] = m.clock()
	}
}

// NewModel builds the client.
//
// The first parameter is the Client INTERFACE rather than *ipc.Client so a
// *Router can be passed — the router is what multiplexes several daemons behind
// the single client the Model consumes, and it must be constructed before the
// Model rather than installed afterwards: tea.NewProgram takes the Model BY
// VALUE, so anything that reads back through a closure over main's copy would be
// frozen at startup.
// whatsNew is the post-upgrade window, resolved by the caller via
// ResolveWhatsNew and passed in rather than computed here — that resolution
// WRITES the last-run marker, and no constructor may write to $QUIL_HOME: a
// test building a Model without setting it would clobber the developer's real
// ~/.quil, invisibly, because dev.sh test runs with a throwaway /root. (This
// function still READS there via LoadInstances and LoadRecentCWDs; the write is
// what had to move.) Nil when there is nothing to show.
func NewModel(client Client, cfg config.Config, version string, registry *plugin.Registry, stalePlugins []plugin.StalePlugin, whatsNew *changelog.Window) Model {
	m := Model{
		client: client,
		cfg:    cfg,
		// Minted once per process, per D3: stable across this process's own
		// reconnects (it never changes after this), but a NEW process — a
		// closed and relaunched TUI — is a new client with a new id.
		clientID: uuid.NewString(),
		version:  version,
		devMode:  os.Getenv("QUIL_HOME") != "",
		// See the field comment: a terminal with no focus reporting never
		// corrects this, and assuming focused is the quiet failure.
		termFocused:      true,
		pluginRegistry:   registry,
		instanceStore:    LoadInstances(config.InstancesPath()),
		recentCWDs:       LoadRecentCWDs(config.RecentCWDsPath("")),
		mcpHighlights:    make(map[string]bool),
		viewCache:        &viewCacheBox{},
		mcpHighlightSeq:  make(map[string]int),
		notifications:    NewNotificationCenter(cfg.Notification.SidebarWidth, cfg.Notification.MaxEvents),
		migrationPlugins: stalePlugins,
		perfStats:        newEventLoopStats(),
		tabDragFromIdx:   -1,
		sidebarOpen:      cfg.UI.SidebarOpen,
		sidebarWidth:     cfg.UI.SidebarWidth,
		inputCh:          make(chan paneInput, inputForwardBuffer),
		inputDone:        make(chan struct{}),
		inputIdle:        make(chan struct{}),
		requestedTab:     make(map[string]pendingSwitch),
		now:              time.Now,
	}
	// Startup dialog priority: migration > what's-new > update-notice >
	// disclaimer. Migration blocks startup until every stale plugin is
	// resolved. What's-new outranks the disclaimer because it is specific to
	// this launch; the disclaimer reappears next time, as it always has. The
	// update notice is decided later, on the first broadcast, and its own guard
	// already yields to any dialog that is already open — returning BEFORE it
	// saves its marker, so the offer is not lost.
	if len(stalePlugins) == 0 {
		if whatsNew != nil {
			m.openWhatsNew(*whatsNew, dialogNone)
		} else if cfg.UI.ShowDisclaimer && len(disclaimerTips) > 0 {
			m.dialog = dialogDisclaimer
			m.disclaimerTipIdx = rand.Intn(len(disclaimerTips))
		}
	}
	// Installed here rather than in NewNotificationCenter's signature: the
	// center is also constructed directly by tests, and those must keep the
	// nil filter that shows everything.
	m.notifications.SetGroups(groupFilterFrom(cfg.Notification.Events))
	m.initKeymap()
	m.reconnectPlateau, m.reconnectMaxAttempts = resolveReconnect(cfg.Reconnect)
	return m
}

// initKeymap resolves the configured bindings into the dispatch keymap. Safe
// to call repeatedly; the last call wins.
func (m *Model) initKeymap() {
	m.keymap, m.keyConflicts = buildKeymap(m.cfg.Keybindings)
}

// SetClientID overrides the process-minted client id. Production calls this
// once, right after NewModel (cmd/quil/main.go), with the same processClientID
// hello sends — so hello and attach name one process identically. It also
// serves as a test seam: a test driving two Models as two "clients" of one
// daemon needs to give them distinct, known ids rather than two random UUIDs
// it cannot assert against.
func (m *Model) SetClientID(id string) { m.clientID = id }

// readOnlyFlash is what a disabled action says on a read-only destination.
const readOnlyFlash = "read-only connection — that action is disabled"

// SetDestRights records dest's rights for the Model and its router. Called by
// main before the program starts, and again from Update whenever a reconnect
// logs in, so the level is always the one the daemon granted last.
func (m *Model) SetDestRights(dest, rights string) {
	if m.destRights == nil {
		m.destRights = make(map[string]string)
	}
	m.destRights[dest] = rights
	if r, ok := m.client.(*Router); ok {
		r.SetDestRights(dest, rights)
	}
}

// destReadOnly reports whether dest was granted read-only rights: it sees
// the workspace and follows the daemon, and acts on nothing.
func (m Model) destReadOnly(dest string) bool { return m.destRights[dest] == ipc.RightsReadOnly }

// refuseReadOnly flashes why an action did nothing.
func (m *Model) refuseReadOnly() tea.Cmd {
	m.setErrorFlash(readOnlyFlash)
	return m.flashCmd()
}

// destRefusal is why an action that changes dest's workspace cannot run
// now: a read-only token, or a link that is down (linkDownReason). "" when
// it can. It is the ONE gate the workspace actions share — the context menus
// grey their rows on it, and the executors refuse on it.
//
// The link half exists because a parked link keeps its dead conn in the
// router: a rename, a mute, an attention mark or a group move sent there
// went nowhere, and the local copy showed a change no daemon ever made
// (manual retest, PR #256). Navigation, focus, scrolling and copying are
// this client's own and never ask.
func (m Model) destRefusal(dest string) string {
	if m.destReadOnly(dest) {
		return readOnlyFlash
	}
	return m.linkDownReason(dest)
}

// refuseDest flashes destRefusal(dest).
func (m *Model) refuseDest(dest string) tea.Cmd {
	m.setErrorFlash(m.destRefusal(dest))
	return m.flashCmd()
}

// noAdminFlash is what a daemon-wide action says on a connection whose token
// is not full: read-only and standard tokens both lack it.
const noAdminFlash = "this connection's token lacks full rights — that action is disabled"

// destCanAdmin reports whether dest may be sent admin-class messages (stop the
// daemon, reload its plugins, kill a process, set its overlay policy): the
// local socket and ssh record no rights, and a token must be full.
func (m Model) destCanAdmin(dest string) bool {
	r := m.destRights[dest]
	return r == "" || r == ipc.RightsFull
}

// refuseNoAdmin flashes why a daemon-wide action did nothing.
func (m *Model) refuseNoAdmin() tea.Cmd {
	m.setErrorFlash(noAdminFlash)
	return m.flashCmd()
}

// noRawArgsFlash is what an overlay or a plugin instance says on a connection
// whose token may not start a program by raw arguments.
const noRawArgsFlash = "this connection's token cannot start a program by raw arguments"

// destCanRawArgs reports whether dest accepts a create carrying raw program
// arguments — a plugin instance's instance_args, or an overlay pane: the local
// socket and ssh record no rights, and a token must be full. The daemon refuses
// both for a standard token, and the TUI sends them id-less, so the refusal
// would otherwise be silent: nothing happens and nothing says why.
func (m Model) destCanRawArgs(dest string) bool {
	r := m.destRights[dest]
	return r == "" || r == ipc.RightsFull
}

// refuseNoRawArgs flashes why an overlay or an instance did not start.
func (m *Model) refuseNoRawArgs() tea.Cmd {
	m.setErrorFlash(noRawArgsFlash)
	return m.flashCmd()
}

// rightsDest is the destination an action with no pane or tab of its own is
// aimed at, for the rights checks. It is activeDest — except before the first
// broadcast, and on a daemon that has none to report, when there is no
// project to name one: then it is the destination this client was started
// against, which is also where the router's sole-conn fallback sends.
// Answering "" there would read a read-only --connect session as local and
// full until its first broadcast.
func (m *Model) rightsDest() string {
	if p := m.cur(); p == nil || m.onlyOfflineProjects() {
		return m.homeDest
	}
	return m.activeDest()
}

// followedProject is the project a viewer of this broadcast shows: the one
// holding the daemon's active tab — the last switch any client made. The
// daemon's own active project is not that: a switch_tab into another project
// moves the active tab and leaves the active project where it was. It is the
// fallback for a frame whose active tab names no project.
func followedProject(state WorkspaceStateMsg) string {
	for _, t := range state.Tabs {
		if t.ID == state.ActiveTab && t.ProjectID != "" {
			return t.ProjectID
		}
	}
	return state.ActiveProject
}

// leavesViewerTab reports whether focusing paneID would move a read-only
// destination's view off what its daemon shows: a pane in another of its
// tabs, or — arriving from another destination's project — any project but
// the one the daemon has active. Focusing another pane of the tab on screen
// is not a switch and stays allowed.
func (m *Model) leavesViewerTab(paneID string) bool {
	pane, proj, tabIdx := m.findPaneAndTab(paneID)
	if pane == nil || proj == nil || !m.destReadOnly(proj.Dest) {
		return false
	}
	if tabIdx != proj.activeTab {
		return true
	}
	if proj == m.cur() {
		return false
	}
	follow := m.followProject[proj.Dest]
	return follow != "" && follow != proj.ID
}

// SetHomeDest records the destination this client was started against (see
// Model.homeDest). A pure setter, called once after NewModel.
func (m *Model) SetHomeDest(dest string) { m.homeDest = dest }

// isFollower reports whether this client is NOT the size master of dest, and
// there IS a master — see D4. A dest this client has never seen a broadcast
// for (m.sizeMaster is nil, or holds no entry for it) answers false: the zero
// value of "no master reported yet" must behave exactly like "no follower
// gate applies", which is what every pre-multi-client-sync test and every
// single-client session already assumes.
//
// A read-only destination is ALWAYS a follower, master or not. Its client is
// never eligible for the master role, so with no other client attached the
// daemon reports no master at all — and "no master" would otherwise hand the
// viewer its own geometry: VTs sized to its own boxes, rewrapping output the
// PTY was never resized to match, since a viewer can resize nothing.
func (m *Model) isFollower(dest string) bool {
	if m.destReadOnly(dest) {
		return true
	}
	master := m.sizeMaster[dest]
	return master != "" && master != m.clientID
}

// WindowSize returns the last known window dimensions for persistence.
func (m Model) WindowSize() (width, height int) {
	return m.lastWidth, m.lastHeight
}

// Config returns the current config (may be modified by user actions).
func (m Model) Config() config.Config { return m.cfg }

// FlushNotes writes any pending notes edits to disk. Safe to call when notes
// mode is inactive (no-op).
//
// Precondition: must be invoked AFTER tea.Program.Run has returned, when the
// Update goroutine is no longer pumping events. Calling concurrently with the
// Update loop is unsafe — the editor is mutable shared state.
func (m Model) FlushNotes() {
	if ed := m.notesEditor; ed != nil {
		if ed.Remote() {
			// Reached without requestQuit (close_tui, a lost link): no save
			// can be sent any more, so text none covers goes to a file.
			if text, ok := ed.Unsent(); ok {
				m.keepNoteText(ed.Dest(), ed.PaneID(), text, "Note not saved on the daemon")
			}
		} else if err := ed.Close(); err != nil {
			log.Printf("flush notes on exit: %v", err)
		}
	}
	// Backstop: the program has exited, so an answer can no longer arrive.
	m.writePendingNoteConflicts()
}

// ConfigChanged reports whether the config was modified and needs saving.
func (m Model) ConfigChanged() bool { return m.configChanged || len(m.pendingDests) > 0 }

// ApplyUpdateRequested reports whether the user confirmed applying the
// staged update; main.go acts on it after the program exits.
func (m Model) ApplyUpdateRequested() bool { return m.applyUpdateOnExit }

func (m Model) Init() tea.Cmd {
	log.Print("TUI Init — starting listener")
	startUpdateWatchdog(defaultWatchdogConfig())
	go m.inputForwarder()
	// The two color requests are OSC 10/11 queries whose answers feed the
	// unfocused dim's blend target. A terminal that ignores them simply never
	// replies — there is no timeout to run and nothing to retry, because the
	// fallback palette is already in place.
	return tea.Batch(
		m.listenForMessages(), resourceTickCmd(), sizePollTick(),
		tea.RequestForegroundColor, tea.RequestBackgroundColor,
	)
}

// msgTypeName avoids per-Update reflection for the hot message types; the
// default arm keeps unknown types observable via fmt.Sprintf("%T", msg).
func msgTypeName(msg tea.Msg) string {
	switch msg.(type) {
	case PaneOutputMsg:
		return "tui.PaneOutputMsg"
	case paneEventMsg:
		return "tui.paneEventMsg"
	case tea.KeyPressMsg:
		return "tea.KeyPressMsg"
	case tea.MouseMotionMsg:
		return "tea.MouseMotionMsg"
	case tea.MouseClickMsg:
		return "tea.MouseClickMsg"
	case tea.MouseWheelMsg:
		return "tea.MouseWheelMsg"
	case tea.MouseReleaseMsg:
		return "tea.MouseReleaseMsg"
	case tea.WindowSizeMsg:
		return "tea.WindowSizeMsg"
	case sizePollMsg:
		return "tui.sizePollMsg"
	case resizeTickMsg:
		return "tui.resizeTickMsg"
	case workSpinnerTickMsg:
		return "tui.workSpinnerTickMsg"
	case spinnerTickMsg:
		return "tui.spinnerTickMsg"
	case sidebarTickMsg:
		return "tui.sidebarTickMsg"
	case notesTickMsg:
		return "tui.notesTickMsg"
	case resourceTickMsg:
		return "tui.resourceTickMsg"
	case listenContinueMsg:
		return "tui.listenContinueMsg"
	case WorkspaceStateMsg:
		return "tui.WorkspaceStateMsg"
	default:
		return fmt.Sprintf("%T", msg)
	}
}

func (m Model) Update(msg tea.Msg) (retModel tea.Model, retCmd tea.Cmd) {
	// Permanently invalidate a stale manual tab-bar scroll anchor once its
	// tab is no longer the active one. tabBarManualMode's compare already
	// makes a MISMATCHED anchor inert for the current frame, but never
	// CLEARS it — so switching away and back to that same tab by any means
	// OTHER than a click (switchTabBy, a project switch and back, an MCP
	// jump, tab create/destroy reassigning the active tab) makes the
	// compare true again and resurrects a stale scroll window, sometimes
	// hiding the very tab that just became active.
	//
	// A single choke point on the NAMED RETURN, via defer, is deliberately
	// chosen over a reset sprinkled into every switch path: Update has
	// dozens of return statements and no other point they all pass
	// through, and a sprinkled reset is one a future switch path forgets.
	// The click-while-scrolled path (this function's MouseClickMsg branch)
	// re-arms the anchor to the newly active tab BEFORE returning, so by
	// the time this runs the anchor already matches and survives
	// unchanged; wheel-scroll (scrollTabBar) sets the anchor to the
	// CURRENT, unchanged active tab for the same reason.
	//
	// This defer runs on EVERY message Update ever sees — PTY output
	// included, the hottest path in the program — so the type assertion is
	// conditioned on normalizeTabScrollAnchor's own report of whether it
	// changed anything, and `retModel = mm` (a copy of the whole ~230-field
	// Model back into the interface, plus a heap allocation) executes only
	// on that rarer branch. The common case — the anchor already empty, or
	// already naming the still-active tab — costs one string compare and
	// nothing else.
	//
	// The held plugin dialogs (pluginfix.go) share the choke point for the
	// same reason: a dialog closing, a tab or project switch, a broadcast
	// that moved the active tab — each makes a held dialog eligible, and each
	// is a site a future path forgets. openHeldPluginDialog costs one map
	// length when nothing is held.
	defer func() {
		mm, ok := retModel.(Model)
		if !ok {
			return
		}
		changed := mm.normalizeTabScrollAnchor()
		// The list filter shares the choke point too: it belongs to whichever
		// list has the keyboard, and a dialog closing, Tab moving to another
		// field or one dialog replacing another each take the keyboard away
		// without passing through any one handler. One string compare when
		// nothing moved.
		if mm.syncListFilterScope() {
			changed = true
		}
		if mm.openHeldPluginDialog() {
			changed = true
			retCmd = tea.Batch(retCmd, tea.ClearScreen)
		}
		if changed {
			retModel = mm
		}
	}()
	// Typing guard (spec §8.1): a key that MOVES this client's own focus — a
	// pane-navigation key, the palette, the attention queue, pane history,
	// opening an overlay — retires the guard, so the next key reaches the pane
	// the user just chose instead of the one they left. Measured on the named
	// return, for the reason the defer above gives: every navigation path
	// returns through it, and a retire sprinkled into each is one a future path
	// forgets. switchTab also retires it itself, so choosing the tab focus is
	// already on still counts (a project switch always moves focus, since it
	// refuses the active project). Armed only while a guard is live, so an
	// ordinary keystroke pays nothing.
	if _, isKey := msg.(tea.KeyPressMsg); isKey && m.guardPaneID != "" {
		before := m.localFocus()
		defer func() {
			if mm, ok := retModel.(Model); ok && mm.guardPaneID != "" && mm.localFocus() != before {
				mm.retireTypingGuard()
				retModel = mm
			}
		}()
	}
	start := time.Now()
	markUpdateStart(start)
	defer func() {
		markUpdateEnd()
		m.perfStats.recordMsg(msgTypeName(msg), time.Since(start))
	}()
	// Render coalescing starts from "this frame must be rebuilt" and is lowered
	// only by branches audited as inert (see Model.skipRender). Resetting here
	// means the flag describes THIS message and can never leak into the next.
	m.skipRender = false
	m.skipHidden = false
	// A mouse report split across two reads arrives as an unknown head plus
	// key presses for its tail. Checked before anything treats those keys as
	// user input — they must not ack a pane or reach a PTY. A held or dropped
	// key returns before the prologue and mutates nothing, so the frame cannot
	// have moved; released keys replay through Update and render as usual.
	//
	// Terminal input is strictly ordered, so a click, a paste or another mouse
	// report arriving while a head is armed proves its tail is not coming: the
	// guard disarms, and any held keys go first, ahead of the input that
	// followed them. Any other message — a daemon broadcast, a Cmd result —
	// can land in the middle of a real tail, so it leaves the guard armed;
	// deliverHeld still routes each key to where it was typed if one of those
	// moved focus. The message is then handled as normal; its own branch may
	// mark the frame inert, so the defer re-arms rendering for delivered keys.
	if m.mouseTail.armed() && mouseTailFromTerminal(msg) {
		if held := m.mouseTail.reset(); len(held) > 0 {
			var heldCmd tea.Cmd
			m, heldCmd = m.deliverHeld(held)
			defer func() {
				if mm, ok := retModel.(Model); ok {
					mm.skipRender = false
					retModel = mm
				}
				retCmd = tea.Batch(heldCmd, retCmd)
			}()
		}
	}
	switch ev := msg.(type) {
	case uv.UnknownEvent:
		// Keys held for an earlier head go first, while the guard is disarmed,
		// so they are delivered rather than held again behind this head.
		var cmd tea.Cmd
		release := m.mouseTail.reset()
		if len(release) > 0 {
			m, cmd = m.deliverHeld(release)
		}
		if m.mouseTail.arm(ev, start) {
			m.skipRender = len(release) == 0
			return m, tea.Batch(cmd, m.mouseTail.expireCmd())
		}
		if len(release) > 0 {
			return m, cmd
		}
	case mouseTailExpireMsg:
		release := m.mouseTail.expire(ev.gen)
		if len(release) == 0 {
			m.skipRender = true
			return m, nil
		}
		return m.deliverHeld(release)
	case tea.KeyPressMsg:
		if !m.mouseTail.armed() {
			break
		}
		// The key's target is taken now, as it is held: where it was typed is
		// where it goes, whatever moves focus before it is delivered.
		switch verdict, held := m.mouseTail.feed(ev, start, m.effectiveFocus()); verdict {
		case mouseTailHold, mouseTailComplete:
			m.skipRender = true
			return m, nil
		case mouseTailRelease:
			// The held keys first, then this key as ordinary input — it is
			// not part of a report, so it goes wherever focus is now.
			var heldCmd, keyCmd tea.Cmd
			m, heldCmd = m.deliverHeld(held)
			m, keyCmd = m.replayKeys([]tea.KeyPressMsg{ev})
			return m, tea.Batch(heldCmd, keyCmd)
		}
	}
	// Local input answers the typing guard's ack hold (spec §8.1): a pane that
	// became focused only because ANOTHER client switched tabs must not read
	// as "seen" until the user actually looks at it, which a key or a mouse
	// click proves and a spinner tick or a PTY chunk does not. Cleared BEFORE
	// ackFocusedPane runs below, so the very keystroke that answers the guard
	// also acks the pane in the same Update call — there is no reason to make
	// the user press twice.
	//
	// A click also retires the typing guard outright, wherever it lands: the
	// user has left the keyboard, so nothing they type next is continuing
	// through the remote switch — and a click on the pane the remote switch
	// focused changes no focus, so only this can tell that choice apart.
	switch msg.(type) {
	case tea.KeyPressMsg:
		// Except held keys redirected to the pane they were typed into
		// (deliverHeld): they were typed BEFORE the switch, so they say
		// nothing about the pane it focused.
		if !m.mouseTail.redirecting {
			m.remoteFocusUnacked = false
		}
	case tea.MouseClickMsg:
		m.remoteFocusUnacked = false
		m.retireTypingGuard()
	}
	// Acknowledge the focused pane of the active tab before processing the
	// message — focusing is the acknowledgement; see ackFocusedPane.
	//
	// This clears a flag the tab bar and sidebar draw, so it can move the
	// screen even when the message itself is inert.
	//
	// prologueChangedView is named for the REGION, not for this call: every
	// mutation between here and the type switch runs on every message and can
	// therefore move the screen under an otherwise-inert one. Anything added to
	// that region must fold into this flag. It was called ackChangedView first
	// and covered only the ack — which is precisely how the context-menu prune
	// below was missed, shipping a cached frame that still drew a closed menu.
	prologueChangedView := m.ackFocusedPane()
	// Beside ackFocusedPane deliberately: this is the one point every message
	// passes through, and the sweep's own emptiness check makes it free in the
	// common case. It must not be an edge hook — see sweepOutstandingToasts.
	m.sweepOutstandingToasts()
	// Moving away from a pane is a trigger, exactly like leaving the app: a
	// pane that parked while you were looking at it was correctly suppressed,
	// and switching tab or project is the moment it becomes something you
	// cannot see. Keyed on the focused pane CHANGING so this costs one string
	// compare per message rather than a workspace walk.
	if cur := m.focusedPaneID(); cur != m.lastFocusedPaneID {
		m.lastFocusedPaneID = cur
		m.raiseDeferredToasts()
	}
	// A context menu whose target vanished (daemon reconciliation, pane
	// destroy, MsgDestroyProject from another client) closes itself. Single
	// choke point — no need to audit every pruning path.
	//
	// The three menu kinds are checked against their OWN target: a project or
	// tab menu has no paneID at all, so testing whether paneID resolves closed
	// it on the very next message — any spinner tick, PTY chunk or resize —
	// which is what the user saw as "the project menu flashes and vanishes".
	// paneID, projectID and tabID are mutually exclusive discriminators (see
	// ctxMenuState), so the final else arm is exactly the original pane case.
	// All three lookups are nil-safe.
	// Folded into prologueChangedView: View both DRAWS this menu and derives
	// v.MouseMode from it, so closing it here moves the screen — on a message
	// that may otherwise be inert.
	if m.ctxMenu.open() {
		if projectID := m.ctxMenu.projectID; projectID != "" {
			if m.projectByID(projectID) == nil {
				m.closeCtxMenu()
				prologueChangedView = true
			}
		} else if tabID := m.ctxMenu.tabID; tabID != "" {
			if m.projectOf(tabID) == nil {
				m.closeCtxMenu()
				prologueChangedView = true
			}
		} else if name := m.ctxMenu.groupName; name != "" {
			// A group menu has no paneID either; it closes when its group is
			// gone — deleted or renamed away by another path.
			if m.groups.indexOf(name) < 0 {
				m.closeCtxMenu()
				prologueChangedView = true
			}
		} else if pane, _, _ := m.findPaneAndTab(m.ctxMenu.paneID); pane == nil {
			m.closeCtxMenu()
			prologueChangedView = true
		}
	}
	// The resume key is checked BEFORE the freeze, or it would be swallowed with
	// every other keystroke. It cannot live inside freezeInput: that has a value
	// receiver and returns (tea.Cmd, bool), so it can neither clear the parked
	// state nor hand back a mutated Model. It IS scoped to the active
	// destination — it is a keypress, and keypresses go wherever the user is
	// typing.
	//
	// Any active ladder, not only a parked one: while it waits out a backoff
	// the key dials now instead of after the countdown (artyomsv/quil#299).
	// Taking the key from the pane costs nothing there, because enqueueInput
	// drops PTY bytes for a destination whose link is active anyway.
	//
	// Only while nothing else owns the keyboard. The palette query, a rename
	// and every dialog sit DOWNSTREAM of this check, so without the gate an "r"
	// typed into any of them retried the link and never reached the field.
	if link := m.linkOf(m.activeDest()); link.active && m.reconnectKeyFree() {
		if key, ok := msg.(tea.KeyPressMsg); ok && kbMatches(key.String(), reconnectResumeKey) {
			return m.retryNow(m.activeDest())
		}
	}
	// The same key for a destination with NO ladder running. The arm above
	// covers a ladder that parked itself; this covers the states that never
	// started one — needsInstall, needsUpgrade, and a host whose accepted
	// upgrade left it with a stopped daemon and nothing to dial it. Without
	// this the only way out of any of them is relaunching the client, which is
	// a poor answer for a tool whose whole point is that sessions survive.
	if p := m.cur(); p != nil && p.Offline != nil && p.Dest != "" && !m.linkOf(p.Dest).active && m.reconnectKeyFree() {
		if key, ok := msg.(tea.KeyPressMsg); ok && kbMatches(key.String(), reconnectResumeKey) {
			// A host paused at launch has no ladder either; the key resumes it,
			// which dials at once rather than arming a first backoff.
			if m.destPaused(p.Dest) {
				return m.resumeDest(p.Dest)
			}
			return m.retryOfflineDest(p.Dest)
		}
	}
	// A dead link drops input rather than queueing it. Placed ahead of the type
	// switch so input decisions are made in one place instead of in a branch
	// nobody updated.
	//
	// freezeInput is called UNCONDITIONALLY and owns the whole decision,
	// including which destination each message is scoped to. It used to sit
	// behind an active-destination check here, which made it unreachable
	// whenever the active project was healthy — and that silently disabled the
	// per-destination gate for a delayed paste, whose target pane can belong to
	// a different daemon than the one on screen. A gate in two places is a gate
	// in neither.
	if cmd, frozen := m.freezeInput(msg); frozen {
		// A frozen buttonless move is dropped like any input, so it is inert —
		// and all-motion reporting (on while the sidebar is painted) delivers
		// one per pointer move, which would otherwise rebuild the frame each
		// time for as long as the link is down.
		if mm, ok := msg.(tea.MouseMotionMsg); ok && mm.Button == tea.MouseNone {
			m.skipRender = !prologueChangedView
		}
		return m, cmd
	}
	switch msg := msg.(type) {
	case ActivatePaneMsg:
		// Validated a third time. The value has already passed
		// ParseActivateURI and the pipe listener, but this is the boundary that
		// actually moves the user's focus, and jumpToPane is reached from five
		// other callers that owe it nothing.
		if !notify.ValidPaneID(msg.PaneID) {
			return m, nil
		}
		_, cmd := m.jumpToPane(msg.PaneID)
		return m, cmd

	case tea.FocusMsg:
		// DEC 1004. Arriving at all is the proof that this terminal reports
		// focus — see the focusEverReported field comment.
		m.termFocused = true
		m.focusEverReported = true
		return m, nil

	case tea.ForegroundColorMsg:
		m.termFg = msg.Color
		return m, nil

	case tea.BackgroundColorMsg:
		m.termBg = msg.Color
		return m, nil

	case tea.BlurMsg:
		m.termFocused = false
		m.focusEverReported = true
		// Leaving is itself the trigger. An agent that parked or finished while
		// you were watching produced a rising edge that was correctly
		// suppressed — without this, walking away never surfaces it.
		m.raiseDeferredToasts()
		return m, nil

	case tea.WindowSizeMsg:
		// Poll echo: size matches both the applied and any pending value —
		// nothing to do. Keeps the 1s size poll free when idle.
		//
		// Gated on `sized`, not on the attach ledger. Those are two different
		// questions now — has the terminal reported a geometry, versus which
		// daemons have been attached — and only the first belongs here. A
		// destination left unattached by a failed send is one whose connection
		// is broken, so its pump reports the loss and finishReconnect attaches
		// it; making the 1 s size poll a second retry path would only race that.
		if m.sized && msg.Width == m.width && msg.Height == m.height &&
			msg.Width == m.pendingWidth && msg.Height == m.pendingHeight {
			// Inert: the branch reports a size we already hold and touches
			// nothing. The 1 s poll makes this one of the most frequent
			// messages the TUI sees.
			m.skipRender = !prologueChangedView
			return m, nil
		}
		log.Printf("WindowSizeMsg: %dx%d", msg.Width, msg.Height)
		m.pendingWidth = msg.Width
		m.pendingHeight = msg.Height
		m.lastWidth = msg.Width
		m.lastHeight = msg.Height
		m.resizeSeq++

		// A taller terminal shows more rows, which lowers the What's New
		// dialog's scroll ceiling. The renderer clamps its own copy, so
		// nothing draws wrong — but the STORED offset would sit above the new
		// limit and cost one dead key press before the view moved.
		if m.dialog == dialogWhatsNew {
			m.clampWhatsNewScroll()
		}

		// First resize: apply immediately for initial attach
		if !m.sized {
			m.sized = true
			m.width = msg.Width
			m.height = msg.Height
			m.resizeTabs()
			log.Print("first WindowSizeMsg — attaching to every daemon")
			// Sequenced, not `return m, tea.Batch(…, m.attachAllDests())`. Go
			// orders function CALLS within a statement left to right, but says
			// nothing about a plain operand like `m` against them — and
			// attachAllDests has a pointer receiver that lazily allocates the
			// attach ledger. Copy `m` into the return slot first and the ledger
			// is lost, so the next real resize attaches every destination a
			// SECOND time and replays every ghost buffer twice. gc happens to
			// evaluate the calls first today; nothing requires it to.
			//
			// wakeOfflineDests rides the same statement for the same reason, and
			// belongs on THIS branch specifically rather than the "subsequent
			// resize" code below: an unresized session hits the poll-echo guard
			// above on every later tick and never reaches that code at all, so
			// wiring the wake-up there would mean a host merely switched off at
			// launch never redials until the user actually resizes the window.
			// This branch runs exactly once, unconditionally, which is what a
			// launch-time wake-up needs.
			// The launch drain, on THIS branch for the same reason
			// wakeOfflineDests is here: it runs exactly once, unconditionally,
			// and an unresized session never reaches the subsequent-resize code
			// below — so a host stale at launch would never be offered.
			//
			// A STATEMENT, not an operand of the return: promptNextUpgrade has
			// a pointer receiver and mutates dialog state, and Go says nothing
			// about the order of a plain `m` against calls in the same
			// statement. The same hazard the ledger comment above documents.
			m.promptNextUpgrade()
			resize, attach, wake := m.resizeAllPanes(), m.attachAllDests(), m.wakeOfflineDests()
			geom := m.clientGeometryCmd()
			return m, tea.Batch(resize, attach, wake, geom)
		}

		// A destination can join the router after the first resize (a host that
		// was unreachable at launch, brought back by its reconnect ladder), and
		// a send that failed leaves its dest unattached on purpose. Retrying
		// here is what picks both up — the 1 s size poll makes it a bounded
		// wait rather than a wedge. Batched into the returns below rather than
		// returned on its own: a resize that ALSO needs an attach still has to
		// be debounced like any other.
		attach := m.attachAllDests()

		// Full-screen dialogs (migration, disclaimer) have no panes to
		// resize via IPC, so apply immediately — debouncing would leave
		// m.width stale during the delay, causing rendering artifacts
		// (e.g., on window maximize).
		if m.dialog == dialogPluginMigration || m.dialog == dialogDisclaimer {
			m.width = msg.Width
			m.height = msg.Height
			return m, attach
		}
		// The launch path's drain point. SeedOfflineDest runs before the
		// program starts, so the queue it fills has to be opened from inside
		// Update — and a WindowSizeMsg always arrives, which makes this the one
		// arm guaranteed to run on every startup. A no-op once the queue is
		// empty, and gated on dialogNone so it never displaces a dialog the
		// user is already answering.
		m.promptNextUpgrade()

		// Debounce subsequent resizes
		seq := m.resizeSeq
		return m, tea.Batch(attach, tea.Tick(150*time.Millisecond, func(t time.Time) tea.Msg {
			return resizeTickMsg{seq: seq}
		}))

	case offlineDestMsg:
		// No relisten, deliberately — see offlineDestMsg's doc comment.
		if !m.canReconnect(msg.dest) {
			log.Printf("offline destination %s has no dialer; leaving it parked", msg.dest)
			m.linkFor(msg.dest).parked = true
			return m, nil
		}
		p := m.projectForDest(msg.dest)
		if p == nil || p.Offline == nil || !p.Offline.Kind.laddered() {
			return m, nil
		}
		return m.beginReconnect(msg.dest, errors.New("unreachable at launch"))

	case linkLostMsg:
		// The generation check retires a report from a SUPERSEDED client, and it
		// applies to the single-connection path ONLY. There finishReconnect
		// swaps m.client wholesale, so a loop still parked in the dead client's
		// Receive will report a death that stopped mattering. A router is never
		// swapped: its r.in is one channel for the life of the session and the
		// drop arrives as data on it, so there is nothing for a session
		// generation to identify — and checking one here was a live bug, since
		// any OTHER destination's reconnect bumped clientGen and this drop was
		// then discarded with no ladder ever started.
		if !m.isRouter() && msg.gen != m.clientGen {
			log.Printf("ignoring link loss from gen %d (current %d)", msg.gen, m.clientGen)
			return m, nil
		}
		// An import in flight on the dead link can never be answered; the
		// first shared frame after the reattach sends it again.
		m.forgetImportFor(msg.dest)
		// The listen loop stopped when it returned this message, and with a
		// router that loop is the ONLY reader of every other daemon's messages —
		// leaving it unarmed parks a healthy daemon's output behind a dead one's
		// reconnect ladder, for as long as the ladder climbs. Re-armed only for
		// a router: on the single-connection path the client itself is dead, so
		// a fresh Receive fails instantly and re-arming is a hot loop.
		// finishReconnect owns the re-arm there instead.
		var relisten tea.Cmd
		if m.isRouter() {
			relisten = m.listenForMessages()
		}
		// Its plugin dialogs go with its panes: a reconnect's daemon does not
		// resend them (its per-run dedupe stands), and one left held would send
		// to a conn that no longer exists.
		relisten = tea.Batch(relisten, m.dropPluginDialogsFor(msg.dest))
		if !m.canReconnect(msg.dest) {
			// Quitting is right for a session whose ONLY daemon just died: its
			// panes died with it and there is nothing left to show. It is wrong
			// for one of several — a local daemon crashing would take down the
			// view of remote work that is still running perfectly well. The
			// surviving daemons keep the session; the dead one gets an honest
			// banner instead of a countdown that will never fire.
			if m.lastDaemon(msg.dest) {
				return m, tea.Quit
			}
			log.Printf("link to %s lost with no way to reconnect it; other daemons keep the session: %v",
				m.linkHost(msg.dest), msg.err)
			m.handleLinkLost(msg.dest, msg.err)
			m.linkFor(msg.dest).parked = true
			return m, relisten
		}
		mdl, cmd := m.beginReconnect(msg.dest, msg.err)
		return mdl, tea.Batch(relisten, cmd)

	case redialTickMsg:
		// msg.attempt is checked, not just carried. It makes a second concurrent
		// dial impossible by construction rather than by argument: only the tick
		// for the attempt currently armed can start one, so the "slow attempt
		// completing after a fast one" case the result branch guards against has
		// no way to arise in the first place. Per destination, since two ladders
		// can be climbing at once and their attempt numbers are unrelated — and
		// so is the generation, for the same reason.
		//
		// dialing and parked retire a tick too. retryNow dials the ARMED
		// attempt itself, so the tick for that attempt is still current by
		// number when it fires: dialing drops it while that dial runs, and
		// parked drops it after a permanent failure parked the link at the same
		// number.
		//
		// A pause retires it the same way: pauseDest bumps nothing, so the tick
		// armed before the pause is still current by number.
		link := m.linkOf(msg.dest)
		if msg.gen != link.gen || !link.active || msg.attempt != link.attempt || link.dialing || link.parked ||
			m.destPaused(msg.dest) {
			return m, nil
		}
		m.linkFor(msg.dest).dialing = true
		return m, m.redialCmd(msg.dest)

	case redialResultMsg:
		// Dropped for a superseded generation even when it carries a LIVE
		// client: a slow attempt completing after a fast one would otherwise
		// replace a working connection with a second one, leaving the first
		// with a listen loop nobody reads.
		if msg.gen != m.linkOf(msg.dest).gen || !m.linkOf(msg.dest).active {
			// The !active half mirrors the tick branch above. Without it a
			// failure result arriving with active already false would call
			// scheduleRedial, incrementing attempt and arming a tick that the
			// tick branch then drops for !active — leaving a session with no
			// timer, no banner, and no way back.
			if msg.client != nil {
				// Closed through the seam because tui.Client is only
				// Send/Receive: this package structurally cannot release the
				// ssh child behind it, and dropping the reference leaks that
				// child plus its remote `quil --stdio` for the whole session.
				log.Printf("releasing late reconnect from gen %d (current %d)", msg.gen, m.clientGen)
				m.closeClient(msg.client)
			}
			return m, nil
		}
		// The dial this result answers is over, whatever it says. Cleared only
		// past the generation check: a stale result is not the dial in flight.
		m.linkFor(msg.dest).dialing = false
		if msg.err != nil && errors.Is(msg.err, ErrRemoteVersionMismatch) {
			// The ladder cannot fix this: every further attempt re-authenticates
			// and re-fails until the far side is upgraded. Stop it and let the
			// sidebar offer the upgrade instead.
			if p := m.projectForDest(msg.dest); p != nil && p.Offline != nil {
				p.Offline.Kind = offlineNeedsUpgrade
				p.Offline.Detail = msg.err.Error()
			}
			ls := m.linkFor(msg.dest)
			ls.active, ls.parked = false, false
			// The offer this comment used to promise. Until now "let the
			// sidebar offer the upgrade instead" described nothing: the sidebar
			// had no such affordance, so a link that drifted out of version
			// mid-session went quiet with no way to act on it in the tool.
			m.enqueueUpgradePrompt(msg.dest, msg.err.Error(), offlineNeedsUpgrade)
			m.promptNextUpgrade()
			return m, nil
		}
		// msg.client == nil with no error is not a success. A dialer returning
		// a typed nil pointer produces a non-nil interface, so this check is
		// the last place that can catch it before Receive panics on it.
		if msg.err != nil || msg.client == nil {
			if msg.err == nil {
				msg.err = errors.New("dialer returned no connection")
			}
			link := m.linkFor(msg.dest)
			link.lastErr = msg.err
			if errors.Is(msg.err, ErrLinkPermanent) {
				// Every reconnect is a full authentication, so retrying a
				// rejected key produces a steady stream of failed auths from the
				// operator's own address — which a default fail2ban sshd jail
				// bans, locking them out of a host that was never unreachable.
				// The banner stays up: the session is paused, not over.
				link.parked = true
				log.Printf("remote: parking reconnect to %s after a permanent failure: %v",
					m.linkHost(msg.dest), msg.err)
				return m, nil
			}
			// Paused while this dial was in flight: the failure is recorded
			// for the banner, and no next attempt is armed. The ladder stays
			// active so r and Resume still have a link to act on.
			if m.destPaused(msg.dest) {
				log.Printf("remote: reconnect to %s failed while paused; not retrying: %v",
					m.linkHost(msg.dest), msg.err)
				return m, nil
			}
			// [reconnect] max_attempts used up: park exactly like a permanent
			// failure, with the limit as the reason instead of the ssh error.
			// A manual r on a link parked here dials once without moving the
			// attempt number (retryNow), so its failure lands here again and
			// re-parks at once: the limit is still reached, and the press asked
			// for one try, not for a fresh allowance.
			if m.attemptLimitReached(msg.dest) {
				link.parked = true
				link.lastErr = fmt.Errorf("%w after %d attempts — last error: %s",
					errReconnectGaveUp, link.attempt, firstErrLine(msg.err.Error()))
				log.Printf("remote: parking reconnect to %s: %v", m.linkHost(msg.dest), link.lastErr)
				return m, nil
			}
			return m.scheduleRedial(msg.dest)
		}
		// Before finishReconnect: the reattach it sends, and the unseen
		// marks it restates, go through the router's rights gate.
		if msg.login {
			m.SetDestRights(msg.dest, msg.rights)
		}
		// A dial that was already in flight when the user paused SUCCEEDED: it
		// is adopted, since the authentication already happened and a live link
		// costs nothing more. The success also ends the pause, in memory and in
		// the config — a pause is "stop trying to reach a host that is down",
		// and leaving a host that is up paused would skip it at the next launch
		// with nothing on screen saying why.
		m.clearDestPause(msg.dest)
		return m.finishReconnect(msg.dest, msg.client)

	case sizePollMsg:
		// Inert: re-arms the tick and issues the console-grid probe as Cmds.
		// The model is untouched.
		m.skipRender = !prologueChangedView
		return m, tea.Batch(sizePollProbe, sizePollTick())

	case resizeTickMsg:
		if msg.seq != m.resizeSeq {
			return m, nil // stale tick, newer resize pending
		}
		// Anchor coordinates are stale after a reflow — cheapest correct
		// answer is to close.
		m.closeCtxMenu()
		m.width = m.pendingWidth
		m.height = m.pendingHeight
		m.resizeTabs()
		// Also resize an active overlay pane so the daemon's PTY tracks the new size.
		var overlayCmds []tea.Cmd
		overlayCmds = append(overlayCmds, m.resizeAllPanes())
		// The debounced report of THIS client's own window size, to every
		// connected destination — see clientGeometryCmd. Riding the same
		// debounce point as resizeAllPanes rather than the raw tea.WindowSizeMsg
		// is deliberate: a resize burst (dragging the window edge) would
		// otherwise cost one client_geometry per intermediate size report.
		overlayCmds = append(overlayCmds, m.clientGeometryCmd())
		// EVERY tab, not just the active one. An overlay pane sits outside the
		// layout tree, so resizeAllPanes never walks it (it iterates
		// tab.Leaves()) and diffResizes keeps no sizedOnce ledger for it —
		// these commands are the only resize an overlay ever receives. That
		// made the active-tab-only sweep the one place terminalPaintable could
		// withhold a resize with nothing owed afterwards: an overlay opened
		// while the terminal was too small, on a tab left in the background,
		// would keep its spawn-time size for the rest of its life.
		for _, tab := range m.allTabs() {
			if tab.overlayVisible && tab.overlayPane != nil {
				overlayCmds = append(overlayCmds, m.overlayResizeCmd(tab))
			}
		}
		return m, tea.Batch(overlayCmds...)

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case tea.MouseClickMsg:
		// Per-press trace for modified clicks — the mouse twin of handleKey's
		// modified-key trace. [logging] level = "debug" (the dev build's
		// default) shows exactly which modifiers the terminal delivered, which
		// is how the pane drag's chord was verified in Windows Terminal.
		if msg.Mod != 0 {
			logger.Debug("mouse click: button=%v x=%d y=%d alt=%t ctrl=%t shift=%t",
				msg.Button, msg.X, msg.Y, msg.Mod.Contains(tea.ModAlt),
				msg.Mod.Contains(tea.ModCtrl), msg.Mod.Contains(tea.ModShift))
		}
		// A click can change the active pane, so a sequence completed after one
		// would target a different pane than the one the prefix was pressed in.
		m.cancelSequence()
		if msg.Mod.Contains(tea.ModCtrl) {
			return m, nil
		}
		// The full-screen read-only viewer paints over EVERYTHING — panes,
		// sidebar, lazygit overlay — so it owns the mouse while it is open.
		// Checked ahead of every swallow below: a tab that happens to have an
		// overlay pane would otherwise eat clicks aimed at a dialog drawn on
		// top of it.
		if m.viewerOwnsMouse() {
			return m.handleViewerMouseClick(msg)
		}
		// A modal is up: the panes are not on screen, so nothing below may act
		// on them. clearDragState aborts a drag armed before the dialog opened.
		if m.modalSwallowsMouse() {
			m.clearDragState()
			return m, nil
		}
		// Overlay visible: swallow all mouse clicks (keyboard-only v1).
		// clearDragState ensures no drag flag stays set from before the overlay opened.
		// The context menu can never be open while the lazygit overlay is
		// visible, so this swallow is safe to keep ahead of the ctxMenu check.
		if tab := m.activeTabModel(); tab != nil && tab.overlayVisible {
			m.clearDragState()
			return m, nil
		}
		// Context menu open: it owns the mouse. Checked BEFORE the sidebar
		// swallow — the menu is drawn (compositor overlay) on TOP of the
		// sidebar, so a menu clamped near the right edge can show rows over
		// the sidebar strip. Input priority must match paint priority: if
		// the sidebar check ran first, a click on a menu row that happens
		// to overlap the strip would be silently swallowed by the sidebar
		// instead of executing the visibly-topmost menu item. Click on an
		// enabled row executes; anywhere else inside the box is swallowed;
		// outside closes — and an outside RIGHT-click falls through to the
		// open path below so it re-targets in one gesture (OS-menu
		// convention), which may include falling into the sidebar swallow
		// next if the retarget lands there.
		if m.ctxMenu.open() {
			if row, inside := ctxMenuHitRow(m.ctxMenu, msg.X, msg.Y); inside {
				if msg.Button == tea.MouseLeft && row >= 0 && m.ctxMenu.items[row].enabled {
					return m.executeCtxMenuItem(m.ctxMenu.items[row])
				}
				return m, nil
			}
			m.closeCtxMenu()
			if msg.Button != tea.MouseRight {
				return m, nil // closing click is consumed, never arms a drag
			}
		}
		// Sidebar overlay region: the press belongs to the sidebar, not
		// the pane rendered beneath it. Clear drag flags so no half-armed
		// drag survives the press, then let the sidebar ACT on it — this
		// used to swallow every click and do nothing with it, which is why
		// the notification list was keyboard-only.
		if m.sidebarSwallowsMouse(msg.X, msg.Y) {
			m.clearDragState()
			return m.handleNotificationClick(msg)
		}
		// Project sidebar: a RESERVED left column, so the press belongs to
		// it and never to a pane — the pane area starts at its right edge.
		// Ordered after the context menu and the notification overlay (both
		// paint on top of it) and before the pane region (which it
		// displaces), so input priority matches paint priority. The whole
		// strip is swallowed, not just its actionable rows: letting a click
		// on a heading fall through would arm a drag-selection at a column
		// the user never clicked on.
		//
		// It must also stay ahead of the Y==0 tab-bar branch below, which
		// is a bare row test: the tab bar starts at the sidebar's right
		// edge, so at row 0 the sidebar's own PROJECTS heading is what the
		// user clicked, and the strip claims it here.
		// Checked BEFORE projectSidebarSwallowsMouse: the zone's left column
		// is the sidebar's OWN last column, which that branch would otherwise
		// swallow as a row click — so the edge would be ungrabbable from the
		// side the user aims at it from.
		if msg.Button == tea.MouseLeft && m.hitTestSidebarEdge(msg.X, msg.Y) {
			m.beginSidebarDrag()
			return m, nil
		}
		if m.projectSidebarSwallowsMouse(msg.X, msg.Y) {
			m.clearDragState()
			var cmd tea.Cmd
			switch msg.Button {
			case tea.MouseLeft:
				if kind, idx := m.sidebarHit(msg.X, msg.Y); kind != "" {
					// A press on a project row also arms a reorder drag; the
					// motion handler moves the row once the pointer crosses a
					// neighbour's midpoint (trackProjectDrag). Armed BEFORE the
					// activate call, whose value receiver carries the flag on.
					// A read-only destination's projects and tabs are never
					// dragged: the order and the group membership are its
					// daemon's, and a viewer cannot change them.
					switch kind {
					case sidebarRowProject:
						if idx >= 0 && idx < len(m.projects) && m.destRefusal(m.projects[idx].Dest) == "" {
							m.projectDragging = true
							m.projectDragKey = groupMember{Dest: m.projects[idx].Dest, ID: m.projects[idx].ID}
							m.projectDragPressY = msg.Y
						}
					case sidebarRowTab:
						if m.destRefusal(m.rightsDest()) == "" {
							m.sidebarTabDragging = true
							m.sidebarTabDragIdx = idx
						}
					case sidebarRowGroup:
						m.groupDragging = true
						if idx >= 0 && idx < len(m.groups.Groups) {
							m.groupDragName = m.groups.Groups[idx].Name
						}
						m.groupDragMoved = false
					}
					return m.activateSidebarRow(kind, idx)
				}
			case tea.MouseRight:
				// Rename/Destroy for a project row, and the pane menu for a
				// pane row. The pane context menu further down never reaches
				// here — the sidebar swallow returns first — so both kinds
				// need their own open call.
				switch kind, idx := m.sidebarHit(msg.X, msg.Y); kind {
				case sidebarRowProject:
					if idx >= 0 && idx < len(m.projects) {
						m.openProjectCtxMenu(m.projects[idx], msg.X, msg.Y)
					}
				case sidebarRowTab:
					// Opens the tab menu without focusing or switching — unlike
					// the pane row below, OPENING needs no active-tab contract
					// satisfied first. Rename is the one item that switches to
					// the target tab before acting (executeTabCtxMenuItem), so
					// it can edit the tab the menu opened for rather than
					// whichever one happened to be active.
					if tabs := m.curTabs(); idx >= 0 && idx < len(tabs) {
						m.openTabCtxMenu(tabs[idx], msg.X, msg.Y)
					}
				case sidebarRowGroup:
					// The header menu: rename, collapse/expand, move, delete.
					m.openGroupCtxMenu(idx, msg.X, msg.Y)
				case sidebarRowPane:
					// Right-click FOCUSES the pane first, exactly like
					// left-click (activateSidebarRow → focusSidebarPane) —
					// reversing an earlier "does not move focus" decision.
					// Required, not cosmetic: eight of the ten dispatched
					// menu items (Rename, Restart, Close, Mute, Notes, Focus,
					// Lazygit, History) are shared with the keybinding and
					// command-palette paths and resolve their target through
					// the ACTIVE tab's ACTIVE pane internally. Widening all
					// eight handlers to accept an explicit target pane was
					// the larger risk (it would touch every other caller
					// too); focusing first satisfies their existing contract
					// instead. The updated Model — and its switchTab IPC
					// cmd, when the pane's tab was not already active — must
					// carry forward, or the daemon never learns the tab
					// changed.
					//
					// The row is resolved BEFORE the focus, from the model
					// the click was hit-tested against. Resolving it after
					// was correct too — sidebarRows' order, index and
					// tabIdx are all independent of which tab is active,
					// and focusSidebarPane's scroll is a no-op for a row
					// that is on screen by definition — but that is two
					// separate arguments about a strip that moves, both
					// load-bearing for a menu that then acts on the pane
					// it names. Reading it once removes the question.
					row, rowOK := m.sidebarRowAt(msg.X, msg.Y)
					updated, focusCmd := m.activateSidebarRow(sidebarRowPane, idx)
					// Comma-ok, not a bare assertion: activateSidebarRow is
					// typed tea.Model, which is the signature that invites
					// someone to return something else — and a failed assertion
					// here PANICS inside the Update loop. Degrading to "no focus
					// change" keeps the menu open on the row that was clicked.
					if next, ok := updated.(Model); ok {
						m = next
					}
					cmd = focusCmd
					// findPaneAndTab spans every project and PaneModel is
					// a pointer, so a pre-focus id resolves to the same
					// pane on the updated model.
					if rowOK && row.paneID != "" {
						if pane, _, _ := m.findPaneAndTab(row.paneID); pane != nil {
							m.openCtxMenu(pane, msg.X, msg.Y)
						}
					}
				}
			}
			return m, cmd
		}
		// Right-click: copy the active selection to the clipboard. While
		// notes mode is on, the editor's selection takes priority. Notes
		// mode has no context menu, so right-click there copies even with
		// copy_on_select on.
		if msg.Button == tea.MouseRight {
			if m.notesMode && m.notesEditor.HasSelection() {
				text := m.notesEditor.ExtractSelection()
				m.notesEditor.ClearSelection()
				return m, copyTextCmd(text, "notes")
			}
			if m.selection != nil {
				// A selection copy_on_select already copied is dropped and
				// the menu below opens instead of copying it a second time,
				// but only when that menu will open. Any other selection (a
				// keyboard one, or one in notes mode or mid-rename, where no
				// menu opens) is copied as before, never dropped uncopied.
				if m.cfg.UI.CopyOnSelect && m.selection.copied && m.paneMenuAllowed() {
					m.selection = nil
				} else {
					text := m.paneSelectionText()
					m.selection = nil
					return m, copyTextCmd(text, "pane")
				}
			}
			// No selection anywhere: open the pane context menu for the
			// pane under the cursor, or the tab menu for the tab bar.
			// Suppressed while a modal dialog, rename edit, or notes mode
			// owns input (the lazygit overlay and sidebar swallows already
			// returned above).
			if m.paneMenuAllowed() {
				if msg.Y == 0 {
					// The sidebar's own columns at row 0 are already
					// swallowed above; hitTestTab answers -1 for the scroll
					// markers and empty bar space, so nothing opens there.
					if idx := m.hitTestTab(msg.X); idx >= 0 {
						if tabs := m.curTabs(); idx < len(tabs) {
							m.openTabCtxMenu(tabs[idx], msg.X, msg.Y)
						}
					}
					return m, nil // row 0 is never a pane
				}
				if rect := m.paneRectAt(msg.X, msg.Y); rect != nil && rect.Pane != nil {
					m.openCtxMenu(rect.Pane, msg.X, msg.Y)
				}
			}
			return m, nil
		}
		if msg.Button == tea.MouseLeft {
			if msg.Y == 0 {
				// Tab bar — prime the drag tracker so subsequent motion at
				// Y=0 reorders. clearDragState first enforces the
				// "one drag at a time" invariant.
				m.clearDragState()
				if idx := m.hitTestTab(msg.X); idx >= 0 {
					// A viewer's tab order is the daemon's: no reorder drag.
					if m.destRefusal(m.rightsDest()) == "" {
						m.tabDragFromIdx = idx
					}
					// Checked BEFORE switchTab moves the active tab: manual
					// mode is a statement about the tab being LEFT, and
					// switchTab itself never touches the anchor (that is
					// what lets an ordinary switch fall back to auto). A
					// click while scrolled re-arms the anchor on the tab
					// being ENTERED so the bar keeps showing this window
					// instead of re-centering on the click.
					wasManual := m.tabBarManualMode()
					cmd := m.switchTab(idx)
					if wasManual {
						if tabs := m.curTabs(); idx >= 0 && idx < len(tabs) {
							m.tabScrollAnchor = tabs[idx].ID
							// The click's own tab just grew by the active
							// "* " prefix (two cells) — re-check it is
							// still painted in the window we just kept,
							// nudging forward (or falling back to auto
							// mode) if the growth pushed it off the end.
							m.ensureTabVisibleInScrollWindow(idx)
						}
					}
					return m, cmd
				}
			} else if msg.Y < m.height-1 {
				// The pane-drag chord (panedrag.go) arms a drag of the pane
				// under the press, AHEAD of the notes editor, split border,
				// scrollbar and selection arms — so it never starts any of
				// them, and a press that cannot arm is swallowed rather than
				// falling through to one (a busy tab also flashes why). Not in
				// notes mode: the editor owns the layout there, and the click
				// behaves as before.
				if paneDragModifier(msg.Mod) && !m.notesMode {
					m.clearDragState()
					m.selection = nil
					cmd := m.beginPaneDrag(msg.X, msg.Y)
					return m, cmd
				}
				// Notes editor click takes priority — the document anchor
				// is resolved once at click time so motion events can't
				// drift it if ScrollTop changes mid-drag.
				clicks := m.registerClick(msg.X, msg.Y)
				if row, col, ok := m.notesEditorPosAt(msg.X, msg.Y); ok {
					m.clearDragState()
					if (clicks == 2 && m.notesEditor.SelectWordAt(row, col)) ||
						(clicks == 3 && m.notesEditor.SelectSentenceAt(row, col)) {
						m.selection = nil
						m.notesPaneFocused = false
						return m, m.copyOnSelectCmd(m.notesEditor.ExtractSelection(), "notes")
					}
					m.notesMouseDown = true
					m.mouseStartX = msg.X
					m.mouseStartY = msg.Y
					m.notesAnchorRow = row
					m.notesAnchorCol = col
					m.selection = nil
					m.notesPaneFocused = false
					m.notesEditor.SetCursor(row, col)
					return m, nil
				}
				// Split-border click arms a drag-resize. Checked BEFORE
				// the scrollbar so the drawn split line (both border
				// glyphs) always grabs the border: the left glyph sits
				// inside the left pane's widened scrollbar hit zone and
				// would otherwise be swallowed silently — worst on panes
				// with no scrollback, where the eaten click gives no
				// feedback at all. The border zone never extends left of
				// the drawn line (asymmetric extent, layout.go), so the
				// scrollbar's drawn thumb column stays clickable.
				if hit := m.hitTestSplitBorder(msg.X, msg.Y); hit != nil {
					// A viewer shows the daemon's split ratios: the press is
					// refused rather than arming a drag whose layout write
					// would be dropped, leaving this tree diverged for good.
					if m.destRefusal(m.rightsDest()) != "" {
						m.clearDragState()
						cmd := m.refuseDest(m.rightsDest())
						return m, cmd
					}
					m.clearDragState()
					m.splitDragNode = hit.Node
					m.splitDragRect = *hit
					m.splitDragRatio = hit.Node.Ratio
					m.selection = nil
					m.setSplitDragHighlight(hit, true)
					return m, nil
				}
				// Scrollbar click jumps the thumb and starts a drag. The
				// rect is captured once so a window resize mid-drag doesn't
				// drift the mapping.
				if rect := m.hitTestScrollbar(msg.X, msg.Y); rect != nil {
					m.clearDragState()
					rect.Pane.ScrollToRelY(msg.Y-(rect.OY+1), rect.H-2)
					m.scrollDragPaneID = rect.Pane.ID
					m.scrollDragRect = *rect
					m.selection = nil
					return m, nil
				}
				// Pane area — start tracking for drag selection. Wide-canvas
				// preview panes route through previewPosAt in
				// updateMouseSelection, so a drag here arms normally.
				m.clearDragState()
				m.mouseDown = true
				m.mouseStartX = msg.X
				m.mouseStartY = msg.Y
				m.selection = nil
				if m.notesMode && m.notesEditor != nil {
					m.notesPaneFocused = true
				}
				// Double-click selects the word under the pointer, triple-click
				// the sentence. The drag is disarmed so the release keeps the
				// selection instead of treating the press as a focus click.
				if (clicks == 2 && m.selectWordAt(msg.X, msg.Y)) ||
					(clicks == 3 && m.selectSentenceAt(msg.X, msg.Y)) {
					m.mouseDown = false
					return m, m.copyPaneSelectionOnSelect()
				}
			}
		}
		return m, nil

	case tea.MouseMotionMsg:
		if m.viewerOwnsMouse() {
			return m.handleViewerMouseMotion(msg)
		}
		if m.modalSwallowsMouse() {
			return m, nil
		}
		// Overlay visible: swallow all motion (keyboard-only v1). The sidebar
		// takes no click meanwhile, so it shows no hover either.
		if tab := m.activeTabModel(); tab != nil && tab.overlayVisible {
			if msg.Button == tea.MouseNone && !m.setSidebarHover(sidebarHoverKey{}) {
				m.skipRender = !prologueChangedView
			}
			return m, nil
		}
		// Context menu open: hover moves the cursor; everything else is
		// swallowed so no drag can advance underneath the popup.
		if m.ctxMenu.open() {
			if row, inside := ctxMenuHitRow(m.ctxMenu, msg.X, msg.Y); inside && row >= 0 && m.ctxMenu.items[row].enabled {
				m.ctxMenu.cursor = row
			}
			return m, nil
		}
		// Buttonless motion only ever moves the sidebar hover. All-motion
		// reporting is on whenever the sidebar is (View), so this fires on every
		// pointer move over the whole terminal — and a drag is always driven
		// with the button held, so nothing below may see it: a release lost
		// outside the window would otherwise leave a drag following a pointer
		// nobody is pressing. An unchanged hover is inert and serves the cached
		// frame, or every move would rebuild it.
		if msg.Button == tea.MouseNone {
			if !m.setSidebarHover(m.sidebarHoverAt(msg.X, msg.Y)) {
				m.skipRender = !prologueChangedView
			}
			return m, nil
		}
		// Drag dispatch — at most one branch is active (clearDragState
		// invariant). Off-Y=0 motion during a tab drag pauses reorder but
		// keeps the drag alive so the user can return to the tab bar
		// without releasing.
		if m.paneDrag.active() {
			m.trackPaneDrag(msg.X, msg.Y)
			return m, nil
		}
		if m.tabDragFromIdx >= 0 && msg.Y == 0 {
			// The move waits for the pointer to cross the hovered tab's
			// MIDDLE (dragSlot) — moving on first contact is what made the
			// drag flip-flop and overshoot, see dragSlot for the mechanics.
			x := msg.X - m.projectSidebarWidth()
			if x < 0 {
				// Stated rather than implied. No span starts before 0, so
				// tabSpanAt would miss anyway — but hitTestTab guards this
				// explicitly and an invariant that holds by accident in one of
				// two readers of the same geometry is one edit from not holding.
				return m, nil
			}
			if span, ok := m.tabSpanAt(x); ok && m.tabDragFromIdx < len(m.curTabs()) {
				from := m.tabDragFromIdx
				if to := dragSlot(from, span.index, x, span.start, span.width); to != from {
					// Same second line as trackSidebarTabDrag: a drag armed
					// before the rights turned read-only reorders nothing.
					if m.destRefusal(m.curTabs()[from].Dest) != "" {
						m.clearDragState()
						cmd := m.refuseDest(m.curTabs()[from].Dest)
						return m, cmd
					}
					tabID := m.curTabs()[from].ID
					if m.moveTab(from, to) {
						m.tabDragFromIdx = to
						return m, m.sendReorderTab(tabID, to)
					}
				}
			}
			return m, nil
		}
		if m.groupDragging {
			m.trackGroupDrag(msg.X, msg.Y)
			return m, nil
		}
		if m.projectDragging {
			// A drag starts only once the pointer leaves the press ROW.
			// Sideways jitter on it is still a click — and the press already
			// switched projects, which can shift every row below a collapsed
			// group, so this y may now name a different row than was pressed.
			if !m.projectDragMoved && msg.Y == m.projectDragPressY {
				return m, nil
			}
			m.projectDragMoved = true
			// Sequenced: trackProjectDrag mutates m through a pointer receiver.
			cmd := m.trackProjectDrag(msg.X, msg.Y)
			return m, cmd
		}
		if m.sidebarTabDragging {
			cmd := m.trackSidebarTabDrag(msg.X, msg.Y)
			return m, cmd
		}
		if m.scrollDragPaneID != "" {
			if pane := m.activePaneByID(m.scrollDragPaneID); pane != nil {
				rect := m.scrollDragRect
				pane.ScrollToRelY(msg.Y-(rect.OY+1), rect.H-2)
			}
			return m, nil
		}
		if m.splitDragNode != nil {
			m.dragSplitBorder(msg.X, msg.Y)
			return m, nil
		}
		if m.sidebarDragging {
			m.trackSidebarDrag(msg.X)
			return m, nil
		}
		if m.notesMouseDown && m.notesMode && m.notesEditor != nil {
			row, col, ok := m.notesEditorPosAt(msg.X, msg.Y)
			if !ok {
				return m, nil
			}
			if !m.notesEditor.HasSelection() {
				m.notesEditor.BeginSelection(m.notesAnchorRow, m.notesAnchorCol)
			}
			m.notesEditor.ExtendSelection(row, col)
			return m, nil
		}
		if m.mouseDown {
			tab := m.activeTabModel()
			if tab != nil && tab.Root != nil {
				tabH := m.height - chromeHeight
				m.updateMouseSelection(tab, msg.X, msg.Y, tabH)
			}
		}
		return m, nil

	case tea.MouseReleaseMsg:
		if m.viewerOwnsMouse() {
			// The selection stays; release only ends the drag, and copies
			// it when copy_on_select is on.
			wasDragging := m.viewerMouseDown
			m.viewerMouseDown = false
			if e := m.tomlEditor; wasDragging && e.Sel != nil && !e.Sel.IsEmpty() {
				return m, m.copyOnSelectCmd(editorExtractText(e.Lines, e.Sel), "viewer")
			}
			return m, nil
		}
		if m.modalSwallowsMouse() {
			m.clearDragState()
			return m, nil
		}
		// Overlay visible: clear any stale drag state and swallow the release.
		if tab := m.activeTabModel(); tab != nil && tab.overlayVisible {
			m.clearDragState()
			return m, nil
		}
		if m.ctxMenu.open() {
			return m, nil // no drags can be live while the menu is open
		}
		// A pane drag commits (or cancels) on release — finishPaneDrag.
		if m.paneDrag.active() {
			cmd := m.finishPaneDrag(msg.X, msg.Y)
			return m, cmd
		}
		// A split-border drag commits on release: one PTY resize per pane
		// plus the persisted layout ratio (finishSplitDrag), highlight off.
		if m.splitDragNode != nil {
			return m, m.finishSplitDrag()
		}
		// The sidebar edge commits on release for the same reason the split
		// border does: one PTY resize per pane, once, rather than per motion
		// event.
		if m.sidebarDragging {
			return m, m.finishSidebarDrag()
		}
		// A group-header press ends here: a click toggles, a drag saves.
		if m.groupDragging {
			cmd := m.finishGroupDrag(msg.X, msg.Y)
			return m, cmd
		}
		// A project drag's release decides group membership (finishProjectDrag).
		if m.projectDragging {
			cmd := m.finishProjectDrag(msg.X, msg.Y)
			return m, cmd
		}
		// A tab drag or scrollbar drag terminates here with no further
		// processing — they don't share the click-vs-drag pane-focus
		// fall-through path below.
		if m.tabDragFromIdx >= 0 || m.scrollDragPaneID != "" || m.sidebarTabDragging {
			m.clearDragState()
			return m, nil
		}
		if m.notesMouseDown {
			m.clearDragState()
			return m, m.copyOnSelectCmd(m.notesEditor.ExtractSelection(), "notes")
		}
		if m.mouseDown {
			m.mouseDown = false
			if m.selection == nil {
				// No drag — treat as click for pane focus. Skip when notes
				// mode is active so the editor stays bound to its pane
				// regardless of where the user clicks.
				tab := m.activeTabModel()
				if tab != nil && tab.Root != nil && !tab.FocusMode() && !m.notesMode {
					tabH := m.height - chromeHeight
					if pane := tab.Root.FindPaneAt(m.mouseStartX, m.mouseStartY, m.projectSidebarWidth(), 1, m.paneAreaWidth(), tabH); pane != nil {
						if old := tab.ActivePaneModel(); old != nil {
							old.Active = false
						}
						pane.Active = true
						tab.ActivePane = pane.ID
					}
				}
			} else if m.selection.Anchor != m.selection.Cursor {
				// A drag made a selection: copy_on_select copies it now. A
				// "drag" that never left the cell it was pressed in is a
				// click with pointer jitter; copying its one character
				// would replace the clipboard on what was meant as a click.
				return m, m.copyPaneSelectionOnSelect()
			}
		}
		return m, nil

	case tea.MouseWheelMsg:
		if m.viewerOwnsMouse() {
			m.scrollViewer(msg.Button)
			return m, nil
		}
		// The history list is a scrolling list drawn over the panes; without
		// this the wheel would scroll a pane's scrollback behind the modal.
		if m.dialog == dialogCommandHistory {
			m.scrollHistoryList(msg.Button)
			return m, nil
		}
		// Every other modal has nothing to scroll, but the panes behind it must
		// not scroll either.
		if m.modalSwallowsMouse() {
			return m, nil
		}
		if m.ctxMenu.open() {
			return m, nil // wheel is swallowed while the menu is open
		}
		// Overlay visible: swallow wheel events (keyboard-only v1).
		if tab := m.activeTabModel(); tab != nil && tab.overlayVisible {
			return m, nil
		}
		// Wheel over the sidebar overlay scrolls the sidebar, and must not
		// reach the pane beneath it.
		if m.sidebarSwallowsMouse(msg.X, msg.Y) {
			return m.handleNotificationWheel(msg)
		}
		// The project sidebar's reserved column scrolls its own PANES section;
		// the pane the wheel would otherwise scroll is not the one under the
		// cursor.
		if m.projectSidebarSwallowsMouse(msg.X, msg.Y) {
			// The two vertical buttons are matched EXPLICITLY, as every other
			// wheel consumer in this package does. tea.MouseWheelMsg also
			// carries MouseWheelLeft/Right (a trackpad or shift-scroll emits
			// them), and collapsing the button to `== MouseWheelUp` made both
			// of those read as "not up" and scrolled the body DOWN. The swallow
			// stays OUTSIDE the switch: a horizontal notch aimed at the strip
			// must not fall through to the pane area either.
			switch msg.Button {
			case tea.MouseWheelUp:
				m.scrollSidebar(true)
			case tea.MouseWheelDown:
				m.scrollSidebar(false)
			}
			return m, nil
		}
		// Wheel over the tab bar scrolls the strip instead of switching tabs
		// or reaching a pane beneath it. Y==0 is the bar's own row (row 0 of
		// the pane column, same test hitTestTab's click branch uses); the
		// four buttons are matched explicitly, as every other wheel consumer
		// in this package does, for the same reason the sidebar branch above
		// states it — collapsing to `== MouseWheelUp` reads a trackpad's
		// Left/Right notch as "not up" and falls through to the pane.
		if msg.Y == 0 && msg.X >= m.projectSidebarWidth() {
			switch msg.Button {
			case tea.MouseWheelUp, tea.MouseWheelLeft:
				m.scrollTabBar(-1)
			case tea.MouseWheelDown, tea.MouseWheelRight:
				m.scrollTabBar(1)
			}
			return m, nil
		}
		lines := m.cfg.UI.MouseScrollLines
		if lines < 1 {
			lines = 3
		}
		if tab := m.activeTabModel(); tab != nil {
			if pane := tab.ActivePaneModel(); pane != nil {
				// Apps that requested mouse tracking (opencode, claude-code,
				// vim, htop, lazygit, …) scroll their own viewport. Forward
				// the wheel to the PTY — these run on the alternate screen,
				// which never feeds Quil's scrollback, so local scrolling is a
				// silent no-op. One event per wheel notch matches a real
				// terminal; the app applies its own scroll step.
				if pane.MouseTracking() {
					// Only forward when we can resolve the pane's rect: a nil rect
					// means the layout is momentarily unsettled (rapid tab switch,
					// split-then-focus), and forwarding with a (0,0) origin would
					// hand any-event tracking (?1003) a bogus cursor position.
					// Either way this pane's local scrollback is never populated
					// (alt-screen), so swallow the event rather than scrolling it.
					if rect := m.activePaneRect(); rect != nil {
						// The two vertical buttons are matched explicitly, as
						// every other wheel consumer in this package does:
						// tea.MouseWheelMsg also carries MouseWheelLeft/Right
						// (a trackpad or shift-scroll emits them), and
						// collapsing the button to `== MouseWheelUp` read
						// both of those as "not up" and forwarded them to
						// the app as wheel DOWN. There is no horizontal
						// mouse-wheel escape sequence to forward instead, so
						// they are swallowed here — not forwarded, and not
						// scrolled locally either, since this pane's
						// scrollback is never populated on the alt screen.
						var up bool
						switch msg.Button {
						case tea.MouseWheelUp:
							up = true
						case tea.MouseWheelDown:
							up = false
						default:
							return m, nil
						}
						relX := msg.X - rect.OX - 1
						relY := msg.Y - rect.OY - 1
						// A follower's grid is cut or padded into this box,
						// so box coordinates are not grid coordinates; a notch
						// over the padding has no cell to send.
						relX, relY, inGrid := followerGridPos(pane, relX, relY)
						if !inGrid {
							return m, nil
						}
						if seq := pane.wheelForwardSeq(up, relX, relY); seq != nil {
							logger.Debug("wheel: forward pane=%s type=%s btn=%v rel=(%d,%d) seq=%q (local n=%v b=%v a=%v sgr=%v daemonTrack=%v)",
								pane.ID, pane.Type, msg.Button, relX, relY, string(seq),
								pane.mouseNormal, pane.mouseButton, pane.mouseAny, pane.mouseSGR, pane.daemonMouseTracking)
							m.sendInputToPane(pane.ID, seq)
						}
					}
					return m, nil
				}
				if msg.Button == tea.MouseWheelUp {
					pane.ScrollUp(lines)
				} else if msg.Button == tea.MouseWheelDown {
					pane.ScrollDown(lines)
				}
			}
		}
		return m, nil

	case sequenceTimeoutMsg:
		// Local timer: this arm must NOT re-arm listenForMessages. The
		// generation compare is what stops a cancelled sequence's in-flight
		// tick from clearing the one started after it.
		if msg.gen == m.pendingGen {
			m.cancelSequence()
		}
		return m, nil

	case tea.PasteMsg:
		// A list that has the keyboard owns the paste, ahead of every other
		// route, whether or not its filter was started.
		if spent, cmd := m.pasteIntoListFilter(msg.Content); spent {
			m.cancelSequence()
			return m, cmd
		}
		if m.templatePaste(msg.Content) {
			m.cancelSequence()
			return m, nil
		}
		// Paste bypasses handleKey and lands in the PTY, so an armed prefix
		// would read the next keystroke as a sequence step.
		m.cancelSequence()
		if m.dialog == dialogGroupName {
			// The group-name dialog owns input like the palette does: without
			// this branch the paste would fall through to sendClipboardToPane
			// and be typed into the pane behind it (a trailing CR could run it).
			m.groupEdit.appendPaste(msg.Content)
			m.clearGroupNameRefusal()
			return m, nil
		} else if m.dialog == dialogPluginMigration && m.migrationLeft != nil && !m.migrationRightFocus {
			text := msg.Content // InsertMultiLine turns CR line breaks into newlines
			m.migrationLeft.InsertMultiLine(text)
			m.migrationLeft.Dirty = true
			return m, nil
		} else if m.dialog == dialogTOMLEditor && m.tomlEditor != nil {
			text := msg.Content // InsertMultiLine turns CR line breaks into newlines
			m.tomlEditor.InsertMultiLine(text)
			m.tomlEditor.Dirty = true
			return m, nil
		} else if m.dialog == dialogSandboxSettings {
			// The page owns paste on every row: outside edit mode the generic
			// dialogEdit arm below misses it, and the paste fell through to
			// sendClipboardToPane — a trailing CR ran it in the hidden pane.
			// While editing the image it is sanitized and bounded like a
			// keypress.
			m.pasteIntoSandboxSettings(msg.Content)
			return m, nil
		} else if m.dialog == dialogKeySettings && !m.dialogEdit {
			// Outside edit mode the generic arm below misses it, and the paste
			// would be typed into the hidden pane behind the page.
			return m, nil
		} else if m.dialog == dialogArchive && !m.dialogEdit {
			// Nothing on the list takes a paste, and it must not be typed into
			// the hidden pane behind it.
			return m, nil
		} else if m.dialog == dialogArchive {
			m.appendArchiveFolder(msg.Content)
			return m, nil
		} else if m.dialog != dialogNone && m.dialogEdit {
			m.dialogInput += sanitizeDialogInput(msg.Content)
			return m, nil
		} else if m.notesMode && m.notesEditor != nil && !m.notesPaneFocused {
			// Only while the EDITOR has focus. With the bound pane focused the
			// paste falls through to it, like every keystroke does — the
			// terminal's own Ctrl+V arrives here, not through handleKey, so
			// this is the one paste path the notes focus split never reached.
			text := msg.Content // InsertMultiLine turns CR line breaks into newlines
			m.notesEditor.HandlePaste(text)
			return m, nil
		} else if m.dialog == dialogCommandPalette {
			// Fold pasted text into the fuzzy query, keeping only printable runes
			// (same guard as typed input — drops newlines, tabs, control bytes).
			// Without this branch the paste would fall through to
			// sendClipboardToPane and be injected into the hidden pane's PTY — an
			// input-isolation break and a clipboard leak into a background shell
			// (a trailing newline could even execute it).
			m.palette.query += sanitizePaletteQuery(msg.Content)
			return m.afterPaletteQueryChange()
		} else if m.dialog == dialogProjectPick {
			// Same isolation break as the palette above, and the same fix: fold
			// into the fuzzy query rather than falling through to
			// sendClipboardToPane, which would type it into the hidden pane
			// behind the picker (a trailing newline could run it).
			m.projectPick.query += sanitizePaletteQuery(msg.Content)
			return m.afterProjectPickQueryChange()
		} else if m.dialog == dialogTabPick {
			// Same isolation break, same fix, for the "Move to tab…" picker.
			m.tabPick.query += sanitizePaletteQuery(msg.Content)
			return m.afterTabPickQueryChange()
		} else {
			// Empty bracketed-paste content means the terminal (e.g. Windows
			// Terminal on Ctrl+V) fired a paste for a clipboard that holds an
			// image but no text. Route to the same image-capable path the
			// F8/Ctrl+Alt+V keypress uses (pasteClipboard's image fallback) so
			// screenshot paste works on Ctrl+V again.
			if msg.Content == "" {
				logger.Debug("PasteMsg: empty content, routing to image-capable pasteClipboard")
				return m, m.pasteClipboard()
			}
			m.sendClipboardToPane(msg.Content)
			// Schedule re-render after PTY echo arrives to update cursor position
			return m, tea.Tick(100*time.Millisecond, func(_ time.Time) tea.Msg { return pasteRefreshMsg{} })
		}

	case clipboardPastedMsg:
		if m.templatePaste(msg.text) {
			return m, nil
		}
		if msg.passthrough {
			m.sendPasteKeyToPaneID(msg.paneID)
			return m, nil
		}
		// The clipboard read happened on a tea.Cmd goroutine; the ENQUEUE
		// happens here, on the Update goroutine, so paste joins the ordered
		// input queue at a defined point relative to the keys around it, and
		// goes to the pane that was active when the paste was requested.
		m.sendClipboardToPaneID(msg.paneID, msg.text)
		// Schedule re-render after PTY echo arrives to update cursor position
		return m, tea.Tick(100*time.Millisecond, func(_ time.Time) tea.Msg { return pasteRefreshMsg{} })

	case sandboxImagePasteMsg:
		return m, m.startSandboxImagePaste(msg.paneID, msg.dest, msg.png)

	case pasteImageRespMsg:
		cmd := m.applyPasteImageResp(msg)
		if msg.local {
			return m, cmd
		}
		// An IPC response: MUST re-arm the listen loop.
		return m, tea.Batch(m.listenForMessages(), cmd)

	case pasteImageTimeoutMsg:
		// A local timer: does NOT re-arm the listen loop.
		m.applyPasteImageTimeout(msg.gen)
		return m, nil

	case pasteRefreshMsg:
		return m, nil // triggers re-render with updated VT emulator cursor

	case dialogPasteMsg:
		m.dialogInput += sanitizeDialogInput(string(msg))
		return m, nil

	case editorPasteMsg:
		if m.templatePaste(string(msg)) {
			return m, nil
		}
		if m.dialog == dialogPluginMigration && m.migrationLeft != nil && !m.migrationRightFocus {
			text := string(msg) // InsertMultiLine turns CR line breaks into newlines
			m.migrationLeft.InsertMultiLine(text)
			m.migrationLeft.Dirty = true
		} else if m.dialog == dialogTOMLEditor && m.tomlEditor != nil {
			text := string(msg) // InsertMultiLine turns CR line breaks into newlines
			m.tomlEditor.InsertMultiLine(text)
			m.tomlEditor.Dirty = true
		} else if m.notesMode && m.notesEditor != nil {
			text := string(msg) // InsertMultiLine turns CR line breaks into newlines
			m.notesEditor.HandlePaste(text)
		}
		return m, nil

	case templateReplyMsg:
		cmd := m.applyTemplateReply(msg)
		return m, tea.Batch(cmd, m.listenForMessages())
	case templateRequestTimeoutMsg:
		if m.templateUI.pending && m.templateUI.requestID == string(msg) {
			m.templateUI.pending = false
			m.templateUI.err = "Template request timed out; check the destination daemon."
		}
		return m, nil
	case PaneOutputMsg:
		cmd, changedView := m.handlePaneOutput(msg)
		// Only the active tab is rendered, so output from any other pane leaves
		// the frame identical. Folds in the prologue exactly as the four inert
		// message types do — an unacked focus change or a pruned context menu
		// is a real change this arm must not swallow.
		m.skipRender = !changedView && !prologueChangedView
		// Attributed in View, not here: this arm knows a skip was INTENDED,
		// only View knows one happened.
		m.skipHidden = m.skipRender
		if cmd != nil {
			return m, tea.Batch(cmd, m.listenForMessages())
		}
		return m, m.listenForMessages()

	case paneSettleRepaintMsg:
		return m, tea.ClearScreen

	case projectGroupsSaveFailedMsg:
		// A local save result, not an IPC response: no listenForMessages here.
		m.setErrorFlash(groupSaveFailedFlash)
		return m, m.flashCmd()

	case flashExpireMsg:
		// Clear flash only if it hasn't been refreshed by a newer setFlash call.
		// A flash that is still live waits out its own remainder: flashCmd
		// ticks after flashDuration, and an error flash lasts longer.
		if left := m.flashUntil.Sub(m.clock()); left > 0 {
			return m, tea.Tick(left, func(time.Time) tea.Msg { return flashExpireMsg{} })
		}
		m.flashText = ""
		m.flashErr = false
		return m, nil

	case spinnerTickMsg:
		// Advance spinner frame for the resuming/preparing pane. Exactly one
		// tick chain per pane: spinnerTickRunning (set at the start site) is
		// cleared here when the chain stops, so a re-arm can start a fresh one
		// without ever stacking two chains (which would double the frame rate).
		pane := m.spinnerTargetPane(msg.paneID)
		if pane == nil {
			return m, nil
		}
		// Keep the indicator alive until the pane's first live output
		// (min display met) or the safety cap — not a fixed 2s timer. A pane
		// waiting on a worktree checkout is exempt from both; see
		// spinnerRunning.
		if pane.spinnerRunning() {
			pane.spinnerFrame = msg.frame
			nextFrame := msg.frame + 1
			paneID := msg.paneID
			return m, tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
				return spinnerTickMsg{paneID: paneID, frame: nextFrame}
			})
		}
		// Chain stopped: settled, or no longer resuming/preparing.
		pane.resuming = false
		pane.preparing = false
		pane.clearBootLabel()
		pane.spinnerTickRunning = false
		return m, nil

	case workSpinnerTickMsg:
		// Self-stopping loop: only keep ticking while a pane is mid-turn.
		if !m.anyPaneWorking() {
			m.workTickRunning = false
			return m, nil
		}
		m.workSpinnerFrame++
		// Mirror the shared frame onto every working pane so the top-border
		// spinner (rendered inside PaneModel.View) stays in sync with the tab.
		for _, tab := range m.allTabs() {
			if tab.Root == nil {
				continue
			}
			for _, p := range tab.Leaves() {
				if p != nil && p.working {
					p.workFrame = m.workSpinnerFrame
				}
			}
		}
		return m, m.workSpinnerTick()

	case destDialedMsg:
		// Discard an answer for a host the user has since retyped: the dial is
		// slow enough that editing the field during one is ordinary, and
		// applying a stale result would point the form at a machine the user
		// has already moved on from.
		if msg.dest != m.projectFormDialing {
			return m, nil
		}
		m.projectFormDialing = ""
		if msg.err != nil {
			// The host answered with something provisioning can fix — no quil
			// at all, or one too old for this client to attach to. Do it rather
			// than making the user leave the dialog for `quil remote setup`:
			// the machinery is the same, only the entry point differs, and a
			// user who just named a host has already said where they want to
			// work.
			// At most ONE install per host per session. A dial that still
			// reports the binary missing right after a successful install
			// means something the install cannot fix — it landed somewhere the
			// non-interactive PATH does not cover, or the recorded path never
			// reached the dialer — and offering again just spins: install,
			// retry, 127, install. Observed as a five-second loop. The CLI
			// path has healRemoteRecord for the same hazard. The guard is
			// shared with the upgrade because the loop is: a daemon that still
			// reports the old version after an upgrade did not restart, and
			// pushing the same archive again cannot change that.
			if note := installOffer(msg.err, msg.dest); note != "" && m.installDestFn != nil && !m.installedDests[msg.dest] {
				if m.installedDests == nil {
					m.installedDests = map[string]bool{}
				}
				m.installedDests[msg.dest] = true
				m.projectFormInstalling = msg.dest
				// Busy, not an error: the host answered and Quil is working on
				// it. Rendered as a red ✗ this read as the failure the line
				// below reports, which is a different outcome entirely.
				m.setFormBusy(note)
				return m, m.installDest(msg.dest)
			}
			m.setFormError("cannot connect: " + truncateToWidth(sanitizeRemoteText(msg.err.Error()), formMsgDetailCap))
			return m, nil
		}
		// Before adoptDest, whose attach goes through the router's rights gate.
		if msg.login {
			m.SetDestRights(msg.dest, msg.rights)
		}
		attach := m.adoptDest(msg.dest, msg.client)
		m.setFormOK("connected to " + sanitizeRemoteText(msg.dest))
		m.projectFormDest = msg.dest
		m.projectFormCursor = projectRowRootDir
		m.resetDirBrowseState()
		// Sequenced, not batched with the browse: adoptDest writes the attach
		// ledger onto this Model, and the browse must be requested against the
		// destination it just installed.
		browse := m.requestBrowseDirForDest(msg.dest, "", "", "")
		return m, tea.Batch(attach, browse)

	case destInstalledMsg:
		// The in-tool upgrade offer's own completion, checked FIRST because it
		// has nothing to do with the New Project dialog whose field the filter
		// below reads. Without this arm the message matched nothing and was
		// discarded, and since runRemoteSetup stops the remote daemon as part
		// of the push, "discarded" meant the host was left with no daemon and
		// no dial to start one.
		if m.upgradingDests[msg.dest] {
			delete(m.upgradingDests, msg.dest)
			return m.finishDestUpgrade(msg)
		}
		if msg.dest != m.projectFormInstalling {
			return m, nil // the user moved on, same as a stale dial
		}
		m.projectFormInstalling = ""
		// ClearScreen on BOTH arms: runRemoteSetup still narrates its progress
		// to stderr, which is the real terminal underneath this dialog, so
		// whatever it printed has to be painted over before the user reads the
		// result. Threading a writer through it is the proper fix; repainting
		// is what keeps the screen honest until then.
		if msg.err != nil {
			m.setFormError("install failed: " + truncateToWidth(sanitizeRemoteText(msg.err.Error()), formMsgDetailCap))
			return m, tea.ClearScreen
		}
		// Provisioned — retry the dial that failed. Retrying rather than
		// assuming success is the point: the install proves a binary is on
		// disk, not that this client can attach to the daemon it starts, and
		// the version gate still has to run.
		m.projectFormDialing = msg.dest
		// Still busy: the install landed but the dial that proves it has not run
		// yet, and a blank line here would read as "finished" for the seconds
		// that retry takes.
		m.setFormBusy("installed on " + sanitizeRemoteText(msg.dest) + " — reconnecting…")
		return m, tea.Batch(tea.ClearScreen, m.dialDest(msg.dest))

	case PluginErrorMsg:
		// Filed, never opened here: it used to replace whatever dialog was
		// open (the hazard move_pane_test.go documents) and it describes a
		// pane that may not be on screen. Update's choke point opens it when
		// both are right, and merges a second frame for the same pane.
		m.notePluginDialog(msg)
		return m, m.listenForMessages()

	case pluginFixRespMsg:
		cmd := m.applyPluginFixResp(msg)
		return m, tea.Batch(cmd, m.listenForMessages())

	case WorkspaceStateMsg:
		// Refuse state from a destination the Model has forgotten. Router.Remove
		// closes the pump's stop channel and every publish point checks it, but
		// that only covers a pump PARKED in Receive — a broadcast already in the
		// buffer is still delivered, and one that passed the check just before
		// Remove wins the select about half the time. applyWorkspaceState treats
		// a broadcast as authoritative for its dest, so a late one re-appends
		// the projects the user just dismissed, and they come back unusable:
		// knownDests no longer lists the dest, so nothing re-attaches it and
		// every send for its panes is dropped. Dropping the state here rather
		// than trying to purge the channel keeps the fix at the one boundary
		// that knows what the Model currently holds.
		if !m.destConnected(msg.Dest) {
			log.Printf("ignoring workspace state from %s: disconnected", msg.Dest)
			return m, m.listenForMessages()
		}
		if !m.acceptStateRev(msg) {
			return m, m.listenForMessages()
		}
		m.noteSharedData(msg)
		m.noteWorkspaceState(msg.Update, msg.Dest)
		// TODO(freeze-diagnostic): the 8 "apply: ..." breadcrumbs in this case
		// and inside applyWorkspaceState were added to pinpoint a TUI Update
		// wedge during claude-code pane creation (2026-04-22). The root cause
		// turned out to be a drained-less VT emulator pipe in pane.go, fixed
		// in the same PR. Keep the breadcrumbs for ~2 weeks of watchdog-clean
		// runs, then either delete or demote them to logger.Debug.
		log.Printf("WorkspaceState: %d tabs, %d panes", len(msg.Tabs), len(msg.Panes))
		newPaneIDs, overlayResizeCmds := m.applyWorkspaceState(msg, msg.Dest)
		m.settleOrdinaryCreates()
		m.notePaneInventory(msg.Dest)
		// The import needs this frame's panes (applied above) and must record
		// a groups answer from the marker before the merge below reads it.
		importCmd := tea.Batch(m.settleCappedImport(msg.Dest), m.maybeImport(msg), m.sendWaitingNotes())
		// After the merge, and only here: this arm is reached only for a
		// connected destination whose state arrived (the gate above).
		groupsCmd := tea.Batch(m.pruneProjectGroupsFor(msg), m.rebuildGroupsView())
		noteRevCmd := m.reconcileNoteRev(msg)
		templateFocusCmd := m.focusNewTemplateTab()
		log.Printf("apply: returned, %d new panes", len(newPaneIDs))
		// An open project picker holds a filtered snapshot taken when it opened.
		// A project created or destroyed by another client — or a host
		// disconnected — would otherwise be invisible to it until it closed,
		// which is exactly when the user is choosing from that list.
		//
		// A move-mode picker closes outright when its OWN tab has vanished —
		// destroyed elsewhere while the picker sat open — since there is then
		// nothing left to move. Checked before the refilter, and refiltering
		// only runs while the dialog is still open.
		//
		// Gated on m.dialog == dialogProjectPick, not moveTabID alone:
		// moveTabID is cleared only by closeProjectPicker, so a dialog that
		// REPLACED the open picker without going through it (PluginErrorMsg,
		// say) leaves it stale — and an ungated close here would dismiss that
		// OTHER dialog the next time a broadcast landed, mistaking it for the
		// picker.
		var pickerVanishCmd tea.Cmd
		if m.dialog == dialogProjectPick && m.projectPick.moveTabID != "" && m.projectOf(m.projectPick.moveTabID) == nil {
			m.closeProjectPicker()
			// Every other picker-close path (Enter, Esc) returns tea.ClearScreen;
			// this one must too, or the picker's stale border survives on screen
			// until something else forces a full redraw.
			pickerVanishCmd = tea.ClearScreen
		}
		if m.dialog == dialogProjectPick {
			m.projectPick.filtered = m.filterProjects(m.projectPick.query)
			m.clampProjectPickCursor()
		}
		// The "Move to tab…" picker's own vanish-close: the pane being moved
		// left its source tab (moved elsewhere, or destroyed) while the
		// picker sat open. Gated on m.dialog == dialogTabPick for the same
		// reason as the project picker's guard above — never dismiss a
		// dialog that replaced this one.
		if m.dialog == dialogTabPick {
			if !m.tabPickSourceIntact() {
				m.closeTabPicker()
				pickerVanishCmd = tea.ClearScreen
			} else {
				// Capture the selected row's tabID BEFORE refiltering: an
				// index-only clamp would silently move the cursor onto
				// whichever row slides into its old slot when a row above it
				// disappears, rather than keeping the user's actual selection.
				wantTabID := m.tabPickCursorTabID()
				m.tabPick.filtered = m.filterTabPick(m.tabPick.query)
				m.restoreTabPickCursor(wantTabID)
				m.syncTabPickScroll()
			}
		}
		m.resizeTabs()
		log.Printf("apply: resizeTabs done")
		// Diffed, not swept. A broadcast that agrees with what we already hold
		// used to cost one must-deliver frame per tab PLUS one per pane — 69
		// frames on a 64-slot queue at 33 tabs/36 panes, which overflowed and
		// made the client's own IPC layer close the connection (2026-08-09).
		// The diff runs here, on the Update goroutine, because it reads
		// m.projects, which applyWorkspaceState has just rebuilt. Layout
		// writes are not diffed at all: rebuildTabs returns the few this
		// client owes among overlayResizeCmds (layoutsync.go).
		cmds := []tea.Cmd{
			templateFocusCmd,
			pickerVanishCmd,
			// A fix started by any client closes the pane's plugin dialog on
			// this one, and a pane that vanished takes its held dialog with it.
			m.reconcilePluginDialogs(msg),
			// The boot indicator for a fix starting and for the restart after
			// it, from the same FixLabel edges (pluginfix.go).
			m.reconcileFixBoot(msg),
			m.listenForMessages(),
			m.sendDiffedResizes(m.diffResizes(msg)),
			groupsCmd,
			noteRevCmd,
			importCmd,
		}
		// Resize overlay PTYs that just became visible on initial creation.
		// resizeAllPanes only walks tab.Leaves() (the layout tree), so overlay
		// panes are skipped there; these cmds are the only resize they receive.
		cmds = append(cmds, overlayResizeCmds...)
		// Start spinner ticks for newly restored panes. Guard tree panes with
		// spinnerTickRunning so a pane that already has a live tick chain (e.g.
		// armed in a previous broadcast) never gets a second one — two chains
		// would advance spinnerFrame independently and double the visible rate.
		// Overlay panes are guarded too: their ticks used to find no pane and
		// die, so a stacked chain was invisible — and it stopped being so the
		// moment the handler learned to resolve them.
		for _, paneID := range newPaneIDs {
			id := paneID
			if pane := m.spinnerTargetPane(id); pane != nil {
				if pane.spinnerTickRunning {
					continue
				}
				pane.spinnerTickRunning = true
			}
			cmds = append(cmds, tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
				return spinnerTickMsg{paneID: id, frame: 1}
			}))
		}
		// If stale plugins need migration, show the dialog now that workspace
		// is loaded and the user can see their panes behind the dialog.
		if len(m.migrationPlugins) > 0 && m.migrationLeft == nil {
			m.openMigrationDialog()
		}
		log.Printf("apply: cmds prepared (n=%d), returning from Update", len(cmds))
		return m, tea.Batch(cmds...)

	case setActivePaneMsg:
		// MCP set_active_pane targets any pane daemon-wide, including one in
		// a background project — jumpToPane spans every project so the
		// request cannot silently no-op just because the target isn't in the
		// project currently on screen.
		if m.leavesViewerTab(msg.PaneID) {
			log.Printf("set_active_pane: pane %s is on another tab of a read-only destination; this viewer follows its daemon", msg.PaneID)
			cmd := m.refuseReadOnly()
			return m, tea.Batch(cmd, m.listenForMessages())
		}
		ok, overlayCmd := m.jumpToPane(msg.PaneID)
		if ok {
			log.Printf("set_active_pane: switched to pane %s", msg.PaneID)
		} else {
			log.Printf("set_active_pane: pane %s not found", msg.PaneID)
		}
		return m, tea.Batch(overlayCmd, m.listenForMessages())

	case paneSizesMsg:
		// Applied HERE, synchronously, never in a Cmd: the frame arrived on
		// the must-deliver queue ahead of the repaint the master's resize
		// triggers, and the very next PaneOutputMsg from this connection may
		// be that repaint — it must land in a VT that already has the new
		// size. Deliberately not skipRender: a resized VT is a changed frame.
		m.applyPaneSizes(msg)
		return m, m.listenForMessages()

	case highlightPaneMsg:
		m.mcpHighlights[msg.PaneID] = true
		m.mcpHighlightSeq[msg.PaneID]++
		seq := m.mcpHighlightSeq[msg.PaneID]
		dur, err := time.ParseDuration(m.cfg.MCP.HighlightDuration)
		if err != nil || dur <= 0 {
			dur = 10 * time.Second
		}
		if dur > 60*time.Second {
			dur = 60 * time.Second
		}
		paneID := msg.PaneID
		return m, tea.Batch(
			m.listenForMessages(),
			tea.Tick(dur, func(_ time.Time) tea.Msg {
				return clearHighlightMsg{PaneID: paneID, Seq: seq}
			}),
		)

	case clearHighlightMsg:
		// Only clear if sequence matches (a newer highlight hasn't replaced us)
		if m.mcpHighlightSeq[msg.PaneID] == msg.Seq {
			delete(m.mcpHighlights, msg.PaneID)
		}
		return m, nil

	case keysSavedMsg:
		return m.applyKeysSaved(msg)

	case paneEventMsg:
		// Skip output_idle events for the pane the user is currently looking
		// at — it's redundant noise. Other event types (process_exit, bell,
		// command_complete) stay even on the active pane: they're transient
		// state changes that benefit from a sidebar audit trail.
		//
		// Work-state-only signals (see workStateOnlyEvent) drive the spinner
		// and nothing else — never a user-facing card.
		//
		// A muted pane's daemon still forwards work-state hook events live
		// (see emitEvent) so `working` tracks reality across mute/unmute —
		// but muting must still mean "no visible notification", so suppress
		// the sidebar card for any event sourced from a muted pane.
		eventPane, _, _ := m.findPaneAndTab(msg.PaneID)
		muted := eventPane != nil && eventPane.Muted
		workStateOnly := workStateOnlyEvent(msg.Type)
		if !muted && !workStateOnly && !(msg.Type == "output_idle" && m.isActivePane(msg.PaneID)) {
			m.notifications.AddEvent(ipc.PaneEventPayload(msg))
		}
		cmds := []tea.Cmd{m.listenForMessages()}
		// Model/context usage rides turn-boundary hook events as Data keys
		// (claude Stop/PostCompact, opencode session.idle) — apply it live so
		// the status bar refreshes without waiting for a workspace snapshot.
		if eventPane != nil {
			if msg.Data["compacting"] == "1" {
				// Post-compaction reset: show "<model> · compacting" until the
				// next completed turn reports the true reduced context size.
				eventPane.ContextTokens = ipc.ContextTokensCompacting
			} else if model := msg.Data["model"]; model != "" {
				if tokens, err := strconv.ParseInt(msg.Data["context_tokens"], 10, 64); err == nil && tokens >= 0 {
					eventPane.Model = model
					eventPane.ContextTokens = tokens
				}
			}
		}
		// Update working state + unseen marks from the same hook stream.
		m.applyWorkTransition(msg.PaneID, msg.Type, msg.Data)
		if m.anyPaneWorking() && !m.workTickRunning {
			m.workTickRunning = true
			cmds = append(cmds, m.workSpinnerTick())
		}
		// Refresh sidebar tick if visible (no auto-show — user controls with Alt+N)
		if m.notifications.visible {
			cmds = append(cmds, m.startSidebarTick())
		}
		return m, tea.Batch(cmds...)

	case eventDismissedMsg:
		// Applied locally, exactly like the daemon-side dismissal this mirrors:
		// remove the card (or every card FROM THIS DEST, "" = all) and report
		// nothing — this broadcast IS the report, whether it originated here or
		// on another attached client (spec §8.4). destOfPane scopes "all" to
		// msg.dest, since the sidebar holds cards from every attached daemon.
		m.notifications.DismissByID(msg.eventID, msg.dest, m.destOfPane)
		return m, m.listenForMessages()

	case paneSeenMsg:
		// Some attached client (this one included) cleared the pane's unseen
		// mark; mirror it locally without sending anything back, or every
		// client would echo the clear at each other forever (spec §8.4).
		if pane, _, _ := m.findPaneAndTab(msg.paneID); pane != nil {
			pane.unseen = false
		}
		return m, m.listenForMessages()

	case sidebarTickMsg:
		// Re-render sidebar to update relative timestamps; schedule next tick if still visible.
		//
		// Gated on the STORED count, not Count(), which is now filtered: with
		// every group hidden the chain would stop, and then pressing `a` to
		// reveal the history would show ages frozen at whatever they were when
		// the last event arrived.
		if m.notifications.visible && len(m.notifications.events) > 0 {
			return m, m.sidebarTick() // chain continues; running flag stays set
		}
		m.sidebarTickRunning = false
		return m, nil

	case notesTickMsg:
		// Debounce check: save if dirty and idle for >= notesDebounceWindow.
		if m.notesMode && m.notesEditor != nil {
			if m.notesEditor.Remote() {
				if m.notesEditor.WantsAutoSave() {
					m.sendNoteSave(false)
				}
			} else {
				m.notesEditor.MaybeAutoSave()
			}
			return m, m.notesTick() // chain continues; running flag stays set
		}
		m.notesTickRunning = false
		return m, nil

	case resourceTickMsg:
		// Inert: refreshResources only builds a Cmd that sends an IPC request.
		// The reply (resourceReportMsg) is what updates the status-bar total, and
		// that branch renders. Dropping this line makes a 5 s timer repaint the
		// whole frame forever, undoing part of the frame-rebuild work in #175.
		m.skipRender = !prologueChangedView

		// Trees are requested ONLY while the dialog is open. The flag is also
		// what keeps the daemon's process collector alive, so asking for them
		// on the status-bar poll would run a process enumeration for the life
		// of the session with nobody looking at it — and put a far larger
		// frame on the wire every 5 s.
		if m.dialog == dialogProcesses {
			updated, cmd := m.requestTrees(time.Now())
			return updated, tea.Batch(cmd, resourceTickCmd())
		}
		return m, tea.Batch(m.refreshResources(false), resourceTickCmd())

	case resourceReportMsg:
		m = m.applyResourceReport(msg.Resp)
		return m, m.listenForMessages()

	case killProcessRespMsg:
		m = m.applyKillProcessResp(msg.Resp)
		return m, m.listenForMessages()

	case paletteSearchDebounceMsg:
		// Only fire if still open on the same non-empty query. Local timer —
		// consumed no daemon message, so it must NOT re-arm listenForMessages.
		if m.dialog == dialogCommandPalette && m.palette.query == msg.query && strings.TrimSpace(msg.query) != "" {
			m.palette.searching = true
			return m, tea.Batch(m.requestPaneSearch(msg.query), paletteSearchTimeout(msg.query))
		}
		return m, nil

	case paletteSearchTimeoutMsg:
		// The request for this query never answered — surface it instead of
		// leaving "Searching…" up forever. Also a local timer: no re-arm.
		if m.dialog == dialogCommandPalette &&
			m.palette.query == msg.query && m.palette.searching {
			m.palette.searching = false
			m.palette.timedOut = true
		}
		return m, nil

	case paneSearchRespMsg:
		m = m.applyPaneSearch(msg.Resp)
		return m, m.listenForMessages()

	case claudeSessionsRespMsg:
		m = m.applyClaudeSessions(msg.Resp)
		return m, m.listenForMessages()

	case gitReposMsg:
		// MUST re-arm the listen loop, like every other IPC response branch —
		// omitting it kills IPC for the session, a bug this package has shipped.
		cmd := m.applyGitRepos(msg.Resp, msg.Gen)
		return m, tea.Batch(cmd, m.listenForMessages())

	case gitScanTimeoutMsg:
		// Local timer, so deliberately no re-arm.
		return m, m.applyGitScanTimeout(msg.cwd, msg.gen)

	case worktreeListMsg:
		// MUST re-arm the listen loop, like every other IPC response branch —
		// omitting it kills IPC for the session, a bug this package has shipped.
		m.applyWorktreeList(msg)
		return m, m.listenForMessages()

	case worktreeStatusMsg:
		// Same rule: an IPC response arm that does not re-arm ends the loop.
		m.applyWorktreeStatus(msg)
		return m, m.listenForMessages()

	case worktreeStatusTimeoutMsg:
		// Local timer, so deliberately NO re-arm — the distinction
		// worktreeTimeoutMsg below makes.
		m.applyWorktreeStatusTimeout(msg)
		return m, nil

	case agentWTListMsg:
		m.applyAgentWTList(msg)
		return m, m.listenForMessages()

	case agentWTListTimeoutMsg:
		// Local timer: no re-arm.
		m.applyAgentWTListTimeout(msg)
		return m, nil

	case agentWTFactsMsg:
		m.applyAgentWTFacts(msg)
		return m, m.listenForMessages()

	case agentWTActMsg:
		cmd := m.applyAgentWTAct(msg)
		return m, tea.Batch(cmd, m.listenForMessages())

	case archiveListMsg:
		cmd := m.applyArchiveList(msg)
		return m, tea.Batch(cmd, m.listenForMessages())

	case archiveRestoreMsg:
		cmd := m.applyArchiveRestore(msg)
		return m, tea.Batch(cmd, m.listenForMessages())

	case archiveDeleteMsg:
		cmd := m.applyArchiveDelete(msg)
		return m, tea.Batch(cmd, m.listenForMessages())

	case archivePaneMsg:
		cmd := m.applyArchivePane(msg)
		return m, tea.Batch(cmd, m.listenForMessages())

	case archiveRefusedMsg:
		cmd := m.applyArchiveFailure(msg.typ, msg.gen, msg.text)
		return m, tea.Batch(cmd, m.listenForMessages())

	case archiveTimeoutMsg:
		// Local timer: no re-arm.
		cmd := m.applyArchiveFailure(msg.typ, msg.gen, errArchiveNoAnswer)
		return m, cmd

	case createPaneRespMsg:
		// Same rule: an IPC response arm that returns a bare nil ends the
		// listen loop for the session.
		m.applyCreatePaneResp(msg.Resp, msg.Dest)
		return m, m.listenForMessages()

	case createPaneTimeoutMsg:
		// Local timer, so deliberately NO re-arm — the same distinction
		// worktreeTimeoutMsg below makes.
		m.applyCreatePaneTimeout(msg.tabID)
		return m, nil

	case createTabFailedMsg:
		// Not an IPC response — it is the send reporting that it never left, so
		// no re-arm (the listen loop was never involved). Router.Send would have
		// dropped this silently and returned nil, which is why the send is
		// strict: a tab the user asked for and did not get has to say so.
		m.setErrorFlash("cannot reach " + hostLabel(msg.dest) + " — new tab not created")
		return m, m.flashCmd()

	case moveTabFailedMsg:
		// Same shape as createTabFailedMsg: a send result, not an IPC response,
		// so no re-arm.
		m.setErrorFlash("cannot reach " + hostLabel(msg.dest) + " — tab not moved")
		return m, m.flashCmd()

	case movePaneFailedMsg:
		// Same shape as moveTabFailedMsg: a send result, not an IPC response,
		// so no re-arm.
		m.setErrorFlash("cannot reach " + hostLabel(msg.dest) + " — pane not moved")
		return m, m.flashCmd()

	case pathCopiedMsg:
		// A clipboard write result, not an IPC response, so no re-arm.
		if !m.takeCopyResult(msg.seq, msg.superseded) {
			return m, nil
		}
		if msg.err != nil {
			m.setErrorFlash("could not copy path: " + msg.err.Error())
		} else {
			m.clipboardChanged(nil)
			m.setFlash("Copied " + msg.path)
		}
		return m, m.flashCmd()

	case textCopiedMsg:
		// A clipboard write result, not an IPC response, so no re-arm.
		// A superseded or out-of-order result neither flashes nor marks:
		// the newer copy reports itself (takeCopyResult).
		if !m.takeCopyResult(msg.seq, msg.superseded) {
			return m, nil
		}
		if msg.err != nil {
			m.setErrorFlash("could not copy: " + msg.err.Error())
		} else {
			m.clipboardChanged(msg.mark)
			m.setFlash(copiedFlash(msg.text))
		}
		return m, m.flashCmd()

	case worktreeTimeoutMsg:
		// Local timer, so deliberately no re-arm.
		m.applyWorktreeTimeout(msg)
		return m, nil

	case kubeCtxMsg:
		// MUST re-arm the listen loop, like every other IPC response branch —
		// omitting it kills IPC for the session, a bug this package has shipped.
		cmd := m.applyKubeContexts(msg.Resp, msg.Gen)
		return m, tea.Batch(cmd, m.listenForMessages())

	case kubeScanTimeoutMsg:
		// Local timer, so deliberately no re-arm.
		return m, m.applyKubeScanTimeout(msg.gen)

	case recentDirsMsg:
		// MUST re-arm the listen loop, like every other IPC response branch —
		// omitting it kills IPC for the session, a bug this package has shipped.
		// The same response type answers the overlay folder check; the
		// generation says which request this is.
		var cmd tea.Cmd
		if m.isOverlayDirAnswer(msg.Gen) {
			cmd = m.applyOverlayDir(msg.Resp)
		} else {
			cmd = m.applyExistingDirs(msg.Resp, msg.Gen)
		}
		return m, tea.Batch(cmd, m.listenForMessages())

	case recentScanTimeoutMsg:
		// Local timer, so deliberately no re-arm.
		return m, m.applyExistingDirsTimeout(msg.gen)

	case stateDecodeFailedMsg:
		// MUST re-arm the listen loop, like every other IPC response branch.
		// requestStateFor is called on its own line, BEFORE the tea.Batch: it
		// mutates m.stateReqGen/m.stateGenSeq, and a return statement leaves
		// the order of its own operand evaluation unspecified — folding the
		// mutation into the same expression as `return m, ...` risks reading
		// m's old field values if the compiler evaluates that operand before
		// the mutating call runs (an eval-order hazard, not a data race: this
		// is all single-goroutine code with no concurrent access).
		cmd := m.requestStateFor(msg.Dest)
		return m, tea.Batch(m.listenForMessages(), cmd)

	case stateReqTimeoutMsg:
		// Local timer, so deliberately no re-arm.
		m.endStateReq(msg)
		return m, nil

	case pluginListMsg:
		// MUST re-arm the listen loop, like every other IPC response branch.
		cmd := m.applyPluginList(msg.Dest, msg.Resp)
		return m, tea.Batch(cmd, m.listenForMessages())

	case sandboxCapMsg:
		// MUST re-arm the listen loop, like every other IPC response branch.
		// The dialog's own copy of the answer is NOT updated here: it is
		// pinned at open, so a late answer cannot move the fields under a
		// live cursor.
		m.applySandboxCap(msg.Dest, msg.Resp)
		return m, m.listenForMessages()

	case browseDirMsg:
		// MUST re-arm the listen loop, like every other IPC response branch —
		// omitting it kills IPC for the session, a bug this package has shipped.
		cmd := m.applyBrowseResponse(msg.Resp, msg.Gen)
		return m, tea.Batch(cmd, m.listenForMessages())

	case browseTimeoutMsg:
		// Local timer, so deliberately no re-arm.
		return m, m.applyBrowseTimeout(msg.path, msg.child, msg.gen)

	case sessionScanTimeoutMsg:
		// Turn a never-answered listing into something diagnosable instead of
		// leaving "Scanning…" up forever. Local timer: no re-arm.
		if m.sessionScanCWD == msg.cwd && m.sessionState == sessionScanning {
			m.sessionState = sessionScanTimedOut
		}
		return m, nil

	case claudeSessionDetailRespMsg:
		m = m.applyClaudeSessionDetail(msg.Resp)
		return m, m.listenForMessages()

	case sessionDetailTimeoutMsg:
		// Same contract as sessionScanTimeoutMsg: local timer, no re-arm.
		if m.sessionDetail.id == msg.id && m.sessionDetail.state == sessionScanning {
			m.sessionDetail.state = sessionScanTimedOut
		}
		return m, nil

	case stageUpdateRespMsg:
		next, cmd := m.applyStageUpdateResp(msg.Resp)
		// Always re-arm the listen loop: this is an IPC response, so dropping
		// the re-arm kills every later message on the connection.
		return next, tea.Batch(m.listenForMessages(), cmd)

	case historyListMsg:
		m = m.applyHistoryList(msg.Resp)
		return m, m.listenForMessages()

	case historyTimeoutMsg:
		// LOCAL timer — deliberately does NOT re-arm listenForMessages. Doing so
		// would put a second reader on the IPC connection.
		return m.applyHistoryTimeout(msg.paneID), nil

	case historyEntryMsg:
		// All branches must keep the IPC listen loop alive — these messages
		// originate from listenForMessages.
		//
		// Drop a stale response: if the user navigated to another pane's history
		// or closed the dialog before this entry arrived, opening the viewer now
		// would yank them into the wrong pane's prompt. The list path guards the
		// same way in applyHistoryList.
		if msg.Resp.PaneID != m.history.paneID || m.dialog != dialogCommandHistory {
			return m, m.listenForMessages()
		}
		if !msg.Resp.Found {
			return m, tea.Batch(m.requestHistory(m.history.paneID), m.listenForMessages())
		}
		label := fmt.Sprintf("Input @ %s", time.UnixMilli(msg.Resp.TsMs).Format("2006-01-02 15:04:05"))
		// The viewer writes straight to the terminal — a full-screen editor is
		// not a pane, so nothing re-renders this through the VT emulator. A
		// recorded prompt is free text the user pasted into, and content lifted
		// from a README, an issue or a terminal capture can carry OSC 52, which
		// several terminals honour as "set the system clipboard": re-reading an
		// old prompt would silently replace what the next paste types. Same
		// sanitizer, same reasoning as sessions.go's prompt panel; line breaks
		// survive because the shape of a prompt is most of its readability.
		// Tabs become spaces, which the editor needs anyway — it does not expand
		// them, so a literal tab drifts the columns its selection math assumes.
		mdl, cmd := m.openReadonlyText(label, claudesessions.SanitizePrompt(msg.Resp.Text))
		return mdl, tea.Batch(cmd, m.listenForMessages())

	case listenContinueMsg:
		// Inert: re-arms the IPC listen loop only.
		m.skipRender = !prologueChangedView
		return m, m.listenForMessages()

	case sharedOpRespMsg:
		return m, tea.Batch(m.listenForMessages(), m.applySharedOpResp(msg))

	case noteRespMsg:
		return m, tea.Batch(m.listenForMessages(), m.applyNoteResp(msg))

	case createPaneRefusedMsg:
		m.applyCreatePaneRefused(msg)
		return m, tea.Batch(m.listenForMessages(), m.flashCmd())

	case createPaneSendFailedMsg:
		// A send result, not an IPC response: no re-arm.
		m.applyCreatePaneSendFailed(msg)
		return m, m.flashCmd()

	case noteSetRespMsg:
		return m, tea.Batch(m.listenForMessages(), m.applyNoteSetResp(msg))

	case sharedImportRespMsg:
		return m, tea.Batch(m.listenForMessages(), m.applySharedImportResp(msg))

	case sharedImportErrMsg:
		return m, tea.Batch(m.listenForMessages(), m.applySharedImportErr(msg))

	case sharedImportTimeoutMsg:
		// Local timer: does NOT re-arm listenForMessages.
		m.applySharedImportTimeout(msg)
		return m, nil

	case noteLoadTimeoutMsg:
		// Local timer: does NOT re-arm listenForMessages.
		m.applyNoteLoadTimeout(msg)
		return m, nil

	case noteQuitTimeoutMsg:
		// Local timer. Whatever is still unanswered is kept on disk.
		m.writePendingNoteConflicts()
		return m, tea.Quit

	default:
		// No case matched, so nothing in this switch touched the model and the
		// frame cannot have moved. This is reached by message types the TUI
		// does not handle — Bubble Tea's own internal windowSizeMsg among them,
		// which the 1 s size poll produces on every tick.
		//
		// Safe against the cases above that fall out of the switch instead of
		// returning: a type switch runs `default` only when NOTHING matched, so
		// those still reach the tail with skipRender false and render.
		m.skipRender = !prologueChangedView
	}

	return m, nil
}

// tabAreaHeight is the height the tab area — and therefore the notification
// sidebar composited over it — is rendered at.
//
// The expression is spelled inline at nine other sites and is left alone
// there: this exists so the sidebar's SCROLL arithmetic and its RENDER agree
// about the viewport, not as a refactor of the render path.
func (m Model) tabAreaHeight() int {
	return m.height - chromeHeight
}

// handleNotificationClick acts on a press inside the notification sidebar.
//
// Left on a card selects it and jumps to its pane; left on chrome focuses the
// sidebar only; right on a card dismisses it. Focus is taken on EVERY press,
// chrome included, so the keyboard works immediately after — a strip that
// swallows a click without taking focus reads as dead.
//
// The jump and the dismiss reuse handleNotificationKey's own paths rather than
// re-implementing them, so the pane-still-exists guard, the history push, the
// focus-mode handling and the dismiss IPC send are inherited instead of
// duplicated. That guard is what makes a click on a card whose pane has since
// closed a no-op rather than a broken jump.
func (m Model) handleNotificationClick(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	m.sidebarFocused = true
	m.notifications.focused = true

	h := m.tabAreaHeight()
	idx := m.notifications.eventIndexAtRow(msg.Y, h, m.paneLocator())
	if idx < 0 {
		return m, nil
	}
	m.notifications.SelectIndex(idx, h)

	switch msg.Button {
	case tea.MouseLeft:
		return m.handleNotificationKey("enter")
	case tea.MouseRight:
		return m.handleNotificationKey("d")
	}
	return m, nil
}

// handleNotificationWheel scrolls the sidebar by the configured step.
//
// Both vertical buttons are matched EXPLICITLY, as every other wheel consumer
// in this package does: tea.MouseWheelMsg also carries MouseWheelLeft/Right
// from a trackpad or shift-scroll, and collapsing the test to "not up" scrolls
// the wrong way on those. The swallow is the function itself, so a horizontal
// notch aimed at the strip does not fall through to the pane area either.
func (m Model) handleNotificationWheel(msg tea.MouseWheelMsg) (tea.Model, tea.Cmd) {
	lines := m.cfg.UI.MouseScrollLines
	if lines < 1 {
		lines = 3
	}
	switch msg.Button {
	case tea.MouseWheelUp:
		m.notifications.ScrollBy(-lines, m.tabAreaHeight())
	case tea.MouseWheelDown:
		m.notifications.ScrollBy(lines, m.tabAreaHeight())
	}
	return m, nil
}

func (m Model) handleNotificationKey(key string) (tea.Model, tea.Cmd) {
	// A dismissal is applied here and sent to the active destination (and is
	// about the selected event's own pane), so a viewer on either side would
	// drop an event every other client still shows. Refused before HandleKey,
	// which removes it locally.
	if key == "d" || key == "D" {
		readOnly := m.destReadOnly(m.rightsDest())
		if e := m.notifications.SelectedEvent(); key == "d" && e != nil && m.destReadOnly(m.destOfPane(e.PaneID)) {
			readOnly = true
		}
		if readOnly {
			cmd := m.refuseReadOnly()
			return m, cmd
		}
	}
	action, eventID, paneID := m.notifications.HandleKey(key)
	// Keyboard navigation must bring the selection into view. Done here rather
	// than inside HandleKey because the height belongs to the Model, and
	// threading it through the key handler would put a layout concern in the
	// one method a test can call without one.
	m.notifications.revealCursor(m.tabAreaHeight())
	switch action {
	case "navigate":
		// The sidebar carries events from every pane in every project, so the
		// jump must be able to cross a project boundary. History has to be
		// pushed BEFORE the jump (it records the location being left) but
		// only once the jump is known to land — checked first so a pane that
		// vanished between the event firing and the user pressing Enter
		// doesn't grow history for a jump that never happened.
		if pane, _, _ := m.findPaneAndTab(paneID); pane == nil {
			return m, nil
		}
		// Refused BEFORE the history push, the focus toggle and the sidebar
		// unfocus below, so a jump a viewer cannot make leaves nothing behind.
		if m.leavesViewerTab(paneID) {
			cmd := m.refuseReadOnly()
			return m, cmd
		}
		m.pushPaneHistory()
		_, overlayCmd := m.jumpToPane(paneID)
		if tab := m.activeTabModel(); tab != nil && !tab.FocusMode() {
			tab.ToggleFocus()
		}
		m.sidebarFocused = false
		return m, overlayCmd
	case "dismiss":
		if eventID != "" {
			if msg, err := ipc.NewMessage(ipc.MsgDismissEvent, ipc.DismissEventPayload{EventID: eventID}); err == nil {
				if err := m.client.Send(msg); err != nil {
					log.Printf("dismiss event send: %v", err)
				}
			}
		}
		return m, nil
	case "dismiss_all":
		if msg, err := ipc.NewMessage(ipc.MsgDismissEvent, ipc.DismissEventPayload{}); err == nil {
			if err := m.client.Send(msg); err != nil {
				log.Printf("dismiss all send: %v", err)
			}
		}
		return m, nil
	case "unfocus":
		m.sidebarFocused = false
		return m, nil
	}
	return m, nil
}

func (m *Model) pushPaneHistory() {
	proj := m.cur()
	if proj == nil {
		return
	}
	if tab := m.activeTabModel(); tab != nil && tab.ActivePane != "" {
		ref := PaneRef{ProjectID: proj.ID, TabIndex: m.activeTabIdx(), PaneID: tab.ActivePane}
		m.paneHistory = append(m.paneHistory, ref)
		if len(m.paneHistory) > 20 {
			m.paneHistory = m.paneHistory[len(m.paneHistory)-20:]
		}
	}
}

// popPaneHistory restores the most recent history entry that is still valid,
// pop-and-skip past any entry whose project has since closed or whose pane
// has since been destroyed (degrades safely rather than jumping somewhere
// wrong). ProjectID is resolved to a project FIRST — a TabIndex recorded
// under a background project is meaningless against whichever project
// happens to be active now, which is exactly what made cross-project
// back-navigation unreachable before ProjectID existed. Once the recorded
// (project, tab, pane) triple is confirmed to still hold, the actual
// project/tab/pane move is delegated to jumpToPane so there is one
// implementation of that sequence.
func (m Model) popPaneHistory() (tea.Model, tea.Cmd) {
	for len(m.paneHistory) > 0 {
		ref := m.paneHistory[len(m.paneHistory)-1]
		// A jump a viewer cannot make is refused with the entry left in
		// place, not popped: history is unchanged by a refusal.
		if m.leavesViewerTab(ref.PaneID) {
			cmd := m.refuseReadOnly()
			return m, cmd
		}
		m.paneHistory = m.paneHistory[:len(m.paneHistory)-1]
		for _, proj := range m.projects {
			if proj.ID != ref.ProjectID {
				continue
			}
			if ref.TabIndex < len(proj.tabs) {
				tab := proj.tabs[ref.TabIndex]
				if tab.Root != nil && tab.Root.PaneIDs()[ref.PaneID] {
					_, overlayCmd := m.jumpToPane(ref.PaneID)
					return m, overlayCmd
				}
			}
			break
		}
	}
	return m, nil
}

// paneAreaWidth returns the width available for pane content. The
// notification sidebar is a compositor overlay (overlayRight) — it does
// NOT reserve layout width, so panes never resize when it toggles. This
// constant width is what kills the sidebar-driven resize churn that made
// background claude panes repaint and garble their scrollback.
//
// The PROJECT sidebar is the opposite: it is a real reserved left column,
// so its width IS subtracted here — this is the single source of truth
// resizeTabs()/View() read, which is what keeps painted pane rects and PTY
// sizes in agreement when the sidebar toggles.
func (m Model) paneAreaWidth() int {
	return m.width - m.projectSidebarWidth()
}

// projectSidebarWidth returns the layout width reserved for the project
// sidebar: 0 when closed or the terminal is too narrow to spare it.
func (m Model) projectSidebarWidth() int {
	return sidebarWidth(m.width, m.sidebarOpen, m.sidebarWidth)
}

// sidebarContentHeight is how many screen rows the project sidebar spans:
// everything except the status bar. The TAB BAR row is included — the sidebar
// is a full-height left column and the tab bar sits inside the pane column
// beside it, so sidebar row k is screen row k (chromeHeight, which excludes
// both, is the PANE area's height and is the wrong budget here).
//
// renderSidebar, sidebarRowAt and activateSidebarRow all read this one
// value: sidebarVisibleRows caps against it and sidebarRowAt indexes the
// capped slice, so a height that differs between paint and hit test resolves
// clicks to a row the user never saw.
func (m Model) sidebarContentHeight() int {
	return m.height - 1
}

// pluginWideCanvas resolves the wide-canvas flag for a pane type via the
// plugin registry. Unknown types (registry miss, nil registry in tests)
// render 1:1.
func (m Model) pluginWideCanvas(paneType string) bool {
	if m.pluginRegistry == nil {
		return false
	}
	if p := m.pluginRegistry.Get(paneType); p != nil {
		return p.Display.WideCanvas
	}
	return false
}

// pluginRestoresViaSession reports whether panes of this type restore their own
// history through a session id rather than a Quil ghost buffer. Mirrors
// pluginWideCanvas: Model owns the registry, PaneModel does not.
//
// Shares one definition with the daemon's restoresOwnHistory, which asks the
// resume STRATEGY. The TUI used to keep its own {claude-code, opencode} list —
// wrong for a renamed plugin, and needing an edit for any new session-resuming
// one.
//
// Remote-mode limitation, accepted: plugin definitions are client-local
// (RD-035), so a plugin defined only on the remote host resolves to nil here
// and the restore checklist reads "no saved history" for a pane that will in
// fact resume. Cosmetic — this drives a checklist label and nothing else — and
// pluginWideCanvas/pluginMinNativeCols carry the identical limitation. If this
// capability ever gates something load-bearing it belongs on the wire in
// PaneInfo instead.
func (m Model) pluginRestoresViaSession(paneType string) bool {
	if m.pluginRegistry == nil {
		return false
	}
	return m.pluginRegistry.Get(paneType).RestoresOwnHistory()
}

// paneIsAgent reports whether pane runs an AI agent (a plugin in the "ai"
// category), whose transcript copy treats an opening "• " as a reply marker
// rather than a list bullet (copyText). Same remote-mode limitation as
// pluginRestoresViaSession: an unknown type answers false, which only means
// the reply margin is kept in the copy.
func (m Model) paneIsAgent(pane *PaneModel) bool {
	if m.pluginRegistry == nil || pane == nil {
		return false
	}
	p := m.pluginRegistry.Get(pane.Type)
	return p != nil && p.Category == "ai"
}

// pluginMinNativeCols resolves the native-rendering column threshold for a
// pane type via the plugin registry. Unknown types (registry miss, nil
// registry in tests) return 0, which paneVTSize treats as the default (80).
func (m Model) pluginMinNativeCols(paneType string) int {
	if m.pluginRegistry == nil {
		return 0
	}
	if p := m.pluginRegistry.Get(paneType); p != nil {
		return p.Display.MinNativeCols
	}
	return 0
}

// sidebarOverlayWidth returns the drawn width of the notification sidebar
// overlay, or 0 when it isn't drawn (hidden, a dialog is open, or the
// terminal is too narrow). Unlike the old reservation logic there is no
// focus-mode suppression: visible ⇒ drawn, over whatever is beneath.
func (m Model) sidebarOverlayWidth() int {
	if !m.notifications.visible || m.dialog != dialogNone {
		return 0
	}
	// Against paneAreaWidth(), not m.width — the overlay is composited onto
	// tabContent, which the project sidebar has already taken its columns
	// out of (same correction notesPanelWidth carries). Measured against the
	// full terminal, a wide sidebar_width leaves this reporting a strip that
	// overlayRight then declines to paint (its overlayW >= totalW bail),
	// while sidebarSwallowsMouse goes on eating clicks in those columns.
	if m.paneAreaWidth()-m.notifications.width < minTermWidth {
		return 0
	}
	return m.notifications.width
}

// sidebarSwallowsMouse reports whether a mouse press/wheel at (x, y) lands
// on the sidebar overlay. Such events must not reach the pane rendered
// beneath it. Row 0 (tab bar) and the last row (status bar) are exempt;
// release/motion events are also exempt at the call sites so an in-flight
// drag can always terminate.
func (m Model) sidebarSwallowsMouse(x, y int) bool {
	sw := m.sidebarOverlayWidth()
	return sw > 0 && x >= m.width-sw && y >= 1 && y < m.height-1
}

// scrollbarHitPadding is how many cells on each side of the visible
// scrollbar column also register as a scrollbar click. The visual
// scrollbar stays 1 cell wide; the hit target is wider so a slightly off
// click jumps the thumb instead of starting a 1-column text selection.
// Trade-off: the rightmost `scrollbarHitPadding` content cells are no
// longer selectable by clicking — drag selection still covers them.
const scrollbarHitPadding = 1

// PaneRect ORIGIN CONTRACT (this block and every function below it):
// rects are SCREEN-ABSOLUTE. Their OX is seeded with projectSidebarWidth()
// rather than 0, because View() joins the project sidebar onto the LEFT of
// tabContent — with the sidebar open the pane area genuinely begins at
// screen column projectSidebarWidth(), not 0. Seeding the recursion is what
// makes every consumer correct for free: mouse coordinates arrive
// screen-absolute, so hit tests compare like with like, and a rect handed
// to the compositor (the context menu's anchor) is already in the frame's
// coordinate space. Only tab-INTERNAL walks stay 0-seeded — TabModel.View
// renders into a canvas whose own column 0 is the pane area's left edge,
// and NavigateDirection compares rects only against each other.
//
// activePaneRectFocus returns the rendered rect of the active pane when the
// active tab is in focus mode (notes mode implies focus mode), or nil when the
// tab is not in focus mode. The geometry mirrors View(): the active pane fills
// the area below the tab bar and left of the notes panel + notification
// sidebar (both reserve 0 width in plain focus mode, so the pane is
// full-width) — and right of the project sidebar, which DOES reserve width
// whenever it's open (paneAreaWidth), focus mode or not.
func (m *Model) activePaneRectFocus() *PaneRect {
	tab := m.activeTabModel()
	if tab == nil || !tab.FocusMode() {
		return nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	// The notification sidebar is an overlay (reserves 0 layout width); only
	// the notes panel narrows the pane area further, on top of the project
	// sidebar's own reservation.
	notesW := m.notesPanelWidth()
	return &PaneRect{
		Pane: pane,
		OX:   m.projectSidebarWidth(),
		OY:   1, // tab bar occupies row 0
		W:    m.paneAreaWidth() - notesW,
		H:    m.height - chromeHeight,
	}
}

// activePaneRect returns the rendered rect of the active pane in any layout
// mode (focus, notes, or split). Returns nil if there is no active pane.
func (m *Model) activePaneRect() *PaneRect {
	if r := m.activePaneRectFocus(); r != nil {
		return r
	}
	tab := m.activeTabModel()
	if tab == nil || tab.Root == nil {
		return nil
	}
	tabH := m.height - chromeHeight
	notesW := m.notesPanelWidth()
	var rects []PaneRect
	tab.Root.CollectRects(m.projectSidebarWidth(), 1, m.paneAreaWidth()-notesW, tabH, &rects)
	for i := range rects {
		if rects[i].Pane != nil && rects[i].Pane.ID == tab.ActivePane {
			return &rects[i]
		}
	}
	return nil
}

// paneRectAt returns the rendered pane rect containing screen coordinate
// (x, y) in the active tab, or nil. Focus mode resolves to the single
// full-area rect; split layouts walk the same CollectRects geometry the
// scrollbar and border hit-tests use.
func (m *Model) paneRectAt(x, y int) *PaneRect {
	if r := m.activePaneRectFocus(); r != nil {
		if x >= r.OX && x < r.OX+r.W && y >= r.OY && y < r.OY+r.H {
			return r
		}
		return nil
	}
	tab := m.activeTabModel()
	if tab == nil || tab.Root == nil {
		return nil
	}
	tabH := m.height - chromeHeight
	notesW := m.notesPanelWidth()
	var rects []PaneRect
	tab.Root.CollectRects(m.projectSidebarWidth(), 1, m.paneAreaWidth()-notesW, tabH, &rects)
	for i := range rects {
		r := &rects[i]
		if r.Pane != nil && x >= r.OX && x < r.OX+r.W && y >= r.OY && y < r.OY+r.H {
			return r
		}
	}
	return nil
}

// hitTestScrollbar returns the pane rect under (x, y) when the click hits
// the pane's scrollbar zone. The visible scrollbar lives at
// `rect.OX + rect.W - 2` (just inside the right border); the hit zone
// extends `scrollbarHitPadding` cells to either side so the target is
// 1 + 2*padding cells wide. The valid Y range is the content area
// (rows `rect.OY + 1` through `rect.OY + rect.H - 2` inclusive).
func (m *Model) hitTestScrollbar(x, y int) *PaneRect {
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	// Resolve the rect using the SAME width View() lays the pane area out with
	// (m.width - sidebarW - notesW). paneAreaWidth() omits the notes-panel
	// width, so in notes mode the scrollbar column would be computed too far
	// right and every click would miss. Focus mode renders only the active pane
	// full-area and never resizes the split tree, so use its rendered rect.
	var rect *PaneRect
	if r := m.activePaneRectFocus(); r != nil {
		rect = r
	} else if tab.Root != nil {
		tabH := m.height - chromeHeight
		notesW := m.notesPanelWidth()
		rect = tab.Root.FindPaneRectAt(x, y, m.projectSidebarWidth(), 1, m.paneAreaWidth()-notesW, tabH)
	}
	if rect == nil {
		return nil
	}
	if rect.W < 4 || rect.H < 4 {
		// Pane too small to render a meaningful scrollbar.
		return nil
	}
	scrollbarX := rect.OX + rect.W - 2
	contentTopY := rect.OY + 1
	contentBottomY := rect.OY + rect.H - 2
	if x < scrollbarX-scrollbarHitPadding || x > scrollbarX+scrollbarHitPadding {
		return nil
	}
	if y < contentTopY || y > contentBottomY {
		return nil
	}
	return rect
}

// clearDragState resets every mutually-exclusive drag flag in one place.
//
// Invariant: at most one drag is active at any time — tab reorder, pane
// scrollbar, notes editor selection, and pane text selection cannot
// coexist because each is started by a different (Y, X) region of a
// MouseClickMsg. Routing every "start a new drag" / "drag ended" path
// through this helper keeps the invariant enforced in one place rather
// than spread across each click handler that has to remember to zero its
// siblings.
func (m *Model) clearDragState() {
	if m.splitDragNode != nil {
		m.setSplitDragHighlight(&m.splitDragRect, false)
	}
	m.tabDragFromIdx = -1
	m.projectDragging = false
	m.projectDragKey = groupMember{}
	m.projectDragMoved = false
	m.projectDragPressY = 0
	m.projectDrop = projectDrop{}
	m.sidebarTabDragging = false
	m.sidebarTabDragIdx = 0
	m.groupDragging = false
	m.groupDragName = ""
	m.groupDragMoved = false
	m.scrollDragPaneID = ""
	m.scrollDragRect = PaneRect{}
	m.mouseDown = false
	m.notesMouseDown = false
	m.viewerMouseDown = false
	m.splitDragNode = nil
	m.splitDragRect = BorderHit{}
	m.splitDragRatio = 0
	m.sidebarDragging = false
	m.sidebarDragW = 0
	m.paneDrag = paneDragState{}
}

// beginSidebarDrag arms an edge drag, seeding the pending width from the
// current one so a click with no motion commits no change.
func (m *Model) beginSidebarDrag() {
	m.clearDragState()
	m.sidebarDragging = true
	m.sidebarDragW = m.projectSidebarWidth()
	m.selection = nil
}

// trackSidebarDrag moves the pending width to follow the cursor. Column x
// becomes the sidebar's LAST column, so the width is x+1.
//
// Clamped through sidebarWidth() rather than a second min/max pair: that
// function is the single source of truth for how much screen the strip may
// take, and a private clamp here could land on a width the renderer would
// silently correct — the sidebar would then not stop where the user let go.
// The minSidebarWidth floor is applied FIRST so it is what sidebarWidth sees;
// applying it after would let the clamp's own result fall back below it.
func (m *Model) trackSidebarDrag(x int) {
	if !m.sidebarDragging {
		return
	}
	w := x + 1
	if w < minSidebarWidth {
		w = minSidebarWidth
	}
	m.sidebarDragW = sidebarWidth(m.width, m.sidebarOpen, w)
}

// finishSidebarDrag commits the pending width. This is the single point at
// which the layout actually moves.
//
// The sequence matches toggleProjectSidebar and is not optional: resizeTabs
// runs FIRST because it is what WRITES pane.Width/Height and tab.CanvasW/H —
// resizeAllPanes only reads and ships them, so without it every background tab
// keeps its pre-drag PTY size. ClearScreen because every column right of the
// strip shifts in one frame, which is the shift Bubble Tea's cell diff
// mis-tracks.
func (m *Model) finishSidebarDrag() tea.Cmd {
	if !m.sidebarDragging {
		return nil
	}
	w := m.sidebarDragW
	m.sidebarDragging = false
	m.sidebarDragW = 0
	if w <= 0 || w == m.sidebarWidth {
		return nil
	}
	m.sidebarWidth = w
	// A screen preference, not session state: persisted to config (saved on
	// exit via ConfigChanged), never to workspace.json.
	m.cfg.UI.SidebarWidth = w
	m.configChanged = true
	m.resizeTabs()
	return tea.Batch(tea.ClearScreen, m.resizeAllPanes())
}

// hitTestSplitBorder returns the deepest split line containing (x, y), or
// nil. Disabled in focus mode (one full-area pane — no inner borders),
// notes mode (implies focus mode plus a squeezed layout), and on tabs
// without splits (a leaf root emits no borders). Runs AFTER
// hitTestScrollbar at the call site so the scrollbar keeps priority where
// its widened hit zone overlaps a pane's right border.
func (m *Model) hitTestSplitBorder(x, y int) *BorderHit {
	tab := m.activeTabModel()
	if tab == nil || tab.Root == nil || tab.FocusMode() || m.notesMode {
		return nil
	}
	tabH := m.height - chromeHeight
	var borders []BorderHit
	tab.Root.CollectBorders(m.projectSidebarWidth(), 1, m.paneAreaWidth(), tabH, &borders)
	for i := len(borders) - 1; i >= 0; i-- {
		if borders[i].Contains(x, y) {
			return &borders[i]
		}
	}
	return nil
}

// setSplitDragHighlight toggles the transient drag highlight on every leaf
// whose rect touches the dragged split line, on both sides of it.
// Adjacency is topological (which leaves border the line never changes as
// the ratio moves), so the same recomputation clears exactly the set it
// set — even after the drag moved the boundary.
func (m *Model) setSplitDragHighlight(hit *BorderHit, on bool) {
	if hit == nil || hit.Node == nil || hit.Node.IsLeaf() {
		return
	}
	bd := hit.boundary()
	var rects []PaneRect
	hit.Node.CollectRects(hit.OX, hit.OY, hit.W, hit.H, &rects)
	for i := range rects {
		if rects[i].Pane == nil {
			continue
		}
		var touches bool
		if hit.Node.Split == SplitHorizontal {
			touches = rects[i].OX == bd || rects[i].OX+rects[i].W == bd
		} else {
			touches = rects[i].OY == bd || rects[i].OY+rects[i].H == bd
		}
		if touches {
			rects[i].Pane.splitDragHighlight = on
		}
	}
}

// treeContains reports whether target is reachable from n (pointer
// identity). Guards a drag whose node was pruned or replaced by a
// workspace_state reconciliation mid-drag.
func treeContains(n, target *LayoutNode) bool {
	if n == nil {
		return false
	}
	if n == target {
		return true
	}
	return treeContains(n.Left, target) || treeContains(n.Right, target)
}

// dragSplitBorder maps the cursor to a new Ratio on the dragged node,
// clamped so every leaf in BOTH subtrees keeps its minimum size (nested
// splits included, via minWidth/minHeight). Clamping happens in cells and
// the ratio is derived from the clamped cell count — exact at the
// extremes, no float-truncation flicker. Local-only: the PTY resize and
// layout persistence fire on release (finishSplitDrag).
func (m *Model) dragSplitBorder(x, y int) {
	tab := m.activeTabModel()
	if tab == nil || tab.Root == nil || m.splitDragNode == nil ||
		!treeContains(tab.Root, m.splitDragNode) {
		m.clearDragState()
		return
	}
	node, rect := m.splitDragNode, m.splitDragRect
	switch node.Split {
	case SplitHorizontal:
		if rect.W <= 0 {
			return
		}
		leftW := min(max(x-rect.OX, node.Left.minWidth()), rect.W-node.Right.minWidth())
		node.Ratio = float64(leftW) / float64(rect.W)
	case SplitVertical:
		if rect.H <= 0 {
			return
		}
		topH := min(max(y-rect.OY, node.Left.minHeight()), rect.H-node.Right.minHeight())
		node.Ratio = float64(topH) / float64(rect.H)
	}
	// Rects only — the VT emulator must NOT resize mid-drag (see
	// resizeNodeRects). The full tab.Resize runs once in finishSplitDrag.
	resizeNodeRects(tab.Root, tab.Width, tab.Height)
}

// finishSplitDrag commits an in-progress border drag: the daemon gets the
// final pane sizes (one PTY resize per pane — children reflow once, per
// the on-release-only design) and the dragged tab's layout (persists the
// new Ratio). resizeAllPanes covers all panes; the daemon's same-size guard
// drops the untouched panes' resizes. Only the active tab's tree moved, so
// only it is stored (markLayoutChanged) — and not at all when the release
// left the ratio where the press found it: a click on a border is not a
// change, and storing it would bump the revision for every other client.
func (m *Model) finishSplitDrag() tea.Cmd {
	// The one VT resize of the whole drag: old size → final size, paired
	// with the PTY resize below so the child's SIGWINCH redraw lands in a
	// matching grid (mid-drag only rects moved — see resizeNodeRects).
	tab := m.activeTabModel()
	if tab != nil {
		tab.Resize(tab.Width, tab.Height)
	}
	moved := m.splitDragNode == nil || m.splitDragNode.Ratio != m.splitDragRatio
	m.clearDragState()
	var layout tea.Cmd
	if tab != nil && moved {
		layout = m.markLayoutChanged(m.destOfTab(tab.ID), tab)
	}
	return tea.Batch(m.resizeAllPanes(), layout)
}

// moveTab repositions the active project's tab at `from` to ordinal `to`,
// sliding the tabs
// between them by one position. Other multiplexers and every browser tab
// strip use this UX — a swap would teleport the displaced tab to the
// dragged tab's old slot, which feels wrong when dragging across several
// positions. The active tab follows the dragged tab.
//
// Returns true when the order actually changed.
func (m *Model) moveTab(from, to int) bool {
	tabs := m.curTabs()
	if from == to || from < 0 || to < 0 || from >= len(tabs) || to >= len(tabs) {
		return false
	}
	tab := tabs[from]
	if from < to {
		copy(tabs[from:to], tabs[from+1:to+1])
	} else {
		copy(tabs[to+1:from+1], tabs[to:from])
	}
	tabs[to] = tab
	// activeTab tracks position, not identity — adjust to the dragged
	// tab's new ordinal so the visual selection follows it.
	m.setActiveTabIdx(to)
	return true
}

// activePaneByID returns the pane with the given ID from the active tab,
// or nil if no such pane exists. Used to look up the drag target across
// MouseMotion / MouseRelease events. The active tab may change between
// the click and a motion event (e.g. the user pressed Alt+2 mid-drag);
// in that case the drag is silently dropped on the next motion.
func (m *Model) activePaneByID(id string) *PaneModel {
	tab := m.activeTabModel()
	if tab == nil || tab.Root == nil {
		return nil
	}
	for _, p := range tab.Leaves() {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// spinnerTargetPane resolves the pane a restore-spinner tick names, across
// every tab and INCLUDING each tab's overlay pane.
//
// The overlay half is the whole reason this exists. Overlay panes are
// deliberately outside the layout tree, so the tick handler's old walk of
// tab.Root found nothing for lazygit or hunk: the chain stopped on its first
// message, and a boot indicator on one of those panes would have rendered a
// single frozen frame. The start site (see the newPaneIDs loop) has always
// armed a tick for them.
func (m *Model) spinnerTargetPane(id string) *PaneModel {
	for _, tab := range m.allTabs() {
		if tab.overlayPane != nil && tab.overlayPane.ID == id {
			return tab.overlayPane
		}
		if tab.Root == nil {
			continue
		}
		if leaf := tab.Root.FindLeaf(id); leaf != nil {
			return leaf.Pane
		}
	}
	// A pane a worktree REPLACE detached is live on both sides and deliberately
	// absent from the tree for the length of the checkout — which is exactly
	// when ticks are flying. Resolving only through the tree returned nil for
	// it, which ended the chain WITHOUT clearing spinnerTickRunning (there is no
	// pane in hand to clear it on), and the re-enrol guard is
	// `if pane.spinnerTickRunning { continue }` — so the pane came back with a
	// frozen spinner and no live chain, permanently.
	//
	// Searching here rather than clearing the flag at the call site is the
	// stronger fix: the chain keeps running, so the spinner is already correct
	// the moment the pane is re-attached, and nil goes back to meaning what it
	// says — this pane is gone for good.
	return m.heldReplacedPane(id)
}

// sidebarTick schedules the next relative-timestamp refresh for the
// notification sidebar.
func (m Model) sidebarTick() tea.Cmd {
	return tea.Tick(10*time.Second, func(_ time.Time) tea.Msg {
		return sidebarTickMsg{}
	})
}

// notesTick schedules a debounce check while notes mode is active.
func (m Model) notesTick() tea.Cmd {
	return tea.Tick(notesTickInterval, func(_ time.Time) tea.Msg {
		return notesTickMsg{}
	})
}

// startSidebarTick schedules the sidebar refresh chain unless one is already
// in flight. Mirrors workTickRunning: the chain self-perpetuates inside the
// sidebarTickMsg handler, so unguarded scheduling stacks immortal chains.
func (m *Model) startSidebarTick() tea.Cmd {
	if m.sidebarTickRunning {
		return nil
	}
	m.sidebarTickRunning = true
	return m.sidebarTick()
}

// startNotesTick schedules the notes auto-save debounce chain unless one is
// already in flight. Same immortal-chain guard as startSidebarTick.
func (m *Model) startNotesTick() tea.Cmd {
	if m.notesTickRunning {
		return nil
	}
	m.notesTickRunning = true
	return m.notesTick()
}

// toggleNotesMode opens the notes editor for the active pane, or closes
// (and flushes) it if notes mode is already active.
//
// Opening notes auto-enters focus mode for the tab so the user only sees the
// bound pane next to the editor — sibling panes are hidden but keep running.
// If the user was already in focus mode, the existing focus state is left
// alone. Tab/Shift+Tab cycles keyboard focus between the editor and the pane
// while notes mode is active.
func (m Model) toggleNotesMode() (tea.Model, tea.Cmd) {
	if m.notesMode && m.notesEditor != nil {
		return m.exitNotesMode()
	}
	tab := m.activeTabModel()
	if tab == nil {
		return m, nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return m, nil
	}
	// Initial dimensions are placeholders — View() will Resize the editor
	// to fit the actual notes panel area on the next render pass. A shared
	// destination's editor opens loading, with its note_get already sent.
	editor, loadCmd, err := m.openNotesEditorFor(pane)
	if err != nil {
		log.Printf("open notes: %v", err)
		return m, nil
	}
	// Auto-enter focus mode so the bound pane fills the available area to
	// the left of the editor. Track that we were the ones to do so, so
	// exiting notes reverts focus only when we owned the toggle.
	enteredFocus := false
	if !tab.FocusMode() {
		tab.ToggleFocus()
		enteredFocus = tab.FocusMode() // ToggleFocus is a no-op on single-pane tabs
	}
	m.notesMode = true
	m.notesEditor = editor
	m.notesEnteredFocus = enteredFocus
	m.notesPaneFocused = false // editor starts focused so the user can immediately type
	return m, tea.Batch(tea.ClearScreen, m.resizeAllPanes(), m.startNotesTick(), loadCmd)
}

// openClosePaneConfirm opens the close-pane confirm dialog for the active
// pane. Extracted from the kb.ClosePane case; shared with the context menu.
func (m Model) openClosePaneConfirm() (tea.Model, tea.Cmd) {
	// Two statements: Go does not order the operand m against the call in
	// `return m, m.refuseReadOnly()`, so the flash could miss the copy.
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	if tab := m.activeTabModel(); tab != nil {
		if pane := tab.ActivePaneModel(); pane != nil {
			m.dialog = dialogConfirm
			m.confirmKind = "pane"
			m.confirmID = pane.ID
			m.confirmName = paneDisplayName(pane)
			// Re-collected on every open rather than carried, and the toggle is
			// re-cleared: the previous dialog's answer describes a different
			// pane, and an inherited arm is a deletion nobody was offered.
			m.resetConfirmWorktrees()
			m.confirmWorktrees = collectConfirmWorktrees([]*PaneModel{pane})
			if cmd := m.requestWorktreeStatus(m.destOfPane(pane.ID)); cmd != nil {
				return m, tea.Batch(tea.ClearScreen, cmd)
			}
		}
	}
	return m, tea.ClearScreen
}

// lastPaneNotice is the close confirm's line for a tab's only pane. It must fit
// the 30 cells the box leaves at minTermWidth (TestConfirmDialog_LastPaneFitsTheSmallestTerminal).
const lastPaneNotice = "Last pane: the tab closes too."

// paneIsTabsLast reports whether paneID is the only pane in its tab's tree,
// so closing it closes the tab too (#262). Overlays are not leaves and do not
// count, matching the daemon, which ignores them when it decides.
//
// A tab in flight answers false: the daemon keeps a tab that a worktree add is
// still filling (closeTabIfEmpty refills it instead), and promising a close
// there would be wrong. tabInFlight is the client's view of that — its own
// create or replace, or a preparing leaf another client's add put there.
func (m *Model) paneIsTabsLast(paneID string) bool {
	_, proj, idx := m.findPaneAndTab(paneID)
	if proj == nil || idx < 0 || idx >= len(proj.tabs) {
		return false
	}
	tab := proj.tabs[idx]
	return len(tab.Leaves()) == 1 && !m.tabInFlight(tab)
}

// openRestartPaneConfirm opens the restart confirm dialog for the active
// pane. Extracted from the kb.RestartPane case; shared with the context menu.
func (m Model) openRestartPaneConfirm() (tea.Model, tea.Cmd) {
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	if tab := m.activeTabModel(); tab != nil {
		if pane := tab.ActivePaneModel(); pane != nil {
			m.dialog = dialogConfirm
			m.confirmKind = confirmKindRestartPane
			m.confirmID = pane.ID
			m.confirmName = paneDisplayName(pane)
			// Cleared HERE as well as on every exit. The exits do cover it
			// today — both terminal branches of handleConfirmKey reset — but
			// that makes the invariant global, and "instance" already renders
			// through renderConfirmDialog's default arm, so one future exit
			// that skips the reset would paint worktree rows on a confirm that
			// has nothing to do with worktrees. Clearing at each opener makes
			// it local.
			m.resetConfirmWorktrees()
		}
	}
	return m, tea.ClearScreen
}

// beginPaneRename enters inline pane-rename mode for the active pane.
// Extracted from the kb.RenamePane case; shared with the context menu.
func (m Model) beginPaneRename() (tea.Model, tea.Cmd) {
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	if tab := m.activeTabModel(); tab != nil {
		if pane := tab.ActivePaneModel(); pane != nil {
			m.renamingPane = true
			m.paneRenameInput = pane.Name
		}
	}
	return m, nil
}

// toggleProjectSidebar shows or hides the reserved project column. Extracted
// from the kb.SidebarToggle case so the command palette dispatches into the
// same implementation the key does — the palette is a launcher, not a second
// code path, and this one has enough ordering to it that a copy would drift.
func (m Model) toggleProjectSidebar() (tea.Model, tea.Cmd) {
	// Refused below minWidthForSidebar rather than flipped invisibly:
	// sidebarWidth() returns 0 on a narrow terminal whatever sidebarOpen
	// says, so the toggle would repaint nothing while still writing
	// cfg.UI.SidebarOpen to disk — the user's next launch on a wide
	// terminal would then come up in whichever state the narrow one
	// happened to leave behind. Flash instead, so the key is not silent.
	if m.width < minWidthForSidebar {
		m.setFlash(fmt.Sprintf("terminal too narrow for the project sidebar (needs %d columns)", minWidthForSidebar))
		return m, m.flashCmd()
	}
	// The PROJECT sidebar reserves real layout width (paneAreaWidth), so
	// unlike the notification overlay this has to resize every pane's PTY —
	// and ClearScreen, because every column right of the strip shifts by its
	// width in one frame, which is exactly the kind of shift Bubble Tea's cell
	// diff mis-tracks.
	m.sidebarOpen = !m.sidebarOpen
	// resizeTabs FIRST, and it is not optional: resizeAllPanes does not
	// compute geometry, it READS pane.Width/Height and tab.CanvasW/H and
	// ships them. Those are written only by tab.Resize — i.e. by
	// resizeTabs (every tab of every project) or by View (the active tab
	// only). The toggle changes paneAreaWidth() for all of them, so
	// without this every background tab keeps its pre-toggle PTY size
	// until the next workspace broadcast or real window resize, and even
	// the active tab is a race between View and this Cmd's goroutine that
	// the daemon's same-size guard can settle the wrong way. Same
	// ordering as resizeTickMsg and toggleFocusForActiveTab.
	m.resizeTabs()
	// A screen preference, not session state: persisted to config (saved
	// on exit via ConfigChanged), never to workspace.json.
	m.cfg.UI.SidebarOpen = m.sidebarOpen
	m.configChanged = true
	return m, tea.Batch(tea.ClearScreen, m.resizeAllPanes())
}

// toggleFocusForActiveTab toggles focus mode on the active tab. Extracted
// from the kb.FocusPane case; shared with the context menu.
func (m Model) toggleFocusForActiveTab() (tea.Model, tea.Cmd) {
	if tab := m.activeTabModel(); tab != nil && tab.Root != nil {
		tab.ToggleFocus()
		m.resizeTabs()
		return m, tea.Batch(tea.ClearScreen, m.resizeAllPanes())
	}
	return m, nil
}

// openHistoryForActivePane opens the input-history modal for the active
// pane, gated on the plugin's record_history opt-in. Extracted from the
// kb.CommandHistory case; shared with the context menu.
func (m Model) openHistoryForActivePane() (tea.Model, tea.Cmd) {
	// Input history is disclosure beyond the workspace, which only an acting
	// client may ask for; the request would be dropped and the dialog would
	// wait on an answer that never comes.
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	tab := m.activeTabModel()
	if tab == nil {
		return m, nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return m, nil
	}
	supported := false
	if m.pluginRegistry != nil {
		if p := m.pluginRegistry.Get(pane.Type); p != nil {
			supported = p.Command.RecordHistory
		}
	}
	m = m.openHistoryDialog(pane.ID, pane.Type, supported)
	if supported {
		return m, m.requestHistory(pane.ID)
	}
	return m, nil
}

// openCloseTabConfirm opens the close-tab confirm for the active tab. Extracted
// from the kb.CloseTab case; shared with the command palette.
func (m Model) openCloseTabConfirm() (tea.Model, tea.Cmd) {
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	if tab := m.activeTabModel(); tab != nil {
		m.dialog = dialogConfirm
		m.confirmKind = "tab"
		m.confirmID = tab.ID
		m.confirmName = tab.Name
		// EVERY owned worktree in the tab, not the active pane's: a tab closes
		// as a unit, and one toggle covers the set it takes with it.
		m.resetConfirmWorktrees()
		m.confirmWorktrees = collectConfirmWorktrees(tab.Leaves())
		if cmd := m.requestWorktreeStatus(m.destOfTab(tab.ID)); cmd != nil {
			return m, tea.Batch(tea.ClearScreen, cmd)
		}
	}
	return m, tea.ClearScreen
}

// beginTabRename enters inline tab-rename mode for the active tab. Extracted
// from the kb.RenameTab case; shared with the command palette.
func (m Model) beginTabRename() (tea.Model, tea.Cmd) {
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	if tab := m.activeTabModel(); tab != nil {
		m.renaming = true
		m.renameInput = tab.Name
		// Force auto mode: renaming a tab scrolled out of view would type
		// into a label nobody can see. tabBarManualMode() already returns
		// false once the anchor is cleared, so this is the same "no reset
		// hook needed" mechanism a tab switch uses — just invoked directly,
		// since a rename does not otherwise change the active tab.
		m.tabScrollAnchor = ""
	}
	return m, nil
}

// paneTarget says where the pane the create-pane dialog is building will go.
//
// The dialog's first three steps (category → plugin → instance → setup) are
// identical either way; only the last step and the message sent differ. The
// zero value is the Ctrl+N behaviour that predates the new-tab flow, so any
// path that forgets to set this splits the current tab rather than creating a
// tab nobody asked for.
type paneTarget int

const (
	paneTargetSplit  paneTarget = iota // Ctrl+N: into the active tab
	paneTargetNewTab                   // Ctrl+T: as the first pane of a new tab
)

// openCreatePaneDialog opens the create-pane dialog at step 0 (the Ctrl+N flow).
// Extracted from the `key == "ctrl+n"` case; shared with the command palette.
func (m Model) openCreatePaneDialog() (tea.Model, tea.Cmd) {
	return m.openCreatePaneDialogFor(paneTargetSplit)
}

// openCreatePaneDialogFor is the shared opener for both targets.
//
// createPaneTarget is reset HERE rather than on each close path, and that is
// load-bearing: the step-0 escape, the instance-delete detour into the confirm
// dialog, and handleCreatePaneSplit's first refusal (the instance one) all
// leave the dialog without reaching its teardown block, and that teardown does
// not reset the target either — so its four refusals and every create leave it
// as it was. A target that outlived any one of those
// would make the next plain Ctrl+N create a TAB instead of a split — the fourth
// recurrence of the stale-dialog-state class this file already documents three
// of, and the reason this is a parameter rather than a field somebody sets
// afterwards.
func (m Model) openCreatePaneDialogFor(target paneTarget) (tea.Model, tea.Cmd) {
	if m.destReadOnly(m.rightsDest()) {
		cmd := m.refuseReadOnly()
		return m, cmd
	}
	// A parked or reconnecting host gets no form to fill in: its create could
	// not leave. Viewing its cached panes stays allowed.
	if dest, pinned := m.pinnableDest(); pinned {
		if why := m.linkDownReason(dest); why != "" {
			m.setErrorFlash(createNotDone(target) + why)
			return m, m.flashCmd()
		}
	}
	m.dialog = dialogCreatePane
	m.dialogCursor = 0
	m.createPaneStep = 0
	m.selectedCategory = 0
	m.createPaneTarget = target
	// Re-read the saved instances: the web gateway writes the same file, so
	// the copy read at start can be missing what a browser added.
	m.instanceStore = LoadInstances(config.InstancesPath())
	m.createPaneDest, m.createPanePinned = m.pinnableDest()
	return m, tea.ClearScreen
}

// pinnableDest is the destination a dialog opened NOW should submit to, with
// ok = true, or ok = false meaning "not known yet — let the router resolve it
// at send time". ok is what tells a pinned local daemon ("") from no pin.
//
// No pin is not a fallback, it is the two documented startup windows,
// and it must not be confused with `activeDest() == ""`:
//
//   - m.cur() == nil is the pre-first-broadcast window every session passes
//     through. Under --remote the router is keyed by the REMOTE host and holds
//     no "" conn at all, so pinning "" would aim the send at a destination that
//     does not exist.
//   - onlyOfflineProjects() is that same window once offline stand-ins have been
//     seeded: every known project is a placeholder for some OTHER host that
//     failed to dial, so m.cur() names an unreachable machine while the daemon
//     the send actually resolves to is fine.
//
// In both, Router.Send's sole-conn fallback is the thing that delivers — and
// that fallback is gated on the message being UNSTAMPED, so the send must skip
// the stamp entirely rather than stamp a best guess. See sendCreateTab.
func (m Model) pinnableDest() (dest string, ok bool) {
	if m.cur() == nil || m.onlyOfflineProjects() {
		return "", false
	}
	return m.activeDest(), true
}

// handleNewTab opens the create-pane dialog to choose the new tab's first pane.
//
// Ctrl+T used to send create_tab immediately, which always produced a shell.
// The daemon still does exactly that for a create carrying no spec, so every
// other client keeps the old behaviour. No client path sends one any more: the
// escape that used to is now a plain cancel.
//
// The reachability refusal moved here from the keypress: the send is what
// Router.Send drops silently, and letting the user fill in a directory, a
// branch and a session first — then dropping it — is worse than refusing the
// keystroke. Both carve-outs come with it, and both encode shipped bugs: a NIL
// m.cur() is the pre-first-broadcast window every session passes through (the
// unstamped send resolves through Router.Send's sole-conn fallback there), and
// onlyOfflineProjects is the same window once offline rows have been seeded for
// some OTHER destination while the local daemon is fine.
func (m Model) handleNewTab() (tea.Model, tea.Cmd) {
	if p := m.cur(); p != nil && !m.projectActionable(p) && !m.onlyOfflineProjects() {
		m.setErrorFlash("cannot reach " + hostLabel(p.Dest) + " — new tab not created")
		return m, m.flashCmd()
	}
	return m.openCreatePaneDialogFor(paneTargetNewTab)
}

// sendCreateTab is the ONE create_tab producer.
//
// A nil spec is still the wire's meaning of "the daemon picks", which every
// non-interactive producer relies on; the TUI simply has no path that sends one
// any more, now that cancelling the picker cancels the create outright.
//
// A KNOWN destination is aimed with sendForDestStrict rather than the unstamped
// m.client.Send the old createTab used: that send was safe only because the
// keypress and the send were the same instant, and a dialog can stay open while
// the active project moves under it (see createPaneDest). Strict because
// Router.Send drops an unroutable message and returns nil, so the loose form
// cannot tell the user their tab was never created.
//
// An UNPINNED destination is deliberately sent UNSTAMPED, and that asymmetry is
// load-bearing rather than a shortcut. Unpinned means one of the two startup
// windows pinnableDest documents, where the router must pick the destination
// itself — and its sole-conn fallback is gated on `!stamped`, so stamping ""
// (which stampDest maps to destLocal) makes that fallback unreachable and the
// send is dropped against a "" conn that, under --remote, never existed. Both
// windows regressed exactly that way when this function stamped unconditionally.
// A PINNED "" is the local daemon and is stamped like any other pin: unstamped,
// it went to whichever project was active by the time the user submitted.
//
// reqID is the request id the create_tab carries: the daemon answers an
// ordinary one only when it refuses the first pane, and only to an id-bearing
// request (createPaneRefusedMsg). Nothing is armed under it — a new tab holds
// no placeholder to unwind.
func (m Model) sendCreateTab(spec *ipc.FirstPaneSpec, reqID string) tea.Cmd {
	dest, pinned := m.createPanePin()
	// Typing guard (spec §8.1): this client is about to become the reason its
	// active project's ActiveTab changes, so the landing broadcast must not
	// read as another client's switch. There is no tab id to record yet — the
	// daemon mints one — so pendingTabCreateToken stands in for it. Value
	// receiver: this only reaches an existing map (every production Model's,
	// from NewModel), matching switchTab's synchronous recording so the guard
	// can never observe a create that is already in flight.
	//
	// proj.Dest == dest is required, not assumed: createPaneDest pins the
	// destination at dialog OPEN, and the active project can move to a
	// DIFFERENT destination while the dialog sits open. Recording under
	// (dest, m.cur().ID) then would pair a foreign dest with the wrong
	// project's id — a key applyTabMoveGuard could never legitimately match,
	// since it always looks up (dest, THAT dest's own active project). Better
	// to record nothing than to record a key that can only ever be wrong.
	if proj := m.cur(); proj != nil && proj.Dest == dest && m.requestedTab != nil {
		m.requestedTab[requestedTabKey(dest, proj.ID)] = pendingSwitch{target: pendingTabCreateToken, at: m.clock()}
	}
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgCreateTab, ipc.CreateTabPayload{
			Name:      "New Tab",
			FirstPane: spec,
		})
		if err != nil {
			log.Printf("create tab: build message: %v", err)
			return nil
		}
		msg.ID = reqID
		if !pinned {
			// No pre-flight check to make: the router resolves this one, and a
			// drop there is already logged. Reporting "cannot reach" about a
			// destination nobody named is the bug this branch exists to avoid.
			if err := m.client.Send(msg); err != nil {
				log.Printf("create tab: send: %v", err)
			}
			return nil
		}
		if err := m.sendForDestStrict(dest, msg); err != nil {
			return createTabFailedMsg{dest: dest}
		}
		return nil
	}
}

// createTabFailedMsg reports a create_tab that never reached its daemon. The
// send happens off the Update goroutine, so the flash cannot be set there.
type createTabFailedMsg struct{ dest string }

// forceRedraw is the full-repaint recovery hatch: drop every pane's render
// cache and every tab's leaves cache, then ClearScreen + re-probe the terminal
// size. Extracted verbatim from the kb.Redraw case; shared with the command
// palette. It mutates tab state, so it cannot be a bare func() tea.Cmd.
func (m Model) forceRedraw() (tea.Model, tea.Cmd) {
	for _, tab := range m.allTabs() {
		tab.invalidateLeaves()
		if tab.Root != nil {
			for _, pane := range tab.Leaves() {
				pane.invalidateRenderCache()
			}
		}
	}
	return m, tea.Batch(tea.ClearScreen, sizePollProbe)
}

// notesEditorBox computes the screen bounding box of the bordered notes
// notesPanelWidthNumerator / Denominator set the default notes-panel
// width as a fraction of the available tab area (numerator/denominator).
// The 2/5 ratio gives the pane the dominant share while leaving a
// comfortable editor panel on the right.
const (
	notesPanelWidthNumerator   = 2
	notesPanelWidthDenominator = 5
	notesPanelMinWidth         = 30 // minimum editor width, in columns
)

// notesPanelWidth returns the notes panel width for the current model
// state. Returns 0 when notes mode is inactive or the terminal is too
// narrow to render the editor. The notification sidebar is an overlay and
// no longer reserves width here. Single source of truth for the layout
// math used by both View() and notesEditorBox.
//
// The fraction (and its collapse guard) is taken of paneAreaWidth(), not raw
// m.width: the project sidebar has already claimed its columns by the time
// notes squeezes further, so basing the split on the full terminal width
// hands the notes panel a share of space the panes never actually had.
// Concretely, at total=100/sidebar=22 (paneAreaWidth=78), a raw-m.width split
// gave notes 40 and panes 38 — BELOW minTermWidth=40, undetected because the
// guard also checked against raw m.width (100-40=60, comfortably clear) — so
// the one guard whose entire job is preventing an unusably narrow pane region
// missed it. Splitting paneAreaWidth() gives notes 31 and panes 47, and the
// guard now protects the width panes actually get.
func (m Model) notesPanelWidth() int {
	if !m.notesMode || m.notesEditor == nil {
		return 0
	}
	avail := m.paneAreaWidth()
	notesW := avail * notesPanelWidthNumerator / notesPanelWidthDenominator
	if notesW < notesPanelMinWidth {
		notesW = notesPanelMinWidth
	}
	if avail-notesW < minTermWidth {
		return 0
	}
	return notesW
}

// notesEditorBox returns the outer screen box (x0/y0 inclusive, x1/y1
// exclusive) of the notes editor. Returns ok=false when notes mode is
// inactive or the terminal is too narrow to render the editor.
func (m Model) notesEditorBox() (boxX0, boxY0, boxX1, boxY1 int, ok bool) {
	if !m.notesMode || m.notesEditor == nil || m.activeTabModel() == nil {
		return 0, 0, 0, 0, false
	}
	notesW := m.notesPanelWidth()
	if notesW == 0 {
		return 0, 0, 0, 0, false
	}
	// m.width - notesW is still the right edge-anchored formula even with the
	// project sidebar open: View() joins [sidebar][panes][notes] left to
	// right, panes get exactly paneAreaWidth()-notesW, and
	// projectSidebarWidth()+paneAreaWidth() == m.width by construction — so
	// the notes box's screen-absolute left edge reduces to m.width-notesW
	// regardless of how much the sidebar reserved.
	boxX0 = m.width - notesW
	boxY0 = 1 // y=0 is the tab bar
	boxX1 = m.width
	boxY1 = m.height - 1 // last row is the status bar
	return boxX0, boxY0, boxX1, boxY1, true
}

// notesEditorPosAt converts screen (x, y) to a (row, col) document position
// in the notes editor, accounting for the bordered box, header/footer rows,
// the line number gutter, and the editor's current scroll offset.
//
// Returns ok=false when the screen point is outside the editor's outer box.
// Points inside the box but on the border / header / footer / gutter are
// clamped to the nearest body cell so a drag into the gutter still selects
// the first column of the relevant row.
func (m Model) notesEditorPosAt(screenX, screenY int) (row, col int, ok bool) {
	boxX0, boxY0, boxX1, boxY1, exists := m.notesEditorBox()
	if !exists {
		return 0, 0, false
	}
	if screenX < boxX0 || screenX >= boxX1 || screenY < boxY0 || screenY >= boxY1 {
		return 0, 0, false
	}
	// Body area: strip 1 char border on each side, 1 row of header at the
	// top (after the top border), and 1 row of footer at the bottom (before
	// the bottom border). The line number gutter width is dynamic — for
	// documents with >99 lines the gutter grows, so we query the editor
	// for its current value rather than hardcoding 4.
	lineNumWidth := m.notesEditor.editor.GutterWidth()
	bodyX0 := boxX0 + 1 + lineNumWidth
	bodyY0 := boxY0 + 2 // top border + header line
	bodyX1 := boxX1 - 1
	bodyY1 := boxY1 - 2 // bottom border + footer line
	if bodyX1 <= bodyX0 || bodyY1 <= bodyY0 {
		return 0, 0, false
	}

	// Clamp gutter / border / header / footer clicks into the body so a
	// drag into those zones still resolves to a sensible cell.
	if screenX < bodyX0 {
		screenX = bodyX0
	} else if screenX >= bodyX1 {
		screenX = bodyX1 - 1
	}
	if screenY < bodyY0 {
		screenY = bodyY0
	} else if screenY >= bodyY1 {
		screenY = bodyY1 - 1
	}

	ed := m.notesEditor.editor
	vrow := ed.ScrollTop + (screenY - bodyY0)
	vcol := screenX - bodyX0
	if ed.SoftWrap {
		// The editor is scrolled in visual-row space; translate the
		// visual (row, col) back to the underlying logical position
		// before returning to the caller, which expects logical
		// coordinates for selection and cursor updates.
		layout := ed.visualLayout(ed.contentWForLayout())
		row, col = ed.visualToLogical(layout, vrow, vcol)
		return row, col, true
	}
	return vrow, vcol, true
}

// logViewerPosAt converts screen (x, y) to a logical (row, col) position in the
// full-screen read-only viewer (dialogLogViewer), accounting for the title bar,
// the status bar, the line-number gutter, and the editor's scroll offset.
//
// Geometry mirrors renderTOMLEditorFullScreen exactly: row 0 is the title bar,
// the last row is the status bar, and everything between is editor body whose
// first GutterWidth() columns are line numbers. Returns ok=false outside the
// body; inside it, gutter columns clamp to column 0 so a drag that wanders left
// still selects from the start of the line.
func (m Model) logViewerPosAt(screenX, screenY int) (row, col int, ok bool) {
	e := m.tomlEditor
	if e == nil {
		return 0, 0, false
	}
	const bodyY0 = 1 // title bar
	bodyY1 := m.height - 1
	if bodyY1 <= bodyY0 || screenY < bodyY0 || screenY >= bodyY1 {
		return 0, 0, false
	}
	bodyX0 := e.GutterWidth()
	if screenX < bodyX0 {
		screenX = bodyX0
	}
	vrow := e.ScrollTop + (screenY - bodyY0)
	vcol := screenX - bodyX0
	if e.SoftWrap {
		// ScrollTop is a visual-row index while wrapping; translate back to the
		// logical position the selection API expects.
		layout := e.visualLayout(e.contentWForLayout())
		row, col = e.visualToLogical(layout, vrow, vcol)
	} else {
		row, col = vrow, vcol
	}
	// Both branches return a position that is valid to index Lines with. The
	// SoftWrap branch is already clamped by visualToLogical; the other is not —
	// a click below the last line yields a row past the end. Today's callers
	// clamp again, so nothing is out of range, but leaving the two branches with
	// different contracts hands the next caller a panic for free.
	row, col = e.clampPos(row, col)
	return row, col, true
}

// rawKeyFor is tryPluginRawKey, suppressed when a sequence just completed.
//
// A pending sequence outranks a plugin's raw_keys claim. This is the one place
// the design deliberately changes the precedence the Tier split encodes, and it
// is scoped to multi-step bindings: a single chord never sets seqAction, so no
// existing binding's relationship with raw_keys moves. Without it,
// `pane.close = "ctrl+b x"` is dead on any pane whose plugin claims x.
func (m Model) rawKeyFor(seqAction keymap.ActionID, key string, msg tea.KeyPressMsg) []byte {
	if seqAction != "" {
		return nil
	}
	return m.tryPluginRawKey(key, msg)
}

// structuralActions destroy or restructure the pane a notes editor is bound
// to, so notes must be flushed and torn down before one runs. Named once here
// because two call sites need the same list: the notes block in handleKey, and
// the completed-sequence path that bypasses it.
var structuralActions = map[keymap.ActionID]bool{
	"pane.close": true, "tab.close": true,
	"pane.split_h": true, "pane.split_v": true,
}

func isStructuralAction(id keymap.ActionID) bool { return structuralActions[id] }

// armedPaneID is the pane a pending sequence was started in. A completed
// sequence must act on that pane, not on whichever one happens to be active
// two keystrokes later.
func (m Model) armedPaneID() string {
	if tab := m.activeTabModel(); tab != nil {
		return tab.ActivePane
	}
	return ""
}

// cancelSequence clears any pending prefix sequence. Bumping the generation is
// what stops a cancelled sequence's in-flight timeout tick from clearing a
// sequence started after it.
func (m *Model) cancelSequence() {
	if len(m.pendingSeq) == 0 {
		return
	}
	m.pendingSeq = nil
	m.pendingGen++
}

// sequenceTimeoutMsg drops a pending sequence. gen pins it to the sequence that
// armed it: without that, a cancelled sequence's in-flight tick clears the one
// the user started after it.
type sequenceTimeoutMsg struct{ gen int }

// armSequenceTimeout returns a tick for the current sequence generation, or nil
// when the timeout is off (the shipped default).
func (m Model) armSequenceTimeout() tea.Cmd {
	// Nothing pending means nothing to expire. Without this the esc-cancel and
	// dropped-sequence paths each schedule a tick that can only no-op, one per
	// rejected keystroke once a timeout is configured.
	if m.seqTimeout <= 0 || len(m.pendingSeq) == 0 {
		return nil
	}
	gen := m.pendingGen
	return tea.Tick(m.seqTimeout, func(time.Time) tea.Msg {
		return sequenceTimeoutMsg{gen: gen}
	})
}

// stepSequence advances the prefix machine by one chord.
//
// Returns:
//   - (m, "", true)   the key was consumed — a sequence is now pending, or one
//     was cancelled or dropped. handleKey returns immediately.
//   - (m, id, false)  a multi-step sequence completed. handleKey continues with
//     its between-tier guards disabled so the action runs from its own tier.
//   - (m, "", false)  nothing happened; handleKey dispatches as it always did.
//
// The probe is TIER-AGNOSTIC. pane.close is late-tier, so binding it to
// "ctrl+b x" leaves the opening chord in neither tier's chord map; a
// tier-scoped probe would answer none and the sequence could never complete.
func (m Model) stepSequence(msg tea.KeyPressMsg, key string) (Model, keymap.ActionID, bool) {
	m.seqFlash = ""

	// The world can change under an armed prefix with no keypress at all: a
	// daemon broadcast moves the active pane (MCP set_active_pane, switch_tab),
	// or a message-driven dialog opens and closes. Completing the sequence then
	// would act on a pane the user never armed it in — the same hazard the
	// mouse-click cancel exists for, arriving by a route no input event covers.
	// The timeout would eventually catch it, but it ships off.
	if len(m.pendingSeq) > 0 && m.armedPaneID() != m.pendingPane {
		m.cancelSequence()
	}

	c, err := keymap.ParseChord(key)
	if err != nil {
		// An unparseable key is not a sequence step. Drop any pending prefix
		// rather than leaving it armed: every other "not part of this sequence"
		// path clears it, and leaving it would read the NEXT keystroke as step
		// two of a sequence the user has every reason to think was abandoned.
		if len(m.pendingSeq) > 0 {
			m.cancelSequence()
			return m, "", true
		}
		return m, "", false
	}

	// Esc always cancels, ahead of the probe: a binding could legitimately use
	// esc as a sequence step, and the escape hatch outranks it.
	if key == "esc" && len(m.pendingSeq) > 0 {
		m.cancelSequence()
		return m, "", true
	}

	// Literal escape: prefix prefix sends ONE raw chord to the pane. Returning
	// unhandled hands the original KeyPressMsg to handleKey's default branch,
	// so keyToBytes does the encoding and there is no second byte table to keep
	// in sync. Quil panes routinely ssh into hosts running tmux, and without
	// this the remote tmux has no reachable prefix at all.
	if len(m.pendingSeq) == 1 && m.pendingSeq[0] == c {
		m.cancelSequence()
		return m, "", false
	}

	cand := make([]keymap.Chord, 0, len(m.pendingSeq)+1)
	cand = append(cand, m.pendingSeq...)
	cand = append(cand, c)

	switch id, kind := m.keymap.MatchSeq(cand); kind {
	case keymap.MatchPartial:
		m.pendingSeq = cand
		m.pendingPane = m.armedPaneID()
		m.pendingGen++
		return m, "", true
	case keymap.MatchExact:
		// A length-1 exact is a plain chord. Leave it to the tier lookups, or
		// it would run on the wrong side of tryPluginRawKey and quietly beat a
		// plugin's raw_keys claim it is supposed to lose to.
		if len(cand) == 1 {
			return m, "", false
		}
		m.cancelSequence()
		return m, id, false
	}

	// No match. A pending sequence is dropped with a visible flash; a bare
	// chord falls through untouched, which is what keeps every single-chord
	// binding byte-identical to its pre-sequence behaviour.
	if len(m.pendingSeq) > 0 {
		// Names the PENDING prefix, never the unmatched chord that ended it.
		// Ctrl+B is readline's backward-char, so under the tmux preset the
		// machine arms on an ordinary shell keystroke — and the next character
		// typed might be a character of a password at an ssh or sudo prompt.
		// It is swallowed either way; painting it on the status bar until the
		// following keypress is what this avoids.
		m.seqFlash = keymap.Sequence(m.pendingSeq).String() + " — no such binding"
		m.cancelSequence()
		return m, "", true
	}
	return m, "", false
}

// notesKeyExempt reports whether a key should bypass the notes editor and
// reach the normal global handlers (structural changes, tab/pane management,
// dialogs). Anything not on this list is consumed by the editor as text
// input while notes mode is active.
//
// Note: Tab and Shift+Tab are deliberately NOT in this list — in notes mode
// they cycle keyboard focus between the editor and the bound pane, handled
// as a hard-coded case in the caller (not driven by kb.NextPane, which is
// now unbound by default since spatial navigation moved to Alt+Arrow).
//
// Note: the overlay toggles (lazygit Alt+G, hunk Alt+D, yazi Alt+Shift+F) are
// deliberately NOT in this list — notes mode binds the editor to a pane, and
// popping a full-screen overlay over it mid-edit conflicts with the notes
// layout. All of them fall through
// to the editor harmlessly as plain text input.
func (m Model) notesKeyExempt(key string) bool {
	if key == "" {
		return false
	}
	// Exempt ACTIONS, not raw config strings. Resolving through the registry is
	// what lets the binding source move: comparing against cfg.Keybindings here
	// would silently start matching against empty strings the moment bindings
	// live anywhere else, and every structural key would stop flushing the
	// editor before it fires.
	exempt := []keymap.ActionID{
		// Vertical spatial nav — there's no up/down axis in the notes 2-panel
		// layout (pane|editor), so Alt+Up/Alt+Down flush and exit notes, then
		// the global handler runs NavigateDirection to the closest neighbor.
		// Alt+Left and Alt+Right are handled by the notes-mode focus toggle
		// earlier in handleKey and never reach this function.
		"pane.up", "pane.down",
		// Structural — close/split implicitly destroys the bound pane and must
		// flush + exit notes before running.
		"pane.close", "tab.close", "pane.split_h", "pane.split_v",
		// Tab management.
		"tab.new", "tab.rename", "pane.rename", "tab.cycle_color",
		// Other modes.
		"pane.focus_toggle",
		// Force repaint — view-level, harmless while the editor is open.
		"app.redraw",
		// Notification center.
		"notification.toggle", "notification.focus", "pane.go_back", "pane.mute", "pane.toggle_eager",
		// Project sidebar — view-level, and resizeAllPanes covers the notes
		// layout's own dependency on paneAreaWidth().
		"sidebar.toggle",
		// Preview wrap toggle — pane-level view state, harmless in notes mode.
		"pane.toggle_wrap",
		// Pane process restart — opens a confirm dialog, never types into
		// the notes editor.
		"pane.restart",
		// Tools and dialogs.
		"json.transform", "pane.quick_actions", "pane.command_history", "project.new",
		// Project navigation — switchProject (reached by both) already calls
		// exitNotesModeInPlace itself, so exempting these just lets the key
		// reach it instead of being swallowed as editor text.
		"project.picker", "project.toggle", "project.next", "project.prev",
		// Attention queue — notes are exactly the sort of thing left open
		// while an agent grinds in another pane, so "notes are focused" is a
		// likely state at the moment the queue is needed, arguably more so
		// than for the project picker above. handleKey's editor-focused
		// exempt branch calls exitNotesModeInPlace BEFORE falling through to
		// jumpToNextBlocked, so the teardown always lands on the OLD tab
		// whether the jump crosses a project boundary or only moves the
		// active tab within the current one.
		"project.attention_queue",
	}
	for _, id := range exempt {
		if m.isAction(key, id) {
			return true
		}
	}
	// Tab switching is exempt for the same reason as the structural keys: it
	// moves off the tab the editor is bound to. It reads from the registry now
	// that alt+1..9 are actions — a literal alt+digit list would exempt the
	// stale keys and not the rebound ones.
	for _, id := range []keymap.ActionID{
		"tab.switch_1", "tab.switch_2", "tab.switch_3", "tab.switch_4", "tab.switch_5",
		"tab.switch_6", "tab.switch_7", "tab.switch_8", "tab.switch_9",
		"tab.next", "tab.prev", "system.shortcuts",
		// Reordering moves the bound tab's SLOT, not the binding: the editor
		// stays on the same pane, so both are as harmless here as
		// tab.cycle_color. Project moves likewise change list order only.
		"tab.move_left", "tab.move_right", "project.move_up", "project.move_down",
	} {
		if m.isAction(key, id) {
			return true
		}
	}
	// Still hardcoded in handleKey, so still listed literally here.
	switch key {
	case "f1", "ctrl+n":
		return true
	}
	return false
}

// exitNotesModeInPlace flushes pending notes and tears down notes mode
// state on the receiver, but does NOT return a command — used when the
// caller intends to fall through to another handler in the same Update
// invocation.
// exitNotesModeInPlace is the single canonical teardown for notes mode. It
// flushes pending edits, reverts the tab's focus mode if we owned the toggle,
// and clears every notes-mode flag on the model. All other code paths
// (exitNotesMode, structural shortcut fall-through, applyWorkspaceState
// reconciliation, switchTab) delegate to this function so the teardown is
// guaranteed consistent.
//
// IMPORTANT: this function operates on the active project's active tab
// at the time of the call. Callers that are about to change that tab
// (e.g. switchTab) must invoke this FIRST so focus reverts on the old tab.
func (m *Model) exitNotesModeInPlace() {
	if m.notesEditor.Remote() {
		m.flushRemoteNotesInPlace()
	} else if m.notesEditor != nil {
		if err := m.notesEditor.Close(); err != nil {
			log.Printf("save notes on exit: %v", err)
		}
	}
	if m.notesEnteredFocus {
		if tab := m.activeTabModel(); tab != nil && tab.FocusMode() {
			tab.ExitFocus()
		}
	}
	m.notesMode = false
	m.notesEditor = nil
	m.notesPaneFocused = false
	m.notesEnteredFocus = false
	m.notesAnchorRow = 0
	m.notesAnchorCol = 0
}

// exitNotesMode is the command-returning form of exitNotesModeInPlace, used
// when the Update loop needs a batched ClearScreen + resize command after
// the teardown. Uses a pointer receiver so a discarded call (e.g., a bare
// `m.exitNotesMode()` statement) still mutates the model — preventing the
// "silent reinstate" footgun the previous review flagged.
func (m *Model) exitNotesMode() (tea.Model, tea.Cmd) {
	m.exitNotesModeInPlace()
	return *m, tea.Batch(tea.ClearScreen, m.resizeAllPanes())
}

// viewCacheBox holds the frame View last built. See Model.viewCache for why
// this is reached through a pointer.
type viewCacheBox struct {
	valid bool
	view  tea.View
	// builds counts real rebuilds. It is what the coalescing tests assert on:
	// comparing rendered content proves a skip was HONEST, this proves the skip
	// actually happened.
	builds int
	// The last sidebar hover resolution (sidebarHoverAt): row hoverY resolved
	// to hoverKey while the frame counter read hoverBuilds. The rows change
	// only through a state change, and a state change rebuilds the frame, so
	// an unchanged counter means the same row slice — the guarantee the skip
	// itself rests on. hoverResolves counts the slow path, for the tests.
	hoverValid    bool
	hoverY        int
	hoverBuilds   int
	hoverKey      sidebarHoverKey
	hoverResolves int
}

func (m Model) View() tea.View {
	if m.skipRender && m.viewCache != nil && m.viewCache.valid {
		// Counted, because the perf log's view(n=...) is the number this
		// project's render-cost analysis is built on and coalescing silently
		// changed what it means. Without this the stat would report REBUILDS
		// while reading like frames delivered, and a future measurement would
		// compare it against pre-coalescing numbers that counted every frame.
		m.perfStats.recordSkippedView()
		if m.skipHidden {
			// A strict subset of the above — see recordHiddenSkip. Counted here
			// rather than in Update because this is the only place that knows
			// the cache was actually served.
			m.perfStats.recordHiddenSkip()
		}
		return m.viewCache.view
	}
	viewStart := time.Now()
	defer func() { m.perfStats.recordView(time.Since(viewStart)) }()
	var content string

	if m.width == 0 || m.height == 0 {
		content = "Connecting to quild..."
	} else if m.width < minTermWidth || m.height < minTermHeight {
		content = fmt.Sprintf("Terminal too small (%dx%d)\nMinimum: %dx%d",
			m.width, m.height, minTermWidth, minTermHeight)
		content = lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, content)
	} else if m.dialog == dialogPluginMigration && m.migrationLeft != nil {
		content = m.renderMigrationFullScreen()
	} else if (m.dialog == dialogTOMLEditor || m.dialog == dialogLogViewer) && m.tomlEditor != nil {
		// TOML editor and log viewer both take over the full screen
		// (bypass dialog rendering). The log viewer reuses the same
		// TextEditor with ReadOnly=true and HighlightPlain.
		content = m.renderTOMLEditorFullScreen()
	} else if m.dialog != dialogNone {
		content = m.renderDialog()
	} else {
		var sections []string

		// Active tab content + optional notes editor; the notification
		// sidebar is composited OVER the right edge afterwards
		// (overlayRight) — it takes no layout width, so panes never
		// resize when it toggles. Layout math single source of truth:
		// notesPanelWidth / sidebarOverlayWidth (notesEditorBox and the
		// mouse handlers stay in lockstep with this renderer). The project
		// sidebar is different — it DOES reserve layout width
		// (paneAreaWidth), so it is joined on the LEFT before any of the
		// above rather than composited over anything.
		tabH := m.height - chromeHeight
		notesW := m.notesPanelWidth()
		projSidebarW := m.projectSidebarWidth()
		// tabContent is assembled whether or not there is an active tab. An
		// active project with NO tabs used to skip this whole section — the
		// project sidebar with it — so the user got an empty screen and lost
		// the navigation needed to leave it (Alt+P/Alt+O still worked; the
		// mouse did not). Two shipped paths reach that state, both now also
		// repaired daemon-side, but the client must not depend on a daemon's
		// repair to keep its own navigation painted.
		var tabContent string
		if tab := m.activeTabModel(); tab != nil {
			tab.SetCanvas(m.paneAreaWidth(), tabH)
			tab.SetChrome(m.projectSidebarWidth())
			tab.Resize(m.paneAreaWidth()-notesW, tabH)
			// Pass per-frame state to panes for rendering
			if tab.Root != nil {
				for _, pane := range tab.Leaves() {
					pane.activeSel = m.selection
					pane.focusMode = tab.FocusMode() && pane.ID == tab.ActivePane
					pane.mcpHighlight = m.mcpHighlights[pane.ID]
				}
			}
			tabContent = tab.View()
			if notesW > 0 {
				editorFocused := !m.notesPaneFocused
				tabContent = lipgloss.JoinHorizontal(lipgloss.Top, tabContent, m.notesEditor.View(notesW, tabH, editorFocused))
			}
		} else {
			tabContent = m.renderEmptyTabArea(m.paneAreaWidth(), tabH)
		}
		if sw := m.sidebarOverlayWidth(); sw > 0 {
			m.notifications.focused = m.sidebarFocused
			// totalW is the PANE AREA, not the terminal: at this point
			// tabContent is only paneAreaWidth wide and the project
			// sidebar has not been joined on yet. Passing m.width made
			// overlayRight pad every line out to the full terminal width,
			// so the JoinHorizontal below produced a frame
			// projectSidebarWidth() columns WIDER than the terminal. The
			// strip's screen columns are unchanged — after the left join
			// the pane area's right edge is still the screen's.
			tabContent = overlayRight(tabContent, m.notifications.View(tabH, m.paneLocator()), m.paneAreaWidth(), sw)
		}
		// The tab bar labels the PANE column, so it is joined above the panes
		// and INSIDE that column — one line of paneAreaWidth() starting at
		// screen column projectSidebarWidth(). Joining it as its own
		// full-width section above everything instead put row 0 over the
		// project sidebar too, so the tabs sat flush against the sidebar's
		// left edge rather than above the panes they name. The sidebar is a
		// full-height left column beside the pair, which is what puts its
		// PROJECTS heading on the same screen row as the tab names.
		// joinVerticalWidth / joinHorizontalWidth instead of lipgloss's joins:
		// both blocks are already exactly this wide, and lipgloss re-measures
		// every line of a full-screen string to discover it needs to pad
		// nothing. Measured at 54.7% of a warm frame, 97% of it inside these
		// joins. Both helpers verify the assumption and fall back to lipgloss
		// when it does not hold, so a ragged block is slower rather than wrong.
		paneArea := joinVerticalWidth(m.paneAreaWidth(), m.renderTabBar(), tabContent)
		if projSidebarW > 0 {
			paneArea = joinHorizontalWidth(projSidebarW, m.paneAreaWidth(),
				m.renderSidebar(m.sidebarContentHeight()), paneArea)
		}
		// Drag preview: a rule at the PENDING edge. The strip itself must not
		// move mid-drag — see the sidebarDragging field comment — so the
		// indicator is the only thing that follows the cursor. Composited like
		// the context menu, on paneArea, whose first line IS screen row 0.
		if m.sidebarDragging && m.sidebarDragW > 0 {
			rows := strings.Count(paneArea, "\n") + 1
			paneArea = overlayAt(paneArea, sidebarDragRuleBlock(rows), m.sidebarDragW-1, 0, m.width)
		}
		// Pane drag preview — composited like the sidebar rule above, on
		// paneArea, whose first line is screen row 0.
		paneArea = m.paneDragOverlay(paneArea)
		if m.ctxMenu.open() {
			// ctxMenu coords are screen rows and paneArea's first line IS
			// screen row 0 (the tab bar), so no shift.
			paneArea = overlayAt(paneArea, renderCtxMenu(m.ctxMenu), m.ctxMenu.x, m.ctxMenu.y, m.width)
		}
		sections = append(sections, paneArea)

		// Status bar
		sections = append(sections, m.renderStatusBar())

		content = lipgloss.JoinVertical(lipgloss.Left, sections...)
	}

	// Reconnect banner: an overlay over row 0 (the tab bar), so it reserves no
	// layout height and appearing or clearing it never resizes a pane. The tab
	// bar is the right thing to cover — tab switching is frozen anyway, and
	// obscuring pane content would hide the state the user is waiting on.
	//
	// Only for the ACTIVE project's daemon: it is one row, the user is looking at
	// one project, and a banner naming a host whose panes are not on screen would
	// read as an outage of the ones that are.
	if m.linkOf(m.activeDest()).active {
		content = overlayAt(content, m.renderReconnectBanner(m.width), 0, 0, m.width)
	}

	// Unfocused dim: the last thing done to the frame, and deliberately so.
	// Everything above has already been composed into `content` — chrome,
	// panes, overlays, banners — so one pass fades all of it, and being
	// downstream of every render cache means a focus change needs no
	// invalidation anywhere. Gated on termFocused alone: that starts true and
	// only a DEC 1004 blur clears it, so a terminal without focus reporting
	// never dims rather than dimming forever.
	if !m.termFocused {
		if amount := m.cfg.UI.UnfocusedDimAmount(); amount > 0 {
			content = dimFrame(content, m.dimInputs(amount))
		}
	}

	v := tea.NewView(content)
	v.AltScreen = true
	// Desktop toasts suppress only for the pane the user is DEMONSTRABLY watching
	// — which needs window focus as well as on-screen position — and this is the
	// only thing that makes window focus knowable. Harmless where unsupported: the
	// terminal ignores the sequence and simply never reports.
	v.ReportFocus = true
	v.MouseMode = tea.MouseModeCellMotion
	if m.ctxMenu.open() || (m.dialog == dialogNone && m.projectSidebarWidth() > 0) {
		// Cell-motion only reports motion while a button is held, so the
		// context menu's hover highlight and the project sidebar's would be
		// dead under it. All-motion is scoped to the frames that paint one of
		// the two — a dialog draws no sidebar — and the flood of buttonless
		// motion it brings is routed to the hover alone, which serves the
		// cached frame while the hovered row is unchanged (Update's
		// MouseMotionMsg arm).
		v.MouseMode = tea.MouseModeAllMotion
	}
	// v.Cursor stays nil — the hardware cursor is never shown. Every pane
	// type gets a software reverse-video caret drawn into the frame by
	// renderContent/insertCursor instead. Positioning the real cursor via
	// tea.View.Cursor was tried and reverted: the per-frame repositioning
	// desynced Bubble Tea's diff writer on Windows and the first typed
	// character landed one cell off ("Test" → "T est").
	if m.viewCache != nil {
		m.viewCache.view = v
		m.viewCache.valid = true
		m.viewCache.builds++
	}
	return v
}

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Per-key trace for modified keys. Flip [logging] level = "debug" in
	// config.toml to see every modified key reaching Quil. Useful for
	// diagnosing input-freeze and missing-key bugs.
	if msg.Mod != 0 {
		logger.Debug("handleKey: key=%q Mod=%v Code=%d Text=%q", key, msg.Mod, msg.Code, msg.Text)
	}

	// Dialog mode: route input to dialog handler.
	//
	// Cancel any pending sequence on the way in. A dialog can open with no
	// keypress at all — MsgPluginError matches a pattern against a pane's PTY
	// output, and the upgrade prompt is driven from WindowSizeMsg — and while
	// one is up View draws only the dialog, so the pending indicator is not on
	// screen either. Without this, dismissing that dialog leaves a prefix armed
	// that the user has no way to know about, and the next character they type
	// completes a sequence they never started.
	if m.dialog != dialogNone {
		m.cancelSequence()
		return m.handleDialogKey(msg)
	}

	// Rename mode: capture input for tab/pane name editing
	if m.renaming {
		return m.handleRenameKey(msg)
	}
	if m.renamingPane {
		return m.handlePaneRenameKey(msg)
	}

	// Context menu open: it captures navigation until closed. Quit passes
	// through inside the handler (never swallow quit).
	if m.ctxMenu.open() {
		return m.handleCtxMenuKey(key)
	}

	// Esc abandons an armed pane drag. Consumed: it is the drag's cancel key.
	if m.paneDrag.active() && key == "esc" {
		m.clearDragState()
		return m, nil
	}

	// Notes mode: while active, keyboard input is split between the bound
	// pane (left) and the notes editor (right). Alt+Left focuses the pane,
	// Alt+Right focuses the editor — spatial directions that match the
	// physical layout of the two panels. Tab inside notes mode is NOT a
	// focus-toggle: it reaches the editor (inserts tab) or the PTY (shell
	// completion), matching the rest of Quil's "Tab belongs to the PTY"
	// policy.
	if m.notesMode && m.notesEditor != nil {
		// Universal keys — handled the same way regardless of which side
		// currently has focus.
		switch {
		case m.isAction(key, "pane.notes_toggle"):
			return m.exitNotesMode()
		case m.isAction(key, "app.quit"):
			return m.requestQuit()
		case m.isAction(key, "pane.left"):
			// Alt+Left — focus the bound pane (on the left in notes layout).
			// Idempotent: no-op if the pane is already focused.
			m.notesPaneFocused = true
			return m, nil
		case m.isAction(key, "pane.right"):
			// Alt+Right — focus the editor (on the right in notes layout).
			// Idempotent: no-op if the editor is already focused.
			m.notesPaneFocused = false
			return m, nil
		}

		// Structural keys (close pane/tab, split) destroy or restructure
		// the bound pane. Flush + exit notes first, regardless of which
		// side currently has focus, then fall through to the normal
		// handler so the structural action still fires.
		structural := m.isAction(key, "pane.close") || m.isAction(key, "tab.close") ||
			m.isAction(key, "pane.split_h") || m.isAction(key, "pane.split_v")
		if structural {
			m.exitNotesModeInPlace()
		} else if m.notesPaneFocused {
			// Pane has focus — fall through to the normal handlers below.
			// Global shortcuts (dialogs, rename, ...) work as usual, and
			// unmatched keys are forwarded to the PTY by the default
			// branch at the bottom of this function.
		} else if m.notesKeyExempt(key) {
			// Editor focused + non-structural exempt shortcut — flush
			// notes and fall through so the global handler runs.
			m.exitNotesModeInPlace()
		} else {
			// Editor has focus and the key is plain text input.
			action, cmd := m.notesEditor.HandleKey(key)
			switch action {
			case notesActionExit:
				return m.exitNotesMode()
			case notesActionSave:
				return m, m.sendNoteSave(m.notesEditor.Conflict())
			case notesActionReload:
				return m, m.reloadNote()
			}
			return m, cmd
		}
	}

	// Overlay visible: intercept keys before global shortcuts reach pane-level
	// handlers (ClosePane, RenamePane, notes toggle, split, etc.). The sidebar-
	// focused branch below must NOT steal keys while an overlay tool is on
	// screen. The kb.ToggleLazygit / kb.ToggleHunk cases in the main switch are
	// still reachable when the overlay is hidden (this block only fires when
	// overlayVisible is true).
	if tab := m.activeTabModel(); tab != nil && tab.overlayVisible && tab.overlayPane != nil && m.dialog == dialogNone && !m.renaming && !m.renamingPane {
		// Quit is taken here rather than inside handleOverlayKey, which
		// returns only a Cmd: requestQuit may have to wait for note saves.
		if m.isAction(key, "app.quit") {
			return m.requestQuit()
		}
		return m, m.handleOverlayKey(msg, tab)
	}

	// Prefix sequence machine. Placed here so every mode that fully owns the
	// keyboard is already inert by construction: dialog, rename, pane-rename,
	// context menu and overlay all return above. The reconnect/parked screen
	// never reaches handleKey at all — freezeInput is called unconditionally in
	// Update and returns frozen.
	//
	// The two modes named below sit DOWNSTREAM of this point, so ordering does
	// not cover them. Add a mode here if you add one that consumes keys after
	// this line.
	//
	// seqAction is set only when a MULTI-STEP sequence completed. It makes the
	// lookups below resolve to that action and disables the between-tier
	// guards, because a completed sequence must run from its own tier and must
	// outrank a plugin's raw_keys claim on its final chord.
	// The dropped-sequence flash lives until the next keypress. Cleared here
	// rather than inside stepSequence, which is skipped entirely while the
	// sidebar has focus or a selection is active — press F3 after a dropped
	// sequence and the message would otherwise stay on the status bar for the
	// rest of the session.
	m.seqFlash = ""

	var seqAction keymap.ActionID
	if !(m.sidebarFocused && m.notifications.visible) && m.selection == nil {
		var consumed bool
		m, seqAction, consumed = m.stepSequence(msg, key)
		if consumed {
			return m, m.armSequenceTimeout()
		}
		// A completed sequence reaches its action WITHOUT passing through the
		// notes block above, so that block's handling has to be repeated for
		// the actions it treats specially. This mirrors it arm for arm — see
		// the notesMode branch earlier in this function.
		//
		// The two that bite hardest are pane.left / pane.right. In notes mode
		// they switch focus between the editor and the bound pane; run through
		// the ordinary late-tier arm instead, they navigate to another pane
		// entirely, and the next workspace broadcast re-syncs the active pane
		// back to the bound one — so the move silently undoes itself. Under a
		// vim-style prefix keymap (`pane.right = "${prefix} l"`) that is the
		// normal way to press them.
		if seqAction != "" && m.notesMode && m.notesEditor != nil {
			switch {
			case seqAction == "pane.notes_toggle":
				return m.exitNotesMode()
			case seqAction == "app.quit":
				return m.requestQuit()
			case seqAction == "pane.left":
				m.notesPaneFocused = true
				return m, nil
			case seqAction == "pane.right":
				m.notesPaneFocused = false
				return m, nil
			case isStructuralAction(seqAction):
				// Destroys or restructures the bound pane: flush and tear down
				// before it runs, then fall through so the action still fires.
				m.exitNotesModeInPlace()
			}
		}
	}

	// Early-tier actions (always available). This lookup sits BEFORE
	// tryPluginRawKey, so an action resolved here beats a plugin's raw_keys
	// claim on the same chord. Moving one of these into the late switch below
	// silently hands the chord to the plugin — see keymap.Tier.
	earlyID, _ := m.keymap.MatchTier(keymap.TierEarly, key)
	if seqAction != "" {
		// A completed sequence replaces the chord lookup entirely. Blanking the
		// other tier matters: the sequence's final chord may ALSO be bound as a
		// plain chord here, and running that instead would fire an action the
		// user did not ask for.
		earlyID = ""
		if a, ok := keymap.Lookup(seqAction); ok && a.Tier == keymap.TierEarly {
			earlyID = seqAction
		}
	}
	switch earlyID {
	case "notification.toggle":
		// Alt+N: toggle visibility only, never focus. The sidebar is an
		// overlay — no pane resize needed, only a full repaint.
		m.notifications.visible = !m.notifications.visible
		m.sidebarFocused = false
		if m.notifications.visible {
			return m, tea.Batch(tea.ClearScreen, m.startSidebarTick())
		}
		return m, tea.ClearScreen
	case "sidebar.toggle":
		return m.toggleProjectSidebar()
	case "notification.focus":
		// Ctrl+Alt+N: open (if hidden) and focus sidebar
		if !m.notifications.visible {
			m.notifications.visible = true
		}
		m.sidebarFocused = true
		return m, tea.Batch(tea.ClearScreen, m.startSidebarTick())
	case "pane.go_back":
		return m.popPaneHistory()
	case "pane.mute":
		cmd := m.toggleActivePaneMute()
		return m, cmd
	case "pane.toggle_eager":
		cmd := m.toggleActivePaneEager()
		return m, cmd
	case "pane.toggle_wrap":
		// Flip the active wide-canvas pane's preview between left-edge
		// crop (default) and soft-wrap. View-only state — no IPC, no PTY
		// touch; the preview layout cache re-keys on the flag. A follower
		// pane renders the same preview when its grid is cut (spec §5.2),
		// so the toggle reaches it too.
		if tab := m.activeTabModel(); tab != nil {
			if pane := tab.ActivePaneModel(); pane != nil && (pane.WideCanvas || pane.follower) {
				pane.previewWrap = !pane.previewWrap
			}
		}
		return m, nil
	case "pane.toggle_lazygit":
		cmd := m.handleToggleLazygit()
		return m, cmd
	case "pane.toggle_hunk":
		cmd := m.handleToggleHunk()
		return m, cmd
	case "pane.toggle_yazi":
		cmd := m.handleToggleYazi()
		return m, cmd
	case "pane.command_history":
		return m.openHistoryForActivePane()
	case "pane.quick_actions":
		return m.openQuickActionsMenu()
	case "project.new":
		return m.openNewProjectDialog()
	case "project.destroy":
		// The ACTIVE project, because that is the only one a keystroke can
		// name — the sidebar's right-click menu is how another one is reached.
		// Opens the same confirm the menu does rather than destroying: this
		// takes every tab and pane under it, so it must never fire straight
		// off a keypress.
		// Same choice the context menu makes, for the same reason: on a remote
		// project Destroy is the action that cannot do what the user means,
		// because the daemon simply bootstraps a replacement.
		if p := m.cur(); p != nil {
			if p.Dest != "" {
				return m, m.confirmDisconnectHost(p.ID)
			}
			return m, m.confirmDestroyProject(p.ID)
		}
		return m, nil
	case "project.picker":
		return m.openProjectPicker()
	case "project.next", "project.prev":
		// A single project flashes rather than no-opping silently, for the
		// same reason the empty attention queue and the narrow-terminal
		// sidebar refusal do — and this is the ordinary state until the user
		// creates a second project, so it is the FIRST thing they would press
		// it in.
		if len(m.projects) < 2 {
			m.setFlash("only one project")
			return m, m.flashCmd()
		}
		delta := 1
		// The resolved action IS the direction now. Re-matching the key against
		// kb.ProjectPrev here would answer a different question than the lookup
		// that got us into this arm: with both fields bound to one chord the
		// registry awards it to project.next (lower Order, reported as a
		// duplicate conflict), and a kbMatches re-check would then run it
		// backwards.
		if earlyID == "project.prev" {
			delta = -1
		}
		// Sequenced for the same reason as ProjectToggle below: cycleProject
		// mutates m through a pointer receiver via switchProject.
		cmd := m.cycleProject(delta)
		return m, cmd
	case "project.move_up", "project.move_down":
		// The resolved action is the direction, as for project.next/prev
		// above. Silent at the ends of the list, like the tab moves: the
		// list itself shows there is nowhere further to go.
		delta := 1
		if earlyID == "project.move_up" {
			delta = -1
		}
		cmd := m.moveActiveProject(delta)
		return m, cmd
	case "project.toggle":
		// No bounce target flashes rather than doing nothing, for the same
		// reason the AttentionQueue empty case below does. This is the
		// ORDINARY state on a fresh launch: prevProject is only written by
		// switchProject, so until the user has switched once there is
		// genuinely nowhere to bounce back to — and a silent key there reads
		// as broken rather than as "not yet". It also covers a prevProject
		// whose project has since been destroyed. The check lives here, not
		// in toggleLastProject, which keeps its nil-means-nowhere-to-go
		// contract (and its own guard, which this must not duplicate the
		// meaning of).
		if m.prevProject == "" || m.projectByID(m.prevProject) == nil {
			m.setFlash("no previous project to switch back to")
			return m, m.flashCmd()
		}
		// Sequenced, not `return m, m.toggleLastProject()`: toggleLastProject
		// mutates m through a pointer receiver (via switchProject), and Go
		// does not order a plain operand against a call in the same return
		// statement (see activateSidebarRow's identical note in project.go).
		cmd := m.toggleLastProject()
		return m, cmd
	case "project.attention_queue":
		// An empty queue flashes rather than doing nothing, for the same
		// reason the SidebarToggle refusal above does: a key that no-ops
		// silently is indistinguishable from a broken one, and "nothing is
		// waiting" is the ordinary state for anyone whose agents never stop
		// for a permission prompt. The check lives here, not in
		// jumpToNextBlocked, which keeps its nil-means-nowhere-to-go contract.
		if len(m.blockedPanes()) == 0 {
			m.setFlash("no agent is waiting on you")
			return m, m.flashCmd()
		}
		// Sequenced for the same reason as ProjectToggle above:
		// jumpToNextBlocked mutates m through a pointer receiver.
		cmd := m.jumpToNextBlocked()
		return m, cmd
	case "client.take_control":
		cmd := m.takeControl()
		return m, cmd
	}

	// Everything from here to the late-tier lookup is skipped for a completed
	// sequence: these guards protect the plain-chord path, and a sequence has
	// already been resolved against the whole keymap. In particular the raw-key
	// seam below must not claim a sequence's final chord.

	// Sidebar focused: route keys to notification center
	if seqAction == "" && m.sidebarFocused && m.notifications.visible {
		// The list filter gets the key first: its Esc clears the filter, and
		// only an Esc with no filter unfocuses the sidebar. The centre is told
		// after every key, since "/" alone changes what its hints row shows.
		spent := m.filterKey(msg, (*Model).snapNotificationFilter)
		m.syncNotificationFilter()
		if spent {
			return m, nil
		}
		if m.listFilter.query != "" {
			switch key {
			case "D":
				// Dismiss-all reaches every card, including the ones the
				// filter is hiding. Not while the user is looking at a part.
				return m, nil
			case "d", "enter":
				// Nothing matched: there is no card on screen to act on.
				if m.notifications.SelectedEvent() == nil {
					return m, nil
				}
			}
		}
		return m.handleNotificationKey(key)
	}

	// Selection: Enter copies (tmux convention), Esc clears, Cmd+C for macOS
	if seqAction == "" && m.selection != nil && key == "esc" {
		m.selection = nil
		return m, nil
	}
	if seqAction == "" && m.selection != nil && (key == "enter" || key == "super+c") {
		text := m.paneSelectionText()
		m.selection = nil
		return m, copyTextCmd(text, "pane")
	}

	// Plugin-declared raw key passthrough (e.g., claude-code consumes shift+tab
	// for mode toggling). When the active pane's plugin lists the current key
	// in its RawKeys, send it straight to the PTY and skip every global
	// shortcut, selection guard, and pane-navigation binding below.
	if data := m.rawKeyFor(seqAction, key, msg); data != nil {
		m.selection = nil
		if tab := m.activeTabModel(); tab != nil {
			// guardedInputPane, not ActivePaneModel directly: within the typing
			// guard window (spec §8.1) the bytes below are headed at guardPaneID,
			// not whatever tab.ActivePaneModel() now returns, and the scroll
			// reset / blocked-answer must land on the pane that actually
			// receives them.
			if pane := m.guardedInputPane(tab.ActivePaneModel()); pane != nil {
				pane.ResetScroll()
				// A typed key is the answer a parked pane was waiting for;
				// approving a permission prompt fires no hook of its own.
				pane.answerBlockedByInput()
			}
		}
		return m, m.forwardInputBytes(data)
	}

	// Selection: Shift+Arrow / Ctrl+Shift+Arrow / Ctrl+Alt+Shift+Arrow.
	// Match only the specific arrow-based combos the selection handler
	// actually supports — a broader prefix match would swallow shift+tab
	// (Claude Code mode toggle), shift+enter, and similar app-specific
	// keys that must reach the PTY.
	if seqAction == "" && isSelectionExtendKey(key) {
		return m.handleSelectionKey(key)
	}

	// Late-tier actions. Everything here is reachable only once tryPluginRawKey
	// above has declined the key, so a plugin's raw_keys claim beats these —
	// that is the whole reason the registry carries a Tier.
	lateID, _ := m.keymap.MatchTier(keymap.TierLate, key)
	if seqAction != "" {
		// Early-tier sequences already ran and returned above, so anything
		// still carrying a seqAction here is late-tier by elimination.
		lateID = seqAction
	}
	switch lateID {
	case "app.quit":
		return m.requestQuit()

	case "tab.new":
		return m.handleNewTab()

	case "pane.close":
		return m.openClosePaneConfirm()

	case "pane.restart":
		return m.openRestartPaneConfirm()

	case "tab.close":
		return m.openCloseTabConfirm()

	case "pane.split_h":
		if tab := m.activeTabModel(); tab != nil && tab.FocusMode() {
			tab.ExitFocus()
		}
		// Sequenced: splitPane may set a flash on m.
		cmd := m.splitPane(SplitHorizontal)
		return m, cmd

	case "pane.split_v":
		if tab := m.activeTabModel(); tab != nil && tab.FocusMode() {
			tab.ExitFocus()
		}
		// Sequenced: splitPane may set a flash on m.
		cmd := m.splitPane(SplitVertical)
		return m, cmd

	case "tab.rename":
		return m.beginTabRename()

	case "pane.rename":
		return m.beginPaneRename()

	case "tab.cycle_color":
		cmd := m.cycleTabColor()
		return m, cmd

	case "app.redraw":
		// Recovery hatch for rendering artifacts: cell-diff drift (width
		// disagreements with the host terminal) accumulates until a full
		// repaint. See forceRedraw — shared with the command palette.
		return m.forceRedraw()

	case "pane.scroll_page_up":
		if tab := m.activeTabModel(); tab != nil {
			if pane := tab.ActivePaneModel(); pane != nil {
				lines := m.cfg.UI.PageScrollLines
				if lines <= 0 {
					lines = pane.vt.Height() / 2
				}
				pane.ScrollUp(lines)
			}
		}
		return m, nil

	case "pane.scroll_page_down":
		if tab := m.activeTabModel(); tab != nil {
			if pane := tab.ActivePaneModel(); pane != nil {
				lines := m.cfg.UI.PageScrollLines
				if lines <= 0 {
					lines = pane.vt.Height() / 2
				}
				pane.ScrollDown(lines)
			}
		}
		return m, nil

	case "pane.next":
		if tab := m.activeTabModel(); tab != nil && !tab.FocusMode() {
			tab.NextPane()
		}
		return m, nil

	case "pane.prev":
		if tab := m.activeTabModel(); tab != nil && !tab.FocusMode() {
			tab.PrevPane()
		}
		return m, nil

	case "pane.left":
		if tab := m.activeTabModel(); tab != nil {
			tab.NavigateDirection(DirLeft)
		}
		return m, nil

	case "pane.right":
		if tab := m.activeTabModel(); tab != nil {
			tab.NavigateDirection(DirRight)
		}
		return m, nil

	case "pane.up":
		if tab := m.activeTabModel(); tab != nil {
			tab.NavigateDirection(DirUp)
		}
		return m, nil

	case "pane.down":
		if tab := m.activeTabModel(); tab != nil {
			tab.NavigateDirection(DirDown)
		}
		return m, nil

	case "pane.paste":
		// Two more chords also paste; they are NOT registry actions and are
		// checked below, after this switch. See that block for why.
		return m, m.pasteClipboard()

	case "pane.focus_toggle":
		return m.toggleFocusForActiveTab()

	case "pane.notes_toggle":
		return m.toggleNotesMode()

	case "app.command_palette":
		return m.openCommandPalette()

	case "tab.next":
		// Sequenced, not inlined into the return: switchTabBy mutates m
		// through a pointer receiver, and Go does not order a plain operand
		// against a call in the same return statement — `return m, m.switchTabBy(1)`
		// may copy m before the mutation lands. Same reason the alt+digit case
		// below has always split it.
		cmd := m.switchTabBy(1)
		return m, cmd

	case "tab.prev":
		cmd := m.switchTabBy(-1)
		return m, cmd

	case "tab.move_left":
		cmd := m.moveActiveTab(-1)
		return m, cmd

	case "tab.move_right":
		cmd := m.moveActiveTab(1)
		return m, cmd

	case "tab.layout_even", "tab.layout_columns", "tab.layout_rows",
		"tab.layout_grid", "tab.layout_main", "tab.layout_spiral":
		// ok is always true: the case labels admit only ids in layoutPresets.
		kind, _ := layoutKindFor(lateID)
		cmd := m.arrangeTab(m.activeTabModel(), kind)
		return m, cmd

	case "project.group_toggle":
		cmd := m.toggleActiveProjectGroup()
		return m, cmd

	case "project.groups_collapse_all":
		cmd := m.toggleAllGroups()
		return m, cmd

	case "remote.reconnect_all":
		return m.reconnectAllRemotes()

	case "remote.pause_all":
		return m.toggleRemotesPaused()

	case "tab.switch_1", "tab.switch_2", "tab.switch_3", "tab.switch_4", "tab.switch_5",
		"tab.switch_6", "tab.switch_7", "tab.switch_8", "tab.switch_9":
		// The ID's last rune is the 1-based tab number; switchTab is 0-based.
		cmd := m.switchTab(int(lateID[len(lateID)-1] - '1'))
		return m, cmd

	case "system.shortcuts":
		return m.openShortcutsDialog()
	}

	// Multiple aliases for paste because Windows Terminal captures the
	// default Ctrl+V binding for its own paste action and never delivers
	// the key event to the TUI:
	//   - kb.Paste (ctrl+v): works on Linux/macOS native ttys; eaten by
	//                        Windows Terminal
	//   - ctrl+alt+v:        works on most Windows configs but is ambiguous
	//                        with AltGr on European keyboard layouts
	//   - f8:                guaranteed pass-through on every terminal,
	//                        no AltGr ambiguity (recommended on Windows)
	//
	// These are checked AFTER the tier lookup, not inside it, so every late
	// action keeps beating them — notably pane.restart, which preceded the
	// paste case in the pre-registry switch, so `restart_pane = "f8"` still
	// restarts. The cost is that a late action bound to f8 or ctrl+alt+v now
	// shadows the alias where the actions AFTER paste used not to; the build
	// reports that as a ConflictHardcoded, which is why both chords are in
	// keymap's hardcodedKeys table.
	if seqAction == "" && (key == "ctrl+alt+v" || key == "f8") {
		return m, m.pasteClipboard()
	}

	// A completed sequence that reached here resolved to an action with no
	// dispatch case (json.transform is the only one). Swallow it rather than
	// letting the final chord fall through to the reserved-key switch or the
	// pane — the user pressed a binding, not a key.
	if seqAction != "" {
		return m, nil
	}

	// Keys Quil reserves outright: they are never registry actions, so a
	// binding on one of them can never win. Also in keymap's hardcodedKeys.
	switch {
	case key == "ctrl+n":
		return m.openCreatePaneDialog()

	case key == "f1":
		return m.openAboutDialog()

	default:
		// Only process keys that produce PTY bytes.
		// Bare modifiers (shift, ctrl, alt, super) produce nil — ignore them.
		data := keyToBytes(msg)
		if data == nil {
			return m, nil
		}
		m.selection = nil
		if tab := m.activeTabModel(); tab != nil {
			// guardedInputPane: within the typing guard window (spec §8.1)
			// forwardInputBytes below redirects these bytes to guardPaneID, so
			// the scroll reset, the blocked-answer and ESC's interrupt must act
			// on THAT pane, not whatever tab.ActivePaneModel() now returns.
			if pane := m.guardedInputPane(tab.ActivePaneModel()); pane != nil {
				pane.ResetScroll()
				// Same trigger as the scroll reset above — the user acted on
				// this pane — and the answer a parked pane never otherwise
				// hears, since approving a prompt emits no hook.
				pane.answerBlockedByInput()
				// ESC is Claude's interrupt, and the one turn ending it
				// reports NO hook for — measured, not assumed. Without this
				// the pane goes on claiming work until SessionEnd. See
				// interruptWorkingPane for why a keystroke is sound here.
				if key == "esc" {
					m.interruptWorkingPane(pane.ID)
				}
			}
		}
		return m, m.forwardInputBytes(data)
	}
}

func (m Model) handleRenameKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Tab rename mutates the tab bar's width: each typed character grows
	// the active tab cell, shifting every neighbor to the right. Bubble Tea
	// v2's cell-diff renderer occasionally leaves stale glyphs where the
	// previous-shorter render ended, producing visible tab-label overlap
	// that only goes away on a window resize. Every tab-bar-width-changing
	// key returns tea.ClearScreen so the next frame is a full repaint —
	// the same pattern used elsewhere in the codebase ("width changes —
	// force full redraw"). The cost is one extra clear+repaint per keypress
	// during an explicit rename, which is imperceptible.
	switch key {
	case "enter":
		m.renaming = false
		name := strings.TrimSpace(m.renameInput)
		if name != "" {
			if tab := m.activeTabModel(); tab != nil {
				// The link can go down while the name is typed; the local
				// name would show a rename no daemon made.
				if m.destRefusal(tab.Dest) != "" {
					return m, tea.Batch(tea.ClearScreen, m.refuseDest(tab.Dest))
				}
				tab.Name = name
				return m, tea.Batch(tea.ClearScreen, m.updateTab(tab.ID, name, tab.Color))
			}
		}
		return m, tea.ClearScreen

	case "escape":
		m.renaming = false
		return m, tea.ClearScreen

	case "backspace":
		if len(m.renameInput) > 0 {
			m.renameInput = m.renameInput[:len(m.renameInput)-1]
		}
		return m, tea.ClearScreen

	default:
		changed := false
		if len(key) == 1 {
			m.renameInput += key
			changed = true
		} else if key == "space" {
			m.renameInput += " "
			changed = true
		}
		if changed {
			return m, tea.ClearScreen
		}
		return m, nil
	}
}

func (m Model) handlePaneRenameKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	switch key {
	case "enter":
		m.renamingPane = false
		name := strings.TrimSpace(m.paneRenameInput)
		if name != "" {
			if tab := m.activeTabModel(); tab != nil {
				if pane := tab.ActivePaneModel(); pane != nil {
					// See the tab rename: refused, not renamed locally.
					if m.destRefusal(tab.Dest) != "" {
						return m, m.refuseDest(tab.Dest)
					}
					pane.Name = name
					return m, m.updatePane(pane.ID, name)
				}
			}
		}
		return m, nil

	case "escape":
		m.renamingPane = false
		return m, nil

	case "backspace":
		if len(m.paneRenameInput) > 0 {
			m.paneRenameInput = m.paneRenameInput[:len(m.paneRenameInput)-1]
		}
		return m, nil

	default:
		if len(key) == 1 {
			m.paneRenameInput += key
		} else if key == "space" {
			m.paneRenameInput += " "
		}
		return m, nil
	}
}

// handlePaneOutput applies one chunk of PTY output to its pane and reports
// whether anything the user can currently see changed.
//
// The bool exists because output is ~65% of this model's View rebuilds and most
// of it belongs to panes on other tabs, which View() does not draw. Everything
// this function does to a pane — rawBuf, the VT write, contentGen — feeds a
// PaneModel whose View() is cached on renderKey() and which is not rendered at
// all while off-screen.
//
// INVARIANT: a branch added here that can move the screen MUST set changedView.
// Nothing else enforces it, and the failure mode is a stale frame rather than a
// crash. Five sites set it today (both ghost transitions, the restore settle,
// the first live frame, the CWD change) even though each renders only inside the
// pane — plus the visibility base in each of the two branches. The five fire
// once or twice per pane, so forcing a rebuild costs nothing, and they are
// exactly what a future tab-bar or sidebar indicator would read. Each is pinned
// by its own test; deleting any one flag fails exactly that test.
func (m *Model) handlePaneOutput(msg PaneOutputMsg) (tea.Cmd, bool) {
	// Overlay panes live outside the layout tree — check them first.
	for _, tab := range m.allTabs() {
		if tab.overlayPane != nil && tab.overlayPane.ID == msg.PaneID {
			if !tab.overlayPane.acceptOutputGeneration(msg.Generation) {
				return nil, false
			}
			// Same armed-reset consume as the layout-tree branch below. This
			// branch returns early, so without it an overlay pane's replay would
			// append onto content it was supposed to replace. Today's only
			// overlay (lazygit) has ghost_buffer = false and so never receives a
			// replay at all, leaving the flag armed and harmless — but the
			// asymmetry is what would bite a future overlay plugin that does.
			if msg.Ghost && tab.overlayPane.reattachReset {
				tab.overlayPane.reattachReset = false
				tab.overlayPane.resetForReattach()
			}
			tab.overlayPane.AppendOutput(msg.Data)
			// Settled the way the layout-tree branch below settles: AFTER the
			// append, and only once the pane really shows something. This used
			// to clear unconditionally on the FIRST byte — but lazygit's opening
			// frames set up the terminal and clear the screen well before they
			// paint, so the flag went down while the rectangle was still empty,
			// which is the state the indicator exists to cover.
			overlayChanged := m.paneIsVisible(msg.PaneID)
			if tab.overlayPane.restoreSettles() {
				tab.overlayPane.preparing = false
				tab.overlayPane.resuming = false
				tab.overlayPane.clearBootLabel()
				// Same treatment as the layout branch's settle below, for the
				// same reason: once per pane, and the state a future indicator
				// would draw. Returning bare visibility here would leave the
				// two branches inconsistent for no gain.
				overlayChanged = true
			}
			return nil, overlayChanged
		}
	}
	for _, tab := range m.allTabs() {
		if tab.Root == nil {
			continue
		}
		if leaf := tab.Root.FindLeaf(msg.PaneID); leaf != nil {
			if !leaf.Pane.acceptOutputGeneration(msg.Generation) {
				return nil, false
			}
			// Base: a pane the user is looking at always redraws. The branches
			// below raise this for state that is cheap to be conservative about.
			changedView := m.paneIsVisible(msg.PaneID)
			oldCWD := leaf.Pane.CWD
			// Reattach reset, applied on the daemon's FIRST replayed chunk rather
			// than predicted before the attach. Only a replay can double a pane's
			// scrollback, so only a replay needs the reset — and this is the one
			// place that knows a replay actually arrived. Doing it here needs no
			// agreement with the daemon about which plugins replay; see
			// armReattachReset.
			if msg.Ghost && leaf.Pane.reattachReset {
				leaf.Pane.reattachReset = false
				leaf.Pane.resetForReattach()
			}
			if msg.Ghost && m.cfg.GhostBuffer.Dimmed {
				if !leaf.Pane.ghost {
					log.Printf("pane %s: ghost=true (received %d bytes)", msg.PaneID, len(msg.Data))
					// The TRANSITION, not the assignment. `ghost` drives the
					// pane's dim styling, so flipping it moves the screen —
					// but the assignment below runs on every replayed chunk,
					// and marking that would coalesce nothing at all. Same
					// once-per-pane conservatism as the settle and CWD branches.
					changedView = true
				}
				leaf.Pane.ghost = true
			} else if !msg.Ghost {
				// Transitioning from replayed to live output. The replayed
				// content is KEPT, for every pane type.
				//
				// This used to reset the VT for claude-code specifically, on the
				// theory that replayed ANSI pollutes cursor state. The branch was
				// written in the same commit that introduced ghost_buffer — which
				// set claude-code to false — so nothing could ever satisfy it: a
				// pane with no ghost replay never sets Pane.ghost. It named the
				// one plugin that could not reach it, and sat unexercised until
				// the flag was flipped.
				//
				// It then destroyed exactly what the flag exists to restore.
				// ResetVT installs a fresh emulator, and the emulator's scrollback
				// is where the replayed history lives, so the pane came back with
				// its history and lost it on the first keystroke — the reset fires
				// on the live frame, and typing is what produces one.
				//
				// ghost_buffer = true already states that a pane's replayed
				// content is wanted; a type name in the TUI cannot know better
				// than the plugin's own setting. Cursor state needs no help here
				// either: the live frame that triggers this transition IS the
				// child painting, which is what fixes the cursor.
				if leaf.Pane.ghost {
					log.Printf("pane %s: ghost->live transition, preserving VT (type=%q)", msg.PaneID, leaf.Pane.Type)
					// Ghost->live drops the dim styling. Marked on the
					// transition only, for the reason above: `ghost = false`
					// below executes on every live chunk.
					changedView = true
				}
				leaf.Pane.ghost = false
			}
			appendStart := time.Now()
			leaf.Pane.AppendOutput(msg.Data)
			m.perfStats.recordPaneOutput(len(msg.Data), time.Since(appendStart))

			// Settle the restore state once the pane actually shows visible
			// content (checked AFTER AppendOutput so the VT reflects this
			// frame). A boot frame that only clears the screen leaves it blank
			// and keeps the indicator up; the frame that paints real content
			// clears it. Mirrors restoreSettled() used by the spinner tick.
			if leaf.Pane.restoreSettles() {
				leaf.Pane.resuming = false
				leaf.Pane.preparing = false
				leaf.Pane.clearBootLabel()
				// Renders only inside the pane today (see buildTopBorder), so
				// this is conservatism rather than necessity: it fires once per
				// pane and is what a tab-bar or sidebar pending indicator would
				// read if one is ever added.
				changedView = true
			}

			var cmds []tea.Cmd
			if !msg.Ghost && !leaf.Pane.liveOutputSeen {
				leaf.Pane.liveOutputSeen = true
				changedView = true
				// First live output: the child reflows right after the
				// daemon's resize kick lands. Repaint quickly to clean
				// boot-frame leftovers, and once more after the UI settles
				// (see paneSettleRepaintMsg).
				cmds = append(cmds,
					tea.Tick(300*time.Millisecond, func(time.Time) tea.Msg { return paneSettleRepaintMsg{} }),
					tea.Tick(2*time.Second, func(time.Time) tea.Msg { return paneSettleRepaintMsg{} }),
				)
			}
			if leaf.Pane.CWD != oldCWD && leaf.Pane.CWD != "" {
				// renderStatusBar draws a CWD outside the pane, but only for
				// tab.ActivePaneModel() of the ACTIVE tab — which paneIsVisible
				// already covers, so this flag is not what keeps that correct.
				// Conservative for the same reason as the settle above: rare,
				// cheap, and the obvious candidate for a future sidebar column.
				changedView = true
				cmds = append(cmds, m.updatePaneCWD(msg.PaneID, leaf.Pane.CWD))
			}
			if len(cmds) == 0 {
				return nil, changedView
			}
			return tea.Batch(cmds...), changedView
		}
	}
	// A pane a REPLACE detached is out of the tree but still live on the
	// daemon until the create settles, and may be put back: its output is kept
	// so a restored pane shows no gap. Not on screen, so nothing redraws.
	if held := m.heldReplacedPane(msg.PaneID); held != nil {
		if held.acceptOutputGeneration(msg.Generation) {
			held.AppendOutput(msg.Data)
		}
		return nil, false
	}
	// Unknown pane: nothing was touched, so nothing changed.
	return nil, false
}

// tabsContainID reports whether tabs (a project's REBUILT tab list) still
// holds id. applyTabMoveGuard needs this rather than trusting a non-nil
// fromTab: a tab this client just destroyed, moved to another project, or
// dissolved (its last pane moved out) is a tab THIS client took away from
// itself, not one it was "switched away from" by another client.
func tabsContainID(tabs []*TabModel, id string) bool {
	for _, t := range tabs {
		if t != nil && t.ID == id {
			return true
		}
	}
	return false
}

// tabInputPaneID returns the pane id actually receiving keyboard input for
// tab — the overlay's, while one is visible, matching ActivePaneModel's own
// rule, else the tree's active pane. applyTabMoveGuard needs this rather than
// the bare ActivePane field: a user typing into a lazygit overlay when a
// remote switch lands must get the overlay back, not the tree pane sitting
// behind it.
func tabInputPaneID(tab *TabModel) string {
	if tab.overlayVisible && tab.overlayPane != nil {
		return tab.overlayPane.ID
	}
	return tab.ActivePane
}

// applyTabMoveGuard decides, for the ACTIVE project, what active tab this
// broadcast should actually settle on — the daemon's own report, this
// client's pending request held in place instead (a stale echo), or the
// daemon's report adopted with the typing guard armed (spec §8.1) — and
// returns that tab id alongside the flash-expiry cmd when the guard armed
// (nil otherwise; the caller must batch a non-nil one, or the flash never
// clears itself).
//
// Called UNCONDITIONALLY for the active project on every broadcast, not only
// when the tab actually moved: a token must be retired on an ORDINARY echo
// too (fromTab.ID == newActiveTab already, because switchTab updates the
// client's own index synchronously before any broadcast can land) — leaving
// a matched token in place would let it silently satisfy some LATER,
// unrelated broadcast that happens to name the same tab id. The SAME reason
// is why the create-token case below must not spend itself on a broadcast
// that changes nothing (review round 2): applyTabMoveGuard now runs on every
// broadcast including the ordinary ones a pending create sits through (the
// git ticker, an OSC 7 CWD update, another client's unrelated action) before
// its own tab ever lands.
//
// "Not requested" is decided with the requestedTab TOKEN, never with a time
// window: a local switch followed quickly by an unrelated remote one must
// still be guarded, which a window alone cannot tell apart from the local
// switch's own delayed echo. The one exception is pendingSwitch.from within
// requestedSwitchStaleWindow (review round 2's pre-existing issue): a
// broadcast already in flight when switchTab ran still names the tab this
// client just left, and adopting it would jump the tab visibly back for the
// width of one round trip before the requester's own echo corrects it — so
// that report is rejected outright rather than merely un-guarded.
//
// existedBefore reports whether newActiveTab was already one of this
// client's tabs (any project) before this broadcast — the create-token's
// only use for it, since a create_tab request has no id to compare by
// equality ahead of time (the daemon mints one).
func (m *Model) applyTabMoveGuard(dest, projectID, newActiveTab string, fromTab *TabModel, tabs []*TabModel, existedBefore bool) (string, tea.Cmd) {
	key := requestedTabKey(dest, projectID)
	if req, ok := m.requestedTab[key]; ok {
		switch {
		case req.target == pendingTabCreateToken:
			if fromTab != nil && fromTab.ID == newActiveTab {
				// Nothing has changed yet: an ordinary broadcast landed
				// before the pending create's own tab. Keep waiting — the
				// token must not be spent on a broadcast that names the
				// tab we were ALREADY on.
				return newActiveTab, nil
			}
			// One-shot from here: spent against this active-tab change
			// either way, so a leftover token can never outlive the create
			// it was minted for and silently swallow some LATER remote
			// switch.
			delete(m.requestedTab, key)
			if !existedBefore {
				return newActiveTab, nil // the create's own tab landing
			}
			// Not the create landing — an unrelated change beat it there.
			// Fall through to the ordinary remote-switch handling below.
		case req.target == newActiveTab:
			// An exact match is this client's own switchTab landing, echo or
			// not — see the function comment for why this compare must run
			// unconditionally rather than only inside a "moved" branch.
			delete(m.requestedTab, key)
			return newActiveTab, nil
		case req.from != "" && req.from == newActiveTab && m.clock().Sub(req.at) < requestedSwitchStaleWindow:
			// This broadcast reports the tab we just switched AWAY FROM —
			// network-ordering leftover from before the request, not a
			// switch back to it (a genuine one arrives, if it happens at
			// all, only after this client's own confirmation, by which
			// point the token above is gone and this case cannot match).
			// Reject it outright: hold the tab this client is on, keep the
			// token, arm no guard.
			//
			// Only while that tab still exists. Another client can destroy
			// it inside the window, and holding a missing id resolves to
			// index 0 rather than to anything anyone chose: then the
			// daemon's tab is adopted, and the token has nothing left to
			// wait for.
			if fromTab != nil && tabsContainID(tabs, fromTab.ID) {
				return fromTab.ID, nil
			}
			delete(m.requestedTab, key)
		}
	}
	if fromTab == nil || fromTab.ID == newActiveTab {
		return newActiveTab, nil // nothing moved, or this project's very first broadcast
	}
	// A vanished source tab (this client's own Ctrl+W, Move to project, or a
	// dissolve/recovery that moved its last pane out) is not "switched away
	// from" by another client — it is this client's own local action taking
	// the tab away from under itself. Only arm when fromTab is still part of
	// the broadcast's tab list for this project.
	if !tabsContainID(tabs, fromTab.ID) {
		return newActiveTab, nil
	}
	m.remoteSwitchAt = m.clock()
	m.guardPaneID = tabInputPaneID(fromTab)
	m.remoteFocusUnacked = true
	m.setFlash("Tab switched by another client")
	return newActiveTab, m.flashCmd()
}

// limitedDaemonFlash explains [limited] once per attach. Toasts are NOT
// listed: the TUI raises them, not the daemon. Kept short on purpose:
// renderStatusBar drops the WHOLE right side (hints, markers, everything)
// when it overflows the bar width, so a flash has to stay short enough to
// fit beside the other markers and hints at 120 columns. The full
// explanation lives in docs/remote-windows.md.
const limitedDaemonFlash = "Limited daemon: no saved logins or windows"

// applyWorkspaceState rebuilds the TUI state from one daemon's broadcast.
// dest names the destination that broadcast arrived on (empty = the local
// daemon) and scopes the merge: a broadcast is the FULL state of ONE daemon,
// so it may only replace THAT daemon's projects. Returns:
//   - newPaneIDs: IDs of PaneModels created during this reconciliation (for
//     spinner setup in the caller).
//   - overlayResizeCmds: resize commands that must be batched by the caller
//     for overlay panes that just became visible on initial creation (fixing
//     the 80×24 boot size they would otherwise keep until a window resize).
func (m *Model) applyWorkspaceState(state WorkspaceStateMsg, dest string) ([]string, []tea.Cmd) {
	var newPaneIDs []string
	var overlayResizeCmds []tea.Cmd

	// Index existing tabs and panes for preservation. Both maps span EVERY
	// project, not just the ones this broadcast rebuilds: reuse is keyed by ID
	// alone, so a tab or pane the daemon moved between projects keeps its
	// layout tree / VT emulator / scrollback instead of being rebuilt at its
	// new home while the original lives on in the old one. The dispose sweep
	// below can also only visit what is indexed here.
	existingTabs := make(map[string]*TabModel)
	existingPanes := make(map[string]*PaneModel)
	for _, tab := range m.allTabs() {
		existingTabs[tab.ID] = tab
		if tab.Root != nil {
			for _, pane := range tab.Leaves() {
				existingPanes[pane.ID] = pane
			}
		}
		if tab.overlayPane != nil {
			existingPanes[tab.overlayPane.ID] = tab.overlayPane
		}
	}

	// Published BEFORE any pane is built. A restored workspace arrives as one
	// full state, so this is the moment its true total is known — sizing panes
	// as they are created instead would give the first pane the small-workspace
	// depth and the last the large-workspace one, and no pane's depth can be
	// revised afterwards (x/vt's SetScrollbackSize reslices rather than
	// reallocating, so trimming a live pane frees nothing).
	//
	// Summed ACROSS destinations, not taken from this broadcast alone. A
	// broadcast is one daemon's full state, so `len(state.Panes)` is that host's
	// pane count; the scrollback budget is a property of this CLIENT's process,
	// which holds every host's panes at once. Three hosts at 15 panes each is 45
	// emulators in one TUI, and publishing 15 would hand each pane three times
	// the depth the budget allows.
	m.setDestPaneCount(dest, len(state.Panes))

	// Multi-client sync (§4.2): this destination's size master and attached-
	// client count. Read the PREVIOUS master before overwriting it — becoming
	// master is a TRANSITION, not a state, and the resize kick at the end of
	// this function must fire once, on the broadcast that flips it, never on
	// every later broadcast that merely reconfirms it.
	//
	// Recorded BEFORE the rebuild, not after it: every syncPaneMeta below
	// copies isFollower(dest) onto its pane, and that flag decides which size
	// the pane's VT takes (targetVTSize). Recording it afterwards would size
	// every pane by the PREVIOUS broadcast's master — the first broadcast that
	// makes this client a follower would still size its VTs to its own boxes.
	var prevMaster string
	if m.sizeMaster != nil {
		prevMaster = m.sizeMaster[dest]
	}
	if m.sizeMaster == nil {
		m.sizeMaster = make(map[string]string)
	}
	m.sizeMaster[dest] = state.SizeMaster
	if m.clientCount == nil {
		m.clientCount = make(map[string]int)
	}
	m.clientCount[dest] = state.Clients
	if m.daemonLimited == nil {
		m.daemonLimited = make(map[string]bool)
	}
	m.daemonLimited[dest] = state.DaemonLimited
	if state.DaemonLimited && !m.limitedFlashed[dest] {
		if m.limitedFlashed == nil {
			m.limitedFlashed = make(map[string]bool)
		}
		m.limitedFlashed[dest] = true
		m.setFlash(limitedDaemonFlash)
		overlayResizeCmds = append(overlayResizeCmds, m.flashCmd())
	}

	paneMap := make(map[string]*PaneInfo)
	for i := range state.Panes {
		paneMap[state.Panes[i].ID] = &state.Panes[i]
	}

	// Index this dest's existing projects for reuse, so a project the daemon
	// still has keeps its identity (and its ProjectModel pointer) across the
	// rebuild. Projects from OTHER dests are preserved by mergeProjects below
	// — clearing all of them lets two daemons clobber each other on every tick.
	existingProjects := make(map[string]*ProjectModel, len(m.projects))
	for _, p := range m.projects {
		if p.Dest == dest {
			existingProjects[p.ID] = p
		}
	}

	// Which project is active is the CLIENT's state: a broadcast from one
	// daemon must never pull focus off another's project. state.ActiveProject
	// is adopted only when there is no active project yet — startup, before
	// any broadcast has been applied.
	activeID := ""
	if p := m.cur(); p != nil && !m.onlyOfflineProjects() {
		activeID = p.ID
	}
	if activeID == "" {
		activeID = state.ActiveProject
	}
	// A read-only viewer FOLLOWS the daemon: it shows the project and tab of
	// the daemon's active tab — the last switch any client made — and moves
	// when that changes, like a screen share. It cannot switch locally
	// (switchTab/switchProject refuse), so there is no local choice for this
	// to override. Never pulls focus off another daemon's project.
	follow := followedProject(state)
	viewer := m.destReadOnly(dest) && follow != ""
	if viewer {
		if m.followProject == nil {
			m.followProject = make(map[string]string)
		}
		m.followProject[dest] = follow
		if p := m.cur(); p == nil || p.Dest == dest || m.onlyOfflineProjects() {
			activeID = follow
		}
	}

	// Active-tab moves the DAEMON made, collected here and reported after the
	// merge below. Every path where the CLIENT changes the active tab reports
	// overlay truth (switchTab, jumpToPane, jumpToNextBlocked); this arm adopts
	// info.ActiveTab unconditionally, and at least four producers reach it —
	// MCP switch_tab, a new tab, a tab destroy, and a second client. Both drift
	// directions are the ones the feature exists to prevent: a tab left behind
	// keeps its overlay marked visible (exempt from the sweep forever), and a
	// tab entered while still stamped hidden is one sweep from having its
	// lazygit destroyed on screen.
	//
	// Deferred rather than built in the loop because overlayOnScreen answers for
	// the ACTIVE PROJECT, and which project that is only settles at
	// resolveActiveProjectIndex below.
	type activeTabMove struct{ from, target *TabModel }
	var tabMoves []activeTabMove

	infos := broadcastProjects(state, dest)
	rebuilt := make([]*ProjectModel, 0, len(infos))
	for _, info := range infos {
		proj, ok := existingProjects[info.ID]
		if !ok {
			proj = &ProjectModel{ID: info.ID, Dest: dest}
		}
		// The tab this project had active BEFORE the rebuild. Tabs are reused by
		// ID, so an unchanged active tab yields the same pointer and the
		// comparison below is a no-op — which is what keeps an ordinary
		// broadcast (the git ticker alone sends one every 5 s) off the wire.
		var fromTab *TabModel
		if ok && proj.activeTab >= 0 && proj.activeTab < len(proj.tabs) {
			fromTab = proj.tabs[proj.activeTab]
		}
		// The group in the one identity every group lookup uses
		// (rebuildGroupsView): a spelling a daemon did not canonicalise must
		// not name a second group, or slip past the join rule as one.
		proj.Name, proj.RootDir, proj.Bootstrap, proj.Group = info.Name, info.RootDir, info.Bootstrap, normalizeGroupName(info.Group)
		// The daemon answered, so whatever this row was standing in for is over.
		// This is the ONLY clear point, and it is here rather than in
		// finishReconnect because it also covers a host brought back through
		// adoptDest from the New Project dialog, which never passes through the
		// reconnect path at all.
		proj.Offline = nil
		tabs, projPaneIDs, projResizeCmds := m.rebuildTabs(info, state, existingTabs, existingPanes, paneMap, dest)
		proj.tabs = tabs
		// Typing guard (spec §8.1), scoped to the ACTIVE project only: a
		// background project's active tab moving under it is not something
		// anyone is typing into right now. Called even when nothing moved (an
		// ordinary echo, or an unrelated broadcast while a request is pending)
		// — see applyTabMoveGuard's own comment for why the requestedTab token
		// must be retired (or deliberately KEPT) on those paths too, not only
		// inside a "moved" branch. ok (the project already existed) is what
		// makes the token lookup meaningful; a brand new project has none.
		// effectiveActiveTab may differ from info.ActiveTab: a rejected stale
		// broadcast (pendingSwitch.from) holds the tab this client is on,
		// while that tab still exists, instead of adopting the daemon's report.
		effectiveActiveTab := info.ActiveTab
		// A viewer adopts info.ActiveTab as is: the typing guard protects
		// keys a viewer never sends.
		if info.ID == activeID && ok && !viewer {
			_, existedBefore := existingTabs[info.ActiveTab]
			var cmd tea.Cmd
			effectiveActiveTab, cmd = m.applyTabMoveGuard(dest, info.ID, info.ActiveTab, fromTab, proj.tabs, existedBefore)
			if cmd != nil {
				overlayResizeCmds = append(overlayResizeCmds, cmd)
			}
		}
		proj.activeTab = indexOfTab(proj.tabs, effectiveActiveTab)
		targetTab := tabAt(proj.tabs, proj.activeTab)
		if fromTab != targetTab {
			tabMoves = append(tabMoves, activeTabMove{from: fromTab, target: targetTab})
		}
		newPaneIDs = append(newPaneIDs, projPaneIDs...)
		overlayResizeCmds = append(overlayResizeCmds, projResizeCmds...)
		rebuilt = append(rebuilt, proj)
	}

	m.projects = mergeProjects(m.projects, rebuilt, dest)
	m.activeProject = resolveActiveProjectIndex(m.projects, activeID)
	// Both halves of the router's default just changed — the project list and
	// which of them is active — so push the answer immediately rather than at
	// the end of the function, where a later early return could skip it.
	m.syncActiveDest()

	// Now that the active project has settled, overlayOnScreen can answer for
	// the tabs the daemon moved between.
	for _, mv := range tabMoves {
		if cmd := m.overlayTruthTransitionCmd(mv.from, mv.target); cmd != nil {
			overlayResizeCmds = append(overlayResizeCmds, cmd)
		}
	}

	// Record what this destination holds, so a launch that cannot reach it can
	// still show these projects by name instead of dropping them. Placed after
	// the merge because that is where m.projects becomes authoritative for this
	// destination, and it self-skips when nothing changed.
	m.cacheRemoteProjects(dest)

	// The leading state.SizeMaster != "" guard matters on its own: without it,
	// an empty m.clientID (never set — every real Model gets one from
	// NewModel, but a bare Model literal in a test does not) would equal an
	// empty state.SizeMaster ("no master on dest"), and losing a master would
	// misread as this client becoming one.
	if state.SizeMaster != "" && state.SizeMaster == m.clientID && prevMaster != state.SizeMaster {
		// This client just became dest's size master. Every pane's last
		// resize on dest was sent by whoever was master before (or by nobody,
		// if there was none) — sizedOnce still reports "already sized" for
		// sizes THIS client never sent, so diffResizes' diff would suppress
		// the very sizes that just became authoritative.
		//
		// Clearing it is enough on its own, and calling resizeAllPanes() here
		// as well — an earlier version of this did — is wrong, not merely
		// redundant: diffResizes runs immediately after this function returns
		// (the WorkspaceStateMsg arm in Update) and is scoped to this SAME
		// dest, so with sizedOnce empty for it, every one of dest's panes
		// fails the "already sized" check and rides that ONE
		// sendDiffedResizes batch — exactly the same re-arm armReattachReset
		// performs after a reattach. resizeAllPanes walks EVERY destination,
		// so appending it here would also resize panes on other destinations
		// this broadcast never mentioned.
		m.clearSizedOnceForDest(dest)
	}

	// Dispose panes that did not survive reconciliation — both panes pruned
	// from surviving tabs and every pane of tabs the daemon dropped. Without
	// this, each removed pane leaks its VT emulator (drain goroutine +
	// scrollback grid) for the TUI session's lifetime. The sweep spans every
	// project for the same reason the index does: a pane this broadcast did
	// not mention is still live if some other dest's project holds it.
	surviving := make(map[string]bool)
	for _, tab := range m.allTabs() {
		if tab.Root != nil {
			for id := range tab.Root.PaneIDs() {
				surviving[id] = true
			}
		}
		if tab.overlayPane != nil {
			surviving[tab.overlayPane.ID] = true
		}
	}
	for id, pane := range existingPanes {
		if !surviving[id] {
			pane.Dispose()
		}
	}
	// sizedOnce is the other per-pane map keyed by an id that can stop
	// existing. It is one bool per pane so nothing here is urgent, but the
	// sweep that answers "is this pane still real?" is already built, and a
	// map with no disposal path is the kind of thing that gets explained
	// rather than fixed.
	//
	// Its keys are dest-scoped, so the survivor set has to be too — a plain
	// pane-id set would drop every entry on the first sweep and hand each pane
	// a fresh first-resize kick on every broadcast.
	survivingKeys := make(map[string]bool, len(surviving))
	for _, proj := range m.projects {
		for _, tab := range proj.tabs {
			if tab.Root != nil {
				for id := range tab.Root.PaneIDs() {
					survivingKeys[sizedKey(proj.Dest, id)] = true
				}
			}
			if tab.overlayPane != nil {
				survivingKeys[sizedKey(proj.Dest, tab.overlayPane.ID)] = true
			}
		}
	}
	for key := range m.sizedOnce {
		if !survivingKeys[key] {
			delete(m.sizedOnce, key)
		}
	}

	log.Printf("apply: active project = %d, active tab = %d", m.activeProject, m.activeTabIdx())

	// Reconcile notes mode after daemon state sync. The invariant is "the
	// bound pane is in the ACTIVE tab" — switchTab and switchProject both keep
	// it by exiting notes first — and a broadcast can break it:
	//   (a) If the bound pane no longer exists in any tab, tear down
	//       notes mode — the notes file is orphaned and the editor would
	//       otherwise keep writing to a dead pane ID.
	//   (a2) If the bound pane lives in a tab that is not the active one —
	//       it moved to another tab, or this client's active tab moved
	//       under the editor (MCP switch_tab) — tear down too. Re-syncing
	//       (b) there would force a BACKGROUND tab's ActivePane while the
	//       editor sat beside the active tab's pane, writing another pane's
	//       notes. The WorkspaceStateMsg arm runs resizeTabs after this, so
	//       no resize command is needed, as for (a).
	//   (b) If the bound pane still exists but the containing tab's
	//       ActivePane is now something else (e.g., a split created a new
	//       pane and the daemon promoted it), force ActivePane back to the
	//       bound pane so the focus-mode render shows the right pane next
	//       to the editor. Without this, the editor would silently sit
	//       next to an unrelated pane while still writing to the bound
	//       pane's notes file.
	log.Printf("apply: notes reconciliation start (mode=%v)", m.notesMode)
	if m.notesMode && m.notesEditor != nil {
		bound := m.notesEditor.PaneID()
		var boundTab *TabModel
		for _, tab := range m.allTabs() {
			if tab.Root != nil && tab.Root.PaneIDs()[bound] {
				boundTab = tab
				break
			}
		}
		if boundTab == nil {
			log.Printf("notes: bound pane %s pruned — exiting notes mode", bound)
			m.exitNotesModeInPlace()
		} else if boundTab != m.activeTabModel() {
			log.Printf("notes: bound pane %s left the active tab — exiting notes mode", bound)
			m.exitNotesModeInPlace()
		} else if boundTab.ActivePane != bound {
			log.Printf("notes: bound pane %s is no longer active (active=%s) — re-syncing", bound, boundTab.ActivePane)
			for _, p := range boundTab.Leaves() {
				p.Active = (p.ID == bound)
			}
			boundTab.ActivePane = bound
		}
	}
	log.Printf("apply: notes reconciliation done")

	return newPaneIDs, overlayResizeCmds
}

// rebuildTabs reconciles ONE project's tab list against the broadcast — the
// per-tab reuse-or-restore loop applyWorkspaceState used to run over every tab
// in the message, now scoped to info.TabIDs so a project can only ever rebuild
// its own tabs.
//
// The order is info.TabIDs' order: the project owns its tab order, and the tab
// bar renders the result verbatim. A TabID the broadcast does not describe is
// skipped rather than materialised as an empty tab.
//
// Returns the project's tabs, the pane IDs it created (the caller arms a
// spinner per ID) and the commands the caller must batch: overlay resizes and
// the layout writes this client owes (layoutsync.go).
func (m *Model) rebuildTabs(info ProjectInfo, state WorkspaceStateMsg, existingTabs map[string]*TabModel, existingPanes map[string]*PaneModel, paneMap map[string]*PaneInfo, dest string) ([]*TabModel, []string, []tea.Cmd) {
	var newPaneIDs []string
	var overlayResizeCmds []tea.Cmd

	tabByID := make(map[string]TabInfo, len(state.Tabs))
	for _, t := range state.Tabs {
		tabByID[t.ID] = t
	}

	out := make([]*TabModel, 0, len(info.TabIDs))
	for _, tabID := range info.TabIDs {
		tabInfo, ok := tabByID[tabID]
		if !ok {
			// The project claims a tab this broadcast does not describe.
			continue
		}
		// The tab's own project_id disagrees with the list that named it:
		// building it here would put ONE TabModel in two projects at once
		// (the tab bar would then render it twice and both copies would
		// fight over the same layout tree). The tab's own answer wins.
		if tabInfo.ProjectID != "" && tabInfo.ProjectID != info.ID {
			continue
		}
		// Reuse existing tab if possible (preserves layout tree).
		tab, exists := existingTabs[tabInfo.ID]
		restored := false
		if exists && tab.templateLayoutPending && len(tabInfo.Layout) > 0 {
			// Another client may have already saved the completed tree.
			tab = m.restoreTabLayout(tab, tabInfo, paneMap, existingPanes, dest)
			restored = true
		}
		if !exists {
			tab = NewTabModel(tabInfo.ID, tabInfo.Name)
			tab.layoutRev = tabInfo.LayoutRev

			// New tab that doesn't exist locally — try to restore layout from daemon.
			if len(tabInfo.Layout) > 0 {
				tab = m.restoreTabLayout(tab, tabInfo, paneMap, existingPanes, dest)
				tab.Dest = dest
				// All non-overlay panes in a restored tab are new.
				for _, pid := range tabInfo.Panes {
					if isOverlayPane(paneMap, pid) {
						continue
					}
					newPaneIDs = append(newPaneIDs, pid)
				}
				var shown bool
				var visCmd tea.Cmd
				newPaneIDs, shown, visCmd = m.reconcileOverlayPane(tab, tabInfo, paneMap, existingPanes, newPaneIDs)
				overlayResizeCmds = append(overlayResizeCmds, visCmd)
				if shown {
					overlayResizeCmds = append(overlayResizeCmds, m.overlayResizeCmd(tab))
				}
				out = append(out, tab)
				continue
			}
		}
		tab.Dest = dest
		tab.Name = tabInfo.Name
		tab.Color = tabInfo.Color
		if len(tabInfo.Layout) > 0 {
			tab.templateLayoutApplied = true
		}
		tab.templateLayoutPending = !tab.templateLayoutApplied && len(tabInfo.Layout) == 0 && tabInfo.TemplateLayout != ""

		// Build the set of panes the daemon says belong to this tab.
		// Overlay panes are excluded: they live outside the layout tree and
		// are reconciled separately below.
		daemonPaneSet := make(map[string]bool, len(tabInfo.Panes))
		for _, pid := range tabInfo.Panes {
			if isOverlayPane(paneMap, pid) {
				continue
			}
			daemonPaneSet[pid] = true
		}

		// Layout sync (layoutsync.go): adopt a newer stored tree, or settle
		// the previous broadcast's local placements. A template tab still
		// waiting for its panes has no tree worth either; it takes the
		// broadcast's revision as the base of the write that builds it.
		lp := layoutPass{oldTree: map[string]bool{}}
		switch {
		case tab.templateLayoutPending:
			tab.layoutRev = tabInfo.LayoutRev
		case exists && !restored:
			lp = m.syncTabLayout(tab, tabInfo, daemonPaneSet, paneMap, existingPanes, dest)
			newPaneIDs = append(newPaneIDs, lp.created...)
			// A pane the daemon already placed here after a move: the same
			// adoption (and the same bystander exception) the arrival loop
			// applies to a move it places itself.
			if tab != m.activeTabModel() {
				for _, id := range lp.moved {
					if leaf := tab.Root.FindLeaf(id); leaf != nil {
						adoptMovedPane(tab, leaf.Pane)
					}
				}
			}
		}

		// Prune panes the daemon removed.
		if tab.Root != nil {
			for id := range tab.Root.PaneIDs() {
				if !daemonPaneSet[id] {
					// A pane gone from THIS tab but still in the broadcast
					// MOVED to another tab. RemovePane hands ActivePane to
					// leaves[0] and leaves focus mode on, so a focused pane
					// moving out would leave the tab full-screening a pane
					// nobody chose. A DESTROYED pane is absent from paneMap
					// and keeps today's behaviour.
					if _, live := paneMap[id]; live && tab.FocusMode() && tab.ActivePane == id {
						tab.ExitFocus()
					}
					tab.RemovePane(id)
					// A close THIS client confirmed is its user's change to
					// store; any other prune waits for the requester's write.
					if m.takeCloseRequest(dest, id) {
						lp.send = true
					} else {
						tab.awaitGone(id)
					}
				}
			}
		}

		// Exit focus mode if the tree was reduced to a single pane or empty.
		if tab.FocusMode() && (tab.Root == nil || tab.Root.IsLeaf()) {
			tab.ExitFocus()
		}

		// Add panes the daemon has but the tree doesn't.
		treePaneIDs := make(map[string]bool)
		if tab.Root != nil {
			treePaneIDs = tab.Root.PaneIDs()
		}
		// Set when a moved pane arrived while this client held a reservation
		// in this tab, or when adoption just re-seated that reservation in a
		// new tree; the placeholder prune below then spares it for this pass
		// (see there).
		sparedReservation := lp.reseated
		for _, paneID := range tabInfo.Panes {
			// Overlay panes are reconciled separately — never insert into the tree.
			if isOverlayPane(paneMap, paneID) {
				continue
			}

			if treePaneIDs[paneID] {
				// Already in tree — just update metadata.
				if info, ok := paneMap[paneID]; ok {
					if leaf := tab.Root.FindLeaf(paneID); leaf != nil {
						wasPending := leaf.Pane.Pending
						syncPaneMeta(leaf.Pane, info, m.pluginWideCanvas(info.Type), m.pluginMinNativeCols(info.Type), m.pluginRestoresViaSession(info.Type), m.isFollower(dest))
						// A deferred pane that just lazy-spawned (Pending→running,
						// e.g. on tab switch): arm the restore indicator NOW so it
						// covers the real boot, and enroll it for spinner ticks.
						// Its boot clock starts here, not at the original restore.
						if wasPending && !info.Pending {
							leaf.Pane.resuming = true
							leaf.Pane.resumeStart = time.Now()
							newPaneIDs = append(newPaneIDs, paneID)
							log.Printf("apply: pane %s spawned (pending→resuming)", paneID)
						}
					}
				}
				continue
			}

			// The pane a worktree REPLACE detached is not new — it is live on
			// both sides and deliberately absent from the tree while the add
			// runs, held in worktreeReplaced so a failure can put it back.
			//
			// Without this it takes the branch below: existingPanes is built
			// from tab.Leaves(), which skips the nil-Pane leaf it used to
			// occupy, so a broadcast landing mid-checkout builds an EMPTY
			// PaneModel for a live pane, consumes the reserved leaf, and clears
			// worktreeCreates — after which both settling paths bail on
			// `worktreeCreates[tabID] == ""` and the held model is leaked for
			// the session. A `git worktree add` is seconds to minutes wide and
			// the git-fingerprint ticker alone broadcasts every 5 s, so the
			// window is not a corner case.
			if held := m.worktreeReplaced[tab.ID]; held != nil && held.ID == paneID {
				continue
			}

			// New pane — reuse model if it existed elsewhere, otherwise create.
			//
			// migrated: a hit here can only be a pane that sits in ANOTHER
			// tab's tree, i.e. one the daemon moved into this tab. A pane
			// already in THIS tree took the treePaneIDs branch above, overlay
			// panes never reach this loop, and the worktree-held pane was
			// skipped just before. Every client of this daemon holds every tab
			// of it, so every client sees the same reuse and places the pane
			// the same way.
			//
			// Except after ADOPTION: a pane this tab held that the adopted tree
			// lacks (lp.oldTree) also reuses its model, and it did not move —
			// it takes the ordinary arrival rule, and fills no reservation.
			pane, ok := existingPanes[paneID]
			migrated := ok && !lp.oldTree[paneID]
			fresh := !ok
			info := paneMap[paneID]

			// The pane an ORDINARY replace detached, still listed: unlike the
			// worktree one above it goes back now (takeOrdinaryHeld says why),
			// since nothing but a refusal would ever answer this create, and a
			// create lost on the way must not leave a live pane hidden. When
			// its leaf is gone it is placed below as an arrival, never as a
			// fresh model and never into a reservation.
			if held := m.replaceHeld[tab.ID]; !ok && held != nil && held.ID == paneID {
				var placed bool
				if pane, placed = m.takeOrdinaryHeld(tab); placed {
					if info != nil {
						syncPaneMeta(pane, info, m.pluginWideCanvas(info.Type), m.pluginMinNativeCols(info.Type), m.pluginRestoresViaSession(info.Type), m.isFollower(dest))
					}
					tab.ActivePane = pane.ID
					continue
				}
				ok, fresh = true, false
			}
			if !ok {
				pane = NewPaneModel(paneID, m.replayBufSize())
				pane.resumeStart = time.Now()
				switch {
				case info != nil && info.Pending:
					// Deferred pane (other tab, not spawned yet). Don't arm the
					// boot clock now — it spawns lazily on tab switch, where the
					// Pending→running transition arms resuming. The indicator
					// still shows while Pending (showRestoreIndicator) if visited.
					log.Printf("apply: new pane %s (pending/deferred)", paneID)
				case len(existingTabs) > 0:
					pane.preparing = true // new pane created while TUI is running
					log.Printf("apply: new pane %s (preparing)", paneID)
				case len(tabInfo.Layout) > 0:
					pane.resuming = true // restored pane with saved layout
					log.Printf("apply: new pane %s (resuming, has layout)", paneID)
				default:
					log.Printf("apply: new pane %s (fresh, no layout)", paneID)
				}
				newPaneIDs = append(newPaneIDs, paneID)
			}
			if info != nil {
				syncPaneMeta(pane, info, m.pluginWideCanvas(info.Type), m.pluginMinNativeCols(info.Type), m.pluginRestoresViaSession(info.Type), m.isFollower(dest))
			}

			// Try to fill a pending split placeholder first.
			//
			// Never with a MIGRATED pane. The placeholder is reserved for the
			// pane THIS client asked for — a split, a replace, a worktree
			// create — and a moved pane filling it would steal the tab's
			// ActivePane and leave the requested pane, which still arrives
			// later, with no leaf to land in; for a worktree create it would
			// also retire worktreeCreates and dispose worktreeReplaced. The
			// daemon cannot refuse a move into that tab — this client reserved
			// the leaf before its create_pane even reached it — so this guard
			// is the only protection. The moved pane is placed by the spiral
			// rule below, which skips placeholder leaves.
			if migrated && m.pendingSplit[tab.ID] != nil {
				sparedReservation = true
			}
			if m.pendingSplit != nil && fresh {
				if placeholder, ok := m.pendingSplit[tab.ID]; ok {
					placeholder.fill(pane)
					tab.invalidateLeaves()
					delete(m.pendingSplit, tab.ID)
					// The pane this client asked for: its user's split, so
					// this client — and only this one — stores the tree.
					lp.send = true
					// The pane LANDING is what retires a worktree create's
					// prune exemption — not the daemon saying it succeeded.
					// Dropping it on the success response instead would trust
					// the daemon's send ordering: a daemon that answers "ok"
					// and never creates a pane would have the exemption
					// retired, the next broadcast prune the placeholder, and
					// the node detach while pendingSplit still pointed at it.
					// The next pane created in that tab then lands on an
					// unreachable leaf — a live PTY with no visible pane.
					delete(m.worktreeCreates, tab.ID)
					// A pane really landing in the reserved leaf is what proves
					// a REPLACE went through, and it is the only proof that
					// arrives reliably: the daemon broadcasts state BEFORE it
					// answers the request, so this runs BEFORE
					// applyCreatePaneResp — which then bails on the
					// already-cleared worktreeCreates and never reaches its own
					// dispose. Leaving it to that handler leaked the model on
					// every SUCCESSFUL replace, and left a stale entry that a
					// later failure in the same tab would restore into the
					// layout as a pane the daemon destroyed long ago.
					if held := m.worktreeReplaced[tab.ID]; held != nil {
						held.Dispose()
						delete(m.worktreeReplaced, tab.ID)
					}
					// Focus the new pane (it replaced the previously active one)
					tab.ActivePane = pane.ID
					continue
				}
			}

			// Fallback: insert at root level.
			if tab.Root == nil {
				tab.Root = NewLeaf(pane)
				tab.invalidateLeaves()
			} else if leaves := tab.Leaves(); len(leaves) == 0 && migrated && m.pendingSplit[tab.ID] == tab.Root {
				// The bare root placeholder IS this client's reserved leaf (a
				// replace on a single-pane tab). Overwriting the root, as the
				// arm below does, would detach it while pendingSplit still
				// points at it, stranding the pane the replace is for — the
				// same leak the fill guard above prevents. Keep it and place
				// the moved pane beside it, as the spiral rule places a pane
				// beside a root leaf.
				tab.Root = &LayoutNode{
					Split: arrivalSplitDir(SplitHorizontal, m.paneAreaWidth(), m.height-chromeHeight),
					Ratio: 0.5,
					Left:  tab.Root,
					Right: NewLeaf(pane),
				}
				tab.invalidateLeaves()
			} else if len(leaves) == 0 {
				// The root is a bare placeholder, which PrunePlaceholders
				// cannot repair — it only inspects a split node's CHILDREN, so
				// a placeholder that IS the root is invisible to it. A replace
				// on a single-pane tab produces exactly that (leaf.Pane = nil
				// on the root leaf), and `tab.Leaves()[0]` below then panicked
				// with index out of range.
				//
				// Latent until now: the broadcast that consumed the reserved
				// leaf also refilled the root in the same pass, which masked
				// it. Skipping the held pane above removes that mask.
				tab.Root = NewLeaf(pane)
				tab.invalidateLeaves()
			} else if !migrated || !tab.placeArrivingPane(pane, m.paneAreaWidth(), m.height-chromeHeight) {
				// A moved pane spirals into the tab's last pane (see
				// placeArrivingPane); it cannot fail here, since this arm has
				// a pane leaf. Every other arrival — an MCP create, another
				// client's split, a layout-less tab on first attach — keeps
				// the historical top|bottom split of the first leaf.
				splitForNewPane(tab, leaves, pane)
			}
			// Adopt, EXCEPT when tab is THIS client's own active tab right now.
			// Every attached client reconciles the same broadcast, so without
			// this a client sitting in the TARGET tab — typing into some
			// unrelated pane there — would have adoptMovedPane steal both
			// ActivePane and focus mode out from under it, and its next
			// keystrokes would land on the pane that just arrived rather than
			// the one it was looking at. The MOVER never has the target active
			// (Enter never switches tabs — see tabpicker.go), so this only
			// ever skips for a bystander, and finalizeTabPanes still repairs
			// ActivePane/Active if it names a pane that no longer exists.
			if migrated && tab != m.activeTabModel() {
				adoptMovedPane(tab, pane)
			}
			// Placed by this client alone, for an arrival nobody here asked
			// for: the requester stores it (see layoutsync.go).
			tab.awaitPane(paneID)
		}

		if applyTemplateLayout(tab, tabInfo, paneMap) {
			// The template's first real tree, built from the broadcast's
			// revision (set above while the tab was pending).
			lp.send = true
		}

		// Clean up any unfilled placeholders (e.g., rapid double-splits).
		//
		// EXCEPT while a worktree create is in flight for this tab. For an
		// ordinary create the placeholder is unfilled for microseconds, so no
		// broadcast lands inside that window; a `git worktree add` holds it
		// for SECONDS, and spontaneous broadcasts land there routinely (a
		// child toggling mouse modes, a pane exiting, a git-fingerprint
		// change, another client). Pruning then detaches the node while
		// pendingSplit still points at it, so the pane that finally arrives is
		// assigned to an unreachable leaf and appears NOWHERE until a later
		// broadcast heals it through the root-insert fallback.
		//
		// The create's own response is what retires this placeholder — on
		// failure, or on timeout. Both delete the map entry, so the exemption
		// cannot outlive the request that armed it.
		// Pushed from the SAME read that decides the exemption, so the
		// placeholder and the message standing in it can never disagree about
		// whether a create is in flight.
		//
		// Also spared for ONE pass when a moved pane arrived while an ordinary
		// reservation was still open: the fill guard kept the moved pane out
		// of it, and pruning it now would strand the requested pane the same
		// way. That pane normally rides the very next broadcast; if it never
		// comes, the next pass prunes as it always did.
		tab.CreatingBranch = m.worktreeCreates[tab.ID]
		if tab.CreatingBranch == "" && !sparedReservation {
			if tab.Root != nil {
				tab.Root.PrunePlaceholders()
				tab.invalidateLeaves()
			}
			// A reservation whose placeholder that prune detached is over: its
			// pane is not coming into it. Left armed, it reports the tab busy
			// for the rest of the session (tabLayoutBusy), the next fresh
			// arrival fills a node no tree holds, and an adoption re-seats an
			// empty slot nobody is waiting for.
			if ph := m.pendingSplit[tab.ID]; ph != nil && !treeContains(tab.Root, ph) {
				delete(m.pendingSplit, tab.ID)
				tab.noteReservation("", 0, false)
			}
		}
		if tab.Root != nil {
			log.Printf("apply: tab %s panes reconciled (n=%d leaves)", tab.ID, len(tab.Leaves()))
		} else {
			log.Printf("apply: tab %s panes reconciled (root=nil)", tab.ID)
		}

		var shown bool
		var visCmd tea.Cmd
		newPaneIDs, shown, visCmd = m.reconcileOverlayPane(tab, tabInfo, paneMap, existingPanes, newPaneIDs)
		overlayResizeCmds = append(overlayResizeCmds, visCmd)
		if shown {
			overlayResizeCmds = append(overlayResizeCmds, m.overlayResizeCmd(tab))
		}

		m.finalizeTabPanes(tab)
		log.Printf("apply: tab %s finalized", tab.ID)

		// The daemon holds no usable tree for this tab (fresh, restored before
		// any client described it, or unparseable): describe it, once — a
		// dirty tab's write is already on its way.
		if !tab.templateLayoutPending && tab.Root != nil && !tab.layoutDirty &&
			tabInfo.LayoutRev == tab.layoutRev && storedLayout(tabInfo.Layout) == nil {
			lp.send = true
		}
		if lp.send {
			overlayResizeCmds = append(overlayResizeCmds, m.markLayoutChanged(dest, tab))
		}
		out = append(out, tab)
	}

	return out, newPaneIDs, overlayResizeCmds
}

// restoreTabLayout rebuilds a tab's layout tree from serialized daemon state.
// The tree it builds IS the stored revision, so the tab holds that revision,
// clean; panes the stored tree lacks are placed and awaited like any other
// arrival nobody here asked for (layoutsync.go).
func (m *Model) restoreTabLayout(tab *TabModel, tabInfo TabInfo, paneMap map[string]*PaneInfo, existingPanes map[string]*PaneModel, dest string) *TabModel {
	tab.templateLayoutApplied, tab.templateLayoutPending = true, false
	tab.layoutRev, tab.adoptNext = tabInfo.LayoutRev, false
	tab.layoutDirty, tab.layoutSent, tab.layoutResend = false, nil, false
	tab.clearAwaiting()
	log.Printf("restoreLayout: tab %s %q with %d panes", tab.ID, tabInfo.Name, len(tabInfo.Panes))
	tab.Name = tabInfo.Name
	tab.Color = tabInfo.Color

	// Build PaneModel objects for all panes in this tab. Overlay panes are
	// excluded — they never enter the tree and reconcileOverlayPane adopts
	// them from existingPanes; building one here would leak its VT drain
	// goroutine (never adopted, never disposed).
	paneModels := make(map[string]*PaneModel, len(tabInfo.Panes))
	for _, paneID := range tabInfo.Panes {
		if isOverlayPane(paneMap, paneID) {
			continue
		}
		pane, ok := existingPanes[paneID]
		if !ok {
			pane = NewPaneModel(paneID, m.replayBufSize())
			pane.resuming = true
			pane.resumeStart = time.Now()
		}
		if info, ok := paneMap[paneID]; ok {
			syncPaneMeta(pane, info, m.pluginWideCanvas(info.Type), m.pluginMinNativeCols(info.Type), m.pluginRestoresViaSession(info.Type), m.isFollower(dest))
		}
		paneModels[paneID] = pane
	}

	// Deserialize the layout tree.
	serialized, err := UnmarshalLayout(tabInfo.Layout)
	if err == nil && serialized != nil {
		tab.Root = DeserializeLayout(serialized, paneModels)
		if tab.Root != nil {
			tab.Root.PrunePlaceholders()
			// A stored tree that names none of the tab's panes prunes to a
			// lone placeholder: a root with no leaves. The daemon keeps a
			// tab's layout when its last pane dies and a fresh one replaces
			// it, so a TUI attaching later receives exactly that. Treat it
			// as no tree; the loop below rebuilds one from the panes.
			if len(tab.Root.PaneIDs()) == 0 {
				tab.Root = nil
			}
		}
		tab.invalidateLeaves()
	}

	// Add any panes not in the deserialized tree (e.g., created while TUI was away).
	// Overlay panes are never part of the tree — skip them here.
	treePaneIDs := make(map[string]bool)
	if tab.Root != nil {
		treePaneIDs = tab.Root.PaneIDs()
	}
	for _, paneID := range tabInfo.Panes {
		if isOverlayPane(paneMap, paneID) {
			continue
		}
		if treePaneIDs[paneID] {
			continue
		}
		pane := paneModels[paneID]
		if tab.Root == nil {
			tab.Root = NewLeaf(pane)
			tab.invalidateLeaves()
		} else {
			splitForNewPane(tab, tab.Leaves(), pane)
		}
		tab.awaitPane(paneID)
	}

	m.finalizeTabPanes(tab)
	return tab
}

// isOverlayPane reports whether the daemon broadcast marks pane id as an
// overlay (never part of the layout tree).
func isOverlayPane(paneMap map[string]*PaneInfo, id string) bool {
	info, ok := paneMap[id]
	return ok && info.Overlay
}

// reconcileOverlayPane adopts the overlay pane reported by the daemon into
// tab.overlayPane, or clears the slot when the daemon no longer reports one.
// The overlay is never part of the layout tree. Returns newPaneIDs extended
// with the overlay pane ID when a new PaneModel was created for it,
// overlayShown=true when the overlay just flipped from hidden to visible due
// to a pendingOverlayShow entry (the caller should issue an overlayResizeCmd
// so the daemon PTY gets the correct dimensions immediately on creation), and
// a visibility command the caller must batch whenever overlayVisible flips
// here — the daemon's hidden-overlay timer has no other way to learn it.
//
// Disposal ownership: this function never calls Dispose. Every pre-existing
// overlay PaneModel was indexed into existingPanes by the caller, so a pane
// dropped from the slot here is simply absent from the surviving set and the
// caller's post-reconciliation sweep disposes it exactly once.
func (m *Model) reconcileOverlayPane(
	tab *TabModel,
	tabInfo TabInfo,
	paneMap map[string]*PaneInfo,
	existingPanes map[string]*PaneModel,
	newPaneIDs []string,
) ([]string, bool, tea.Cmd) {
	// Find the overlay pane for this tab in the daemon broadcast, if any.
	var overlayInfo *PaneInfo
	for _, pid := range tabInfo.Panes {
		if isOverlayPane(paneMap, pid) {
			overlayInfo = paneMap[pid]
			break
		}
	}

	switch {
	case overlayInfo == nil:
		// Daemon has no overlay for this tab (exited or destroyed).
		// The dropped PaneModel is disposed by the caller's sweep.
		if tab.overlayPane != nil {
			// Captured before the slot is cleared: overlayVisibilityCmd reads
			// tab.overlayPane, which is nil immediately below.
			visCmd := m.overlayVisibilityCmd(tab, false)
			tab.overlayPane = nil
			tab.overlayVisible = false
			tab.overlayAskedCWD = ""
			return newPaneIDs, false, visCmd
		}
	case tab.overlayPane == nil || tab.overlayPane.ID != overlayInfo.ID:
		// New overlay arrived (or replaced an old one — the replaced
		// PaneModel is disposed by the caller's sweep).
		pane, ok := existingPanes[overlayInfo.ID]
		if !ok {
			pane = NewPaneModel(overlayInfo.ID, m.replayBufSize())
			// The boot indicator, for the same reason a tree pane gets one at
			// the `len(existingTabs) > 0` arm above: a full-tab overlay whose
			// tool has not painted yet is an empty rectangle, and lazygit
			// scanning a large repository or hunk computing a diff is seconds
			// of it with nothing on screen to say so.
			//
			// Gated on pendingOverlayShow, which is precisely "this client's
			// Alt+G/Alt+D just created this". An overlay adopted on a plain
			// REATTACH is a tool that has been running for hours — claiming it
			// is starting up would be a confidently wrong answer, and it is
			// hidden by default there anyway, so it renders nothing at all.
			if m.pendingOverlayShow[tab.ID] {
				pane.preparing = true
				pane.resumeStart = time.Now()
			}
			newPaneIDs = append(newPaneIDs, overlayInfo.ID)
		}
		syncPaneMeta(pane, overlayInfo, m.pluginWideCanvas(overlayInfo.Type), m.pluginMinNativeCols(overlayInfo.Type), m.pluginRestoresViaSession(overlayInfo.Type), m.isFollower(tab.Dest))
		tab.overlayPane = pane
		// The directory createOverlay asked for is attached only to the overlay it
		// asked for: this client's own create, of the same tool. One it did not
		// ask for (another client's, or one adopted on reattach) has only the
		// daemon's own CWD to match.
		tab.overlayAskedCWD = ""
		if m.pendingOverlayShow[tab.ID] {
			if ask := m.pendingOverlayAsk[tab.ID]; ask.plugin == overlayInfo.Type {
				tab.overlayAskedCWD = ask.cwd
			}
			delete(m.pendingOverlayAsk, tab.ID)
		}
		// Show the overlay immediately when this TUI's Alt+G triggered its
		// creation (pendingOverlayShow entry). On plain reattach, default hidden.
		if m.pendingOverlayShow[tab.ID] {
			delete(m.pendingOverlayShow, tab.ID)
			tab.overlayVisible = true
			// newly visible — caller must resize
			return newPaneIDs, true, m.overlayVisibilityCmd(tab, true)
		}
	default:
		// Same overlay pane — refresh metadata only.
		syncPaneMeta(tab.overlayPane, overlayInfo, m.pluginWideCanvas(overlayInfo.Type), m.pluginMinNativeCols(overlayInfo.Type), m.pluginRestoresViaSession(overlayInfo.Type), m.isFollower(tab.Dest))
	}

	return newPaneIDs, false, nil
}

// adoptMovedPane makes a pane that just moved into tab the tab's active pane,
// and leaves focus mode so the new split is what the tab shows instead of a
// different full-screen pane. finalizeTabPanes then sets the Active flags.
func adoptMovedPane(tab *TabModel, pane *PaneModel) {
	if tab.FocusMode() {
		tab.ExitFocus()
	}
	tab.ActivePane = pane.ID
	log.Printf("apply: pane %s moved in from another tab", pane.ID)
}

// finalizeTabPanes ensures the active pane is valid and focus flags are set.
func (m *Model) finalizeTabPanes(tab *TabModel) {
	if tab.Root == nil {
		return
	}
	leaves := tab.Leaves()
	if len(leaves) == 0 {
		return
	}
	found := false
	for _, p := range leaves {
		if p.ID == tab.ActivePane {
			found = true
			p.Active = true
		} else {
			p.Active = false
		}
	}
	if !found {
		tab.ActivePane = leaves[0].ID
		leaves[0].Active = true
	}
}

// replayBufSize returns the byte capacity for per-pane replay buffers,
// matching the daemon's ring buffer sizing.
func (m *Model) replayBufSize() int {
	size := m.cfg.GhostBuffer.MaxLines * 512
	if size <= 0 {
		size = 500 * 512
	}
	return size
}

func (m *Model) resizeTabs() {
	tabH := m.height - chromeHeight
	for _, tab := range m.allTabs() {
		// Canvas is independent of the notes squeeze (a compositor crop) but
		// NOT of the project sidebar — the sidebar is a real reservation of
		// screen estate, so from a wide-canvas pane's perspective toggling it
		// is indistinguishable from a real window resize.
		tab.SetCanvas(m.paneAreaWidth(), tabH)
		tab.SetChrome(m.projectSidebarWidth())
		tab.Resize(m.paneAreaWidth(), tabH)
	}
}

// applyPaneSizes records a daemon's pane_sizes frame on its panes and resizes
// every follower pane's VT to match, at once (spec §4.1, §5.1). Scoped to
// msg.dest: pane ids are only unique within one daemon. An entry older than
// the size a pane already holds is ignored (adoptDaemonSize). A pane that is
// not a follower records the size too, which keeps its sequence number
// current, but its VT keeps following its own box: the daemon sends this
// frame only to non-masters, so a non-follower receiving it is a client with
// no master to follow (or one the next broadcast is about to demote, and
// that broadcast resizes it). ResizeVT is a no-op on an unchanged size and
// bumps contentGen on a changed one, which is what marks the pane dirty for
// its render cache.
func (m *Model) applyPaneSizes(msg paneSizesMsg) {
	// The tab rides along for its canvas: targetVTSize falls back to
	// paneVTSize for a size of 0x0, and a wide-canvas pane needs the canvas
	// there to come out the same as the resize pass would make it.
	type located struct {
		pane *PaneModel
		tab  *TabModel
	}
	byID := make(map[string]located)
	for _, proj := range m.projects {
		if proj.Dest != msg.dest {
			continue
		}
		for _, tab := range proj.tabs {
			if tab.Root != nil {
				for _, p := range tab.Leaves() {
					byID[p.ID] = located{p, tab}
				}
			}
			if tab.overlayPane != nil {
				byID[tab.overlayPane.ID] = located{tab.overlayPane, tab}
			}
		}
	}
	for _, s := range msg.sizes {
		at, ok := byID[s.PaneID]
		if !ok {
			continue
		}
		p := at.pane
		if !p.adoptDaemonSize(int(s.Cols), int(s.Rows), s.SizeSeq) {
			continue
		}
		if p.follower {
			p.ResizeVT(p.targetVTSize(p.Width, p.Height, p.NativeW, at.tab.CanvasW, at.tab.CanvasH))
		}
	}
}

// isActivePane reports whether paneID is the pane the user is currently
// focused on (active pane of the active tab). Used by the notification
// dispatcher to suppress redundant idle events for the pane the user is
// already staring at.
func (m Model) isActivePane(paneID string) bool {
	if paneID == "" {
		return false
	}
	tab := m.activeTabModel()
	if tab == nil {
		return false
	}
	return tab.ActivePane == paneID
}

// switchTab sets the active tab locally and notifies the daemon so its
// active_tab stays in sync (prevents stale overwrites on broadcastState).
//
// It also reports both tabs' overlay visibility, because only the active tab
// renders: leaving a tab takes its overlay off screen without touching
// overlayVisible (which survives the switch by design), and entering one with
// the flag still set puts its overlay straight back on screen. Neither
// transition flips a flag, so without these two reports the daemon's copy is
// wrong for as long as the user stays away — and a "visible" overlay is exempt
// from the idle sweep forever.
// switchTabBy moves the active tab by delta, wrapping at both ends.
//
// Pointer receiver, matching switchTab: a value receiver would apply the
// index change to a local copy and discard it, which looks identical to
// "nothing happened" at the call site.
//
// Wrapping matches tmux's next-window/previous-window. A non-wrapping version
// makes the last tab a dead end for anyone driving purely from the keyboard.
func (m *Model) switchTabBy(delta int) tea.Cmd {
	tabs := len(m.curTabs())
	if tabs == 0 {
		return nil
	}
	idx := ((m.activeTabIdx()+delta)%tabs + tabs) % tabs
	return m.switchTab(idx)
}

// openShortcutsDialog jumps straight to F1 -> Shortcuts, which is otherwise
// reachable only by opening About and selecting a row. tmux binds prefix-? to
// the equivalent list, so the preset needs a direct entry point.
func (m Model) openShortcutsDialog() (tea.Model, tea.Cmd) {
	m.dialog = dialogShortcuts
	m.dialogCursor = 0
	// Reset on the way IN as well as on the way out. Esc zeroes these, but Esc
	// is not the only way the dialog closes, and any other exit left a stale
	// cursor and scroll for the next open. Latent while nothing drew the
	// cursor; visible the moment the row is marked.
	m.shortcutsCursor, m.shortcutsScroll = 0, 0
	return m, tea.ClearScreen
}

func (m *Model) switchTab(idx int) tea.Cmd {
	if idx < 0 || idx >= len(m.curTabs()) {
		return nil
	}
	// A viewer shows the tab the daemon has active (applyWorkspaceState).
	// Re-picking the tab already shown is not a switch, so it says nothing.
	if m.destReadOnly(m.curTabs()[idx].Dest) {
		if idx == m.activeTabIdx() {
			return nil
		}
		return m.refuseReadOnly()
	}
	// Switching tabs leaves the notes-bound pane behind. Flush and exit
	// notes mode BEFORE the active tab changes so exitNotesModeInPlace
	// reverts focus mode on the OLD tab.
	if m.notesMode && m.notesEditor != nil {
		m.exitNotesModeInPlace()
	}
	target := m.curTabs()[idx]
	from := m.activeTabModel()
	tabID, dest := target.ID, target.Dest
	m.setActiveTabIdx(idx)
	// The user picked this tab, even when it is the one a remote switch just
	// focused: the typing guard no longer describes where they are typing.
	m.retireTypingGuard()
	// Typing guard (spec §8.1): this client asked for tabID, so the broadcast
	// that lands it must not be mistaken for another client's switch. Recorded
	// against the CURRENT project — target and its project share one Dest, so
	// this is the same key applyWorkspaceState looks up. fromID lets a
	// broadcast still describing the PRE-switch state (in flight when this
	// ran) be recognised as stale rather than adopted as a switch back — see
	// requestedSwitchStaleWindow.
	if proj := m.cur(); proj != nil {
		fromID := ""
		if from != nil {
			fromID = from.ID
		}
		m.recordRequestedTab(dest, proj.ID, tabID, fromID)
	}
	cmds := []tea.Cmd{func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgSwitchTab, ipc.SwitchTabPayload{
			TabID: tabID,
		})
		m.sendForDest(dest, msg)
		return nil
	}}
	// Built AFTER setActiveTabIdx so both answers describe the new state, and
	// idempotent daemon-side in both directions (a repeat hide does not push
	// the deadline out; a show just re-stamps OverlayShownAt).
	if cmd := m.overlayTruthTransitionCmd(from, target); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if len(cmds) == 1 {
		return cmds[0]
	}
	return tea.Batch(cmds...)
}

// remoteSwitchGuardWindow is the typing guard's window (spec §8.1, table in
// global-constraints.md): key-originated input arriving this soon after a
// REMOTE active-tab change still goes to the pane the user was looking at
// before it, not the pane the switch made active.
const remoteSwitchGuardWindow = 250 * time.Millisecond

// requestedSwitchStaleWindow bounds how long a broadcast naming the tab a
// pending LOCAL switch moved AWAY FROM (pendingSwitch.from) is rejected as a
// stale echo of the pre-switch state, rather than adopted as a genuine switch
// back to it. review round 2: a broadcast already in flight when switchTab
// runs still names the OLD active tab; without this bound, that broadcast is
// indistinguishable from another client genuinely switching back, and the
// tab visibly jumped to the old one for the width of one round trip before
// the requester's own echo corrected it. Past the bound the local switch is
// assumed lost (never reached the daemon, or was overtaken) and a broadcast
// naming `from` is adopted normally, guard included.
const requestedSwitchStaleWindow = 2 * time.Second

// pendingTabCreateToken marks pendingSwitch.target while this client's own
// create_tab is in flight for that project. Unlike switchTab, sendCreateTab
// has no id to record ahead of time — the daemon mints the new tab's id — so
// there is nothing to compare the eventual broadcast's ActiveTab against by
// equality. The token can never collide with a real tab id (daemon-issued ids
// never carry a NUL byte), and applyTabMoveGuard treats it as a match for
// whatever tab the daemon makes active next.
const pendingTabCreateToken = "\x00pending-create"

// pendingSwitch is requestedTab's value — see that field's comment for the
// decisions it drives.
type pendingSwitch struct {
	// target is the tab id this client asked for (switchTab), or
	// pendingTabCreateToken when the daemon has not minted one yet
	// (sendCreateTab).
	target string
	// from is the tab this project was showing right before the request —
	// "" for a create, which never moves this client's own active tab ahead
	// of the daemon's answer, so there is no "pre-request state" a broadcast
	// could stale-echo. See requestedSwitchStaleWindow.
	from string
	// at is m.clock() when the request was recorded — requestedSwitchStaleWindow
	// is measured from here.
	at time.Time
}

// requestedTabKey identifies one project on one destination for
// Model.requestedTab. Dest alone is not unique (each daemon mints its own
// project ids independently) and a project id alone is not unique across
// daemons either — the same (Dest, ID) pairing projectgroups.go uses for
// exactly this reason.
func requestedTabKey(dest, projectID string) string {
	return dest + "\x00" + projectID
}

// recordRequestedTab notes that THIS client is the one asking for target to
// become the active tab of (dest, projectID), moving there FROM the tab this
// project was showing before (from — "" when not applicable, e.g. a create).
// Called by switchTab/switchTabBy with the tab they are switching TO and the
// tab they are leaving, and by sendCreateTab with pendingTabCreateToken and
// no from. See requestedTab's field comment.
func (m *Model) recordRequestedTab(dest, projectID, target, from string) {
	if m.requestedTab == nil {
		m.requestedTab = make(map[string]pendingSwitch)
	}
	m.requestedTab[requestedTabKey(dest, projectID)] = pendingSwitch{target: target, from: from, at: m.clock()}
}

// clock returns the typing guard's current time: m.now when the Model has
// one (every production Model, via NewModel), else the real wall clock. The
// fallback is what keeps the ~46 Model literals other tests build directly
// safe to pass through applyWorkspaceState — none of them care about this
// feature, and a nil-func-call panic on an unrelated broadcast would be a
// surprising way to learn they now do.
func (m Model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// eagerTabMarker is a single-width BMP glyph (deliberately not an emoji — wide
// glyphs drift conhost columns; see pane_widechar_test.go). Shown on any tab
// containing at least one eager-restore pane.
const eagerTabMarker = "●"

// tabHasEagerPane reports whether any pane in the tab at idx has Eager set.
func (m Model) tabHasEagerPane(idx int) bool {
	tabs := m.curTabs()
	if idx < 0 || idx >= len(tabs) || tabs[idx].Root == nil {
		return false
	}
	for _, p := range tabs[idx].Leaves() {
		if p != nil && p.Eager {
			return true
		}
	}
	return false
}

// tabLabel returns the label text rendered inside a tab cell at index idx.
// The active tab is prefixed with "* " so it's visible at a glance even when
// colored tabs override the bold-active styling. `renderTabBar` and
// `hitTestTab` MUST go through this helper so click coordinates stay aligned
// with the rendered widths.
func (m Model) tabLabel(idx int) string {
	if m.renaming && idx == m.activeTabIdx() {
		return "* " + m.renameInput + "▎"
	}
	// Sanitized HERE, not at either call site. The name reaches us in a
	// workspace_state broadcast, so under --remote it is authored by a machine
	// the user may not control: control characters have zero WIDTH but are not
	// zero-length, so fitTabBar's ansi.Truncate carries them through the cut and
	// into the terminal. The sidebar has always cleaned the same string
	// (sidebar.go, sidebarTabHeading); the bar did not.
	//
	// tabLabel is the one place both the painter and the click/drag geometry
	// read (renderTabBar and tabSpans both call it), so cleaning it here keeps
	// the measured width and the painted width identical. Cleaning it in only
	// one of them would land a click on the wrong tab.
	name := fmt.Sprintf("%d:%s", idx+1, sanitizeRemoteText(m.curTabs()[idx].Name))
	if m.tabHasEagerPane(idx) {
		name = eagerTabMarker + name
	}
	// Outside tabStyle's precedence on purpose. The colour can carry only one
	// fact, and blocked outranks pinned there — so on a tab that is both, the
	// glyph is the only thing left to say the pin exists. glyphPinned rather
	// than a marker of its own: the sidebar already spends ◆ on this, and a
	// second symbol for one state is the vocabulary confusion this change is
	// removing. One cell, like eagerTabMarker, and prefixed the same way so the
	// two read as one row of marks rather than two conventions.
	if m.tabPinnedAttention(idx) {
		name = glyphPinned + name
	}
	// Glyph only, with no tabStyle branch to match — the deliberate omission
	// TestTabStyle_DeletionMarkDoesNotRecolourTheTab exists to protect. The
	// colour ranks by urgency (blocked > pinned > unseen), and a pane the user
	// has already decided to throw away is the least urgent thing in the
	// workspace; giving it a colour would put it in competition with three
	// states that all want the user to act. Same treatment as eagerTabMarker,
	// which is also a fact about a pane rather than a demand.
	if m.tabMarkedForDeletion(idx) {
		name = glyphDeletion + name
	}
	if m.tabHasWorkingPane(idx) {
		name = workingGlyph(m.workSpinnerFrame) + " " + name
	}
	if idx == m.activeTabIdx() {
		return "* " + name
	}
	return name
}

// tabStyle returns the lipgloss style for the tab at idx. Precedence: amber
// blocked mark (a pane parked on the user) > purple pinned mark (a pane the
// user marked by hand from the context menu) > green unseen mark (background
// tab with an unfocused finished pane) > custom tab color > active/inactive
// default. Shared by renderTabBar and hitTestTab so rendered widths and click
// hit-testing never diverge.
//
// Pinned and unseen used to SHARE the green, which made the mark the user set
// indistinguishable from the one the agent caused — and only one of the two
// ever clears itself. The ◆ prefix tabLabel adds is independent of this
// precedence, so a tab that is both blocked and pinned still says so.
func (m Model) tabStyle(idx int) lipgloss.Style {
	tab := m.curTabs()[idx]
	active := idx == m.activeTabIdx()
	// Blocked first: a parked agent is a question waiting on the user, and it
	// includes the ACTIVE tab because the pane may be in an unfocused split.
	// Amber replaces the background outright, which is the ONE thing active and
	// inactive differ by — so the active tab needs its own variant, or two
	// parked tabs (the case this exists for) leave the bar unable to say which
	// one you are on. Same width by construction; see blockedActiveTabStyle.
	if m.tabBlocked(idx) {
		if active {
			return blockedActiveTabStyle
		}
		return blockedTabStyle
	}
	// Pinned before unseen, and in its own colour rather than sharing green.
	// tabUnseen self-excludes the active tab; tabPinnedAttention deliberately
	// does not (a pin colors the active tab's label unless the pinned pane is
	// the one in focus).
	if m.tabPinnedAttention(idx) {
		if active {
			return pinnedActiveTabStyle
		}
		return pinnedTabStyle
	}
	if m.tabUnseen(idx) {
		return unseenTabStyle
	}
	if tab.Color != "" {
		c := lipgloss.Color(tab.Color)
		if active {
			return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("230")).Background(c).Padding(0, 1)
		}
		return lipgloss.NewStyle().Foreground(lipgloss.Color("255")).Background(c).Padding(0, 1)
	}
	if active {
		return activeTabStyle
	}
	return inactiveTabStyle
}

// fitTabBar clamps an assembled tab bar to at most barW CELLS, so the bar is
// always exactly one painted line.
//
// lipgloss's .Width() WRAPS an over-wide line onto a new one rather than
// truncating it — the same behaviour that forced the sidebar's rows onto cell
// measurement (see truncateCells). A wrapped tab bar is the worse version of
// that bug: row 0 becomes two lines, so the WHOLE frame shifts down one row
// while sidebarRowAt, the pane rects and every hit test still compute against
// the unshifted layout, and the status bar is pushed off the bottom. Every
// click in the UI lands one row out.
//
// The overflow path can produce it: tabBarLayout (reorder.go) always includes
// ONE tab unconditionally, before any budget check — the active tab in auto
// mode, or the first visible tab (tabScrollFirst, clamped) in manual mode —
// so a single label wider than the whole bar survives either way. That was
// reachable when the bar spanned m.width and is projectSidebarWidth() columns
// more reachable now that it spends paneAreaWidth() — a tab named after a
// long branch or directory reaches it.
//
// ansi.Truncate measures CELLS and drops a straddling wide glyph whole rather
// than emitting half of one; the reset closes any SGR the cut left open, so
// the spaces .Width() pads with cannot inherit a tab's background colour.
// An in-budget bar is returned byte-for-byte untouched.
//
// hitTestTab needs no mirror of this: truncation only ever removes the TAIL,
// and the loop that fills the bar admits a second tab only while the running
// total stays inside barW — so an over-wide unconditional tab still owns
// every column the hit test can be asked about, in EITHER mode. Manual mode
// adds one wrinkle rather than an exception: when tabScrollFirst > 0 the left
// marker precedes that tab and owns its own few columns first (tabBarLayout
// reserves its width in span.start), so hitTestTab still answers -1 there —
// truncation can only ever shorten the over-wide tab's OWN tail, never the
// marker in front of it.
func fitTabBar(bar string, barW int) string {
	if barW <= 0 || lipgloss.Width(bar) <= barW {
		return bar
	}
	return ansi.Truncate(bar, barW, "") + "\x1b[0m"
}

// renderTabBar renders the tab strip that sits directly above the panes.
//
// It is sized to paneAreaWidth(), NOT the terminal: View() joins it into the
// pane COLUMN (above tabContent, right of the project sidebar), so its first
// painted cell is screen column projectSidebarWidth() and it has exactly the
// panes' width to spend. Sizing it to m.width instead made the bar overhang
// the sidebar by that many columns.
//
// The layout itself — labels, styles, the overflow rule, the separators, the
// manual scroll window — lives in tabBarLayout (reorder.go), which hitTestTab
// and the reorder drag also read via tabSpans. This function reads
// tabBarLayout directly (not the tabSpans wrapper) because it is the one
// caller that also needs the hidden-left/hidden-right counts, and reading
// them off the SAME call it joins is what keeps the markers honest by
// construction — a tab tabBarLayout left out is a tab that did not fit, on
// whichever side it fell off.
func (m Model) renderTabBar() string {
	barW := m.paneAreaWidth()
	spans, hiddenLeft, hiddenRight := m.tabBarLayout()
	if len(spans) == 0 {
		return lipgloss.NewStyle().Width(barW).Render("")
	}
	indicatorStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("244"))

	var bar strings.Builder
	// The left marker is painted FIRST and occupies the columns before the
	// first tab — tabBarLayout already reserved its width in span.start, so
	// painting anything else here first would desync the painted column from
	// the geometry hitTestTab and the drag read.
	if hiddenLeft > 0 {
		bar.WriteString(indicatorStyle.Render(leftTabMarker(hiddenLeft)))
	}
	for i, s := range spans {
		if i > 0 {
			bar.WriteString(" ")
		}
		bar.WriteString(s.text)
	}
	if hiddenRight > 0 {
		bar.WriteString(indicatorStyle.Render(rightTabMarker(hiddenRight)))
	}

	return lipgloss.NewStyle().Width(barW).Render(fitTabBar(bar.String(), barW))
}

// hitTestTab returns the tab index at screen X coordinate, or -1 if none.
// Reads tabSpans (reorder.go), which mirrors renderTabBar()'s width/overflow
// logic exactly and is the same geometry the reorder drag uses.
//
// x arrives SCREEN-absolute, and the bar's first cell is screen column
// projectSidebarWidth() (View() joins it into the pane column, right of the
// project sidebar) — so the offset comes off first and everything below runs
// in bar-local columns against the same paneAreaWidth() budget renderTabBar
// spends. Columns inside the sidebar answer -1: the sidebar swallows them
// before Update ever reaches the tab-bar branch, and answering with a tab
// would make a click on the PROJECTS heading switch tabs.
func (m *Model) hitTestTab(x int) int {
	x -= m.projectSidebarWidth()
	if x < 0 {
		return -1
	}
	if s, ok := m.tabSpanAt(x); ok {
		return s.index
	}
	return -1
}

func (m Model) renderTOMLEditorFullScreen() string {
	e := m.tomlEditor
	e.ViewWidth = m.width
	e.ViewHeight = m.height - 2 // title bar + status bar

	var b strings.Builder

	// Title bar (raw ANSI — background color 236). Read-only buffers (log
	// viewer, history entry) are for viewing, not editing — label them so and
	// never show the dirty marker.
	title := "Edit: "
	if e.ReadOnly {
		title = "View: "
	}
	if idx := strings.LastIndex(e.FilePath, "/"); idx >= 0 {
		title += e.FilePath[idx+1:]
	} else if idx := strings.LastIndex(e.FilePath, "\\"); idx >= 0 {
		title += e.FilePath[idx+1:]
	} else {
		title += e.FilePath
	}
	if e.Dirty && !e.ReadOnly {
		title += " *"
	}
	// Pad title to full width
	for len(title) < m.width {
		title += " "
	}
	b.WriteString("\x1b[48;5;236m\x1b[38;5;250m " + title + "\x1b[0m\n")

	// Editor content
	b.WriteString(e.Render())

	// Status bar — context-sensitive hints. Read-only buffers omit the
	// mutating affordances (save, paste, cut); copy still works on a selection.
	var status string
	switch {
	case e.SaveErr != "":
		status = fmt.Sprintf(" \x1b[31mError: %s\x1b[0m\x1b[48;5;236m\x1b[38;5;250m    Ln %d, Col %d", e.SaveErr, e.CursorRow+1, e.CursorCol+1)
	case m.flashText != "" && m.clock().Before(m.flashUntil):
		// The main status bar, which shows flashes, is not drawn while this
		// screen is up, so a copy made here ("Copied 3 lines", or why it
		// failed) would otherwise say nothing. The flash takes the hint's
		// place until it expires.
		pos := fmt.Sprintf("    Ln %d, Col %d", e.CursorRow+1, e.CursorCol+1)
		flash := truncateToWidth(m.flashText, max(m.width-len(pos)-1, 1))
		if m.flashErr {
			flash = "\x1b[31m" + flash + "\x1b[0m\x1b[48;5;236m\x1b[38;5;250m"
		}
		status = " " + flash + pos
	case e.Sel != nil && !e.Sel.IsEmpty():
		if e.ReadOnly {
			status = fmt.Sprintf(" Enter copy  Esc clear    Ln %d, Col %d", e.CursorRow+1, e.CursorCol+1)
		} else {
			status = fmt.Sprintf(" Enter copy  Ctrl+X cut  Esc clear    Ln %d, Col %d", e.CursorRow+1, e.CursorCol+1)
		}
	case e.ReadOnly:
		// Selection and copy already worked here, but nothing said so — the
		// hint listed only "Esc close", so a user who opened a history entry to
		// copy it had no way to discover Ctrl+A or drag-select.
		status = fmt.Sprintf(" Ctrl+A select all  drag/shift+arrows select  Esc close    Ln %d, Col %d", e.CursorRow+1, e.CursorCol+1)
	default:
		status = fmt.Sprintf(" Ctrl+S save  Ctrl+V paste  Esc close    Ln %d, Col %d", e.CursorRow+1, e.CursorCol+1)
	}
	for len(status) < m.width {
		status += " "
	}
	b.WriteString("\x1b[48;5;236m\x1b[38;5;250m" + status + "\x1b[0m")

	return b.String()
}

// joinBadge puts badge in front of the badges in rest, as renderStatusBar
// prepends them to its right side.
func joinBadge(badge, rest string) string {
	if rest == "" {
		return badge
	}
	return badge + " " + rest
}

// flashMinCells is the width a flash keeps beside the badges when the status
// bar overflows (or the whole flash, when it is shorter).
const flashMinCells = 24

// fitFlash is the status bar's right side when a flash does not fit beside the
// hints: the flash, then the [remote host] badge (remoteHost "" = none), then
// the fixed badges, in avail cells.
//
// The badges stay and the FLASH is cut: a bar without [dev] or [remote …]
// reads exactly like one on the production daemon or this laptop, which is
// what makes a wrong-host action silent (dev-environment.md rule 7). But the
// flash keeps flashMinCells, or a long host name would leave nothing of it;
// the host is shortened first, and the short fixed badges never are.
func fitFlash(flash, remoteHost, fixedBadges string, avail int) string {
	badgesW := lipgloss.Width(fixedBadges)
	if fixedBadges != "" {
		badgesW++ // the space before them
	}
	remote := ""
	if remoteHost != "" {
		const frame = len("[remote ") + len("]") + 1 // and the space after the flash
		hostRoom := avail - min(lipgloss.Width(flash), flashMinCells) - badgesW - frame
		remote = "[remote " + truncateToWidth(remoteHost, max(hostRoom, 1)) + "]"
	}
	badges := joinBadge(remote, fixedBadges)
	if remote == "" {
		badges = fixedBadges
	}
	if badges == "" {
		return truncateToWidth(flash, avail)
	}
	room := avail - lipgloss.Width(badges) - 1
	if room <= 0 {
		return truncateToWidth(badges, avail)
	}
	return truncateToWidth(flash, room) + " " + badges
}

func (m Model) renderStatusBar() string {
	// Left side: pane info
	left := "quil"
	if m.renamingPane {
		left = "Rename pane: " + m.paneRenameInput + "▎"
	} else if tab := m.activeTabModel(); tab != nil {
		paneCount := 0
		if tab.Root != nil {
			paneCount = len(tab.Leaves())
		}
		paneInfo := fmt.Sprintf("tab %d/%d  panes:%d", m.activeTabIdx()+1, len(m.curTabs()), paneCount)

		if pane := tab.ActivePaneModel(); pane != nil {
			displayPath := pane.CWD
			if displayPath == "" {
				displayPath = pane.Name
			}
			if displayPath == "" {
				if len(pane.ID) > 8 {
					displayPath = pane.ID[:8]
				} else {
					displayPath = pane.ID
				}
			}
			left = fmt.Sprintf("%s  %s", displayPath, paneInfo)
			if seg := modelStatusSegment(pane.Model, pane.ContextTokens); seg != "" {
				left = fmt.Sprintf("%s  %s  %s", displayPath, seg, paneInfo)
			}
			if tab.FocusMode() {
				left = "[focus] " + left
			}
			if m.notesMode && m.notesEditor != nil {
				var marker string
				if m.notesPaneFocused {
					marker = "[notes pane]"
				} else if m.notesEditor.Dirty() {
					marker = "[notes*]"
				} else {
					marker = "[notes]"
				}
				left = marker + " " + left
			}
			if pane.scrollBack > 0 {
				left += fmt.Sprintf("  ↑%d", pane.scrollBack)
			}
		} else {
			left = paneInfo
		}
	}

	// Pending prefix, or the message from the last dropped sequence. Leftmost
	// because it is transient and outranks everything beside it: an armed
	// machine that shows nothing is indistinguishable from a frozen TUI, and a
	// sequence that silently did nothing is the support ticket this prevents.
	if len(m.pendingSeq) > 0 {
		left = keymap.Sequence(m.pendingSeq).String() + "… " + left
	} else if m.seqFlash != "" {
		left = m.seqFlash + " " + left
	}

	// Right side: keybinding hints + version
	right := "^T tab | ^N pane | ^W close | F1 help | ^Q quit | v" + m.version
	if m.lastResourceResp != nil {
		total := m.lastResourceResp.Total + m.tuiLocalMemTotal()
		right = "mem " + memreport.HumanBytes(total) + " | " + right
	}
	// Suppressed in remote mode: the announcement describes the REMOTE
	// daemon's staging dir, but every apply path reads the LOCAL
	// config.UpdateDir(). Offering "↑ v1.43.0 [ready]" here would either fail
	// ("staged files missing") or, worse, silently install whatever different
	// version this machine happens to have staged. Showing nothing is better
	// than showing a control wired to the wrong host. activeUpdateInfo (not a
	// single last-broadcast field) is the other half: a mixed session would
	// otherwise pass this gate with a LOCAL project active and then render the
	// REMOTE daemon's version.
	// remoteModeFor(activeDest()) as well as RemoteMode(): the session-wide flag
	// misses a MIXED session, where the TUI is local but the project on screen
	// belongs to another host — and there this rendered "↑ v1.2.3 ready" for a
	// release staged on that host, beside an About row that (correctly) says
	// updates apply locally. Neither is the machine the segment implies.
	if !m.RemoteMode() && !m.remoteModeFor(m.activeDest()) {
		if seg := updateStatusSegment(m.activeUpdateInfo(), m.version); seg != "" {
			right = seg + " | " + right
		}
	}
	// fixedBadges collects the short badges that say HOW this client acts
	// ([read-only], [limited], [dev]) in the order they render, and
	// remoteHost the host of the [remote …] badge that says WHERE. Both
	// survive a flash that crowds out the rest of the right side; see
	// fitFlash.
	var fixedBadges, remoteHost string
	if m.devMode {
		right = "[dev] " + right
		fixedBadges = "[dev]"
	}
	if m.daemonLimited[m.activeDest()] {
		right = "[limited] " + right
		fixedBadges = joinBadge("[limited]", fixedBadges)
	}
	if m.destReadOnly(m.rightsDest()) {
		right = "[read-only] " + right
		fixedBadges = joinBadge("[read-only]", fixedBadges)
	}
	// The session-wide reconnect pause. A fixed badge, so a flash cannot crowd
	// it out: with it on, a host that drops stays down without a word, and
	// this tag is the only standing reminder of why.
	if m.allPaused {
		right = remotesPausedBadge + " " + right
		fixedBadges = joinBadge(remotesPausedBadge, fixedBadges)
	}
	// Multi-client sync (§4.3): the role marker sits beside [dev], in the same
	// style, because it says something about how THIS process relates to the
	// workspace rather than about any one pane or project. Shown only once a
	// second client exists — with one client the question "who is the master"
	// has exactly one uninteresting answer, and showing it on every ordinary
	// single-client session would be noise nobody asked for. See isFollower.
	if dest := m.activeDest(); m.clientCount[dest] >= 2 {
		if m.isFollower(dest) {
			right = "[follower] " + right
		} else {
			right = "[master] " + right
		}
	}
	// Placed after [dev] so it renders leftmost of the two, i.e. first in
	// reading order: which MACHINE you are driving outranks which build you
	// are running. Without it the status bar is identical whether the panes
	// are on this laptop or a cluster node, which is what makes any
	// wrong-host bug silent — and these panes routinely run AI agents with
	// permission prompts disabled.
	//
	// Gated on the DEST, not on the rendered host name: linkHost answers "the
	// local daemon" for "", so testing its output for emptiness would put a
	// "[remote …]" badge on every local session.
	if dest := m.activeDest(); dest != "" {
		remoteHost = m.linkHost(dest)
		right = "[remote " + remoteHost + "] " + right
	}
	if count := m.notifications.Count(); count > 0 && !m.notifications.visible {
		right = fmt.Sprintf("[%d events] ", count) + right
	}
	flashOn := m.flashText != "" && m.clock().Before(m.flashUntil)
	if flashOn {
		right = m.flashText + " | " + right
	}

	// Fit within width: left takes priority
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right) - 2 // 2 for padding
	if gap < 2 && flashOn && m.width > 2 {
		// Except over a flash. It is the one answer some actions get ("pane
		// not created: <reason>"), and a long one used to drop the WHOLE right
		// side, flash included, so a refused create said nothing at all. The
		// hints are always there; the flash goes first, the left gets the rest.
		//
		right = fitFlash(m.flashText, remoteHost, fixedBadges, m.width-2)
		left = truncateToWidth(left, m.width-2-lipgloss.Width(right)-2)
		gap = max(m.width-lipgloss.Width(left)-lipgloss.Width(right)-2, 0)
		return statusBarStyle.Width(m.width).Render(left + strings.Repeat(" ", gap) + right)
	}
	if gap < 2 {
		// Not enough room for hints. The left is CUT to the bar as well:
		// .Width WRAPS an over-wide line, and a status bar two rows tall
		// pushes the frame one row past the terminal. (No width yet — a
		// Model before its first WindowSizeMsg — keeps the old behaviour.)
		if m.width > 2 {
			// The hints go, the badges stay — the same rule fitFlash applies
			// over a flash. Dropping them here hid [remotes paused] (and
			// [dev], [remote …]) on a narrow terminal as soon as a flash
			// expired, while the state it reports was still in force.
			if fixedBadges != "" || remoteHost != "" {
				right = strings.TrimSpace(fitFlash("", remoteHost, fixedBadges, m.width-2))
				left = truncateToWidth(left, max(m.width-2-lipgloss.Width(right)-1, 0))
				gap = max(m.width-lipgloss.Width(left)-lipgloss.Width(right)-2, 0)
				return statusBarStyle.Width(m.width).Render(left + strings.Repeat(" ", gap) + right)
			}
			left = truncateToWidth(left, m.width-2)
		}
		return statusBarStyle.Width(m.width).Render(left)
	}

	spacer := strings.Repeat(" ", gap)
	return statusBarStyle.Width(m.width).Render(left + spacer + right)
}

// flashDuration is how long a flash message stays in the status bar.
//
// A var rather than a const purely so the test binary can shorten it, the
// same reason browseTimeout is one: tea.Tick's Cmd blocks for its whole
// duration, and the test helper that drains a tea.Batch (runCmd) runs its
// children synchronously, so any test whose Update path reaches flashCmd —
// dozens do, across dialogs, overlays, groups, notes and import — otherwise
// sleeps the full three seconds for a timer it is not asserting on. It is
// overridden ONCE, from TestMain — these tests run in parallel, so mutating
// it mid-run would be a genuine data race.
var flashDuration = 3 * time.Second

// flashExpireMsg is sent by flashCmd when the flash timer fires.
type flashExpireMsg struct{}

// flashCmd returns a tea.Cmd that fires flashExpireMsg after flashDuration.
// The Update handler re-checks flashUntil to avoid clobbering a newer flash.
func (m Model) flashCmd() tea.Cmd {
	return tea.Tick(flashDuration, func(time.Time) tea.Msg { return flashExpireMsg{} })
}

// setFlash shows a transient message in the status bar for flashDuration.
// The 1 s sizePollTick is a backstop; flashCmd provides a crisp expiry timer.
//
// A routine message does NOT replace a live error flash: a background
// message (another client's tab switch, an update check, a notes save) used
// to take the bar from a refusal the user had not finished reading.
func (m *Model) setFlash(text string) {
	if m.errorFlashLive() {
		return
	}
	m.flashText = text
	m.flashErr = false
	m.flashUntil = m.clock().Add(flashDuration)
}

// setErrorFlash shows a refusal or a failure: the one answer the action
// gets, often with a daemon's reason in it. It replaces any flash, lasts at
// least twice flashDuration and longer for a long text (errorFlashTTL), and
// no routine setFlash replaces it while it lasts. Three seconds, measured
// from the Update that set it, was too short to read a refused create's
// reason (manual retest, PR #256).
func (m *Model) setErrorFlash(text string) {
	m.flashText = text
	m.flashErr = true
	m.flashUntil = m.clock().Add(errorFlashTTL(text))
}

// errorFlashTTL is how long an error flash stays: twice flashDuration, plus
// one flashDuration per 100 cells of text, at most five flashDurations
// (6 s to 15 s in production). Scaled from flashDuration so the test
// binary's short value shortens it too.
func errorFlashTTL(text string) time.Duration {
	d := 2*flashDuration + time.Duration(lipgloss.Width(text))*flashDuration/100
	if limit := 5 * flashDuration; d > limit {
		return limit
	}
	return d
}

// errorFlashLive reports whether an error flash is on screen.
func (m Model) errorFlashLive() bool {
	return m.flashErr && m.flashText != "" && m.clock().Before(m.flashUntil)
}

// nextReqGen returns a fresh instance id for a one-shot request whose content
// key (a CWD, or a (path, child) pair) can repeat across genuinely different
// requests — repoScanState, browseState, and worktreeState all use it, mirroring clientGen's
// role for the reconnect dial: without it, a slot that matches on content
// alone cannot tell "this is the answer to the request I just asked" from
// "this is a late answer to a PREVIOUS request that happened to ask about the
// same thing". Shared by both slots rather than one counter each — a
// generation only ever has to be unique within its OWN slot's comparisons,
// never across slots, so splitting the source buys nothing.
func (m *Model) nextReqGen() string {
	m.reqGen++
	return strconv.Itoa(m.reqGen)
}

// Daemon communication commands

// attachCWD returns the working directory to advertise to the daemon so it can
// spawn new panes where the client is.
//
// Empty for a remote destination: os.Getwd() names a directory on the laptop,
// and the daemon would test it against the SERVER's disk. defaultCWD() validates
// and falls back, so this was safe — but only by coincidence, and a path that
// happens to exist on both machines is exactly where the coincidence stops. An
// empty value makes the daemon use its own working directory, which is a real
// directory on the machine that will hold the pane.
//
// Keyed on the destination being attached, not on a session-wide flag: a mixed
// session attaches a local daemon and a remote one from the same client, and
// only the local one may be told where this process is standing.
func attachCWD(dest, localCWD string) string {
	if dest != "" {
		return ""
	}
	return localCWD
}

// knownDests lists every destination this client can talk to.
//
// A router answers with its whole routing table; anything else is a single
// connection, whose destination is "" — the key its projects, its link loss and
// its reconnect state all already use.
func (m Model) knownDests() []string {
	if r, ok := m.client.(*Router); ok {
		return r.Dests()
	}
	return []string{""}
}

// attachAllDests attaches every destination that is not attached yet, using the
// geometry the terminal has reported. Returns nil when there is nothing to do.
//
// The attached map is what keeps this idempotent, and idempotence is the whole
// requirement: handleAttach replays the ENTIRE ghost buffer on every attach, so
// a second one doubles a pane's scrollback and re-counts the work-state events
// in the replay (resetWorkStateForReattach exists for the same hazard). That is
// also why attach could not simply move to dial time in cmd/quil — attach
// already has two owners, this one and the post-redial reattach, and a third
// would attach every conn twice.
//
// Nor can it move to dial time for a second, independent reason: AttachPayload
// carries Cols/Rows and the daemon sizes the first PTY from them, while at dial
// time Bubble Tea has not reported a window size yet — a fresh daemon would
// spawn its default Shell pane at 0×0.
//
// A send that fails leaves the destination unattached deliberately, so the next
// WindowSizeMsg retries it.
func (m *Model) attachAllDests() tea.Cmd {
	// Sends run HERE rather than inside the returned command, because the ledger
	// entry has to land on a Model that Update returns — a command holds a copy
	// and could not write one back. That makes a client-less Model reachable in
	// a way the old command-wrapped attach never was: dozens of tests drive
	// Update on a Model they never gave a connection to.
	if m.client == nil {
		return nil
	}
	if m.attached == nil {
		m.attached = map[string]bool{}
	}
	var cmds []tea.Cmd
	// Set, not a bool: the overlay-truth report below must be scoped to
	// exactly these destinations, not to "at least one attached this round"
	// (see the comment on that report).
	newlyAttached := map[string]bool{}
	for _, dest := range m.knownDests() {
		if m.attached[dest] {
			continue
		}
		if err := m.sendForDest(dest, m.attachMessage(dest, m.attachedOnce[dest])); err != nil {
			log.Printf("attach to %q failed, retrying on the next resize: %v", dest, err)
			continue
		}
		m.attached[dest] = true
		m.markAttachedOnce(dest)
		newlyAttached[dest] = true
		// Batched per destination so each daemon is asked about its OWN
		// registry; see requestPluginListFor.
		if cmd := m.requestPluginListFor(dest); cmd != nil {
			cmds = append(cmds, cmd)
		}
		// The sandbox capability rides the same per-destination path, and it
		// must ride THIS one rather than only attachToDest's: that function is
		// the post-reconnect reattach, so on a freshly started TUI — the
		// ordinary case — nothing had asked, resetSandboxField pinned the
		// empty answer, and the FIRST Ctrl+N never offered the row however
		// healthy the engine was. The dialog's own request landed after the
		// pin, so the row only appeared on the second open.
		if cmd := m.requestSandboxCap(dest); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	// Batched ONCE per round, not per destination like requestPluginListFor:
	// overlayPolicyCmd already loops over every known dest itself, so
	// calling it inside the loop above would resend the same two ints once
	// per newly-attached destination. Gated on len(newlyAttached) because
	// this function reruns on every WindowSizeMsg (see the comment on the
	// unattached-retry above) — an unconditional push would resend the
	// current policy on every resize, not just after a fresh attach.
	if len(newlyAttached) > 0 {
		if cmd := m.overlayPolicyCmd(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		// Rides the same post-attach path as the policy, and for the same
		// reason: this is the only moment the daemon's copy of overlay
		// visibility can be stale, in either direction. A TUI that exited with
		// an overlay on screen left it marked visible (never swept); a
		// transient last-client disconnect stamped every overlay hidden, and a
		// client that reconnects with one still on screen would otherwise
		// watch the sweep destroy it five minutes later. Last attacher wins,
		// the same trade MsgOverlayPolicy already documents.
		//
		// Scoped to the destinations that JUST attached, never to every
		// destination this client knows about: a destination that was
		// already attached did not just drop, so its overlays' visibility
		// cannot have gone stale, and re-reporting it anyway would re-stamp
		// their OverlayShownAt on every unrelated attach round — perturbing
		// enforceOverlayCap's LRU order for an overlay that had nothing to do
		// with this one. overlayTruthDestCmd already makes exactly this
		// trade for the reconnect path; this is that same scoping applied to
		// a round that can attach more than one destination at once.
		if cmd := m.overlayTruthCmds(func(t *TabModel) bool { return newlyAttached[t.Dest] }); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

// attachMessage builds the MsgAttach describing this client's geometry for one
// destination.
//
// reattach is m.attachedOnce[dest] at the call site: true once this process
// has attached to dest before, whichever path sends it. A daemon that just
// restarted keeps the previous master's slot for its reconnecting TUIs, and
// yields it to a first attach from a new process that is alone there.
func (m Model) attachMessage(dest string, reattach bool) *ipc.Message {
	// Subtract chrome (tab bar + status bar), the project sidebar (if open),
	// then pane border (2) — the same reservation resizeTabs applies, so the
	// very first spawned pane isn't sized wider than what's about to be
	// painted for it.
	tabH := m.height - chromeHeight
	cols := m.paneAreaWidth() - 2
	rows := tabH - 2
	// A terminal the TUI refuses to paint reports NO geometry, rather than the
	// 1x1 the floors below would produce. The daemon sizes the first PTY of an
	// empty workspace from these, and handleAttach turns a non-positive value
	// into its own 80x24 default — a usable default beats a measured-but-
	// unusable size. Same reasoning as terminalPaintable, one message earlier.
	//
	// Ahead of the floors so they stay reachable only for a paintable terminal;
	// putting it after left them dead, since this branch overwrites both.
	if !m.terminalPaintable() {
		cols, rows = 0, 0
	} else {
		if cols < 1 {
			cols = 1
		}
		if rows < 1 {
			rows = 1
		}
	}
	// The RAW window as well, which is what the daemon elects a master on —
	// the same pair clientGeometryCmd reports. The interior above is only the
	// first pane's spawn size; electing on it made a paintable window near the
	// floor ineligible, and on a reattach no client_geometry follows to fix it.
	winCols, winRows := m.width, m.height
	if !m.terminalPaintable() {
		winCols, winRows = 0, 0
	}
	// Best-effort; if Getwd fails the daemon falls back to its own CWD.
	localCWD, _ := os.Getwd()
	msg, _ := ipc.NewMessage(ipc.MsgAttach, ipc.AttachPayload{
		Cols:     cols,
		Rows:     rows,
		WinCols:  winCols,
		WinRows:  winRows,
		CWD:      attachCWD(dest, localCWD),
		ClientID: m.clientID,
		Reattach: reattach,
	})
	return msg
}

// attachToDest re-attaches to ONE daemon after its link came back.
//
// Stamped, because by now the client knows which destination it is talking to
// and an unstamped attach resolves to whatever project is ACTIVE: a background
// daemon reconnecting would make the foreground one replay its whole output
// buffer, doubling every pane's scrollback on the machine that never dropped.
// Harmless on the single-connection path — Origin never reaches the wire.
//
// requestPluginListFor rides along rather than being asked at Ctrl+N: .Available
// is also read by the context menu, the palette and the Alt+G overlay, so asking
// only on dialog open would leave those describing the wrong machine. Reconnect
// is where a daemon that restarted — and therefore re-detected — shows up.
//
// The overlay-visibility report rides along for a sharper reason: the drop this
// function recovers from is ITSELF what made the daemon stamp every overlay
// hidden (the last attached client went away), so without re-asserting the
// truth here the sweep destroys an overlay the user is looking at five minutes
// after a link blip. attachAllDests never runs for this flow — finishReconnect
// sets m.attached[dest] — so its copy of this report does not cover it.
//
// The Reattach flag is read HERE, on the Update goroutine, not inside the
// command: the caller marks dest in attachedOnce right after this returns, and
// the command runs later on its own goroutine.
func (m Model) attachToDest(dest string) tea.Cmd {
	reattach := m.attachedOnce[dest]
	attachCmd := func() tea.Msg {
		m.sendForDest(dest, m.attachMessage(dest, reattach))
		return nil
	}
	return tea.Batch(attachCmd, m.requestPluginListFor(dest), m.overlayTruthDestCmd(dest),
		// Asked at attach as well as at dialog open: the first Ctrl+N should
		// already know whether this daemon can host a container, rather than
		// hiding the row until the second.
		m.requestSandboxCap(dest))
}

// markAttachedOnce records that this process has sent dest an attach. Called
// on the Update goroutine by both attach paths — see attachedOnce.
func (m *Model) markAttachedOnce(dest string) {
	if m.attachedOnce == nil {
		m.attachedOnce = map[string]bool{}
	}
	m.attachedOnce[dest] = true
}

// listenContinueMsg signals the TUI to keep listening for daemon messages.
type listenContinueMsg struct{}

// paneDisplayName resolves the human-readable label confirm dialogs show
// for a pane: explicit name, else CWD, else the truncated pane id.
func paneDisplayName(pane *PaneModel) string {
	if pane.Name != "" {
		return pane.Name
	}
	if pane.CWD != "" {
		return pane.CWD
	}
	if len(pane.ID) > 8 {
		return pane.ID[:8]
	}
	return pane.ID
}

func (m Model) listenForMessages() tea.Cmd {
	if m.listenCountFn != nil {
		m.listenCountFn()
	}
	return func() tea.Msg {
		msg, err := m.client.Receive()
		if err != nil {
			log.Printf("listen error (gen %d): %v", m.clientGen, err)
			// Reported as data, not as a quit. Update decides whether this is a
			// reconnectable drop or a fatal one — the MsgCloseTUI case below is
			// the deliberate-exit path and must stay distinguishable from it.
			return linkLostMsg{gen: m.clientGen, err: err}
		}

		switch msg.Type {
		case ipc.MsgCreateFromTemplateResp:
			return templateReplyMsg{msg}
		case ipc.MsgLinkLost:
			// Synthesised by the Router when one of its connections died — it
			// never reaches a socket. Receive itself cannot report that error,
			// because the other daemons are still up, so the loss arrives as
			// data naming the dest that died.
			//
			// Honoured ONLY from a router, because nothing stops a daemon from
			// putting this type on the wire: acting on it would let the peer
			// quit the TUI in local mode, or start reconnect churn in remote
			// mode — where the daemon is on a host the user may not control.
			// Origin is json:"-", so a wire-borne one would also arrive naming
			// the local daemon whatever its true source.
			if _, isRouter := m.client.(destRouter); !isRouter {
				log.Printf("ipc recv: ignoring wire-borne link_lost")
				return listenContinueMsg{}
			}
			// The generation is the CURRENT one: a router's pumps are not
			// superseded the way a whole client swap is, and a zero here would
			// be discarded as stale.
			log.Printf("ipc recv: link_lost from %q", msg.Origin)
			return linkLostMsg{gen: m.clientGen, dest: msg.Origin, err: errLinkLost}

		case ipc.MsgPaneOutput:
			var payload ipc.PaneOutputPayload
			msg.DecodePayload(&payload)
			return PaneOutputMsg{PaneID: payload.PaneID, Data: payload.Data, Ghost: payload.Ghost, Generation: payload.Generation}

		case ipc.MsgWorkspaceState:
			log.Print("ipc recv: workspace_state")
			var ws ipc.WorkspaceState
			if err := msg.DecodePayload(&ws); err != nil {
				// Never turn an unreadable frame into an EMPTY state: applying
				// one reconciles every tab away. Drop it; Update decides whether
				// to ask for a full copy.
				log.Printf("ipc recv: workspace_state from %q undecodable, dropped: %v", msg.Origin, err)
				return stateDecodeFailedMsg{Dest: msg.Origin}
			}
			state := parseWorkspaceState(ws)
			// Origin is client-side routing state, never on the wire, so it
			// cannot come out of the payload — stamp it here, where the message
			// still exists. Empty means the local daemon.
			state.Dest = msg.Origin
			return state

		case ipc.MsgPluginError:
			log.Printf("ipc recv: plugin_error")
			var payload ipc.PluginErrorPayload
			msg.DecodePayload(&payload)
			return PluginErrorMsg{
				PaneID:  payload.PaneID,
				Dest:    msg.Origin,
				Title:   payload.Title,
				Message: payload.Message,
				Plugin:  payload.Plugin,
				Fixes:   payload.Fixes,
				Update:  payload.Update,
			}

		case ipc.MsgPluginFixResp, ipc.MsgPluginUpdateResp:
			var payload ipc.PluginFixRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode %s: %v", msg.Type, err)
				return listenContinueMsg{}
			}
			return pluginFixRespMsg{ID: msg.ID, Resp: payload, Update: msg.Type == ipc.MsgPluginUpdateResp}

		case ipc.MsgSetActivePane:
			var payload ipc.SetActivePanePayload
			msg.DecodePayload(&payload)
			log.Printf("ipc recv: set_active_pane %s", payload.PaneID)
			return setActivePaneMsg{PaneID: payload.PaneID}

		case ipc.MsgPaneSizes:
			var payload ipc.PaneSizesPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode pane_sizes: %v", err)
				return listenContinueMsg{}
			}
			// Origin, like workspace_state's Dest: sizes name one daemon's
			// panes, and it is not on the wire.
			return paneSizesMsg{dest: msg.Origin, sizes: payload.Panes}

		case ipc.MsgCloseTUI:
			log.Print("ipc recv: close_tui")
			return tea.QuitMsg{}

		case ipc.MsgHighlightPane:
			var payload ipc.HighlightPanePayload
			msg.DecodePayload(&payload)
			return highlightPaneMsg{PaneID: payload.PaneID}

		case ipc.MsgPaneEvent:
			var payload ipc.PaneEventPayload
			msg.DecodePayload(&payload)
			log.Printf("ipc recv: pane_event %s %s %s", payload.Type, payload.PaneID, payload.Title)
			return paneEventMsg(payload)

		case ipc.MsgEventDismissed:
			var payload ipc.EventDismissedPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode event_dismissed: %v", err)
				return listenContinueMsg{}
			}
			return eventDismissedMsg{dest: msg.Origin, eventID: payload.EventID}

		case ipc.MsgPaneSeen:
			var payload ipc.PaneSeenPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode pane_seen: %v", err)
				return listenContinueMsg{}
			}
			return paneSeenMsg{dest: msg.Origin, paneID: payload.PaneID}

		case ipc.MsgResourceReportResp:
			var payload ipc.ResourceReportRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode resource_report_resp: %v", err)
				return listenContinueMsg{}
			}
			return resourceReportMsg{Resp: payload}

		case ipc.MsgKillProcessResp:
			var payload ipc.KillProcessRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode kill_process_resp: %v", err)
				return listenContinueMsg{}
			}
			return killProcessRespMsg{Resp: payload}

		case ipc.MsgPaneHistoryResp:
			var payload ipc.PaneHistoryRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode pane_history_resp: %v", err)
				return listenContinueMsg{}
			}
			return historyListMsg{Resp: payload}

		case ipc.MsgPaneHistoryEntryResp:
			var payload ipc.PaneHistoryEntryRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode pane_history_entry_resp: %v", err)
				return listenContinueMsg{}
			}
			return historyEntryMsg{Resp: payload}

		case ipc.MsgPaneSearchResp:
			var payload ipc.PaneSearchRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode pane_search_resp: %v", err)
				return listenContinueMsg{}
			}
			return paneSearchRespMsg{Resp: payload}

		case ipc.MsgClaudeSessionsResp:
			var payload ipc.ClaudeSessionsRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode claude_sessions_resp: %v", err)
				return listenContinueMsg{}
			}
			return claudeSessionsRespMsg{Resp: payload}

		case ipc.MsgGitReposResp:
			var payload ipc.GitReposRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode git_repos_resp: %v", err)
				return listenContinueMsg{}
			}
			// msg.ID echoes the requesting message's ID verbatim (respondTo on
			// the daemon side) — this is the request instance correlator
			// applyGitRepos needs on top of the echoed CWD; see repoScanState.gen.
			return gitReposMsg{Resp: payload, Gen: msg.ID}

		case ipc.MsgKubeCtxResp:
			var payload ipc.KubeCtxRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode kube_ctx_resp: %v", err)
				return listenContinueMsg{}
			}
			// Same correlator as MsgGitReposResp above; see kubeScanState.gen.
			return kubeCtxMsg{Resp: payload, Gen: msg.ID}

		case ipc.MsgWorktreeListResp:
			var resp ipc.WorktreeListRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("worktree list: decode: %v", err)
				return listenContinueMsg{}
			}
			return worktreeListMsg{Resp: resp, Gen: msg.ID}

		case ipc.MsgWorktreeStatusResp:
			var resp ipc.WorktreeStatusRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("worktree status: decode: %v", err)
				return listenContinueMsg{}
			}
			return worktreeStatusMsg{Resp: resp, Gen: msg.ID}

		case ipc.MsgAgentWorktreesResp:
			var resp ipc.AgentWorktreesRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("agent worktrees: decode: %v", err)
				return listenContinueMsg{}
			}
			return agentWTListMsg{Resp: resp, Gen: msg.ID}

		case ipc.MsgAgentWorktreeFactsResp:
			var resp ipc.AgentWorktreeFactsRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("agent worktree facts: decode: %v", err)
				return listenContinueMsg{}
			}
			return agentWTFactsMsg{Resp: resp, Gen: msg.ID}

		case ipc.MsgAgentWorktreeActResp:
			var resp ipc.AgentWorktreeActRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("agent worktree act: decode: %v", err)
				return listenContinueMsg{}
			}
			return agentWTActMsg{Resp: resp}

		case ipc.MsgArchiveListResp, ipc.MsgArchiveRestoreResp, ipc.MsgArchiveDeleteResp, ipc.MsgArchivePaneResp:
			if out := decodeArchiveMsg(msg); out != nil {
				return out
			}
			return listenContinueMsg{}

		case ipc.MsgCreatePaneResp:
			var resp ipc.CreatePaneRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("create pane resp: decode: %v", err)
				return listenContinueMsg{}
			}
			return createPaneRespMsg{Resp: resp, Dest: msg.Origin}

		case ipc.MsgPasteImageResp:
			var resp ipc.PasteImageRespPayload
			if err := msg.DecodePayload(&resp); err != nil {
				log.Printf("paste image resp: decode: %v", err)
				return listenContinueMsg{}
			}
			return pasteImageRespMsg{Resp: resp, Gen: msg.ID}

		case ipc.MsgDirsExistResp:
			var payload ipc.DirsExistRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode dirs_exist_resp: %v", err)
				return listenContinueMsg{}
			}
			// The echoed ID is the ONLY correlator here — unlike the browse and
			// git responses there is no content key, because a path list makes a
			// poor staleness key. See recentScanState.gen.
			return recentDirsMsg{Resp: payload, Gen: msg.ID}

		case ipc.MsgPluginListResp:
			var payload ipc.PluginListRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode plugin_list_resp: %v", err)
				return listenContinueMsg{}
			}
			// Stamped with the answering daemon: availability is per
			// machine, and an unstamped answer files under "" — the local
			// daemon — which is the wrong-machine bug this RPC exists to
			// remove, wearing a different hat.
			return pluginListMsg{Resp: payload, Dest: msg.Origin}

		case ipc.MsgSandboxCapResp:
			var payload ipc.SandboxCapRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode sandbox_cap_resp: %v", err)
				return listenContinueMsg{}
			}
			// Stamped, for the same reason the plugin list is: the answer
			// describes the daemon that sent it, and an unstamped one files
			// under "" — the local daemon — which would have a remote host's
			// Docker engine decide whether the LOCAL project can sandbox.
			return sandboxCapMsg{Resp: payload, Dest: msg.Origin}

		case ipc.MsgBrowseDirResp:
			var payload ipc.BrowseDirRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode browse_dir_resp: %v", err)
				return listenContinueMsg{}
			}
			// Same correlator as MsgGitReposResp above; see browseState.gen.
			return browseDirMsg{Resp: payload, Gen: msg.ID}

		case ipc.MsgClaudeSessionDetailResp:
			var payload ipc.ClaudeSessionDetailRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode claude_session_detail_resp: %v", err)
				return listenContinueMsg{}
			}
			return claudeSessionDetailRespMsg{Resp: payload}

		case ipc.MsgRestartPaneResp:
			// Response to the Alt+R restart confirm. The respawned pane
			// announces itself through the normal workspace_state /
			// pane_output flow; here we only log the outcome.
			var payload ipc.RestartPaneRespPayload
			msg.DecodePayload(&payload)
			log.Printf("ipc recv: restart_pane_resp pane=%s success=%v", payload.PaneID, payload.Success)
			return listenContinueMsg{}

		case ipc.MsgStageUpdateResp:
			// Honoured ONLY from the LOCAL daemon, the MsgLinkLost gate's
			// reasoning applied to a reply rather than a synthetic message:
			// applying swaps THIS machine's binaries out of THIS machine's
			// staging dir, and sendStageUpdateReq never asks anyone else. An
			// unsolicited one from a remote daemon would otherwise consume the
			// pending apply intent and name its own version on the confirm.
			if msg.Origin != "" {
				log.Printf("ipc recv: ignoring stage_update_resp from %q", msg.Origin)
				return listenContinueMsg{}
			}
			var payload ipc.StageUpdateRespPayload
			if err := msg.DecodePayload(&payload); err != nil {
				log.Printf("decode stage_update_resp: %v", err)
				return listenContinueMsg{}
			}
			return stageUpdateRespMsg{Resp: payload}

		case ipc.MsgHelloResp:
			// sendClientHello's hello is fire-and-forget; nothing waits on this.
			return listenContinueMsg{}

		case ipc.MsgError:
			var e ipc.ErrorPayload
			if err := msg.DecodePayload(&e); err != nil {
				log.Printf("ipc recv: error reply (undecodable): %v", err)
				return listenContinueMsg{}
			}
			log.Printf("ipc recv: error reply for %s id=%s: %s (%s)", e.Type, msg.ID, e.Message, e.Code)
			// The daemon refuses a note request for a pane it does not have
			// with an error reply, not the request's own response. Delivered
			// as that response so the editor stops loading and a pending
			// save is settled rather than waiting out the quit timer.
			if msg.ID != "" && (e.Type == ipc.MsgNoteGet || e.Type == ipc.MsgNoteSet) {
				text := e.Message
				if text == "" {
					text = "refused (" + e.Code + ")"
				}
				if e.Type == ipc.MsgNoteGet {
					return noteRespMsg{dest: msg.Origin, id: msg.ID, resp: ipc.NoteRespPayload{Error: text}}
				}
				return noteSetRespMsg{dest: msg.Origin, id: msg.ID, resp: ipc.NoteSetRespPayload{Error: text}}
			}
			// A refused import is no answer: delivered so the client sends it
			// again rather than holding group sends for the whole session.
			if msg.ID != "" && e.Type == ipc.MsgSharedImport {
				return sharedImportErrMsg{dest: msg.Origin, id: msg.ID, text: e.Code + ": " + e.Message}
			}
			if msg.ID != "" && isArchiveReq(e.Type) {
				text := e.Message
				if text == "" || e.Code == ipc.ErrCodeUnknownType {
					text = "refused (" + e.Code + ") — the daemon may be too old"
				}
				return archiveRefusedMsg{typ: e.Type, gen: msg.ID, text: text}
			}
			// A refused ordinary create: the only answer such a create gets.
			if msg.ID != "" && (e.Type == ipc.MsgCreatePane || e.Type == ipc.MsgCreateTab) {
				text := e.Message
				if text == "" {
					text = "refused (" + e.Code + ")"
				}
				return createPaneRefusedMsg{dest: msg.Origin, id: msg.ID, text: text}
			}
			return listenContinueMsg{}

		case ipc.MsgProjectOpResp, ipc.MsgGroupOpResp:
			var p ipc.OpRespPayload
			if err := msg.DecodePayload(&p); err != nil {
				log.Printf("decode %s: %v", msg.Type, err)
				return listenContinueMsg{}
			}
			return sharedOpRespMsg{dest: msg.Origin, id: msg.ID, resp: p}

		case ipc.MsgNoteResp:
			var p ipc.NoteRespPayload
			if err := msg.DecodePayload(&p); err != nil {
				log.Printf("decode %s: %v", msg.Type, err)
				return listenContinueMsg{}
			}
			return noteRespMsg{dest: msg.Origin, id: msg.ID, resp: p}

		case ipc.MsgNoteSetResp:
			var p ipc.NoteSetRespPayload
			if err := msg.DecodePayload(&p); err != nil {
				log.Printf("decode %s: %v", msg.Type, err)
				return listenContinueMsg{}
			}
			return noteSetRespMsg{dest: msg.Origin, id: msg.ID, resp: p}

		case ipc.MsgSharedImportResp:
			var p ipc.SharedImportRespPayload
			if err := msg.DecodePayload(&p); err != nil {
				log.Printf("decode %s: %v", msg.Type, err)
				return listenContinueMsg{}
			}
			return sharedImportRespMsg{dest: msg.Origin, id: msg.ID, resp: p}

		default:
			log.Printf("ipc recv: unknown type %q", msg.Type)
			return listenContinueMsg{}
		}
	}
}

// parseWorkspaceState converts the daemon's typed workspace_state frame into
// the client's own representation. It is a typed conversion, not a decode —
// DecodePayload already did that — so every field access is direct; the
// rules that survive from the old map-based parser are the ones that are not
// mere presence checks (see the comments below).
func parseWorkspaceState(ws ipc.WorkspaceState) WorkspaceStateMsg {
	state := WorkspaceStateMsg{
		ActiveTab:     ws.ActiveTab,
		ActiveProject: ws.ActiveProject,
		DaemonLimited: ws.DaemonLimited,
		Rev:           ws.Rev,
		RunID:         ws.RunID,
		SharedData:    ws.SharedData,
		Groups:        ws.Groups,
		RecentCWDs:    ws.RecentCWDs,
	}
	// An update is reported only once it names a version — a zero-value
	// ipc.UpdateInfo (no "update" key on the wire, or one JSON-decoded from
	// nothing) must not read as "a newer release exists".
	if ws.Update != nil && ws.Update.LatestVersion != "" {
		info := *ws.Update
		state.Update = &info
	}
	// Multi-client sync: size_master ("" = no master) and clients (attached
	// count, bridges excluded) — see buildWorkspaceState on the daemon side.
	// Both are pointers so an older daemon that sends neither leaves them at
	// their zero values, and isFollower already treats "" as "not a follower".
	if ws.SizeMaster != nil {
		state.SizeMaster = *ws.SizeMaster
	}
	if ws.Clients != nil {
		state.Clients = *ws.Clients
	}
	for _, p := range ws.Projects {
		// A project with no ID cannot be matched against the client's own
		// list, so every broadcast would rebuild it from scratch.
		if p.ID == "" {
			continue
		}
		state.Projects = append(state.Projects, ProjectInfo{
			ID:        p.ID,
			Name:      p.Name,
			RootDir:   p.RootDir,
			TabIDs:    p.TabIDs,
			ActiveTab: p.ActiveTab,
			Bootstrap: p.Bootstrap,
			Group:     p.Group,
		})
	}
	for _, t := range ws.Tabs {
		ti := TabInfo{
			ID:             t.ID,
			Name:           t.Name,
			ProjectID:      t.ProjectID,
			Color:          t.Color,
			Panes:          t.Panes,
			TemplateLayout: t.TemplateLayout,
			TemplateMain:   t.TemplateMain,
			LayoutRev:      t.LayoutRev,
		}
		// Copied only when non-empty — a tab nobody has described yet carries
		// no "layout" key on the wire, and json.RawMessage(nil) already reads
		// that way to every consumer, so this is a direct forwarding of the
		// decoded bytes rather than a re-marshal. An EXPLICIT "layout": null
		// decodes to the 4 non-empty bytes "null", which len()>0 alone would
		// forward as if it were a real (if odd) layout value — excluded
		// separately so a null on the wire reads exactly like an absent key.
		if len(t.Layout) > 0 && string(t.Layout) != "null" {
			ti.Layout = t.Layout
		}
		state.Tabs = append(state.Tabs, ti)
	}
	for _, p := range ws.Panes {
		pi := PaneInfo{
			ID:                p.ID,
			TabID:             p.TabID,
			CWD:               p.CWD,
			Name:              p.Name,
			Type:              p.Type,
			Muted:             p.Muted,
			Eager:             p.Eager,
			PinnedAttention:   p.PinnedAttention,
			MarkedForDeletion: p.MarkedForDeletion,
			Unseen:            p.Unseen,
			Overlay:           p.Overlay,
			NoteRev:           p.NoteRev,
			Pending:           p.Pending,
			SessionID:         p.SessionID,
			HistoryLines:      p.HistoryLines,
			MouseTracking:     p.MouseTracking,
			MouseSGR:          p.MouseSGR,
			BracketedPaste:    p.BracketedPaste,
			Model:             p.Model,
			SpawnError:        p.SpawnError,
			// PreparingWorktree is bounded at ingest: it is re-sanitized on
			// every render while a checkout runs, and an unbounded daemon
			// (or, under --remote, a host the user does not control) would
			// otherwise cost hundreds of MB/s of transient garbage on the
			// single Update goroutine. boundBranch("") is a no-op.
			PreparingWorktree: boundBranch(p.PreparingWorktree),
			// Bounded for the same reason: it is sanitized on every frame of
			// the pane border while the fix runs.
			FixLabel:        truncateBytes(p.FixLabel, fixLabelCap),
			Exited:          p.Exited,
			RunGen:          p.RunGen,
			GitBranch:       p.GitBranch,
			GitDetached:     p.GitDetached,
			GitWorktree:     p.GitWorktree,
			GitWorktreeName: p.GitWorktreeName,
			WorktreeOwned:   p.WorktreeOwned,
			WorktreePath:    p.WorktreePath,
			SandboxKind:     sandboxKindOf(p.SandboxImage, p.SandboxBackend),
			GitUpstream:     p.GitUpstream,
			GitStale:        p.GitStale,
			GitChildRepos:   p.GitChildRepos,
			PRNumber:        p.PRNumber,
			PRStatus:        p.PRStatus,
			PRStale:         p.PRStale,
			SizeSeq:         p.SizeSeq,
		}
		if p.ContextTokens != nil {
			pi.ContextTokens = *p.ContextTokens
		}
		if p.GitAhead != nil {
			pi.GitAhead = *p.GitAhead
		}
		if p.GitBehind != nil {
			pi.GitBehind = *p.GitBehind
		}
		// Range-checked: the wire type is a plain int, so a daemon reporting
		// a negative value or one past uint16 would otherwise wrap rather
		// than produce an obviously wrong one. Out-of-range is left at 0,
		// which reads as "never sized" and re-sends — the safe direction,
		// since the alternative is suppressing a resize against a garbage
		// comparison.
		if p.Cols >= 0 && p.Cols <= math.MaxUint16 {
			pi.Cols = uint16(p.Cols)
		}
		if p.Rows >= 0 && p.Rows <= math.MaxUint16 {
			pi.Rows = uint16(p.Rows)
		}
		state.Panes = append(state.Panes, pi)
	}
	return state
}

func (m *Model) splitPane(dir SplitDir) tea.Cmd {
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	// Before the placeholder below: the create it reserves room for would be
	// dropped, and the empty leaf would stay on screen.
	if m.destReadOnly(tab.Dest) {
		return m.refuseReadOnly()
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	// Before the placeholder too: on a host whose link is down the create
	// cannot leave, and the empty leaf would wait for good (see linkDownReason).
	if why := m.linkDownReason(tab.Dest); why != "" {
		m.setErrorFlash(createNotDone(paneTargetSplit) + why)
		return m.flashCmd()
	}

	// The same in-flight refusal handleCreatePaneSplit makes, and it belongs
	// here for one MORE reason than it does there. pendingSplit is keyed by
	// tab, so a second placeholder overwrites the leaf the create reserved and
	// the pane still on its way lands nowhere. On top of that, renderNode hands
	// the TAB's CreatingBranch to every placeholder leaf — correct only while a
	// tab holds at most one — so the split's own placeholder would render
	// "Creating worktree <branch>" while having no worktree at all.
	if inflight := m.worktreeCreates[tab.ID]; inflight != "" {
		m.setErrorFlash("still creating the worktree for " + truncateCells(sanitizeRemoteText(inflight), createErrFlashCap) + " — wait for it to finish")
		return m.flashCmd()
	}

	// Split the active pane's leaf, creating a placeholder for the new pane.
	placeholder := tab.SplitAtPane(pane.ID, dir)
	if placeholder == nil {
		return nil
	}
	// This re-arms the tab's reservation (see retireOrdinaryCreate).
	m.retireOrdinaryCreate(tab.ID)

	// Track the placeholder so applyWorkspaceState can fill it.
	if m.pendingSplit == nil {
		m.pendingSplit = make(map[string]*LayoutNode)
	}
	m.pendingSplit[tab.ID] = placeholder
	tab.noteReservation(pane.ID, dir, false)
	// The same node-local label the dialog path records. The payload below
	// carries no Type and the daemon normalises an empty one to terminal, so
	// this is what the pane will be rather than a guess about it.
	placeholder.phType = "terminal"

	// Armed like the dialog's ordinary create, so a refusal or a failed send
	// can find this placeholder and unwind it.
	reqID := m.armOrdinaryCreate(tab.ID)
	tabID, dest := tab.ID, tab.Dest
	return func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgCreatePane, ipc.CreatePanePayload{
			TabID: tabID,
		})
		msg.ID = reqID
		if err := m.sendForDestStrict(dest, msg); err != nil {
			return createSendFailed(dest, tabID, reqID, false, err)
		}
		return nil
	}
}

func (m Model) updateTab(tabID, name, color string) tea.Cmd {
	dest := m.destOfTab(tabID)
	return func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgUpdateTab, ipc.UpdateTabPayload{
			TabID: tabID,
			Name:  name,
			Color: color,
			// An empty color here always means "back to default" — both the
			// color cycle wrap and a rename of an uncolored tab want the tab
			// to end up colorless, so the flag is safe to derive.
			ClearColor: color == "",
		})
		m.sendForDest(dest, msg)
		return nil
	}
}

// moveTabFailedMsg reports a move_tab that never reached its daemon. The send
// happens off the Update goroutine, so the flash cannot be set there — same
// shape as createTabFailedMsg.
type moveTabFailedMsg struct{ dest string }

// sendMoveTab fires a MsgMoveTab IPC for the project picker's move mode. The
// destination is resolved HERE, on the Update goroutine, from the tab's
// OWNING project — never inside the returned closure, which runs later and
// must not race a workspace reconciliation.
//
// Strict, like sendCreateTab: Router.Send drops a message for a dest it has
// no conn for and returns nil, which would report a move that never happened
// as having succeeded — a user-confirmed action has to be able to say it
// failed.
func (m Model) sendMoveTab(tabID, projectID string) tea.Cmd {
	dest := m.destOfTab(tabID)
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgMoveTab, ipc.MoveTabPayload{TabID: tabID, ProjectID: projectID})
		if err != nil {
			log.Printf("move tab: build message: %v", err)
			return nil
		}
		if err := m.sendForDestStrict(dest, msg); err != nil {
			return moveTabFailedMsg{dest: dest}
		}
		return nil
	}
}

// movePaneFailedMsg reports a move_pane that never reached its daemon. The
// send happens off the Update goroutine, so the flash cannot be set there —
// same shape as moveTabFailedMsg.
type movePaneFailedMsg struct{ dest string }

// sendMovePane fires a MsgMovePane IPC for the pane context menu's "Move to
// tab…" picker. The destination is resolved HERE, on the Update goroutine,
// via destOfPane — never inside the returned closure, which runs later and
// must not race a workspace reconciliation.
//
// Strict, like sendMoveTab: Router.Send drops a message for a dest it has no
// conn for and returns nil, which would report a move that never happened as
// having succeeded — a user-confirmed action has to be able to say it failed.
func (m Model) sendMovePane(paneID, tabID string) tea.Cmd {
	dest := m.destOfPane(paneID)
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgMovePane, ipc.MovePanePayload{PaneID: paneID, TabID: tabID})
		if err != nil {
			log.Printf("move pane: build message: %v", err)
			return nil
		}
		if err := m.sendForDestStrict(dest, msg); err != nil {
			return movePaneFailedMsg{dest: dest}
		}
		return nil
	}
}

// sendReorderTab fires a MsgReorderTab IPC for a drag-induced tab move.
// The daemon snapshots + broadcasts; the next workspace_state arriving at
// the TUI just confirms what we already rearranged locally.
func (m Model) sendReorderTab(tabID string, newIdx int) tea.Cmd {
	dest := m.destOfTab(tabID)
	return func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgReorderTab, ipc.ReorderTabPayload{
			TabID:    tabID,
			NewIndex: newIdx,
		})
		if m.client != nil {
			_ = m.sendForDest(dest, msg)
		}
		return nil
	}
}

func (m *Model) cycleTabColor() tea.Cmd {
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	// Before the optimistic local write below: a viewer's colour would be
	// one the daemon never hears of.
	if m.destRefusal(tab.Dest) != "" {
		return m.refuseDest(tab.Dest)
	}

	// Find current color index and cycle to next
	idx := 0
	for i, c := range tabColors {
		if c == tab.Color {
			idx = i
			break
		}
	}
	idx = (idx + 1) % len(tabColors)
	tab.Color = tabColors[idx]

	return m.updateTab(tab.ID, tab.Name, tab.Color)
}

// tryPluginRawKey returns the PTY bytes for the given key if the active pane's
// plugin has opted into raw passthrough for it (via the plugin's RawKeys list).
// Returns nil when there is no active pane, the plugin doesn't claim the key,
// or the key has no encoding in keyToBytes.
//
// The linear scan over RawKeys is intentional: lists are tiny in practice
// (≤5 entries), and the loader caps len(RawKeys) at load time so a hostile
// TOML cannot turn this into a per-keystroke hot path.
func (m Model) tryPluginRawKey(key string, keyMsg tea.KeyPressMsg) []byte {
	// Guard against zero-value Model{} (which is the shape used in unit tests
	// where the registry isn't wired). Production always sets pluginRegistry
	// in NewModel, so this branch is purely defensive.
	if m.pluginRegistry == nil {
		return nil
	}
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	paneType := pane.Type
	if paneType == "" {
		paneType = "terminal" // legacy panes without an explicit type
	}
	p := m.pluginRegistry.Get(paneType)
	if p == nil {
		return nil
	}
	for _, rk := range p.Command.RawKeys {
		if rk == key {
			return keyToBytes(keyMsg)
		}
	}
	return nil
}

// paneInput is one ordered chunk of PTY-bound input for a pane. Both the pane
// and its OWNING DAEMON are resolved synchronously on the Update goroutine at
// enqueue time. The pane, so a later active-pane change cannot misroute
// already-typed bytes; the dest, because destOfPane walks m.projects, which the
// Update goroutine rebuilds on every workspace broadcast — resolving it on the
// forwarder goroutine would be a data race, and a stale answer would type into
// another machine's pane.
type paneInput struct {
	dest   string
	paneID string
	data   []byte
}

// inputForwardBuffer bounds the ordered input queue between the Update loop and
// inputForwarder. Generous because the forwarder normally drains far faster
// than a human types — the buffer only absorbs brief bursts (e.g. a fast
// key-repeat).
//
// client.Send is no longer strictly non-blocking: it waits up to
// ipc.clientSendTimeout for room on the conn's critical queue before declaring
// the peer wedged. That wait is what sizes this buffer's worst case — see
// enqueueInput, which blocks when the buffer is full.
const inputForwardBuffer = 1024

// forwardInputBytes queues keystroke bytes for the active pane's PTY.
//
// It returns a nil tea.Cmd on purpose, and that is the whole fix. This used to
// return a Cmd that did the send inside it; Bubble Tea runs every Cmd on its own
// goroutine with no inter-Cmd ordering (tea.go handleCommands: go func(){
// p.Send(cmd()) }), so one goroutine per keystroke raced to the socket. The
// window is normally nanoseconds, but under scheduler starvation it widens to
// milliseconds and adjacent keys swap — typing "image containers" arrives as
// "iamg ecotniaesnr", the same characters in the wrong order. A Cmd buys nothing
// here — the enqueue below is a channel send, and the one goroutine draining it
// is where any waiting belongs — and it costs ordering.
func (m Model) forwardInputBytes(data []byte) tea.Cmd {
	if len(data) == 0 {
		// Bare modifiers and unencodable keys produce no PTY bytes — skip the
		// enqueue and the useless zero-length frame. (Live callers already
		// pre-filter nil, but this keeps the entry point self-defending.)
		return nil
	}
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	m.enqueueKeyInput(pane.ID, data)
	return nil
}

// enqueueInput hands ordered PTY-input bytes to inputForwarder. EVERY producer
// of MsgPaneInput goes through here — keystrokes, wheel notches and paste all
// land on the same PTY stdin, so a direct send from any one of them could
// overtake bytes still queued from another.
//
// When the forwarder channel is absent — unit tests construct Model literally,
// and there is a brief pre-Init window — it falls back to a direct synchronous
// send, which also preserves order because the caller is single-threaded. Both
// paths fix wire order on the calling goroutine.
//
// The channel send blocks if the 1024-deep buffer ever fills. That is by design:
// dropping a keystroke silently corrupts the very input stream this whole change
// exists to keep correct, so we prefer momentary backpressure over loss.
//
// The drainer cannot die — forwardOne recovers from any panic — but it CAN
// park: client.Send waits up to ipc.clientSendTimeout for room on the conn's
// critical queue before it gives up and closes the link. So a full buffer is
// reachable in one case, a peer wedged for that long while 1024 further inputs
// arrive, and the cost is that this call blocks the Update goroutine until the
// timeout fires. That bound is the reason the timeout exists and is measured in
// seconds rather than deferred to sendLoop's 30 s write deadline: past the
// timeout the conn closes, every queued send fails instantly, and the drain
// completes.
//
// CONTRACT: data must not be mutated after the call. Every producer allocates a
// fresh slice (keyToBytes, wheelForwardSeq, pastePayload), and the forwarder
// marshals it on its own goroutine.
func (m Model) enqueueInput(paneID string, data []byte) {
	if len(data) == 0 || paneID == "" {
		return
	}
	dest := m.destOfPane(paneID)
	// PTY-bound bytes for a destination that is DOWN are dropped here rather
	// than queued, and this is the only place that can do it.
	//
	// freezeInput is bounded now (reconnectFreezeWindow), which is right for
	// keys the CLIENT consumes — navigation, the sidebar, the project switcher —
	// and wrong for bytes headed at a PTY. The queue is why: enqueueInput hands
	// the entry to inputForwarder, which resolves the CONNECTION later, and
	// Router.Send looks up r.conns[dest] at SEND time. So an entry still in the
	// channel when finishReconnect swaps the conn in is delivered to the
	// REPLACEMENT — bytes typed at a host that was offline landing in the live
	// agent session that came back, which is the precise hazard the freeze was
	// built to prevent and the one case releasing the freeze reopened.
	//
	// Gated on `active` rather than on freezesInput: a parked link is down too,
	// and past the freeze window the ladder is still climbing. Dropping is
	// consistent with what already happens further down — Router.Send discards a
	// frame for a dest it has no conn for — it just happens before the bytes can
	// outlive the outage.
	//
	// Navigation is unaffected: it never reaches this function. Everything here
	// is bytes for a child process, by construction — the four producers are
	// keystroke forwarding, wheel notches and the two paste paths.
	if m.linkOf(dest).active {
		return
	}
	// A viewer types into nothing; dropping here keeps the bytes off the
	// input queue as well as off the wire.
	if m.destReadOnly(dest) {
		return
	}
	if m.inputCh == nil {
		m.sendPaneInput(dest, paneID, data)
		return
	}
	m.inputCh <- paneInput{dest: dest, paneID: paneID, data: data}
}

// enqueueKeyInput is the entry point for KEY-originated input — typed
// keystrokes (forwardInputBytes) and both paste paths (sendClipboardToPane,
// sendClipboardToPaneID). Paste counts as a key here (spec §8.1): it is the
// same user action the guard protects, delivered as one chunk instead of one
// byte at a time. Mouse-originated input (a wheel notch, sendInputToPane)
// must never call this — it goes straight to enqueueInput, because a remote
// tab switch says nothing about where the pointer is now.
//
// The guard only RETARGETS the pane id; dest is still resolved by
// enqueueInput's own destOfPane(paneID) for whichever id wins here, exactly
// as today.
func (m Model) enqueueKeyInput(paneID string, data []byte) {
	m.enqueueInput(m.guardedInputTarget(paneID), data)
}

// retireTypingGuard ends the typing guard at once. The guard is for keys typed
// straight through a remote switch; the moment this client's own user picks a
// tab, a project or a pane, what they type next is meant for that choice, and
// redirecting it to the pane they left would put it somewhere they are no
// longer looking.
func (m *Model) retireTypingGuard() {
	m.guardPaneID = ""
	m.remoteSwitchAt = time.Time{}
}

// localFocusKey names where this client's keystrokes go without the guard:
// the active project, its active tab and that tab's input pane. The typing
// guard compares it across one key press to tell a key that navigated from one
// that was typed.
type localFocusKey struct {
	dest, project, tab, pane string
}

func (m Model) localFocus() localFocusKey {
	var k localFocusKey
	if p := m.cur(); p != nil {
		k.dest, k.project = p.Dest, p.ID
	}
	if tab := m.activeTabModel(); tab != nil {
		k.tab, k.pane = tab.ID, tabInputPaneID(tab)
	}
	return k
}

// guardedInputTarget applies the typing guard (spec §8.1): within
// remoteSwitchGuardWindow of a remote tab switch, key-originated input still
// goes to guardPaneID — the pane the user was mid-keystroke in — rather than
// wherever the remote switch moved focus. It falls through to paneID once the
// window has elapsed or the guarded pane no longer exists (closed, moved,
// destroyed — there is nowhere left to redirect to).
func (m Model) guardedInputTarget(paneID string) string {
	if m.guardPaneID == "" {
		return paneID
	}
	if m.clock().Sub(m.remoteSwitchAt) >= remoteSwitchGuardWindow {
		return paneID
	}
	if pane, _, _ := m.findPaneAndTab(m.guardPaneID); pane == nil {
		return paneID
	}
	return m.guardPaneID
}

// guardedInputPane resolves the PaneModel a keystroke or paste should
// actually reach — guardedInputTarget's id, looked up live — for callers that
// must act on the pane OBJECT itself rather than just its id: ResetScroll,
// answerBlockedByInput, interruptWorkingPane, and pastePayload's bracketed-
// paste encoding. Encoding or answering against the PRE-redirect pane while
// the bytes themselves go to the guarded one credits and decodes for the
// wrong pane — an unbracketed multi-line paste sent to a plain shell, say,
// because it was encoded against a claude-code pane's bracketed-paste mode.
// Returns from unchanged (including nil) when there is nothing to redirect
// to, so callers can keep using their existing nil check.
func (m Model) guardedInputPane(from *PaneModel) *PaneModel {
	if from == nil {
		return nil
	}
	targetID := m.guardedInputTarget(from.ID)
	if targetID == from.ID {
		return from
	}
	if pane, _, _ := m.findPaneAndTab(targetID); pane != nil {
		return pane
	}
	return from
}

// sendPaneInput marshals and sends one MsgPaneInput frame to an ALREADY-RESOLVED
// destination. It deliberately takes dest rather than calling sendForPane: the
// forwarder goroutine must not walk m.projects (see paneInput). client.Send is
// non-blocking (the frame is queued on the conn's own send buffer), so this
// never stalls its caller.
func (m Model) sendPaneInput(dest, paneID string, data []byte) {
	msg, err := ipc.NewMessage(ipc.MsgPaneInput, ipc.PaneInputPayload{
		PaneID: paneID,
		Data:   data,
	})
	if err != nil {
		log.Printf("pane input encode: %v", err)
		return
	}
	if err := m.sendForDest(dest, msg); err != nil {
		log.Printf("pane input send: %v", err)
	}
}

// inputForwarder drains the ordered input queue and forwards each entry in FIFO
// order. A single goroutine draining one channel means typed order is wire order.
//
// Lifecycle: started once in Init, stopped via StopInputForwarder on TUI exit
// (after tea.Program.Run returns, when the Update goroutine is gone). This
// matches the codebase's other connection-lifetime goroutines (idleChecker,
// hookEventsWatcher). The select over inputDone gives it the explicit shutdown
// path go-conventions wants; inputCh itself is never closed (the Update
// goroutine may still reference it, so closing would risk a send-on-closed
// panic) — closing inputDone is the clean stop signal instead.
// On stop it DRAINS what is already queued before returning. A bare return
// would silently discard input the Update goroutine had already accepted —
// exactly the loss enqueueInput blocks to avoid, reintroduced at exit. Draining
// is safe and terminates because StopInputForwarder runs after tea.Program.Run
// returns, so the Update goroutine is gone and the queue can only shrink; the
// non-blocking default is what stops a late tea.Cmd from holding shutdown open.
//
// The drain is needed even though inputDone is checked in the same select:
// with both cases ready, Go picks pseudo-randomly, so entries would be dropped
// only sometimes — the worst kind of loss to diagnose.
func (m Model) inputForwarder() {
	// Announce that the queue has reached the socket. StopInputForwarder waits
	// on this before the caller closes the client — signalling the drain
	// without awaiting it just moves the loss one layer down, from an
	// undrained channel to frames discarded by a closed connection.
	defer func() {
		if m.inputIdle != nil {
			close(m.inputIdle)
		}
	}()
	for {
		select {
		case <-m.inputDone:
			for {
				select {
				case in := <-m.inputCh:
					m.forwardOne(in)
				default:
					return
				}
			}
		case in := <-m.inputCh:
			m.forwardOne(in)
		}
	}
}

// forwardOne sends a single queued entry, isolating each send in its own recover
// scope. Without this, a panic anywhere under sendPaneInput would kill the sole
// drainer; the 1024 buffer would then fill and every subsequent keystroke would
// deadlock the blocking enqueue in Update — a silent, total input freeze.
// Recovering per-entry keeps the drainer immortal.
func (m Model) forwardOne(in paneInput) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("inputForwarder: recovered forwarding to pane %s: %v", in.paneID, r)
		}
	}()
	m.sendPaneInput(in.dest, in.paneID, in.data)
}

// inputDrainTimeout bounds how long TUI exit waits for queued input to reach
// the socket, so a stalled drain degrades to "exit anyway, having said so"
// instead of a TUI that will not quit.
//
// It is deliberately SHORTER than ipc.clientSendTimeout, so a peer wedged at
// exit is a bounded wait here rather than a bounded wait there: one parked
// client.Send can now exceed this on its own, and the log line that follows is
// then accurate rather than alarming. Exit is the one path where out-waiting
// the user is worse than losing the tail of a queue nobody will type into
// again.
const inputDrainTimeout = 2 * time.Second

// StopInputForwarder stops inputForwarder and WAITS for it to finish draining.
//
// The wait is the point. Closing inputDone only asks the forwarder to drain;
// the caller then closes the IPC client, and a connection closed mid-drain
// discards whatever had not yet been written — the same lost keystrokes, one
// layer further down. Blocking here is safe because it runs after
// tea.Program.Run returns: the Update goroutine is gone, so nothing can add to
// the queue and the drain is bounded by what is already in it.
//
// Safe to call once. No-op when the channels were never created (tests that
// construct Model literally). Wired from main.go's TUI-exit path, ahead of the
// client close.
func (m Model) StopInputForwarder() {
	if m.inputDone == nil {
		return
	}
	close(m.inputDone)
	if m.inputIdle == nil {
		return // no forwarder was started; nothing to wait for
	}
	select {
	case <-m.inputIdle:
	case <-time.After(inputDrainTimeout):
		log.Printf("inputForwarder: drain did not finish within %s — %d queued entries may not have been sent",
			inputDrainTimeout, len(m.inputCh))
	}
}

// clipboardReadText and clipboardReadImage indirect over the clipboard package
// so the paste flow can be exercised hermetically in tests (the real readers
// touch the OS clipboard). Production leaves them at the package functions.
var (
	clipboardReadText  = clipboard.Read
	clipboardReadImage = clipboard.ReadImage
	// clipboardWriteText is the pane-copy writer, indirected for the same
	// reason: a test can then read what a copy PRODUCED through Update.
	clipboardWriteText = clipboard.Write
)

func (m Model) pasteClipboard() tea.Cmd {
	// Bind the destination pane HERE — this runs on the Update goroutine, at
	// the moment the user asked to paste. See clipboardPastedMsg.
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	paneID := pane.ID
	// Read here, with the pane: an sbx pane gets its image through the daemon
	// (paste_image.go), because a path on this machine names nothing in the VM.
	inSbx := pane.SandboxKind == sandboxKindSbx
	// The host too, and here rather than later: see sandboxImagePasteMsg.dest.
	paneDest := m.destOfPane(paneID)
	return func() tea.Msg {
		logger.Debug("pasteClipboard: invoked")
		// Try text first. If text is non-empty, paste it as-is. Otherwise
		// fall through to image — this works around claude-code's broken
		// Windows clipboard image reader (anthropics/claude-code#32791) by
		// reading the image ourselves, saving it as a PNG under
		// config.PasteDir(), and pasting the absolute path so any PTY tool
		// can pick it up via its file-reading tools.
		text, textErr := clipboardReadText() // text-only error is non-fatal — fall through
		logger.Debug("pasteClipboard: clipboard.Read() text_len=%d err=%v", len(text), textErr)
		if text == "" && inSbx {
			png, err := clipboardReadImage()
			if err == nil && len(png) > 0 {
				return sandboxImagePasteMsg{paneID: paneID, dest: paneDest, png: png}
			}
			if err != nil && !errors.Is(err, clipboard.ErrNoImage) {
				log.Printf("clipboard image: read failed: %v", err)
			}
			return clipboardPastedMsg{paneID: paneID, passthrough: true}
		}
		if text == "" {
			logger.Debug("pasteClipboard: text empty, attempting image fallback")
			if path, ok := m.tryPasteClipboardImage(); ok {
				logger.Debug("pasteClipboard: image fallback succeeded, path=%q", path)
				text = path
			} else {
				logger.Debug("pasteClipboard: image fallback returned no path")
			}
		}
		if text == "" {
			// Nothing Quil can paste. Hand the key to the app instead of
			// swallowing it — see clipboardPastedMsg.passthrough.
			logger.Debug("pasteClipboard: nothing to paste, passing Ctrl+V through to pane %s", paneID)
			return clipboardPastedMsg{paneID: paneID, passthrough: true}
		}
		// Hand the text back to Update rather than writing to the pane here.
		// Resolving the pane, wrapping the payload and enqueueing all read
		// Model state and must happen on the Update goroutine — see
		// clipboardPastedMsg.
		logger.Debug("pasteClipboard: read %d bytes for pane %s, handing to Update", len(text), paneID)
		return clipboardPastedMsg{text: text, paneID: paneID}
	}
}

// tryPasteClipboardImage attempts to read an image from the system clipboard,
// save it as a PNG under config.PasteDir(), and return the absolute path of
// the saved file. Returns ("", false) when no image is available or any step
// fails — the caller falls back to its existing text-paste path.
//
// This is the proxy that works around the broken claude-code clipboard image
// reader on Windows (anthropics/claude-code#32791), and on macOS/Linux the
// fact that Quil takes Ctrl+V before the pane's app sees it (#261): Quil
// grabs the image from the OS clipboard itself, drops it in a known location,
// and types the path into the PTY. Any AI tool with file-reading tools can
// then pick it up.
func (m Model) tryPasteClipboardImage() (string, bool) {
	pngBytes, err := clipboardReadImage()
	if err != nil {
		if !errors.Is(err, clipboard.ErrNoImage) {
			log.Printf("clipboard image: read failed: %v", err)
		}
		return "", false
	}
	if len(pngBytes) == 0 {
		return "", false
	}

	dir := config.PasteDir()
	// 0o700 — only the owner can list / read pasted screenshots. They may
	// contain sensitive material (passwords visible on screen, source code,
	// etc.) so we deliberately don't share with other local users.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("clipboard image: mkdir %q: %v", dir, err)
		return "", false
	}
	// Filename uses a timestamp + 8-byte random suffix so:
	//  - concurrent pastes can't collide,
	//  - a co-tenant on a Unix box (where the parent dir might be world-
	//    traversable through the user's home permissions) can't enumerate
	//    or guess the filename to read recently-pasted screenshots.
	now := time.Now()
	suffixBytes := make([]byte, 8)
	if _, rerr := crand.Read(suffixBytes); rerr != nil {
		// Cryptographic randomness is on every supported platform; if it
		// somehow fails, refuse to write rather than fall back to a
		// predictable name.
		log.Printf("clipboard image: rand: %v", rerr)
		return "", false
	}
	name := fmt.Sprintf("quil-paste-%s-%s.png",
		now.Format("20060102-150405"), hex.EncodeToString(suffixBytes))
	abs := filepath.Join(dir, name)

	// 0o600 — file inherits owner-only access from the directory above. We
	// belt-and-braces it on the file too in case the umask is permissive
	// or the directory was pre-existing with looser bits.
	if err := os.WriteFile(abs, pngBytes, 0o600); err != nil {
		log.Printf("clipboard image: write %s: %v", abs, err)
		return "", false
	}
	log.Printf("clipboard image: pasted %d bytes → %s", len(pngBytes), abs)
	return abs, true
}

func (m Model) pasteToDialog() tea.Cmd {
	return func() tea.Msg {
		text, err := clipboard.Read()
		if err != nil {
			log.Printf("clipboard read for dialog: %v", err)
			return nil
		}
		if text == "" {
			return nil
		}
		return dialogPasteMsg(text)
	}
}

// doubleClickWindow is the longest gap between two presses on the same cell
// that still counts as a double-click (the Windows default).
const doubleClickWindow = 500 * time.Millisecond

// clickNow is the clock double-click detection reads; a package var so tests
// can pin it.
var clickNow = time.Now

// registerClick records a left press and returns its place in a run of
// presses on the same cell, each within doubleClickWindow of the last:
// 1 single, 2 double (word), 3 triple (sentence). A triple ends the run, so a
// fourth press starts over rather than reading as another triple.
func (m *Model) registerClick(x, y int) int {
	now := clickNow()
	chained := m.clickCount > 0 && x == m.lastClickX && y == m.lastClickY &&
		now.Sub(m.lastClickAt) <= doubleClickWindow
	if chained {
		m.clickCount++
	} else {
		m.clickCount = 1
	}
	m.lastClickAt, m.lastClickX, m.lastClickY = now, x, y
	count := m.clickCount
	if count >= 3 {
		m.clickCount = 0
	}
	return count
}

// selectWordAt selects the word under the screen cell (x, y) in the pane
// beneath it. Reports false, leaving no selection, when the cell is not on a
// word.
func (m *Model) selectWordAt(x, y int) bool {
	sel, pane := m.selectionCellAt(x, y)
	if sel == nil {
		return false
	}
	start, end, ok := wordBoundsAt(pane, sel.Anchor.Line, sel.Anchor.Col)
	if !ok {
		m.selection = nil
		return false
	}
	sel.Anchor.Col, sel.Cursor.Col = start, end
	return true
}

// selectSentenceAt selects the sentence under the screen cell (x, y),
// following it across wrapped rows. Reports false, leaving no selection,
// when the cell is on a blank row.
func (m *Model) selectSentenceAt(x, y int) bool {
	sel, pane := m.selectionCellAt(x, y)
	if sel == nil {
		return false
	}
	from, to, ok := sentenceAt(pane, sel.Anchor)
	if !ok {
		m.selection = nil
		return false
	}
	sel.Anchor, sel.Cursor = from, to
	return true
}

// selectionCellAt sets m.selection to the single cell under (x, y) and
// returns it with its pane, or (nil, nil) when (x, y) is on no pane. A
// zero-length drag from (x, y) to itself resolves the cell through the same
// mapping a drag uses — focus, notes and preview layouts included.
func (m *Model) selectionCellAt(x, y int) (*Selection, *PaneModel) {
	tab := m.activeTabModel()
	if tab == nil || tab.Root == nil {
		return nil, nil
	}
	m.mouseStartX, m.mouseStartY = x, y
	m.updateMouseSelection(tab, x, y, m.height-chromeHeight)
	if m.selection == nil {
		return nil, nil
	}
	pane := m.activePaneByID(m.selection.PaneID)
	if pane == nil {
		m.selection = nil
		return nil, nil
	}
	return m.selection, pane
}

func (m *Model) updateMouseSelection(tab *TabModel, curX, curY, tabH int) {
	if tab.Root == nil {
		return
	}

	var pane *PaneModel
	var ox, oy int

	if tab.FocusMode() {
		// Focus mode: active pane fills entire tab, tree splits don't apply.
		// ox is the pane's screen-absolute left edge, which is where the
		// project sidebar ends (see the PaneRect origin contract above
		// activePaneRectFocus) — mouseStartX/curX below are screen columns,
		// so a 0 here would shear every selection right by the sidebar width.
		pane = tab.ActivePaneModel()
		if pane == nil {
			return
		}
		ox = m.projectSidebarWidth()
		oy = 1 // tab bar
	} else {
		startRect := tab.Root.FindPaneRectAt(m.mouseStartX, m.mouseStartY, m.projectSidebarWidth(), 1, m.paneAreaWidth(), tabH)
		if startRect == nil {
			return
		}
		pane = startRect.Pane
		ox = startRect.OX
		oy = startRect.OY
	}

	// Wide-canvas preview panes have no 1:1 grid mapping — the visible rows
	// are wrapped/cropped segments of a wider emulator. Map both endpoints
	// through the layout inverse instead of the raw screen mapping below.
	if pane.previewMode() {
		startCol, startLine, _ := pane.previewPosAt(m.mouseStartX-ox-1, m.mouseStartY-oy-1)
		curCol, curLine, _ := pane.previewPosAt(curX-ox-1, curY-oy-1)
		m.selection = &Selection{
			PaneID: pane.ID,
			Anchor: SelectionAnchor{Col: startCol, Line: startLine},
			Cursor: SelectionAnchor{Col: curCol, Line: curLine},
		}
		return
	}

	sbLen := pane.vt.ScrollbackLen()

	// Convert start screen coords to pane-local
	startCol := m.mouseStartX - ox - 1
	startRow := m.mouseStartY - oy - 1
	startLine := sbLen - pane.scrollBack + startRow

	// Convert current screen coords to pane-local (clamp to same pane)
	curCol := curX - ox - 1
	curRow := curY - oy - 1
	curLine := sbLen - pane.scrollBack + curRow

	// Clamp
	w := pane.vt.Width()
	h := pane.vt.Height()
	if startCol < 0 {
		startCol = 0
	}
	if startCol >= w {
		startCol = w - 1
	}
	if curCol < 0 {
		curCol = 0
	}
	if curCol >= w {
		curCol = w - 1
	}
	if startLine < 0 {
		startLine = 0
	}
	if curLine < 0 {
		curLine = 0
	}
	maxLine := sbLen + h - 1
	if startLine > maxLine {
		startLine = maxLine
	}
	if curLine > maxLine {
		curLine = maxLine
	}

	m.selection = &Selection{
		PaneID: pane.ID,
		Anchor: SelectionAnchor{Col: startCol, Line: startLine},
		Cursor: SelectionAnchor{Col: curCol, Line: curLine},
	}
}

// isSelectionExtendKey returns true for the exact set of shift-modified
// keys handleSelectionKey knows how to extend a selection with. Any other
// shift-modified key (shift+tab, shift+enter, shift+F*, etc.) must bypass
// the selection handler so it can reach plugin raw-key handling and the
// PTY — otherwise typing those in a claude-code or shell pane silently
// does nothing.
func isSelectionExtendKey(key string) bool {
	switch key {
	case "shift+left", "shift+right", "shift+up", "shift+down",
		"ctrl+shift+left", "ctrl+shift+right",
		"ctrl+alt+shift+left", "ctrl+alt+shift+right":
		return true
	}
	return false
}

func (m Model) handleSelectionKey(key string) (tea.Model, tea.Cmd) {
	tab := m.activeTabModel()
	if tab == nil {
		return m, nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return m, nil
	}
	// Keyboard selection is disabled in preview mode: stepping a caret by
	// logical lines through a wrapped/cropped view is disorienting when the
	// visual and absolute row grids don't match 1:1. Mouse selection IS
	// supported in preview — see updateMouseSelection, which maps through
	// previewPosAt instead of the raw screen grid used below.
	if pane.previewMode() {
		return m, nil
	}

	sbLen := pane.vt.ScrollbackLen()

	// Initialize selection at VT cursor position if not started
	if m.selection == nil {
		pos := pane.vt.CursorPosition()
		absLine := sbLen + pos.Y
		m.selection = &Selection{
			PaneID: pane.ID,
			Anchor: SelectionAnchor{Col: pos.X, Line: absLine},
			Cursor: SelectionAnchor{Col: pos.X, Line: absLine},
		}
	}

	cur := m.selection.Cursor
	maxLine := lastContentLine(pane)
	switch key {
	case "shift+right":
		cur.Col++
	case "shift+left":
		cur.Col--
	case "shift+down":
		cur.Line++
	case "shift+up":
		cur.Line--
	case "ctrl+shift+right":
		cur = selWordJump(pane, cur, 1, 1, maxLine)
	case "ctrl+shift+left":
		cur = selWordJump(pane, cur, -1, 1, maxLine)
	case "ctrl+alt+shift+right":
		cur = selWordJump(pane, cur, 1, 3, maxLine)
	case "ctrl+alt+shift+left":
		cur = selWordJump(pane, cur, -1, 3, maxLine)
	default:
		// Unknown shift combo — clear selection, don't forward
		m.selection = nil
		return m, nil
	}

	// Clamp vertical
	if cur.Line < 0 {
		cur.Line = 0
	}
	if cur.Line > maxLine {
		cur.Line = maxLine
	}

	// Wrap horizontal: if past end of line, move to start of next line;
	// if before start, move to end of previous line.
	endCol := lineContentEnd(pane, cur.Line)
	if cur.Col < 0 {
		// Wrap to previous line
		if cur.Line > 0 {
			cur.Line--
			prevEnd := lineContentEnd(pane, cur.Line)
			if prevEnd >= 0 {
				cur.Col = prevEnd
			} else {
				cur.Col = 0
			}
		} else {
			cur.Col = 0
		}
	} else if endCol >= 0 && cur.Col > endCol {
		// Wrap to next line
		if cur.Line < maxLine {
			cur.Line++
			cur.Col = 0
		} else {
			cur.Col = endCol
		}
	} else if endCol < 0 {
		// Empty line — try wrapping
		if cur.Col > 0 && cur.Line < maxLine {
			cur.Line++
			cur.Col = 0
		} else {
			cur.Col = 0
		}
	}

	// Calculate delta from previous cursor to new cursor
	prevCur := m.selection.Cursor
	m.selection.Cursor = cur
	m.selection.copied = false // the clipboard no longer holds what is selected

	// Move shell cursor horizontally when staying on the same line.
	// Cross-line selection is visual only — sending Up/Down to PTY
	// would trigger command history navigation.
	if cur.Line == prevCur.Line {
		colDelta := cur.Col - prevCur.Col
		if colDelta != 0 {
			var moveBytes []byte
			for i := 0; i < colDelta; i++ {
				moveBytes = append(moveBytes, "\x1b[C"...)
			}
			for i := 0; i > colDelta; i-- {
				moveBytes = append(moveBytes, "\x1b[D"...)
			}
			return m, m.forwardInputBytes(moveBytes)
		}
	}
	return m, nil
}

// sanitizeDialogInput strips control characters from text before inserting
// into dialog input fields. Prevents ANSI escapes, null bytes, and newlines
// from reaching form values that may be used as command arguments.
func sanitizeDialogInput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' || r >= ' ' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Bracketed paste markers (DECSET 2004): a wrapped paste arrives at the child
// app as a single paste event instead of a stream of typed characters.
const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// bracketedPaste wraps text in bracketed paste markers. Callers must only use
// it for panes whose app has enabled the mode (BracketedPasteEnabled) — apps
// that didn't ask for it would receive the markers as literal input.
func bracketedPaste(text string) []byte {
	// A payload containing the end marker would close the paste early and
	// hand the remainder to the child as typed input — the classic
	// bracketed-paste escape (a trailing \r would execute it in a shell).
	// Clipboard content is attacker-influenceable, so strip it.
	text = strings.ReplaceAll(text, pasteEnd, "")
	data := make([]byte, 0, len(text)+len(pasteStart)+len(pasteEnd))
	data = append(data, pasteStart...)
	data = append(data, text...)
	data = append(data, pasteEnd...)
	return data
}

// pastePayload encodes text for injection into pane's PTY: bracketed when the
// pane's app has enabled paste mode, raw bytes otherwise — the same decision a
// real terminal makes before bracketing a paste.
func pastePayload(pane *PaneModel, text string) []byte {
	if pane.BracketedPasteEnabled() {
		return bracketedPaste(text)
	}
	return []byte(text)
}

// sendInputToPane writes raw bytes to a specific pane's PTY stdin via IPC.
// Used to forward encoded mouse-wheel events to mouse-tracking apps.
func (m Model) sendInputToPane(paneID string, data []byte) {
	// A wheel notch is PTY input like any other — a tracking app reads it off
	// the same stdin as typed keys — so it rides the ordered queue rather than
	// going straight to the client, where it could overtake queued keystrokes.
	m.enqueueInput(paneID, data)
}

// sendClipboardToPane sends pasted text to the active pane as PTY input,
// re-wrapped in bracketed paste markers when the pane's app enabled the mode.
// tea.PasteMsg carries text from the outer terminal's bracketed paste, but
// those markers terminate at Bubble Tea — the program inside the pane never
// sees them. Without re-wrapping, that program treats the paste as ordinary
// keystrokes: interactive TUIs replay it character by character, and a
// multi-line paste into a shell executes every line but the last.
func (m Model) sendClipboardToPane(text string) {
	if text == "" {
		return
	}
	tab := m.activeTabModel()
	if tab == nil {
		return
	}
	// guardedInputPane, not ActivePaneModel directly: within the typing guard
	// window (spec §8.1) the paste is headed at guardPaneID, and encoding
	// against the wrong pane's bracketed-paste mode (pastePayload) sends an
	// unbracketed multi-line paste to a plain shell, or a bracketed one to an
	// app that never asked for it.
	pane := m.guardedInputPane(tab.ActivePaneModel())
	if pane == nil {
		return
	}
	// Pasted text is the user acting on the pane, so it answers a parked one
	// exactly as a typed key does.
	pane.answerBlockedByInput()
	m.enqueueKeyInput(pane.ID, pastePayload(pane, text))
}

// sendClipboardToPaneID pastes into a NAMED pane rather than whichever is
// active now. It backs the asynchronous clipboard path, where the target was
// bound when the user asked to paste and the read finished some time later —
// see clipboardPastedMsg.
//
// The lookup spans every project, not just the active one: switching projects
// during the read must not misdeliver the paste either. A pane that closed
// while the clipboard was being read simply drops the paste, which is the only
// honest option — there is no longer anywhere it was meant to go.
func (m Model) sendClipboardToPaneID(paneID, text string) {
	if text == "" || paneID == "" {
		return
	}
	bound, _, _ := m.findPaneAndTab(paneID)
	if bound == nil {
		logger.Debug("paste: pane %s vanished during the clipboard read — dropping", paneID)
		return
	}
	// The target was bound when the user asked to paste, so it need not be the
	// active pane any more — which is exactly why the answer is keyed to input
	// reaching a pane rather than to which pane holds focus. guardedInputPane
	// applies the SAME typing guard on top: the bound pane can itself be the
	// one a remote switch just moved away from.
	pane := m.guardedInputPane(bound)
	pane.answerBlockedByInput()
	m.enqueueKeyInput(pane.ID, pastePayload(pane, text))
}

// sendPasteKeyToPaneID forwards a raw Ctrl+V to the pane bound at paste time,
// for a paste Quil had nothing to deliver. It is a keystroke, not pasted text,
// so it is never wrapped in bracketed-paste markers.
func (m Model) sendPasteKeyToPaneID(paneID string) {
	if paneID == "" {
		return
	}
	bound, _, _ := m.findPaneAndTab(paneID)
	if bound == nil {
		return
	}
	pane := m.guardedInputPane(bound)
	pane.answerBlockedByInput()
	m.enqueueKeyInput(pane.ID, []byte(pasteKeyByte))
}

func keyToBytes(keyMsg tea.KeyPressMsg) []byte {
	s := keyMsg.String()

	switch s {
	case "enter":
		return []byte("\r")
	case "tab":
		return []byte("\t")
	case "shift+tab":
		// xterm CSI Z — Claude Code uses this to cycle modes (auto-accept,
		// plan, etc.). Without this mapping the key would be silently dropped.
		return []byte("\x1b[Z")
	case "backspace":
		return []byte{0x7f}
	case "alt+enter", "alt+tab", "alt+backspace":
		// Meta encoding for the single-byte special keys: ESC + the key's own
		// byte, which is what a terminal with Option/Alt-as-Meta sends and what
		// the decoder turned into these names. The printable Meta branch below
		// cannot reach them (Enter is 0x0d, not printable), so without these
		// cases they were dropped — and macOS Terminal.app sends the same bytes
		// for Shift+Enter as for Enter, leaving Option+Enter as the only chord
		// that inserts a newline in claude-code (#244). alt+backspace is bound
		// to pane.go_back by default and only lands here once unbound.
		return append([]byte{0x1b}, keyToBytes(tea.KeyPressMsg{Code: keyMsg.Code})...)
	case "space":
		return []byte(" ")
	case "esc":
		return []byte{0x1b}
	case "up":
		return []byte("\x1b[A")
	case "down":
		return []byte("\x1b[B")
	case "right":
		return []byte("\x1b[C")
	case "left":
		return []byte("\x1b[D")
	case "ctrl+right":
		return []byte("\x1b[1;5C") // word jump right
	case "ctrl+left":
		return []byte("\x1b[1;5D") // word jump left
	case "ctrl+alt+right":
		// 3-word jump: send word-jump 3 times
		return []byte("\x1b[1;5C\x1b[1;5C\x1b[1;5C")
	case "ctrl+alt+left":
		return []byte("\x1b[1;5D\x1b[1;5D\x1b[1;5D")
	case "delete":
		return []byte("\x1b[3~")
	case "home":
		return []byte("\x1b[H")
	case "end":
		return []byte("\x1b[F")
	case "pgup":
		return []byte("\x1b[5~")
	case "pgdown":
		return []byte("\x1b[6~")
	case "insert":
		return []byte("\x1b[2~")
	case "f1":
		return []byte("\x1bOP")
	case "f2":
		return []byte("\x1bOQ")
	case "f3":
		return []byte("\x1bOR")
	case "f4":
		return []byte("\x1bOS")
	case "f5":
		return []byte("\x1b[15~")
	case "f6":
		return []byte("\x1b[17~")
	case "f7":
		return []byte("\x1b[18~")
	case "f8":
		return []byte("\x1b[19~")
	case "f9":
		return []byte("\x1b[20~")
	case "f10":
		return []byte("\x1b[21~")
	case "f11":
		return []byte("\x1b[23~")
	case "f12":
		return []byte("\x1b[24~")
	}

	// Ctrl+letter → raw control character (0x01-0x1a)
	if len(s) == 6 && s[:5] == "ctrl+" {
		ch := s[5]
		if ch >= 'a' && ch <= 'z' {
			return []byte{ch - 'a' + 1}
		}
	}

	// Alt/Meta + printable key → ESC-prefixed byte (Meta encoding). Terminals
	// send Meta this way, and readline / claude-code bind ESC-b / ESC-f to
	// backward-word / forward-word. macOS Terminal.app with "Use Option as Meta
	// key" delivers Option+b / Option+f (a common word-jump setup) as alt+b /
	// alt+f — which otherwise fall through here and get dropped (no Text on a
	// modified key). Require Alt WITHOUT Ctrl (Ctrl+Alt combos have explicit
	// cases above), and only printable ASCII (special keys are named cases).
	// Prefer Text (carries the shifted glyph, e.g. Alt+Shift+B → "B") and fall
	// back to Code (a bare modified key like Alt+B has empty Text).
	if keyMsg.Mod.Contains(tea.ModAlt) && !keyMsg.Mod.Contains(tea.ModCtrl) {
		if t := keyMsg.Text; len(t) == 1 && t[0] >= 0x20 && t[0] <= 0x7e {
			return []byte{0x1b, t[0]}
		}
		if r := keyMsg.Code; r >= 0x20 && r <= 0x7e {
			return []byte{0x1b, byte(r)}
		}
	}

	// Printable text — handles single ASCII, multi-byte UTF-8, and multi-rune IME input.
	if keyMsg.Text != "" {
		return []byte(keyMsg.Text)
	}

	return nil
}

// terminalPaintable reports whether the terminal has reported a geometry the
// TUI is willing to paint. View() draws "Terminal too small" below
// minTermWidth x minTermHeight and renders no panes at all, so a pane size
// derived from a smaller geometry describes nothing that is on screen.
//
// It gates every pane resize this client produces — resizeAllPanes,
// diffResizes and overlayResizeCmd, batched into MsgResizePanes — and it has
// to sit at those fan-outs rather than further down, because by the time a
// size reaches the wire the degenerate case is indistinguishable from a
// legal one: paneVTSize floors both dimensions
// at 1 on purpose, since a genuinely narrow SPLIT pane needs that floor. A
// client started with no console attached (`quil.exe --version` from a
// non-interactive shell) is reported by Bubble Tea as 1x1, and the fan-out then
// reflowed every PTY in the workspace to one column, permanently re-wrapping
// each child's whole transcript. Seen twice in production against a 48-tab
// workspace — `attach: client connected (1x1), tabs=48` in quild.log.
//
// Withholding the resize is safe in both directions. The panes keep the last
// size a paintable terminal produced — the daemon's same-size guard makes a
// suppressed send free — and when a usable geometry arrives the ordinary
// fan-out runs: diffResizes returns before it marks sizedOnce, so every pane is
// still owed its first-resize kick.
// Pointer receiver so a caller in a per-tab loop does not copy the whole Model
// on every iteration — overlayResizeCmd runs once per tab per broadcast.
func (m *Model) terminalPaintable() bool {
	return m.width >= minTermWidth && m.height >= minTermHeight
}

// clientGeometryCmd reports this client's own RAW window size to every
// connected destination (§3.5's MsgClientGeometry) — 0x0 when
// !terminalPaintable(), matching attachMessage's own zero-below-the-floor
// rule, and the true m.width/m.height otherwise, never a pane or a rect. It
// keeps a destination's master-eligibility test (and clientSize, the default
// size for a new pane) current between broadcasts, in particular a MASTER
// whose window shrinks below the paintable floor: that daemon must see this
// arrive so it can hand off at once, per D4/Review-Focus-1.
//
// Connections are resolved HERE, on the Update goroutine — Router.Conns()
// walks its own lock, so this is not required for safety, but every other
// "resolve destinations, then send inside the Cmd" site in this file does it
// this way, and a fire-and-forget geometry report is not the place to invent
// a second convention.
func (m Model) clientGeometryCmd() tea.Cmd {
	cols, rows := m.width, m.height
	if !m.terminalPaintable() {
		cols, rows = 0, 0
	}
	var conns []Client
	if r, ok := m.client.(*Router); ok {
		// Straight to each conn, past Router.Send — so past its rights gate
		// too, which is why a read-only destination is skipped here.
		for _, dest := range r.Dests() {
			if !m.destReadOnly(dest) {
				conns = append(conns, r.Conn(dest))
			}
		}
	} else if m.client != nil {
		conns = []Client{m.client}
	}
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgClientGeometry, ipc.ClientGeometryPayload{Cols: cols, Rows: rows})
		if err != nil {
			return nil
		}
		for _, c := range conns {
			if c == nil {
				continue
			}
			if err := c.Send(msg); err != nil {
				log.Printf("client_geometry: send: %v", err)
			}
		}
		return nil
	}
}

// sendTakeControl asks dest's daemon to make this client the size master at
// once (D6). Fire-and-forget: MsgTakeControl carries no payload, and the
// daemon either promotes an eligible, attached sender or logs and ignores an
// ineligible one — there is nothing for the client to wait on, and the next
// broadcast is what tells it whether the request took.
// takeControl is the key and palette entry point: a viewer cannot be master.
func (m *Model) takeControl() tea.Cmd {
	if m.destRefusal(m.rightsDest()) != "" {
		return m.refuseDest(m.rightsDest())
	}
	return m.sendTakeControl(m.activeDest())
}

func (m Model) sendTakeControl(dest string) tea.Cmd {
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgTakeControl, nil)
		if err != nil {
			return nil
		}
		if err := m.sendForDest(dest, msg); err != nil {
			log.Printf("take control: send: %v", err)
		}
		return nil
	}
}

// resizeAllPanes walks the projects rather than allTabs() so each pane's
// message can carry its own daemon: this is a broadcast over EVERY project, so
// the active dest would be the right answer for at most one of them.
//
// Every destination's panes are batched into ONE MsgResizePanes frame rather
// than one MsgResizePane per pane: a window resize or a split-drag release
// across dozens of panes must not put one must-deliver frame per pane on a
// follower's 64-slot queue (spec §4.1's "at most one frame per applied resize
// per follower" bound assumes the master itself never sent more than one
// batch to begin with).
//
// A FOLLOWER destination sends nothing at all — see isFollower. The master
// already owns every pane's size there, and this client's own idea of what
// size a pane should be is stale by construction once someone else is master.
func (m Model) resizeAllPanes() tea.Cmd {
	if !m.terminalPaintable() {
		return nil // see terminalPaintable
	}
	// Computed HERE, on the Update goroutine, and handed to the closure as a
	// plain local map — never read live from inside the closure. Every
	// tea.Cmd Bubble Tea returns runs on its OWN goroutine, concurrently with
	// whatever Update call comes next, and m.sizeMaster is a map MUTATED IN
	// PLACE by applyWorkspaceState (m.sizeMaster[dest] = state.SizeMaster),
	// never reassigned wholesale — so a later isFollower read from inside the
	// closure races that write. Go's runtime treats a concurrent map
	// read/write as a fatal error, not merely a -race finding: it can crash
	// the TUI outright. batches is allocated fresh by this call and shared
	// with nobody, so the closure reading it from another goroutine is safe.
	batches := make(map[string][]ipc.ResizePanePayload)
	for _, proj := range m.projects {
		if m.isFollower(proj.Dest) {
			continue
		}
		for _, tab := range proj.tabs {
			if tab.Root == nil {
				continue
			}
			for _, pane := range tab.Leaves() {
				// paneVTSize keeps the PTY in lockstep with the VT: rect
				// size for normal panes, tab canvas for wide-canvas panes.
				// The daemon drops exact duplicates (same-size guard).
				// pane.NativeW comes from the same resize pass that sized
				// the VT, so the mode this reproduces cannot disagree with
				// the one already applied.
				cols, rows := paneVTSize(pane.WideCanvas, pane.MinNativeCols, pane.Width, pane.Height, pane.NativeW, tab.CanvasW, tab.CanvasH)
				batches[proj.Dest] = append(batches[proj.Dest], ipc.ResizePanePayload{
					PaneID: pane.ID,
					Cols:   uint16(cols),
					Rows:   uint16(rows),
				})
			}
		}
	}
	return func() tea.Msg {
		for dest, panes := range batches {
			msg, err := ipc.NewMessage(ipc.MsgResizePanes, ipc.ResizePanesPayload{Panes: panes})
			if err != nil {
				continue
			}
			m.sendForDest(dest, msg)
		}
		return nil
	}
}

func (m Model) updatePane(paneID, name string) tea.Cmd {
	return func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgUpdatePane, ipc.UpdatePanePayload{
			PaneID: paneID,
			Name:   name,
		})
		m.sendForPane(paneID, msg)
		return nil
	}
}

func (m Model) updatePaneCWD(paneID, cwd string) tea.Cmd {
	return func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgUpdatePane, ipc.UpdatePanePayload{
			PaneID: paneID,
			CWD:    cwd,
		})
		m.sendForPane(paneID, msg)
		return nil
	}
}

// toggleActivePaneMute flips the muted flag on the currently-focused pane and
// sends the update to the daemon. The daemon is the source of truth — it
// echoes the new state back via the next workspace_state broadcast and the
// pane border's `[muted]` chip updates from there. No-op if no active pane.
func (m *Model) toggleActivePaneMute() tea.Cmd {
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	if m.destRefusal(tab.Dest) != "" {
		return m.refuseDest(tab.Dest)
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	next := !pane.Muted
	paneID := pane.ID
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgUpdatePane, ipc.UpdatePanePayload{
			PaneID: paneID,
			Muted:  &next,
		})
		if err != nil {
			log.Printf("toggleActivePaneMute build msg: %v", err)
			return nil
		}
		if err := m.sendForPane(paneID, msg); err != nil {
			log.Printf("toggleActivePaneMute send: %v", err)
		}
		return nil
	}
}

// sendPinnedAttention makes the daemon the authority on a pane's attention
// pin. Takes the target value rather than toggling, because both callers
// already know it: the context menu's Mark/Unmark row flips, and Clear
// attention only ever clears.
//
// The destination is resolved HERE, on the Update goroutine, and the closure
// gets a plain string. Its siblings all call sendForPane inside the Cmd, which
// walks m.projects → tabs → the layout tree off-goroutine while rebuildTabs
// mutates the same pointers on every workspace_state — the hazard the pane-input
// pipeline invariant in .claude/CLAUDE.md names ("resolving it off-goroutine is
// a race AND a stale answer"). Resolving it first costs nothing and is the only
// difference from toggleActivePaneMute worth having.
//
// Strict, unlike those siblings: Router.Send DROPS a message for a dest it has
// no conn for and returns nil, which is right for the bulk iterators it was
// written for and wrong here. This is a one-shot the user asked for, and the
// pin is the one flag whose entire selling point is that it survives — a mark
// that silently did not take is invisible until the user goes looking for it
// next week. There is no dialog to surface it in from a context menu, so the
// failure is named in the log rather than swallowed as success.
// sendMarkedForDeletion is sendPinnedAttention for the deletion mark, and it
// is a separate function rather than a shared one taking a field selector for
// the reason the daemon keeps the two flags apart: they are opposite claims,
// and a single helper would invite a call site to pass the wrong one.
//
// Everything sendPinnedAttention's comment says applies unchanged: the
// destination is resolved HERE on the Update goroutine, and the send is STRICT
// because a mark that silently did not take is invisible until the user goes
// looking for it — which for this mark is by definition later, on a pane they
// have stopped watching.
func (m Model) sendMarkedForDeletion(paneID string, marked bool) tea.Cmd {
	if paneID == "" {
		return nil
	}
	dest := m.destOfPane(paneID)
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgUpdatePane, ipc.UpdatePanePayload{
			PaneID:            paneID,
			MarkedForDeletion: &marked,
		})
		if err != nil {
			log.Printf("sendMarkedForDeletion build msg: %v", err)
			return nil
		}
		if err := m.sendForDestStrict(dest, msg); err != nil {
			log.Printf("sendMarkedForDeletion: marked=%v for pane %s did not reach dest %q: %v",
				marked, paneID, dest, err)
		}
		return nil
	}
}

func (m Model) sendPinnedAttention(paneID string, pinned bool) tea.Cmd {
	if paneID == "" {
		return nil
	}
	dest := m.destOfPane(paneID)
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgUpdatePane, ipc.UpdatePanePayload{
			PaneID:          paneID,
			PinnedAttention: &pinned,
		})
		if err != nil {
			log.Printf("sendPinnedAttention build msg: %v", err)
			return nil
		}
		if err := m.sendForDestStrict(dest, msg); err != nil {
			log.Printf("sendPinnedAttention: pin=%v for pane %s did not reach dest %q: %v",
				pinned, paneID, dest, err)
		}
		return nil
	}
}

// toggleActivePaneEager flips the eager-restore flag on the focused pane and
// sends the daemon the authoritative update; the eager state updates from the
// next workspace_state broadcast. No-op if no active pane.
func (m *Model) toggleActivePaneEager() tea.Cmd {
	tab := m.activeTabModel()
	if tab == nil {
		return nil
	}
	if m.destRefusal(tab.Dest) != "" {
		return m.refuseDest(tab.Dest)
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return nil
	}
	next := !pane.Eager
	paneID := pane.ID
	return func() tea.Msg {
		msg, err := ipc.NewMessage(ipc.MsgUpdatePane, ipc.UpdatePanePayload{
			PaneID: paneID,
			Eager:  &next,
		})
		if err != nil {
			log.Printf("toggleActivePaneEager build msg: %v", err)
			return nil
		}
		if err := m.sendForPane(paneID, msg); err != nil {
			log.Printf("toggleActivePaneEager send: %v", err)
		}
		return nil
	}
}

// layoutSend and resizeSend are one decided frame each. The decision runs on
// the Update goroutine and the command only ships the result — it reads
// m.projects and the tab trees, which Update rebuilds on every broadcast, so
// deciding inside the command would read state that is being replaced.
type layoutSend struct {
	dest    string
	tabID   string
	data    json.RawMessage
	baseRev uint64 // the revision the tree was built on (layoutsync.go)
}

type resizeSend struct {
	dest   string
	paneID string
	cols   uint16
	rows   uint16
}

// sizedKey scopes a sizedOnce entry to its owning destination. NUL separates
// the halves because it cannot occur in either a dest or a pane id, so no pair
// of distinct inputs can collide on one key.
func sizedKey(dest, paneID string) string { return dest + "\x00" + paneID }

// clearSizedOnceForDest drops every sizedOnce entry recorded for dest — used
// when this client becomes dest's size master (applyWorkspaceState), so the
// first-resize kick resizeAllPanes/diffResizes rely on is owed again for
// every one of dest's panes, exactly as a reattach re-arms it
// (armReattachReset).
func (m *Model) clearSizedOnceForDest(dest string) {
	prefix := dest + "\x00"
	for key := range m.sizedOnce {
		if strings.HasPrefix(key, prefix) {
			delete(m.sizedOnce, key)
		}
	}
}

// hasProjectForDest reports whether any project belongs to dest.
func (m *Model) hasProjectForDest(dest string) bool {
	for _, proj := range m.projects {
		if proj.Dest == dest {
			return true
		}
	}
	return false
}

// diffResizes decides which panes need a resize pushed after a broadcast.
// See Model.sizedOnce for why the first send per pane is never suppressed.
func (m *Model) diffResizes(state WorkspaceStateMsg) []resizeSend {
	// A broadcast whose dest matches no project means every resize below is
	// silently skipped, and the failure has no other symptom: panes keep a
	// stale PTY width, and nothing logs. The invariant holds structurally
	// today — ProjectModel.Dest is only ever assigned from a broadcast's own
	// dest — so this line exists to make a future break greppable rather than
	// a multi-hour hunt.
	if len(m.projects) > 0 && !m.hasProjectForDest(state.Dest) {
		log.Printf("apply: broadcast dest %q matches no project — no resize "+
			"will be sent for it", state.Dest)
	}
	// Ahead of every sizedOnce write, so the first-resize kick each pane is
	// owed survives until the terminal is paintable again. See terminalPaintable.
	if !m.terminalPaintable() {
		return nil
	}
	// A follower sends nothing for this destination, and — unlike the pending
	// branch below — marks nothing in sizedOnce either: the whole function is
	// scoped to state.Dest (every project this loop can reach has
	// proj.Dest == state.Dest), so one check here covers it. Leaving sizedOnce
	// untouched means a later election that hands this client the master role
	// still owes every pane its first-resize kick, exactly as if it had never
	// been diffed at all.
	if m.isFollower(state.Dest) {
		return nil
	}
	type size struct {
		cols, rows uint16
		pending    bool
	}
	stored := make(map[string]size, len(state.Panes))
	for _, pi := range state.Panes {
		stored[pi.ID] = size{cols: pi.Cols, rows: pi.Rows, pending: pi.Pending}
	}
	if m.sizedOnce == nil {
		m.sizedOnce = make(map[string]bool)
	}
	var out []resizeSend
	for _, proj := range m.projects {
		if proj.Dest != state.Dest {
			continue
		}
		for _, tab := range proj.tabs {
			if tab.Root == nil {
				continue
			}
			for _, pane := range tab.Leaves() {
				known := stored[pane.ID]
				// A deferred pane has no PTY, and handleResizePane returns
				// early on a nil one WITHOUT recording the size — so the
				// daemon's reported cols/rows never move however many resizes
				// we send, the diff never agrees, and the pane is re-sent on
				// every broadcast. Under lazy restore that is most of the
				// workspace. Left unmarked deliberately: the broadcast that
				// reports it spawned is the first one that can size it.
				if known.pending {
					continue
				}
				c, r := paneVTSize(pane.WideCanvas, pane.MinNativeCols,
					pane.Width, pane.Height, pane.NativeW, tab.CanvasW, tab.CanvasH)
				cols, rows := uint16(c), uint16(r)
				// A daemon that has never applied a size reports 0, which no
				// computed size can equal — paneVTSize floors both dimensions
				// at 1 — so that case needs no separate term.
				if m.sizedOnce[sizedKey(proj.Dest, pane.ID)] && known.cols == cols && known.rows == rows {
					continue
				}
				// Marked before the send rather than after it: the send rides a
				// tea.Cmd and reports nothing back. A frame dropped for an
				// unreachable dest therefore costs this pane its first-resize
				// kick until the next reattach — acceptable because the daemon
				// fires its own resizeKick on the pane's first PTY output.
				m.sizedOnce[sizedKey(proj.Dest, pane.ID)] = true
				out = append(out, resizeSend{dest: proj.Dest, paneID: pane.ID, cols: cols, rows: rows})
			}
		}
	}
	return out
}

// sendDiffedLayouts ships an already-decided layout list, each write carrying
// the revision it was built on so the daemon can refuse a stale one.
func (m Model) sendDiffedLayouts(items []layoutSend) tea.Cmd {
	if len(items) == 0 {
		return nil
	}
	return func() tea.Msg {
		for _, it := range items {
			base := it.baseRev
			msg, err := ipc.NewMessage(ipc.MsgUpdateLayout, ipc.UpdateLayoutPayload{
				TabID:   it.tabID,
				Layout:  it.data,
				BaseRev: &base,
			})
			if err != nil {
				continue
			}
			m.sendForDest(it.dest, msg)
		}
		return nil
	}
}

// sendDiffedResizes ships an already-decided resize list, batched into one
// MsgResizePanes per destination — diffResizes can name several panes across
// one broadcast, and each must reach its daemon as a single must-deliver
// frame rather than one per pane (see resizeAllPanes' doc comment for why).
func (m Model) sendDiffedResizes(items []resizeSend) tea.Cmd {
	if len(items) == 0 {
		return nil
	}
	return func() tea.Msg {
		batches := make(map[string][]ipc.ResizePanePayload, len(items))
		for _, it := range items {
			batches[it.dest] = append(batches[it.dest], ipc.ResizePanePayload{
				PaneID: it.paneID,
				Cols:   it.cols,
				Rows:   it.rows,
			})
		}
		for dest, panes := range batches {
			msg, err := ipc.NewMessage(ipc.MsgResizePanes, ipc.ResizePanesPayload{Panes: panes})
			if err != nil {
				continue
			}
			m.sendForDest(dest, msg)
		}
		return nil
	}
}
