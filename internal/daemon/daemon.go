package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"regexp"

	"github.com/artyomsv/quil/internal/claudehook"
	"github.com/artyomsv/quil/internal/clientauth"
	"github.com/artyomsv/quil/internal/codexhook"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/gitworktree"
	"github.com/artyomsv/quil/internal/hookevents"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/logger"
	memreport "github.com/artyomsv/quil/internal/memreport"
	"github.com/artyomsv/quil/internal/opencodehook"
	"github.com/artyomsv/quil/internal/panehistory"
	"github.com/artyomsv/quil/internal/persist"
	"github.com/artyomsv/quil/internal/plugin"
	apty "github.com/artyomsv/quil/internal/pty"
	"github.com/artyomsv/quil/internal/ringbuf"
	"github.com/artyomsv/quil/internal/sandbox"
	"github.com/artyomsv/quil/internal/shellinit"
	"github.com/artyomsv/quil/internal/version"
	"github.com/artyomsv/quil/internal/winjob"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
)

// oscBellRe matches OSC sequences terminated by BEL (\x07), e.g., \x1b]0;title\x07.
// Used to strip these before bell detection so OSC terminators aren't treated as bells.
var oscBellRe = regexp.MustCompile(`\x1b\][^\x07]*\x07`)

// inServiceSessionFn is a test seam over winjob.InServiceSession.
var inServiceSessionFn = winjob.InServiceSession

type Daemon struct {
	cfg          config.Config
	server       *ipc.Server
	session      *SessionManager
	registry     *plugin.Registry
	shellPool    *warmShellPool // nil until Start() builds it from the fully-loaded registry.
	shutdown     chan struct{}
	shutdownOnce sync.Once
	stopOnce     sync.Once
	snapshotCh   chan struct{} // buffered channel for snapshot requests
	restored     bool          // true if workspace was loaded from disk
	events       *eventQueue   // notification center event queue
	// tasks is the pane-to-pane task registry (task.go). Built lazily through
	// tasksRegistry so the hand-built daemons in tests need no setup.
	tasks     *taskRegistry
	tasksOnce sync.Once
	// updateSkips is the plugin update Not-now store (updateskip.go), loaded
	// on first use through pluginUpdateSkips like tasks.
	updateSkips     *updateSkips
	updateSkipsOnce sync.Once
	// latestTags caches offer_update's GitHub answers (pluginlines.go); the
	// zero value is ready. pluginUpdate is that machinery's configuration —
	// endpoint and timeouts — set by New; a hand-built daemon's zero value
	// reads as the defaults (pluginUpdateCfg).
	latestTags   latestTagCache
	pluginUpdate pluginUpdateConfig
	// parkedWaits counts the live parked wait_task goroutines, so a test can
	// see them end when their conn closes.
	parkedWaits atomic.Int32
	gitCache    *gitCache // per-checkout branch/worktree/divergence, refreshed on a ticker
	// agentWT records worktrees and branches that appear while agents run
	// (agentwt.go). Nil until Start; every method is nil-safe.
	agentWT *agentWTStore
	// claudeForms remembers, per claude binary, whether it reads the exec form
	// of a hook (claude_hookform.go). The zero value is ready to use.
	claudeForms claudeHookForms
	// Single-flight slots for the cleanup view's facts and act requests
	// (agentwt_ipc.go), each on its own worker.
	agentWTFacting atomic.Bool
	agentWTActing  atomic.Bool
	// Last attached terminal size, used before a client can resize a new pane.
	clientSize atomic.Pointer[terminalSize]

	memReport *memreport.Collector
	// procReport enumerates per-pane process trees, and runs ONLY while a
	// client keeps asking for them. See procGateWindow.
	procReport *procCollector
	// startedAt is when this daemon process began, for its own uptime row.
	startedAt time.Time
	// limited is true when this daemon runs in session 0 (Windows): no saved
	// credentials, no visible windows. Set once in New from InServiceSession
	// and read-only afterwards, so no lock guards it.
	limited bool
	// runID is new per daemon process; every state frame carries it so a
	// client can tell a restart (rev starts again at 1) from a stale frame.
	runID string
	// stateMu makes "read every state field, then take the next rev" one
	// step, so rev order equals content order across concurrent builders —
	// the size master and client count are read OUTSIDE SnapshotState.
	stateMu  sync.Mutex
	stateRev uint64
	// killRunning single-flights the kill handler's worker goroutine. A client
	// looping the message would otherwise stack goroutines each running a full
	// process enumeration.
	killRunning atomic.Bool
	// syncSlot is held by session sync's one running set-up, test or off, and
	// syncSave by the part of it that writes to this disk (sync_setup.go).
	syncSlot chan struct{}
	syncSave chan struct{}
	// hellos records which conns identified themselves as quil processes.
	hellos      *helloRegistry
	collectorWG sync.WaitGroup
	// createWG counts the create workers goCreateWorker starts: the worktree
	// checkouts and template creations that spawn a pane after the request
	// has been answered. Nothing in the daemon waits on it. Tests do, before
	// they restore a package seam (newSessionFn) such a worker still reads.
	createWG sync.WaitGroup

	// snapGens records, per pane, the OutputBuf generation captured by the
	// last buffer flush. Equal generation ⇒ identical contents ⇒ the on-disk
	// file already matches and the write is skipped. Only touched inside
	// snapshot(), which is serialized (debounce loop, then the final flush
	// after the loop exits) — no lock needed.
	snapGens map[string]uint64

	// hookIngester translates hookevents.Payload (from spool reads / future
	// IPC submissions) into PaneEvents via emitHookEvent. Lazily initialised
	// in Start once the events dir is ready; nil before Start.
	hookIngester *hookevents.Ingester
	// hookSpool reads $QUIL_HOME/events/<paneID>.jsonl appended by the
	// Claude .sh / opencode .js hook scripts. Polled by hookEventsWatcher
	// every 200 ms while the daemon runs.
	hookSpool *hookevents.Spool

	// spoolFwd moves a sandbox pane's hook events out of its own tree and
	// into the directory hookSpool scans. Spool reads one flat directory and
	// cannot see a per-pane subtree, and the per-pane subtree is what keeps
	// one sandboxed agent out of every other pane's data.
	spoolFwd *spoolForwarder

	// lastSnapshotDone is the last completed snapshot(), as a MONOTONIC
	// duration since d.startedAt, biased by +1 so that 0 keeps meaning "no
	// snapshot yet". The snapshot loop is the daemon's liveness canary — it
	// acquires the same locks (sm.mu, per-pane PluginMu) every wedge so far
	// has parked on. snapshotWatchdog dumps all goroutine stacks when this
	// goes stale.
	//
	// It is NOT a wall-clock instant, deliberately. A wall-clock delta counts
	// time the machine spent asleep, during which no ticker fires and no
	// snapshot can complete — so a laptop closed for 10 minutes was
	// indistinguishable from a daemon wedged for 10 minutes, and the watchdog
	// dumped every goroutine in the process to the log on the strength of it
	// (#221, macOS). Go's monotonic clock stops across suspend on darwin and
	// windows, which is exactly the reading this wants.
	lastSnapshotDone atomic.Int64

	// updateMu guards updateInfo, the currently-announced newer release
	// (nil = up to date). updateStaging is the single-flight guard for the
	// download/stage pipeline (daily tick vs on-demand request).
	updateMu      sync.Mutex
	updateInfo    *ipc.UpdateInfo
	updateStaging atomic.Bool

	// updateChecking is the single-flight guard for the check-only refresh
	// (MsgUpdateCheckReq, fired when a client opens its About dialog). It is
	// deliberately NOT updateStaging: a client opens About and then presses
	// the update row, so the two fire back to back by design — one shared slot
	// would reject the stage exactly when it followed the check that motivated
	// it (the browseScanning/dirsChecking precedent).
	updateChecking atomic.Bool

	// updateOnDemand is the single-flight guard for MsgStageUpdateReq. Its own
	// slot, because the handler answers from disk (AlreadyStaged) BEFORE
	// reaching updateStaging's CAS, so that guard no longer bounds it — and
	// each unguarded request costs a GitHub call plus a full re-hash of both
	// staged binaries.
	updateOnDemand atomic.Bool

	// lastUpdateCheckAt paces client-driven release checks, in memory and
	// stamped on the ATTEMPT. The persisted LastCheckMs cannot serve: it is
	// only written after a SUCCESSFUL check, so a 403 from an exhausted quota
	// would leave it frozen and lift the limit exactly when it is needed.
	lastUpdateCheckAt atomic.Int64

	// updateStateMu serialises the read-modify-write of state.json now that
	// three paths write it (daily tick, check-only refresh, on-demand stage).
	// See mutateUpdateState.
	updateStateMu sync.Mutex

	// sessionScanning is the single-flight guard for the Claude session
	// listing (MsgClaudeSessionsReq). One scan reads up to 200 transcript
	// heads off disk — far more work than parsing the frame that requested
	// it — so an unguarded handler lets a looping client accumulate worker
	// goroutines until the daemon is starved.
	sessionScanning atomic.Bool

	// archiveBusy is the one slot for changing the session archive (archive,
	// restore, delete); archiveListing is the one for reading its list.
	archiveBusy    atomic.Bool
	archiveListing atomic.Bool
	// archiveStuck counts the work that outlived its deadline in a disk call
	// and gave its slot back (holdArchiveSlot). archiveReady closes when a crash's
	// leftovers are put right; nil in a daemon that was not started.
	// archiveWatch counts removeWhenResumed.
	archiveStuck atomic.Int32
	archiveReady chan struct{}
	archiveWatch sync.WaitGroup
	// archivedGens is the PTY run number each archived pane ended with.
	archivedGenMu sync.Mutex
	archivedGens  map[string]uint64
	// workspaceSaveMu makes "read the session, write workspace.json" one step,
	// so an older view never lands on top of a newer one (saveWorkspaceNow).
	workspaceSaveMu sync.Mutex

	// pasteCopying is the single-flight guard for paste_image_req: each copy
	// holds an image of up to ipc.MaxPasteImageBytes and two sbx calls, so
	// an unguarded handler would let a looping client stack them.
	pasteCopying atomic.Bool

	// sessionDetailReading is the single-flight guard for the per-session deep
	// read (MsgClaudeSessionDetailReq). Separate from sessionScanning on
	// purpose: sharing one slot would make opening the info panel fail
	// whenever a directory listing happened to be in flight, which is exactly
	// when the user opens it.
	sessionDetailReading atomic.Bool

	// browseScanning is the single-flight guard for the directory listing
	// (MsgBrowseDirReq). Its own slot for the same reason
	// sessionDetailReading has one: the setup dialog browses a directory and
	// then scans it for sessions, so sharing would make each step fail
	// whenever it followed the other closely enough.
	browseScanning atomic.Bool

	// gitDiscovering is the single-flight guard for git repo discovery
	// (MsgGitReposReq). Separate from browseScanning because the setup dialog
	// resolves a directory and then discovers repos inside it, so one shared
	// slot would make each step fail whenever it closely followed the other.
	gitDiscovering atomic.Bool

	// kubeDiscovering is the single-flight guard for kube context discovery
	// (MsgKubeCtxReq). Its own slot, not shared with gitDiscovering: a
	// discover="kube" plugin and a discover="git" one can be opened back to
	// back, and one guard would make each fail whenever it followed the other.
	kubeDiscovering atomic.Bool

	// dirsChecking is the single-flight guard for the recent-locations
	// existence check (MsgDirsExistReq). Its own slot rather than sharing
	// browseScanning, and the reason is timing rather than tidiness: that check
	// hands over to the directory browser when it gives up, the client gives up
	// after 8 s, and this slot is held for as long as the syscall really runs —
	// up to browseTimeout (10 s) when a stat parks on a dead mount. One shared
	// guard would make the handover's browse requests rejected by the very
	// request that just timed out, dead-ending the dialog in exactly the case
	// the bound exists for.
	dirsChecking atomic.Bool

	// worktreeScanning single-flights MsgWorktreeListReq. Its own slot — see
	// handleWorktreeListReq for why it is not browseScanning's.
	worktreeScanning atomic.Bool

	// worktreeStatusing single-flights MsgWorktreeStatusReq. Its own slot — see
	// beginWorktreeStatus for why it is not worktreeScanning's.
	worktreeStatusing atomic.Bool

	// worktreeAdding serialises worktree CREATION. Its own slot — see
	// beginWorktreeAdd for why it is not worktreeScanning — and it doubles as
	// the permit budget for that path: one add at a time daemon-wide means at
	// most one blocking-FS permit held for worktreeAddTimeout.
	worktreeAdding atomic.Bool

	// worktreeAddWaiters counts creates queued behind worktreeAdding
	// (waitWorktreeAdd), bounded by maxWorktreeAddWaiters.
	worktreeAddWaiters atomic.Int32

	// Timing for the worktree queue and the task start deadline. Set once in
	// New from the production constants and never written afterwards, so a
	// test shortens them on ITS daemon before using it instead of mutating
	// package state every other daemon shares.
	worktreeQueueWait time.Duration // defaultWorktreeAddQueueWait
	worktreeQueuePoll time.Duration // defaultWorktreeAddQueuePoll
	taskStartTimeout  time.Duration // defaultTaskStartTimeout

	// worktreeAddTab names the tab the single in-flight worktree add targets, or
	// nil. worktreeAdding (above) makes it single-valued. Set right after
	// beginWorktreeAdd succeeds, cleared in the same defer that ends it.
	worktreeAddTab atomic.Pointer[string]

	// sandboxCap caches the answer to "can this machine run a container".
	//
	// Not an atomic.Bool single-flight like the dialog RPCs above, because
	// this one CACHES: those reject a concurrent request outright, since a
	// second directory listing has nothing useful to say, whereas a second
	// capability request wants the same answer the first is already
	// fetching. See its own type for why that difference matters.
	sandboxCap sandboxCap

	// sandboxReg records which repository each sandbox pane wrote its
	// alternates line into. Teardown and the startup repair both need that
	// fact and neither can derive it: by teardown the worktree may be gone,
	// and a stale line makes every git command in the repository fail, so
	// knowing where to look is what separates a repair from the user editing
	// a file by hand.
	sandboxReg *sandboxRegistry

	// sandboxSignIn serialises the browser sign-in a sandbox pane starts on
	// the user's behalf. Daemon-wide: what it guards is one browser window and
	// one person's attention, not a per-pane resource.
	sandboxSignIn sandboxSignIn

	// sbxCap caches the answer to "can this machine run an sbx sandbox",
	// with the same single-flight and TTL as sandboxCap but its own probe.
	sbxCap     sandboxCap
	sbxCapOnce sync.Once
	// sbxLoginMu makes "no other pane is signing in, so start the sign-in
	// here" one step (sandbox_sbx_login.go). Taken before the pane's
	// lifecycleMu, never under it.
	sbxLoginMu sync.Mutex
	// sbxPrep serialises the creation of each named sbx sandbox: two panes
	// opened together on one profile must not both run `sbx env create`.
	sbxPrep sbxPrepare
	// sbxHookState records which sbx panes run claude with hooks and in
	// which shared tree (sandbox_sbx_hooks.go). Runtime only.
	sbxHookState sbxHookState
	// sbxStops counts the in-flight stops of closed sbx panes' agents, so
	// Stop can give them a moment before the daemon exits.
	sbxStops sync.WaitGroup

	// resumeClaimMu serializes the claim of a Claude session by a new pane.
	// The occupancy test and the write that acts on it must be one atomic
	// step: handleCreatePane runs on the requesting conn's dispatch
	// goroutine, so two clients creating panes for the same session would
	// otherwise both observe it free and both spawn `claude --resume` on one
	// transcript — the corruption this feature exists to prevent.
	resumeClaimMu sync.Mutex

	// overlayPolicyState holds the live overlay retention settings (idle
	// timeout, max live). Seeded from config at construction; F1 → Settings
	// pushes runtime updates via MsgOverlayPolicy without a daemon restart.
	overlayPolicyState overlayPolicyState

	// clients holds one record for each conn that has sent MsgAttach — the
	// clients, as distinct from every conn (see registerClient) — with the
	// size-master election over them (clients.go). Each record also carries
	// the set of overlay panes that client currently has ON SCREEN.
	//
	// Visibility is per client rather than one daemon-wide field because
	// otherwise whichever conn spoke last defines it: with two TUIs attached,
	// the second one merely switching tabs reports an overlay hidden while the
	// first has it on screen, and the sweep destroys a lazygit the user is
	// looking at five minutes later. An overlay is hidden only when NO client
	// claims it, which is also what makes a detached session fall out for free
	// — no clients, no claims, everything hidden.
	//
	// Written from each conn's own dispatch goroutine, the disconnect callback
	// and the grace timer, so it carries its own mutex: sm.mu is the wrong
	// lock here, since a reader parked behind an RWMutex writer is the failure
	// mode this package keeps being bitten by. Nothing that takes PluginMu may
	// be called while it is held, and nothing broadcasts while it is held.
	clients clientRegistry

	// broadcastMu guards the single in-flight timer requestBroadcast arms
	// (broadcast_coalesce.go), coalescing a burst of accepted layout writes
	// into one broadcastState() call. broadcastAfterFn is the same seam
	// shape as clientRegistry's afterFn — real time.AfterFunc from New(), a
	// fake that fires by hand in tests — kept as its own field rather than
	// reused because the two timers are armed and stopped independently
	// (Stop() calls both stopBroadcastCoalescer() and clients.stopTimer()).
	broadcastMu        sync.Mutex
	broadcastTimerStop func() bool
	broadcastAfterFn   func(time.Duration, func()) (stop func() bool)

	// attachNotifyHook, when set (tests only), runs in handleAttach just
	// before the other clients are told of the attach: a test holds it there
	// to let a second client attach in that gap. Atomic: a test sets it while
	// the server runs.
	attachNotifyHook atomic.Pointer[func()]

	// holds keeps each attaching conn's live pane output while its replay is
	// sent, keyed by conn (outputhold.go). holdMu is a leaf guarding it;
	// holdGate orders a flush's hold append and broadcast against a conn's
	// hold flag changing. Order: holdGate, then holdMu.
	holdGate sync.RWMutex
	holdMu   sync.Mutex
	holds    map[*ipc.Conn]*outputHold
	// holdCount is len(holds), written under holdGate (write) so a flush
	// holding it for read can skip holdMu when nothing is held.
	holdCount atomic.Int32
	// afterHoldOutput, beforeFinishHold and afterFlushPublish are test seams:
	// a flush calls the first between its hold append and its broadcast; the
	// release calls the second between seeing an empty batch and ending the
	// hold; a flush calls the third right after its OutputBuf write and
	// outPos advance, before its hold append. Set before any flush runs; nil
	// in production.
	afterHoldOutput   func(paneID string)
	beforeFinishHold  func(c *ipc.Conn)
	afterFlushPublish func(paneID string)
	// beforePTYResize is a test seam too: applyResizes calls it after a
	// pane's cursor tracker has the new size and before the PTY is resized,
	// with the pane's resizeMu held and its queryMu not. Nil in production.
	beforePTYResize func(pane *Pane)

	// tokens is tokens.json; audit is audit.log; auth is the TCP login state
	// and the tokenID → conns index (auth.go). tokens and audit are nil when
	// they could not be opened — then no TCP listener.
	tokens *clientauth.Store
	audit  *auditLog
	auth   authService

	// preLoginAudit caps audit lines about conns that have not logged in.
	preLoginAudit auditBudget
	// homeUnprotected: ProtectDir failed or refused (ipc.ErrNotQuilHome:
	// QUIL_HOME holds files quil did not write) at start, so no TCP listener.
	homeUnprotected bool
}

func New(cfg config.Config) *Daemon {
	// Buffer size: MaxLines * 512 bytes per line (generous for ANSI-rich output)
	bufSize := cfg.GhostBuffer.MaxLines * 512
	if bufSize <= 0 {
		bufSize = 500 * 512 // 256KB default
	}

	// The worktree safety checks bound their filesystem calls by the same
	// process-wide limit as every other blocking call here.
	gitworktree.SetFSPermits(claimBlockingFSCall, releaseBlockingFSCall)

	reg := plugin.NewRegistry()

	maxEvents := cfg.Notification.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 50
	}

	d := &Daemon{
		cfg:        cfg,
		session:    NewSessionManager(bufSize),
		registry:   reg,
		shutdown:   make(chan struct{}),
		snapshotCh: make(chan struct{}, 1),
		syncSlot:   make(chan struct{}, 1),
		syncSave:   make(chan struct{}, 1),
		events:     newEventQueue(maxEvents),
		gitCache:   newGitCache(),
		snapGens:   make(map[string]uint64),
		runID:      uuid.NewString(),

		worktreeQueueWait: defaultWorktreeAddQueueWait,
		worktreeQueuePoll: defaultWorktreeAddQueuePoll,
		taskStartTimeout:  defaultTaskStartTimeout,
	}
	d.pluginUpdate = defaultPluginUpdateConfig()
	d.limited = inServiceSessionFn()
	if d.limited {
		log.Printf("daemon: running in session 0 (limited: no saved credentials, windows opened by panes are invisible)")
	}
	d.sandboxReg = newSandboxRegistry(config.QuilDir())
	// Recorded for the resume path, which has no Daemon to ask. A pane's own
	// recorded choice overrides it (sharesClaudeConfig).
	setSharedClaudeConfigDefault(cfg.Sandbox.SharedClaudeConfig)
	d.spoolFwd = newSpoolForwarder()
	d.sandboxReg.load()
	d.memReport = memreport.NewCollector(d.session, 5*time.Second)
	d.procReport = newProcCollector(d.session, memreport.ProcRSSBatch)
	d.hellos = newHelloRegistry()
	d.clients.now = time.Now
	d.clients.afterFn = realAfterFunc
	d.clients.grace = cfg.Daemon.MasterGrace()
	d.clients.onChange = d.broadcastState
	// The PR probe's completion runs on its own goroutine, so it asks for its
	// own broadcast rather than riding the git tick's fingerprint check.
	d.gitCache.prEnabled = cfg.Daemon.PRStatus
	d.gitCache.onPRChange = d.broadcastState
	d.broadcastAfterFn = realAfterFunc
	d.startedAt = time.Now()
	// Clamped like a pushed policy: config.toml is hand-edited, so it can carry
	// exactly the values the IPC path is bounded against.
	d.overlayPolicyState.set(clampOverlayPolicy(ipc.OverlayPolicyPayload{
		IdleTimeoutMinutes: cfg.Overlay.IdleTimeoutMinutes,
		MaxLive:            cfg.Overlay.MaxLive,
	}))
	return d
}

func (d *Daemon) Start() error {
	quilDir := config.QuilDir()
	if err := probeExistingDaemon(config.SocketPath()); err != nil {
		return err
	}
	if err := os.MkdirAll(quilDir, 0700); err != nil {
		return fmt.Errorf("create quil dir: %w", err)
	}
	// Before the socket or any token/audit file exists: on Windows the
	// directory DACL is what every later file inherits at creation. Both
	// are warnings here; if the socket's own ACL then fails as well,
	// Server.Start reads this directory back and refuses to serve unless it
	// is owner-only, so the two guards cannot fail open together.
	if err := ipc.ProtectDir(quilDir); err != nil {
		log.Printf("warning: could not restrict %s to this account: %v", quilDir, err)
		// The local socket may still serve (Server.Start decides), but the
		// TCP listener does not: rotated audit.log archives and anything
		// else in the folder rely on the folder's inherited protection.
		d.homeUnprotected = true
	}
	if w, err := ipc.DirAccessWarning(quilDir); err != nil {
		log.Printf("warning: could not read the access list of %s: %v", quilDir, err)
	} else if w != "" {
		log.Printf("warning: %s", w)
	}

	if err := shellinit.EnsureInitDir(quilDir); err != nil {
		log.Printf("warning: failed to write shell init scripts: %v", err)
	}

	// Claude's hook is a native quild subcommand (see claudeHookSpawnPrep) —
	// no script files to write. OpenCode still ships an embedded JS plugin.
	if err := opencodehook.EnsureScripts(quilDir); err != nil {
		log.Printf("warning: failed to write opencode hook scripts: %v", err)
	}
	if err := os.MkdirAll(config.SessionsDir(), 0700); err != nil {
		log.Printf("warning: failed to create sessions dir: %v", err)
	}

	d.seedUpdateInfoFromState()
	// Read the Not-now file here, once, so the first update notice does not
	// do it on a pane's output path.
	d.pluginUpdateSkips()

	// Hook event ingest plumbing: spool reader + ingester (rate limit +
	// coalesce) feeding emitHookEvent. Init truncates stale spool files so
	// the daemon never replays notifications from a prior session.
	d.hookSpool = hookevents.NewSpool(config.EventsDir())
	if err := d.hookSpool.Init(); err != nil {
		log.Printf("warning: failed to init hook events spool: %v", err)
	}
	d.hookIngester = hookevents.NewIngester(d.emitHookEvent)
	// Before the watcher starts: it diverts worktree probes here.
	d.agentWT = newAgentWTStore(config.AgentWorktreesPath(), d.paneForAgentWT)
	d.agentWT.load()

	// Write default plugin TOML files if missing, then load all plugins
	if _, err := plugin.EnsureDefaultPlugins(config.PluginsDir()); err != nil {
		log.Printf("warning: failed to write default plugins: %v", err)
	}
	if err := d.registry.LoadFromDir(config.PluginsDir()); err != nil {
		log.Printf("warning: failed to load plugins: %v", err)
	}
	d.registry.DetectAvailability()

	d.shellPool = newShellPoolFor(d.cfg, d.registry)

	// Restore workspace from disk if available
	if err := d.restoreWorkspace(); err != nil {
		log.Printf("warning: failed to restore workspace: %v", err)
	}

	// Respawn panes for the restored workspace BEFORE the IPC server starts
	// listening. respawnPanes sets pane.Pending and the lazy-spawn path
	// (ensureTabSpawned → ensurePaneSpawned, reachable from a client's
	// MsgSwitchTab) decides on it under spawnMu. Doing all spawn/defer
	// decisions before any client can connect makes those writes happen-before
	// every possible concurrent reader — eliminating the data race and the logic
	// gap where a tab switched-to before its Pending flag was set wouldn't spawn.
	// respawnPanes only needs d.session + d.registry; emitEvent (via the
	// streamPTYOutput goroutine) guards on d.server != nil, so a not-yet-assigned
	// server is safe here.
	if d.restored {
		d.respawnPanes()
	}

	// Sandbox housekeeping, on a worker so a slow or absent Docker never
	// delays the socket. Both passes clean up after a daemon that did not
	// shut down cleanly: the repair strips alternates lines whose object
	// store is gone — which otherwise makes EVERY git command in that
	// repository fail — and the sweep reaps containers whose pane no longer
	// exists. Ordered repair-then-sweep because the sweep's teardown writes
	// to the same alternates files.
	go d.sandboxStartupHousekeeping()
	go d.harvestLoop()

	if err := d.initAuth(quilDir); err != nil {
		log.Printf("warning: %v — the TCP listener stays off", err)
	}

	d.recoverArchive()

	sockPath := config.SocketPath()
	d.server = ipc.NewServer(sockPath, d.handleMessage, d.onClientDisconnect)

	if err := d.server.Start(); err != nil {
		return fmt.Errorf("start IPC server: %w", err)
	}
	d.startConfiguredListener()

	go d.idleChecker()
	go d.updateChecker()
	go d.hookEventsWatcher()
	go d.gitWatcher()
	// Arm the liveness canary only once a first snapshot is plausible.
	d.markSnapshotDone()
	go d.snapshotWatchdog()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-d.shutdown
		cancel()
	}()
	d.collectorWG.Add(1)
	go func() {
		defer d.collectorWG.Done()
		d.memReport.Run(ctx)
	}()

	log.Printf("quild started, listening on %s", sockPath)
	return nil
}

func (d *Daemon) Wait() {
	// Periodic snapshot timer
	interval, err := time.ParseDuration(d.cfg.Daemon.SnapshotInterval)
	if err != nil {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Debounce timer for event-driven snapshot requests
	var debounceTimer *time.Timer
	debounceCh := make(chan struct{}, 1)

	for {
		select {
		case <-sigCh:
			log.Println("shutting down (signal)...")
			d.Stop()
			return
		case <-d.shutdown:
			log.Println("shutting down (IPC)...")
			d.Stop()
			return
		case <-ticker.C:
			// Periodic safety net MUST call snapshot() directly, not
			// requestSnapshot(). The debounce timer below resets on every
			// fresh request, so under sustained event traffic (resize spam,
			// MCP bursts, rapid PTY flushes) routing the ticker through the
			// debounced path would let the timer be perpetually rescheduled
			// and never fire — workspace.json would stop being flushed.
			// snapshot() is internally consistent (single SnapshotState),
			// so a coincidental overlap with the debounced path is wasteful
			// but correct: persist.Save uses atomic temp+rename.
			d.snapshot()
		case <-d.snapshotCh:
			// Debounce: collapse rapid requests into one snapshot after 500ms
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			debounceTimer = time.AfterFunc(500*time.Millisecond, func() {
				select {
				case debounceCh <- struct{}{}:
				default:
				}
			})
		case <-debounceCh:
			d.snapshot()
		}
	}
}

// refreshPluginStateFromHooks copies the SessionStart-hook-recorded
// session id for every claude-code and opencode pane into
// PluginState["session_id"] so the final on-disk snapshot carries the
// live, rotated id rather than the initial preassigned one.
//
// Normal operation never updates PluginState["session_id"]: the hook file
// at ~/.quil/sessions/<pane-id>.id is the authoritative source of truth
// and resumeTemplateFor reads it at restore time. But that one-way flow
// means workspace.json can drift after /clear, /resume, or compaction —
// and if the hook file is later lost, the fallback PluginState id is
// stale. Refreshing on shutdown closes that gap: workspace.json becomes
// self-sufficient. F1 → Stop daemon and signal-driven shutdowns both
// run through here.
//
// Concurrency contract: caller must have already stopped the IPC server
// and waited on collectorWG so no goroutine can create, destroy, or
// mutate panes. PluginMu is still taken per pane to keep the assignment
// race-free against any future call site that does run concurrently
// with the PTY output goroutine.
//
// Empty/error hook reads preserve the existing PluginState["session_id"]
// — clobbering it with "" would force the next restore to fall back to
// --continue even when a usable preassigned id is still on disk.
func (d *Daemon) refreshPluginStateFromHooks() {
	for _, tab := range d.session.Tabs() {
		for _, pane := range d.session.Panes(tab.ID) {
			var hookID, transcript string
			// opencode is tested FIRST. `switch pane.Type` was disjoint by
			// construction; a switch over predicates is not, and any plugin
			// file may legally set sessions = "claude" — including opencode's.
			// Naming the narrower plugin first keeps the arms mutually
			// exclusive for the shipped set however the TOML is edited.
			switch {
			case pane.Type == "opencode":
				if id, err := readOpencodeSessionIDFn(pane.ID); err == nil {
					hookID = id
				}
			case pane.Type == plugin.CodexPluginName:
				// Codex records id + rollout path as one unit, like Claude.
				if rec, err := readCodexSessionFn(pane.ID); err == nil {
					hookID, transcript = rec.ID, rec.TranscriptPath
				}
			case d.usesClaudeSessions(pane.Type):
				if rec, err := readHookSessionFn(pane.ID); err == nil {
					hookID, transcript = rec.ID, rec.TranscriptPath
				}
			default:
				continue
			}
			if hookID == "" {
				continue
			}
			pane.PluginMu.Lock()
			if pane.PluginState == nil {
				pane.PluginState = make(map[string]string)
			}
			pane.PluginState["session_id"] = hookID
			// The transcript path is stored as one unit with the id it belongs
			// to: only that pairing makes it evidence. A path left behind while
			// the id moves on would vouch for a transcript nobody checked, so an
			// id arriving without one drops the key rather than keeping the
			// previous session's. This is what lets a restore locate the session
			// after the hook file itself is lost — the path cannot be rebuilt
			// from the pane's CWD, which is the whole reason it is recorded.
			if transcript != "" {
				pane.PluginState["transcript_path"] = transcript
			} else {
				delete(pane.PluginState, "transcript_path")
			}
			// The hook has now confirmed this pane's own session, so the
			// creation-time resume target has served its only purpose: covering
			// the window before the first SessionStart hook fired. Retiring it
			// here keeps it from outliving that window — otherwise a pane that
			// resumed session X, then moved on via /clear, could be pulled back
			// into X by a later restore that finds no hook file. "The
			// conversation I cleared came back" is a surprise worth preventing.
			delete(pane.PluginState, "resume_session_id")
			pane.PluginMu.Unlock()
		}
	}
}

func (d *Daemon) Stop() {
	begun := time.Now()
	// Close shutdown channel first so every long-running goroutine
	// (idleChecker, memReport ctx bridge, sendGhostChunked, etc.) wakes up
	// and exits, regardless of whether MsgShutdown or a signal beat us here.
	d.shutdownOnce.Do(func() { close(d.shutdown) })
	d.stopOnce.Do(func() {
		// Stop the IPC server FIRST so no new client mutations can land
		// after the final snapshot — otherwise an IPC handler can ACK a
		// pane create/destroy to the client that the on-disk snapshot
		// has already missed.
		if d.server != nil {
			d.server.Stop()
		}
		// No client can attach any more, so nothing can re-arm it.
		d.clients.stopTimer()
		d.stopBroadcastCoalescer()
		d.collectorWG.Wait()
		// Pull the latest hook-recorded session ids into PluginState so
		// the final snapshot survives even if the hook files are lost.
		d.refreshPluginStateFromHooks()
		log.Print("daemon stopping, writing final snapshot...")
		d.snapshot()
		d.agentWT.close()
		// After the snapshot, which nothing may delay. Before the process ends,
		// so that a save which has started can finish.
		d.stopSync(begun)
		// Every conn's disconnect callback writes to the audit log (a
		// tcp_disconnect, or a login_failed from a check still in flight
		// when its conn was closed), so it closes only after they ran.
		if d.server != nil && !d.server.WaitConns(connDrainTimeout) {
			log.Printf("stop: some conn handlers had not returned after %v", connDrainTimeout)
		}
		d.closeAuth()
		// Sandbox panes, after the snapshot and before the PTY closes: the
		// harvest puts their commits in the repository while the containers
		// are still up, and the kill stops agents that would otherwise keep
		// running — unreachable, unstoppable, and still spending quota —
		// because killing the docker CLI does not stop its container.
		if ids := d.sandboxPaneIDs(); len(ids) > 0 {
			for _, id := range ids {
				d.harvestSandbox(id)
			}
			d.killSandboxContainers(ids)
		}
		d.shellPool.Stop()
		for _, tab := range d.session.Tabs() {
			for _, pane := range d.session.Panes(tab.ID) {
				pane.stopQueries() // ends the tracker's drain goroutine
				if pane.PTY != nil {
					pane.PTY.Close()
				}
			}
		}
		// Closing an sbx pane's PTY starts a stop of its agent inside the
		// VM; ending the host process alone leaves it running.
		d.waitSbxStops(sbxStopWait)
	})
}

// onClientDisconnect is ipc.Server's disconnect callback.
//
// handleConn's defer removes the disconnecting conn (removeConn) before
// invoking this, and the attached set is keyed on that same conn — so the state
// here is already exclusive of the client that just left.
//
// A client that sent MsgDetach first is already gone from the registry, so
// only a LOST link reaches the grace logic here.
//
// A disconnect caused by our own shutdown is not a lost link, and the record is
// kept. Stop closes every conn while the final snapshot runs, and dropping the
// records there would clear a lone master (nobody left to protect) before the
// snapshot writes size_master — so the restart would have no reserve.
func (d *Daemon) onClientDisconnect(conn *ipc.Conn) {
	if conn.Transport() == ipc.TransportTCP {
		d.onTCPDisconnect(conn)
		if conn.Auth() == nil {
			// It never logged in, so it never reached anything below: no
			// hold, no watcher, no attach, no hello. Returning here also keeps
			// an unauthenticated peer from requesting a snapshot per connect.
			return
		}
	}
	d.dropOutputHold(conn)
	d.requestSnapshot()
	d.events.RemoveWatchersByConn(conn)
	// A lost link always changes the attached count, whether or not the
	// master changed with it, so the other clients get one state frame.
	if !d.shuttingDown() && d.clients.lose(conn).any() {
		d.sendStateToOtherClients(conn, "lost link")
	}
	// Drop this conn's identity with it: the process it described is gone,
	// and a retained entry would be listed as running.
	d.hellos.forget(conn)
	if n := d.hideUnclaimedOverlays(time.Now()); n > 0 {
		log.Printf("overlay: %d marked hidden (no client has them on screen)", n)
	}
}

// requestSnapshot sends a non-blocking snapshot request to the event loop.
// The event loop debounces multiple requests and executes one snapshot.
func (d *Daemon) requestSnapshot() {
	select {
	case d.snapshotCh <- struct{}{}:
	default: // already pending
	}
}

// snapshot persists workspace state and ghost buffers to disk.
func (d *Daemon) snapshot() {
	start := time.Now()

	// Take ONE consistent view of the session and reuse it for both the
	// workspace JSON and the ghost-buffer flush. Calling SnapshotState
	// twice (once via buildWorkspaceState, once for the buffer loop)
	// allowed a pane create/destroy between the two calls to slip through
	// — the workspace.json said N panes while the buffer flush iterated
	// N±1, surfacing as the "snapshot pane count oscillation" bug.
	d.workspaceSaveMu.Lock()
	view, state := d.diskState()
	tabs, panesByTab := view.tabs, view.panesByTab
	err := persist.Save(config.WorkspacePath(), state)
	d.workspaceSaveMu.Unlock()
	if err != nil {
		log.Printf("snapshot workspace: %v", err)
	}

	bufDir := config.BufferDir()
	buffers := make(map[string][]byte)
	var activePaneIDs []string
	var totalBytes int

	for _, tab := range tabs {
		for _, pane := range panesByTab[tab.ID] {
			activePaneIDs = append(activePaneIDs, pane.ID)
			// Type and Overlay are PluginMu-protected (spawnRestoredPane
			// mutates Type on the lazy-spawn fallback path, handleCreatePane
			// sets Overlay post-publication, both concurrently with this
			// snapshot).
			pane.PluginMu.Lock()
			typ := pane.Type
			isOverlay := pane.Overlay
			pane.PluginMu.Unlock()
			// Overlay panes are ephemeral: never write their ghost buffer to
			// disk (they are excluded from workspace.json by design and must
			// not leave orphaned buffer files behind).
			if isOverlay {
				continue
			}
			// Skip ghost buffer save for plugins with GhostBuffer disabled
			if p := d.registry.Get(typ); p != nil && !p.Persistence.GhostBuffer {
				continue
			}
			if pane.OutputBuf != nil {
				gen := pane.OutputBuf.Gen()
				if prev, ok := d.snapGens[pane.ID]; ok && prev == gen {
					continue // unchanged since last flush — file already matches
				}
				if data := pane.OutputBuf.Bytes(); len(data) > 0 {
					buffers[pane.ID] = data
					totalBytes += len(data)
					d.snapGens[pane.ID] = gen
				}
			}
		}
	}

	// Prune generations of destroyed panes so the map tracks only live ones.
	// snapshot() is the sole reader/writer of snapGens (serialized), so this
	// sweep is race-free.
	live := make(map[string]bool, len(activePaneIDs))
	for _, id := range activePaneIDs {
		live[id] = true
	}
	for id := range d.snapGens {
		if !live[id] {
			delete(d.snapGens, id)
		}
	}

	if err := persist.SaveAllBuffers(bufDir, buffers); err != nil {
		log.Printf("snapshot buffers: %v", err)
	}
	if err := persist.CleanBuffers(bufDir, activePaneIDs); err != nil {
		log.Printf("clean buffers: %v", err)
	}

	log.Printf("snapshot: %d tabs, %d panes, %d buffers (%d bytes), took %v",
		len(tabs), len(activePaneIDs), len(buffers), totalBytes, time.Since(start).Round(time.Millisecond))
	d.markSnapshotDone()
}

// diskState is one view of the session and the form it is saved in.
func (d *Daemon) diskState() (sessionView, ipc.WorkspaceState) {
	view := d.session.SnapshotView()
	state := d.workspaceStateFromView(view, false)
	// Written here explicitly, because workspaceStateFromView leaves it out
	// (the broadcast adds its own in buildWorkspaceState): restoreWorkspace
	// turns it into a short reservation so the previous size master gets its
	// slot back after a restart, and the reattach resizes nothing.
	if id := d.masterID(); id != "" {
		state.SizeMaster = &id
	}
	return view, state
}

// saveWorkspaceNow writes workspace.json and flushes it to the disk before it
// returns, for a caller whose next step deletes what the old file still needs.
// Safe from any goroutine; ghost buffers are left to snapshot.
func (d *Daemon) saveWorkspaceNow() error {
	d.workspaceSaveMu.Lock()
	defer d.workspaceSaveMu.Unlock()
	_, state := d.diskState()
	if err := persist.Save(config.WorkspacePath(), state); err != nil {
		return err
	}
	return persist.Flush(config.WorkspacePath())
}

// markSnapshotDone records "a snapshot completed now" for snapshotWatchdog,
// on the monotonic clock. The +1 bias reserves 0 for "never" — the zero value
// of the atomic — which the watchdog tests for before it measures anything.
func (d *Daemon) markSnapshotDone() {
	d.lastSnapshotDone.Store(int64(time.Since(d.startedAt)) + 1)
}

// snapshotStale reports how long it has been since the last completed
// snapshot, and whether the canary is armed at all. ok is false before the
// first markSnapshotDone, when there is nothing to be late for.
//
// Split out of snapshotWatchdog so the arithmetic is reachable from a test
// without a running ticker: the defect being guarded against is a wall-clock
// subtraction, which no amount of test-side waiting can expose.
func (d *Daemon) snapshotStale() (time.Duration, bool) {
	last := d.lastSnapshotDone.Load()
	if last == 0 {
		return 0, false
	}
	// Both terms are monotonic durations since d.startedAt, so their
	// difference excludes any time the machine spent suspended.
	return time.Since(d.startedAt) - time.Duration(last-1), true
}

// snapshotWatchdog turns a wedged daemon into a diagnosable incident. The
// periodic snapshot runs every 30s on the Wait goroutine and takes the same
// locks every production wedge has parked on; if no snapshot completes for
// stallAfter, dump every goroutine stack to the log (throttled) so the
// blocking site is identifiable post-mortem instead of being lost in a
// silent freeze (incidents 2026-06-11/12: zero log evidence of the holder).
//
// Staleness is measured on the MONOTONIC clock (see lastSnapshotDone): a
// suspended machine is not a wedged daemon, and reporting one as the other
// costs a megabyte of goroutine dump and a false bug report (#221).
func (d *Daemon) snapshotWatchdog() {
	const (
		checkEvery = 30 * time.Second
		stallAfter = 2 * time.Minute
		dumpEvery  = 10 * time.Minute
	)
	var lastDump time.Time
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()
	for {
		select {
		case <-d.shutdown:
			return
		case <-ticker.C:
			stale, armed := d.snapshotStale()
			if !armed {
				continue
			}
			if stale < stallAfter || time.Since(lastDump) < dumpEvery {
				continue
			}
			lastDump = time.Now()
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			log.Printf("WATCHDOG: no snapshot completed for %v — daemon may be wedged; goroutine dump follows\n%s",
				stale.Round(time.Second), buf[:n])
		}
	}
}

// restoreWorkspace loads workspace state from disk.
func (d *Daemon) restoreWorkspace() error {
	wsPath := config.WorkspacePath()
	state, err := persist.Load(wsPath)
	if err != nil {
		return err
	}
	if state == nil {
		return nil // Fresh workspace
	}

	// A workspace snapshot written before projects existed has no "projects"
	// key (or an empty one — a snapshot built entirely from RestoreTab, which
	// never touches sm.projects, produces the same shape). Migrating in place
	// here means every tab's "project_id" is stamped by the time the restore
	// loop below reads it, exactly as a post-migration snapshot would have
	// written it directly.
	migrateToDefaultProject(state)

	log.Println("restoring workspace from disk...")

	activeTab, _ := state["active_tab"].(string)
	tabs, _ := state["tabs"].([]any)
	panes, _ := state["panes"].([]any)
	activeProject, _ := state["active_project"].(string)
	sizeMaster, _ := state["size_master"].(string)
	d.clients.reserveAfterRestart(sizeMaster)

	d.session.RestoreProjects(parseRestoredProjects(state["projects"]), activeProject)
	d.session.RestoreShared(stringList(state["groups"]), stringList(state["recent_cwds"]))

	// Build pane lookup
	panesByID := make(map[string]map[string]any, len(panes))
	for _, p := range panes {
		paneMap, ok := p.(map[string]any)
		if !ok {
			continue
		}
		id, _ := paneMap["id"].(string)
		if id != "" {
			panesByID[id] = paneMap
		}
	}

	bufDir := config.BufferDir()
	restoredPanes := 0

	// Restore tabs and panes
	for _, t := range tabs {
		tabMap, ok := t.(map[string]any)
		if !ok {
			continue
		}
		tabID, _ := tabMap["id"].(string)
		tabName, _ := tabMap["name"].(string)
		tabColor, _ := tabMap["color"].(string)
		if !isValidHexID(tabID, "tab-") {
			log.Printf("restore: skipping invalid tab ID: %q", tabID)
			continue
		}

		tab := &Tab{
			ID:    tabID,
			Name:  tabName,
			Color: tabColor,
		}
		// A rebuilt *Tab with an empty ProjectID makes DestroyTab's project
		// de-registration a silent no-op, leaving a dangling ID in
		// Project.TabIDs that only surfaces after this restart, when someone
		// closes the tab. migrateToDefaultProject above guarantees every tab
		// map carries "project_id" by the time this loop runs.
		tab.ProjectID, _ = tabMap["project_id"].(string)
		tab.TemplateLayout, _ = tabMap["template_layout"].(string)
		tab.TemplateMain, _ = tabMap["template_main"].(string)

		// Restore layout
		if layoutRaw, ok := tabMap["layout"]; ok {
			layoutBytes, err := json.Marshal(layoutRaw)
			if err == nil {
				tab.Layout = json.RawMessage(layoutBytes)
			}
		}

		// Restore layout revision. Absent means 0 — a workspace.json written
		// before layout revisioning existed, or a tab that never had a
		// layout write. JSON numbers decode to float64 through this
		// map[string]any, never a uint64 directly.
		if revRaw, ok := tabMap["layout_rev"]; ok {
			if rev, ok := revRaw.(float64); ok && rev >= 0 {
				tab.LayoutRev = uint64(rev)
			}
		}

		// Restore panes for this tab
		var tabPanes []*Pane
		if paneIDs, ok := tabMap["panes"].([]any); ok {
			for _, pid := range paneIDs {
				paneID, _ := pid.(string)
				if !isValidHexID(paneID, "pane-") {
					log.Printf("restore: skipping invalid pane ID: %q", paneID)
					continue
				}
				tab.Panes = append(tab.Panes, paneID)

				// Create pane object (nil-safe lookup)
				paneData := panesByID[paneID]
				if paneData == nil {
					paneData = map[string]any{}
				}
				pane := d.savedPane(paneID, tabID, paneData)

				// Load ghost buffer from disk
				if bufData, err := persist.LoadBuffer(bufDir, paneID); err == nil && len(bufData) > 0 {
					pane.OutputBuf.Write(bufData)
					pane.ghostSeeded = true
					pane.GhostSnap = make([]byte, len(bufData))
					copy(pane.GhostSnap, bufData)
					pane.HistoryLines = bytes.Count(bufData, []byte{'\n'})
					log.Printf("restore: loaded ghost buffer %s (%d bytes)", paneID, len(bufData))
				} else if err != nil {
					log.Printf("restore: ghost buffer load error %s: %v", paneID, err)
				}

				tabPanes = append(tabPanes, pane)
			}
		}

		// Insert tab and all its panes under a single lock hold
		d.session.RestoreTab(tab, tabPanes)
		// The file's tree may name a pane that is not live (an older daemon
		// stored writes unchecked; a skipped id above): validate it now that
		// the panes are attached.
		d.session.revalidateRestoredLayout(tab.ID)
		restoredPanes += len(tabPanes)
	}

	if activeTab != "" {
		d.session.SwitchTab(activeTab)
	}

	d.restored = true
	log.Printf("restored %d tabs, %d panes from disk", len(tabs), restoredPanes)
	return nil
}

// savedPane rebuilds a pane from the form the workspace snapshot writes it in.
// Shared by the restore at daemon start and by opening an archived session, so
// a field added to the snapshot reaches both.
func (d *Daemon) savedPane(paneID, tabID string, paneData map[string]any) *Pane {
	cwd, _ := paneData["cwd"].(string)
	name, _ := paneData["name"].(string)
	paneType, _ := paneData["type"].(string)
	if paneType == "" {
		paneType = "terminal" // backward compatible
	}
	instanceName, _ := paneData["instance_name"].(string)

	// Restore plugin state
	var pluginState map[string]string
	if ps, ok := paneData["plugin_state"].(map[string]any); ok {
		pluginState = make(map[string]string, len(ps))
		for k, v := range ps {
			if s, ok := v.(string); ok {
				pluginState[k] = s
			}
		}
	}

	// Restore instance args
	var instanceArgs []string
	if ia, ok := paneData["instance_args"].([]any); ok {
		for _, a := range ia {
			if s, ok := a.(string); ok {
				instanceArgs = append(instanceArgs, s)
			}
		}
	}

	// Restore last known size (JSON numbers decode as float64;
	// absent on pre-size snapshots → stays 0 and respawn falls
	// back to the default PTY dimensions).
	cols, _ := paneData["cols"].(float64)
	rows, _ := paneData["rows"].(float64)
	// A snapshot written while the console-less-client bug was
	// live holds 1x1 for every pane, and the PTY constructor is not
	// the only reader of the pair: streamPTYOutput's first-output
	// callback re-applies it through resizeKick the moment the
	// child writes a byte, redrawKick jiggles with it on attach,
	// and snapshot() writes it straight back out — so the poison
	// outlives every restart and re-flows the transcript to one
	// column however the PTY was sized. Normalising HERE, where the
	// pair enters the daemon, disarms all of them at once.
	//
	// 0 is the field's documented "unknown" (see Pane.Cols): the
	// respawn falls back to the default dimensions, resizeKick
	// no-ops, and snapshot() persists only a positive pair — so the
	// first real client resize establishes the truth.
	if degenerateSize(int(cols), int(rows)) {
		cols, rows = 0, 0
	}
	muted, _ := paneData["muted"].(bool)
	convertedFrom, _ := paneData["converted_from"].(string)
	adopted, _ := paneData["adopted"].(bool)
	eager, _ := paneData["eager"].(bool)
	pinnedAttention, _ := paneData["pinned_attention"].(bool)
	markedForDeletion, _ := paneData["marked_for_deletion"].(bool)
	// The two marks are mutually exclusive, and handleUpdatePane is
	// not the only way a pane acquires them — a file can carry any
	// pair of booleans. Applying the handler's tie-break here too
	// makes the invariant structural rather than a property of the
	// one code path that happens to enforce it, so a snapshot
	// written by an older build, edited by hand, or produced by some
	// later write path cannot restore a pane wearing both. Left
	// unresolved the state renders INCONSISTENTLY — paneRow gives
	// the pin the glyph and the mark the suffix while the border
	// gives its colour to the mark — and nothing self-heals it.
	if markedForDeletion {
		pinnedAttention = false
	}
	unseen, _ := paneData["unseen"].(bool)
	worktreeOwned, _ := paneData["worktree_owned"].(bool)
	quilMCP, _ := paneData["quil_mcp"].(bool)
	worktreePath, _ := paneData["worktree_path"].(string)
	worktreeToken, _ := paneData["worktree_token"].(string)
	worktreeInterrupted, _ := paneData["worktree_interrupted"].(bool)
	sandboxImage, _ := paneData["sandbox_image"].(string)
	sandboxAuth, _ := paneData["sandbox_auth"].(string)
	sandboxClaudeConfig, _ := paneData["sandbox_claude_config"].(string)
	sandboxBackend, _ := paneData["sandbox_backend"].(string)
	sandboxName, _ := paneData["sandbox_name"].(string)
	containerCWD, _ := paneData["container_cwd"].(string)
	// note_rev absent (a pre-3b snapshot) with a note file present
	// means the local TUI kept a note for this daemon's own pane:
	// adopt it as rev 1 so it is served rather than shadowed.
	noteRev, hasNoteRev := paneData["note_rev"].(float64)
	// A corrupt value (negative, NaN) reads as absent: converting it
	// to uint64 is undefined. A huge one is capped for the same
	// reason; the cap still outranks any revision a client can have
	// seen.
	if noteRev < 0 || noteRev != noteRev {
		noteRev, hasNoteRev = 0, false
	}
	if noteRev > maxPersistedNoteRev {
		noteRev = maxPersistedNoteRev
	}
	if !hasNoteRev && noteFileExists(paneID) {
		noteRev = 1
	}
	// The persisted type carries a sandbox prefix; strip it here
	// so the registry lookup finds the plugin. spawnPane does the
	// same, and re-derives "is this sandboxed" from either half —
	// a snapshot written by a version that had only one of them
	// still restores correctly.
	paneType, _ = splitSandboxType(paneType)

	pane := &Pane{
		ID:           paneID,
		TabID:        tabID,
		CWD:          cwd,
		Name:         name,
		Type:         paneType,
		Cols:         int(cols),
		Rows:         int(rows),
		PluginState:  pluginState,
		InstanceName: instanceName,
		InstanceArgs: instanceArgs,
		OutputBuf:    ringbuf.NewRingBuffer(d.session.bufSize),
		Muted:        muted,
		Eager:        eager,

		ConvertedFromTerminal: convertedFrom,
		Adopted:               adopted,

		SandboxImage: sandboxImage,
		// Absent on a pre-choice snapshot → empty, which follows
		// [sandbox] auth. That is the same behaviour those panes
		// had before the choice existed, so a restore cannot move
		// a pane to a mode it was never opened in.
		SandboxAuth: sandboxAuth,
		// Absent on an older snapshot → empty, which follows
		// [sandbox] shared_claude_config — the behaviour those
		// panes had before the choice existed.
		SandboxClaudeConfig: sandboxClaudeConfig,
		SandboxBackend:      sandboxBackend, // absent (docker, or older than sbx) → docker
		// Absent → empty, the profile mode. Not validated here: the
		// spawn refuses a bad name, which keeps the pane visible
		// rather than moving it to another cage.
		SandboxName:  sandboxName,
		ContainerCWD: containerCWD,
		// Absent on pre-pin snapshots → false, which is the only
		// safe default: inventing a mark the user never set would
		// put a "look here" on a pane with nothing to look at, and
		// the mark is deliberately un-clearable by anything but the
		// user.
		PinnedAttention: pinnedAttention,
		// Absent on pre-mark snapshots → false, and false is the
		// only safe default in this direction too: inventing a
		// deletion mark would invite the user to close a pane that
		// is still doing work.
		MarkedForDeletion: markedForDeletion,
		// Absent on pre-mark snapshots → false: a pane nobody
		// recorded a completion for has nothing to look at.
		Unseen: unseen,
		// Absent on pre-worktree snapshots → false, which is the
		// right default: a pane nobody recorded as owning a
		// worktree keeps the ordinary CWD fallback.
		WorktreeOwned: worktreeOwned,
		QuilMCP:       quilMCP,
		// Absent on every snapshot written before the marker
		// existed → false, so such a pane restores exactly as it
		// did before: a shell in whatever CWD was recorded. The
		// marker only ever ADDS a refusal.
		WorktreeInterrupted: worktreeInterrupted,
		// Absent on any snapshot written before the path was
		// recorded → empty, and an owned pane with no path is never
		// offered for close-time removal. That degradation is
		// deliberate: the only directory such a pane can name is its
		// CWD, which is the value that cannot be trusted for a
		// force-delete.
		WorktreePath: worktreePath,
		// Absent on a snapshot from before checkout identities → empty,
		// and such a worktree is never removed on close (fail closed).
		WorktreeToken: worktreeToken,
	}
	// NoteRev is atomic.Uint64: cannot be set in the struct
	// literal above, so it is stored once here, before the pane
	// is published to any other goroutine.
	pane.NoteRev.Store(uint64(noteRev))
	return pane
}

// parseRestoredProjects turns the disk-loaded "projects" list (already
// present pre-migration, or synthesized in place by migrateToDefaultProject)
// back into typed *Project values for SessionManager.RestoreProjects.
//
// An empty RootDir is filled from the daemon's own os.Getwd() — resolved at
// most once for the whole call, not per project — because
// migrateToDefaultProject deliberately leaves RootDir blank rather than
// guessing it (see that function's doc comment).
func parseRestoredProjects(raw any) []*Project {
	rawList, ok := raw.([]any)
	if !ok {
		return nil
	}
	var cwd string
	var cwdResolved bool
	projects := make([]*Project, 0, len(rawList))
	for _, rp := range rawList {
		pm, ok := rp.(map[string]any)
		if !ok {
			continue
		}
		id, _ := pm["id"].(string)
		if id == "" {
			continue
		}
		name, _ := pm["name"].(string)
		rootDir, _ := pm["root_dir"].(string)
		if rootDir == "" {
			if !cwdResolved {
				cwd, _ = os.Getwd()
				cwdResolved = true
			}
			rootDir = cwd
		}
		activeTab, _ := pm["active_tab"].(string)
		bootstrap, _ := pm["bootstrap"].(bool)
		group, _ := pm["group"].(string)
		var tabIDs []string
		if rawIDs, ok := pm["tab_ids"].([]any); ok {
			tabIDs = make([]string, 0, len(rawIDs))
			for _, rid := range rawIDs {
				if s, ok := rid.(string); ok {
					tabIDs = append(tabIDs, s)
				}
			}
		}
		projects = append(projects, &Project{
			ID:        id,
			Name:      name,
			RootDir:   rootDir,
			TabIDs:    tabIDs,
			ActiveTab: activeTab,
			Bootstrap: bootstrap,
			Group:     group,
		})
	}
	return projects
}

// isValidHexID checks that an ID matches the format prefix + 8 hex chars (e.g. "pane-a1b2c3d4").
func isValidHexID(id, prefix string) bool {
	if len(id) != len(prefix)+8 {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if id[i] != prefix[i] {
			return false
		}
	}
	for i := len(prefix); i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// respawnPanes starts processes for restored panes. Only the active tab's
// panes and panes flagged Eager are spawned immediately; everything else is
// marked Pending and spawned lazily on first access (tab switch or MCP op).
// This keeps a large-workspace restart from launching N heavy children at once.
func (d *Daemon) respawnPanes() {
	active := d.session.ActiveTabID()
	for _, tab := range d.session.Tabs() {
		for _, pane := range d.session.Panes(tab.ID) {
			if pane.PTY != nil {
				continue // Already has a PTY
			}
			if tab.ID == active || pane.Eager {
				d.spawnRestoredPane(pane)
			} else {
				pane.Pending.Store(true)
				log.Printf("respawn: deferring pane %s (type=%s, tab=%s)", pane.ID, pane.Type, tab.ID)
			}
		}
	}
}

// refuseMissingWorktree reports whether a worktree-owned pane's directory is
// gone, and if so records why instead of spawning.
//
// A worktree-owned pane does NOT relocate. Blanking the CWD reaches
// d.defaultCWD(), so the pane would return in the main checkout on whatever
// branch that is — and for a claude pane that is worse than a wrong directory,
// because it still resumes its recorded session, continuing the conversation
// against the wrong tree. It comes up visibly broken instead: the pane exists,
// its CWD stands, and the failure is on screen rather than in a log nobody
// reads.
//
// Ordinary panes keep the blank-and-fall-back recovery. The losses are not the
// same: a stale browsed path costs a convenience, a missing worktree costs the
// isolation the pane exists for.
//
// Shared by restore AND restart deliberately. Alt+R is the remedy the error
// screen advertises, so it has to reach the same verdict — otherwise a retry
// while the worktree is still missing spawns a shell in the main checkout,
// which is the relocation this whole path exists to prevent.
func (d *Daemon) refuseMissingWorktree(pane *Pane) bool {
	pane.PluginMu.Lock()
	cwd, owned := pane.CWD, pane.WorktreeOwned
	pane.PluginMu.Unlock()
	if !owned || cwd == "" {
		return false
	}
	if info, err := os.Stat(cwd); err == nil && info.IsDir() {
		return false
	}
	log.Printf("pane %s: worktree %q gone, leaving the pane unspawned", pane.ID, cwd)
	pane.PluginMu.Lock()
	pane.SpawnError = fmt.Sprintf("worktree is gone: %s", cwd)
	pane.PluginMu.Unlock()
	return true
}

// refuseInterruptedWorktree leaves a placeholder that was snapshotted
// mid-checkout unspawned, with the reason on screen.
//
// The flag is NOT cleared here: a daemon that restarts twice before the user
// acts must refuse both times, and the pane is re-persisted with it. spawnPane
// clears it alongside SpawnError, so Alt+R is what converts the pane into an
// ordinary shell — the same escape refuseMissingWorktree offers, and it names
// no directory for the same reason: Quil recorded the branch, not a checkout
// that exists.
func (d *Daemon) refuseInterruptedWorktree(pane *Pane) bool {
	pane.PluginMu.Lock()
	interrupted := pane.WorktreeInterrupted
	if interrupted {
		pane.SpawnError = "worktree creation was interrupted — no worktree was made"
	}
	pane.PluginMu.Unlock()
	if interrupted {
		log.Printf("pane %s: worktree creation was interrupted, leaving the pane unspawned", pane.ID)
	}
	return interrupted
}

// spawnRestoredPane spawns a single restored pane, applying the saved-cwd
// sanity check and the fallback-to-terminal recovery. Extracted from
// respawnPanes so the lazy-spawn path (ensurePaneSpawned) reuses it verbatim.
func (d *Daemon) spawnRestoredPane(pane *Pane) {
	ptySession := newRestoredPTY(paneSize(pane))
	if d.refuseMissingWorktree(pane) {
		return
	}
	// A placeholder that was snapshotted mid-checkout. Refused for the same
	// reason a missing worktree is: its recorded CWD is the REPOSITORY ROOT, so
	// spawning would put a shell exactly where the worktree existed to keep it
	// out of — and the pane would look finished. No add is running any more (the
	// daemon that started it is gone), so there is nothing to wait for and the
	// honest state is a stopped pane that says why.
	if d.refuseInterruptedWorktree(pane) {
		return
	}
	// !WorktreeOwned as well as the early return above, so the no-relocation
	// invariant is enforced AT the site that relocates. The two stats are
	// separate calls and can disagree — a race, or a transient error on a
	// network mount — and without this a worktree-owned pane could still be
	// blanked into d.defaultCWD(), the one outcome this path exists to
	// prevent.
	// Both fields read under PluginMu: every writer holds it, and this runs
	// with the IPC server live via ensurePaneSpawned, so an unlocked read
	// races snapshot()/buildPaneInfos.
	pane.PluginMu.Lock()
	cwd, worktreeOwned := pane.CWD, pane.WorktreeOwned
	pane.PluginMu.Unlock()
	if cwd != "" && !worktreeOwned {
		if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
			log.Printf("pane %s: saved cwd %q gone, using default", pane.ID, cwd)
			// PluginMu-protected: snapshot()/buildPaneInfos/handlePaneStatusReq
			// read pane.CWD concurrently while the server is live (lazy spawn).
			// Single-field critical section — never nested with spawnPane (which
			// takes PluginMu itself).
			pane.PluginMu.Lock()
			pane.CWD = ""
			pane.PluginMu.Unlock()
		}
	}
	if err := d.spawnPane(pane, ptySession, true); err != nil {
		log.Printf("respawn pane %s (type=%s): %v — falling back to terminal", pane.ID, pane.Type, err)
		// PluginMu-protected: same concurrent readers as pane.CWD above.
		pane.PluginMu.Lock()
		pane.Type = "terminal"
		pane.PluginMu.Unlock()
		ptySession2 := newRestoredPTY(paneSize(pane))
		if err := d.spawnPane(pane, ptySession2, false); err != nil {
			log.Printf("fallback shell for pane %s also failed: %v", pane.ID, err)
		}
	} else {
		cols, rows := paneSize(pane)
		log.Printf("respawned pane %s (type=%s, cwd=%s, size=%dx%d)", pane.ID, pane.Type, pane.CWD, cols, rows)
	}
}

// ensurePaneSpawned spawns a deferred pane on first access. Idempotent and
// race-safe: the double-check under spawnMu means a tab switch and an MCP op
// hitting the same pending pane spawn it exactly once.
//
// spawnMu (not PluginMu) guards the guard: spawnPane locks PluginMu
// synchronously on this goroutine, so holding PluginMu here would self-deadlock.
func (d *Daemon) ensurePaneSpawned(pane *Pane) {
	pane.spawnMu.Lock()
	defer pane.spawnMu.Unlock()
	if pane.PTY != nil || !pane.Pending.Load() {
		return
	}
	pane.PluginMu.Lock()
	archiving := pane.archiving
	pane.PluginMu.Unlock()
	if archiving {
		return // stays deferred: archivePane is moving its session file
	}
	d.spawnRestoredPane(pane)
	pane.Pending.Store(false)
}

// ensureTabSpawned spawns every deferred pane in a tab (handles splits).
func (d *Daemon) ensureTabSpawned(tabID string) {
	for _, pane := range d.session.Panes(tabID) {
		d.ensurePaneSpawned(pane)
	}
}

// newRestoredPTY creates the PTY for a restored pane at its persisted size,
// so the child boots at the real dimensions instead of the 80x24 default
// (which interactive TUIs latch onto when the first resize event is lost —
// see resizeKick). Falls back to the default constructor for pre-size
// snapshots where Cols/Rows were never recorded.
// paneSize reads a pane's last known dimensions under PluginMu.
//
// Every caller runs on a goroutine that can race handleResizePane, which writes
// the pair from the resizing conn's dispatch goroutine: attach, lazy spawn,
// restart, screenshot, snapshot, and the PTY output goroutine's resizeKick.
// Reading the two fields together also keeps them consistent — a torn pair
// (new cols, old rows) would size a PTY to a geometry that never existed.
//
// Callers already holding PluginMu must NOT use this; the mutex is not
// reentrant. Those sites read the fields directly inside their own span.
func paneSize(pane *Pane) (cols, rows int) {
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	return pane.Cols, pane.Rows
}

// Takes the size explicitly rather than reading it off the pane: this runs on
// the lazy-spawn path while the IPC server is live, so pane.Cols/Rows must be
// snapshotted under PluginMu by the caller (see paneSize).
func newRestoredPTY(cols, rows int) apty.Session {
	if cols > 0 && rows > 0 && !degenerateSize(cols, rows) {
		return newSessionFn(cols, rows)
	}
	return newSessionFn(0, 0)
}

// degenerateSize reports a geometry with no usable area — the size a client
// with no console attached produces, since Bubble Tea reports such a process as
// 1x1 and the TUI's own floors (paneVTSize) keep both dimensions at 1.
//
// BOTH dimensions at the floor together, never either alone. A genuinely narrow
// SPLIT pane is narrow in one dimension and wide in the other — a vertical
// split gives few columns and many rows, a horizontal split the reverse — and
// paneVTSize floors at 1 precisely so those keep working. Collapsing to 1x1 in
// both takes a terminal with no usable area at all.
//
// The restore guard is not redundant: a workspace persisted
// while the bug was live holds `"cols": 1, "rows": 1`, and newRestoredPTY would
// otherwise boot that pane's child at one column on every daemon start
// thereafter — apty.NewWithSize floors only NON-POSITIVE values, so 1x1
// survives it, and resizeKick re-applies the stored size on first output. The
// live guard in handleResizePane cannot reach that: it runs when a client sends
// a size, and this happens before any client has attached.
func degenerateSize(cols, rows int) bool { return cols <= 1 && rows <= 1 }

// newSessionFn constructs the PTY session for a restored pane. It is a
// package-level var (not a direct apty call) so tests can swap in a fake that
// avoids launching a real /bin/sh child — mirrors the claudeSessionExistsFn /
// readHookSessionIDFn seams used elsewhere in this file. Production passes
// (cols, rows); a zero pair means "no persisted size, use the default".
var newSessionFn = func(cols, rows int) apty.Session {
	if cols > 0 && rows > 0 {
		return apty.NewWithSize(cols, rows)
	}
	return apty.New()
}

func (d *Daemon) handleMessage(conn *ipc.Conn, msg *ipc.Message) {
	// An unauthenticated TCP conn reaches the login code and nothing else:
	// not the switch below, not even its log line.
	if conn.Auth() == nil {
		d.handlePreLogin(conn, msg)
		return
	}
	release, ok := d.admitRequest(conn, conn.Auth(), msg)
	if !ok {
		return
	}

	// Log all IPC messages except high-frequency ones (input, resize, layout,
	// client stat).
	//
	// MsgClientStat is on this list for the same reason as the others and it is
	// not optional: EVERY durable client pushes one every statPushInterval for
	// its whole life, so an ordinary session with a TUI and ~30 bridges emits
	// several lines a second forever. Logging it would churn quild.log through
	// its rotation and bury the lifecycle lines this log exists for.
	switch msg.Type {
	case ipc.MsgPaneInput, ipc.MsgResizePane, ipc.MsgResizePanes, ipc.MsgUpdateLayout,
		ipc.MsgClientStat, ipc.MsgClientGeometry:
		// skip logging — too noisy
	default:
		log.Printf("ipc recv: %s", msg.Type)
	}

	// touchClientInput marks the user-originated messages below (input, tab
	// switch, create, layout, pane update, take control). The latest one picks
	// which client an untargeted MCP close_tui or set_active_pane reaches.
	switch msg.Type {
	case ipc.MsgAttach:
		d.handleAttach(conn, msg)
	case ipc.MsgDetach:
		d.handleDetach(conn)
	case ipc.MsgClientGeometry:
		d.handleClientGeometry(conn, msg)
	case ipc.MsgTakeControl:
		d.touchClientInput(conn)
		d.handleTakeControl(conn)
	case ipc.MsgCreateTab:
		d.touchClientInput(conn)
		d.handleCreateTab(conn, msg)
	case ipc.MsgDestroyTab:
		// The existence check happens HERE, before the handler, because the
		// handler reports nothing and the tab is gone afterwards either way.
		id, known := tabIDKnown(d, msg, "tab_id")
		d.handleDestroyTab(conn, msg)
		answerOp(conn, msg, ipc.MsgTabOpResp, id, known, opErrUnless(known, "no such tab"))
	case ipc.MsgSwitchTab:
		d.touchClientInput(conn)
		d.handleSwitchTab(msg)
	case ipc.MsgUpdateTab:
		id, known := tabIDKnown(d, msg, "tab_id")
		d.handleUpdateTab(msg)
		answerOp(conn, msg, ipc.MsgTabOpResp, id, known, opErrUnless(known, "no such tab"))
	case ipc.MsgReorderTab:
		d.handleReorderTab(msg)
	case ipc.MsgMoveTab:
		d.handleMoveTab(conn, msg)
	case ipc.MsgCreatePane:
		d.touchClientInput(conn)
		d.handleCreatePane(conn, msg)
	case ipc.MsgDestroyPane:
		d.handleDestroyPane(conn, msg)
	case ipc.MsgUpdatePane:
		// update_pane also carries automatic reports — an OSC 7 CWD change,
		// overlay visibility, the unseen mark — that are not the user doing
		// anything just now; only a field the user actually touched (rename,
		// mute, eager, the two attention marks) should count as this
		// client's input for targetConn's implicit-client fallback.
		if updatePaneIsUserInput(msg) {
			d.touchClientInput(conn)
		}
		id, known := paneIDKnown(d, msg)
		d.handleUpdatePane(conn, msg)
		answerOp(conn, msg, ipc.MsgPaneOpResp, id, known, opErrUnless(known, "no such pane"))
	case ipc.MsgMovePane:
		d.handleMovePane(conn, msg)
	case ipc.MsgUpdateLayout:
		d.touchClientInput(conn)
		d.handleUpdateLayout(conn, msg)
	case ipc.MsgPaneInput:
		d.touchClientInput(conn)
		d.handlePaneInput(conn, msg)
	case ipc.MsgResizePane:
		d.handleResizePane(conn, msg)
	case ipc.MsgResizePanes:
		d.handleResizePanes(conn, msg)
	case ipc.MsgReloadPlugins:
		d.handleReloadPlugins()
	case ipc.MsgOverlayPolicy:
		var p ipc.OverlayPolicyPayload
		// Checked, not best-effort: both fields use 0 for "disabled", so a
		// malformed frame decoded into a zero struct would silently turn off
		// both retention policies.
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("overlay policy: malformed payload: %v", err)
			return
		}
		d.setOverlayPolicy(p)
	case ipc.MsgAgentWorktreesReq:
		d.handleAgentWorktreesReq(conn, msg)
	case ipc.MsgAgentWorktreeFactsReq:
		d.handleAgentWorktreeFactsReq(conn, msg)
	case ipc.MsgAgentWorktreeActReq:
		d.handleAgentWorktreeActReq(conn, msg)
	case ipc.MsgShutdown:
		d.shutdownOnce.Do(func() { close(d.shutdown) })

	// Project lifecycle
	case ipc.MsgCreateProject:
		var p ipc.CreateProjectPayload
		// Checked, unlike the four handlers below where a zero payload is a
		// harmless no-op: a decode failure here would create a NAMELESS project
		// rooted nowhere, ship it a shell, broadcast it and snapshot it — a
		// malformed frame turning into persistent workspace state.
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("create project: malformed payload: %v", err)
			return
		}
		proj := d.session.CreateProject(p.Name, p.RootDir)
		// A project ships with a shell, exactly like a fresh workspace. An
		// empty one renders as a blank screen the moment the user switches to
		// it, and there is no in-band way out: Ctrl+T files its tab against
		// the daemon's ACTIVE project, which a just-created one is not.
		d.recoverEmptyProject(conn, proj.ID)
		d.broadcastState()
		d.requestSnapshot()

	case ipc.MsgDestroyProject:
		var p ipc.DestroyProjectPayload
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("destroy project: malformed payload: %v", err)
			answerOp(conn, msg, ipc.MsgProjectOpResp, "", false, "malformed payload")
			return
		}
		if !d.projectExists(p.ProjectID) {
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, false, "no such project")
			return
		}
		detached := d.session.DestroyProject(p.ProjectID)
		// Destroying a project destroys every pane under it, so this is a
		// pane-destruction path and owes the same cleanup as destroy-pane and
		// destroy-tab: closing the PTY leaves the hook spool, the ingester's
		// coalescers and the session-id files behind, and the spool is
		// re-polled every 200 ms until the daemon restarts.
		for _, pane := range detached {
			d.cleanupPaneArtifacts(pane.ID)
		}
		releasePanes(detached)
		// Destroying the last project leaves nothing to render, and destroying
		// the active one can promote a project that is itself empty.
		d.recoverEmptyProject(conn, d.session.ActiveProject())
		d.broadcastState()
		d.requestSnapshot()
		answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, true, "")

	case ipc.MsgUpdateProject:
		var p ipc.UpdateProjectPayload
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("update project: malformed payload: %v", err)
			answerOp(conn, msg, ipc.MsgProjectOpResp, "", false, "malformed payload")
			return
		}
		// Logged when it does NOT apply. The two ways that happens — an unknown
		// ID, and an adopt whose project someone named first — both look
		// identical from the client: a dialog that accepted a name and closed
		// on nothing changing. This package has already paid for one silently
		// ignored project message.
		applied := d.session.UpdateProject(p.ProjectID, p.Name, p.RootDir, p.AdoptBootstrap)
		if !applied {
			log.Printf("update project %s: not applied (adopt=%v) — unknown id, or already named",
				p.ProjectID, p.AdoptBootstrap)
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, false, "not applied: unknown project id, or already named")
		} else {
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, true, "")
		}
		d.broadcastState()
		// Rename now also clears the persisted Bootstrap flag, so leaving this
		// to the periodic ticker means a daemon killed inside that window comes
		// back with the project called Default and adoptable again — the user's
		// rename lost. Create, destroy and switch all snapshot; this was the
		// one project mutation that did not.
		d.requestSnapshot()

	case ipc.MsgMergeProjects:
		var p ipc.MergeProjectsPayload
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("merge projects: malformed payload: %v", err)
			answerOp(conn, msg, ipc.MsgProjectOpResp, "", false, "malformed payload")
			return
		}
		// Logged when it does NOT apply, for the reason MsgUpdateProject is:
		// the one failure — an unknown survivor ID — looks from the client like
		// a dialog that accepted a name and closed on nothing changing.
		if !d.session.MergeProjects(p.ProjectID, p.Absorb, p.Name) {
			log.Printf("merge %d projects into %q: not applied — unknown id",
				len(p.Absorb), p.ProjectID)
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, false, "not applied: unknown project id")
		} else {
			log.Printf("merged %d projects into %q (%q)", len(p.Absorb), p.ProjectID, p.Name)
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, true, "")
		}
		// Folding projects that all hold zero tabs leaves the survivor empty,
		// which is a blank screen with no in-band way out — Ctrl+T files against
		// the ACTIVE project, and that is the empty one. Create and destroy both
		// recover here for the same reason.
		d.recoverEmptyProject(conn, p.ProjectID)
		d.broadcastState()
		// Reassigns tabs and DROPS project records, so a daemon killed inside
		// the 30 s ticker window comes back holding the duplicates the user
		// just folded away — with the tabs pointing at projects that no longer
		// match the snapshot they were reassigned in.
		d.requestSnapshot()

	case ipc.MsgSwitchProject:
		var p ipc.SwitchProjectPayload
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("switch project: malformed payload: %v", err)
			answerOp(conn, msg, ipc.MsgProjectOpResp, "", false, "malformed payload")
			return
		}
		// ensureTabSpawned is the whole point of the returned tab: after a
		// lazy restore only sm.activeTab's panes are running, so a background
		// project's panes are Pending until something switches to their tab —
		// and switching PROJECT never did, so they showed the restore
		// indicator with no process behind them, indefinitely.
		tabID, switched := d.session.SwitchProject(p.ProjectID)
		if switched && tabID != "" {
			d.ensureTabSpawned(tabID)
		}
		if switched {
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, true, "")
		} else {
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, false, "no such project")
		}
		d.broadcastState()
		d.requestSnapshot()

	case ipc.MsgReorderProject:
		var p ipc.ReorderProjectPayload
		if err := msg.DecodePayload(&p); err != nil {
			log.Printf("reorder project: malformed payload: %v", err)
			answerOp(conn, msg, ipc.MsgProjectOpResp, "", false, "malformed payload")
			return
		}
		if !d.session.ReorderProject(p.ProjectID, p.NewIndex) {
			answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, false, "not applied: unknown project id or index")
			return
		}
		answerOp(conn, msg, ipc.MsgProjectOpResp, p.ProjectID, true, "")
		d.broadcastState()
		// Same contract as handleReorderTab: without the snapshot the new
		// order lived only until the next unrelated snapshot happened to run,
		// and a daemon restart before that undid the drag.
		d.requestSnapshot()

	case ipc.MsgSetProjectGroup:
		d.handleSetProjectGroup(conn, msg)
	case ipc.MsgGroupOp:
		d.handleGroupOp(conn, msg)
	case ipc.MsgNoteGet:
		d.handleNoteGet(conn, msg, release)
	case ipc.MsgNoteSet:
		d.handleNoteSet(conn, msg, release)
	case ipc.MsgSharedImport:
		d.handleSharedImport(conn, msg)
	case ipc.MsgArchivePaneReq:
		d.touchClientInput(conn)
		d.handleArchivePaneReq(conn, msg)
	case ipc.MsgArchiveListReq:
		d.handleArchiveListReq(conn, msg)
	case ipc.MsgArchiveRestoreReq:
		d.touchClientInput(conn)
		d.handleArchiveRestoreReq(conn, msg)
	case ipc.MsgArchiveDeleteReq:
		d.handleArchiveDeleteReq(conn, msg)

	// MCP request-response
	case ipc.MsgListProjectsReq:
		d.handleListProjectsReq(conn, msg)
	case ipc.MsgCreateProjectReq:
		d.handleCreateProjectReq(conn, msg)
	case ipc.MsgCreateTabReq:
		d.handleCreateTabReq(conn, msg)
	case ipc.MsgCreateFromTemplateReq:
		d.handleCreateFromTemplateReq(conn, msg)
	case ipc.MsgPluginCatalogReq:
		d.handlePluginCatalogReq(conn, msg)
	case ipc.MsgDelegateTaskReq:
		d.handleDelegateTaskReq(conn, msg)
	case ipc.MsgGetTaskReq:
		d.handleGetTaskReq(conn, msg)
	case ipc.MsgWaitTaskReq:
		d.handleWaitTaskReq(conn, msg, release)
	case ipc.MsgListTasksReq:
		d.handleListTasksReq(conn, msg)
	case ipc.MsgListPanesReq:
		d.handleListPanesReq(conn, msg)
	case ipc.MsgReadPaneOutputReq:
		d.handleReadPaneOutputReq(conn, msg)
	case ipc.MsgPaneSearchReq:
		d.handlePaneSearchReq(conn, msg)
	case ipc.MsgClaudeSessionDetailReq:
		d.handleClaudeSessionDetailReq(conn, msg)
	case ipc.MsgClaudeSessionsReq:
		d.handleClaudeSessionsReq(conn, msg)
	case ipc.MsgBrowseDirReq:
		d.handleBrowseDirReq(conn, msg)
	case ipc.MsgDirsExistReq:
		d.handleDirsExistReq(conn, msg)
	case ipc.MsgGitReposReq:
		d.handleGitReposReq(conn, msg)
	case ipc.MsgWorktreeListReq:
		d.handleWorktreeListReq(conn, msg)

	case ipc.MsgWorktreeStatusReq:
		d.handleWorktreeStatusReq(conn, msg)
	case ipc.MsgSandboxCapReq:
		d.handleSandboxCapReq(conn, msg, release)
	case ipc.MsgPasteImageReq:
		d.handlePasteImageReq(conn, msg)
	case ipc.MsgKubeCtxReq:
		d.handleKubeCtxReq(conn, msg)
	case ipc.MsgPluginListReq:
		d.handlePluginListReq(conn, msg)
	case ipc.MsgPaneStatusReq:
		d.handlePaneStatusReq(conn, msg)
	case ipc.MsgCreatePaneReq:
		d.handleCreatePaneReq(conn, msg)
	case ipc.MsgSplitPaneReq:
		d.touchClientInput(conn)
		d.handleSplitPaneReq(conn, msg)
	case ipc.MsgRestartPaneReq:
		d.handleRestartPaneReq(conn, msg)
	// A plugin dialog's buttons: a fix by NAME, an update by offered VERSION.
	// The daemon resolves what runs (pluginfix.go).
	case ipc.MsgPluginFixReq:
		d.handlePluginFixReq(conn, msg)
	case ipc.MsgPluginUpdateReq:
		d.handlePluginUpdateReq(conn, msg)
	case ipc.MsgScreenshotPaneReq:
		d.handleScreenshotPaneReq(conn, msg)
	case ipc.MsgSwitchTabReq:
		d.handleSwitchTabReq(conn, msg)
	case ipc.MsgListTabsReq:
		d.handleListTabsReq(conn, msg)
	case ipc.MsgDestroyPaneReq:
		d.handleDestroyPaneReq(conn, msg)
	case ipc.MsgSetActivePane:
		d.handleSetActivePane(conn, msg)
	case ipc.MsgCloseTUI:
		d.handleCloseTUI(conn, msg)
	case ipc.MsgListClientsReq:
		d.handleListClientsReq(conn, msg)

	// Notification center
	case ipc.MsgDismissEvent:
		d.handleDismissEvent(msg)
	case ipc.MsgGetNotificationsReq:
		d.handleGetNotificationsReq(conn, msg)
	case ipc.MsgWatchNotificationsReq:
		d.handleWatchNotificationsReq(conn, msg)

	// Broadcast subscription
	case ipc.MsgSubscribe:
		d.handleSubscribe(conn, msg)

	// Memory reporting
	case ipc.MsgMemoryReportReq:
		d.handleMemoryReportReq(conn, msg)

	// Resource reporting — the process dialog and the status-bar total.
	case ipc.MsgResourceReportReq:
		d.handleResourceReportReq(conn, msg)

	// A durable client stating its own identity. No response.
	case ipc.MsgClientHello:
		d.handleClientHello(conn, msg)

	// A durable client reporting its own cpu and rss. No response, same as
	// the hello: nothing the client does depends on the answer.
	case ipc.MsgClientStat:
		d.handleClientStat(conn, msg)

	// Stopping a pane descendant. The request is a proposal; every check
	// runs daemon-side against a freshly enumerated process table.
	case ipc.MsgKillProcessReq:
		d.handleKillProcessReq(conn, msg)

	// Auto-update
	case ipc.MsgStageUpdateReq:
		d.handleStageUpdateReq(conn, msg)
	case ipc.MsgUpdateCheckReq:
		d.handleUpdateCheckReq()

	// Pane input history
	case ipc.MsgPaneHistoryReq:
		d.handlePaneHistoryReq(conn, msg)
	case ipc.MsgPaneHistoryEntryReq:
		d.handlePaneHistoryEntryReq(conn, msg)

	// Version negotiation — reply with the running daemon's version so the
	// client can gate attach on matching binaries.
	case ipc.MsgVersionReq:
		respondTo(conn, msg.ID, ipc.MsgVersionResp, ipc.VersionRespPayload{
			Version: version.Current(),
			// What this daemon can actually be SENT, which the version string
			// cannot say for a build made from a branch — see the field.
			Requests: ipc.GatedRequests,
		})

	// state_req: a conn asks for the current full state, numbered like every
	// other state frame. No attach required.
	case ipc.MsgStateReq:
		d.handleStateReq(conn, msg)

	// hello: a conn stating its identity and protocol version. Answered with
	// hello_resp; it is what makes a conn non-legacy for replyError.
	case ipc.MsgHello:
		d.handleHello(conn, msg)

	// Token management — class local: refused from any TCP conn.
	case ipc.MsgTokenCreateReq:
		d.handleTokenCreateReq(conn, msg)
	case ipc.MsgTokenListReq:
		d.handleTokenListReq(conn, msg)
	case ipc.MsgTokenRevokeReq:
		d.handleTokenRevokeReq(conn, msg)

	// Session sync set-up. All but the status carry keys: class local.
	case ipc.MsgSyncTestReq:
		d.handleSyncTestReq(conn, msg)
	case ipc.MsgSyncSetupReq:
		d.handleSyncSetupReq(conn, msg)
	case ipc.MsgSyncOffReq:
		d.handleSyncOffReq(conn, msg)
	case ipc.MsgSyncStatusReq:
		d.handleSyncStatusReq(conn, msg)

	default:
		d.replyError(conn, msg, ipc.ErrCodeUnknownType, "unknown message type")
	}
}

// setPaneType stores a pane's plugin type under PluginMu.
//
// CreatePane PUBLISHES the pane into sm.panes before returning, so every write
// after that call lands on an object another connection's goroutine can already
// be reading — workspaceStateFromSnapshot captures Type under this lock and says
// so in its own comment. Two clients attaching at once is enough, because each
// conn is dispatched on its own goroutine: one builds the default workspace
// while the other builds the workspace state it is about to be sent.
//
// A function rather than the lock pair inlined at each call site, so the race
// regression test can drive the SAME code production does. The first version of
// that test hand-rolled the write, which meant it passed against the unguarded
// production code it was written to pin — verified by checking daemon.go out at
// the pre-fix commit and watching the suite stay green.
//
// Callers must NOT hold PluginMu: it is not reentrant, and doing so has
// deadlocked the whole daemon before (see emitEvent/detectBellEvent in
// .claude/rules/daemon-lifecycle.md). Safe to call while holding no lock, which
// is what every call site does — CreatePane releases sm.mu before returning.
func setPaneType(pane *Pane, typ string) {
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	pane.Type = typ
}

// setPaneCWD stores a pane's working directory under PluginMu.
//
// Same contract as setPaneType, and `.claude/rules/daemon-lifecycle.md` states
// it outright: "Pane.Type and Pane.CWD are also PluginMu-protected". Every
// reader already honours that — workspaceStateFromSnapshot, buildPaneInfos and
// buildPaneStatus each capture CWD under this lock and each say so — while
// handleUpdatePane wrote it bare, which is the half that was missing.
//
// The window is wider than the Type race CI caught. That one needed two clients
// attaching at the same instant; this one fires on every `cd` in every pane: the
// TUI's OSC 7 handler sets the pane CWD, handlePaneOutput sends MsgUpdatePane,
// and the write lands on a conn dispatch goroutine while the snapshot goroutine
// reads it. A Go string is a two-word (pointer, length) value, so a torn read is
// a mismatched pair — and that value is persisted to workspace.json, broadcast
// to every client, and handed to os.Stat on the next restore.
//
// The UNC rejection stays at the CALL SITE: it validates the incoming payload,
// which is a decision about what to store, not part of storing it.
func setPaneCWD(pane *Pane, cwd string) {
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	pane.CWD = cwd
}

func (d *Daemon) handleAttach(conn *ipc.Conn, msg *ipc.Message) {
	var attach ipc.AttachPayload
	if err := msg.DecodePayload(&attach); err != nil {
		log.Printf("handleAttach: decode: %v", err)
		return
	}

	// This is what makes the conn a CLIENT rather than just a connection — the
	// distinction the detached-session overlay stamp turns on. Recorded before
	// any of the work below, which has early returns of its own, and before
	// the 80x24 defaulting: the election reads the RAW geometry.
	//
	// A new client or a master change reaches the OTHER attached clients once
	// this attach is answered. The attaching conn gets none: its own state
	// below is built after this registration, so it already carries both.
	//
	// A read-only viewer attaches to WATCH: it never sizes anything, never
	// bootstraps a workspace, never kicks a child, never consumes the owner's
	// first-attach replay, and its CWD never becomes a default spawn
	// directory (defaultCWD's chain reads attached clients' cwd).
	readOnly := conn.Auth().ReadOnly()
	if readOnly {
		attach.CWD = ""
	}
	change, err := d.attachClient(conn, attach)
	if err != nil {
		d.refuseAttach(conn, msg, err)
		return
	}
	if change.any() {
		// The OTHER clients are the ones attached at registration, listed
		// under the registry's lock (change.others). A client that attaches
		// while this handler still runs gets its own attach state, built
		// after this registration; listing the others any later gave that
		// client a second frame with nothing new in it.
		others := change.others
		defer func() {
			if hook := d.attachNotifyHook.Load(); hook != nil {
				(*hook)()
			}
			d.sendStateToConns(others, "attach")
		}()
	}

	// Hold this conn off live pane output until its replay is sent, BEFORE
	// the state frame is built: from here every flush is either already in
	// the OutputBuf bytes the replay sends, or held and sent after it — the
	// replay and the live stream reach this client once each, in order
	// (outputhold.go). Every return below must end the hold, or the conn
	// stays off live output for good.
	d.beginOutputHold(conn)
	holdReleased := false
	defer func() {
		if !holdReleased {
			d.dropOutputHold(conn)
		}
	}()
	// end records, per pane, the stream position its OutputBuf replay ended
	// at — the point up to which this client already has the held bytes.
	end := make(map[string]uint64)

	// clientSize sizes the first pane of an empty workspace below, and new
	// panes whenever no master is elected (initialPaneSize).
	cols, rows := clampClientDim(attach.Cols), clampClientDim(attach.Rows)
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	if !readOnly {
		d.clientSize.Store(&terminalSize{cols: cols, rows: rows})
	}

	log.Printf("attach: client connected (%dx%d), tabs=%d, restored=%v",
		cols, rows, len(d.session.Tabs()), d.restored)

	// Create default workspace if empty (no tabs — neither fresh nor restored)
	if len(d.session.Tabs()) == 0 && !readOnly {
		log.Print("attach: creating default workspace (no tabs)")
		tab := d.session.CreateTab("Shell")
		// attachClient (above) already recorded attach.CWD on this conn's
		// client record, so defaultCWD's first candidate is this very attach.
		pane, _ := d.session.CreatePane(tab.ID, d.defaultCWD(conn))
		setPaneType(pane, "terminal")

		ptySession := apty.NewWithSize(cols, rows)
		if err := d.spawnPane(pane, ptySession, false); err != nil {
			log.Printf("failed to start PTY: %v", err)
		}
	}

	state := d.buildWorkspaceState()
	resp, _ := ipc.NewMessage(ipc.MsgWorkspaceState, state)
	// The attach's own id (spec 5b §3.5): a page ignores state frames until
	// the one answering ITS attach. The TUI attaches with no id and the MCP
	// bridge never attaches, so neither sees a change.
	resp.ID = msg.ID
	conn.Send(resp)

	// Replay buffered output so reconnecting clients see previous terminal content.
	// Skip ghost replay for plugins with GhostBuffer disabled.
	// Prefer GhostSnap (pure disk-loaded data) over OutputBuf on first connect
	// after restore — OutputBuf may be contaminated by respawned shell init output
	// (e.g., ConPTY clear screen sequences) that would wipe the historical content.
	for _, tab := range d.session.Tabs() {
		for _, pane := range d.session.Panes(tab.ID) {
			if pane.OutputBuf == nil {
				continue
			}
			// Type and GhostSnap are PluginMu-protected — a concurrent lazy
			// spawn (ensurePaneSpawned) can rewrite Type, and a second client's
			// attach (each IPC conn runs on its own goroutine) races the
			// take-and-clear of GhostSnap. Read Type, decide ghost eligibility,
			// and atomically take+clear GhostSnap in ONE lock span; then release
			// before the slow chunked replay (never hold PluginMu across I/O).
			pane.PluginMu.Lock()
			typ := pane.Type
			ghostEnabled := true
			if p := d.registry.Get(typ); p != nil && !p.Persistence.GhostBuffer {
				ghostEnabled = false
			}
			// A plugin's ghost_buffer is a DEFAULT; what the child is doing
			// right now overrides it. A pane on the alternate screen has no
			// replayable history — measured 2026-08-19 (issue #172), a
			// fullscreen claude-code buffer cut at an arbitrary point paints
			// torn escape sequences as literal text with most rows blank,
			// because that renderer transmits only the cells that changed
			// between frames. Its ghost_buffer = true was measured against the
			// CLASSIC renderer, where the stream really is coherent history.
			//
			// Detection rather than configuration, because a user's own plugin
			// TOML overrides the embedded default (so flipping the value
			// reaches no existing install), the value stays right for the
			// classic renderer, and `/tui fullscreen` can change the answer
			// mid-session. The pane falls through to redrawKick below, exactly
			// as an opted-out plugin does — which also repairs the frame,
			// where a replay leaves it torn.
			//
			// Read inside this span, beside Type and GhostSnap: it is a fact
			// about the process, not about the plugin, and the three have to
			// describe the same instant.
			//
			// GATED ON A DECLARED redraw_key, which is not a detail — it is
			// what makes this safe. Dropping the replay is only an improvement
			// where something can then repaint the pane, and `redrawKick`'s
			// fallback for a plugin with no key is a resize jiggle that a SHELL
			// ignores. `terminal` and `ssh` are exactly that shape
			// (ghost_buffer = true, no redraw_key), and `altScreen` is sticky:
			// a program killed without emitting rmcup — SIGKILL, a segfault, a
			// dropped ssh — leaves it true for the pane's whole life. Ungated,
			// a user whose `vim` was killed would get a BLANK pane on every
			// reattach forever, escapable only by restarting their shell. A
			// torn replay beats that; a repaint beats both.
			if p := d.registry.Get(typ); p != nil && p.Persistence.RedrawKey != "" && pane.MouseModes.altScreen {
				ghostEnabled = false
			}
			// Take-and-clear the restore snapshot on this attach WHATEVER we
			// decide to do with it. It is a one-shot for the first attach after
			// a restore, and leaving it behind for a pane that skipped its
			// replay — an opted-out plugin, or one on the alternate screen —
			// means a LATER attach can replay a previous daemon session's
			// screen into a live pane long after the child moved on. Reachable
			// without this: attach while `vim` is up, quit vim, attach again.
			// It also stops the snapshot being retained in memory (it counts
			// toward the pane's HeapBytes) for a pane that will never use it.
			//
			// A read-only viewer leaves it for the owner: it still sees the
			// snapshot, but the one-shot belongs to the client that drives
			// the pane.
			snap := pane.GhostSnap
			if !readOnly {
				pane.GhostSnap = nil
			}

			var ghost []byte
			source := "ghostsnap"
			if ghostEnabled {
				ghost = snap
				if ghost == nil {
					ghost = pane.OutputBuf.Bytes() // reconnect — use full buffer
					source = "outputbuf"
				} else if restoresOwnHistory(d.registry.Get(typ)) {
					// GhostSnap non-nil means this is the first attach after a
					// daemon restore, so this pane's child is being respawned
					// rather than reattached — and a session-resume strategy
					// hands that child its own transcript, which it repaints
					// from the top. Replaying our copy as well puts the same
					// conversation in the grid twice, with the join corrupted:
					// the child's first rows land wherever the replay left the
					// cursor, so its banner overwrites the middle of the saved
					// prompt line (reported 2026-08-02 and 2026-08-03).
					//
					// Scoped to GhostSnap deliberately. The OutputBuf path is a
					// reattach to a LIVE child that will not repaint anything,
					// where the replay is the only history there is — that is
					// the case ghost_buffer = true was measured against and it
					// is unchanged.
					ghost = nil
					source = "skipped-child-repaints"
					// What is skipped is the PREVIOUS session's bytes. Once the
					// respawned child has written, flushPaneOutput has handed
					// OutputBuf over to it (ghostSeeded cleared), so the buffer
					// is the child's own stream — the same bytes a reattach
					// replays, reproducing the screen the child already has.
					// Sending nothing here and leaning on the redraw kick left
					// the pane BLACK whenever that screen ignores Ctrl+L:
					// claude's first-run setup, its login prompt, a startup
					// error (2026-09-04 — a pane sat on the theme picker behind
					// an empty rectangle, and nothing on screen said why).
					//
					// The alt-screen override above still applies: a fullscreen
					// child's cut stream is torn, and there the kick remains
					// the better of the two. No scroll-out either — that is for
					// a DIFFERENT session's screen, and this is the child's own.
					if !pane.ghostSeeded && pane.OutputBuf.Len() > 0 {
						ghost = pane.OutputBuf.Bytes()
						source = "child-stream"
					}
				}
			}
			// Only a replay of OutputBuf's own bytes has a stream position,
			// read in this span with the Bytes() snapshot. A ghostsnap replay
			// is a PREVIOUS session's bytes, so every held byte of the new
			// child comes after it; a skipped replay covers nothing.
			if len(ghost) > 0 && (source == "outputbuf" || source == "child-stream") {
				end[pane.ID] = pane.outPos
			}
			// Captured in the same span as Type/GhostSnap: the redraw kick below
			// needs a live PTY, and reading it separately would race a restart.
			// Same discipline as handleResizePane — pointer under the lock, the
			// Resize syscall outside it.
			kickRunning := paneRunning(pane)
			pane.PluginMu.Unlock()
			if !ghostEnabled || len(ghost) == 0 {
				if source == "skipped-child-repaints" {
					log.Printf("attach: skipped ghost replay pane %s (type=%s, child restores its own history)",
						pane.ID, typ)
				}
				// Nothing was replayed, so this pane's rectangle is blank on the
				// client that just attached — even though the process behind it
				// is alive and mid-conversation. Ask the child to repaint —
				// unless the client is a read-only viewer: the kick is a key
				// written to the owner's PTY or a resize, both side effects.
				if kickRunning && !readOnly {
					d.redrawKick(pane, typ)
				}
				continue
			}
			log.Printf("attach: ghost replay pane %s (type=%s, source=%s, bytes=%d)",
				pane.ID, typ, source, len(ghost))
			sendGhostChunked(conn, pane.ID, ghost, d.shutdown)
			if source == "ghostsnap" {
				// A DIFFERENT session's screen was just drawn, and the child
				// about to paint over it positions absolutely against a screen
				// it believes is its own. Push the replay into scrollback so
				// the two never share a row. Only on this path: the outputbuf
				// replay is this child's own byte stream, so it reproduces the
				// screen the child already thinks it has.
				_, rows := paneSize(pane)
				sendGhostChunked(conn, pane.ID, ghostScrollOut(rows), d.shutdown)
			}
		}
	}

	// The replay is queued: send what was held behind it, then let live
	// output through.
	d.releaseOutputHold(conn, end)
	holdReleased = true

	// Replay pending notification events, OLDEST FIRST — this is a replay of
	// state transitions, not a listing. The TUI rebuilds each pane's work
	// state by applying these in order, so the newest-first storage order has
	// to be reversed or the reconstruction ends on the oldest event's state.
	// Blocking send for the same reason as ghost replay: up to MaxEvents (200)
	// critical frames in a burst would overflow the 64-slot critical queue and
	// force-close a busy client.
	for _, e := range d.events.EventsOldestFirst() {
		payload := toPaneEventPayload(e)
		evtMsg, _ := ipc.NewMessage(ipc.MsgPaneEvent, payload)
		if err := conn.SendBlocking(evtMsg, d.shutdown); err != nil {
			return // client disconnected or daemon shutting down
		}
	}

	// A pane stopped on a missing sbx sign-in offered its dialog when it
	// failed, possibly to nobody (sandbox_sbx_login.go). Offer it again,
	// after the state frame that carries the pane's SpawnError.
	d.replaySbxLoginOffers(conn)
}

// refuseAttach answers an attach whose client id belongs to another
// principal. The attach does not register. Its audit line goes through the
// same per-(conn, type)-per-minute limit as every other refusal: a client
// retrying an attach must not flood audit.log.
func (d *Daemon) refuseAttach(conn *ipc.Conn, msg *ipc.Message, err error) {
	auth := conn.Auth()
	if auth.ShouldAuditRefusal(msg.Type, time.Now()) {
		d.writeAudit(d.auditFor(conn, auth, auditEntry{Event: "refused", Type: ipc.MsgAttach, Reason: err.Error()}))
	}
	sendError(conn, msg.ID, msg.Type, ipc.ErrCodeRefused, err.Error())
}

// paneRunning reports a live process: a PTY and no exit code. Deferred,
// exited and placeholder panes are not running. The ONE copy of this check;
// the CALLER HOLDS pane.PluginMu, so it shares a lock span with whatever is
// read beside it — onPaneExit landing between two spans would pair a
// live-looking PTY with an exit code.
func paneRunning(pane *Pane) bool {
	return pane.PTY != nil && pane.ExitCode == nil
}

// sendGhostChunked sends a ghost buffer in 8 KB chunks with a 2 ms yield
// between each chunk. This prevents the TUI's Bubble Tea event loop from
// being starved by a single massive message — keyboard events can interleave
// between chunks. The 2 ms delay matches the live-output coalescing interval
// in streamPTYOutput, so ghost replay feels identical to fast live output.
// The done channel allows early abort if the daemon is shutting down or the
// client disconnects mid-replay.
// ghostScrollOut is the byte sequence that pushes a replayed session off the
// VISIBLE screen and into the emulator's scrollback, leaving blank rows for
// the respawned child to paint on.
//
// This is what makes a restored terminal coherent at all. The child paints
// with ABSOLUTE cursor positioning against a screen it believes it owns —
// PSReadLine redrawing an input line emits `CSI 1;30H`, row 1, column 30, one
// past a 29-character prompt — so a replayed screen underneath it does not
// merely look stale, it gets painted through: the fresh prompt appears at the
// top of the pane while the previous session's rows sit below it (reported
// 2026-08-03). No amount of repair at the join fixes that, because the child's
// row 1 and ours are different screens.
//
// Scrolling rather than clearing is the point: LF at the bottom row moves a
// line into scrollback, where the user can still reach it, while `CSI 2J`
// would erase it. A full `rows` of them is deliberate over-scroll — the daemon
// cannot know how many rows the replay actually occupied on the client, since
// that depends on wrapping — so a short buffer leaves some blank rows above
// the new session. Blank scrollback is a cosmetic cost; an under-scroll is the
// bug returning.
//
// The trailing HOME is the other half, and scrolling alone was not enough:
// blanking the screen leaves the cursor on the BOTTOM row, so the child's
// prompt is drawn there while the child's own model still has it on row 1 —
// and the next absolute redraw goes to row 1, so the prompt sits at the bottom
// of the pane and typing appears at the top. Homing first makes our origin and
// the child's the same row, which is what the child's absolute positioning has
// been asserting all along.
func ghostScrollOut(rows int) []byte {
	if rows <= 0 {
		rows = 24 // pane never sized (deferred, no client geometry yet)
	}
	out := bytes.Repeat([]byte("\r\n"), rows)
	return append(out, '\x1b', '[', 'H')
}

// restoresOwnHistory reports whether a plugin's resume strategy hands the
// respawned child a session id, so the child paints its own transcript back
// instead of depending on Quil's replay.
//
// Thin wrapper over the plugin method: the predicate now lives with the type it
// describes, so the TUI's restore checklist asks the same question instead of
// keeping its own hardcoded {claude-code, opencode} list. The daemon's call
// sites read unchanged.
func restoresOwnHistory(p *plugin.PanePlugin) bool {
	return p.RestoresOwnHistory()
}

func sendGhostChunked(conn *ipc.Conn, paneID string, data []byte, done <-chan struct{}) {
	const chunkSize = 8 * 1024 // 8 KB — typical PTY read size
	const chunkDelay = 2 * time.Millisecond

	for len(data) > 0 {
		n := chunkSize
		if n > len(data) {
			n = len(data)
		}
		msg, _ := ipc.NewMessage(ipc.MsgPaneOutput, ipc.PaneOutputPayload{
			PaneID: paneID,
			Data:   data[:n],
			Ghost:  true,
		})
		// Blocking send: replay volume routinely exceeds the critical queue
		// (32 chunks per full 256 KB buffer), and a freshly attached TUI is
		// busy applying workspace state. Backpressure must slow the replay,
		// not force-close the client (the production attach kick-loop).
		if err := conn.SendBlocking(msg, done); err != nil {
			return // client disconnected or daemon shutting down
		}
		data = data[n:]
		if len(data) > 0 {
			select {
			case <-done:
				return
			case <-time.After(chunkDelay):
			}
		}
	}
}

func (d *Daemon) handleCreateTab(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.CreateTabPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}

	// Resolved before the tab is minted, so a refused selection creates no
	// tab at all rather than one with a pane the request did not ask for.
	if fp := payload.FirstPane; fp != nil {
		args, err := d.applyNamedSelections(fp.Type, fp.InstanceArgs, fp.Toggles, fp.KubeContext)
		if err != nil {
			log.Printf("new tab: refused: %v", err)
			// No tab was minted, so the answer names none: the client keys a
			// new-tab worktree create by its branch.
			d.refuseCreate(conn, msg, "", fp.Worktree, err)
			return
		}
		fp.InstanceArgs, fp.Toggles, fp.KubeContext = args, nil, ""
	}

	// An empty or unknown ProjectID resolves to the active project inside
	// createTabLocked, which is exactly the historical behaviour.
	tab := d.session.CreateTabInProject(payload.ProjectID, payload.Name)
	d.session.SwitchTab(tab.ID)
	log.Printf("tab created: %s %q", tab.ID, tab.Name)

	// Every tab needs a pane, rooted at the OWNING project's directory (see
	// projectCWD) unless the client named one.
	//
	// The spec is a REQUEST, never the pane construction itself: TabID is the id
	// this daemon just minted, and the fields a first pane must not carry
	// (ReplacePaneID, Overlay) are absent from FirstPaneSpec by construction
	// rather than dropped here.
	spec := payload.FirstPane
	if spec == nil {
		spec = &ipc.FirstPaneSpec{}
	}
	// Validated HERE, before the branch is stored on a pane and broadcast, and
	// not only inside worktreeAddAndCreate — which runs on a worker goroutine
	// this function launches LAST, so by the time it validates, an unvalidated
	// name has already reached Pane.PreparingWorktree and gone out on a full
	// workspace_state frame to every attached client.
	//
	// worktree_add.go states the invariant: "Validated BEFORE any repository
	// write, so a bad name costs no git invocation, no permit and no slot — and
	// never reaches argv." A placeholder is not a repository write, but it is a
	// broadcast, and any IPC client can send create_tab (a pane's own child runs
	// as the same user and the socket is right there — the reachability the
	// DestroyPanePayload.RemoveWorktree design already accounts for).
	//
	// The check in worktreeAddAndCreate STAYS: handleCreatePane reaches it by
	// another route. The two are a ladder, not a duplicate — the arrangement
	// uniqueProjectName already uses.
	// BEFORE the validation below, and that order is the whole safety of this
	// block. firstPaneType downgrades to a terminal only while Worktree is
	// non-nil, so computing it AFTER a refusal dropped the spec hands back the
	// REQUESTED type — and firstPanePayload then attaches InstanceArgs and
	// ResumeSessionID, and the pane spawns in the repository ROOT. An agent
	// running with its own arguments in the main checkout is exactly the
	// isolation failure this path exists to prevent, reached by nothing more
	// than a branch name git would refuse, and any IPC client can send
	// create_tab. Pinned by TestHandleCreateTab_AnInvalidBranchStillLeavesAHarmlessPane.
	paneType := firstPaneType(*spec)
	if spec.Worktree != nil {
		if err := gitworktree.ValidateBranch(spec.Worktree.Branch); err != nil {
			// Reported to the requester exactly as the worktree path would have
			// reported it, so the client's own error handling is unchanged, and
			// the spec is dropped so the tab still opens with a usable pane
			// rather than nothing. The pane is the downgraded terminal the type
			// above already settled on — harmless, and carrying none of the
			// requested plugin's fields.
			log.Printf("new tab %s: worktree refused: %v", tab.ID, err)
			respondTo(conn, msg.ID, ipc.MsgCreatePaneResp, ipc.CreatePaneRespPayload{
				TabID:    tab.ID,
				Error:    err.Error(),
				Worktree: spec.Worktree,
			})
			spec.Worktree = nil
		}
	}
	cwd := d.resolveRequestedCWDRecording(spec.CWD, d.projectCWD(conn, tab.ProjectID))

	// The two construction paths are built SEPARATELY and share nothing but the
	// type and the directory. `create` and its plugin-field block used to sit
	// above the branch, unconditionally, while existing only for the ordinary
	// arm — so a reader had to check that the worktree arm ignored them.
	//
	// constructPaneAt, not createPaneAt: the tab and its pane are one change and
	// must reach clients as ONE frame. See the note on that split. A WORKTREE
	// request takes the placeholder path instead, and the difference is that it
	// spawns NOTHING — see constructPreparingPane.
	var pane *Pane
	var err error
	if spec.Worktree != nil {
		pane, err = d.constructPreparingPane(tab.ID, cwd, paneType, *spec)
	} else {
		pane, err = d.constructPaneAt(d.firstPanePayload(tab.ID, paneType, *spec), cwd, paneType)
	}
	if err != nil {
		log.Printf("new tab %s: %v", tab.ID, err)
	}

	if pane != nil && spec.Worktree != nil {
		defer d.holdCreateWorkers()()
	}
	d.broadcastState()
	d.requestSnapshot()

	// LAST, and only once the placeholder is on screen and broadcast.
	if pane != nil && spec.Worktree != nil {
		d.createFirstPaneWorktree(conn, msg.ID, tab.ID, pane.ID, *spec)
	}
}

// firstPanePayload builds the create payload for a new tab's ordinary first
// pane.
//
// The plugin fields ride along ONLY when the pane really is the requested
// one. When firstPaneType downgraded it — a worktree placeholder, or a spec
// naming no type at all — they belong to a DIFFERENT program, and
// resolveSpawnArgs REPLACES a plugin's own args with InstanceArgs whenever
// the pane has any: the placeholder would be spawned as
// `<shell> --dangerously-skip-permissions`. shellinit.Configure masks that
// on bash/zsh/pwsh by overwriting args and returns nil for sh/dash/fish and
// anything unrecognised, where the shell dies on its first instruction —
// so the "a failed add leaves a harmless terminal" guarantee would hold
// only on some hosts. ResumeSessionID goes with them: it would write a
// resume claim onto a terminal, which a snapshot inside the checkout window
// persists and a failed add leaves forever. createFirstPaneWorktree carries
// the full set on its own payload, so nothing is lost.
// Sandbox rides with them and MUST: this is the ordinary (no-worktree) arm of
// Ctrl+T, and it is the one that shipped dropping the field. `create_tab` with
// a sandbox spec and no worktree produced a claude pane running on the HOST, in
// the project root, with --dangerously-skip-permissions, no container and no
// error anywhere — the exact "never falls back to a host spawn" refusal the
// feature is built around, defeated by an omission in a hand-copy.
//
// FirstPaneSpec.Sandbox's own doc comment warned about this hand-copy and then
// named only createFirstPaneWorktree, which does copy it. Both copies are the
// hazard; a field added to FirstPaneSpec belongs in each.
func (d *Daemon) firstPanePayload(tabID, paneType string, spec ipc.FirstPaneSpec) ipc.CreatePanePayload {
	create := ipc.CreatePanePayload{TabID: tabID, Type: paneType}
	if paneType == spec.Type {
		create.InstanceName = spec.InstanceName
		create.InstanceArgs = spec.InstanceArgs
		create.ResumeSessionID = spec.ResumeSessionID
		create.Sandbox = spec.Sandbox
	}
	return create
}

// constructPreparingPane builds a new tab's first pane as a VISIBLE PLACEHOLDER
// for a worktree that is still being checked out: published into the tab like
// any other pane, with no child process and the branch recorded on it.
//
// The tab cannot simply wait pane-less — createFirstPaneWorktree spells out why
// (a blank active tab for the length of the checkout, persisted blank by any
// snapshot inside the window, and nothing that recovers it). What it CAN do is
// hold a pane that is honestly not ready, which is the half that was missing: the
// placeholder used to be a real terminal in the repository root, and a live shell
// is indistinguishable from a create that finished in the wrong tree. On a large
// monorepo that is minutes of looking finished, and a failed add left the shell
// standing with the reason only in quild.log.
//
// paneType comes from firstPaneType rather than a literal, so the placeholder and
// the downgrade decision cannot drift apart. It matters beyond tidiness: this is
// the type Alt+R would respawn on the error pane a failed add leaves, and the
// requested type there would start an agent in the main checkout — the isolation
// failure the whole path exists to prevent.
// The branch comes from the SPEC rather than as a fourth string parameter: four
// adjacent same-typed positionals is a signature where swapping cwd and paneType
// compiles silently, and the spec is what the call site already holds.
func (d *Daemon) constructPreparingPane(tabID, cwd, paneType string, spec ipc.FirstPaneSpec) (*Pane, error) {
	if spec.Worktree == nil {
		return nil, fmt.Errorf("create pane error: no worktree spec")
	}
	pane, err := d.session.CreatePane(tabID, cwd)
	if err != nil {
		return nil, fmt.Errorf("create pane error: %w", err)
	}
	branch := spec.Worktree.Branch
	// Under PluginMu for the reason constructPaneAt states: CreatePane has
	// already PUBLISHED the pane, so the snapshot and broadcast goroutines are
	// legitimate concurrent readers of both fields.
	pane.PluginMu.Lock()
	pane.Type = paneType
	pane.PreparingWorktree = branch
	pane.PluginMu.Unlock()
	log.Printf("pane created: %s (placeholder, tab=%s, awaiting worktree %s)", pane.ID, tabID, branch)
	return pane, nil
}

// firstPaneType is the type a new tab's first pane OPENS as, which is not
// always the type that was asked for.
//
// A worktree request opens as a terminal whatever it named. git has not made
// the directory yet — an add checks out a tree, seconds on a large repository —
// so the requested pane would spend that window in the project root. For an
// agent that IS the isolation failure the worktree exists to prevent: isolated
// in its directory and not in its history, invisible until somebody reads the
// diff days later. A shell sitting there for a few seconds costs nothing.
func firstPaneType(spec ipc.FirstPaneSpec) string {
	if spec.Worktree != nil || spec.Type == "" {
		return "terminal"
	}
	return spec.Type
}

// goCreateWorker runs f on a goroutine counted by createWG. The Add happens
// before the goroutine starts, so a Wait that returns has seen every worker
// started before it.
func (d *Daemon) goCreateWorker(f func()) {
	d.createWG.Add(1)
	go func() {
		defer d.createWG.Done()
		f()
	}()
}

// holdCreateWorkers counts a create worker that starts only AFTER the request's
// broadcast and answer have left (a split's checkout, a new tab's worktree),
// and returns the release. Taken before the request's work runs — so before
// its first broadcast — and released once the worker has been started, a
// client that has seen either finds the worker already counted; otherwise its
// Wait could run before the Add, the misuse sync.WaitGroup documents. Taking
// it for a request that starts no worker costs an Add and a Done.
func (d *Daemon) holdCreateWorkers() func() {
	d.createWG.Add(1)
	return d.createWG.Done
}

// createFirstPaneWorktree swaps a new tab's placeholder terminal for the pane
// that was actually requested, inside a worktree it creates first.
//
// It REPLAYS the ordinary worktree replace rather than adding a second
// create-in-a-worktree path: worktreeAddAndCreate already owns branch
// validation, the daemon-wide single-flight slot, the blocking-FS permit, the
// re-checks that cover a tab or target closed mid-checkout, and the cleanup
// that removes a checkout no pane ended up using.
//
// Creating the tab and then adding the worktree BEFORE any pane is the shape
// that looks simpler and is not: the tab would sit pane-less for the whole
// checkout — up to worktreeAddTimeout — broadcast to every client as a blank
// active tab with no placeholder to render, and PERSISTED that way by any
// snapshot landing inside the window. Nothing recovers it: ensureTabNotEmpty
// runs on destroy paths only, so a daemon crash mid-checkout restores a
// permanently empty tab. Replacing a pane that is already on screen has none of
// those properties — the placeholder is live throughout, a failure leaves it
// exactly where it is, and the swap arrives through ordinary broadcast
// reconciliation with no client-side placeholder bookkeeping.
//
// On a worker goroutine for the reason handleCreatePane's worktree branch is:
// this runs on the requesting conn's dispatch goroutine, where a checkout would
// block every message from that client, input included.
func (d *Daemon) createFirstPaneWorktree(conn *ipc.Conn, reqID, tabID, placeholderID string, spec ipc.FirstPaneSpec) {
	p := ipc.CreatePanePayload{
		TabID:           tabID,
		Type:            spec.Type,
		InstanceName:    spec.InstanceName,
		InstanceArgs:    spec.InstanceArgs,
		ResumeSessionID: spec.ResumeSessionID,
		ReplacePaneID:   placeholderID,
		Worktree:        spec.Worktree,
		// This hand-copy is exactly the omission FirstPaneSpec.Sandbox warns
		// about, and it was made anyway: the dialog's own designed flow — new
		// tab, worktree chosen, sandbox on — reaches the daemon through here,
		// so a spec that stopped at the field definition opened a tab whose
		// agent ran on the host. Any field added to FirstPaneSpec has to be
		// added here too.
		Sandbox: spec.Sandbox,
	}
	d.goCreateWorker(func() {
		resp := d.worktreeAddAndCreate(p)
		// A failure leaves the placeholder exactly where it is, so the reason
		// goes ON it. The client's own notice is a three-second status-bar flash
		// — the only one this path ever had, and easy to miss on a tab that has
		// just opened — after which the user is left looking at a pane that
		// cannot say why the agent they asked for never arrived.
		//
		// Swapped is the exception and cannot be inferred from Error: the swap
		// precedes the new pane's PTY spawn, so a spawn failure reports an error
		// with the placeholder already destroyed. Writing to it then would
		// resurrect nothing and the id resolves to no pane anyway; the guard is
		// what makes that explicit rather than accidental.
		if resp.Error != "" && !resp.Swapped {
			d.failPreparingPane(placeholderID, "worktree not created: "+resp.Error)
		}
		respondTo(conn, reqID, ipc.MsgCreatePaneResp, resp)
	})
}

// failPreparingPane turns a placeholder into the pane that explains itself.
//
// PreparingWorktree is cleared in the SAME step the error is written, or the
// pane renders a spinner for a checkout that is over — the confidently-wrong
// answer in the other direction. Both fields are broadcast-only, so this
// requests no snapshot: there is nothing on disk for it to change.
func (d *Daemon) failPreparingPane(paneID, reason string) {
	pane := d.session.Pane(paneID)
	if pane == nil {
		return // the tab was closed while the checkout ran
	}
	pane.PluginMu.Lock()
	pane.PreparingWorktree = ""
	pane.SpawnError = reason
	// The marker goes on for a FAILED add too, not only an interrupted one, and
	// leaving it off was the same bug on the other branch. SpawnError is
	// deliberately never persisted, so without this the next snapshot recorded
	// the pane with no marker and no error, at its recorded CWD — the repository
	// ROOT — and a daemon restart lazy-spawned a live shell there. "No worktree
	// was made" is exactly as true after a refusal as after an interruption.
	pane.WorktreeInterrupted = true
	pane.PluginMu.Unlock()
	d.broadcastState()
}

func (d *Daemon) handleDestroyTab(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.DestroyTabPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	log.Printf("tab destroy: %s", payload.TabID)
	// The owning project has to be read BEFORE the destroy: DestroyTab
	// de-registers the tab from it, so afterwards there is nothing left to
	// ask which project just lost a tab. TabProjectID, not Tab(id).ProjectID:
	// the latter reads the field off the LIVE *Tab pointer with no lock,
	// racing MoveTab/MergeProjects writing it under sm.mu on another conn's
	// dispatch goroutine.
	projectID, _ := d.session.TabProjectID(payload.TabID)
	// Capture the pane list before DestroyTab removes them from the session
	// maps, so we can clean up their artifacts after the tab is gone.
	panes := d.session.Panes(payload.TabID)
	// Read from the SAME pre-destroy capture, for the same reason: after
	// DestroyTab there is nothing left to ask which worktrees the tab owned.
	var worktrees []string
	var branches branchDeleteOpts
	if payload.RemoveWorktree {
		worktrees = ownedWorktreePaths(panes)
		branches = branchOpts(d.branchDeleteAllowed(conn, payload.DeleteBranch), payload.Confirmations, panes)
		branches.Unattended = d.closeUnattended(conn)
	}
	d.session.DestroyTab(payload.TabID)
	for _, p := range panes {
		d.cleanupPaneArtifacts(p.ID)
	}

	d.recoverEmptyProject(conn, projectID)

	d.broadcastState()
	d.requestSnapshot()

	// LAST, and on a worker: a removal shells out to git against a directory
	// that may be on a network mount, and this is the requesting client's
	// dispatch goroutine. Running it before the broadcast would also leave the
	// tab on screen for the length of the checkout deletion.
	//
	// Containers come down FIRST and are waited for, because each holds its
	// worktree as a bind mount and removeOwnedWorktrees gives up after three
	// attempts at 250 ms. Teardown harvests each pane's git objects on the
	// way, so closing a tab never loses commits made inside a container.
	closing := make([]string, 0, len(panes))
	for _, p := range panes {
		closing = append(closing, p.ID)
	}
	go func() {
		// Teardowns run concurrently with each other but ALL of them finish
		// before the worktrees go: they are independent containers, and a
		// tab can hold several.
		var wg sync.WaitGroup
		var held atomic.Bool
		for _, id := range closing {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				if !d.teardownSandbox(context.Background(), id) {
					held.Store(true)
				}
			}(id)
		}
		wg.Wait()
		// ONE surviving container is enough to cancel the removal for the
		// whole tab: the worktrees are shared across its panes, and
		// removeOwnedWorktrees forces the delete rather than failing on a busy
		// mount. Deferred to the next daemon start, like the teardown itself.
		if held.Load() {
			log.Printf("tab close: worktree removal skipped — a sandbox container is still running")
			return
		}
		if len(worktrees) > 0 {
			removeOwnedWorktreesFn(d, worktrees, branches)
		}
	}()
}

// recoverEmptyProject re-creates a shell tab for a project that has no tabs
// left, and returns without doing anything when it still has some.
//
// The guard is PER PROJECT, not per workspace. A workspace-wide
// `len(Tabs()) == 0` test leaves project A empty whenever project B still has
// tabs, and an empty ACTIVE project renders as a blank screen with no tab bar:
// there is nothing to click and nothing to close. "Deleting the last tab
// auto-creates a new Shell tab" is an always-on invariant of this codebase, and
// projects made it an invariant per project.
//
// projectID may be empty or unknown — a tab from a pre-project snapshot, or one
// whose project a racing DestroyProject removed. projectIsEmpty falls back to
// the workspace-wide test there, and createTabLocked resolves the empty ID to
// the active project or bootstraps one, so the workspace still recovers.
func (d *Daemon) recoverEmptyProject(conn *ipc.Conn, projectID string) {
	if !d.projectIsEmpty(projectID) {
		return
	}
	tab := d.session.CreateTabInProject(projectID, "Shell")
	pane, err := d.session.CreatePane(tab.ID, d.projectCWD(conn, tab.ProjectID))
	if err != nil {
		log.Printf("recover empty project %q: create pane: %v", projectID, err)
		return
	}
	setPaneType(pane, "terminal")
	// Match the attached client's size even when this project has no sibling.
	if err := d.spawnPane(pane, d.newPaneSession(pane), false); err != nil {
		log.Printf("failed to start replacement shell: %v", err)
	}
	// DestroyTab moves the GLOBAL active tab to tabOrder[0], which can belong
	// to a different project. If the project we just repaired is the one the
	// user is looking at, the replacement is the tab they should land on.
	if tab.ProjectID == d.session.ActiveProject() {
		d.session.SwitchTab(tab.ID)
	}
}

// projectIsEmpty reports whether projectID names a project with no tabs left.
// An empty or unknown ID falls back to the workspace-wide test — the
// pre-project behaviour, and still the right answer for a tab that belongs to
// no project the daemon knows about.
func (d *Daemon) projectIsEmpty(projectID string) bool {
	if projectID != "" {
		for _, p := range d.session.Projects() {
			if p.ID == projectID {
				return len(p.TabIDs) == 0
			}
		}
	}
	return len(d.session.Tabs()) == 0
}

// projectCWD is the directory a new tab in projectID starts its shell in: the
// project's own RootDir when it names a real directory on THIS machine, else
// the daemon's default.
//
// Without this the root directory a user picks in the New Project dialog is
// collected, validated, persisted and editable while never being used for
// anything — every tab in every project opens in the daemon's own CWD. A stale
// value falls back rather than failing the spawn: a snapshot can outlive the
// directory it names, and can be restored on a machine where that path never
// existed.
func (d *Daemon) projectCWD(conn *ipc.Conn, projectID string) string {
	if projectID == "" {
		return d.defaultCWD(conn)
	}
	for _, p := range d.session.Projects() {
		if p.ID != projectID {
			continue
		}
		// Bounded: this runs on the conn's dispatch goroutine, and a root on a
		// dead mount would park every pane on the daemon behind it. A refused
		// permit or a timeout falls through to the default exactly as a stale
		// path does — the function already treats "cannot use this" as a
		// fallback case, so no new semantics.
		if dir := resolveSpawnDirWithin(p.RootDir, spawnDirProbeTimeout); dir != "" {
			return dir
		}
		break
	}
	return d.defaultCWD(conn)
}

func (d *Daemon) handleSwitchTab(msg *ipc.Message) {
	var payload ipc.SwitchTabPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	log.Printf("tab switch: %s", payload.TabID)
	d.session.SwitchTab(payload.TabID)
	d.ensureTabSpawned(payload.TabID)
	d.broadcastState()
	d.requestSnapshot()
}

func (d *Daemon) handleUpdateTab(msg *ipc.Message) {
	var payload ipc.UpdateTabPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}

	if !d.session.UpdateTab(payload.TabID, payload.Name, payload.Color, payload.ClearColor) {
		return
	}

	d.broadcastState()
	d.requestSnapshot()
}

func (d *Daemon) handleReorderTab(msg *ipc.Message) {
	var payload ipc.ReorderTabPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	if !d.session.ReorderTab(payload.TabID, payload.NewIndex) {
		// No-op: tab missing or already at requested index. Don't
		// broadcast — saves a wave of needless state-update traffic during
		// a drag that hasn't crossed a tab boundary yet.
		return
	}
	d.broadcastState()
	d.requestSnapshot()
}

// handleMoveTab reassigns a tab to another project. Unlike handleReorderTab
// and handleUpdateTab, it answers the requester ITSELF rather than through
// the dispatch arm's tabIDKnown+answerOp pattern: a move has more than one
// failure shape (unknown tab, unknown project) and its own no-op, none of
// which "no such tab" alone can distinguish. The TUI sends no ID and gets
// nothing back either way, exactly as every other answerOp call; this is
// included so a future MCP tool needs no daemon change.
func (d *Daemon) handleMoveTab(conn *ipc.Conn, msg *ipc.Message) {
	var p ipc.MoveTabPayload
	if err := msg.DecodePayload(&p); err != nil {
		log.Printf("move tab: malformed payload: %v", err)
		answerOp(conn, msg, ipc.MsgTabOpResp, "", false, "malformed payload")
		return
	}

	from, res := d.session.MoveTab(p.TabID, p.ProjectID)
	switch res {
	case moveTabUnknownTab:
		log.Printf("move tab %s: no such tab", p.TabID)
		answerOp(conn, msg, ipc.MsgTabOpResp, p.TabID, false, "no such tab")
		return
	case moveTabUnknownProject:
		log.Printf("move tab %s to %s: no such project", p.TabID, p.ProjectID)
		answerOp(conn, msg, ipc.MsgTabOpResp, p.TabID, false, "no such project")
		return
	case moveTabNoop:
		// Already in that project. No broadcast, no snapshot — the same
		// precedent ReorderTab sets for a drag that changed nothing.
		answerOp(conn, msg, ipc.MsgTabOpResp, p.TabID, true, "")
		return
	}

	// Moving the source project's LAST tab out leaves it exactly as empty as
	// DestroyTab leaves one, and owes the same replacement Shell tab.
	d.recoverEmptyProject(conn, from)
	// Each project keeps its OWN ActiveTab, and that is independent of the
	// daemon's single GLOBAL active project/tab (sm.activeProject/activeTab):
	// several clients can each be looking at a different project, so a
	// second client can have switched the daemon globally to some OTHER
	// project while a first client — still viewing the source — is the one
	// that just moved a tab out of it. Spawning only ActiveTabID() then
	// misses the source's own successor whenever the source is not the
	// globally active project, leaving that client on a restore indicator
	// with no PTY behind it until it switches tabs again.
	//
	// Spawn every per-project selection this move touched: the source's new
	// ActiveTab (the successor, or recoverEmptyProject's Shell tab — read
	// AFTER that call, since it can be what set it), the moved tab itself
	// (now the target's ActiveTab), and the global active tab for the
	// ordinary single-client case. ensureTabSpawned is idempotent
	// (ensurePaneSpawned returns early once a PTY exists or Pending is
	// false), so calling it three times over — often on the very same tab —
	// costs nothing.
	if srcActive, ok := d.session.ProjectActiveTab(from); ok && srcActive != "" {
		d.ensureTabSpawned(srcActive)
	}
	d.ensureTabSpawned(p.TabID)
	d.ensureTabSpawned(d.session.ActiveTabID())
	d.broadcastState()
	d.requestSnapshot()
	answerOp(conn, msg, ipc.MsgTabOpResp, p.TabID, true, "")
}

func (d *Daemon) handleCreatePane(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.CreatePanePayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}

	// Named selections become arguments HERE, once, before any branch
	// (worktree, replace, ordinary), so every route spawns the same argv.
	args, err := d.applyNamedSelections(payload.Type, payload.InstanceArgs, payload.Toggles, payload.KubeContext)
	if err != nil {
		log.Printf("create pane: refused: %v", err)
		d.refuseCreate(conn, msg, payload.TabID, payload.Worktree, err)
		return
	}
	payload.InstanceArgs, payload.Toggles, payload.KubeContext = args, nil, ""

	// A create carrying a worktree spec goes to a WORKER goroutine and answers
	// the requester directly. `git worktree add` checks out a tree — seconds on
	// a large repository — and this function runs on the requesting conn's
	// dispatch goroutine, where that blocks every message from that client,
	// input included. Same hazard that moved browse, discover and
	// claudesessions onto workers.
	//
	// The response is a request-response pair rather than a broadcast: the
	// requester holds a layout placeholder armed before the send, and a
	// broadcast would put one client's failure in front of every other client
	// while giving the requester nothing correlatable to unwind with.
	if payload.Worktree != nil {
		d.goCreateWorker(func() {
			// On the worker too: recording stats the directory, which can take
			// up to spawnDirProbeTimeout on a dead mount.
			d.recordRequestedCWD(payload.CWD)
			respondTo(conn, msg.ID, ipc.MsgCreatePaneResp, d.worktreeAddAndCreate(payload))
		})
		return
	}

	logger.Debug("create pane: received payload cwd=%q type=%s", payload.CWD, payload.Type)
	// An overlay (lazygit/hunk toggle) names its host tab's repo root, not a
	// folder the user or agent picked, and only a picked folder belongs on the
	// recent list — recording this one too would push the same repo root to
	// the front every time Alt+G runs. Neither overlay branch below records.
	//
	// An overlay's folder is also never substituted. The tool exists to show
	// THAT folder (a repository, or a directory for yazi), so opening it in
	// the fallback directory answers a question nobody asked. The TUI checks
	// the folder first; this covers one deleted between that check and here.
	var cwd string
	if payload.Overlay && payload.CWD != "" {
		cwd = resolveSpawnDirWithin(payload.CWD, spawnDirProbeTimeout)
		if cwd == "" {
			log.Printf("create pane: overlay %s refused: cwd %q is missing, not a directory, or did not answer in time", payload.Type, payload.CWD)
			return
		}
	} else if payload.Overlay {
		cwd = d.defaultCWD(conn)
	} else if src, fromPane := d.splitSourceCWD(payload); fromPane {
		// The folder of the pane split from, not one the user picked, so it
		// is never recorded as recent. A folder that is gone, or a sandbox
		// pane (src is "" for one), falls back to the project root — as a
		// new tab does — and only then to the client's own directory.
		projectID, _ := d.session.TabProjectID(payload.TabID)
		cwd = d.resolveRequestedCWD(src, d.projectCWD(conn, projectID))
	} else {
		cwd = d.resolveRequestedCWDRecording(payload.CWD, d.defaultCWD(conn))
	}

	// Determine pane type
	paneType := payload.Type
	if paneType == "" {
		paneType = "terminal"
	}

	// Replace mode: atomically swap old pane for new one
	if payload.ReplacePaneID != "" {
		d.handleReplacePane(payload, cwd, paneType)
		return
	}

	if _, err := d.createPaneAt(payload, cwd, paneType); err != nil {
		log.Printf("%v", err)
		return
	}
}

// resolveRequestedCWD validates a client-supplied directory and answers the
// fallback when it cannot be used.
//
// The TUI dialog already validates what it sends, but the IPC socket is
// reachable by other clients (the MCP bridge, future tooling), and the daemon
// should be authoritative. On any failure (gone / not a directory / stat error)
// the fallback is used rather than aborting the spawn.
//
// Symlinks are re-resolved here too: the TUI calls EvalSymlinks before sending,
// but a symlink swap between the TUI's Stat and the daemon's spawn would
// otherwise redirect the child process to a different directory. Doing the
// resolve once more daemon-side NARROWS that window from client-to-daemon down
// to daemon-internal — it does not close it. The gap between this resolve and
// the child's own chdir remains, and closing it would need an fd-based spawn.
//
// The FALLBACK is a parameter rather than d.defaultCWD() baked in, because the
// two call sites disagree about it and the disagreement is load-bearing: a pane
// created into an existing tab belongs to the client's directory, while a new
// TAB is rooted at its project (see projectCWD). Hardcoding the pane answer
// here would silently stop new tabs opening in the project root — a regression
// in the projects feature, caused from inside the pane feature.
func (d *Daemon) resolveRequestedCWD(cwd, fallback string) string {
	if cwd == "" {
		return fallback
	}
	// Through resolveSpawnDirWithin, never an inline os.Stat: this runs on the
	// requesting connection's dispatch goroutine, and the value comes off the
	// WIRE. A path on a dead NFS/SMB mount parks that goroutine in an
	// uninterruptible syscall and with it every later message from that client,
	// input included — the wedge class that primitive's own doc comment says it
	// was written to remove from the other two spawn-CWD resolvers. It claims a
	// permit, shares one deadline across the stat and the symlink resolution,
	// and answers "" for "could not use this", which is exactly this function's
	// fallback condition.
	if dir := resolveSpawnDirWithin(cwd, spawnDirProbeTimeout); dir != "" {
		return dir
	}
	log.Printf("spawn cwd: rejecting %q (missing, not a directory, or did not answer in time); using %q", cwd, fallback)
	return fallback
}

// createPaneAt is the pane construction every create path shares: allocate,
// apply the payload's plugin fields, claim a resume session, spawn, publish.
//
// Extracted rather than copied because the worktree path needs all of it and
// none of handleCreatePane's cwd fallback — see createPaneInWorktree, where
// substituting the daemon's directory for a missing worktree would defeat the
// isolation the pane exists for.
//
// A spawn failure returns the pane alongside the error, so a caller that must
// leave nothing behind can destroy it. handleCreatePane deliberately does not:
// its historical behaviour is to leave the PTY-less pane in place and log,
// and the next workspace broadcast shows it as exited.
func (d *Daemon) createPaneAt(payload ipc.CreatePanePayload, cwd, paneType string) (*Pane, error) {
	pane, err := d.constructPaneAt(payload, cwd, paneType)
	if err != nil {
		return pane, err
	}
	d.broadcastState()
	d.requestSnapshot()
	return pane, nil
}

// constructPaneAt is createPaneAt without the publish to clients — validate,
// publish into the session, claim a resume session, spawn. Its callers
// (handleCreatePane, handleCreateTab, handleCreateTabReq, templates) keep
// their behaviour; the steps live in buildPane, which split_pane_req shares.
//
// Split out for handleCreateTab, which creates a tab AND its first pane and
// must emit ONE workspace-state frame for the pair. Calling createPaneAt there
// would put two full frames back to back on the 64-slot must-deliver queue for
// every new tab — the 2026-08-09 force-disconnect shape — and each frame also
// drives a full applyWorkspaceState reconciliation on every attached client.
//
// An overlay takes the tab's one overlay slot (PublishPane): the same kind on
// the same repository reuses the overlay already there, anything else
// replaces it.
//
// A spawn failure returns the pane alongside the error, so a caller that must
// leave nothing behind can destroy it.
func (d *Daemon) constructPaneAt(payload ipc.CreatePanePayload, cwd, paneType string) (*Pane, error) {
	slot := paneSlot{TabID: payload.TabID}
	if payload.Overlay {
		slot.OverlayKey = overlayKey(paneType, cwd)
	}
	pane, _, err := d.buildPane(payload, cwd, paneType, buildOpts{Slot: slot})
	return pane, err
}

// buildOpts tunes buildPane for split_pane_req.
type buildOpts struct {
	Slot paneSlot
	// StrictResume refuses a resume session another pane claimed between
	// validation and publish, instead of starting a fresh session.
	StrictResume bool
	// KeepLostClaimPane leaves the pane of a lost strict claim published and
	// unbroadcast, for the caller to remove: a new tab removes it WITH the tab
	// in one lock hold, so no client is ever sent the tab empty (a frame for
	// the empty tab, then one for no tab — and a concurrent broadcast could
	// land between a separate pane destroy and tab destroy).
	KeepLostClaimPane bool
}

// buildResult is buildPane's report beside the pane: see buildPane.
type buildResult struct {
	Notice    string
	LayoutRev uint64
}

// errResumeTaken is buildPane's refusal for a lost resume claim. pane is the
// refused pane, still published when the caller asked KeepLostClaimPane.
type errResumeTaken struct{ holder, pane string }

func (e *errResumeTaken) Error() string {
	return "that Claude session is already open in pane " + e.holder
}

// buildPane is the shared pane construction, in the order spec 5b §3.3
// fixes: (1) build and validate the pane UNPUBLISHED — the sandbox probe can
// take seconds and holds no lock; (2) PublishPane, the one sm.mu hold;
// (2b) claim the resume session, now that the pane is visible to a racing
// create; (3) spawn outside every lock. The caller broadcasts.
//
// buildResult carries what the answer needs: the stored tree's revision as
// this create's publish left it (never re-read later, which could name a
// revision a later change produced), and a notice for an answer that
// succeeded with a difference the user asked not to have (R3-b: a replace
// whose resume claim was lost starts a fresh session).
//
// A spawn failure returns the pane with the error and leaves it in its slot
// with SpawnError set, as before.
func (d *Daemon) buildPane(payload ipc.CreatePanePayload, cwd, paneType string, opts buildOpts) (*Pane, buildResult, error) {
	pane := d.session.NewPane(cwd)
	// Unpublished: no other goroutine can see these fields yet, so they need
	// no PluginMu. They used to be written after CreatePane had published the
	// pane, which is why the race detector once reported them against any
	// concurrent reader of Type.
	pane.Type = paneType
	pane.InstanceName = payload.InstanceName
	pane.InstanceArgs = payload.InstanceArgs
	pane.QuilMCP = payload.QuilMCP
	if payload.Overlay {
		// treeless before publish, so no tree operation in the publish hold
		// or after it can place the overlay in the tab's layout.
		pane.treeless = true
		pane.Overlay = true
		pane.OverlayShownAt = time.Now()
		// Overlay panes are muted at the source: a hidden lazygit
		// refreshing must not ping the notification sidebar.
		pane.Muted = true
	}
	// The sandbox spec joins the fields above, and its absence here was the
	// whole feature failing open: spawnPane gates the container branch on
	// pane.SandboxImage, so a create that never set it ran the agent on the
	// host. A REJECTED image creates nothing — the user asked for isolation,
	// and quietly not providing it is the one outcome that must never happen.
	if err := d.applySandboxSpecFor(pane, payload.Sandbox); err != nil {
		return nil, buildResult{}, err
	}
	res, err := d.session.PublishPane(pane, opts.Slot)
	if err != nil {
		return nil, buildResult{}, fmt.Errorf("create pane error: %w", err)
	}
	d.finishDetached(res)
	if res.Reused {
		return res.Pane, buildResult{LayoutRev: res.LayoutRev}, nil
	}
	if payload.Overlay {
		d.enforceOverlayCap(pane.ID)
	}
	built := buildResult{LayoutRev: res.LayoutRev}
	if payload.ResumeSessionID != "" {
		if holder, ok := d.claimResumeSessionID(pane, payload.ResumeSessionID); !ok && opts.StrictResume {
			if opts.Slot.ReplaceID == "" {
				d.cleanupPaneArtifacts(pane.ID)
				if opts.KeepLostClaimPane {
					return nil, buildResult{}, &errResumeTaken{holder: holder, pane: pane.ID}
				}
				_ = d.session.DestroyPane(pane.ID)
				// The pane was published, so a broadcast or snapshot may
				// already carry it: announce that it is gone, or a client
				// keeps a pane that no longer exists.
				d.broadcastState()
				d.requestSnapshot()
				return nil, buildResult{}, &errResumeTaken{holder: holder}
			}
			built.Notice = "that Claude session was opened in pane " + holder + " meanwhile; this pane started a fresh session"
		}
	}
	log.Printf("pane created: %s (type=%s, tab=%s, overlay=%v)", pane.ID, paneType, opts.Slot.TabID, payload.Overlay)

	// Size before spawn: the child can paint before a hidden tab's resize lands.
	ptySession := d.newPaneSession(pane)
	if err := d.spawnPane(pane, ptySession, false); err != nil {
		// Recorded ON THE PANE, not only returned. Every caller of this
		// function logged the error and moved on, so a pane that failed to
		// spawn was published, broadcast, and drawn as an EMPTY RECTANGLE —
		// the reason for it reachable only by reading quild.log. A sandbox
		// refusal is the case that makes this unacceptable: those exist
		// precisely so the user is told rather than silently given an
		// un-isolated pane, and a black pane tells them nothing.
		//
		// Under PluginMu because PublishPane has published the pane and a
		// snapshot or broadcast goroutine may be reading it. Not persisted —
		// spawnPane clears it on a later success, and a stale error surviving
		// a restart would describe a condition that may be long gone.
		pane.PluginMu.Lock()
		pane.SpawnError = err.Error()
		pane.PluginMu.Unlock()
		return pane, built, fmt.Errorf("start PTY error: %w", err)
	}
	return pane, built, nil
}

// finishDetached closes what PublishPane took out of the session, off-lock:
// the overlay a create replaced, or the pane a replace removed.
func (d *Daemon) finishDetached(res publishResult) {
	for _, old := range []*Pane{res.Evicted, res.Replaced} {
		if old == nil {
			continue
		}
		d.cleanupPaneArtifacts(old.ID)
		releasePanes([]*Pane{old})
		go d.teardownSandbox(context.Background(), old.ID)
	}
	if res.Evicted != nil {
		log.Printf("overlay replace: %s (another kind or repo took the tab's slot)", res.Evicted.ID)
	}
}

// overlayKey names an overlay's kind and repository: the tab's one slot is
// reused only for the same pair.
//
// The repository is normalized first: the TUI and a browser can name one
// repository in two spellings (a symlink, a trailing separator, or on Windows
// a different letter case), and two spellings would evict an overlay that
// should have been reused.
func overlayKey(kind, repo string) string { return kind + "\x00" + normalizeRepoKey(repo) }

// normalizeRepoKey resolves symlinks (keeping the path as given when that
// fails or does not answer in time) and cleans it. Windows paths are
// case-insensitive, so they are also case-folded there.
func normalizeRepoKey(repo string) string {
	if repo == "" {
		return ""
	}
	if r, ok := evalSymlinksWithin(repo, repoKeyProbeTimeout); ok {
		repo = r
	}
	repo = filepath.Clean(repo)
	if runtime.GOOS == "windows" {
		repo = strings.ToLower(repo)
	}
	return repo
}

// repoKeyProbeTimeout bounds the symlink resolution in normalizeRepoKey. It
// runs on a create's dispatch goroutine, and a repository on a dead mount
// would otherwise park it in a syscall. A var so a test can shorten it.
var repoKeyProbeTimeout = 2 * time.Second

// evalSymlinksPath is the seam the bounded resolution goes through, like
// statPath: a resolution that never returns cannot be produced on demand.
var evalSymlinksPath = filepath.EvalSymlinks

// evalSymlinksWithin resolves path's symlinks under the process-wide budget
// of blocking filesystem calls (claimBlockingFSCall). ok is false when it
// failed, was refused a slot, or did not answer within d; the caller keeps
// the path as given.
func evalSymlinksWithin(path string, d time.Duration) (string, bool) {
	if d <= 0 || !claimBlockingFSCall() {
		return "", false
	}
	type result struct {
		path string
		err  error
	}
	// Read on the caller's goroutine: the worker may outlive the call.
	eval := evalSymlinksPath
	ch := make(chan result, 1)
	go func() {
		defer releaseBlockingFSCall()
		r, err := eval(path)
		ch <- result{r, err}
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.path, r.err == nil
	case <-timer.C:
		return "", false
	}
}

// handleReplacePane is the fire-and-forget entry point: it logs what
// replacePaneAt reports and returns. Kept so the ordinary replace path behaves
// exactly as it always has — errors are logged and the next broadcast shows
// the result — while the worktree path, which must ANSWER its requester, uses
// replacePaneAt directly.
func (d *Daemon) handleReplacePane(payload ipc.CreatePanePayload, cwd, paneType string) {
	if _, _, err := d.replacePaneAt(payload, cwd, paneType); err != nil {
		log.Printf("replace pane: %v", err)
	}
}

// replacePaneAt is the replace counterpart of createPaneAt: swap the old pane
// for a new one at cwd, and report what happened.
//
// Returning the error rather than logging it is what lets the worktree path
// reuse this. That path creates the worktree FIRST and only reaches here once
// git has succeeded, so the pane being replaced is never destroyed on behalf of
// a worktree that does not exist — which was the whole reason the combination
// used to be refused.
//
// The second return says whether the OLD pane was actually removed. It is not
// derivable from the error: the swap happens before the new pane's PTY spawns,
// so a spawn failure returns an error with the old pane already gone. The
// worktree path forwards it to the client as CreatePaneRespPayload.Swapped,
// which is what stops the client restoring a pane the daemon has destroyed.
func (d *Daemon) replacePaneAt(payload ipc.CreatePanePayload, cwd, paneType string) (*Pane, bool, error) {
	newPane := d.session.NewPane(cwd)
	newPane.Type = paneType
	newPane.InstanceName = payload.InstanceName
	newPane.InstanceArgs = payload.InstanceArgs
	newPane.QuilMCP = payload.QuilMCP
	// Before the swap, deliberately. This pane is not published yet, so a
	// refusal costs nothing — whereas past ReplacePane the OLD pane is gone
	// whatever else fails, and refusing there would leave the tab short a
	// pane to satisfy a validation the caller could have failed earlier.
	if err := d.applySandboxSpecFor(newPane, payload.Sandbox); err != nil {
		return nil, false, err
	}
	log.Printf("pane replace: %s -> %s (type=%s)", payload.ReplacePaneID, newPane.ID, paneType)

	// Atomically swap old → new in the tab's pane list
	if err := d.session.ReplacePane(payload.ReplacePaneID, newPane); err != nil {
		return nil, false, fmt.Errorf("swap error: %w", err)
	}
	// From here on the old pane is GONE, whatever else fails.
	// The old pane is no longer reachable via the session — clean up its
	// hook artifacts so the spool watcher stops re-polling a dead file.
	d.cleanupPaneArtifacts(payload.ReplacePaneID)
	// And its container, if it had one. A replace destroys the old pane as
	// surely as a close does — the worktree-replace path is exactly how a
	// sandbox pane is created into a fresh worktree, so the placeholder it
	// supersedes is a routine case rather than a rare one.
	go d.teardownSandbox(context.Background(), payload.ReplacePaneID)

	// Claim the resume target only once the pane is published, so the claim is
	// visible to a create racing on the same session (the occupancy scan walks
	// the session maps).
	d.applyResumeSessionID(newPane, payload.ResumeSessionID)

	ptySession := d.newPaneSession(newPane)
	if err := d.spawnPane(newPane, ptySession, false); err != nil {
		d.session.DestroyPane(newPane.ID)
		// The tab can now be EMPTY, and for one caller it always is: the
		// new-tab worktree flow replaces the tab's ONLY pane, so a spawn
		// failure here left a tab with nothing in it — nothing to click,
		// nothing to close — against handleCreateTab's own "the tab must never
		// be pane-less" invariant. Reachable whenever the requested plugin's
		// binary is missing. createFirstPaneWorktree cannot repair it either:
		// it skips failPreparingPane precisely because the swap happened, so
		// the user's only notice was a three-second flash over a blank tab.
		//
		// Recovered with a pane that has NO child and carries the reason,
		// rather than by ensureTabNotEmpty's replacement shell: a shell would
		// be a live child underneath renderSpawnError's block, which is the
		// hazard the restart guard exists to prevent, one path over.
		recovered := d.recoverEmptyTab(payload.TabID, fmt.Sprintf("pane could not start: %v", err))
		d.broadcastState()
		d.requestSnapshot()
		// swapped=true: the old pane went with the swap above and is not coming
		// back, even though this is an error.
		failed := fmt.Errorf("start PTY (dead pane removed): %w", err)
		if recovered {
			return nil, true, &tabRecoveredError{failed}
		}
		return nil, true, failed
	}
	d.broadcastState()
	d.requestSnapshot()
	return newPane, true, nil
}

// cleanupPaneArtifacts tears down everything keyed by paneID outside the
// session maps: the hook spool file + offset/parse-error entries, the
// ingester's pending coalescers and rate buckets, and the persisted
// session-id files. MUST be called on every pane-destruction path —
// destroy-pane, destroy-tab, replace — or the daemon leaks the map entries
// and re-polls the dead spool file every 200 ms until restart.
//
// Ordering relative to the PTY close does not matter for correctness: a
// dying hook process can recreate the spool/session-id file after cleanup,
// but emitHookEvent drops events for panes absent from the session, so the
// residue is a small bounded file until the next daemon restart (Init removes
// stale spools). Call it before or after the session delete, whichever reads
// better at the call site.
//
// "Small bounded file" is about BYTES; the cost that bit was the COUNT. Init
// used to truncate rather than unlink, so every spool file ever created
// survived every restart as a zero-byte husk and Tick kept paying
// open+stat+close on it 5x/s. Production 2026-08-18: 349 files for 37 live
// panes, ~7,000 handle ops/sec, 21% of a core in kernel time.
func (d *Daemon) cleanupPaneArtifacts(paneID string) {
	d.cleanupPaneRuntime(paneID)
	d.removeSessionRecords(paneID)
	if err := os.Remove(panehistory.Path(config.QuilDir(), paneID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("cleanup pane %s: remove history: %v", paneID, err)
	}
}

// cleanupPaneRuntime is the part of cleanupPaneArtifacts that touches no file a
// restore could need: archivePane removes those itself, in its own order.
func (d *Daemon) cleanupPaneRuntime(paneID string) {
	// Delegated tasks aimed at this pane end here, with the reason, because
	// this is the one funnel every destruction path shares and nothing else
	// can end them: the task state machine only advances on events for a pane
	// the session still holds. See failTasksForPane (task.go).
	d.failTasksForPane(paneID, "pane destroyed")
	d.agentWT.forgetPane(paneID)
	// Overlay visibility claims are keyed by pane id, so a destroyed overlay
	// would otherwise leave its id in every live client's claim set — in a
	// daemon that runs for weeks, one entry per overlay ever opened.
	d.forgetOverlayClaimsFor(paneID)
	if d.hookSpool != nil {
		d.hookSpool.Cleanup(paneID)
	}
	if d.hookIngester != nil {
		d.hookIngester.Cancel(paneID)
	}
	d.forgetSbxHooks(paneID)
}

// removeSessionRecords deletes what the hooks recorded about the pane's session.
func (d *Daemon) removeSessionRecords(paneID string) {
	for _, name := range append(paneSessionRecordNames(paneID), codexhook.TranscriptNames(config.QuilDir(), paneID)...) {
		p := filepath.Join(config.SessionsDir(), name)
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("cleanup pane %s: remove session id %s: %v", paneID, name, err)
		}
	}
}

func (d *Daemon) handleDestroyPane(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.DestroyPanePayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	// Defense-in-depth: reject malformed PaneID at the IPC ingress so a
	// crafted payload (e.g. PaneID = "../../tmp/target") cannot escape the
	// spool directory in Spool.Cleanup or any other paneID-keyed FS path.
	// Production paneIDs are uuid-derived hex; anything else is invalid.
	if !isValidHexID(payload.PaneID, "pane-") {
		log.Printf("handleDestroyPane: rejected malformed PaneID %q", payload.PaneID)
		return
	}

	// Capture tab ID before destroying the pane
	var tabID string
	var worktrees []string
	var branches branchDeleteOpts
	if pane := d.session.Pane(payload.PaneID); pane != nil {
		tabID = pane.CurrentTabID()
		// Captured here for the reason the tab id is: DestroyPane removes the
		// pane from the session maps, and its CWD is the only record of which
		// worktree it owned.
		if payload.RemoveWorktree {
			worktrees = ownedWorktreePaths([]*Pane{pane})
			branches = branchOpts(d.branchDeleteAllowed(conn, payload.DeleteBranch), payload.Confirmations, []*Pane{pane})
			branches.Unattended = d.closeUnattended(conn)
		}
		// Same window, same reason: the card needs the pane's name, which is
		// gone once DestroyPane runs.
		d.notifyPaneDestroyed(pane, "user")
	}
	log.Printf("pane destroy: %s (tab=%s)", payload.PaneID, tabID)

	// Tear down the pane's hook event spool file, ingester state, and
	// persisted session-id files before destroying the pane itself.
	d.cleanupPaneArtifacts(payload.PaneID)

	d.session.DestroyPane(payload.PaneID)

	// Closing the last NORMAL pane closes the tab (#262). Overlay panes don't
	// count — a tab holding only a hidden lazygit overlay would otherwise
	// render an empty layout — and go down with the tab.
	d.closeTabIfEmpty(nil, tabID)

	d.broadcastState()
	d.requestSnapshot()

	// LAST, and after closeTabIfEmpty: a replacement Shell tab (when the tab
	// was its project's last) spawns in the project's directory, never in the
	// closing pane's, so the two cannot race for the worktree — but a hidden
	// overlay pane in the same tab CAN be sitting in it, and closeTabIfEmpty is
	// what destroys those. Removing before it ran would find the overlay still
	// live and keep the worktree.
	//
	// The container comes down FIRST, and in the same goroutine, because it
	// holds the worktree as a bind mount and removeOwnedWorktrees gives up
	// after three attempts at 250 ms. Teardown also harvests the pane's git
	// objects before anything is deleted, so closing a pane never loses
	// commits made inside the container.
	d.teardownAfterDestroy(payload.PaneID, worktrees, branches)
}

// teardownAfterDestroy brings a destroyed pane's container down and, when
// worktrees is non-empty, removes them — GATED on the container being gone,
// for the reason handleDestroyPane documents. branches carries the branch
// deletes the close asked for (zero for the MCP path).
func (d *Daemon) teardownAfterDestroy(paneID string, worktrees []string, branches branchDeleteOpts) {
	if len(worktrees) == 0 {
		go d.teardownSandbox(context.Background(), paneID)
		return
	}
	go func() {
		// GATED, not merely ordered. A container that could not be removed
		// still holds the worktree as a bind mount, and removeOwnedWorktrees
		// FORCES the removal after three attempts — so proceeding deletes the
		// directory out from under a live agent. The teardown says so on its
		// own log line and raises a sidebar event; the worktree survives for
		// the next daemon start to clean up, which is the recoverable half of
		// the same decision.
		if !d.teardownSandbox(context.Background(), paneID) {
			log.Printf("pane %s: worktree removal skipped — its container is still running", paneID)
			return
		}
		removeOwnedWorktreesFn(d, worktrees, branches)
	}()
}

// ensureTabNotEmpty destroys orphaned overlay panes and spawns a fresh
// terminal pane when a tab has no normal panes left. Shared by the TUI
// destroy path (handleDestroyPane) and the MCP path (handleDestroyPaneReq).
// recoverEmptyTab gives a tab that just lost its last pane one that explains
// itself: no child process, the reason on screen, Alt+R to get a shell. It
// reports whether it made that pane.
//
// A no-op when the tab still holds a pane — an ordinary split-replace keeps its
// siblings, so only the single-pane case pays for this — and when the tab is
// gone entirely, which is a close racing the failure rather than something to
// repair.
//
// Deliberately NOT ensureTabNotEmpty: that spawns a working shell in the
// daemon's default directory, which is a safety net for a tab nobody asked to
// close, and the wrong recovery here — the user asked for a
// specific pane, it failed, and a shell that appears instead with no
// explanation is the silent substitution this whole feature exists to remove.
func (d *Daemon) recoverEmptyTab(tabID, reason string) bool {
	if tabID == "" || d.session.Tab(tabID) == nil {
		return false
	}
	// NORMAL panes only, the same split ensureTabNotEmpty makes twenty lines
	// below and for the same reason. Counting everything let an open OVERLAY
	// (lazygit / k9s / lazysql — the slot is per tab) satisfy this and skip the
	// recovery, leaving the tab with zero normal panes and a muted overlay: the
	// state `.claude/CLAUDE.md` names as one no create path repairs. Reachable
	// by replacing a pane in a tab that has an overlay open, and silent, since
	// Swapped skips failPreparingPane.
	for _, p := range d.session.Panes(tabID) {
		p.PluginMu.Lock()
		isOverlay := p.Overlay
		p.PluginMu.Unlock()
		if !isOverlay {
			return false
		}
	}
	// The overlay is left in place, UNLIKE ensureTabNotEmpty's orphan sweep:
	// there the tab is losing its last pane for good, here it is getting a
	// normal one back on the next line.
	// No conn: this runs from the destroy path with no requesting client in
	// hand (a background recovery, like every other caller here).
	pane, err := d.session.CreatePane(tabID, d.defaultCWD(nil))
	if err != nil {
		log.Printf("tab %s: could not recover an empty tab: %v", tabID, err)
		return false
	}
	pane.PluginMu.Lock()
	pane.Type = "terminal"
	pane.SpawnError = reason
	pane.PluginMu.Unlock()
	log.Printf("tab %s: recovered with an unspawned pane: %s", tabID, reason)
	return true
}

// handleMovePane moves one pane into another tab on this daemon. It answers
// the requester itself (MsgPaneOpResp via answerOp, only when the request
// carries an ID), for the reason handleMoveTab does: a move has several
// failure shapes and its own no-op.
//
// The pre-checks run outside sm.mu and are TOCTOU, which is acceptable.
// Overlay and PreparingWorktree are set before or at publication and only ever
// cleared later, so a stale "no" can only refuse a move that would have been
// fine a moment later. A worktree add that BEGINS between the check and the
// move is caught daemon-side only on the SOURCE side, and only for a REPLACE:
// worktreeAddAndCreate's post-add re-check abandons cleanly when the replace
// target is no longer in its tab. A plain worktree add into the move's TARGET
// tab that begins after the check is not caught here and cannot be — the
// requesting client arms its placeholder before the daemon add even starts.
// The client-side guard covers it: the TUI never fills a worktree placeholder
// with a moved pane.
//
// None of the refusals broadcasts or snapshots: nothing changed.
func (d *Daemon) handleMovePane(conn *ipc.Conn, msg *ipc.Message) {
	var p ipc.MovePanePayload
	if err := msg.DecodePayload(&p); err != nil {
		log.Printf("move pane: malformed payload: %v", err)
		answerOp(conn, msg, ipc.MsgPaneOpResp, "", false, "malformed payload")
		return
	}
	refuse := func(reason string) {
		log.Printf("move pane %s to %s: %s", p.PaneID, p.TabID, reason)
		answerOp(conn, msg, ipc.MsgPaneOpResp, p.PaneID, false, reason)
	}

	pane := d.session.Pane(p.PaneID)
	if pane == nil {
		refuse("no such pane")
		return
	}
	pane.PluginMu.Lock()
	isOverlay := pane.Overlay
	preparing := pane.PreparingWorktree != ""
	pane.PluginMu.Unlock()
	if isOverlay {
		// An overlay belongs to its tab's per-tab slot (lazygit / k9s /
		// lazysql); in another tab it would be a second overlay nobody's slot
		// accounts for.
		refuse("an overlay pane cannot move")
		return
	}
	if preparing {
		// The checkout goroutine still holds this pane's id and will REPLACE it
		// in whatever tab it is in when the add settles.
		refuse("the pane's worktree is still being prepared")
		return
	}
	// A worktree add in flight on either side: the requester holds a placeholder
	// in its tab, which a pane arriving there would fill, and the pane leaving
	// may be the one the add is about to replace.
	if d.worktreeAddingIn(pane.CurrentTabID()) || d.worktreeAddingIn(p.TabID) || d.tabPreparingWorktree(p.TabID) {
		refuse("a worktree is being created in that tab")
		return
	}

	from, res := d.session.MovePane(p.PaneID, p.TabID)
	switch res {
	case movePaneUnknownPane:
		refuse("no such pane")
		return
	case movePaneUnknownTab:
		refuse("no such tab")
		return
	case movePaneTemplatePending:
		refuse("that tab is still being laid out")
		return
	case movePaneNoop:
		// Already there. No broadcast, no snapshot — the ReorderTab/MoveTab
		// precedent for a request that changed nothing.
		answerOp(conn, msg, ipc.MsgPaneOpResp, p.PaneID, true, "")
		return
	}
	log.Printf("pane move: %s (tab=%s -> %s)", p.PaneID, from, p.TabID)

	// Read BEFORE dissolving: DestroyTab de-registers the tab from its
	// project, after which nothing can say which project just lost it.
	srcProject, _ := d.session.TabProjectID(from)
	destroyed := d.dissolveEmptyTab(from)
	if destroyed {
		// The source may have been its project's only tab — the same emptiness
		// DestroyTab leaves, owed the same replacement Shell tab.
		d.recoverEmptyProject(conn, srcProject)
	}

	// Spawn every selection this move touched; ensureTabSpawned is idempotent
	// (see handleMoveTab). A lazily restored, Pending pane moved into a tab
	// someone is looking at must not sit on the restore indicator.
	if dstProj, ok := d.session.TabProjectID(p.TabID); ok {
		if act, _ := d.session.ProjectActiveTab(dstProj); act == p.TabID {
			d.ensureTabSpawned(p.TabID)
		}
	}
	if destroyed {
		if a, ok := d.session.ProjectActiveTab(srcProject); ok && a != "" {
			d.ensureTabSpawned(a)
		}
	}
	d.ensureTabSpawned(d.session.ActiveTabID())

	d.broadcastState()
	d.requestSnapshot()
	answerOp(conn, msg, ipc.MsgPaneOpResp, p.PaneID, true, "")
}

// tabPreparingWorktree reports whether any pane of tabID is the new-tab
// worktree placeholder (PreparingWorktree set). Its add has already claimed
// the tab: the requested pane replaces the placeholder when the checkout
// settles.
func (d *Daemon) tabPreparingWorktree(tabID string) bool {
	for _, p := range d.session.Panes(tabID) {
		p.PluginMu.Lock()
		preparing := p.PreparingWorktree != ""
		p.PluginMu.Unlock()
		if preparing {
			return true
		}
	}
	return false
}

// closeTabIfEmpty closes tabID once a CLOSE has taken its last normal pane
// (#262). It used to refill the tab with a fresh shell (ensureTabNotEmpty),
// which made Ctrl+W on a lone pane look broken: the pane went and a shell took
// its place, every time, and only Alt+W got rid of the tab. A close now ends
// the tab exactly as a move of its last pane does (dissolveEmptyTab). A
// project left with no tab still gets its replacement Shell tab from
// recoverEmptyProject, so the window is never left blank.
//
// conn may be nil (handleDestroyPane has none); recoverEmptyProject then roots
// the Shell at the project's directory or the daemon default. A no-op for an
// empty or unknown tab, and for one that still holds a normal pane.
func (d *Daemon) closeTabIfEmpty(conn *ipc.Conn, tabID string) {
	if tabID == "" {
		return
	}
	// A worktree add aimed at this tab will put its pane here when the
	// checkout settles; the requesting client's placeholder is waiting for it.
	// Dissolving would fail that create, so keep the old refill there.
	if d.worktreeAddingIn(tabID) {
		d.ensureTabNotEmpty(tabID)
		return
	}
	// Read BEFORE dissolving: DestroyTab de-registers the tab from its
	// project, after which nothing can say which project just lost it.
	projectID, _ := d.session.TabProjectID(tabID)
	if !d.dissolveEmptyTab(tabID) {
		return
	}
	d.recoverEmptyProject(conn, projectID)
	// The tab the user lands on can be a lazily restored one; spawn it, as
	// handleMovePane does after its own dissolve. Idempotent.
	if a, ok := d.session.ProjectActiveTab(projectID); ok && a != "" {
		d.ensureTabSpawned(a)
	}
	d.ensureTabSpawned(d.session.ActiveTabID())
}

// dissolveEmptyTab destroys tabID when it holds no NORMAL pane, which is the
// state a move or a close of its last pane leaves behind. It is deliberately
// NOT ensureTabNotEmpty: that refills the tab with a shell, a pane the user
// never asked for — they took the pane somewhere, or closed it. Overlays left in the
// tab are cleaned up (cleanupPaneArtifacts) exactly as ensureTabNotEmpty
// cleans its orphans, then go down with the tab (DestroyTabIfPanes releases
// PTYs off the lock). The destroy is conditional on the pane list read here, so
// a pane that arrives in between keeps the tab alive. Returns whether the tab
// was destroyed. A no-op for an unknown tab.
func (d *Daemon) dissolveEmptyTab(tabID string) bool {
	if tabID == "" || d.session.Tab(tabID) == nil {
		return false
	}
	var overlays []string
	for _, p := range d.session.Panes(tabID) {
		p.PluginMu.Lock()
		isOverlay := p.Overlay
		p.PluginMu.Unlock()
		if !isOverlay {
			return false
		}
		overlays = append(overlays, p.ID)
	}
	return d.dissolveTabHolding(tabID, overlays)
}

// dissolveTabHolding is dissolveEmptyTab's second half: it destroys tabID
// only if its live panes are still exactly overlays, the list the first half
// read. The two halves are two lock holds, and a pane another client moved or
// created into this tab in between must survive — its request was answered
// OK, and nobody asked for a destroy. The tab then simply is not empty any
// more. Split out so a test can land a pane between the two.
func (d *Daemon) dissolveTabHolding(tabID string, overlays []string) bool {
	destroyed, err := d.session.DestroyTabIfPanes(tabID, overlays)
	if err != nil {
		log.Printf("dissolve tab %s: %v", tabID, err)
		return false
	}
	if !destroyed {
		log.Printf("dissolve tab: %s gained a pane before it could dissolve; kept", tabID)
		return false
	}
	log.Printf("tab dissolved: %s (no normal pane left)", tabID)
	// After the destroy, as handleDestroyTab orders it.
	for _, id := range overlays {
		log.Printf("pane destroy: orphaned overlay %s (tab=%s)", id, tabID)
		d.cleanupPaneArtifacts(id)
	}
	return true
}

func (d *Daemon) ensureTabNotEmpty(tabID string) {
	var overlays []*Pane
	normal := 0
	for _, p := range d.session.Panes(tabID) {
		p.PluginMu.Lock()
		isOverlay := p.Overlay
		p.PluginMu.Unlock()
		if isOverlay {
			overlays = append(overlays, p)
		} else {
			normal++
		}
	}
	if normal > 0 {
		return
	}
	for _, op := range overlays {
		log.Printf("pane destroy: orphaned overlay %s (tab=%s)", op.ID, tabID)
		d.cleanupPaneArtifacts(op.ID)
		d.session.DestroyPane(op.ID)
	}
	// No conn: ensureTabNotEmpty runs from destroy and exit paths with no
	// requesting client in hand.
	if newPane, err := d.session.CreatePane(tabID, d.defaultCWD(nil)); err == nil {
		setPaneType(newPane, "terminal")
		ptySession := apty.New()
		if err := d.spawnPane(newPane, ptySession, false); err != nil {
			log.Printf("failed to start replacement shell: %v", err)
		}
	}
}

func (d *Daemon) handlePaneInput(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.PaneInputPayload
	if err := msg.DecodePayload(&payload); err != nil {
		// An id-bearing sender holds a place until this is answered (the web
		// gateway counts paste chunks), so silence would hold it until resync.
		d.replyError(conn, msg, ipc.ErrCodeBadPayload, "pane_input is malformed")
		return
	}
	out := d.paneInputOutcome(payload)
	// Surfaced from HERE rather than from paneInputOutcome, which does the
	// pane lookup but takes no conn — and conn is what carries the client's
	// role. One extra map read on a path already doing IPC work, in exchange
	// for not widening that function's signature.
	//
	// Gated on Delivered so a card can never claim an agent typed into a pane
	// whose input the daemon refused (no such pane, no process, a worktree
	// still preparing, or a full queue). paneInputOutcome has released
	// PluginMu by now, so notifyMCPControl taking it again is safe.
	if out.Delivered && d.hellos.roleOf(conn) == "bridge" {
		d.notifyMCPControl(d.session.Pane(payload.PaneID), "MCP agent typed here")
	}
	// ONLY an id-bearing request is answered. The TUI sets no ID and sends one
	// of these per keystroke, so it is untouched — a response per keystroke
	// would be a frame per keystroke on that client's 64-slot must-deliver
	// queue, which is the documented force-disconnect shape.
	if msg.ID != "" {
		respondTo(conn, msg.ID, ipc.MsgPaneInputResp, out)
	}
}

// paneInputOutcome delivers the input and says what happened to it.
//
// Split out because the answer is the whole point: "the daemon accepted the
// message" and "the child received the bytes" are different facts, and the MCP
// send_to_pane tool was reporting the first as the second — a pane with no PTY
// (a worktree placeholder, or one whose spawn failed) dropped the input in
// silence while the tool answered "Sent N bytes".
//
// Every refusal names a REASON rather than a bare false, because the reasons are
// not interchangeable: a placeholder is waiting on a checkout and will be
// replaced, a spawn failure wants Alt+R, and a full queue means the child has
// stopped reading its stdin.
func (d *Daemon) paneInputOutcome(payload ipc.PaneInputPayload) ipc.PaneInputRespPayload {
	refuse := func(format string, args ...any) ipc.PaneInputRespPayload {
		return ipc.PaneInputRespPayload{PaneID: payload.PaneID, Error: fmt.Sprintf(format, args...)}
	}
	pane, why := d.paneInputTarget(payload.PaneID)
	if pane == nil {
		return refuse("%s", why)
	}
	// Never write the PTY here: a child that stopped reading stdin makes
	// Write block forever, and this runs on the conn's dispatch goroutine —
	// a single stuck pane froze input for every pane (2026-06-11/12 wedge).
	// EnqueueInput hands the data to the pane's own writer goroutine.
	if !pane.EnqueueInput(payload.Data) {
		d.notifyInputBlocked(pane)
		return refuse("%s", ipc.PaneInputQueueFull)
	}
	// Delivered means QUEUED, which is as far as any caller can be told
	// synchronously — the writer goroutine owns the PTY write precisely so a
	// wedged child cannot block this goroutine.
	return ipc.PaneInputRespPayload{PaneID: payload.PaneID, Delivered: true}
}

// paneInputTarget resolves a pane that can take input, or names the reason
// it cannot. Shared by pane_input and delegate_task so the two refuse the
// same panes with the same words.
func (d *Daemon) paneInputTarget(paneID string) (*Pane, string) {
	pane := d.session.Pane(paneID)
	if pane == nil {
		return nil, "no such pane"
	}
	// A deferred pane (MCP send_to_pane / send_keys targeting a not-yet-spawned
	// restored pane) must be booted before its PTY can accept input.
	d.ensurePaneSpawned(pane)
	pane.PluginMu.Lock()
	pty := pane.PTY
	preparing, spawnErr := pane.PreparingWorktree, pane.SpawnError
	pane.PluginMu.Unlock()
	if pty == nil {
		switch {
		case preparing != "":
			return nil, fmt.Sprintf("pane is still waiting for its worktree (%s) and has no process yet", preparing)
		case spawnErr != "":
			return nil, "pane has no process: " + spawnErr
		default:
			return nil, "pane has no process"
		}
	}
	return pane, ""
}

// notifyInputBlocked surfaces a full input queue — the pane's child has
// stopped reading stdin, so keystrokes are being dropped rather than
// freezing the daemon. One sidebar event per pane per cooldown window.
func (d *Daemon) notifyInputBlocked(pane *Pane) {
	const inputBlockedCooldown = 30 * time.Second
	pane.PluginMu.Lock()
	if !pane.LastInputBlockedAt.IsZero() && time.Since(pane.LastInputBlockedAt) < inputBlockedCooldown {
		pane.PluginMu.Unlock()
		return
	}
	pane.LastInputBlockedAt = time.Now()
	pane.PluginMu.Unlock()
	log.Printf("pane %s: input queue full — process not reading stdin, dropping keystrokes", pane.ID)
	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    pane.ID,
		TabID:     pane.CurrentTabID(),
		PaneName:  pane.Name,
		Type:      "input_blocked",
		Title:     "Pane not accepting input",
		Message:   "The process stopped reading its input — keystrokes are being dropped. Restart the pane if it stays stuck.",
		Severity:  "warning",
		Timestamp: time.Now(),
	})
}

// mcpControlCooldown is how long one pane stays quiet after an mcp_control
// card. An agent driving a pane sends many messages per turn; the card says
// "an agent is on this pane", which is a state rather than a per-message fact.
const mcpControlCooldown = 30 * time.Second

// notifyMCPControl surfaces an MCP agent acting on a pane.
//
// Cooldown bookkeeping happens under PluginMu; the emit happens AFTER the
// unlock. emitEvent re-locks this pane's PluginMu for its mute check and Go
// mutexes are not reentrant, so emitting while holding the lock self-deadlocks
// the calling goroutine and everything queued behind that pane — the
// daemon-wide freeze of 2026-06-12. notifyInputBlocked above is shaped the
// same way for the same reason.
func (d *Daemon) notifyMCPControl(pane *Pane, title string) {
	if pane == nil {
		return
	}
	pane.PluginMu.Lock()
	// Keyed by TITLE. One timestamp per pane would drop "restarted this pane"
	// whenever the agent had typed into it in the previous 30 s — which is the
	// ordinary sequence, so the more consequential card would almost never
	// appear.
	if last, ok := pane.LastMCPEventAt[title]; ok && time.Since(last) < mcpControlCooldown {
		pane.PluginMu.Unlock()
		return
	}
	if pane.LastMCPEventAt == nil {
		pane.LastMCPEventAt = make(map[string]time.Time, 2)
	}
	pane.LastMCPEventAt[title] = time.Now()
	tabID, name := pane.CurrentTabID(), pane.Name
	pane.PluginMu.Unlock()

	// Logged as well as carded, for the reason notifyInputBlocked logs: the
	// sidebar card is dismissable and rate-limited, so without this an agent's
	// action can leave no durable record anywhere. The card is an awareness
	// signal, not an audit trail — the role it keys on is self-declared.
	log.Printf("pane %s: %s", pane.ID, title)

	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    pane.ID,
		TabID:     tabID,
		PaneName:  name,
		Type:      "mcp_control",
		Title:     title,
		Severity:  "info",
		Timestamp: time.Now(),
	})
}

// notifyPaneMark surfaces a pin or deletion mark the user set by hand.
//
// Four explicit event types rather than two carrying a boolean in Data: the
// sidebar title then needs no branching, and the queue's (PaneID, Title)
// aggregation cannot merge a pin with an unpin into one card wearing the wrong
// label.
//
// No cooldown — these are deliberate single acts, not a stream.
func (d *Daemon) notifyPaneMark(pane *Pane, eventType, title string) {
	if pane == nil {
		return
	}
	pane.PluginMu.Lock()
	tabID, name := pane.CurrentTabID(), pane.Name
	pane.PluginMu.Unlock()

	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    pane.ID,
		TabID:     tabID,
		PaneName:  name,
		Type:      eventType,
		Title:     title,
		Severity:  "info",
		Timestamp: time.Now(),
	})
}

// notifyPaneDestroyed records a pane closing, and who closed it.
//
// The two destroy paths do not share a funnel — handleDestroyPane serves the
// TUI and takes no conn, handleDestroyPaneReq serves MCP and does — so this is
// called from both rather than from one common point that does not exist.
//
// It MUST run before session.DestroyPane: that call removes the pane from the
// session maps, and the name and tab id go with it.
//
// Overlay panes are skipped. They are auto-destroyed on exit by onPaneExit as
// ordinary lifecycle, so a card per Alt+G toggle would be exactly the telemetry
// the event filter exists to remove.
func (d *Daemon) notifyPaneDestroyed(pane *Pane, by string) {
	if pane == nil {
		return
	}
	pane.PluginMu.Lock()
	isOverlay := pane.Overlay
	tabID, name := pane.CurrentTabID(), pane.Name
	pane.PluginMu.Unlock()
	if isOverlay {
		return
	}

	title := "Pane closed"
	if by == "mcp" {
		title = "Pane closed by MCP agent"
	} else if by == "archive" {
		title = "Pane archived"
	}
	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    pane.ID,
		TabID:     tabID,
		PaneName:  name,
		Type:      "pane_destroyed",
		Title:     title,
		Severity:  "info",
		Timestamp: time.Now(),
		Data:      map[string]string{"by": by},
	})
}

// notifyWorktreeReady says a git worktree finished preparing and its pane is
// live.
//
// Emitted only on the success path: a failed add already surfaces as SpawnError
// inside the placeholder pane, and a second telling of the same failure in the
// sidebar adds nothing. A split_pane_req worktree REPLACE has no placeholder,
// so its failures are notifyWorktreeFailed's.
func (d *Daemon) notifyWorktreeReady(pane *Pane, branch string) {
	if pane == nil {
		return
	}
	pane.PluginMu.Lock()
	tabID, name := pane.CurrentTabID(), pane.Name
	pane.PluginMu.Unlock()

	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    pane.ID,
		TabID:     tabID,
		PaneName:  name,
		Type:      "worktree_ready",
		Title:     "Worktree ready: " + branch,
		Severity:  "info",
		Timestamp: time.Now(),
		Data:      map[string]string{"branch": branch},
	})
}

// maxWorktreeErrorField bounds git's stderr in a worktree_failed card.
const maxWorktreeErrorField = 400

// notifyWorktreeFailed says a worktree REPLACE that split_pane_req answered
// "preparing" did not happen. Such a replace has no placeholder — the target
// stays on screen until git succeeds (R3-a) — so there is no pane to carry the
// SpawnError a split's placeholder shows, and the answer has already gone. The
// TUI's own replace learns from its create_pane_resp; this is the same news
// for a requester whose answer came first. paneID is the pane the request
// named, which is gone when the swap happened and the new pane then failed to
// start. Not emitted when that failure left a recovery pane showing the
// reason (CreatePaneRespPayload.RecoveredTab): the reason is on screen.
func (d *Daemon) notifyWorktreeFailed(paneID, tabID, branch, reason string) {
	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    paneID,
		TabID:     tabID,
		Type:      "worktree_failed",
		Title:     "Worktree not created: " + branch,
		Message:   truncateField(reason, maxWorktreeErrorField),
		Severity:  "error",
		Timestamp: time.Now(),
		Data:      map[string]string{"branch": branch},
	})
}

// notifyBranchDeleted says a close deleted a worktree's local branch. The pane
// is the one the close came from, captured before it was destroyed.
func (d *Daemon) notifyBranchDeleted(owner paneRef, branch string) {
	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    owner.ID,
		TabID:     owner.TabID,
		PaneName:  owner.Name,
		Type:      "worktree_branch_deleted",
		Title:     "Branch deleted: " + branch,
		Severity:  "info",
		Timestamp: time.Now(),
		Data:      map[string]string{"branch": branch},
	})
}

// notifyWorktreeKept says a worktree removal the user asked for did not
// happen, and why. A warning: the pane and the dialog are gone, so this card
// is the only place the user learns the folder is still there.
func (d *Daemon) notifyWorktreeKept(owner paneRef, path, code string) {
	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    owner.ID,
		TabID:     owner.TabID,
		PaneName:  owner.Name,
		Type:      "worktree_kept",
		Title:     "Worktree kept: " + filepath.Base(path),
		Message:   keptMessage(code),
		Severity:  "warning",
		Timestamp: time.Now(),
		Data:      map[string]string{"path": path, "reason": code},
	})
}

// notifyBranchKept says a branch delete the user asked for did not happen,
// and why. A warning, not info: the user believes the branch is gone.
func (d *Daemon) notifyBranchKept(owner paneRef, branch, reason string) {
	title := "Branch kept"
	if branch != "" {
		title = "Branch kept: " + branch
	}
	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    owner.ID,
		TabID:     owner.TabID,
		PaneName:  owner.Name,
		Type:      "worktree_branch_kept",
		Title:     title,
		Message:   truncateField(reason, maxWorktreeErrorField),
		Severity:  "warning",
		Timestamp: time.Now(),
		Data:      map[string]string{"branch": branch},
	})
}

// notifyDegenerateResize records a refused resize, at most once per pane per
// cooldown window. Mirrors notifyInputBlocked, and needs the same throttle for
// the same reason: the client this guard exists for does not send ONE bad
// resize, it re-sends every pane's size on every broadcast — 48+ lines a round
// in the workspace that motivated the fix. quild.log keeps 5 MB x 10 files, so
// an unthrottled line rotates away the history that explains the flood.
//
// No sidebar event, unlike notifyInputBlocked: nothing the user can do about
// it, the pane keeps its last good size, and the fixed client never gets here.
func (d *Daemon) notifyDegenerateResize(pane *Pane, cols, rows uint16) {
	const degenerateResizeCooldown = 30 * time.Second
	pane.PluginMu.Lock()
	if !pane.LastDegenerateResizeAt.IsZero() &&
		time.Since(pane.LastDegenerateResizeAt) < degenerateResizeCooldown {
		pane.PluginMu.Unlock()
		return
	}
	pane.LastDegenerateResizeAt = time.Now()
	pane.PluginMu.Unlock()
	log.Printf("pane %s: refusing degenerate resize to %dx%d", pane.ID, cols, rows)
}

// handleResizePane applies one pane's resize from conn. See applyResizes.
func (d *Daemon) handleResizePane(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.ResizePanePayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	d.applyResizes(conn, []ipc.ResizePanePayload{payload})
}

// handleResizePanes applies a batch of resizes from conn: a window resize or a
// split-drag release, which moves many panes at once. See applyResizes.
func (d *Daemon) handleResizePanes(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.ResizePanesPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	d.applyResizes(conn, payload.Panes)
}

// applyResizes is the one implementation behind resize_pane and resize_panes.
//
// Only the size master may resize: each PTY has one size, and several clients
// sizing it to their own windows would reflow the child on every broadcast.
// While there is no master and no reserved slot, any client may, which is the
// single-client behaviour and keeps an older client working. A refused resize
// is dropped with no log line, because a follower on an older build sends one
// for every pane on every broadcast.
//
// Every follower is told the new sizes BEFORE any PTY is resized, in ONE frame
// for the whole batch. The frame goes on the must-deliver queue, which each
// conn drains ahead of pane output, so a follower's VT holds the new size
// before the child's repaint at that size arrives. Without it the repaint lands
// in the old-sized VT and is then reflowed. One frame per batch rather than per
// pane, because a window resize across 40+ panes would otherwise put 40+
// must-deliver frames on a follower's 64-slot queue at once.
func (d *Daemon) applyResizes(conn *ipc.Conn, items []ipc.ResizePanePayload) {
	if !d.isMasterConn(conn) && !d.sizeAuthorityOpen() {
		return // a follower or a stale sender: dropped silently (spec §4.1)
	}
	type todo struct {
		pane         *Pane
		pty          apty.Session
		gen          uint64 // pty's ptyGen, read with it
		typ          string
		cols, rows   uint16
		prevC, prevR int
	}
	var work []todo
	seen := make(map[string]int, len(items))
	for _, it := range items {
		pane := d.session.Pane(it.PaneID)
		if pane == nil {
			continue
		}
		// Degenerate-geometry floor — see degenerateSize for why BOTH dimensions
		// must be at the floor. A client with no console attached is reported by
		// Bubble Tea as 1x1, and the TUI's own floors (paneVTSize) turn that into a
		// request that looks perfectly legal by the time it lands here. Applied, it
		// reflows every child to one column and each transcript re-wraps
		// permanently — seen twice in production against a 48-tab workspace.
		// Model.terminalPaintable now refuses to send it; this is the same refusal
		// for an older or third-party client.
		//
		// BELOW the pane lookup, not above it, so the log names a pane that exists.
		// PaneID is bounded only by the 10 MB IPC frame cap while quild.log's whole
		// budget is 5 MB x 10 files, so an echo on a pre-lookup path lets a
		// malformed payload evict the history an operator needs to diagnose this
		// very incident. A resolved pane's id is one the daemon minted itself.
		if degenerateSize(int(it.Cols), int(it.Rows)) {
			d.notifyDegenerateResize(pane, it.Cols, it.Rows)
			continue
		}
		// Same-size guard: skip when this exact size was already applied to
		// the current PTY (the TUI re-sends all pane sizes on every workspace
		// broadcast). Guard fields are PluginMu-protected; the Resize syscall
		// runs outside the lock.
		pane.PluginMu.Lock()
		pty, gen, typ := pane.PTY, pane.ptyGen, pane.Type
		same := pane.appliedCols == int(it.Cols) && pane.appliedRows == int(it.Rows)
		prevC, prevR := pane.appliedCols, pane.appliedRows
		pane.PluginMu.Unlock()
		if pty == nil || same {
			continue
		}
		w := todo{pane, pty, gen, typ, it.Cols, it.Rows, prevC, prevR}
		// A pane named twice in one batch is resized once, to its last size.
		// Otherwise each copy passes the guard above, which reads the size
		// applied BEFORE this batch.
		if i, dup := seen[pane.ID]; dup {
			work[i] = w
			continue
		}
		seen[pane.ID] = len(work)
		work = append(work, w)
	}
	if len(work) == 0 {
		return
	}
	// Each pane's announcement is numbered BEFORE the frame leaves, so the
	// frame carries it and the Cols/Rows recorded after the resize can be
	// stamped with the same number (see Pane.sizeSeq).
	sizes := make([]ipc.ResizePanePayload, len(work))
	seqs := make([]uint64, len(work))
	for i, w := range work {
		w.pane.PluginMu.Lock()
		w.pane.sizeSeq++
		seqs[i] = w.pane.sizeSeq
		w.pane.PluginMu.Unlock()
		sizes[i] = ipc.ResizePanePayload{PaneID: w.pane.ID, Cols: w.cols, Rows: w.rows, SizeSeq: seqs[i]}
	}
	d.sendPaneSizes(conn, sizes)

	var failed []ipc.ResizePanePayload
	for i, w := range work {
		// resizeMu makes this pane's three steps one: the cursor tracker takes
		// the size, the PTY is resized, the size is recorded. The tracker has
		// the size before the child is told, so whatever the child writes in
		// answer is read at it, and two overlapping resizes (two conns while
		// control changes hands) reach the tracker in the order the PTY takes
		// them. queryMu is held only while the tracker takes the size, never
		// across the PTY call: a PTY whose Resize produces output on this
		// goroutine (the probe in TestPaneSizes_ArriveBeforeRepaintOutput
		// does) would otherwise wait on itself.
		w.pane.resizeMu.Lock()
		w.pane.queryMu.Lock()
		prevQC, prevQR := w.pane.noteQueryResizeLocked(w.gen, int(w.cols), int(w.rows))
		w.pane.queryMu.Unlock()
		if d.beforePTYResize != nil {
			d.beforePTYResize(w.pane)
		}
		if err := w.pty.Resize(w.rows, w.cols); err != nil {
			// The PTY kept its size, and so does the tracker.
			w.pane.queryMu.Lock()
			w.pane.noteQueryResizeLocked(w.gen, prevQC, prevQR)
			w.pane.queryMu.Unlock()
			w.pane.resizeMu.Unlock()
			// Record nothing on failure: a transient Resize error must not make
			// the guard believe this size was applied, or the TUI's next
			// identical re-send would be skipped and the failed resize never
			// retried. Leaving appliedCols/Rows unchanged lets the next
			// broadcast retry.
			log.Printf("resize pane %s to %dx%d: %v", w.pane.ID, w.cols, w.rows, err)
			// The followers were already told the new size, and the child is
			// still at the old one: tell them the old one again. A pane that
			// never had a size applied has nothing to go back to.
			// The rollback is a newer announcement than the one it undoes,
			// so it takes a new number; Cols/Rows and colsSeq are left
			// alone, so a broadcast still carrying them is older than both.
			if w.prevC > 0 && w.prevR > 0 {
				w.pane.PluginMu.Lock()
				w.pane.sizeSeq++
				seq := w.pane.sizeSeq
				w.pane.PluginMu.Unlock()
				failed = append(failed, ipc.ResizePanePayload{PaneID: w.pane.ID, Cols: uint16(w.prevC), Rows: uint16(w.prevR), SizeSeq: seq})
			}
			continue
		}
		// Record only after the syscall succeeds. Cols/Rows are written INSIDE the
		// lock with the applied* guards: they used to be set just below it, which
		// made them a genuine data race — this runs on the resizing conn's dispatch
		// goroutine while handleAttach (another conn), the PTY output goroutine's
		// resizeKick, and snapshot() all read them concurrently.
		//
		// Nothing is recorded when a restart has replaced the PTY since: the
		// size went to the old child. Recorded, it would tell the same-size
		// guard the new child has it too, and the client's next re-send of it
		// would be skipped.
		w.pane.PluginMu.Lock()
		if w.pane.ptyGen != w.gen {
			w.pane.PluginMu.Unlock()
			w.pane.resizeMu.Unlock()
			continue
		}
		w.pane.appliedCols, w.pane.appliedRows = int(w.cols), int(w.rows)
		w.pane.Cols, w.pane.Rows = int(w.cols), int(w.rows)
		// Never backwards. Should another batch's newer announcement already
		// be recorded, this resize still ran LAST, so Cols/Rows above are the
		// PTY's real size — and keeping the newer number is what lets a
		// broadcast carry that truth past the newer, now-wrong frame.
		if seqs[i] > w.pane.colsSeq {
			w.pane.colsSeq = seqs[i]
		}
		w.pane.PluginMu.Unlock()
		w.pane.resizeMu.Unlock()

		d.repaintAfterResize(w.pane, w.typ)
	}
	if len(failed) > 0 {
		d.sendPaneSizes(conn, failed)
	}
}

// sendPaneSizes queues one pane_sizes frame on every follower's must-deliver
// queue, leaving out the sender. Send never blocks: a follower too wedged to
// take the frame is disconnected by the transport, never waited for.
func (d *Daemon) sendPaneSizes(sender *ipc.Conn, sizes []ipc.ResizePanePayload) {
	followers := d.followerConns(sender)
	if len(followers) == 0 {
		return
	}
	msg, err := ipc.NewMessage(ipc.MsgPaneSizes, ipc.PaneSizesPayload{Panes: sizes})
	if err != nil {
		log.Printf("pane_sizes: encode: %v", err)
		return
	}
	for _, c := range followers {
		c.Send(msg)
	}
}

// repaintAfterResize nudges a pane that has just been resized into repainting,
// for the plugins that will not do it on their own.
//
// A declared redraw_key MEANS "this program ignores SIGWINCH" — that is the
// contract redrawKick already relies on, and it is measured rather than
// assumed: claude-code re-lays-out on a resize but paints only on its own
// render tick, which INPUT drives, so the resize alone leaves the previous
// paint on screen at the previous width. The result is not a pane that looks
// stale for a moment; it is one whose old content stays wrapped at the old
// width underneath everything drawn afterwards, which is what produced the
// overlapping banner reported on 2026-08-02 (restored panes spawn at the
// persisted size, then the first client resize moves them).
//
// This is deliberately NOT the jiggle half of redrawKick: the caller has just
// performed a real resize, so a program that repaints on SIGWINCH has already
// been told everything a jiggle would tell it. Only the panes that declared
// they need input get input, which keeps the opt-in property intact — a plain
// terminal at a password prompt must never be sent a keystroke it would read
// as data.
// The registry nil-check is not defensive padding: handleResizePane is reached
// by tests that build a Daemon with only a session, and Registry.Get takes a
// mutex on the receiver, so a nil one panics rather than answering "no plugin".
func (d *Daemon) repaintAfterResize(pane *Pane, typ string) {
	if d.registry == nil {
		return
	}
	p := d.registry.Get(typ)
	if p == nil || p.Persistence.RedrawKey == "" {
		return
	}
	// sendRedrawKey, never EnqueueInput directly: this key is input, and the
	// program on the other side may read a REPEAT as something else entirely.
	// This site and redrawKick fire ~5 ms apart on a restore-attach, which is
	// what issue #169 was. It enqueues rather than calling pane.PTY.Write for
	// the older reason: a child that has stopped reading stdin blocks the
	// writer forever, and this runs on the resizing conn's dispatch goroutine.
	d.sendRedrawKey(pane, typ, p.Persistence.RedrawKey)
}

// updatePaneIsUserInput reports whether an update_pane payload carries a field
// the user just acted on (rename, mute, eager, pin/unpin attention, mark/unmark
// deletion) — as opposed to the automatic reports this same message also
// carries (an OSC 7 CWD change, overlay visibility, the unseen mark). Only the
// former should stamp the sending client's last-input time: a pane silently
// reporting its own CWD, or a TUI clearing an unseen mark on focus, must not
// make an idle client look like the one somebody is driving.
func updatePaneIsUserInput(msg *ipc.Message) bool {
	var p ipc.UpdatePanePayload
	if err := msg.DecodePayload(&p); err != nil {
		return false
	}
	return p.Name != "" || p.Muted != nil || p.Eager != nil ||
		p.PinnedAttention != nil || p.MarkedForDeletion != nil
}

// handleUpdatePane applies a PARTIAL pane update. conn identifies the client
// that sent it, which only the overlay-visibility field needs: that field is a
// claim about one client's screen, not a daemon-wide fact.
func (d *Daemon) handleUpdatePane(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.UpdatePanePayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}

	pane := d.session.Pane(payload.PaneID)
	if pane == nil {
		return
	}
	if payload.Name != "" {
		// Under PluginMu, and BOUNDED.
		//
		// The lock is required rather than tidy: the name is now read under
		// PluginMu by five event emitters, and CI runs the race detector.
		//
		// The bound matches the one every self-reported hello string already
		// takes (procreport.go's truncateField). This value is copied verbatim
		// into PaneEvent.PaneName by every emitter, and the per-event wire caps
		// in event.go bound Message and Data values but NOT PaneName — so an
		// unbounded name is retained across up to maxEvents queued events and
		// re-broadcast in every frame to every attached client.
		pane.PluginMu.Lock()
		pane.Name = truncateField(payload.Name, maxPaneNameField)
		pane.PluginMu.Unlock()
	}
	cwdUnchanged := false
	if payload.CWD != "" {
		// Defense-in-depth: skip UNC/device paths (\\host\share, //host/share,
		// \\?\..., \\.\...) that an attacker could inject via a crafted OSC7
		// sequence. The primary mitigation is in gitdiscover.canonical, which
		// prevents these paths from being probed at all; this guard additionally
		// prevents a UNC value from being persisted into workspace.json and later
		// handed to os.Stat in spawnRestoredPane.
		if validReportedCWD(payload.CWD) {
			pane.PluginMu.Lock()
			cwdUnchanged = pane.CWD == payload.CWD
			pane.PluginMu.Unlock()
			setPaneCWD(pane, payload.CWD)
		} else {
			log.Printf("pane %s: rejected UNC CWD %q", pane.ID, payload.CWD)
		}
	}
	if payload.Muted != nil {
		pane.PluginMu.Lock()
		pane.Muted = *payload.Muted
		pane.PluginMu.Unlock()
		log.Printf("pane %s: muted=%v", pane.ID, *payload.Muted)
	}
	if payload.Eager != nil {
		pane.PluginMu.Lock()
		pane.Eager = *payload.Eager
		pane.PluginMu.Unlock()
		log.Printf("pane %s: eager=%v", pane.ID, *payload.Eager)
	}
	// The two marks are opposite claims about the same pane — "come back to
	// this" and "nothing left here" — so SETTING either clears the other.
	// Enforced here rather than in the TUI because this is the only place that
	// is one answer for every attached client and for the snapshot on disk; a
	// client-side clear leaves a second TUI, and the next restore, holding the
	// mark the user just replaced.
	//
	// CLEARING one deliberately does NOT touch the other. Unmarking is not a
	// claim about the opposite mark, and since the pair can never both be set,
	// a clear that also cleared its opposite could only ever destroy state the
	// user set — never repair an invalid combination.
	//
	// A payload carrying both as true is not something any client sends; the
	// order below makes it deterministic anyway, with deletion applied second
	// and therefore winning.
	if payload.PinnedAttention != nil {
		pane.PluginMu.Lock()
		// Captured inside the lock, beside the write it is about: these fields
		// are PluginMu-guarded, and reading one outside to compute "did it
		// change" is a data race CI's -race run fails on.
		changed := pane.PinnedAttention != *payload.PinnedAttention
		pane.PinnedAttention = *payload.PinnedAttention
		cleared := false
		if *payload.PinnedAttention {
			cleared = pane.MarkedForDeletion
			pane.MarkedForDeletion = false
		}
		pane.PluginMu.Unlock()
		log.Printf("pane %s: pinned_attention=%v", pane.ID, *payload.PinnedAttention)
		// The implicit clear is logged too. The daemon is the single authority
		// on these marks, so a user reporting "my ⌫ vanished" otherwise leaves
		// no trace to follow — the set is recorded and the thing it displaced
		// is not.
		if cleared {
			log.Printf("pane %s: marked_for_deletion cleared by the attention pin", pane.ID)
		}
		// AFTER the unlock: notifyPaneMark takes PluginMu itself, and Go
		// mutexes are not reentrant.
		//
		// Only on a real CHANGE — a client may re-send a mark it already
		// holds, and a card per re-send is the repeat telemetry this feature
		// exists to remove.
		//
		// The implicit clear of the OPPOSITE mark gets no second card. A pane
		// can hold at most one of the two, so "Pane pinned for attention"
		// already says the deletion mark is gone; a second card would describe
		// one act twice. The log line above remains the audit trail.
		if changed {
			if *payload.PinnedAttention {
				d.notifyPaneMark(pane, "pane_pinned", "Pane pinned for attention")
			} else {
				d.notifyPaneMark(pane, "pane_unpinned", "Pane attention cleared")
			}
		}
	}
	if payload.MarkedForDeletion != nil {
		pane.PluginMu.Lock()
		changed := pane.MarkedForDeletion != *payload.MarkedForDeletion
		pane.MarkedForDeletion = *payload.MarkedForDeletion
		cleared := false
		if *payload.MarkedForDeletion {
			cleared = pane.PinnedAttention
			pane.PinnedAttention = false
		}
		pane.PluginMu.Unlock()
		log.Printf("pane %s: marked_for_deletion=%v", pane.ID, *payload.MarkedForDeletion)
		if cleared {
			log.Printf("pane %s: pinned_attention cleared by the deletion mark", pane.ID)
		}
		if changed {
			if *payload.MarkedForDeletion {
				d.notifyPaneMark(pane, "pane_marked_deletion", "Pane marked for deletion")
			} else {
				d.notifyPaneMark(pane, "pane_unmarked_deletion", "Pane deletion mark cleared")
			}
		}
	}
	if payload.Unseen != nil {
		// The client's own mark, kept here only so it outlives the client.
		// No log line: unlike the two marks above this one flips on every
		// completion the TUI derives, and at attach the TUI re-derives marks
		// from the replayed event history — a line per report would churn
		// quild.log for no diagnostic gain.
		pane.PluginMu.Lock()
		wasUnseen := pane.Unseen
		pane.Unseen = *payload.Unseen
		pane.PluginMu.Unlock()
		// Every OTHER attached client's sidebar carries the same "finished
		// while you were away" mark for this pane, so the FALLING edge — and
		// only the falling edge, never a re-affirmed true or an unchanged
		// false — has to reach them too, or looking at the pane in one TUI
		// leaves it marked in a second one. Sent before the quiet-field
		// return below, which this field is one of.
		//
		// Rev is the newest state number handed out at this point, read
		// AFTER the write: a state built before the write (and therefore
		// still carrying unseen:true) has a rev at most this one, yet can be
		// queued behind this frame, since a builder releases stateMu before
		// it broadcasts. A client keeps the clear until a frame numbered
		// above Rev arrives, so that stale frame cannot bring the mark back.
		if wasUnseen && !*payload.Unseen {
			if seen, err := ipc.NewMessage(ipc.MsgPaneSeen, ipc.PaneSeenPayload{
				PaneID: pane.ID,
				Rev:    d.currentStateRev(),
			}); err == nil {
				d.broadcast(seen)
			}
		}
	}
	if payload.OverlayVisible != nil {
		d.applyOverlayVisibility(conn, pane, *payload.OverlayVisible)
	}
	// Two fields are QUIET: applied above, never broadcast. Folded into one
	// exit so a payload carrying both cannot slip past either half.
	//
	//   - OverlayVisible: nothing a client can observe changed — neither
	//     OverlayHiddenAt nor OverlayShownAt is on the wire or on disk (the
	//     snapshot passes includeOverlays=false). Broadcasting the complete
	//     workspace state is a must-deliver frame carrying zero changed state,
	//     and this fires on every tab switch and once per overlay-bearing tab
	//     on every attach round — landing exactly when the 64-slot critical
	//     queue is most loaded. No snapshot either: it would schedule a write
	//     of data the snapshot excludes.
	//   - Unseen: PERSISTED but not broadcast. The TUI owns the live value and
	//     seeds from this copy only when it first sees a pane, so it needs no
	//     echo — and it reports one per completion, dozens in a burst at attach
	//     while the event replay re-derives marks across a large workspace. The
	//     snapshot request is debounced, and the snapshot is the whole point.
	//
	// Gated on the quiet fields being PRESENT rather than on the predicate
	// alone, so a new payload field nobody has listed still broadcasts — the
	// safe direction updateTouchesBroadcastState promises.
	//
	// A TUI still reports every `cd` its emulator saw, but the daemon has
	// usually stored the same directory already from the same OSC 7
	// (detectOSC7CWD). A report of ONLY a directory the pane already has
	// broadcasts nothing: one broadcast per `cd`, not one from the daemon and
	// one per attached TUI. Any other field keeps the rules below, so a field
	// added later still broadcasts.
	if cwdUnchanged && payload == (ipc.UpdatePanePayload{PaneID: payload.PaneID, CWD: payload.CWD}) {
		return
	}
	quiet := payload.OverlayVisible != nil || payload.Unseen != nil
	if quiet && !updateTouchesBroadcastState(payload) {
		if payload.Unseen != nil {
			d.requestSnapshot()
		}
		return
	}
	d.broadcastState()
	d.requestSnapshot()
}

// updateTouchesBroadcastState reports whether a partial pane update carried any
// field a client or the disk snapshot can see. Enumerated rather than inferred
// from "OverlayVisible is the only non-nil field", so a new field added to
// UpdatePanePayload without a line here keeps broadcasting — the safe direction.
//
// Unseen is deliberately NOT listed: it is on the wire and in the snapshot, but
// a client seeds it once and otherwise trusts its own value, so broadcasting it
// would cost a full state frame per completion for nothing. See the unseen-only
// branch in handleUpdatePane.
func updateTouchesBroadcastState(p ipc.UpdatePanePayload) bool {
	return p.Name != "" ||
		p.CWD != "" ||
		p.Muted != nil ||
		p.Eager != nil ||
		p.PinnedAttention != nil ||
		p.MarkedForDeletion != nil
}

func (d *Daemon) handleReloadPlugins() {
	if _, err := plugin.EnsureDefaultPlugins(config.PluginsDir()); err != nil {
		log.Printf("reload: ensure defaults: %v", err)
	}
	if err := d.registry.LoadFromDir(config.PluginsDir()); err != nil {
		log.Printf("reload: load plugins: %v", err)
	}
	d.registry.DetectAvailability()
	log.Printf("plugins reloaded")
}

func (d *Daemon) handleUpdateLayout(conn *ipc.Conn, msg *ipc.Message) {
	var payload ipc.UpdateLayoutPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}

	// Under sm.mu: SnapshotState copies Layout under the same lock, and
	// MovePane reads it there for its template check.
	switch d.session.SetTabLayout(payload.TabID, payload.Layout, payload.BaseRev) {
	case layoutStale:
		logger.Debug("update_layout: refused tab=%s (stale base_rev)", payload.TabID)
		// Answered only when the write carries an ID (replyError): the
		// browser reverts its drag preview at once. The TUI sends none and
		// adopts the next broadcast instead.
		d.replyError(conn, msg, ipc.ErrCodeStale, "the layout changed since base_rev")
		return
	case layoutNoTab:
		logger.Debug("update_layout: refused tab=%s (unknown tab)", payload.TabID)
		d.replyError(conn, msg, ipc.ErrCodeStale, "no such tab")
		return
	}
	// Every client now sends an update only after ITS OWN change and adopts
	// a broadcast whose layout_rev is newer than what it holds (spec §7.1),
	// so echoing this accepted write back to the sender cannot make it send
	// again — the feedback loop this comment used to warn about is
	// structurally impossible now, not merely avoided by omission.
	// requestBroadcast coalesces a burst of these (see broadcast_coalesce.go).
	d.requestSnapshot()
	d.requestBroadcast()
}

// resizeKick re-applies a pane's last known size to its PTY, with a
// 1-column jiggle so the child receives a real size-change event.
//
// Windows ConPTY delivers resizes to the child as WINDOW_BUFFER_SIZE_EVENTs
// in its console input queue; events fired before the child starts reading
// input (claude/node mid-boot) are dropped and never replayed. The TUI's
// initial resize_pane lands ~25 ms after spawn and can be lost that way,
// leaving the child rendering at the spawn-time 80x24 until the next window
// resize. Called on the pane's first output — the child is alive and its
// console is wired up by then. No-op while the size is still unknown
// (resize_pane not yet received).
func resizeKick(pty apty.Session, cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	if cols > 1 {
		if err := pty.Resize(uint16(rows), uint16(cols-1)); err != nil {
			log.Printf("resize kick (jiggle): %v", err)
		}
	}
	if err := pty.Resize(uint16(rows), uint16(cols)); err != nil {
		log.Printf("resize kick: %v", err)
	}
}

// redrawKick asks a live child to repaint itself, for a pane that received no
// ghost replay on attach.
//
// Plugins with ghost_buffer = false (the AI panes) are deliberately excluded
// from replay: they run on the alternate screen, and a ring buffer of their
// output can begin mid-escape-sequence, so replaying it produces garbage rather
// than history. The cost is that a reconnecting client is sent nothing at all
// for such a pane — the PTY is attached and the process is mid-conversation,
// but the rectangle is blank until the child next writes something, and a
// full-screen program has no reason to do that unprompted. The pane reads as
// dead when it is perfectly healthy.
//
// There are TWO mechanisms, and the load-bearing fact is that NEITHER is
// universal — no single trigger repaints every full-screen program.
//
// A plugin's declared RedrawKey is written to the child's stdin. That is INPUT
// rather than a signal, which is why it is opt-in per plugin rather than
// applied to every replay-less pane: the plugin author is asserting both that
// their program treats the byte as "repaint" and that nothing else is reading
// its stdin. A pane sitting in `cat > file` or at a password prompt would
// receive it as data.
//
// Everything else gets a resize jiggle instead, which needs no opt-in because
// SIGWINCH is a signal and cannot be misread as data. Declaring a key therefore
// MEANS "I ignore SIGWINCH", and suppresses the jiggle.
//
// The measurements are why it is split this way, and they are counter-intuitive
// in both directions. On a real PTY: vim repaints with ~5 KB after a 1-column
// jiggle; claude-code emits 0 bytes from its main UI, because it re-lays-out on
// a resize but only paints on its own render tick, which input drives; opencode
// is the exact inverse of claude-code, emitting ~8 KB on SIGWINCH and NOTHING
// on Ctrl+L (measured 2026-07-31).
//
// Both halves of this have already shipped as bugs. The first version used only
// the jiggle and silently did nothing for claude-code. Its fix concluded from
// that one program that SIGWINCH "does not work" and made the key the ONLY
// mechanism — which left opencode and lazygit (ghost_buffer = false, no
// redraw_key) coming back blank from every reattach, locally as well as
// remotely, with a live process behind them. Adding redraw_key = "\f" to
// opencode, the obvious fix that the plugin schema invites, would have been a
// no-op.
//
// Writes go through EnqueueInput, never pane.PTY.Write directly: a child that
// has stopped reading stdin fills the kernel buffer and blocks the writer
// forever, and this runs on the attaching client's dispatch goroutine.
func (d *Daemon) redrawKick(pane *Pane, typ string) {
	if p := d.registry.Get(typ); p != nil && p.Persistence.RedrawKey != "" {
		log.Printf("attach: redraw kick pane %s (type=%s, no ghost replay, %d bytes)",
			pane.ID, typ, len(p.Persistence.RedrawKey))
		// Throttled, because the resize that follows this attach kicks the same
		// pane again milliseconds later and claude-code reads the pair as
		// /clear (issue #169).
		d.sendRedrawKey(pane, typ, p.Persistence.RedrawKey)
		return
	}

	// No key declared, so jiggle the size. This also covers a pane whose type is
	// not in the registry at all, which is the safe direction: a signal cannot
	// corrupt a program's input the way a guessed key could.
	//
	// The size is the PREVIOUS client's, because this runs inside handleAttach
	// and the new client's resize_pane has not arrived yet. A laptop attaching
	// after a desktop therefore gets one frame laid out for the old width. That
	// is transient rather than stuck: the real resize that follows is itself a
	// SIGWINCH, and a program that repaints on this one repaints on that one
	// too. Skipping the kick when the size is about to change is not available —
	// nothing here knows the incoming client's geometry.
	//
	// PTY and ExitCode are read in ONE span, together with the size. Taking them
	// separately would let onPaneExit land in between and leave this resizing a
	// closed PTY with a live-looking pointer.
	pane.PluginMu.Lock()
	pty, exited, cols, rows := pane.PTY, pane.ExitCode != nil, pane.Cols, pane.Rows
	pane.PluginMu.Unlock()
	if pty == nil || exited {
		return
	}
	log.Printf("attach: redraw kick pane %s (type=%s, no ghost replay, resize jiggle %dx%d)",
		pane.ID, typ, cols, rows)
	// Resize syscall outside the lock, same discipline as handleResizePane.
	resizeKick(pty, cols, rows)
}

func (d *Daemon) streamPTYOutput(paneID string, pty apty.Session, generation uint64) {
	readBuf := make([]byte, 32*1024)
	dataCh := make(chan []byte, 64)

	// Reader goroutine: continuously reads from PTY
	go func() {
		defer close(dataCh)
		for {
			n, err := pty.Read(readBuf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, readBuf[:n])
				dataCh <- chunk
			}
			if err != nil {
				return
			}
		}
	}()

	runCoalescer(dataCh,
		func() {
			// First output proves the child's console is wired up — re-apply
			// the size in case the initial resize event was dropped during
			// boot (see resizeKick).
			if pane := d.session.Pane(paneID); pane != nil {
				// paneSize, not a direct read: this is the PTY output goroutine
				// and handleResizePane writes the pair from a conn dispatch
				// goroutine.
				cols, rows := paneSize(pane)
				resizeKick(pty, cols, rows)
			}
		},
		func(b []byte) { d.flushChildOutput(paneID, b, generation) },
	)

	// dataCh closed: PTY EOF. Capture process exit code (protected by
	// PluginMu to avoid data race).
	if pane := d.session.Pane(paneID); pane != nil {
		code := pty.WaitExit()
		d.onPaneExitGeneration(pane, code, generation)
	}
}

// onPaneExit records the exit state, emits the process_exit event, and
// auto-destroys overlay panes. Extracted from streamPTYOutput so it can be
// called and tested without a real PTY.
//
// Goroutine safety: called from the PTY-output goroutine. All sub-operations
// (PluginMu, session.mu, broadcast, requestSnapshot) take their own locks and
// are safe to call from any goroutine — the broadcast helpers already document
// this property (see the nil-guarded broadcast helper).
func (d *Daemon) onPaneExit(pane *Pane, code int) {
	d.onPaneExitGeneration(pane, code, 0)
}

func (d *Daemon) onPaneExitGeneration(pane *Pane, code int, generation uint64) {
	pane.PluginMu.Lock()
	if generation != 0 && (generation != pane.ptyGen || pane.PTY == nil) {
		pane.PluginMu.Unlock()
		return
	}
	pane.ExitCode = &code
	pane.ExitedAt = time.Now()
	isOverlay := pane.Overlay
	exitGen := generation
	if exitGen == 0 {
		exitGen = pane.ptyGen
	}
	pane.PluginMu.Unlock()
	log.Printf("pane %s: process exited with code %d", pane.ID, code)

	// The child died with its subagents: their worktrees are free. Bound to
	// THIS child's generation, so a restart that already probed keeps its
	// own records however late this exit is handled.
	d.agentWT.subagentsExited(pane.ID, exitGen)

	// The run's unfinished last line gets its one notice match now: a tool
	// that prints "please update to v1.55.1" and exits without a newline
	// would otherwise never be matched (pluginlines.go). Before the fix
	// branch, which sees the marker still set and so matches nothing for a
	// fix child's own tail.
	d.flushPluginTail(pane, generation)

	// A fix's exit is the fix's outcome, not the pane's: no exit card, no
	// task failed, and a zero exit starts the pane's normal command again
	// (pluginfix.go). Ahead of the conversion branch below for the same
	// reason that one is ahead of the card.
	if d.onFixExit(pane, code, generation) {
		return
	}

	// A pane that was converted from a terminal goes back to being one when its
	// agent exits normally, so the shell -> agent -> /exit -> shell loop does
	// not end every cycle on a dead pane. It takes the exit card with it: the
	// pane is already back at a prompt, and "Process exited (code 0)" on a live
	// shell reads as a fault.
	if d.returnToShellOnCleanExit(pane, code) {
		return
	}

	severity := "info"
	title := "Process exited (code 0)"
	if code != 0 {
		severity = "error"
		title = fmt.Sprintf("Process failed (code %d)", code)
	}
	d.emitEvent(withExcerpt(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    pane.ID,
		TabID:     pane.CurrentTabID(),
		PaneName:  pane.Name,
		Type:      "process_exit",
		Title:     title,
		Severity:  severity,
		Timestamp: time.Now(),
		Data:      map[string]string{"exit_code": strconv.Itoa(code)},
	}, paneOutputExcerpt(pane, 5)))

	// Overlay panes are ephemeral: auto-destroy on exit so the TUI
	// reconciliation clears the slot and the next Alt+G creates fresh.
	// Normal panes survive as exited husks (existing behavior unchanged).
	if isOverlay {
		tabID := pane.CurrentTabID()
		if err := d.session.DestroyPane(pane.ID); err != nil {
			// A retention eviction destroys the pane and the child exits
			// afterwards, so "not found" here means the pane was already
			// reaped — an ordinary outcome, and the pass that reclaimed it has
			// already cleaned up and broadcast. Reporting it as a failure would
			// put an error line and a redundant workspace-state frame on a
			// success path, in a daemon that runs for weeks.
			if !errors.Is(err, ErrPaneNotFound) {
				log.Printf("onPaneExit: destroy overlay %s: %v", pane.ID, err)
			}
			return
		}
		log.Printf("pane exit: auto-destroying overlay %s", pane.ID)
		d.cleanupPaneArtifacts(pane.ID)
		// ensureTabNotEmpty is a cheap no-op when normal panes remain (the
		// common case). It guards the degenerate case where an overlay was
		// somehow the tab's only pane — shouldn't happen because
		// handleDestroyPane calls ensureTabNotEmpty before we get here, but
		// defense in depth costs nothing.
		d.ensureTabNotEmpty(tabID)
		d.broadcastState()
		d.requestSnapshot()
	}
}

// mouseModeBroadcastCooldown throttles mouse-mode state broadcasts. Normal apps
// toggle mouse modes at most a couple times (startup enable, exit disable), so
// this never delays a real change; it only collapses a pathological or hostile
// PTY stream that alternates a mode every flush, which would otherwise force an
// unbounded full-snapshot broadcast storm.
const mouseModeBroadcastCooldown = 250 * time.Millisecond

func (d *Daemon) flushPaneOutput(paneID string, data []byte) {
	d.flushPaneOutputGeneration(paneID, data, 0)
}

// flushPaneOutputGeneration publishes text the daemon itself writes into a
// pane (a plugin notice, the sandbox sign-in). It is shown and recorded like
// the child's output, but a terminal query inside it is never answered: only
// flushChildOutput's bytes are (answerQueries).
func (d *Daemon) flushPaneOutputGeneration(paneID string, data []byte, generation uint64) {
	d.flushOutput(paneID, data, generation, false)
}

// flushChildOutput publishes a chunk the pane's own program wrote to its PTY
// (streamPTYOutput), and answers the terminal queries in it.
func (d *Daemon) flushChildOutput(paneID string, data []byte, generation uint64) {
	d.flushOutput(paneID, data, generation, true)
}

func (d *Daemon) flushOutput(paneID string, data []byte, generation uint64, fromChild bool) {
	pane := d.session.Pane(paneID)
	if pane == nil {
		return
	}
	// holdGate is held for read from BEFORE the OutputBuf write until after
	// the hold append and broadcast, so publishing these bytes and delivering
	// them are one step against an attach's hold (outputhold.go). Taken any
	// later, a whole handleAttach fits between the two: its replay already
	// carries the bytes (end = outPos), its hold never sees them, and the
	// broadcast then sends them again to the now-unheld conn.
	//
	// Order holdGate → PluginMu, as everywhere: nothing takes holdGate while
	// holding a PluginMu. The span below does no I/O and spawns nothing —
	// Broadcast only enqueues — which is why the detectors and plugin
	// handlers run after it: the hand-start conversion restarts the pane,
	// and a flush re-entered from there would ask for the read lock again
	// behind a waiting writer.
	msg, _ := ipc.NewMessage(ipc.MsgPaneOutput, ipc.PaneOutputPayload{
		PaneID:     paneID,
		Data:       data,
		Generation: generation,
	})
	d.holdGate.RLock()
	pane.PluginMu.Lock()
	if generation != 0 && (generation != pane.ptyGen || pane.PTY == nil) {
		pane.PluginMu.Unlock()
		d.holdGate.RUnlock()
		return
	}
	if pane.OutputBuf != nil {
		// Hand the buffer over from the restored session to this child on its
		// first byte. Until now OutputBuf held the PREVIOUS session's bytes so
		// a pane the user never opened still had history to persist and to
		// replay on reconnect; from here it is this child's stream, which is
		// what makes a reconnect replay reproduce the child's screen exactly
		// instead of laying it over a different session's.
		//
		// The reset happens INSIDE the PluginMu span, with the flag flip:
		// handleAttach decides "replay the child's own stream" on !ghostSeeded
		// while holding PluginMu, so a window where the flag is already false
		// and the buffer still holds the previous session's bytes would have
		// it replay THOSE, with no scroll-out — the corrupted join of
		// 2026-08-03. Reset is an index write under the ring's own mutex, not
		// I/O, and PluginMu → ringbuf.mu is the order handleAttach's Bytes()
		// already takes.
		if pane.ghostSeeded {
			pane.OutputBuf.Reset()
			pane.ghostSeeded = false
		}
		pane.OutputBuf.Write(data)
	}
	// The stream position, in the SAME span as the OutputBuf write: an attach
	// reads outPos beside the buffer bytes it replays, so the two always
	// describe the same instant. Counted even with no OutputBuf.
	start := pane.outPos
	pane.outPos += uint64(len(data))

	// Update idle tracking + mouse-mode state (guarded by PluginMu).
	now := time.Now()
	flushedAt := now
	pane.LastOutputAt = now
	pane.IdleNotified = false
	scanData := data
	if len(pane.modeScanTail) > 0 {
		scanData = make([]byte, 0, len(pane.modeScanTail)+len(data))
		scanData = append(append(scanData, pane.modeScanTail...), data...)
	}
	newModes, tail := scanMouseModes(pane.MouseModes, scanData)
	pane.MouseModes = newModes
	// Copy: tail aliases scanData, which may alias the caller's reused read
	// buffer.
	pane.modeScanTail = append(pane.modeScanTail[:0], tail...)
	// A mouse-mode toggle (rare: once at startup, once at exit) must reach the
	// TUI so it can start/stop forwarding wheel events to the app. broadcastState
	// builds a full workspace snapshot, and the child fully controls its PTY
	// output, so we throttle: broadcast only when the state differs from what
	// clients last saw AND a cooldown has elapsed. Comparing against the
	// last-broadcast state (not the last-scanned state) means a change suppressed
	// inside the cooldown window is re-evaluated on the next flush and still
	// delivered once the window passes — normal apps never hit the window.
	// wireState, not the whole struct: altScreen never reaches a client, so a
	// pane entering or leaving the alternate screen must not cost a workspace
	// broadcast. `less`, `vim` and `git log` do that routinely.
	var doMouseBroadcast bool
	if newModes.wireState() != pane.mouseBroadcast.wireState() && now.Sub(pane.lastMouseBroadcastAt) >= mouseModeBroadcastCooldown {
		pane.mouseBroadcast = newModes
		pane.lastMouseBroadcastAt = now
		doMouseBroadcast = true
	}
	pane.PluginMu.Unlock()
	if d.afterFlushPublish != nil {
		d.afterFlushPublish(paneID)
	}

	// Held conns get a copy through their hold; the broadcast skips them.
	// Outside PluginMu, and Broadcast only enqueues, so the gate is held
	// across no I/O.
	d.holdOutput(paneID, start, data, generation)
	if d.afterHoldOutput != nil {
		d.afterHoldOutput(paneID)
	}
	d.broadcast(msg)
	d.holdGate.RUnlock()

	// After the gate, not inside it: broadcastState builds the whole
	// workspace, which must not be held under holdGate. The cost is order:
	// sendLoop prefers the must-deliver queue only when both queues hold a
	// frame at the same moment, so an idle sendLoop usually writes this chunk
	// BEFORE the state frame. Enabling is unaffected — the TUI's own emulator
	// sees ?1000h in the chunk, and tracking is local OR daemon. Disabling
	// opens a window of a few milliseconds where the daemon flag is still true
	// after the chunk cleared the local one, so a wheel notch then can type
	// SGR mouse escapes into a program that just turned tracking off.
	// Accepted: it is far smaller than the 250 ms mouseModeBroadcastCooldown
	// gap that already exists.
	if doMouseBroadcast {
		logger.Debug("pane %s: mouse-mode change tracking=%v sgr=%v", paneID, newModes.tracking(), newModes.sgr)
		d.broadcastState()
	}

	// Ahead of the detectors: detectHandStart can restart the pane, and an
	// answer meant for this child must not reach its replacement.
	d.answerQueries(pane, data, generation, fromChild)

	// The detectors read the same bytes the clients were just sent; none of
	// them changes what this chunk is or which generation it carries.
	d.detectBellEvent(pane, paneID, data)
	// Before the OSC 133 detector: a conversion restarts the pane, and the
	// shell's own prompt hooks emit a D for the command it never ran. Running
	// the conversion first means that D lands on a superseded generation.
	// The arrival stamp is taken at the top of this flush, where the bytes
	// actually arrived. Taken inside detectHandStart it measured only that
	// function's own parse work — microseconds — so the fallback freshness
	// bound for a shell that cannot supply a timestamp was inert, and a marker
	// delayed in the queue or the coalescer was still answered.
	d.detectHandStart(pane, paneID, data, flushedAt)
	d.detectOSC7CWD(pane, data, generation)
	d.detectOSC133Exit(pane, paneID, data)
	d.applyPluginHandlers(pane, paneID, data, generation)
}

// detectBellEvent checks for standalone bell characters (not OSC terminators).
func (d *Daemon) detectBellEvent(pane *Pane, paneID string, data []byte) {
	const bellCooldown = 30 * time.Second
	if !bytes.Contains(data, []byte{0x07}) {
		return
	}
	cleaned := oscBellRe.ReplaceAll(data, nil)
	if !bytes.Contains(cleaned, []byte{0x07}) {
		return
	}
	// Cooldown bookkeeping under the lock; emit AFTER releasing it.
	// emitEvent re-locks this pane's PluginMu for the mute check, and Go
	// mutexes are not reentrant — emitting while holding the lock
	// self-deadlocked the output goroutine, and every subsystem touching
	// this pane's PluginMu queued behind it (snapshot loop, idle checker,
	// memreport, switch-tab broadcast): the daemon-wide freeze caught by
	// the snapshot watchdog's goroutine dump on 2026-06-12. Claude rings
	// the terminal bell exactly when it wants attention, arming this on
	// every "waiting for your input".
	pane.PluginMu.Lock()
	if !pane.LastBellEventAt.IsZero() && time.Since(pane.LastBellEventAt) < bellCooldown {
		pane.PluginMu.Unlock()
		return
	}
	pane.LastBellEventAt = time.Now()
	tabID := pane.CurrentTabID()
	name := pane.Name
	pane.PluginMu.Unlock()
	d.emitEvent(withExcerpt(PaneEvent{
		ID: uuid.New().String(), PaneID: paneID, TabID: tabID,
		PaneName: name, Type: "bell",
		Title: "Attention", Severity: "warning", Timestamp: time.Now(),
	}, paneOutputExcerpt(pane, 3)))
}

// detectOSC133Exit parses OSC 133;D (command complete) sequences from shell integration.
func (d *Daemon) detectOSC133Exit(pane *Pane, paneID string, data []byte) {
	idx := bytes.Index(data, []byte("\x1b]133;D;"))
	if idx < 0 {
		return
	}
	rest := data[idx+8:]
	end := bytes.IndexAny(rest, "\x07\x1b")
	if end <= 0 {
		return
	}
	code, err := strconv.Atoi(string(rest[:end]))
	if err != nil {
		return
	}
	severity := "info"
	title := "Command completed"
	if code != 0 {
		severity = "error"
		title = fmt.Sprintf("Command failed (code %d)", code)
	}
	d.emitEvent(withExcerpt(PaneEvent{
		ID: uuid.New().String(), PaneID: paneID, TabID: pane.CurrentTabID(),
		PaneName: pane.Name, Type: "command_complete",
		Title: title, Severity: severity, Timestamp: time.Now(),
		Data: map[string]string{"exit_code": strconv.Itoa(code)},
	}, paneOutputExcerpt(pane, 5)))
}

// applyPluginHandlers runs scraping and the error handlers on the raw chunk
// (ANSI-stripped for the handlers), then the [update] notice on its complete
// lines (pluginlines.go), for non-terminal plugins. Nothing is scraped or
// matched while a plugin fix runs in the pane: its output is the fix's, not
// the tool's — a login banner must not overwrite the tool's scraped state
// any more than it may open a dialog.
func (d *Daemon) applyPluginHandlers(pane *Pane, paneID string, data []byte, generation uint64) {
	if pane.Type == "" || pane.Type == "terminal" || pluginFixRunning(pane) {
		return
	}
	p := d.registry.Get(pane.Type)
	if scraped := plugin.ScrapeOutput(p, data); scraped != nil {
		pane.PluginMu.Lock()
		if pane.PluginState == nil {
			pane.PluginState = make(map[string]string)
		}
		for k, v := range scraped {
			pane.PluginState[k] = v
			log.Printf("pane %s: scraped %s=%.8s...", paneID, k, v)
		}
		pane.PluginMu.Unlock()
	}
	if p == nil || (len(p.ErrorHandlers) == 0 && p.Update == nil) {
		return
	}
	// The run reset first, so the handlers' dedupe set is per run whether or
	// not the plugin has a notice to carry a tail for.
	resetPluginRun(pane, generation)
	if len(p.ErrorHandlers) > 0 {
		d.matchPluginHandlers(pane, paneID, p, string(stripPluginText(data)))
	}
	if p.Update == nil {
		return
	}
	for _, line := range d.pluginLines(pane, data, generation) {
		d.matchUpdateNotice(pane, paneID, p, line, generation)
	}
}

// broadcast sends a message to all connected clients, tolerating a nil server.
// d.server is nil during the early-startup window (respawnPanes runs before the
// IPC server is created), and a restored pane's streamPTYOutput goroutine can
// fire a broadcast in that window — so every broadcast site must nil-check.
func (d *Daemon) broadcast(msg *ipc.Message) {
	if d.server != nil {
		d.server.Broadcast(msg)
	}
}

// currentStateRev is the rev of the newest state built so far (0 for none).
func (d *Daemon) currentStateRev() uint64 {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	return d.stateRev
}

func (d *Daemon) broadcastState() {
	if d.server == nil {
		return
	}
	state := d.buildWorkspaceState()
	resp, _ := ipc.NewMessage(ipc.MsgWorkspaceState, state)
	d.broadcast(resp)
}

// buildWorkspaceState is guarded by stateMu for its whole body, so "read every
// state field, then take the next rev" is one step: the size master and
// client count are read OUTSIDE SnapshotState, and without the lock two
// concurrent builders could interleave their reads with their rev bumps and
// hand out a rev whose number disagrees with which content it describes.
//
// The rule this depends on: NEVER call buildWorkspaceState or broadcastState
// while holding sm.mu, a pane's PluginMu, gitCache's lock, clients.mu, or the
// update-info lock — this function takes every one of them (through
// SnapshotView, masterID, clientCount, currentUpdateInfo), so a caller already
// holding one would self-deadlock. A pane's spawnMu is deliberately NOT on
// that list any more: the lazy spawn (ensurePaneSpawned) holds it across the
// whole spawn, and a spawn announces itself from inside that hold — an sbx
// pane standing down while its sandbox is prepared (beginSbxPrepare), a
// sandbox pane starting the sign-in. While Pending was read here under
// spawnMu, that announce waited on its own caller with stateMu held, and
// every later broadcast on the daemon — attach, new tab, new pane — waited
// behind it: a project switch onto a deferred sbx pane froze the whole
// daemon (2026-10-22, v1.93.0). Pending is an atomic now, read with no lock.
func (d *Daemon) buildWorkspaceState() ipc.WorkspaceState {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()

	state := d.workspaceStateFromView(d.session.SnapshotView(), true)
	// Broadcast-only (never persisted): announced newer release, if any.
	if info := d.currentUpdateInfo(); info != nil {
		state.Update = info
	}
	// Broadcast-only as well: the size master's client id ("" for none) and
	// the attached-client count. Each TUI reads them to tell whether it is the
	// master or a follower. snapshot() writes size_master to disk by itself,
	// for the restart reserve; the count means nothing after a restart.
	master := d.sizeMasterForState()
	state.SizeMaster = &master
	n := d.clientCount()
	state.Clients = &n
	// Broadcast-only, omitted unless true: a daemon in session 0 (started over
	// ssh, or by a service) has no saved credentials and no visible desktop.
	state.DaemonLimited = d.limited
	// Broadcast-only: every 3b daemon owns its own groups, recent folders and
	// notes, and states so on every frame — the TUI never reads hello_resp, so
	// this is the one frame it can learn the capability from.
	state.SharedData = true

	// LAST, under the same lock as everything above: rev order must equal
	// content order, or a client applying frames by rev can adopt a lower-
	// numbered one that actually describes newer state. RunID is new per
	// daemon process (New), so a client can tell a restart (rev starts again
	// at 1) from a stale frame. workspaceStateFromSnapshot/snapshot() do not
	// set either — a disk snapshot is not a numbered frame.
	d.stateRev++
	state.Rev = d.stateRev
	state.RunID = d.runID
	return state
}

// workspaceStateFromSnapshot is the pure half of buildWorkspaceState — it
// turns an already-taken SnapshotState into the wire/persistence map. Callers
// that already hold a consistent snapshot (e.g. snapshot()) reuse it instead
// of calling SnapshotState a second time.
//
// includeOverlays controls whether ephemeral overlay panes are present in the
// output. Pass true for live broadcasts (TUI needs them for routing) and false
// for disk snapshots (overlays are intentionally ephemeral — gone on restart).
//
// projects/activeProject come from the SAME SnapshotState call as tabs/
// panesByTab — see SnapshotState's doc comment. They ride both the disk
// snapshot and the live broadcast because this function is shared by both
// (buildWorkspaceState and snapshot()); writing them only at the persist.Save
// call site would leave every broadcast project-less.
func (d *Daemon) workspaceStateFromSnapshot(activeTab string, tabs []*Tab, panesByTab map[string][]*Pane, projects []Project, activeProject string, includeOverlays bool) ipc.WorkspaceState {
	tabList := make([]ipc.TabState, 0, len(tabs))
	paneList := make([]ipc.PaneState, 0)

	for _, tab := range tabs {
		// Overlay is PluginMu-guarded like Muted: handleCreatePane sets it
		// AFTER the pane is published to the session maps, concurrently with
		// this snapshot/broadcast. Capture one consistent view per tab here
		// and reuse it for both the pane-ID filter and the pane-loop skip.
		overlayIDs := make(map[string]bool)
		for _, pane := range panesByTab[tab.ID] {
			pane.PluginMu.Lock()
			isOverlay := pane.Overlay
			pane.PluginMu.Unlock()
			if isOverlay {
				overlayIDs[pane.ID] = true
			}
		}
		paneIDs := make([]string, 0, len(tab.Panes))
		for _, pid := range tab.Panes {
			if !includeOverlays && overlayIDs[pid] {
				continue
			}
			paneIDs = append(paneIDs, pid)
		}
		tabData := ipc.TabState{
			ID:        tab.ID,
			Name:      tab.Name,
			Color:     tab.Color,
			Panes:     paneIDs,
			ProjectID: tab.ProjectID,
			// Unconditional, unlike Layout below: every client compares
			// this against its own copy on every broadcast to decide whether
			// to adopt (spec §7.1), including a tab whose layout has never
			// been written, so it must be on the wire even at its zero value.
			LayoutRev: tab.LayoutRev,
		}
		if len(tab.Layout) > 0 {
			tabData.Layout = tab.Layout
		}
		if tab.TemplateLayout != "" {
			tabData.TemplateLayout = tab.TemplateLayout
		}
		if tab.TemplateMain != "" {
			tabData.TemplateMain = tab.TemplateMain
		}
		tabList = append(tabList, tabData)

		for _, pane := range panesByTab[tab.ID] {
			// overlayIDs was captured under PluginMu above — reuse it so the
			// skip decision agrees with the pane-ID filter for this snapshot.
			if !includeOverlays && overlayIDs[pane.ID] {
				continue
			}
			// tab_id is the tab that LISTS this pane in this snapshot, never
			// pane.TabID read afterwards: a MovePane between SnapshotState and
			// here would make the two disagree within one frame, and the TUI's
			// applyTemplateLayout bails on exactly that mismatch.
			paneData := ipc.PaneState{
				ID:    pane.ID,
				TabID: tab.ID,
			}
			if pane.Name != "" {
				paneData.Name = pane.Name
			}
			// Type and CWD are PluginMu-protected: spawnRestoredPane mutates
			// them on the lazy-spawn error paths (CWD="" when the saved dir is
			// gone, Type="terminal" on spawn fallback) concurrently with this
			// snapshot. Capture both under the same lock as the other
			// PluginMu-guarded fields (Overlay included — see session.go).
			pane.PluginMu.Lock()
			typ := pane.Type
			cwd := pane.CWD
			isOverlay := pane.Overlay
			mouseTracking := pane.MouseModes.tracking()
			mouseSGR := pane.MouseModes.sgr
			bracketedPaste := pane.MouseModes.bracketedPaste
			sessionID := pane.PluginState["session_id"]
			historyLines := pane.HistoryLines
			lastModel := pane.LastModel
			lastContextTokens := pane.LastContextTokens
			if len(pane.PluginState) > 0 {
				// Copy to avoid holding lock during JSON marshal
				ps := make(map[string]string, len(pane.PluginState))
				for k, v := range pane.PluginState {
					ps[k] = v
				}
				paneData.PluginState = ps
			}
			if pane.Muted {
				paneData.Muted = true
			}
			if pane.Eager {
				paneData.Eager = true
			}
			// PERSISTED because the loop it serves spans restarts: a user whose
			// habit is shell -> agent -> /exit -> shell would otherwise find
			// every cycle after a daemon restart ending on a dead agent pane.
			if pane.ConvertedFromTerminal != "" {
				paneData.ConvertedFrom = pane.ConvertedFromTerminal
			}
			// PERSISTED so the restore resumes the conversation the user
			// started by hand. Without it the session id in plugin_state is
			// indistinguishable from one Quil itself preassigned, and the
			// UI would claim tracking that a restart silently dropped.
			if pane.Adopted {
				paneData.Adopted = true
			}
			// PERSISTED for the reason the field exists: the mark is the user's
			// own, nothing re-derives it, and a hook edge that would set it
			// again is never coming. Written here rather than in the
			// includeOverlays block so ONE line serves both the disk snapshot
			// and the broadcast — the same arrangement muted has.
			if pane.PinnedAttention {
				paneData.PinnedAttention = true
			}
			// PERSISTED for the same reason, and the case for it is stronger:
			// the mark is set precisely so the user can walk away from a pane
			// with a job still running and decide about it later, and "later"
			// routinely spans a restart. A mark lost there sends them back to
			// reading the scrollback, which is what the mark replaces.
			if pane.MarkedForDeletion {
				paneData.MarkedForDeletion = true
			}
			// PERSISTED so the green "finished while you were away" tab
			// survives a TUI restart, which is when the user most needs it:
			// they left the pane running, came back, and want to know what
			// finished. The client derives the mark and reports it; this copy
			// only has to outlive the client. Same one-line-serves-both
			// arrangement as the pin.
			if pane.Unseen {
				paneData.Unseen = true
			}
			// PERSISTED, unlike SpawnError beside it: this is how restore tells
			// a missing worktree from a stale browsed directory, and without it
			// the snapshot carries only CWD, which cannot distinguish them.
			if pane.WorktreeOwned {
				paneData.WorktreeOwned = true
			}
			if pane.QuilMCP {
				paneData.QuilMCP = true
			}
			// Persisted for the same reason, and it is the half that says WHICH
			// directory. Without it a restored pane can only name its CWD, which
			// the shell has been rewriting all along — see Pane.WorktreePath.
			if pane.WorktreePath != "" {
				paneData.WorktreePath = pane.WorktreePath
			}
			// The identity token is written to DISK only (includeOverlays is
			// false for the snapshot): it is the daemon's own proof, of no use
			// to a client.
			if !includeOverlays && pane.WorktreeToken != "" {
				paneData.WorktreeToken = pane.WorktreeToken
			}
			// The sandbox pair. The image is what makes a restored pane
			// sandboxed at all; the container CWD is what the resume path
			// needs and cannot re-derive, since Claude names a transcript
			// directory after the working directory its own process saw.
			//
			// The pane TYPE is written with a sandbox prefix alongside them
			// (see sandboxPaneType). That is what protects a DOWNGRADE: a
			// daemon too old to read these keys would otherwise restore a
			// sandbox pane as an ordinary one pointed at the worktree — an
			// agent on the host, silently un-sandboxed — where an unknown
			// type falls back to a plain shell.
			if pane.SandboxImage != "" {
				paneData.SandboxImage = pane.SandboxImage
				auth := pane.SandboxAuth
				paneData.SandboxAuth = &auth
				claudeConfig := pane.SandboxClaudeConfig
				paneData.SandboxClaudeConfig = &claudeConfig
				paneData.Type = sandboxPaneType(pane.Type)
			}
			// An sbx pane has no image, so the block above does not see it. The
			// type prefix is what makes an older daemon refuse it rather than
			// start the agent on the host.
			if pane.SandboxBackend != "" {
				paneData.SandboxBackend = pane.SandboxBackend
				paneData.SandboxName = pane.SandboxName
				paneData.Type = sandboxPaneType(pane.Type)
			}
			if pane.ContainerCWD != "" {
				paneData.ContainerCWD = pane.ContainerCWD
			}
			// PERSISTED, unlike the branch it stands for. A snapshot landing
			// inside the checkout window would otherwise restore an ordinary
			// terminal in the repository root — the bug this feature removes,
			// brought back from disk. See Pane.WorktreeInterrupted.
			if pane.PreparingWorktree != "" || pane.WorktreeInterrupted {
				paneData.WorktreeInterrupted = true
			}
			// SpawnError is captured for the BROADCAST only — see
			// includeOverlays below. It is never written to paneData.
			spawnErr := pane.SpawnError
			// Same: captured under the lock that protects it, written to
			// paneData only on the broadcast side.
			preparingWorktree := pane.PreparingWorktree
			// And the same again for the fix the pane is running, and for
			// whether the child has exited (ExitCode is PluginMu-guarded).
			fixLabel := pane.FixLabel
			exited := pane.ExitCode != nil
			runGen := pane.ptyGen
			// Captured here rather than read below: this runs on the snapshot
			// goroutine while handleResizePane writes them from a conn dispatch
			// goroutine.
			snapCols, snapRows := pane.Cols, pane.Rows
			// In the same span as Cols/Rows: the number must describe exactly
			// the size read beside it (see Pane.sizeSeq).
			snapSizeSeq := pane.colsSeq
			pane.PluginMu.Unlock()
			// NoteRev is atomic.Uint64 precisely so this read never waits on
			// noteMu — a note_set can hold that lock across disk I/O, and
			// stalling every pane's broadcast behind one slow note write
			// would be the queue-pressure hazard this repo already fixed
			// once for output broadcasts (see daemon-lifecycle.md).
			paneData.NoteRev = pane.NoteRev.Load()
			// Broadcast-only, runtime: the counter restarts with the daemon,
			// so a persisted one would mean nothing.
			if includeOverlays && snapSizeSeq > 0 {
				paneData.SizeSeq = snapSizeSeq
			}
			// Pending (deferred, not yet lazy-spawned) is an atomic, read the same
			// way list_panes does — never under spawnMu, which is held across the
			// whole lazy spawn: a spawn that announces itself from inside that
			// hold would wait here on its own caller (see Pane.Pending). The TUI
			// uses it to show the restore indicator on deferred panes and to
			// re-arm the indicator when the pane actually spawns (Pending→running
			// on tab switch). Broadcast-only: Pending is runtime state, never
			// persisted to disk (gated on includeOverlays, like overlay panes).
			if includeOverlays && pane.Pending.Load() {
				paneData.Pending = true
			}
			// Broadcast-only restore-checklist hints (runtime, never persisted):
			// the tracked session id and the ghost-buffer line count the TUI
			// shows in the per-pane restore checklist.
			if includeOverlays {
				if sessionID != "" {
					paneData.SessionID = sessionID
				}
				if historyLines > 0 {
					paneData.HistoryLines = historyLines
				}
				// Mouse-mode state is runtime-only (broadcast, never persisted):
				// it is re-derived from the live PTY stream on every spawn.
				if mouseTracking {
					paneData.MouseTracking = true
				}
				if mouseSGR {
					paneData.MouseSGR = true
				}
				if bracketedPaste {
					paneData.BracketedPaste = true
				}
				// Why the pane has no process, runtime-only: a fresh daemon
				// re-stats and re-derives it, and persisting it would
				// resurrect a complaint about a worktree the user has since
				// restored. Broadcast rather than logged because a relocation
				// nobody sees is the failure mode this replaces.
				if spawnErr != "" {
					paneData.SpawnError = spawnErr
				}
				// The branch a checkout is running for, runtime-only for the
				// same reason and one more: a snapshot landing inside the
				// checkout window would restore a pane waiting on an add no
				// daemon is running, and nothing would ever settle it.
				// Broadcast because without it the placeholder renders as an
				// ordinary blank terminal — which is what it looked like for the
				// whole of a monorepo-sized checkout.
				if preparingWorktree != "" {
					paneData.PreparingWorktree = preparingWorktree
				}
				// The plugin fix the pane is running, runtime-only like the
				// two above: a restored pane runs its normal command, so a
				// persisted label would describe a child that is not there.
				if fixLabel != "" {
					paneData.FixLabel = fixLabel
				}
				// Whether the child has exited with nothing in its place,
				// runtime-only: a client that sees a fix end needs to know
				// whether a restart is coming (boot indicator) or the fix's
				// output is the pane's last word.
				if exited {
					paneData.Exited = true
				}
				// The current child's generation, runtime-only: it lets a
				// client decide whether the child's first output is still to
				// come (show the boot indicator) or has already landed.
				paneData.RunGen = runGen
				// Model/context usage of the last completed AI turn is
				// runtime-only (broadcast, never persisted): a stale token
				// count from a previous daemon run would be wrong until the
				// next turn refreshes it.
				if lastModel != "" {
					paneData.Model = lastModel
					tokens := lastContextTokens
					paneData.ContextTokens = &tokens
				}
				// Git state is runtime-only for the same reason: a branch name
				// from a previous daemon run describes a checkout nobody has
				// re-probed. lookup() never probes, so this cannot slow a
				// broadcast down whatever the filesystem is doing.
				// One lock hold for the branch AND its pull request, so a
				// branch change cannot land between the two reads and pair
				// branch B with A's PR in one frame.
				if info, ok, stale, pr, prKnown, prStale := d.gitCache.lookupBoth(cwd); ok {
					if info.Branch != "" {
						paneData.GitBranch = info.Branch
					}
					if info.Detached {
						paneData.GitDetached = true
					}
					if info.LinkedWorktree {
						paneData.GitWorktree = true
						// Conditional like git_branch: an absent key decodes
						// to the zero value on the client, where the copy is
						// unconditional and therefore clears it.
						if info.WorktreeName != "" {
							paneData.GitWorktreeName = info.WorktreeName
						}
					}
					if info.HasUpstream {
						// Sent even at zero: "0 ahead, 0 behind" means in sync,
						// which is a different statement from having no
						// upstream to compare against.
						paneData.GitUpstream = true
						ahead, behind := info.Ahead, info.Behind
						paneData.GitAhead = &ahead
						paneData.GitBehind = &behind
					}
					if stale {
						paneData.GitStale = true
					}
					// Set only for a folder that is not a checkout but holds
					// some (gitinfo.Combine); an older client ignores the key
					// and still gets the shared branch above.
					if info.ChildRepos > 0 {
						paneData.GitChildRepos = info.ChildRepos
					}
					// The pull request rides beside the branch, and only
					// when one is KNOWN: an Unknown with nothing held sends
					// none of the three keys, so the row is exactly today's.
					if prKnown {
						paneData.PRNumber = pr.Number
						paneData.PRStatus = string(pr.Status)
						paneData.PRStale = prStale
					}
				}
			}
			paneData.CWD = cwd
			if typ != "" && typ != "terminal" {
				paneData.Type = typ
			}
			if pane.InstanceName != "" {
				paneData.InstanceName = pane.InstanceName
			}
			if len(pane.InstanceArgs) > 0 {
				paneData.InstanceArgs = pane.InstanceArgs
			}
			// Persist last known size so respawnPanes can recreate the
			// ConPTY at the right dimensions instead of the 80x24 default
			// (children that boot before the first resize event would
			// otherwise render an 80-column UI — see resizeKick).
			if snapCols > 0 && snapRows > 0 {
				paneData.Cols = snapCols
				paneData.Rows = snapRows
			}
			if isOverlay {
				paneData.Overlay = true
			}
			paneList = append(paneList, paneData)
		}
	}

	projectList := make([]ipc.ProjectState, 0, len(projects))
	for _, p := range projects {
		projectList = append(projectList, ipc.ProjectState{
			ID:      p.ID,
			Name:    p.Name,
			RootDir: p.RootDir,
			// Passed through unchanged: a nil list stays JSON null, as today.
			TabIDs:    p.TabIDs,
			ActiveTab: p.ActiveTab,
			// Reaches the client AND the disk snapshot from here, because this
			// struct is both. The client needs it to decide whether naming a
			// project adopts this one; the snapshot needs it so a restart does
			// not turn an un-adopted default into a real project.
			Bootstrap: p.Bootstrap,
			Group:     p.Group,
		})
	}

	return ipc.WorkspaceState{
		ActiveTab:     activeTab,
		Tabs:          tabList,
		Panes:         paneList,
		Projects:      projectList,
		ActiveProject: activeProject,
	}
}

// workspaceStateFromView is the one builder buildWorkspaceState and
// snapshot() share: workspaceStateFromSnapshot plus the group and recent
// lists, all from the SAME SnapshotView — see its doc comment for the torn
// frame a second read produced.
func (d *Daemon) workspaceStateFromView(v sessionView, includeOverlays bool) ipc.WorkspaceState {
	state := d.workspaceStateFromSnapshot(v.activeTab, v.tabs, v.panesByTab, v.projects, v.activeProject, includeOverlays)
	state.Groups = v.groups
	state.RecentCWDs = v.recent
	return state
}

// transcriptExistsFn probes an ABSOLUTE transcript path recorded by the hook.
// It reports (exists, answered): an unanswered probe is NOT evidence of absence,
// which is the distinction the caller's classification turns on.
//
// There is deliberately no CWD-derived probe any more. Deriving a transcript's
// project directory from the pane's CWD was the root cause of the bug this file
// now guards against — Claude keys that directory off the SESSION's working
// directory, so a session that moved into a git worktree is not under the pane's
// spawn CWD and the probe reported a live session as absent.
//
// Package var so tests never reach the real filesystem.
var transcriptExistsFn = statExistsWithinBudget

// readHookSessionFn reads the hook-recorded session record for a pane.
// Defaults to the real claudehook.ReadPersistedSession; tests override it so
// resolveSpawnArgs matrix tests never touch $QUIL_HOME/sessions/.
var readHookSessionFn = func(paneID string) (claudehook.SessionRecord, error) {
	return claudehook.ReadPersistedSession(config.QuilDir(), paneID)
}

// quildExeFn resolves the path to the running quild binary, which the claude
// and codex hook commands invoke via their `claude-hook` / `codex-hook`
// subcommands. Defaults to os.Executable; tests override it to simulate the
// unresolvable-executable branch without depending on the test binary's real
// path. Named for the binary rather than for either plugin, because a stub
// installed "for the claude tests" gates the codex hook just the same.
var quildExeFn = os.Executable

// readOpencodeSessionIDFn mirrors readHookSessionIDFn for the opencode pane
// type. Tests override it so the spawn-args matrix never touches the real
// $QUIL_HOME/sessions/ directory.
var readOpencodeSessionIDFn = func(paneID string) (string, error) {
	id, _, err := opencodehook.ReadPersistedSessionID(config.QuilDir(), paneID)
	return id, err
}

// removeCodexSessionFn / removeOpencodeSessionFn retire a pane's hook record.
// Package vars for the same reason the readers are: tests must not touch
// $QUIL_HOME/sessions/, and here the call DELETES.
var removeCodexSessionFn = func(paneID string) error {
	return codexhook.RemovePersistedSession(config.QuilDir(), paneID)
}

var removeOpencodeSessionFn = func(paneID string) error {
	return opencodehook.RemovePersistedSession(config.QuilDir(), paneID)
}

// retireSessionRecord deletes the hook record for a session_scrape plugin's
// pane, dispatching by plugin name the way resumeTemplateFor does.
//
// An unrecognised plugin is a no-op rather than an error: a third-party TOML may
// declare strategy = "session_scrape" with no hook package behind it, and there
// is nothing of ours to delete for it. Its resume template is whatever its own
// ResumeArgs say, which no record of ours feeds.
func retireSessionRecord(p *plugin.PanePlugin, paneID string) error {
	switch p.Name {
	case plugin.CodexPluginName:
		return removeCodexSessionFn(paneID)
	case "opencode":
		return removeOpencodeSessionFn(paneID)
	default:
		return nil
	}
}

// readCodexSessionFn mirrors readOpencodeSessionIDFn for the codex pane type.
// Tests override it so the spawn-args matrix never touches $QUIL_HOME/sessions/.
var readCodexSessionFn = func(paneID string) (codexhook.SessionRecord, error) {
	return codexhook.ReadPersistedSession(config.QuilDir(), paneID)
}

// codexSpawnPrep returns the argv prefix and env vars to add to a fresh codex
// spawn so the hook registers. The prefix is ONE `-c hooks=…` override that
// carries every event registration and the trust hash codex requires for
// each (see internal/codexhook) — codex has no `--settings <file>`, and the
// session-flags layer is the only one Quil can write without touching
// ~/.codex. Returns nil slices when the hook is unavailable so the spawn
// proceeds without it, matching the claude path.
//
// resolvedCmd is the codex binary the pane will run. A `.cmd`/`.bat` shim (an
// npm install on Windows) re-parses the command line through cmd.exe with
// different quoting rules, and the override value carries quotes — the same
// bug class the inline Claude --settings JSON hit, with no file form to fall
// back to. So a shim disables the hook rather than risk a split argument.
// hookGOOS is the OS the CHILD runs on, which is the daemon's own only for a
// host pane. It reaches THREE independent decisions here, and switching fewer
// than all of them leaves codex prompting for trust on every pane: the hook
// command's shell spelling, the session-flags path that is half the trust key,
// and the shim check.
func codexSpawnPrep(hp hookPaths, paneID, hookMode, resolvedCmd, hookGOOS string) (prefix, env []string) {
	// The shim hazard is a Windows cmd.exe re-parse. A linux container cannot
	// produce one, and asking about a host path there would answer about the
	// wrong machine.
	if hookGOOS == "windows" && codexhook.IsShim(resolvedCmd) {
		log.Printf("warning: pane %s: codex resolves to a cmd.exe shim (%s); the inline hook override cannot survive its re-parse — codex hooks disabled (notifications, work state, input history, session resume). Install the native codex binary or set [command] path in codex.toml", paneID, resolvedCmd)
		return nil, nil
	}
	exePath, err := hp.exe()
	if err != nil {
		log.Printf("warning: pane %s: cannot resolve quild executable: %v — codex hooks disabled (notifications, work state, input history, session resume)", paneID, err)
		return nil, nil
	}
	// The hook command names QUIL_HOOK_EXE rather than the path, so the path
	// travels in the pane env (see codexhook.HookCommand for why a path in the
	// command cannot be spelled safely for every codex version on Windows).
	exeEnv, err := codexhook.HookExeEnv(exePath)
	if err != nil {
		log.Printf("warning: pane %s: %v — codex hooks disabled", paneID, err)
		return nil, nil
	}
	prefix, err = codexhook.ConfigOverrideArgs(codexhook.HookCommandFor(hookGOOS), hookGOOS)
	if err != nil {
		log.Printf("warning: pane %s: build codex hook override: %v — codex hooks disabled", paneID, err)
		return nil, nil
	}
	mode := hookMode
	if mode == "" {
		mode = "default"
	}
	// QUIL_HOOK_HOME rather than QUIL_HOME, for the reason claudeHookSpawnPrep
	// documents: children inherit the pane env, and an inherited QUIL_HOME
	// retargeted dev builds at production.
	env = []string{
		"QUIL_PANE_ID=" + paneID,
		"QUIL_HOOK_MODE=" + mode,
		"QUIL_HOOK_HOME=" + hp.RefDir,
		exeEnv,
	}
	return prefix, env
}

// opencodeHookScriptStatFn mirrors claudeHookScriptStatFn for the opencode
// JS plugin. Defaults to os.Stat; tests override to simulate the
// "EnsureScripts failed at startup" branch.
var opencodeHookScriptStatFn = func(path string) error {
	_, err := os.Stat(path)
	return err
}

// opencodeSpawnPrep returns the env vars to add to a fresh opencode spawn so
// the bundled session-id-tracker plugin loads via OPENCODE_CONFIG_CONTENT.
// Returns nil when the plugin script is missing on disk so the spawn proceeds
// without session tracking — matching the pre-feature behaviour rather than
// failing the whole spawn.
//
// quilDir is absolutized before being embedded so the resulting JSON plugin
// path is unambiguous in the child opencode process — which resolves plugin
// entries against its own CWD, not the daemon's. With `prompts_cwd = true`
// the child CWD is user-chosen and may differ from where the daemon was
// launched, so a relative quilDir would silently break tracking.
func opencodeSpawnPrep(hp hookPaths, paneID, hookMode string) []string {
	absQuilDir, err := filepath.Abs(hp.HostDir)
	if err != nil {
		log.Printf("warning: pane %s: absolutize quilDir %q: %v — session-id rotation tracking disabled", paneID, hp.HostDir, err)
		return nil
	}
	scriptPath := opencodehook.ScriptPath(absQuilDir)
	// A sandbox pane's tree does not carry the script — EnsureScripts writes
	// it once into $QUIL_HOME — so it is copied in here. The config content
	// below embeds an ABSOLUTE path and opencode refuses a relative one, so
	// a host path there would name a file the container cannot open and
	// session tracking would fail with nothing on screen.
	if hp.RefDir != hp.HostDir {
		if err := copyOpencodeScript(absQuilDir, hp.HostDir); err != nil {
			log.Printf("warning: pane %s: stage opencode plugin script: %v — session-id rotation tracking disabled", paneID, err)
			return nil
		}
	}
	if err := opencodeHookScriptStatFn(scriptPath); err != nil {
		log.Printf("warning: pane %s: opencode plugin script unavailable (%s): %v — session-id rotation tracking disabled", paneID, scriptPath, err)
		return nil
	}
	cfg, err := opencodehook.BuildConfigContent(hp.ref(scriptPath))
	if err != nil {
		log.Printf("warning: pane %s: build opencode config content: %v — session-id rotation tracking disabled", paneID, err)
		return nil
	}
	mode := hookMode
	if mode == "" {
		mode = "default"
	}
	return []string{
		"QUIL_PANE_ID=" + paneID,
		"QUIL_HOOK_HOME=" + hp.RefDir,
		"QUIL_HOOK_MODE=" + mode,
		"OPENCODE_CONFIG_CONTENT=" + cfg,
	}
}

// claudeHookSpawnPrep returns the --settings prefix args and env vars to add
// to a fresh claude-code spawn for hook registration. The hook command invokes
// the running quild binary's native `claude-hook` subcommand. Returns nil
// slices when the hook is unavailable (executable path unresolvable or settings
// JSON build fails) so the spawn proceeds without the hook — matching the
// pre-feature behaviour rather than failing the whole spawn.
//
// The settings go to a per-pane FILE passed as `--settings <path>`, never an
// inline JSON string: on Windows the claude binary is an npm .cmd shim that
// cmd.exe re-parses, and the quotes inside an inline JSON are re-split at the
// wrong boundaries by that second parser. A path has no shell metacharacters.
//
// Logs a warning when userArgs already contain --settings. Which value wins is
// UNVERIFIED — Quil prepends its own, so depending on Claude's precedence
// either the user loses their settings or Quil loses rotation tracking. See §7
// of docs/superpowers/specs/2026-08-19-claude-session-seam-design.md.
//
// execForm registers the hook in exec form (no shell parses it) instead of
// the shell form. The caller decides it from the claude binary's version
// (claudeHookForms): without Git for Windows Claude runs a shell-form hook
// through PowerShell, which cannot run `"<quild>" claude-hook` (issue #296).
func claudeHookSpawnPrep(hp hookPaths, paneID, hookMode string, userArgs []string, execForm bool) (prefix, env []string) {
	exePath, err := hp.exe()
	if err != nil {
		log.Printf("warning: pane %s: cannot resolve quild executable: %v — claude hooks disabled (notifications, work state, input history, session-id rotation)", paneID, err)
		return nil, nil
	}
	hook, form := claudehook.ShellHook(exePath), "shell"
	if execForm {
		hook, form = claudehook.ExecHook(exePath), "exec"
	}
	js, err := claudehook.BuildSettingsJSON(hook)
	if err != nil {
		log.Printf("warning: pane %s: build claude settings JSON: %v — claude hooks disabled (notifications, work state, input history, session-id rotation)", paneID, err)
		return nil, nil
	}
	settingsPath, err := claudehook.WriteSettingsFile(hp.HostDir, paneID, js)
	if err != nil {
		log.Printf("warning: pane %s: write hook settings file: %v — claude hooks disabled (notifications, work state, input history, session-id rotation)", paneID, err)
		return nil, nil
	}
	// The file is WRITTEN on the host and NAMED for whoever will read it. For
	// a sandbox pane those differ: claude loads it from inside the container,
	// where the host path does not exist.
	settingsPath = hp.ref(settingsPath)
	contested := false
	for _, a := range userArgs {
		if a == "--settings" {
			contested = true
			break
		}
	}
	mode := hookMode
	if mode == "" {
		mode = "default"
	}
	// QUIL_HOOK_HOME is passed explicitly so the hook subprocess writes to the
	// correct data dir; renamed from QUIL_HOME because children inherit the
	// pane env and an inherited QUIL_HOME retargeted dev builds at production.
	// Consumers fall back to QUIL_HOME for one release.
	env = []string{
		"QUIL_PANE_ID=" + paneID,
		"QUIL_HOOK_MODE=" + mode,
		"QUIL_HOOK_HOME=" + hp.RefDir,
	}
	// WriteSettingsFile answers ("", nil) when there was nothing to write, and
	// its contract is that the caller then SKIPS the flag rather than passing
	// an empty one — `claude --settings ""` is not the same as no --settings.
	// Unreachable today (BuildSettingsJSON never returns "" without an error),
	// but the env vars are still wanted, so this returns them with no prefix
	// rather than honouring the contract by dropping the hook entirely.
	if settingsPath == "" {
		return nil, env
	}
	// An OUTCOME is logged either way, not only on failure. The three refusals
	// above each log "claude hooks disabled"; a registration that worked logged
	// nothing, so `grep -i hook quild.log` read identically whether the hook was
	// live or had never been registered at all — which is how #221 spent a day
	// on a directory that was never the problem.
	//
	// "registered" is claimed only when nothing contests it. Quil prepends its
	// own --settings, so when the plugin's args already carry one, which file
	// claude honours is UNVERIFIED (see the doc comment): the hook may never
	// become active. Claiming registration there would reintroduce exactly the
	// ambiguity this line exists to remove — a positive confirmation for a hook
	// that is not running. So that case reports what is actually established,
	// which is that the settings file was written and the flag was passed.
	if contested {
		log.Printf("warning: pane %s: claude hook settings written to %s (mode=%s, form=%s), but claude-code args already carry their own --settings; which one claude honours is unverified, so the hook may not be active", paneID, settingsPath, mode, form)
	} else {
		log.Printf("pane %s: claude hooks registered (settings=%s, mode=%s, form=%s)", paneID, settingsPath, mode, form)
	}
	return []string{"--settings", settingsPath}, env
}

// resumeTemplateFor returns the resume-arg template resolveSpawnArgs should
// expand on the restore branch. Dispatches by plugin name to plugin-specific
// promotion logic; default falls back to the plugin's configured ResumeArgs.
func resumeTemplateFor(p *plugin.PanePlugin, pane *Pane, claim sessionClaimFn) []string {
	switch {
	// Codex first, and on the NAME ALONE: the claude arm below is
	// capability-based, and a codex TOML may legally set sessions = "claude".
	// Gating this arm on the strategy too would let a TOML that also says
	// strategy = "preassign_id" fall through to the claude arm, which emits
	// `--resume <uuid>` — a flag codex does not have — or mints a fresh uuid
	// over the real codex session. codexResumeTemplate already falls back to
	// the plugin's own ResumeArgs when nothing was recorded, so it is sane on
	// every strategy.
	case p.Name == plugin.CodexPluginName:
		return codexResumeTemplate(p, pane)
	case p.UsesClaudeSessions() && p.Persistence.Strategy == "preassign_id":
		return claudeResumeTemplate(p, pane, claim)
	case p.Name == "opencode" && p.Persistence.Strategy == "session_scrape":
		return opencodeResumeTemplate(p, pane)
	default:
		return p.Persistence.ResumeArgs
	}
}

// sessionClaimFn atomically selects and CLAIMS the first candidate no other
// pane already holds, recording it on the pane.
//
// Selection and the write that records it MUST be one step. Two panes restoring
// concurrently (a tab switch and an MCP op arrive on different dispatch
// goroutines) would otherwise both observe the same session free and both spawn
// `claude --resume` on it — the duplicate-resume this guard exists to prevent,
// and reachable precisely because a pane that has not spawned yet has no PTY and
// so is invisible to a running-only test. Returns the first blocking holder when
// every candidate is taken.
//
// Threaded in as a parameter rather than read off the Daemon so the arg-merging
// matrix stays a table test; production passes (*Daemon).claimResumeSession.
type sessionClaimFn func(pane *Pane, cands []resumeCandidate) (chosen resumeCandidate, holder string, ok bool)

// candidateState is what we know about a candidate's transcript.
//
// The three-way split matters because "we could not find it" and "it is not
// there" are different facts, and conflating them is what produced the original
// bug: a session that had merely moved was treated as gone.
type candidateState int

const (
	candidateUnknown candidateState = iota // no evidence either way
	candidateLocated                       // the recorded path names this id and the file is there
	candidateMissing                       // the recorded path names this id and the file is NOT there
)

// resumeCandidate is one session a restored pane could attach to.
type resumeCandidate struct {
	id         string
	source     string
	transcript string
	state      candidateState
}

// claudeResumeTemplate decides which session a restored claude-code pane
// attaches to.
//
// The rule that matters: --continue is NOT a neutral fallback. It is Claude's
// most-recent-session-in-CWD lookup, so a pane whose own session we merely
// failed to LOCATE gets attached to a sibling pane's conversation — and on
// restore the sibling that respawned a second earlier is exactly the one it
// finds. Three panes appending into one transcript is a real incident this
// produced (2026-08-01).
//
// So a recorded id is resumed on its own authority. Candidates are ordered by
// SOURCE, not by whether we managed to find their transcript: locating a
// session is evidence it exists, but failing to locate one is not evidence it
// does not, and ranking a located low-authority id above an unlocated
// high-authority one reinstates the same silent swap in a narrower case. Only a
// candidate we can positively prove absent is skipped.
func claudeResumeTemplate(p *plugin.PanePlugin, pane *Pane, claim sessionClaimFn) []string {
	cands, sawRecorded := claudeResumeCandidates(pane)
	usable := usableResumeCandidates(cands)

	if len(usable) == 0 {
		if sawRecorded {
			// This pane HAS a session; we just cannot safely name one (every
			// candidate was proven gone, or was rejected as malformed). Falling
			// back to ResumeArgs here would be the --continue hijack.
			return freshClaudeSession(p, pane, "no usable recorded session")
		}
		// Genuinely no recorded session: nothing to preserve, so the plugin's
		// configured fallback stands. This is the one case --continue still owns.
		return p.Persistence.ResumeArgs
	}

	chosen, holder, ok := claim(pane, usable)
	if !ok {
		return freshClaudeSession(p, pane, "every candidate session is held by another pane (first: "+holder+")")
	}
	log.Printf("restore pane %s: resuming session %q (source=%s, located=%t)",
		pane.ID, chosen.id, chosen.source, chosen.state == candidateLocated)
	return []string{"--resume", "{session_id}"}
}

// locatedOwnSession names the session a restarting pane must --resume: its
// most authoritative candidate (the hook record, else workspace state — the
// order claudeResumeCandidates fixes), provided THAT candidate's transcript is
// on disk and no other pane holds it. rec is the hook record spawnPane already
// read, so both decisions see one snapshot of it. The claim records the
// choice on the pane exactly as restore does, so session_id and
// transcript_path stay a coherent pair.
//
// Only the top candidate is considered, never the first located one further
// down the list: ranking a located low-authority id above an unlocated
// high-authority one is the silent swap claudeResumeTemplate's comment rules
// out, and here it has a concrete shape — after /clear the hook names the new
// session, whose transcript does not exist until the first exchange, while
// workspace state still names the cleared one, whose transcript does.
// Promoting the latter reopens the conversation the user just cleared.
//
// Stricter than claudeResumeTemplate on purpose: that path resumes an
// UNLOCATED id too, because failing to find a transcript is not proof it is
// gone. Here the alternative is not --continue but --session-id with the same
// id, which is correct for a session that was never persisted and fatal for
// one that was — so only positive evidence promotes. Reports false otherwise,
// and the fresh-start args stand.
func (d *Daemon) locatedOwnSession(pane *Pane, rec claudehook.SessionRecord, recErr error) (string, bool) {
	cands, _ := claudeResumeCandidatesFrom(pane, rec, recErr)
	if len(cands) == 0 || cands[0].state != candidateLocated {
		return "", false
	}
	chosen, holder, ok := d.claimResumeSession(pane, cands[:1])
	if !ok {
		// Falling through to --session-id will have claude refuse it, which is
		// the truthful outcome: the conversation is open in another pane.
		log.Printf("spawn pane %s: not resuming %q — held by pane %s", pane.ID, cands[0].id, holder)
		return "", false
	}
	log.Printf("spawn pane %s: resuming its own session %q (source=%s)", pane.ID, chosen.id, chosen.source)
	return chosen.id, true
}

// freshClaudeSession gives the pane a brand-new session identity and returns the
// plugin's fresh-start args.
//
// Minting the id here is what "we will not resume" has to MEAN. Leaving the old
// value in PluginState would leave the pane advertising a session it is not in,
// so the occupancy map would report it as the holder — and a later Alt+R, which
// spawns with restoring=false, would hand that id straight to --session-id and
// adopt another pane's conversation for real.
func freshClaudeSession(p *plugin.PanePlugin, pane *Pane, why string) []string {
	id := uuid.New().String()
	pane.PluginMu.Lock()
	if pane.PluginState == nil {
		pane.PluginState = make(map[string]string)
	}
	pane.PluginState["session_id"] = id
	delete(pane.PluginState, "transcript_path")
	pane.PluginMu.Unlock()
	log.Printf("restore pane %s: starting a fresh session — %s", pane.ID, why)
	return p.Persistence.StartArgs
}

// claudeResumeCandidates lists the sessions a pane could resume, most
// authoritative first:
//
//  1. the hook record — the only source that tracks /clear, /resume and
//     compaction rotations, and the one that carries the transcript's real path;
//  2. PluginState["session_id"] from workspace.json — refreshed at shutdown, so
//     it lags a rotation;
//  3. PluginState["resume_session_id"] — the session the user picked at pane
//     creation, covering a restart before the first SessionStart hook fired.
//
// sawRecorded reports whether the pane named ANY session, including ones
// rejected as malformed. The caller needs that apart from the candidate count:
// "no session" and "a session we refuse to name" must not both fall through to
// --continue.
//
// Every pane field is captured under PluginMu and every probe runs after it is
// released: holding a pane mutex across a syscall is the shape of the daemon
// wedges this package documents at length.
func claudeResumeCandidates(pane *Pane) (cands []resumeCandidate, sawRecorded bool) {
	rec, err := readHookSessionFn(pane.ID)
	return claudeResumeCandidatesFrom(pane, rec, err)
}

// claudeResumeCandidatesFrom is claudeResumeCandidates for a caller that has
// already read the hook record (spawnPane reads it for the stale-pick
// retirement) and must not read the file a second time — a rotation landing
// between two reads would have the two decisions describe different sessions.
func claudeResumeCandidatesFrom(pane *Pane, rec claudehook.SessionRecord, err error) (cands []resumeCandidate, sawRecorded bool) {
	if err != nil {
		// A missing file is the ordinary case (no hook has fired yet). Anything
		// else means the authoritative source was silently discarded on the one
		// code path that exists to be trustworthy — say so.
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("restore pane %s: reading the hook session record failed: %v", pane.ID, err)
		}
		rec = claudehook.SessionRecord{}
	}

	pane.PluginMu.Lock()
	stateID := pane.PluginState["session_id"]
	statePath := pane.PluginState["transcript_path"]
	resumeID := pane.PluginState["resume_session_id"]
	pane.PluginMu.Unlock()

	add := func(id, source, transcript string) {
		if id == "" {
			return
		}
		sawRecorded = true
		// EVERY id is shape-checked, not just the unlocated ones. The id becomes
		// an argv token, and a recorded transcript path cannot stand in for that
		// check the way an on-disk <id>.jsonl filename does — the path is an
		// independent string, so any existing file would otherwise vouch for any
		// id. Logged by length, never by value, so a hostile string cannot forge
		// a log line (the daemon log is rendered by the F1 viewer, which does not
		// pass through a VT emulator).
		if !resumeSessionIDRe.MatchString(id) {
			log.Printf("restore pane %s: ignoring %s session id of length %d — not a canonical uuid",
				pane.ID, source, len(id))
			return
		}
		for _, c := range cands {
			if c.id == id {
				return // same session reached by two routes
			}
		}
		// A sandbox pane's hook recorded a CONTAINER path, and the probe
		// below stats on the host. Left alone, every candidate answers
		// "missing", nothing is located, and the pane spawns with
		// --session-id against an id whose transcript exists — exit 129,
		// the very failure locatedOwnSession exists to prevent.
		transcript = hostTranscriptPath(pane, transcript)
		cands = append(cands, resumeCandidate{
			id: id, source: source, transcript: transcript, state: transcriptState(id, transcript),
		})
	}
	add(rec.ID, "hook", rec.TranscriptPath)
	// The workspace pair is written as one unit, so its path speaks only for its
	// own id. Both sources are consulted because either can be the survivor: the
	// hook file dies with a wiped $QUIL_HOME/sessions, the workspace copy with a
	// daemon killed before its shutdown refresh.
	add(stateID, "workspace", statePath)
	add(resumeID, "user-chosen", "")
	return cands, sawRecorded
}

// transcriptState classifies the evidence we hold for one candidate.
//
// A recorded path may only speak for the id it NAMES. Claude files a transcript
// as <session-id>.jsonl, so the filename is the binding; without that check an
// unrelated existing file would mark any id as located, and the id goes into
// argv. An unanswered probe is "no evidence", never "absent" — a stat that times
// out on a dead mount must not be read as proof a session was deleted.
func transcriptState(id, transcript string) candidateState {
	if transcript == "" || filepath.Base(transcript) != id+".jsonl" {
		return candidateUnknown
	}
	exists, answered := transcriptExistsFn(transcript)
	switch {
	case !answered:
		return candidateUnknown
	case exists:
		return candidateLocated
	default:
		return candidateMissing
	}
}

// usableResumeCandidates drops the candidates we can prove are gone, preserving
// SOURCE order for the rest. Order is never rearranged by whether a transcript
// was located — see claudeResumeTemplate for why that would reinstate the bug.
func usableResumeCandidates(cands []resumeCandidate) []resumeCandidate {
	usable := make([]resumeCandidate, 0, len(cands))
	for _, c := range cands {
		if c.state != candidateMissing {
			usable = append(usable, c)
		}
	}
	return usable
}

// opencodeResumeTemplate decides between --session <id> (resume exact
// conversation) and the configured fallback (--continue) for an opencode
// pane.
//
// Unlike the claude-code path we do not probe whether the session id still
// exists in opencode's SQLite DB before passing it: a stale id surfaces a
// clear, actionable error from opencode itself, while a probe would tie us
// to opencode's schema. If that proves too noisy in practice we can add a
// SQLite probe later (file: ~/.local/share/opencode/opencode.db).
//
// Shape-validates the recorded id via opencodehook.IsValidSessionID (mirror
// of the JS plugin's SESSION_ID_RE) before promoting — guards against a
// corrupted file, partial write surviving rename, or manual edit injecting
// arbitrary text into the spawn argv.
func opencodeResumeTemplate(p *plugin.PanePlugin, pane *Pane) []string {
	hookID, err := readOpencodeSessionIDFn(pane.ID)
	if err != nil || hookID == "" {
		return p.Persistence.ResumeArgs
	}
	if !opencodehook.IsValidSessionID(hookID) {
		log.Printf("warning: pane %s: recorded opencode session id failed shape validation (%q); falling back to %v", pane.ID, hookID, p.Persistence.ResumeArgs)
		return p.Persistence.ResumeArgs
	}
	pane.PluginMu.Lock()
	if pane.PluginState == nil {
		pane.PluginState = make(map[string]string)
	}
	pane.PluginState["session_id"] = hookID
	pane.PluginMu.Unlock()
	return []string{"--session", "{session_id}"}
}

// codexResumeTemplate decides how a restored codex pane respawns: the hook's
// recorded id becomes `resume <id>`; anything else falls back to the plugin's
// ResumeArgs, which the shipped TOML leaves empty so the pane starts FRESH.
// `resume --last` is never emitted — it is codex's most-recent-session-in-CWD
// lookup, and on restore that is the sibling that respawned a second earlier,
// the same trap `claude --continue` is.
//
// The id is shape-checked (canonical UUID) before it becomes argv, and logged
// by length only: the value comes from a file a pane's own child wrote. The id
// and the rollout path are stored as one unit, as the claude path does.
func codexResumeTemplate(p *plugin.PanePlugin, pane *Pane) []string {
	rec, err := readCodexSessionFn(pane.ID)
	if err != nil || rec.ID == "" {
		return p.Persistence.ResumeArgs
	}
	if !codexhook.IsValidSessionID(rec.ID) {
		log.Printf("warning: pane %s: recorded codex session id failed shape validation (len=%d); starting fresh", pane.ID, len(rec.ID))
		return p.Persistence.ResumeArgs
	}
	pane.PluginMu.Lock()
	if pane.PluginState == nil {
		pane.PluginState = make(map[string]string)
	}
	pane.PluginState["session_id"] = rec.ID
	if rec.TranscriptPath != "" {
		pane.PluginState["transcript_path"] = rec.TranscriptPath
	} else {
		delete(pane.PluginState, "transcript_path")
	}
	pane.PluginMu.Unlock()
	return []string{"resume", "{session_id}"}
}

// templateHasPlaceholder reports whether any entry contains a `{key}` token
// that ExpandResumeArgs would need to substitute. Used by resolveSpawnArgs
// to decide whether a static template can pass through without PluginState
// (covers the session_scrape fallback for opencode panes that never received
// a session event before the daemon restart).
func templateHasPlaceholder(template []string) bool {
	for _, a := range template {
		if strings.Contains(a, "{") && strings.Contains(a, "}") {
			return true
		}
	}
	return false
}

// appendResumeTemplate expands one resume template against the pane's plugin
// state and appends it to args.
//
// Static templates (no {placeholder}) pass through directly, so a
// session_scrape pane that never received a hook event still gets its
// configured fallback. Templates with placeholders require PluginState, and an
// unresolved one appends NOTHING rather than a literal "{session_id}" —
// ExpandResumeArgs returns nil when state is missing or any placeholder is
// unresolved, and passing the raw token to argv would have the agent look for a
// session by that name.
//
// Extracted so the restore branch and the restart branch cannot drift: the two
// differ in WHEN they resume, never in how a template becomes argv, and the
// restart branch was added by making that sameness structural rather than
// copying twenty lines.
func appendResumeTemplate(args, template []string, pane *Pane) []string {
	if len(template) == 0 {
		return args
	}
	if !templateHasPlaceholder(template) {
		return append(args, template...)
	}
	if len(pane.PluginState) == 0 {
		return args
	}
	if resumeArgs := plugin.ExpandResumeArgs(template, pane.PluginState); resumeArgs != nil {
		return append(args, resumeArgs...)
	}
	return args
}

// resolveSpawnArgs computes the argv (excluding cmd) that spawnPane should use
// for the given pane and plugin, applying base args, the InstanceArgs override,
// preassign_id start args, and the restore-branch resume-args append. It is a
// pure function — no external state, no PTY, no UUID generation — so the
// arg-merging matrix can be table-tested. Callers (i.e. spawnPane) are
// responsible for populating pane.PluginState["session_id"] before invoking
// this function on the fresh-start preassign_id path.
// resumeID is the pane's PluginState["resume_session_id"], captured by the
// caller UNDER PluginMu rather than read from the map here. Every other access
// to PluginState in this file is lock-guarded, and a concurrent map read and
// write in Go is a fatal runtime throw that would take the daemon and every
// pane's PTY down with it — the plugin scraper and refreshPluginStateFromHooks
// are both live writers to this same map. Passing the value in also keeps this
// function honestly pure for the arg-merging table tests.
// claim selects and records the session the restore branch will resume, refusing
// one another pane already holds. It is never nil: callers with no occupancy
// information pass claimAny, so a forgotten wiring fails in a test rather than
// silently dropping the guard in production.
// ownsRecord reports whether a hook record under this pane's id can only have
// been written by this pane — `ptyGen > 0 || !freshID`, captured by the caller
// under PluginMu. It is what separates a RESTART (and a restored pane retrying
// its first spawn) from a CREATE, all of which arrive with restoring=false, and
// the session_scrape branch below is gated on it.
func resolveSpawnArgs(p *plugin.PanePlugin, pane *Pane, restoring, ownsRecord bool, resumeID string, claim sessionClaimFn) []string {
	args := append([]string{}, p.Command.Args...)

	// Instance-specific args override base args.
	if len(pane.InstanceArgs) > 0 {
		args = append([]string{}, pane.InstanceArgs...)
	}

	// Fresh start under preassign_id: append the plugin's StartArgs (after
	// {placeholder} expansion from PluginState).
	//
	// Unless the pane was created to resume an existing session, in which case
	// --resume REPLACES the start args rather than joining them: claude's
	// `--session-id <new>` (mint this id) and `--resume <existing>` (attach to
	// that id) are contradictory, and passing both is not a valid invocation.
	// The branch runs after the InstanceArgs override above, so runtime toggles
	// (--dangerously-skip-permissions, --enable-auto-mode, --chrome) still
	// compose with the resume exactly as they do with a fresh session.
	// The same contradiction reached from the other side: the pane's OWN args
	// already name a session. A hand-started `claude --resume <id>` converts
	// into InstanceArgs carrying that flag, and appending the plugin's
	// `--session-id {session_id}` on top produced an argv naming two different
	// sessions — which claude refuses outright:
	//
	//   Error: --session-id can only be used with --continue or --resume if
	//   --fork-session is also specified.
	//
	// Derived from the args rather than flagged on the pane, so it holds for
	// every route that can carry typed arguments — a template, an MCP
	// create_pane, a restart of any of them — not only for conversion.
	// Keyed by the BINARY the plugin runs, not by the plugin's name. The flag
	// map is keyed on what the user types — "claude" — while p.Name is
	// "claude-code", so passing the plugin name silently missed the map and
	// fell back to the union of every agent's flags. Harmless today, because
	// the union only over-detects, but it meant the per-agent split this map
	// exists for was not actually reached from here.
	agent := handStartBase(p.Command.Cmd)
	//
	// Checked on the EFFECTIVE args (the pane's own, else the plugin's), as the
	// sbx path does: a plugin whose own args carry `--continue` is the same
	// standing selector as a typed one.
	typedSession := instanceArgsNameSession(agent, args)

	if !restoring && p.Persistence.Strategy == "preassign_id" {
		// A typed selector is a starting point, not a standing instruction:
		// once the pane has a session of its own — a located one to resume,
		// or one its hook recorded (ownsRecord, narrowed by spawnPane for this
		// strategy) — it is stale. Kept, `--continue` wins in claude even
		// beside `--resume <own>`, and opens the newest session in the
		// directory: a sibling pane's (issue #288). Toggles typed beside it
		// stay. Not persisted, so an override of the plugin's own args stays
		// an override.
		if typedSession && (resumeID != "" || ownsRecord) {
			args = stripSessionArgs(agent, args)
			typedSession = false
		}
		if resumeID != "" {
			args = append(args, "--resume", resumeID)
		} else if typedSession {
			// Nothing to append: the user said which session this is.
		} else if len(p.Persistence.StartArgs) > 0 {
			startArgs := plugin.ExpandResumeArgs(p.Persistence.StartArgs, pane.PluginState)
			if startArgs != nil {
				args = append(args, startArgs...)
			}
		}
	}

	// RESTART under session_scrape (Alt+R, and the MCP restart_pane tool):
	// reattach to the session this pane's own hook recorded, exactly as the
	// preassign_id branch above reattaches claude.
	//
	// Restart reaches spawnPane with restoring=false, and only preassign_id was
	// handled there — so restarting a codex or opencode pane started a BRAND NEW
	// conversation and abandoned the running one, with no warning and nothing to
	// undo it. The record was on disk the whole time
	// ($QUIL_HOME/sessions/codex-<paneID>.id): the restore path reads it and the
	// restart path simply never asked. Observed 2026-09-11 — two codex panes
	// restarted a minute apart, both spawned with no `resume` argument while
	// their id files sat beside the panes that had just written them.
	//
	// Alt+R means "give this pane a working process", not "throw away my work".
	// It is what the error screen itself advertises, and what a user reaches for
	// when a child wedges — the moment a conversation is worth the MOST, not the
	// least.
	//
	// GATED ON ownsRecord, and the gate is the whole safety argument. EIGHT call
	// sites reach spawnPane with restoring=false: pane creation, the two replace
	// paths, the tab-bootstrap spawns, the sandbox sign-in respawn and the
	// restart. Ungated, a BRAND-NEW pane would read a hook record under its own
	// id — and pane ids are 32 bits, nothing ever deletes those files, so a
	// freshly minted id can collide with a destroyed pane's leftover and the new
	// pane would silently open a stranger's conversation. That is a worse bug
	// than the one being fixed, in the opposite direction.
	//
	// preassign_id guards the same hazard with `hadSession`
	// (PluginState["session_id"] != ""), which CANNOT be reused here:
	// refreshPluginStateFromHooks is the only writer of that field for a
	// session_scrape pane and it runs at SHUTDOWN, so a codex pane created and
	// conversed with in this daemon's lifetime still has it empty — the guard
	// would skip the resume in precisely the reported case.
	//
	// ownsRecord is `ptyGen > 0 || !freshID`, and BOTH halves are load-bearing.
	// ptyGen alone missed a restored pane whose lazy spawn was refused for a
	// missing worktree: it sits at ptyGen 0 holding a record that is entirely
	// its own, so Alt+R after the directory comes back both skipped the resume
	// AND retired the record — deleting the conversation rather than merely
	// failing to reopen it. freshID answers the other half: an id read off a
	// snapshot names the pane that wrote the record, an id minted here cannot.
	//
	// Ownership also has to be established rather than inferred from order,
	// which spawnPane does: a pane that owns nothing RETIRES any record under
	// its id at its fresh spawn (see retireSessionRecord's call site). Without
	// that, a fresh child dying before its SessionStart hook fires would leave
	// the next restart reading a record the pane never wrote, because the failed
	// spawn still moved ptyGen.
	//
	// The fallback is unchanged and still the safe one: a pane with no recorded
	// session expands to the plugin's own ResumeArgs, which codex.toml
	// deliberately leaves empty, so it starts fresh rather than guessing with
	// `resume --last`.
	if !restoring && ownsRecord && p.Persistence.Strategy == "session_scrape" {
		template := resumeTemplateFor(p, pane, claim)
		if !typedSession {
			args = appendResumeTemplate(args, template, pane)
		} else if templateHasPlaceholder(template) {
			// The pane typed a session (`opencode --continue`, `codex resume
			// <id>`) AND its own hook may have recorded one since. The record
			// is where the conversation actually went, exactly as on restore;
			// the typed selector is stale, and `--continue` would open the
			// newest session in the directory — a sibling pane's (issue #288).
			//
			// Swapped only when the template EXPANDED: a placeholder template
			// does not prove a session was recorded (a TOML may configure
			// `--session {session_id}` as its fallback), and stripping the only
			// selector for nothing would start the pane fresh. Static
			// fallbacks (codex `[]`, opencode `--continue`) never swap.
			stripped := stripSessionArgs(agent, args)
			if resumed := appendResumeTemplate(stripped, template, pane); len(resumed) > len(stripped) {
				args = resumed
			}
		}
		// Typed, and nothing recorded (the child died before its session hook
		// fired): the typed selector is still the best information there is.
	}

	// Resume branch: append ResumeArgs to whatever args already exist so
	// InstanceArgs (e.g., "--dangerously-skip-permissions" from a setup
	// toggle) survives daemon restart. Before this fix, args were replaced
	// outright, dropping any runtime toggles the user had enabled.
	if restoring {
		switch p.Persistence.Strategy {
		case "preassign_id", "session_scrape":
			// A session the user TYPED is a starting point, not a standing
			// instruction. By restore time the hook has recorded where that
			// conversation actually went — /clear, /resume and compaction all
			// rotate the id — so the recorded one is authoritative and the
			// typed one is stale. Appending both is also simply invalid.
			//
			// Only the session flag is removed; toggles the user typed beside
			// it (--chrome, --dangerously-skip-permissions) are theirs and
			// survive, which is the whole point of appending here rather than
			// replacing the argument list outright.
			if typedSession {
				args = stripSessionArgs(agent, args)
			}
			args = appendResumeTemplate(args, resumeTemplateFor(p, pane, claim), pane)
		case "rerun":
			// args already set from InstanceArgs above
		case "none":
			// Don't restore — but we still spawn for now (pane exists in workspace)
			// "cwd_only": just start fresh with CWD (default behavior)
		}
	}

	return args
}

// defaultCWD returns the best working directory for a new pane, for a
// requesting client's conn. Multi-client sync gives each attached client its
// OWN cwd (the directory its own TUI was launched from), so "the last known
// client CWD" is no longer a single value the daemon can read off one field —
// it depends on which client is asking, and an MCP bridge (no attach at all)
// asks on behalf of nobody in particular.
//
// Checked in order, each DISTINCT candidate validated exactly the same way
// (resolveSpawnDirWithin: os.Stat + EvalSymlinks, so a stale or unreachable
// directory falls through rather than being trusted):
//
//  1. conn's own attached-client cwd, when conn names an attached client;
//  2. the size master's cwd — the client whose window sizes every PTY,
//     the closest thing multi-client sync has to "the" TUI;
//  3. the most recently active client's cwd;
//  4. the daemon's own working directory.
//
// In the ORDINARY case — one attached TUI — steps 1 through 3 all name the
// SAME client, so a candidate string already tried is skipped rather than
// probed again: without that, a single dead directory cost this dispatch
// goroutine up to three separate spawnDirProbeTimeout waits (6s) and
// abandoned three claimBlockingFSCall permits instead of one. The remaining
// probes also share ONE deadline rather than a fresh spawnDirProbeTimeout
// each, so even three genuinely DIFFERENT unreachable candidates cost this
// call no more than spawnDirProbeTimeout in total.
//
// The shared deadline has a known cost, accepted: a DEAD earlier candidate
// can spend the whole budget, and a later candidate that is live and distinct
// then gets no time and falls through to step 4, so the pane opens in the
// daemon's own directory. It needs one client's recorded cwd on a dead mount
// first; bounding the total wait on dead mounts is worth more than that case.
//
// conn is nil for every restore and recovery caller (recoverEmptyTab,
// ensureTabNotEmpty, …), which has no requesting client at all — those start
// at step 2. Symlinks are resolved so all callers see the canonical path.
func (d *Daemon) defaultCWD(conn *ipc.Conn) string {
	deadline := time.Now().Add(spawnDirProbeTimeout)
	tried := make(map[string]bool, 3)
	// tryCandidate skips a cwd already attempted (by value — the ordinary
	// single-TUI case names the same directory at every step) and spends
	// only what is left of the shared deadline.
	tryCandidate := func(cwd string) string {
		if cwd == "" || tried[cwd] {
			return ""
		}
		tried[cwd] = true
		return resolveSpawnDirWithin(cwd, time.Until(deadline))
	}
	if conn != nil {
		if rec, ok := d.clientByConn(conn); ok {
			if dir := tryCandidate(rec.cwd); dir != "" {
				return dir
			}
		}
	}
	if mc := d.masterConn(); mc != nil {
		if rec, ok := d.clientByConn(mc); ok {
			if dir := tryCandidate(rec.cwd); dir != "" {
				return dir
			}
		}
	}
	if ac := d.mostRecentlyActiveConn(); ac != nil {
		if rec, ok := d.clientByConn(ac); ok {
			if dir := tryCandidate(rec.cwd); dir != "" {
				return dir
			}
		}
	}
	// Best-effort; if Getwd fails we return "" and the spawn will fail
	// with a clear error from os/exec rather than silently land somewhere.
	cwd, _ := os.Getwd()
	return cwd
}

// spawnPane launches the appropriate process for a pane based on its plugin type.
// When restoring is true, resume strategies are applied (e.g., --resume for session_scrape).
func (d *Daemon) spawnPane(pane *Pane, ptySession apty.Session, restoring bool) error {
	// Default type. Type is PluginMu-protected — a lazy spawn (ensurePaneSpawned)
	// runs this concurrently with snapshot()/buildPaneInfos readers. Capture the
	// settled value under the lock; the assignment and read share one critical
	// section. (We hold spawnMu here, never PluginMu — single-field section, no
	// nesting with another spawnPane.)
	pane.PluginMu.Lock()
	if pane.Type == "" {
		pane.Type = "terminal"
	}
	// Cleared HERE rather than at each caller, because the field means "this
	// pane has no process" and this is the one function that gives it one.
	// The restart path (handleRestartPaneReq → spawnPane) does NOT go through
	// spawnRestoredPane, so clearing it there alone left Alt+R — the remedy
	// the error screen itself advertises — reviving the pane while the stale
	// error stayed painted over it, and the user typing blind into a live
	// shell they could not see.
	pane.SpawnError = ""
	// Cleared with it, and for the same reason: Alt+R is the escape the error
	// screen advertises, and a flag left set would have the pane refuse again
	// on the next lazy spawn — after the user had already retried it.
	pane.WorktreeInterrupted = false
	// A fix's argv is consumed HERE, whichever caller spawns, so it runs for
	// exactly one child and the next spawn — Alt+R, a restore, the restart
	// after the fix itself — is the pane's normal command (Pane.fixArgv).
	fixArgv := pane.fixArgv
	pane.fixArgv = nil
	// A child started WITHOUT a fix argv is the normal command, so the marker
	// must not outlive the fix child it described: the fix's own exit clears
	// it, but a spawn that reaches here by any other route — a lazy spawn
	// that raced the marker, an Alt+R on a pane whose fix exit was never
	// seen — would otherwise leave "running fix" on a pane running nothing
	// of the kind, with restart refused for good.
	if len(fixArgv) == 0 {
		pane.FixLabel, pane.fixThen = "", ""
	}
	typ := pane.Type
	quilMCP := pane.QuilMCP
	sandboxImage := pane.SandboxImage
	sbxBackend := pane.SandboxBackend == config.SandboxBackendSbx
	pane.PluginMu.Unlock()

	// A sandboxed pane's persisted type carries a prefix, so the plugin it
	// names has to be recovered before the registry is asked. A daemon too
	// old to know the prefix looks the whole string up, misses, and takes the
	// existing fallback to "terminal" — which is the point: a shell is wrong
	// but visible, where an un-sandboxed agent on the host is wrong and
	// silent.
	typ, sandboxed := splitSandboxType(typ)
	sandboxed = sandboxed || sandboxImage != "" || sbxBackend

	p := d.registry.Get(typ)
	if quilMCP && (sandboxed || p == nil || !p.Available || !mcpSupported(typ)) {
		return fmt.Errorf("plugin %q is unavailable or does not support per-spawn Quil MCP", typ)
	}
	if p == nil {
		p = d.registry.Get("terminal") // fallback
	}

	// Claim only fresh terminal panes with shell integration, never restored
	// or sandboxed panes. Other plugin names remain on the normal spawn path.
	pane.PluginMu.Lock()
	cwd, cols, rows := pane.CWD, pane.Cols, pane.Rows
	hasInstanceArgs := len(pane.InstanceArgs) != 0
	pane.PluginMu.Unlock()
	// Plugin-specific environment, history and arguments require the cold setup.
	eligible := len(fixArgv) == 0 && !restoring && typ == "terminal" && !sandboxed && p.Command.ShellIntegration &&
		d.shellPool.servesShell(p.Command.Cmd) && len(p.Command.Env) == 0 && !p.Command.RecordHistory && !hasInstanceArgs
	if eligible {
		if claimed, ok := d.shellPool.TryClaim(cwd, cols, rows); ok {
			ptySession = claimed
			// The claimed shell already carries its own token in its
			// environment; bind it so a marker from that shell matches.
			pane.PluginMu.Lock()
			pane.handStart.token = interceptTokenOf(claimed)
			pane.PluginMu.Unlock()
			log.Printf("spawn: pane %s claimed a warm shell, cwd=%s", pane.ID, cwd)
		} else {
			eligible = false
		}
	}

	// A fix runs the argv the plugin file named, in the pane's directory,
	// with none of the preparation below: no shell integration, no hook
	// settings, no MCP, no container. It comes before the sandbox arms
	// because a plugin fix is refused for a sandbox pane at the request
	// (pluginFixTarget) — its binary is inside the container. The one fix a
	// sandbox pane runs is the daemon's own `sbx login` (sandbox_sbx_login.go),
	// and that one MUST run on the host: sbx is a host tool.
	if len(fixArgv) > 0 {
		if err := d.startFixChild(pane, ptySession, p, cwd, fixArgv); err != nil {
			return err
		}
	} else if sbxBackend {
		// An sbx pane is started by its own path: the cage is the sbx sandbox
		// the project profile declares, so none of the hook, session or
		// container preparation below applies to it. See sandbox_sbx.go.
		session, started, err := d.startSbxPane(pane, ptySession, p)
		if err != nil || !started {
			return err
		}
		ptySession = session
	} else if !eligible {
		cmd := p.Command.Cmd

		// Generate a session UUID for fresh preassign_id panes before computing
		// args, since resolveSpawnArgs expects PluginState["session_id"] to be
		// populated for the {session_id} expansion.
		//
		// A pane created with a resume target adopts THAT id instead of minting a
		// new one: the session it is about to join is its real session, so every
		// downstream consumer (refreshPluginStateFromHooks, the model/context
		// status segment, the restore probe) sees a coherent id from the first
		// instant rather than a UUID that never existed.
		//
		// resumeID is also captured here, under the same lock, and handed to
		// resolveSpawnArgs — see the note on that function for why it must not
		// read PluginState itself.
		var resumeID string
		claudeRecorded := false
		if !restoring && p.Persistence.Strategy == "preassign_id" {
			// This branch is not only pane creation: handleRestartPaneReq (Alt+R)
			// also calls spawnPane with restoring=false. So a creation-time resume
			// pick must not be replayed blindly here — if the pane has since
			// recorded its own session (a /clear rotates it, and the hook writes
			// the new id), a restart has to reattach to THAT conversation, not the
			// one chosen days ago. The stale pick is retired at the same time so it
			// cannot resurface on a later restore either. Read off-lock: never hold
			// PluginMu across a file read. The record is read ONCE and threaded
			// into locatedOwnSession below, so the two decisions cannot disagree
			// about a rotation that lands between two reads.
			var (
				rec    claudehook.SessionRecord
				recErr error
			)
			hookID, hookPath := "", ""
			if p.UsesClaudeSessions() {
				rec, recErr = readHookSessionFn(pane.ID)
				// Shape-checked before it can reach argv: this is the one input on
				// the branch that no other guard has seen.
				if recErr == nil && resumeSessionIDRe.MatchString(rec.ID) {
					hookID, hookPath = rec.ID, rec.TranscriptPath
				}
			}
			pane.PluginMu.Lock()
			if pane.PluginState == nil {
				pane.PluginState = make(map[string]string)
			}
			// hadSession tells a RESTART (the pane already ran, so it has an id)
			// from a CREATE (no id yet); both reach this branch. A hook record
			// under a brand-new pane's id can only be a leftover from a destroyed
			// pane that drew the same id — nothing deletes those files — so every
			// use of the record below is gated on it.
			hadSession := pane.PluginState["session_id"] != ""
			resumeID = pane.PluginState["resume_session_id"]
			if resumeID != "" && hookID != "" && hookID != resumeID {
				delete(pane.PluginState, "resume_session_id")
				resumeID = ""
			}
			// The hook is the only source that tracks /clear, /resume and
			// compaction, and PluginState["session_id"] is refreshed from it only
			// at shutdown — so on a restart it can still name the session the user
			// cleared minutes ago. Adopt the hook's id and path as ONE pair (a path
			// left behind would vouch for a transcript nobody checked), which is
			// what makes the transcript check below answer about the LIVE session
			// rather than a superseded one.
			if hadSession && hookID != "" && pane.PluginState["session_id"] != hookID {
				pane.PluginState["session_id"] = hookID
				if hookPath != "" {
					pane.PluginState["transcript_path"] = hookPath
				} else {
					delete(pane.PluginState, "transcript_path")
				}
			}
			// The pane's own hook has recorded where its conversation went. This
			// is the ownership test the block above already trusts, and it is
			// what lets resolveSpawnArgs drop a session flag the user TYPED
			// (issue #288): a converting pane's records were retired at
			// conversion, so its first spawn has no hookID and keeps the flag.
			claudeRecorded = hadSession && hookID != ""
			if pane.PluginState["session_id"] == "" {
				if resumeID != "" {
					pane.PluginState["session_id"] = resumeID
				} else {
					pane.PluginState["session_id"] = uuid.New().String()
				}
			}
			pane.PluginMu.Unlock()

			// A restart of a pane whose session already has a transcript must
			// --resume it. Alt+R lands here with the pane's own id in PluginState,
			// and the fresh-start args hand that id to --session-id — which claude
			// refuses once <id>.jsonl exists ("Session ID … is already in use",
			// exit 129), so every restart of a pane that had exchanged a message
			// died on the error screen (production log: 2026-08-11, -19, -28,
			// 2026-09-04). Only a LOCATED transcript promotes: an id claude never
			// persisted (a restart on the trust screen) is exactly what
			// --session-id accepts, and --resume on it fails the other way round.
			// A user-chosen resume target (the picker) already takes precedence,
			// and a pane being created has nothing of its own to resume.
			if resumeID == "" && hadSession && p.UsesClaudeSessions() {
				if id, ok := d.locatedOwnSession(pane, rec, recErr); ok {
					resumeID = id
				}
			}
		}

		// ownsRecord answers the only question the session_scrape paths care about:
		// can a hook record under this pane's id have been written by anything but
		// this pane? Read under PluginMu for the same reason resumeID is — every
		// other access to the pane's spawn state is lock-guarded, and both fields
		// have concurrent writers.
		//
		// TWO signals, because neither is sufficient alone:
		//
		//   - ptyGen > 0: a child of THIS pane object has already run, so it wrote
		//     whatever is under the id. Incremented below, after the args are built,
		//     so the value here describes previous spawns only.
		//   - !freshID: the id came off a snapshot rather than being minted here, so
		//     the record was written by this same pane in an earlier daemon.
		//
		// ptyGen alone was wrong, and the failure is data loss rather than a missed
		// resume: a RESTORED pane whose lazy spawn was refused (`spawnRestoredPane`
		// returns early on a missing worktree, and `ensurePaneSpawned` clears
		// Pending anyway) sits at ptyGen 0 holding a record that is entirely its
		// own. Alt+R once the directory is back then arrives with restoring=false
		// and ptyGen 0 — so the retire below would DELETE the conversation the pane
		// was still carrying, and the resume would be skipped on top of it.
		pane.PluginMu.Lock()
		ownsRecord := pane.ptyGen > 0 || !pane.freshID
		// A converting pane raised ptyGen by running a SHELL, which wrote no
		// session record — so ownsRecord's premise ("a child of this pane wrote
		// what is under its id") is false for exactly one spawn. Consume the
		// one-shot rather than clearing ptyGen, which is the output-generation
		// stamp and means something else entirely.
		if pane.handStart.disownRecords {
			pane.handStart.disownRecords = false
			ownsRecord = false
		}
		pane.PluginMu.Unlock()
		// preassign_id has no record file of its own to own: what makes a typed
		// session flag stale there is the claude hook having recorded the
		// pane's session (see claudeRecorded). ownsRecord is otherwise unused
		// on that strategy, so it carries exactly that answer into
		// resolveSpawnArgs.
		if p.Persistence.Strategy == "preassign_id" {
			ownsRecord = ownsRecord && claudeRecorded
		}

		// A session_scrape pane that owns NOTHING retires any record left under its
		// id before its child can write one, which is what turns ownsRecord from a
		// claim about order into one about ownership.
		//
		// Without it the gate is merely narrow: a fresh spawn correctly ignores a
		// leftover record, but it also increments ptyGen — so if that child dies
		// before its SessionStart hook fires (a crash, a missing binary, a login
		// prompt the user closes), the NEXT restart would see ptyGen > 0 and read a
		// record the pane never wrote. Retiring it here removes the file that path
		// depends on, and the restore path benefits identically: a snapshot restored
		// under a recycled id can no longer find a stranger's session either.
		//
		// Never on a RESTORE, a RESTART, or a restored pane retrying its first
		// spawn — all three reach a pane whose record is its own, and deleting there
		// would throw away the conversation this whole branch exists to keep.
		//
		// Best-effort: a record that cannot be removed is logged and the spawn
		// proceeds. Refusing to start a pane because a stale file is read-only would
		// trade a narrow wrong-session risk for a certain no-pane-at-all.
		if !restoring && !ownsRecord && p.Persistence.Strategy == "session_scrape" {
			if err := retireSessionRecord(p, pane.ID); err != nil {
				log.Printf("warning: pane %s: could not retire a stale %s session record: %v", pane.ID, p.Name, err)
			}
		}

		args := resolveSpawnArgs(p, pane, restoring, ownsRecord, resumeID, d.claimResumeSession)

		// Shell integration (only for terminal-type panes)
		if p.Command.ShellIntegration {
			// A cold spawn mints its own token. Arming is refused for a sandbox
			// pane: the marker would be authentic, but conversion means
			// restarting the pane with a plugin the container was not built
			// for. It is refused structurally here rather than checked later.
			// Restored panes are armed too. A restore spawns a BRAND NEW
			// shell with a fresh environment, so there is nothing about it
			// that cannot carry a token — and excluding it meant that after
			// any daemon restart every existing terminal pane was silently
			// dead to the feature until the user happened to press Alt+R on
			// it. For a workspace of twenty restored terminals, the feature
			// simply did not exist.
			//
			// Sandbox panes stay excluded, and that one IS structural:
			// conversion restarts the pane with a plugin the container was
			// never built for.
			var intercept []string
			tok := ""
			if !sandboxed && d.cfg.Agents.HandStartedPolicy() != config.HandStartedOff {
				if intercept = handStartNames(d.registry.All()); len(intercept) > 0 {
					tok = newInterceptToken()
				}
			}
			shellCfg := shellinit.Configure(cmd, config.QuilDir(), intercept, tok)
			if shellCfg != nil {
				ptySession.SetEnv(shellCfg.Env)
				cmd = shellCfg.Cmd
				args = shellCfg.Args
			}
			// Written unconditionally, so a spawn either arms or DISARMS. Set
			// only inside the branch above, a pane whose shell yields no
			// config — fish, sh — kept whatever token an earlier spawn left
			// behind, and the detector went on scanning every chunk against a
			// dead shell's credential.
			pane.PluginMu.Lock()
			if shellCfg == nil {
				tok = ""
			}
			pane.handStart.token = tok
			pane.PluginMu.Unlock()
		}

		// Claude Code session-id rotation tracking: prepend --settings with the
		// path of a per-pane settings file that registers a SessionStart hook (a
		// file rather than inline JSON so the argument survives the cmd.exe
		// re-parse of claude's npm .cmd shim on Windows). The hook receives
		// Claude's session_id and writes it to $QUIL_HOME/sessions/<paneID>.id,
		// which the restore path consults in resumeTemplateFor. QUIL_PANE_ID in
		// the PTY env lets the hook attribute the write to this specific pane.
		//
		// OpenCode session-id rotation tracking uses the same pattern but routes
		// through OPENCODE_CONFIG_CONTENT (inline JSON) referencing a JS plugin
		// under $QUIL_HOME/opencodehook/. OPENCODE_CONFIG_CONTENT merges with the
		// user's own opencode config so their plugins/agents/modes still apply.
		// The sandbox mapping is resolved HERE, before the hook switch, because
		// every hook prep below bakes a path into a file or an argument that only
		// the CONTAINER will read. Wrapping afterwards would leave a host path
		// inside the settings JSON claude loads from inside the container.
		//
		// A failure is a refusal, never a host spawn. That is the whole contract
		// of the feature: a pane the user asked to isolate must not quietly run
		// unisolated because Docker Desktop was not started.
		var sbox *sandbox.Mapping
		if sandboxed {
			if ok, why := d.sandboxAvailable(context.Background()); !ok {
				return fmt.Errorf("sandbox unavailable: %s", why)
			}
			// Sign in FOR the user rather than letting the pane fall through to a
			// per-container sign-in they have to repeat for every pane. Returns
			// true when it took ownership: this pane now has no child and a
			// goroutine will spawn it once the browser flow finishes. Nil, not an
			// error — a pane waiting on something is not a pane that failed, and
			// the worktree placeholder is the same shape.
			// `p`, not just the pane: the sign-in runs `claude setup-token` and
			// opens a browser, which is meaningless for codex or opencode — their
			// credentials are their own. Without this a codex pane with no Claude
			// token launched a Claude sign-in.
			if d.beginSandboxSignIn(pane, p) {
				return nil
			}
			m, err := d.prepareSandbox(context.Background(), pane, p.Name, sandboxImage)
			if err != nil {
				return err
			}
			sbox = &m
		}

		envVars := append([]string{}, p.Command.Env...)
		// opencode first, for the reason refreshPluginStateFromHooks documents:
		// these arms are no longer disjoint by construction, and prepending
		// `--settings <path>` to opencode's argv would pass it a flag it does not
		// have while skipping the session read it does need.
		//
		// A sandbox pane routes every one of these through the container's own
		// paths and OS instead of the host's: hp names the pane's tree as the
		// container sees it, and hookGOOS is what the child runs, not what the
		// daemon runs.
		hp := hostHookPaths(config.QuilDir())
		hookGOOS := runtime.GOOS
		if sbox != nil {
			hp = containerHookPaths(*sbox)
			hookGOOS = "linux"
		}
		switch {
		case p.Name == "opencode":
			envVars = append(envVars, opencodeSpawnPrep(hp, pane.ID, d.cfg.Notification.Hooks.OpenCode)...)
		case p.Name == plugin.CodexPluginName:
			// Codex rides a `-c hooks=…` override carrying its own trust hashes
			// (see internal/codexhook). The hook needs the RESOLVED binary to
			// refuse a cmd.exe shim; the LookPath below runs after this switch,
			// so resolve here as well.
			//
			// A sandbox pane resolves nothing on the host: the codex binary is
			// inside the container, and a host lookup would either fail or hand
			// the shim check a path from the wrong machine.
			resolvedCmd := cmd
			if sbox == nil {
				if r, err := exec.LookPath(cmd); err == nil {
					resolvedCmd = r
				}
			}
			prefix, hookEnv := codexSpawnPrep(hp, pane.ID, d.cfg.Notification.Hooks.Codex, resolvedCmd, hookGOOS)
			if len(prefix) > 0 {
				// `-c` is global, so it precedes both a fresh start and the
				// `resume <id>` subcommand the restore branch appends.
				args = append(prefix, args...)
			}
			envVars = append(envVars, hookEnv...)
		case p.UsesClaudeSessions():
			// The exec form only for a host pane: a container's claude is not
			// the host binary the version probe would ask, and the container
			// runs hooks through sh, where the shell form works.
			execForm := sbox == nil && d.claudeForms.execForm(cmd)
			settingsArgs, hookEnv := claudeHookSpawnPrep(hp, pane.ID, d.cfg.Notification.Hooks.Claude, args, execForm)
			if len(settingsArgs) > 0 {
				args = append(settingsArgs, args...)
			}
			envVars = append(envVars, hookEnv...)
		}
		// The agent-worktree baseline of the pane's directory is taken NOW,
		// before the agent process starts: a listing taken after its first
		// `git worktree add` would adopt that worktree as pre-existing for
		// good. A new pane WAITS for it (bounded by agentWTSeedTimeout; no
		// pane lock is held here). A restored pane does not: its agent
		// resumes and waits for a prompt, and restore runs before the daemon
		// listens, so it must not pay a git call per pane.
		if p.Name == "opencode" || p.Name == plugin.CodexPluginName || p.UsesClaudeSessions() {
			if restoring {
				d.agentWT.seedSoon(pane.ID)
			} else if !d.agentWT.seedSync(pane.ID) {
				logger.Debug("agent worktrees: no baseline for pane %s before its agent starts", pane.ID)
			}
		}

		if quilMCP {
			var err error
			var codexServers []string
			if typ == "codex" {
				codexServers, err = mcpCodexServersFn(cmd, pane.CWD, args, envVars)
				if err != nil {
					return err
				}
			}
			args, envVars, err = mcpSpawn(typ, args, envVars, codexServers)
			if err != nil {
				return err
			}
		}

		// Generic opt-in: any plugin whose hook producer records input history
		// gets the gate env. The hook subprocess reads QUIL_RECORD_HISTORY and
		// appends submitted prompts to the per-pane history store.
		if p.Command.RecordHistory {
			envVars = append(envVars, "QUIL_RECORD_HISTORY=1")
		}

		if len(envVars) > 0 {
			ptySession.SetEnv(envVars)
		}

		// Initialize plugin state map
		pane.PluginMu.Lock()
		if pane.PluginState == nil {
			pane.PluginState = make(map[string]string)
		}
		pane.PluginMu.Unlock()

		// Resolve command to absolute path so CWD doesn't interfere with lookup.
		//
		// Skipped for a sandbox pane: the agent binary lives INSIDE the
		// container, so a host lookup either fails or — worse — resolves a
		// same-named binary on the host and puts that path in the container's
		// argv, where it does not exist.
		if sbox == nil {
			if resolved, err := exec.LookPath(cmd); err == nil {
				cmd = resolved
			}
		} else {
			cmd, args = d.wrapInContainer(*sbox, pane, p, sandboxImage, cmd, args, envVars)
			// The container carries the pane's environment through `docker run
			// -e`, so the PTY child — the docker CLI itself — must not also
			// inherit it. The one exception is the OAuth token, which travels by
			// NAME so docker forwards the value from its own environment; that
			// is why it is set here and never in argv.
			// Gated on the plugin as well as the mode, and it must match
			// sandboxIdentity's own gate exactly: that one decides whether argv
			// carries `-e CLAUDE_CODE_OAUTH_TOKEN`, this one whether the docker
			// CLI has a value under that name to forward. A codex or opencode
			// container has no use for either.
			authMode := config.SandboxAuthBrowser
			if plugin.UsesClaudeAuthName(p.Name) {
				authMode = d.paneAuthMode(pane)
			}
			envVars = dockerCLIEnv(authMode)
			ptySession.SetEnv(envVars)
		}

		ptySession.SetCWD(pane.CWD)
		log.Printf("spawn: pane %s cmd=%s args=%v cwd=%s restoring=%v", pane.ID, cmd, args, pane.CWD, restoring)
		// Published BEFORE the child starts: ptyGen moves only after Start
		// returns, and a fast child's first hook can arrive in between. The
		// agent-worktree record stamps a probe with this generation, so a
		// late exit cleanup of the previous child never clears it.
		pane.PluginMu.Lock()
		pane.startingGen = pane.ptyGen + 1
		pane.PluginMu.Unlock()
		if err := ptySession.Start(cmd, args...); err != nil {
			return err
		}
	}
	// PluginMu protects pane.PTY (per the Pane struct doc): the memReport
	// collector reads it on a 5s timer goroutine. PluginMu is free here (taken
	// and released above at the PluginState init); lock ordering stays
	// spawnMu→PluginMu, consistent with ensurePaneSpawned.
	pane.PluginMu.Lock()
	pane.PTY = ptySession
	// Fresh PTY: reset the same-size guard so its first resize_pane is
	// always applied (see handleResizePane).
	pane.appliedCols, pane.appliedRows = 0, 0
	// And the redraw throttle, for the same reason: this child has received no
	// redraw key, so the previous one's stamp would defer its first kick by up
	// to a cooldown and leave a live pane looking blank meanwhile. The /clear
	// window belongs to the child PROCESS, so a new process starts a new one.
	// ptyGen is what lets a kick armed for the previous child recognise that it
	// is now looking at a different one; handleRestartPaneReq reinstalls
	// through this same function, so this is the only site that needs it.
	pane.lastRedrawAt = time.Time{}
	pane.redrawSeq = 0
	pane.ptyGen++
	generation := pane.ptyGen
	// The fix child's run, in the same span as the number it is: onFixExit
	// claims only this generation's exit (see Pane.fixGen).
	if len(fixArgv) > 0 {
		pane.fixGen = generation
	}
	// Update offers whose binary resolution is still in flight belong to
	// the child this replaces: forgotten here, at the PTY boundary, so the
	// new child's own offer is not read as "already in flight", and their
	// delivery drops on the generation it then sees (offerUpdate).
	pane.pluginOffering = nil
	pane.PluginMu.Unlock()
	go d.streamPTYOutput(pane.ID, ptySession, generation)
	return nil
}

// respondTo sends a response message to a specific connection with the same
// request ID for correlation. Used by MCP request-response handlers.
func respondTo(conn *ipc.Conn, requestID, msgType string, payload any) {
	// A nil conn is a valid caller state, not a programming error: several
	// handlers are driven by tests through handleMessage without a socket, and
	// a broadcast-origin message carries no originating conn. Dereferencing it
	// panics on the daemon's dispatch goroutine, which takes the whole daemon
	// down rather than dropping one response.
	if conn == nil {
		return
	}
	resp, err := ipc.NewMessage(msgType, payload)
	if err != nil {
		log.Printf("respondTo: marshal %s: %v", msgType, err)
		return
	}
	resp.ID = requestID
	conn.Send(resp)
}

// highlightPane broadcasts a highlight message to TUI clients so they can
// visually indicate MCP interaction on a pane.
func (d *Daemon) highlightPane(paneID string) {
	if paneID == "" {
		return
	}
	msg, _ := ipc.NewMessage(ipc.MsgHighlightPane, ipc.HighlightPanePayload{
		PaneID: paneID,
	})
	d.broadcast(msg)
}

// respondToAndHighlight sends a response and broadcasts a highlight for the pane.
func (d *Daemon) respondToAndHighlight(conn *ipc.Conn, requestID, msgType string, payload any, paneID string) {
	respondTo(conn, requestID, msgType, payload)
	d.highlightPane(paneID)
}

// findEventSince delegates to the event queue's catch-up scan. Returns the
// oldest queued event newer than sinceUnixMilli matching paneFilter (empty
// filter = any pane), or nil. Used by watch_notifications's race-closing
// short-circuit before a watcher is registered.
func (d *Daemon) findEventSince(sinceUnixMilli int64, paneFilter map[string]bool) *PaneEvent {
	return d.events.FindSince(sinceUnixMilli, paneFilter)
}

// emitEvent pushes an event to the queue and broadcasts to all clients.
// Events from muted panes are dropped entirely — neither queued nor broadcast.
// Mute is a per-pane signal-quality control: panes like `npm test --watch`
// fire idle handlers on every iteration, and the only sane treatment is to
// silence them at the source. Process-exit on a muted pane is also silenced —
// once you say "stop telling me about this pane", we honor it.
func (d *Daemon) emitEvent(e PaneEvent) {
	if e.PaneID != "" {
		if pane := d.session.Pane(e.PaneID); pane != nil {
			// The work ledger sees EVERY event, ahead of both bypasses below:
			// a muted pane still finishes turns, and the heartbeat that never
			// reaches the queue is exactly what re-arms "working".
			tr := d.applyWorkEvent(pane, e)
			d.taskObserve(pane, e, tr)
			pane.PluginMu.Lock()
			muted := pane.Muted
			pane.PluginMu.Unlock()
			if muted {
				// Muting suppresses the visible notification (sidebar card,
				// MCP get_notifications), but a work-state transition
				// (turn start/stop/abort) must still reach live clients —
				// otherwise the TUI's per-pane `working` flag (and its
				// spinner) goes stale for the whole mute window and never
				// resyncs on unmute, since no later event exists to correct
				// it against. Bypass the persisted queue, still broadcast.
				if hookevents.ClassifyWorkEvent(e.Type) == hookevents.WorkEventNone {
					return
				}
				payload := toPaneEventPayload(e)
				msg, _ := ipc.NewMessage(ipc.MsgPaneEvent, payload)
				d.broadcast(msg)
				return
			}
		}
	}
	// Work-state-only events (hookevents.IsWorkStateOnly) take the same
	// broadcast-but-don't-queue path the mute branch above uses, for a
	// different reason: they are not notifications at all. PreToolUse is a
	// heartbeat that repeats for as long as an agent keeps working, and the
	// queue is bounded and aggregates by (PaneID, Title) before re-prepending
	// the entry — so a constant "Working" title holds a slot per working pane
	// and jumps ahead of every older event each time it fires, displacing
	// genuine notifications (a permission prompt among them) out of the
	// attach-replay window. It also woke every watch_notifications watcher on
	// the pane, turning the tool that documents itself as replacing polling
	// back into a poll.
	//
	// The broadcast is NOT optional: with the event out of the queue this is
	// the only route by which a client learns the pane is working. The cost is
	// that a reattaching client cannot rebuild `working` from the replay — it
	// waits for the next live heartbeat instead, which is bounded and matches
	// the documented contract that work state is not persisted.
	if hookevents.IsWorkStateOnly(e.Type) {
		payload := toPaneEventPayload(e)
		msg, _ := ipc.NewMessage(ipc.MsgPaneEvent, payload)
		d.broadcast(msg)
		return
	}

	// Broadcast what was queued: an aggregated repeat keeps the old id.
	payload := toPaneEventPayload(d.events.Push(e))
	msg, _ := ipc.NewMessage(ipc.MsgPaneEvent, payload)
	d.broadcast(msg)
}

// idleChecker runs a periodic check for panes that have gone idle.
// hookEventsWatcher polls the hook event spool every 200 ms while the daemon
// runs, submitting each new payload to the Ingester which then forwards
// (after rate-limit + coalesce) to emitHookEvent. Mirrors idleChecker's
// shutdown discipline: select on d.shutdown so Stop() drains cleanly.
//
// 200 ms is a tradeoff between latency and CPU. With the spool being just
// stat+seek+read per file, ten panes cost ~50 µs/tick — negligible — while
// a 200 ms p99 latency from hook fire to sidebar render keeps the user's
// perception of "instant" intact.
func (d *Daemon) hookEventsWatcher() {
	logger.Info("hook events watcher started (200 ms tick, spool=%s)", config.EventsDir())
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-d.shutdown:
			// Final drain so any in-flight bursts surface before close.
			if d.hookIngester != nil {
				d.hookIngester.FlushAll()
			}
			return
		case <-ticker.C:
			if d.hookSpool == nil || d.hookIngester == nil {
				continue
			}
			// A sandbox pane's hook writes into the pane's OWN tree, which
			// Spool cannot see — it scans one flat directory. Forward BEFORE
			// the tick so a container's events reach the sidebar on the same
			// cadence as a host pane's, rather than one tick later.
			d.forwardSandboxSpools()
			payloads := d.hookSpool.Tick()
			if len(payloads) > 0 {
				logger.Debug("hook events tick: read %d payloads from spool", len(payloads))
			}
			for _, p := range payloads {
				d.routeHookPayload(p)
			}
		}
	}
}

// emitHookEvent is the bridge from hookevents.Payload (post rate-limit and
// coalesce) to the daemon's PaneEvent emission funnel. Looks up the pane
// to enrich with TabID/Name (which the hook side does not know), marks the
// pane HookHealthy so the legacy idle checker steps aside, then routes
// through the existing emitEvent so mute, aggregation, and the broadcast
// path all apply.
//
// A pane that has been destroyed between the hook write and the spool
// read silently drops here — the lookup returns nil and we return without
// emit. Same trust boundary as the rest of the IPC surface.
func (d *Daemon) emitHookEvent(p hookevents.Payload) {
	// Daemon-side enforcement of the hooks tier — covers the case where
	// the script-side gate did not fire (older script on disk, env var
	// stripped by an opencode wrapper, etc.). "off" drops the event;
	// "default"/"verbose"/anything else fall through. Storm diagnostics
	// always pass — they're the rate limiter's own internal signal.
	if p.HookEvent != hookevents.EventStorm {
		if d.hookMode(p.Source) == "off" {
			return
		}
	}

	pane := d.session.Pane(p.PaneID)
	if pane == nil {
		logger.Debug("hook event for unknown pane=%s src=%s hook_event=%s",
			p.PaneID, p.Source, p.HookEvent)
		return
	}
	logger.Debug("emit hook event pane=%s src=%s hook_event=%s title=%q",
		p.PaneID, p.Source, p.HookEvent, p.Title)

	// Only real hook events count toward "this pane is hook-healthy". The
	// rate limiter's own synthetic storm diagnostic would otherwise flip
	// HookHealthy=true precisely when the pane has stopped delivering real
	// events — silencing the legacy idle excerpt during the 30 s window
	// when it's the user's last remaining notification surface.
	if p.HookEvent != hookevents.EventStorm {
		pane.PluginMu.Lock()
		pane.HookHealthy = true
		pane.LastHookEventAt = time.Now()
		// Model/context usage rides the turn-boundary events (claude
		// Stop/PostCompact, opencode session.idle) as Data keys. Stored on
		// the pane (runtime-only) so the workspace snapshot can deliver the
		// values to a client that attaches between turns.
		if p.Data["compacting"] == "1" {
			// PostCompact reset: the true reduced context size isn't known
			// until the next completed turn (the compaction summary carries no
			// assistant usage). Reset to the compacting sentinel — keeping the
			// model — so the status bar shows "<model> · compacting" instead of
			// the stale pre-compaction count until the next Stop reports the
			// real size.
			pane.LastContextTokens = ipc.ContextTokensCompacting
		} else if model := p.Data["model"]; model != "" {
			if tokens, err := strconv.ParseInt(p.Data["context_tokens"], 10, 64); err == nil && tokens >= 0 {
				pane.LastModel = model
				pane.LastContextTokens = tokens
			}
		}
		pane.PluginMu.Unlock()
	}

	// Compose the PaneEvent. The Type field encodes the source so MCP
	// consumers can filter by "hook.claude.*" or "hook.opencode.*" without
	// parsing the title. Severity defaults to info when the hook omitted it.
	severity := p.Severity
	if severity == "" {
		severity = hookevents.SeverityInfo
	}
	eventType := "hook." + p.Source + "." + p.HookEvent
	// Clamp timestamp to a sane window. A hook with a clock skew (container
	// with wrong NTP, malicious payload) might carry TsMs years off; the
	// sidebar would pin the event at the top or bottom forever. Accept ±1h
	// of the daemon's clock; anything else falls back to now.
	now := time.Now()
	var ts time.Time
	if p.TsMs == 0 {
		ts = now
	} else {
		ts = time.UnixMilli(p.TsMs)
		if ts.Before(now.Add(-time.Hour)) || ts.After(now.Add(time.Minute)) {
			ts = now
		}
	}

	// Build the Data map in a single allocation. Always carries the
	// source-tracking metadata so MCP consumers don't have to parse the
	// Type prefix.
	data := make(map[string]string, len(p.Data)+2)
	for k, v := range p.Data {
		data[k] = v
	}
	data["hook_source"] = p.Source
	data["hook_event"] = p.HookEvent

	d.emitEvent(PaneEvent{
		ID:        uuid.New().String(),
		PaneID:    p.PaneID,
		TabID:     pane.CurrentTabID(),
		PaneName:  pane.Name,
		Type:      eventType,
		Title:     p.Title,
		Message:   data["preview"], // optional excerpt-like preview from the hook
		Severity:  severity,
		Timestamp: ts,
		Data:      data,
	})

	// The end of an agent's turn is the backstop compare for worktrees and
	// branches no probe caught (a script, an alias).
	switch hookevents.ClassifyWorkEvent(eventType) {
	case hookevents.WorkEventStop, hookevents.WorkEventStopFinal:
		d.agentWT.turnEnded(p.PaneID)
	case hookevents.WorkEventStart:
		// Before the agent acts: take the baseline of its repository now,
		// or the first worktree it makes there reads as pre-existing.
		d.agentWT.seed(p.PaneID)
	}
}

// routeHookPayload sends one spool line on. A worktree probe goes around the
// ingester to the agent-worktree record: the ingester's coalescer is
// last-wins per pane and event name, so two probes read in one tick (a
// worktree add, then EnterWorktree) would lose the first directory — and a
// probe is no notification, so it must not reach the event queue either.
func (d *Daemon) routeHookPayload(p hookevents.Payload) {
	if p.HookEvent == hookevents.EventWorktreeProbe {
		if d.hookMode(p.Source) != "off" {
			d.agentWT.probe(p)
		}
		return
	}
	d.hookIngester.Submit(p)
}

// hookMode is the configured hooks tier for one source ("off" drops events).
func (d *Daemon) hookMode(source string) string {
	switch source {
	case hookevents.SourceClaude:
		return d.cfg.Notification.Hooks.Claude
	case hookevents.SourceOpenCode:
		return d.cfg.Notification.Hooks.OpenCode
	case hookevents.SourceCodex:
		return d.cfg.Notification.Hooks.Codex
	}
	return ""
}

func (d *Daemon) idleChecker() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-d.shutdown:
			return
		case <-ticker.C:
			d.checkIdlePanes()
			d.sweepIdleOverlays(time.Now())
			d.sweepIdleQueryTrackers(time.Now())
		}
	}
}

func (d *Daemon) checkIdlePanes() {
	const threshold = 5 * time.Second
	const cooldown = 30 * time.Second
	now := time.Now()
	for _, tab := range d.session.Tabs() {
		for _, pane := range d.session.Panes(tab.ID) {
			// Single lock span: read + conditionally write to avoid race with flushPaneOutput
			pane.PluginMu.Lock()
			// Suppress the legacy idle excerpt when the pane's hook is
			// actively delivering ground-truth events. A 30 s grace period
			// catches the case where hooks load successfully but the AI
			// tool sits quiet for an extended turn — the legacy idle then
			// reactivates as a fallback so the user is never left with
			// zero notification signal.
			hookActive := pane.HookHealthy && now.Sub(pane.LastHookEventAt) < 30*time.Second
			shouldFire := !pane.IdleNotified &&
				!pane.LastOutputAt.IsZero() &&
				pane.ExitCode == nil &&
				!hookActive &&
				(pane.LastIdleEventAt.IsZero() || now.Sub(pane.LastIdleEventAt) >= cooldown) &&
				now.Sub(pane.LastOutputAt) >= threshold
			if shouldFire {
				pane.IdleNotified = true
				pane.LastIdleEventAt = now
			}
			pane.PluginMu.Unlock()

			if !shouldFire {
				continue
			}

			title, severity, excerpt := d.analyzeIdleTitle(pane)
			// Skip prompt-only idle events: shells legitimately idle at a
			// shell prompt are not a state change worth notifying. We only
			// suppress when the default "Output idle" title fired — if a
			// plugin idle handler matched (e.g. claude-code's "Needs your
			// approval"), the regex saw something meaningful in the excerpt
			// even though the surface chars collapse to a prompt rune.
			suppress := title == "Output idle" && isPromptOnlyExcerpt(excerpt)
			// Diagnostic: structural metadata only, NEVER the raw excerpt
			// content. Terminal panes can contain secrets (`echo $API_KEY`,
			// `mysql -p…`, `cat .env`) — even at debug level we must not log
			// user-provided content per observability-and-logging.md. Length
			// + line count + line-end class are sufficient to diagnose
			// suppression decisions (the OSC 0 leak case shows up as
			// excerpt_lines=1 line_end_class=text, normal shell prompts as
			// line_end_class=prompt_rune).
			logger.Debug("idle decision: pane=%s type=%s title=%q suppress=%v excerpt_bytes=%d excerpt_lines=%d",
				pane.ID, pane.Type, title, suppress, len(excerpt), countNonEmptyLines(excerpt))
			if suppress {
				// Roll back the cooldown bookkeeping: we DID NOT emit, so
				// the next real activity should fire promptly instead of
				// waiting out a fake 30 s cooldown. IdleNotified stays true
				// — flushPaneOutput resets it on the next byte from the PTY,
				// so we won't re-evaluate the same idle state every tick.
				pane.PluginMu.Lock()
				pane.LastIdleEventAt = time.Time{}
				pane.PluginMu.Unlock()
				continue
			}
			d.emitEvent(withExcerpt(PaneEvent{
				ID:        uuid.New().String(),
				PaneID:    pane.ID,
				TabID:     pane.CurrentTabID(),
				PaneName:  pane.Name,
				Type:      "output_idle",
				Title:     title,
				Severity:  severity,
				Timestamp: now,
			}, excerpt))
		}
	}
}

// analyzeIdleTitle determines the notification title/severity by matching
// the last few lines of pane output against plugin idle handlers. The
// excerpt is the same text used for regex matching — returned so the caller
// can attach it to the event without a second buffer read.
func (d *Daemon) analyzeIdleTitle(pane *Pane) (title, severity, excerpt string) {
	title = "Output idle"
	severity = "info"

	p := d.registry.Get(pane.Type)
	if p == nil {
		p = d.registry.Get("terminal")
	}
	if p == nil {
		return
	}
	if p.Category == "ai" {
		title = "Waiting for input"
		severity = "warning"
	}
	if pane.OutputBuf == nil {
		return
	}
	// Tail copies only the trailing window — Bytes() copied the full ring on
	// every event emit. The extra 512 bytes give trimToNewlineSafe a scan
	// margin: with exactly 4096 bytes its len <= maxTail early-return would
	// skip the partial-escape-sequence trim entirely.
	raw := pane.OutputBuf.Tail(4096 + 512)
	if len(raw) == 0 {
		return
	}
	stripped := ansi.Strip(string(trimToNewlineSafe(raw, 4096)))
	excerpt = lastNLines(stripped, 5)
	if len(p.IdleHandlers) == 0 || excerpt == "" {
		return
	}
	if ih := plugin.MatchIdle(p, excerpt); ih != nil {
		title = ih.Title
		severity = ih.Severity
	}
	return
}

// lastNLines returns the last n non-empty lines from text, applying terminal
// carriage-return semantics per line. A real terminal interprets `\r` as
// "return to column 0 and overwrite from there" — so when ansi.Strip leaves
// `prompt   \r \r\rwindow-title-leak` in a single line, what the user
// actually SEES is the trailing segment after the last `\r`. Without this
// reset, excerpts capture text the user can never see (e.g. the prompt
// rune that was immediately overwritten) and miss the text they DO see.
//
// The `\r` of a CRLF line ending is NOT an overwrite: a PTY terminates every
// line with `\r\n`, so after the split each line ends in `\r` with nothing
// after it. Applying the reset to that CR emptied every line of real terminal
// output — a delegated shell command came back with no result and every
// task_done / agent_idle excerpt was blank or a stray fragment (measured
// 2026-09-10 on a remote host). Trailing CRs are trimmed first; only a CR
// with text after it is the overwrite the reset exists for.
func lastNLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	var result []string
	for i := len(lines) - 1; i >= 0 && len(result) < n; i-- {
		line := strings.TrimRight(lines[i], "\r")
		if cr := strings.LastIndex(line, "\r"); cr >= 0 {
			line = line[cr+1:]
		}
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			result = append([]string{trimmed}, result...)
		}
	}
	return strings.Join(result, "\n")
}

// paneOutputExcerpt extracts the last n non-empty stripped lines from a pane's
// ring buffer. Used to enrich notification events with the context that
// triggered them so the sidebar and MCP consumers can show something more
// informative than the title alone. Returns "" if the buffer is empty.
//
// Reads only the trailing 4 KiB of the ring buffer — enough for ~50 wrapped
// lines on a typical terminal, far more than n=3 needs, and bounded so the
// per-event cost stays negligible even for panes with very large buffers.
func paneOutputExcerpt(pane *Pane, n int) string {
	if pane == nil || pane.OutputBuf == nil {
		return ""
	}
	// Tail copies only the trailing window — Bytes() copied the full ring on
	// every event emit. The extra 512 bytes give trimToNewlineSafe a scan
	// margin: with exactly 4096 bytes its len <= maxTail early-return would
	// skip the partial-escape-sequence trim entirely.
	raw := pane.OutputBuf.Tail(4096 + 512)
	if len(raw) == 0 {
		return ""
	}
	return lastNLines(ansi.Strip(string(trimToNewlineSafe(raw, 4096))), n)
}

// trimToNewlineSafe returns the trailing window of raw, advancing past any
// partial ANSI escape sequence at the slice boundary. Without this guard, a
// 4 KiB tail slice can begin in the middle of a CSI sequence — the leading
// `\x1b[` ended up in the discarded prefix, but parameters like
// `2;30;30;30m` or `;18H` survive into the window and ansi.Strip can no
// longer recognise them as part of an escape. They then render to the user
// as raw garbage.
//
// We scan forward bounded by maxScan bytes looking for either:
//   - a newline (clean text restart), or
//   - an ESC byte (0x1b — start of a fresh ANSI sequence that ansi.Strip
//     will recognise in full).
//
// Whichever boundary comes first wins. Newline-only seek wasn't enough:
// some TUIs (Claude Code, opencode) emit one logical "screen paint" with
// few or no newlines in the trailing window, so the seek fell through and
// we returned the un-advanced slice — the original bug shape. ESC bytes
// are abundant in ANSI-rich panes, so finding one is fast.
//
// If neither boundary is found within maxScan, we accept the un-advanced
// slice — the chance of a leading partial sequence in 4 KiB of plain text
// is small relative to the bytes the user sees.
func trimToNewlineSafe(raw []byte, maxTail int) []byte {
	if len(raw) <= maxTail {
		return raw
	}
	start := len(raw) - maxTail
	const maxScan = 512
	upper := start + maxScan
	if upper > len(raw) {
		upper = len(raw)
	}
	for i := start; i < upper; i++ {
		switch raw[i] {
		case '\n':
			return raw[i+1:]
		case 0x1b:
			return raw[i:]
		}
	}
	return raw[start:]
}

// promptRunes are the canonical interactive shell prompt terminators.
// An idle excerpt that strips down to one of these (and nothing else) means
// the pane is sitting at a fresh prompt — a non-event from the user's POV,
// because they can see the prompt by looking at the pane.
var promptRunes = map[string]bool{
	"%": true, // zsh default
	"$": true, // bash / sh
	">": true, // PowerShell / cmd, also some Python REPLs
	"❯": true, // starship / pure / spaceship default
	"#": true, // root prompts
	"➜": true, // oh-my-zsh agnoster / af-magic
	"λ": true, // fish-friendly minimal themes
	"»": true, // bash-it powerline
}

// hostnameLikeRe matches user@host patterns (e.g. "user_name@host01")
// that leak into excerpts from OSC 0 window-title sequences when ansi.Strip
// or upstream emulators bail on an embedded CR. These leaks are
// indistinguishable from "the pane is at a prompt" because the underlying
// terminal state IS a fresh prompt — the title text is what survived the
// strip, not what the cursor is sitting on.
var hostnameLikeRe = regexp.MustCompile(`^[\w][\w.-]*@[\w][\w.-]+`)

// isPromptOnlyExcerpt reports whether the excerpt represents a pane sitting
// at an idle shell prompt. We classify a line as "prompt-like" when it is:
//
//   - a single canonical prompt rune (`%`, `$`, `❯`, etc.), OR
//   - short (< 200 chars) AND contains a prompt rune somewhere (e.g.
//     "user@host % git:(main)"), OR
//   - short AND starts with a user@host pattern — the OSC 0 leak signature.
//
// The excerpt is prompt-only when every non-empty line passes these checks.
// "Short" matters: a multi-line `ls` output that happens to contain a `%`
// in one filename should NOT collapse to "shell idle" — only lines that
// could realistically be a prompt qualify.
func isPromptOnlyExcerpt(excerpt string) bool {
	if excerpt == "" {
		return false
	}
	sawAny := false
	for _, line := range strings.Split(excerpt, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		sawAny = true
		if !isPromptLikeLine(trimmed) {
			return false
		}
	}
	return sawAny
}

// isPromptLikeLine encapsulates the per-line classification used by
// isPromptOnlyExcerpt. See that function's docs for the classification rules.
//
// Specifically, a line is "prompt-like" when, after trimming trailing
// whitespace, it is:
//
//   - the bare prompt rune by itself (e.g. "%"), OR
//   - a recognised prompt rune as the trailing token, preceded by whitespace
//     (e.g. "user@host %", "~/repo $ ", "❯ "), OR
//   - matches the user@host pattern that OSC 0 window-title leaks produce.
//
// The space-before-rune requirement is what distinguishes a real prompt
// from a number-with-percent (`"build complete: 100%"`) or a literal text
// ending in a prompt-like rune (`"x$"`). Without it the classifier would
// suppress legitimate command output that happens to end in a prompt rune.
// Long lines (> 200 chars) are presumed to be command output regardless of
// trailing chars — real prompts are short.
func isPromptLikeLine(line string) bool {
	if line == "" {
		return true
	}
	if promptRunes[line] {
		return true
	}
	if len(line) > 200 {
		return false
	}
	trimmed := strings.TrimRight(line, " \t")
	for r := range promptRunes {
		if !strings.HasSuffix(trimmed, r) {
			continue
		}
		// Bare prompt rune (e.g. trimmed == "%").
		if trimmed == r {
			return true
		}
		// Prompt rune preceded by whitespace (e.g. "user@host %"). The byte
		// immediately before the rune must be a space or tab — that's what
		// makes it a standalone prompt terminator instead of part of a
		// word like "100%" or "x$".
		runeStart := len(trimmed) - len(r)
		if runeStart > 0 {
			prev := trimmed[runeStart-1]
			if prev == ' ' || prev == '\t' {
				return true
			}
		}
	}
	if hostnameLikeRe.MatchString(line) {
		return true
	}
	return false
}

// countNonEmptyLines returns the number of non-blank lines in s. Used for
// structural diagnostics in the idle-decision debug log so we can surface
// excerpt shape ("N lines, M bytes") without echoing the raw content.
func countNonEmptyLines(s string) int {
	if s == "" {
		return 0
	}
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// withExcerpt populates PaneEvent.Message and Data["excerpt"] from the pane's
// tail output. Idempotent: callers that already extracted the excerpt (e.g.
// the idle checker, which needs it for regex matching) can pass excerpt
// directly and skip the second buffer read.
func withExcerpt(e PaneEvent, excerpt string) PaneEvent {
	if excerpt == "" {
		return e
	}
	e.Message = excerpt
	if e.Data == nil {
		e.Data = make(map[string]string)
	}
	e.Data["excerpt"] = excerpt
	return e
}

// buildPaneInfos snapshots every pane across all tabs into ipc.PaneInfo. A
// deferred (Pending) pane has no PTY yet and must report Running=false +
// Pending=true so an MCP client can see it exists without booting it.
//
// Locking: ExitCode and PTY are PluginMu-guarded; Pending is an atomic.
// This is a best-effort snapshot:
// a pane could in principle flip Pending→spawned between the two reads, but the
// list is informational and the worst case is a momentarily stale flag.
func (d *Daemon) buildPaneInfos() []ipc.PaneInfo {
	_, tabs, panesByTab, _, _ := d.session.SnapshotState()

	var panes []ipc.PaneInfo
	for _, tab := range tabs {
		for _, pane := range panesByTab[tab.ID] {
			// Type, CWD, ExitCode, PTY are PluginMu-protected (spawnRestoredPane
			// mutates Type/CWD on the lazy-spawn error paths). Read them all in
			// one critical section.
			pane.PluginMu.Lock()
			typ := pane.Type
			cwd := pane.CWD
			running := paneRunning(pane)
			preparing := pane.PreparingWorktree
			adopted := pane.Adopted
			pane.PluginMu.Unlock()
			if typ == "" {
				typ = "terminal"
			}
			pending := pane.Pending.Load()
			state, reason, lastIdle := paneWorkState(pane)
			panes = append(panes, ipc.PaneInfo{
				ID:           pane.ID,
				TabID:        tab.ID,
				TabName:      tab.Name,
				Name:         pane.Name,
				Type:         typ,
				CWD:          cwd,
				Running:      running,
				Pending:      pending,
				InstanceName: pane.InstanceName,
				// Why this pane has no process. Without it an agent reads a
				// placeholder as a crashed pane.
				PreparingWorktree: preparing,
				ProjectID:         tab.ProjectID,
				AgentState:        state,
				BlockedReason:     reason,
				LastIdleAt:        lastIdle,
				Adopted:           adopted,
			})
		}
	}
	return panes
}

func (d *Daemon) handleListPanesReq(conn *ipc.Conn, msg *ipc.Message) {
	respondTo(conn, msg.ID, ipc.MsgListPanesResp, ipc.ListPanesRespPayload{
		Panes: d.buildPaneInfos(),
	})
}

func (d *Daemon) handleReadPaneOutputReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.ReadPaneOutputReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleReadPaneOutputReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgReadPaneOutputResp, ipc.ReadPaneOutputRespPayload{})
		return
	}

	pane := d.session.Pane(req.PaneID)
	if pane == nil {
		respondTo(conn, msg.ID, ipc.MsgReadPaneOutputResp, ipc.ReadPaneOutputRespPayload{
			PaneID: req.PaneID,
			Text:   "",
			Lines:  0,
		})
		return
	}
	// A read-only viewer reads what exists: a deferred pane answers from its
	// restored buffer and is NOT spawned; nothing is highlighted.
	if !conn.Auth().ReadOnly() {
		d.ensurePaneSpawned(pane)
		d.highlightPane(pane.ID)
	}
	pane.PluginMu.Lock()
	running := paneRunning(pane)
	pane.PluginMu.Unlock()

	lastLines := req.LastLines
	if lastLines <= 0 {
		lastLines = 50
	}
	if lastLines > 1000 {
		lastLines = 1000
	}

	raw := pane.OutputBuf.Bytes()
	stripped := ansi.Strip(string(raw))

	// Extract last N lines
	allLines := strings.Split(stripped, "\n")
	// Trim trailing empty line from final newline
	if len(allLines) > 0 && allLines[len(allLines)-1] == "" {
		allLines = allLines[:len(allLines)-1]
	}
	if len(allLines) > lastLines {
		allLines = allLines[len(allLines)-lastLines:]
	}
	text := strings.Join(allLines, "\n")

	respondTo(conn, msg.ID, ipc.MsgReadPaneOutputResp, ipc.ReadPaneOutputRespPayload{
		PaneID:     req.PaneID,
		Text:       text,
		Lines:      len(allLines),
		NotRunning: !running,
	})
}

// buildPaneStatus returns the status payload for a single pane without
// spawning it. It mirrors the locking discipline of buildPaneInfos: PluginMu
// guards Type/CWD/PTY/ExitCode; Pending is an atomic.
func (d *Daemon) buildPaneStatus(pane *Pane) ipc.PaneStatusRespPayload {
	pane.PluginMu.Lock()
	typ := pane.Type
	cwd := pane.CWD
	exitCode := pane.ExitCode
	running := paneRunning(pane)
	preparing := pane.PreparingWorktree
	pane.PluginMu.Unlock()
	if typ == "" {
		typ = "terminal"
	}
	pending := pane.Pending.Load()
	state, reason, lastIdle := paneWorkState(pane)
	// TabProjectID, not Tab(id).ProjectID: see handleDestroyTab's comment —
	// the latter reads the field unlocked off the live *Tab pointer.
	projectID, _ := d.session.TabProjectID(pane.CurrentTabID())

	return ipc.PaneStatusRespPayload{
		PaneID:            pane.ID,
		Running:           running,
		Pending:           pending,
		ExitCode:          exitCode,
		Type:              typ,
		CWD:               cwd,
		Name:              pane.Name,
		PreparingWorktree: preparing,
		ProjectID:         projectID,
		AgentState:        state,
		BlockedReason:     reason,
		LastIdleAt:        lastIdle,
	}
}

func (d *Daemon) handlePaneStatusReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.PaneStatusReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handlePaneStatusReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgPaneStatusResp, ipc.PaneStatusRespPayload{})
		return
	}

	pane := d.session.Pane(req.PaneID)
	if pane == nil {
		respondTo(conn, msg.ID, ipc.MsgPaneStatusResp, ipc.PaneStatusRespPayload{
			PaneID: req.PaneID,
		})
		return
	}
	if !conn.Auth().ReadOnly() {
		d.highlightPane(pane.ID)
	}

	// Match buildPaneInfos: a deferred pane (PTY==nil) reports Running=false even
	// though ExitCode is nil, so get_pane_status and list_panes agree. This
	// handler stays non-spawning by design — see buildPaneStatus.
	respondTo(conn, msg.ID, ipc.MsgPaneStatusResp, d.buildPaneStatus(pane))
}

// restartPaneInPlace tears down a pane's child and spawns a replacement into
// the SAME pane — same id, same layout leaf, same object — answering whether
// the spawn succeeded.
//
// Factored out of handleRestartPaneReq so hand-started conversion can reuse it.
// Restart is the right primitive there and ReplacePaneID is not: replace mints
// a NEW pane id and needs the client to patch its layout leaf, while conversion
// must keep the pane the user is looking at. spawnPane re-reads pane.Type under
// PluginMu, so a pane re-typed just before this call spawns as the new plugin —
// which is the whole of what "convert" does.
//
// The caller owns everything around it: the refusals that decide whether a
// restart is allowed at all, any notification, the broadcast and the snapshot.
func (d *Daemon) restartPaneInPlace(pane *Pane) bool {
	// Clear any deferred state first so the restart below operates on a normal
	// live pane (Pending=false) rather than racing the lazy-spawn guard.
	d.ensurePaneSpawned(pane)
	d.highlightPane(pane.ID)

	// Close existing PTY. pane.PTY is PluginMu-protected (the 5 s memReport
	// collector reads it under PluginMu) — swap it out under the lock, then
	// run the Close() syscall after releasing it (never hold a mutex across a
	// syscall).
	pane.PluginMu.Lock()
	old := pane.PTY
	pane.PTY = nil
	pane.PluginMu.Unlock()
	// The old stream's exit is now ignored. End its delegated work here,
	// before the replacement can accept input, rather than leaving wait_task
	// parked forever or letting the new child's idle event complete old work.
	d.failTasksForPane(pane.ID, "pane restarted")
	pane.workMu.Lock()
	if pane.idleTimer != nil {
		pane.idleTimer.Stop()
		pane.idleTimer = nil
	}
	subs := pane.idleSubs
	pane.idleSubs = nil
	pane.Work = hookevents.WorkLedger{}
	pane.workMu.Unlock()
	for _, fn := range subs {
		fn(true)
	}
	if old != nil {
		// Async: Close → cmd.Wait blocks until the child is reaped, and a
		// wedged child is precisely when restart_pane gets called — a
		// synchronous Close would park this conn's dispatch goroutine.
		go func(s apty.Session) {
			if err := s.Close(); err != nil {
				logger.Debug("restart pane %s: old PTY close: %v", pane.ID, err)
			}
		}(old)
	}

	// Reset exit state
	pane.PluginMu.Lock()
	pane.ExitCode = nil
	pane.ExitedAt = time.Time{}
	// Clear mouse-mode state: the respawned child re-emits its own enable burst,
	// so carrying the old tracking=true forward would make the TUI forward wheel
	// notches as escape bytes to the pre-burst screen (e.g. a shell prompt).
	// Mirrors the TUI's ResetVT clearing its local flags on respawn. Reset the
	// broadcast bookkeeping too so the fresh (empty) state is delivered promptly.
	pane.MouseModes = mouseModeState{}
	pane.modeScanTail = nil
	// Same class as modeScanTail: a partial marker from the dead child must
	// not be prepended to the replacement's first chunk.
	pane.handStartTail = nil
	pane.mouseBroadcast = mouseModeState{}
	pane.lastMouseBroadcastAt = time.Time{}
	// Clear model/context usage: the respawned child starts a fresh (or
	// resumed) conversation and the next completed turn re-reports it.
	pane.LastModel = ""
	pane.LastContextTokens = 0
	pane.PluginMu.Unlock()

	// Clear output buffer
	if pane.OutputBuf != nil {
		pane.OutputBuf.Reset()
	}

	// Respawn with same config, using last known dimensions. Under PluginMu:
	// another client can be resizing this pane while this restart runs.
	cols, rows := paneSize(pane)
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	success := true
	// Alt+R on a pane whose worktree is still missing must reach the same
	// verdict restore does — spawning here would put a shell in the daemon's
	// default directory, the relocation the SpawnError path exists to prevent.
	// spawnPane clears SpawnError as it STARTS — not on success — so a retry
	// that finds the worktree back recovers with no extra bookkeeping, and a
	// retry that fails for some other reason reports Success:false with the
	// stale worktree complaint correctly gone.
	if d.refuseMissingWorktree(pane) {
		success = false
	} else {
		ptySession := newSessionFn(cols, rows)
		if err := d.spawnPane(pane, ptySession, false); err != nil {
			log.Printf("restartPaneInPlace: spawn pane %s: %v", pane.ID, err)
			success = false
		}
	}

	return success
}

// restartGuardPassedFn, when set, runs in handleRestartPaneReq after its
// guards and before the restart, with the pane's lifecycleMu held. Nil in
// production; a test parks a restart there to prove a fix request on another
// connection waits for it rather than slipping in between.
var restartGuardPassedFn func(pane *Pane)

func (d *Daemon) handleRestartPaneReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.RestartPaneReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleRestartPaneReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgRestartPaneResp, ipc.RestartPaneRespPayload{})
		return
	}

	pane := d.session.Pane(req.PaneID)
	if pane == nil {
		respondTo(conn, msg.ID, ipc.MsgRestartPaneResp, ipc.RestartPaneRespPayload{PaneID: req.PaneID})
		return
	}
	// A placeholder waiting on a checkout is not a pane to restart, and the
	// refusal has to be here rather than only in the TUI: the MCP restart_pane
	// tool reaches this handler too, as does any other IPC client.
	//
	// Restarting one spawns a live shell INTO the same pane object while
	// createFirstPaneWorktree's goroutine is still running against that id, and
	// nothing here clears PreparingWorktree — so the shell renders hidden behind
	// the "creating worktree" block, and whichever outcome lands next clobbers
	// it: success destroys the pane in replacePaneAt, discarding the shell the
	// user just started, and failure writes SpawnError over a pane that now
	// holds a live PTY child nobody will ever close.
	//
	// Keyed on PreparingWorktree and never on SpawnError: the pane a FAILED add
	// leaves behind must still restart, because Alt+R is exactly what its error
	// screen offers.
	//
	// The guards and the restart are ONE lifecycleMu span: read outside it,
	// a restart on one connection could see no fix, a fix request on another
	// could reserve the pane and spawn its child, and the restart would then
	// close that child and start the normal command with the login or the
	// swap half done — the very thing the refusal below exists to prevent.
	pane.lifecycleMu.Lock()
	pane.PluginMu.Lock()
	preparing := pane.PreparingWorktree
	fixing := pane.FixLabel
	archiving := pane.archiving
	pane.PluginMu.Unlock()
	if archiving {
		pane.lifecycleMu.Unlock()
		log.Printf("restart pane %s: refused, it is being archived", pane.ID)
		respondTo(conn, msg.ID, ipc.MsgRestartPaneResp, ipc.RestartPaneRespPayload{PaneID: req.PaneID})
		return
	}
	if preparing != "" {
		pane.lifecycleMu.Unlock()
		log.Printf("restart pane %s: refused, still creating worktree %s", pane.ID, preparing)
		// Success stays false — the pane is unchanged, and the "creating
		// worktree" block it is already showing IS the answer to why nothing
		// happened.
		respondTo(conn, msg.ID, ipc.MsgRestartPaneResp, ipc.RestartPaneRespPayload{PaneID: req.PaneID})
		return
	}
	// Same refusal for a plugin fix running in the pane (Pane.FixLabel): a
	// restart over it would start the normal command with the fix half done
	// — a login prompt abandoned, a binary half swapped — and the pane's
	// "running fix" marker is the answer to why nothing happened. The fix's
	// own exit is what restarts the pane (onFixExit).
	if fixing != "" {
		pane.lifecycleMu.Unlock()
		log.Printf("restart pane %s: refused, running fix %q", pane.ID, fixing)
		respondTo(conn, msg.ID, ipc.MsgRestartPaneResp, ipc.RestartPaneRespPayload{PaneID: req.PaneID})
		return
	}
	if restartGuardPassedFn != nil {
		restartGuardPassedFn(pane)
	}
	success := d.restartPaneInPlace(pane)
	pane.lifecycleMu.Unlock()

	// AFTER the outcome is known, and only on success.
	//
	// Emitting before the spawn put a card claiming "MCP agent restarted this
	// pane" on the timeline for a restart that then answered Success:false —
	// a missing worktree, or a spawn that failed. The card outlives the
	// response and is the only durable trace, so it must not be the one that
	// lies. Same ordering the destroy paths take.
	if success && d.hellos.roleOf(conn) == "bridge" {
		d.notifyMCPControl(pane, "MCP agent restarted this pane")
	}

	d.broadcastState()
	d.requestSnapshot()

	respondTo(conn, msg.ID, ipc.MsgRestartPaneResp, ipc.RestartPaneRespPayload{
		PaneID:  pane.ID,
		Success: success,
	})
}

func (d *Daemon) handleScreenshotPaneReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.ScreenshotPaneReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleScreenshotPaneReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgScreenshotPaneResp, ipc.ScreenshotPaneRespPayload{})
		return
	}

	pane := d.session.Pane(req.PaneID)
	if pane == nil {
		respondTo(conn, msg.ID, ipc.MsgScreenshotPaneResp, ipc.ScreenshotPaneRespPayload{
			PaneID: req.PaneID,
		})
		return
	}
	if !conn.Auth().ReadOnly() {
		d.ensurePaneSpawned(pane)
		d.highlightPane(pane.ID)
	}
	pane.PluginMu.Lock()
	running := paneRunning(pane)
	pane.PluginMu.Unlock()

	// Snapshotted together under PluginMu — a concurrent resize would
	// otherwise render the screenshot at a geometry that never existed.
	paneCols, paneRows := paneSize(pane)

	width := req.Width
	if width <= 0 {
		width = paneCols
	}
	if width <= 0 {
		width = 80
	}
	if width > 500 {
		width = 500
	}
	height := req.Height
	if height <= 0 {
		height = paneRows
	}
	if height <= 0 {
		height = 24
	}
	if height > 200 {
		height = 200
	}

	// Replayed through renderScreenshot, which drains the emulator's query
	// answers: a bare em.Write here wedged this connection for good.
	text, cursorX, cursorY := renderScreenshot(pane.OutputBuf.Bytes(), width, height)

	respondTo(conn, msg.ID, ipc.MsgScreenshotPaneResp, ipc.ScreenshotPaneRespPayload{
		PaneID:     pane.ID,
		Text:       text,
		CursorX:    cursorX,
		CursorY:    cursorY,
		NotRunning: !running,
	})
}

func (d *Daemon) handleSwitchTabReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.SwitchTabReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleSwitchTabReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgSwitchTabResp, ipc.SwitchTabRespPayload{})
		return
	}

	d.session.SwitchTab(req.TabID)
	d.ensureTabSpawned(req.TabID)
	d.broadcastState()
	d.requestSnapshot()

	respondTo(conn, msg.ID, ipc.MsgSwitchTabResp, ipc.SwitchTabRespPayload{
		TabID: req.TabID,
	})
}

func (d *Daemon) handleListTabsReq(conn *ipc.Conn, msg *ipc.Message) {
	// The payload is OPTIONAL — every existing bridge sends none — so a
	// decode failure means "no filter", not a refusal.
	var req ipc.ListTabsReqPayload
	if len(msg.Payload) > 0 {
		_ = msg.DecodePayload(&req)
	}
	activeTab, tabs, panesByTab, _, _ := d.session.SnapshotState()

	var tabInfos []ipc.TabInfo
	for _, tab := range tabs {
		if req.ProjectID != "" && tab.ProjectID != req.ProjectID {
			continue
		}
		tabInfos = append(tabInfos, ipc.TabInfo{
			ID:        tab.ID,
			Name:      tab.Name,
			Color:     tab.Color,
			PaneCount: len(panesByTab[tab.ID]),
			Active:    tab.ID == activeTab,
			ProjectID: tab.ProjectID,
		})
	}

	respondTo(conn, msg.ID, ipc.MsgListTabsResp, ipc.ListTabsRespPayload{
		Tabs: tabInfos,
	})
}

func (d *Daemon) handleDestroyPaneReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.DestroyPaneReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleDestroyPaneReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgDestroyPaneResp, ipc.DestroyPaneRespPayload{})
		return
	}
	// Mirror handleDestroyPane's PaneID validation so this MCP-facing path
	// is also defended against path-traversal payloads.
	if !isValidHexID(req.PaneID, "pane-") {
		log.Printf("handleDestroyPaneReq: rejected malformed PaneID %q", req.PaneID)
		respondTo(conn, msg.ID, ipc.MsgDestroyPaneResp, ipc.DestroyPaneRespPayload{})
		return
	}

	pane := d.session.Pane(req.PaneID)
	if pane == nil {
		respondTo(conn, msg.ID, ipc.MsgDestroyPaneResp, ipc.DestroyPaneRespPayload{})
		return
	}
	d.highlightPane(pane.ID)
	var worktrees []string
	var closeOpts branchDeleteOpts
	if req.RemoveWorktree {
		// Captured before DestroyPane, which takes the pane (and with it the
		// only record of its worktree) out of the session maps.
		worktrees = ownedWorktreePaths([]*Pane{pane})
		closeOpts = branchOpts(false, nil, []*Pane{pane})
		closeOpts.Unattended = d.closeUnattended(conn)
	}

	// Captured BEFORE DestroyPane, which takes the pane out of the session
	// maps, but emitted only AFTER it succeeds: this handler answers
	// Success:false on the error path below, and a card claiming a pane closed
	// when it did not is worse than no card. notifyPaneDestroyed reads the name
	// itself, so the fact is captured by holding the pointer.
	//
	// The actor comes from the connection's declared role, not from which
	// handler ran. Any IPC client can send MsgDestroyPaneReq, so labelling
	// every caller of this handler "mcp" would put an agent's name on a close
	// the agent did not perform — handlePaneInput already resolves it this way.
	closedBy := "user"
	if d.hellos.roleOf(conn) == "bridge" {
		closedBy = "mcp"
	}

	// Same cleanup as handleDestroyPane: spool file, ingester state, and
	// persisted session-id files before the pane disappears.
	d.cleanupPaneArtifacts(req.PaneID)

	tabID := pane.CurrentTabID()
	if err := d.session.DestroyPane(req.PaneID); err != nil {
		log.Printf("handleDestroyPaneReq: %v", err)
		respondTo(conn, msg.ID, ipc.MsgDestroyPaneResp, ipc.DestroyPaneRespPayload{})
		return
	}
	d.notifyPaneDestroyed(pane, closedBy)

	// Closing the last normal pane closes the tab. Delegates to closeTabIfEmpty
	// (shared with handleDestroyPane) so overlay-pane accounting and recovery
	// are identical on both paths.
	d.closeTabIfEmpty(conn, tabID)

	d.broadcastState()
	d.requestSnapshot()

	// The container goes with the pane on THIS path too. It is easy to miss
	// because this handler shares no funnel with handleDestroyPane, and
	// missing it leaks a running container plus a permanent alternates line
	// in the user's repository — which makes every git command there fail
	// once its object store is eventually removed. MCP destroy_pane is an
	// ordinary way to close a pane, not an edge case. A requested worktree
	// removal follows it, gated on the container being gone.
	// No branch deletes on this path: the MCP tool and the browser offer the
	// worktree removal only, and DestroyPaneReqPayload carries no branch flag.
	d.teardownAfterDestroy(req.PaneID, worktrees, closeOpts)

	respondTo(conn, msg.ID, ipc.MsgDestroyPaneResp, ipc.DestroyPaneRespPayload{
		Success: true,
	})
}

func (d *Daemon) handleSetActivePane(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.SetActivePanePayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleSetActivePane: decode: %v", err)
		return
	}

	// Verify pane exists
	pane := d.session.Pane(req.PaneID)
	if pane == nil {
		log.Printf("handleSetActivePane: pane not found: %s", req.PaneID)
		return
	}
	d.ensurePaneSpawned(pane)

	// Switch to the pane's tab
	d.session.SwitchTab(pane.CurrentTabID())

	// Focus reaches ONE client — req.Client, or the implicit target — never
	// every attached TUI: a second TUI looking at something else must not
	// have its focus yanked by a command aimed at the first. A headless
	// daemon (nobody attached) has nothing to focus, so this send is
	// nil-guarded rather than answered with a broadcast; the tab still
	// switches for whoever attaches next.
	if target := d.targetConn(req.Client); target != nil {
		if focus, err := ipc.NewMessage(ipc.MsgSetActivePane, ipc.SetActivePanePayload{
			PaneID: req.PaneID,
		}); err == nil {
			target.Send(focus)
		}
	} else if req.Client != "" {
		log.Printf("set_active_pane: no attached client %q; dropping the focus frame", req.Client)
	}

	d.broadcastState()
	d.requestSnapshot()
}

// Notification center handlers

func (d *Daemon) handleDismissEvent(msg *ipc.Message) {
	var payload ipc.DismissEventPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return
	}
	if payload.EventID == "" {
		d.events.DismissAll()
	} else {
		d.events.Dismiss(payload.EventID)
	}
	// Every attached client's sidebar is showing the same event(s); without
	// this a card dismissed in one TUI keeps sitting in a second one until
	// something else happens to refresh it.
	if dismissed, err := ipc.NewMessage(ipc.MsgEventDismissed, ipc.EventDismissedPayload{
		EventID: payload.EventID,
	}); err == nil {
		d.broadcast(dismissed)
	}
}

func (d *Daemon) handleGetNotificationsReq(conn *ipc.Conn, msg *ipc.Message) {
	events := d.events.Events()
	var payloads []ipc.PaneEventPayload
	for _, e := range events {
		payloads = append(payloads, toPaneEventPayload(e))
	}
	respondTo(conn, msg.ID, ipc.MsgGetNotificationsResp, ipc.GetNotificationsRespPayload{
		Events: payloads,
	})
}

// The conn's parked-request slot for a watch is the registered watcher itself
// (see admitParked): every way out removes the watcher before answering.
func (d *Daemon) handleWatchNotificationsReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.WatchNotificationsReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		log.Printf("handleWatchNotificationsReq: decode: %v", err)
		respondTo(conn, msg.ID, ipc.MsgWatchNotificationsResp, ipc.WatchNotificationsRespPayload{Timeout: true})
		return
	}

	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 60000 // 60s default
	}
	if timeoutMs > 300000 {
		timeoutMs = 300000 // 5 min max
	}

	paneFilter := make(map[string]bool)
	for _, id := range req.PaneIDs {
		paneFilter[id] = true
	}

	// since_timestamp short-circuit: scan the existing queue for any event
	// newer than the marker that also matches the pane filter. If one
	// exists, return it without ever registering a watcher. This closes the
	// race-on-registration window — events fired between the agent's prior
	// action and this watch call would otherwise be lost.
	if req.SinceTimestamp > 0 {
		if catchup := d.findEventSince(req.SinceTimestamp, paneFilter); catchup != nil {
			payload := toPaneEventPayload(*catchup)
			respondTo(conn, msg.ID, ipc.MsgWatchNotificationsResp, ipc.WatchNotificationsRespPayload{
				Event: &payload,
			})
			return
		}
	}

	// Remove any existing watcher for this connection (limit 1 per connection)
	d.events.RemoveWatchersByConn(conn)

	watcher := &connWatcher{
		conn:    conn,
		paneIDs: paneFilter,
		ch:      make(chan *PaneEvent, 1),
	}
	d.events.AddWatcher(watcher)

	// Block in goroutine — respond when event fires or timeout
	go func() {
		timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
		defer timer.Stop()

		select {
		case evt, ok := <-watcher.ch:
			if !ok {
				return // connection closed
			}
			payload := toPaneEventPayload(*evt)
			respondTo(conn, msg.ID, ipc.MsgWatchNotificationsResp, ipc.WatchNotificationsRespPayload{
				Event: &payload,
			})
		case <-timer.C:
			d.events.RemoveWatcher(watcher)
			respondTo(conn, msg.ID, ipc.MsgWatchNotificationsResp, ipc.WatchNotificationsRespPayload{
				Timeout: true,
			})
		case <-d.shutdown:
			d.events.RemoveWatcher(watcher)
		}
	}()
}

// handleSubscribe narrows what this connection is broadcast. Today the only
// stream that can be declined is live pane output — the MCP bridge decodes
// every frame of it only to discard it, and a workspace with many bridges
// attached multiplies one verbose pane's output by the connection count.
//
// An omitted field leaves that stream as it is, so the message stays
// extensible; a client that never sends it at all is fully subscribed.
func (d *Daemon) handleSubscribe(conn *ipc.Conn, msg *ipc.Message) {
	var p ipc.SubscribePayload
	if err := msg.DecodePayload(&p); err != nil {
		// Debug, not Warn: the sender controls how often this fires, so a
		// hostile client could otherwise drive log rotation from a malformed
		// payload alone.
		logger.Debug("ipc: bad subscribe payload: %v", err)
		return
	}
	if p.PaneOutput != nil {
		// Log only on an actual change. Any process that can open the socket
		// can loop this message, and an unconditional line here would be the
		// one per-message Info in the daemon — enough to churn quild.log
		// through its rotation and evict diagnostic history, which is the
		// forensic half of a DoS even though the disk is bounded. internal/ipc
		// gates its own repeat-warnings with a CAS for the same reason.
		if conn.PaneOutputWanted() != *p.PaneOutput {
			conn.SetPaneOutputWanted(*p.PaneOutput)
			logger.Info("ipc: client set pane_output subscription = %v", *p.PaneOutput)
		}
	}
}

func (d *Daemon) handleMemoryReportReq(conn *ipc.Conn, msg *ipc.Message) {
	snap := d.memReport.Latest()
	resp := ipc.MemoryReportRespPayload{}
	if snap != nil {
		resp.SnapshotAt = snap.At.UnixNano()
		resp.Total = snap.Total
		resp.Panes = make([]ipc.PaneMemInfo, len(snap.Panes))
		for i, p := range snap.Panes {
			resp.Panes[i] = ipc.PaneMemInfo{
				PaneID:      p.PaneID,
				TabID:       p.TabID,
				GoHeapBytes: p.GoHeapBytes,
				PTYRSSBytes: p.PTYRSSBytes,
				TotalBytes:  p.Total,
			}
		}
	}
	// Embed the current tab list so MCP callers don't need a second
	// MsgListTabsReq round-trip just to map tab IDs to human names.
	activeTab, tabs, panesByTab, _, _ := d.session.SnapshotState()
	resp.Tabs = make([]ipc.TabInfo, 0, len(tabs))
	for _, tab := range tabs {
		resp.Tabs = append(resp.Tabs, ipc.TabInfo{
			ID:        tab.ID,
			Name:      tab.Name,
			Color:     tab.Color,
			PaneCount: len(panesByTab[tab.ID]),
			Active:    tab.ID == activeTab,
		})
	}
	respondTo(conn, msg.ID, ipc.MsgMemoryReportResp, resp)
}

// historyPreviewBytes caps each list row's flattened preview. The TUI renders
// one row per entry and truncates to the dialog's cell width, so this only has
// to comfortably exceed the widest row a terminal can show — 512 bytes covers
// ~500 columns of ASCII and ~170 of 3-byte UTF-8, while keeping the response
// for a full 200-entry ring around 100 KB rather than unbounded.
const historyPreviewBytes = 512

// handlePaneHistoryReq serves the per-pane input-history preview list, newest
// first. It compacts the file to the ring cap before reading so the on-disk
// history never grows unbounded.
func (d *Daemon) handlePaneHistoryReq(conn *ipc.Conn, msg *ipc.Message) {
	var p ipc.PaneHistoryReqPayload
	if err := msg.DecodePayload(&p); err != nil {
		d.replyError(conn, msg, ipc.ErrCodeBadPayload, err.Error())
		return
	}
	resp := ipc.PaneHistoryRespPayload{PaneID: p.PaneID}
	if !isValidHexID(p.PaneID, "pane-") {
		respondTo(conn, msg.ID, ipc.MsgPaneHistoryResp, resp)
		return
	}
	dir := config.QuilDir()
	if err := panehistory.Compact(dir, p.PaneID, panehistory.MaxEntries); err != nil {
		log.Printf("history compact pane %s: %v", p.PaneID, err)
	}
	entries, err := panehistory.Read(dir, p.PaneID)
	if err != nil {
		log.Printf("history read pane %s: %v", p.PaneID, err)
	}
	for i := len(entries) - 1; i >= 0; i-- { // newest first
		e := entries[i]
		resp.Entries = append(resp.Entries, ipc.HistoryEntryMeta{
			TsMs:    e.TsMs,
			Preview: panehistory.PreviewLine(e.Text, historyPreviewBytes),
		})
	}
	respondTo(conn, msg.ID, ipc.MsgPaneHistoryResp, resp)
}

// handlePaneHistoryEntryReq serves one history entry's full text, looked up by
// its TsMs id. Found=false when no entry matches.
func (d *Daemon) handlePaneHistoryEntryReq(conn *ipc.Conn, msg *ipc.Message) {
	var p ipc.PaneHistoryEntryReqPayload
	if err := msg.DecodePayload(&p); err != nil {
		d.replyError(conn, msg, ipc.ErrCodeBadPayload, err.Error())
		return
	}
	resp := ipc.PaneHistoryEntryRespPayload{PaneID: p.PaneID, TsMs: p.TsMs}
	if !isValidHexID(p.PaneID, "pane-") {
		respondTo(conn, msg.ID, ipc.MsgPaneHistoryEntryResp, resp)
		return
	}
	entries, err := panehistory.Read(config.QuilDir(), p.PaneID)
	if err != nil {
		log.Printf("history read pane %s: %v", p.PaneID, err)
	}
	for _, e := range entries {
		if e.TsMs == p.TsMs {
			resp.Text = e.Text
			resp.Found = true
			break
		}
	}
	respondTo(conn, msg.ID, ipc.MsgPaneHistoryEntryResp, resp)
}

// instanceArgsNameSession reports whether a pane's own arguments already say
// which session it is joining.
//
// When they do, the plugin's persistence arguments must not be appended: every
// agent here treats "mint this id" and "attach to that id" as contradictory,
// and passing both is not a valid invocation of any of them.
//
// A bare value is not enough — `--resume` takes an id as a separate word, and
// codex spells it as a positional subcommand — so the check is on the flag
// names plus codex's verb in first position.
func instanceArgsNameSession(agent string, args []string) bool {
	flags := sessionFlagsFor(agent)
	for i, a := range args {
		// codex spells it as a positional subcommand, never later in the line.
		if a == "resume" {
			if i == 0 {
				return true
			}
			continue
		}
		// `--resume=<id>` is the same flag as `--resume <id>`.
		if flags[flagName(a)] {
			return true
		}
	}
	return false
}

// sessionFlagTakesValue reports whether a session flag is followed by an id.
// --continue and -c name no session; the rest do.
func sessionFlagTakesValue(flag string) bool {
	switch flag {
	case "--continue", "-c":
		return false
	default:
		return true
	}
}

// stripSessionArgs removes a session selector and its id, leaving every other
// argument in place. Selectors are resolved PER AGENT: `-c` is claude's
// --continue and codex's config override, and stripping the latter would
// discard the flag while leaving its value as a stray positional.
//
// A value is consumed only when it does not itself look like a flag, so a
// malformed `--resume --chrome` loses the dangling --resume and keeps the
// toggle rather than swallowing it.
func stripSessionArgs(agent string, args []string) []string {
	// codex spells it as a subcommand, and its arguments need a parse of
	// their own: see stripCodexResume.
	if len(args) > 0 && args[0] == "resume" {
		return stripCodexResume(args[1:])
	}
	flags := sessionFlagsFor(agent)
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		takesValue := false
		switch {
		case a == "resume":
			out = append(out, a)
			continue
		case flags[flagName(a)]:
			// `--resume=<id>` carries its value in the same token, so there is
			// no following word to consume.
			takesValue = a == flagName(a) && sessionFlagTakesValue(a)
		default:
			out = append(out, a)
			continue
		}
		if takesValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
		}
	}
	return out
}

// codexResumeOnly are the flags codex's `resume` subcommand has and the top
// level does not (ResumeCommand in codex-rs/cli/src/main.rs). Left behind
// they land in front of the `resume <id>` a caller appends, and codex refuses
// the whole command.
var codexResumeOnly = setOf("--last", "--all", "--include-non-interactive")

// codexValueFlags are the codex flags that take their value as the NEXT word:
// TuiCli and its shared options, `-c`, the feature toggles and the remote
// options (MultitoolCli, codex-rs/cli/src/main.rs). Knowing them is what tells
// a flag's value apart from a positional, which the strip drops — an unlisted
// value flag loses its value and takes the appended `resume` as one.
var codexValueFlags = setOf(
	"-m", "--model", "-p", "--profile", "-s", "--sandbox",
	"-a", "--ask-for-approval", "-C", "--cd", "--add-dir",
	"-c", "--config", "--local-provider", "--enable", "--disable",
	"--remote", "--remote-auth-token-env",
)

// codexPromptFlags attach files to the initial prompt and take one or more
// values (`num_args = 1..`): every following word that is not a flag belongs
// to them, as clap reads it. They are DROPPED with their values, for two
// reasons. They belong to the prompt, which the strip drops. And kept, the
// greedy value list would swallow the `resume <id>` the caller appends
// (`codex -i a.png resume <id>` reads `resume` and the id as image paths).
var codexPromptFlags = setOf("-i", "--image")

// stripCodexResume removes `resume`, its own selectors and every positional
// (the session id and any prompt) from the subcommand's arguments wherever
// they appear, keeping every other option with its value, in order.
// `resume <id> --all` and `resume --model m --last` are both valid codex
// commands, so an adjacent-only rule left a resume-only flag behind.
//
// The prompt goes too, deliberately. It was the first message of the
// conversation the pane now reopens: kept, it would be sent into that
// conversation again on every restart. It also cannot stay where it was —
// the caller appends `resume <id>` AFTER what is returned, so a kept prompt
// would sit in front of the subcommand, and one after `--` (`-- --help`)
// would be read there as a flag. After `--` everything is positional, as in
// clap, so all of it goes.
func stripCodexResume(rest []string) []string {
	out := make([]string, 0, len(rest))
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--":
			return out
		case codexResumeOnly[a]:
			// dropped
		case codexPromptFlags[flagName(a)]:
			// dropped with its values (`-i=a.png` carries its first one)
			for i+1 < len(rest) && rest[i+1] != "--" && !strings.HasPrefix(rest[i+1], "-") {
				i++
			}
		case strings.HasPrefix(a, "-"):
			out = append(out, a)
			if codexValueFlags[a] && i+1 < len(rest) {
				i++
				out = append(out, rest[i])
			}
		default:
			// the old session id, or a prompt
		}
	}
	return out
}

// splitSourceCWD is the folder a split opens in when the request names the
// pane it was split from and picks no folder of its own: that pane's live
// directory (tmux's rule — a new pane starts where the one you split from
// is). fromPane is false when the request picked a folder, is an overlay,
// names no pane, or names one that is gone or in another tab; the caller
// then falls back as it always did.
//
// A SANDBOX pane answers fromPane with no folder. Its CWD is the directory
// the agent reported from inside the cage, which the TUI relays through
// update_pane for every pane: a container path that also exists on the host
// (/tmp) would pass the caller's host-existence check and open the new host
// pane somewhere unrelated (PR #275 review, M-1). The caller's fallback for
// an empty folder is the project root, the right answer for a pane whose
// cage is rooted there.
func (d *Daemon) splitSourceCWD(payload ipc.CreatePanePayload) (cwd string, fromPane bool) {
	if payload.CWD != "" || payload.Overlay || payload.FromPaneID == "" {
		return "", false
	}
	pane := d.session.Pane(payload.FromPaneID)
	if pane == nil || pane.CurrentTabID() != payload.TabID {
		return "", false
	}
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	if pane.SandboxImage != "" || pane.SandboxBackend != "" {
		return "", true
	}
	return pane.CWD, true
}
