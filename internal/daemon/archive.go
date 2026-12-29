package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/artyomsv/quil/internal/archive"
	"github.com/artyomsv/quil/internal/claudesessions"
	"github.com/artyomsv/quil/internal/codexhook"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/fsync"
	"github.com/artyomsv/quil/internal/hookevents"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/panehistory"
	"github.com/artyomsv/quil/internal/persist"
	"github.com/artyomsv/quil/internal/plugin"
	apty "github.com/artyomsv/quil/internal/pty"
)

// Session archive: close an agent pane but keep its session, and open it again
// later (docs/roadmap/session-sync.md, phase 1).
//
// A restore rebuilds the pane under its OLD id, through savedPane, exactly as
// a daemon restart does. That is what keeps the pane's note, input history and
// session record attached to it with no translation.
//
// Every handler answers from a worker goroutine: they copy and hash session
// files, and an archive waits for the agent to exit.

const (
	archiveTitleBytes = 120
	archiveTabRunes   = 24
	errArchiveBusy    = "another archive action is still running; try again in a moment"
)

var (
	// archiveOpTimeout bounds one change of the archive, archiveListTimeout one
	// listing. Both also end with the daemon. A disk call that never returns
	// cannot be cancelled; see holdArchiveSlot for what happens to its slot.
	archiveOpTimeout   = 10 * time.Minute
	archiveListTimeout = 5 * time.Second
	archiveSlotGrace   = 5 * time.Second
	// archiveResumeSettle is how long a restored agent must live before the
	// restore counts as done. One that cannot find its session exits at once.
	archiveResumeSettle = 2 * time.Second
	// archiveConfirmPoll is how often removeWhenResumed looks.
	archiveConfirmPoll = time.Second
)

// archiveFlush is a seam for tests: a disk that cannot flush a directory.
var archiveFlush = fsync.Up

// maxArchiveStuck bounds the workers parked in dead disk calls.
const maxArchiveStuck = 3

// archiveStopTimeout bounds the wait for a stopped agent. Close has no
// deadline of its own, and the copy must not start while the agent can write.
var archiveStopTimeout = 10 * time.Second

// archiveStore is the archive for the work that ctx belongs to.
func (d *Daemon) archiveStore(ctx context.Context) *archive.Store {
	s := archive.NewStore(config.ArchiveDir())
	s.Commit = func() error { return commitArchive(ctx) }
	s.Flush = archiveFlush
	return s
}

// archiveCommitKey is the context key of the commit func of holdArchiveSlot.
type archiveCommitKey struct{}

// commitArchive claims the slot for good: from here on the work may change what
// others see. It fails when the work is out of time.
func commitArchive(ctx context.Context) error {
	if commit, ok := ctx.Value(archiveCommitKey{}).(func() error); ok {
		return commit()
	}
	return ctx.Err()
}

// runArchiveOp runs f on a worker while it holds the daemon's one slot for
// changing the archive, or reports false when the slot is taken.
func (d *Daemon) runArchiveOp(f func(context.Context)) bool {
	if d.archiveStuck.Load() >= maxArchiveStuck || !d.archiveBusy.CompareAndSwap(false, true) {
		return false
	}
	d.goCreateWorker(func() {
		ctx, cancel := d.archiveContext(archiveOpTimeout)
		defer cancel()
		ctx, release := d.holdArchiveSlot(ctx, &d.archiveBusy)
		defer release()
		f(ctx)
	})
	return true
}

// holdArchiveSlot returns the release of a slot already taken, and ctx with the
// means to commit (commitArchive).
//
// Work that outlives ctx by archiveSlotGrace hangs in a disk call. Before its
// commit it has only read, and written under names of its own, so the slot is
// released without it, and its commit fails when the call returns after all.
// After its commit it keeps the slot until it returns: a rename that completes
// late, beside a second writer, could take away a newer entry of the same pane,
// the only copy of a session.
func (d *Daemon) holdArchiveSlot(ctx context.Context, slot *atomic.Bool) (_ context.Context, release func()) {
	var mu sync.Mutex
	committed, finished, abandoned := false, false, false
	done := make(chan struct{})
	grace := archiveSlotGrace
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			mu.Lock()
			defer mu.Unlock()
			switch {
			case finished:
			case committed:
				log.Printf("archive: a change hangs in a disk call; other changes wait for it")
			default:
				abandoned = true
				d.archiveStuck.Add(1)
				slot.Store(false)
				log.Printf("archive: a disk call does not return; its slot is free again")
			}
		}
	}()
	commit := func() error {
		mu.Lock()
		defer mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		committed = true
		return nil
	}
	return context.WithValue(ctx, archiveCommitKey{}, commit), func() {
		mu.Lock()
		defer mu.Unlock()
		finished = true
		close(done)
		if abandoned {
			d.archiveStuck.Add(-1)
		} else {
			slot.Store(false)
		}
	}
}

// archiveContext ends after limit, or when the daemon stops.
func (d *Daemon) archiveContext(limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	go func() {
		select {
		case <-d.shutdown:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// recoverArchive puts back an entry that a crash left half replaced. A listing
// waits for it (archiveReady), or it could miss that entry. Call it once,
// before the server accepts requests.
func (d *Daemon) recoverArchive() {
	ready := make(chan struct{})
	d.archiveReady = ready
	d.runArchiveOp(func(ctx context.Context) {
		defer close(ready)
		d.archiveStore(ctx).Recover(ctx)
	})
}

func (d *Daemon) handleArchivePaneReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.ArchivePaneReqPayload
	resp := ipc.ArchivePaneRespPayload{}
	answer := func() { respondTo(conn, msg.ID, ipc.MsgArchivePaneResp, resp) }
	if err := msg.DecodePayload(&req); err != nil || !isValidHexID(req.PaneID, "pane-") {
		resp.Error = "invalid request"
		answer()
		return
	}
	resp.PaneID = req.PaneID
	if !d.runArchiveOp(func(ctx context.Context) {
		notice, err := d.archivePane(ctx, req.PaneID, req.StopUnknown)
		if err != nil {
			log.Printf("archive pane %s: %v", req.PaneID, err)
			resp.Error = err.Error()
			resp.WorkUnknown = errors.Is(err, errWorkUnknown)
		}
		resp.Notice = notice
		answer()
	}) {
		resp.Error = errArchiveBusy
		answer()
	}
}

// archivedSource is the session an archive is about to store.
type archivedSource struct {
	agent, sessionID string
	transcript       archive.Place
}

// errWorkUnknown: no hook ever said whether this agent works. That is ordinary
// after a restart, and permanent with hook notifications off.
var errWorkUnknown = errors.New("Quil cannot see whether the agent is working")

// archivePane stops the pane's agent, stores its session, closes the pane, and
// deletes the originals last: only when the stored copy was read back and the
// workspace without the pane is on the disk. Any failure before the pane closes
// leaves the pane and every file in place.
func (d *Daemon) archivePane(ctx context.Context, paneID string, stopUnknown bool) (notice string, err error) {
	pane := d.session.Pane(paneID)
	if pane == nil {
		return "", errors.New("the pane is gone")
	}
	src, err := d.archivableSession(pane)
	if err != nil {
		return "", err
	}
	if err := privateArchiveDir(); err != nil {
		return "", err
	}
	stopped, err := d.beginArchive(pane, stopUnknown)
	if err != nil {
		return "", err
	}
	// Every return below that keeps the pane goes through here.
	fail := func(err error) (string, error) {
		pane.PluginMu.Lock()
		pane.archiving = false
		if stopped {
			pane.SpawnError = "archive failed, the session is kept: " + err.Error()
		}
		pane.PluginMu.Unlock()
		if stopped {
			d.broadcastState()
		}
		return "", err
	}
	if exited := d.stopForArchive(pane); exited != nil {
		// The agent still runs and can still write. The pane stays reserved
		// until it exits, so neither a retry nor a restart starts beside it.
		err := errors.New("the agent did not stop in time")
		pane.PluginMu.Lock()
		pane.SpawnError = "archive failed, the session is kept: " + err.Error() + "; Quil still waits for it to exit"
		pane.PluginMu.Unlock()
		d.broadcastState()
		go func() {
			<-exited
			_, _ = fail(err)
		}()
		return "", err
	}
	// Read again: the agent can have moved to another session (/clear) between
	// the first look and its stop.
	if src, err = d.archivableSession(pane); err != nil {
		return fail(err)
	}

	sources, err := archive.Sources(src.transcript)
	if err != nil {
		return fail(fmt.Errorf("read the session: %w", err))
	}
	history := historyPlace(paneID)
	if fi, err := os.Lstat(history.Path()); err == nil && fi.Mode().IsRegular() {
		sources = append(sources, archive.Source{Place: history, Name: archive.HistoryName})
	}
	entry, err := d.archiveEntry(pane, src)
	if err != nil {
		return fail(err)
	}
	entry, err = d.archiveStore(ctx).Put(ctx, entry, sources)
	notDurable := errors.Is(err, archive.ErrNotDurable)
	if err != nil && !notDurable {
		return fail(err)
	}

	pane.PluginMu.Lock()
	d.rememberArchivedGen(paneID, pane.ptyGen)
	pane.PluginMu.Unlock()
	tabID := pane.CurrentTabID()
	d.notifyPaneDestroyed(pane, "archive")
	if err := d.session.DestroyPane(paneID); err != nil && !errors.Is(err, ErrPaneNotFound) {
		log.Printf("archive pane %s: close: %v", paneID, err)
	}
	d.cleanupPaneRuntime(paneID)
	d.closeTabIfEmpty(nil, tabID)
	d.broadcastState()
	d.requestSnapshot()
	log.Printf("pane archived: %s (%s, %d files, %d bytes)", paneID, src.agent, len(entry.Files), entry.Size())

	// The archive is complete and the pane is gone, so nothing below fails the
	// request. A workspace on the disk that still names the pane needs the
	// originals: a crash would bring the pane back without its session.
	saved := d.saveWorkspaceNow()
	if notDurable {
		log.Printf("archive pane %s: %v; the original files are kept", paneID, errors.Join(err, saved))
		return "Archived. The original session file is kept: this disk cannot confirm that the copy is safe.", nil
	}
	if err := saved; err != nil {
		log.Printf("archive pane %s: save the workspace: %v", paneID, err)
		return "Archived. The workspace was not saved, so the original session file is kept.", nil
	}
	if err := ctx.Err(); err != nil {
		// Out of time: keep more rather than less.
		log.Printf("archive pane %s: %v; the original files are kept", paneID, err)
		return "Archived. The original session file is kept.", nil
	}
	d.removeSessionRecords(paneID)
	if err := archive.RemoveOriginals(ctx, entry, sources); err != nil {
		log.Printf("archive pane %s: %v", paneID, err)
		if errors.Is(err, archive.ErrCannotCheck) {
			return "Archived. The original session file is kept: this system cannot tell whether another program has it open.", nil
		}
		if errors.Is(err, archive.ErrInUse) {
			return "Archived. The original session file is kept: another program can have it open.", nil
		}
		return "Archived. An original session file could not be removed.", nil
	}
	return "", nil
}

// privateArchiveDir creates the archive directory for this account only. On
// Windows a new directory inherits the access list of QUIL_HOME, which can be
// a shared folder that ProtectDir refused to change.
func privateArchiveDir() error {
	dir := config.ArchiveDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := ipc.ProtectDir(dir); err != nil {
		return fmt.Errorf("protect the archive folder: %w", err)
	}
	if warning, err := ipc.DirAccessWarning(dir); err != nil {
		return fmt.Errorf("check the archive folder: %w", err)
	} else if warning != "" {
		return errors.New("the archive folder is open to other accounts: " + warning)
	}
	return nil
}

// historyPlace is the pane's input history file.
func historyPlace(paneID string) archive.Place {
	p := panehistory.Path(config.QuilDir(), paneID)
	return archive.Place{
		Root: config.QuilDir(),
		Rel:  filepath.Join(filepath.Base(filepath.Dir(p)), filepath.Base(p)),
	}
}

// rememberArchivedGen keeps the PTY run number of an archived pane, so the pane
// that comes back under the same id does not start at 1 again: the old child's
// output stream can still be finishing, and it is matched by id and number.
func (d *Daemon) rememberArchivedGen(paneID string, gen uint64) {
	d.archivedGenMu.Lock()
	defer d.archivedGenMu.Unlock()
	if d.archivedGens == nil {
		d.archivedGens = map[string]uint64{}
	}
	d.archivedGens[paneID] = gen
}

// nextArchivedGen is the run number a restored pane starts after. It moves with
// every attempt: the child of a failed restore can still be closing while the
// next one starts, and the two must not share a number.
func (d *Daemon) nextArchivedGen(paneID string) uint64 {
	d.archivedGenMu.Lock()
	defer d.archivedGenMu.Unlock()
	if d.archivedGens == nil {
		d.archivedGens = map[string]uint64{}
	}
	gen := d.archivedGens[paneID]
	d.archivedGens[paneID] = gen + 1
	return gen
}

// agentHome is the agent's own config directory on this machine, or "" when it
// is not known. A plugin's env list wins over the daemon's environment, because
// that is the order the pane's child gets them in.
func (d *Daemon) agentHome(agent string) string {
	home := ""
	switch {
	case d.usesClaudeSessions(agent):
		home = claudesessions.ConfigDir()
		if v, ok := d.pluginEnv(agent, claudesessions.ConfigDirEnv); ok {
			home = claudesessions.ConfigDirFrom(v)
		}
	case agent == plugin.CodexPluginName:
		home = hostCodexHomeFn()
		if v, ok := d.pluginEnv(agent, "CODEX_HOME"); ok && v != "" {
			home = v
		}
	}
	if home == "" {
		return ""
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		return ""
	}
	return abs
}

// pluginEnv reads key from the agent plugin's env list; the last one wins, as
// it does for the child.
func (d *Daemon) pluginEnv(agent, key string) (value string, ok bool) {
	p := d.registry.Get(agent)
	if p == nil {
		return "", false
	}
	for _, kv := range p.Command.Env {
		if k, v, found := strings.Cut(kv, "="); found && k == key {
			value, ok = v, true
		}
	}
	return value, ok
}

// agentSessionRoot is the directory in which agent keeps every session file on
// this machine, or "" when it is not known.
func (d *Daemon) agentSessionRoot(agent string) string {
	home := d.agentHome(agent)
	switch {
	case home == "":
		return ""
	case agent == plugin.CodexPluginName:
		return filepath.Join(home, "sessions")
	}
	return filepath.Join(home, "projects")
}

// placeIn expresses path relative to root. Links are resolved first, so a file
// that only a link brings under root is outside.
func placeIn(root, path string) (archive.Place, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return archive.Place{}, err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return archive.Place{}, err
	}
	rel, err := filepath.Rel(realRoot, filepath.Join(dir, filepath.Base(path)))
	if err != nil || !filepath.IsLocal(rel) {
		return archive.Place{}, errOutsideSessions
	}
	return archive.Place{Root: realRoot, Rel: rel}, nil
}

var errOutsideSessions = errors.New("the session file is outside the agent's own folder")

// archivableSession names the pane's own session and its file, or says why the
// pane cannot be archived. It changes nothing.
func (d *Daemon) archivableSession(pane *Pane) (archivedSource, error) {
	pane.PluginMu.Lock()
	typ, cwd := pane.Type, pane.CWD
	overlay, preparing, fixing := pane.Overlay, pane.PreparingWorktree, pane.FixLabel
	sandboxed := pane.SandboxImage != "" || pane.SandboxBackend != ""
	pane.PluginMu.Unlock()
	typ, prefixed := splitSandboxType(typ)
	switch {
	case overlay:
		return archivedSource{}, errors.New("an overlay pane cannot be archived")
	case sandboxed || prefixed:
		return archivedSource{}, errors.New("a sandbox pane cannot be archived yet")
	case preparing != "":
		return archivedSource{}, errors.New("the pane is still creating its worktree")
	case fixing != "":
		return archivedSource{}, errors.New("the pane is running a fix")
	}

	src := archivedSource{agent: typ}
	path := ""
	switch {
	case d.usesClaudeSessions(typ):
		// The first candidate only. A later one is an OLDER session of this
		// pane, and storing that in place of the current one would lose it.
		cands, _ := claudeResumeCandidates(pane)
		if len(cands) > 0 {
			c := cands[0]
			src.sessionID, path = c.id, c.transcript
			// A recorded path stands unless it is proven wrong: a slow disk
			// that did not answer the probe proves nothing.
			if c.state == candidateMissing || filepath.Base(path) != c.id+".jsonl" {
				path = claudesessions.TranscriptPathIn(d.agentHome(typ), cwd, c.id)
			}
		}
	case typ == plugin.CodexPluginName:
		if rec, err := readCodexSessionFn(pane.ID); err == nil && codexhook.IsValidSessionID(rec.ID) {
			src.sessionID, path = rec.ID, rec.TranscriptPath
		}
	default:
		return archivedSource{}, errors.New("only Claude Code and Codex panes can be archived")
	}
	if src.sessionID == "" {
		return archivedSource{}, errors.New("this pane has no saved session yet")
	}
	// The path comes from a file the pane's own child wrote, and the file it
	// names is deleted in the end: it must be named after the session and be in
	// the directory where this agent keeps its sessions.
	if !filepath.IsAbs(path) || !strings.HasSuffix(filepath.Base(path), src.sessionID+".jsonl") {
		return archivedSource{}, errors.New("the session file of this pane is not known")
	}
	place, err := placeIn(d.agentSessionRoot(typ), path)
	if errors.Is(err, errOutsideSessions) {
		return archivedSource{}, err
	}
	if err != nil {
		return archivedSource{}, errors.New("this pane has no saved session yet")
	}
	if fi, err := os.Lstat(place.Path()); err != nil || !fi.Mode().IsRegular() {
		return archivedSource{}, errors.New("this pane has no saved session yet")
	}
	src.transcript = place
	if holder := d.sessionHeldByOther(src.sessionID, pane.ID); holder != "" {
		return archivedSource{}, fmt.Errorf("pane %s uses the same session", holder)
	}
	return src, nil
}

// sessionHeldByOther names another pane that records session id, running or
// not: a stopped pane resumes it on its next restart.
func (d *Daemon) sessionHeldByOther(id, except string) string {
	for _, tab := range d.session.Tabs() {
		for _, p := range d.session.Panes(tab.ID) {
			if p.ID == except {
				continue
			}
			p.PluginMu.Lock()
			held := p.PluginState["session_id"] == id || p.PluginState["resume_session_id"] == id
			p.PluginMu.Unlock()
			if !held {
				if rec, err := readHookSessionFn(p.ID); err == nil && rec.ID == id {
					held = true
				} else if rec, err := readCodexSessionFn(p.ID); err == nil && rec.ID == id {
					held = true
				}
			}
			if held {
				return p.ID
			}
		}
	}
	return ""
}

// beginArchive reserves the pane: from here no restart, fix or lazy spawn
// starts a child in it. stopped reports whether a process has to be stopped.
func (d *Daemon) beginArchive(pane *Pane, stopUnknown bool) (stopped bool, err error) {
	pane.lifecycleMu.Lock()
	defer pane.lifecycleMu.Unlock()
	pane.spawnMu.Lock()
	defer pane.spawnMu.Unlock()

	pane.PluginMu.Lock()
	running := pane.PTY != nil && pane.ExitCode == nil
	hasPTY := pane.PTY != nil
	pane.PluginMu.Unlock()
	if running {
		switch state, _, _ := paneWorkState(pane); hookevents.WorkState(state) {
		case hookevents.WorkWorking:
			return false, errors.New("the agent is working; wait until it is done")
		case hookevents.WorkBlocked:
			return false, errors.New("the agent waits for your answer; answer it first")
		case hookevents.WorkUnknown:
			if !stopUnknown {
				return false, errWorkUnknown
			}
		}
	}
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	if pane.PreparingWorktree != "" || pane.FixLabel != "" || pane.archiving {
		return false, errors.New("the pane is busy; try again in a moment")
	}
	pane.archiving = true
	return hasPTY, nil
}

// stopForArchive ends the pane's process and waits for it, bounded. A process
// that outlives the wait is returned as a channel that closes when it exits.
func (d *Daemon) stopForArchive(pane *Pane) (exited <-chan struct{}) {
	pane.PluginMu.Lock()
	old := pane.PTY
	pane.PTY = nil // the stream's exit is now ignored (onPaneExitGeneration)
	pane.PluginMu.Unlock()
	if old == nil {
		return nil
	}
	done := make(chan struct{})
	go func(s apty.Session) {
		defer close(done)
		if err := s.Close(); err != nil {
			log.Printf("archive pane %s: stop: %v", pane.ID, err)
		}
		s.WaitExit()
	}(old)
	select {
	case <-done:
		return nil
	case <-time.After(archiveStopTimeout):
		return done
	}
}

// archiveEntry describes the pane as the workspace snapshot would.
func (d *Daemon) archiveEntry(pane *Pane, src archivedSource) (archive.Entry, error) {
	tab := &Tab{ID: pane.CurrentTabID(), Panes: []string{pane.ID}}
	state := d.workspaceStateFromSnapshot("", []*Tab{tab}, map[string][]*Pane{tab.ID: {pane}}, nil, "", false)
	if len(state.Panes) != 1 {
		return archive.Entry{}, errors.New("the pane has no saved form")
	}
	ps := state.Panes[0]
	saved, err := json.Marshal(ps)
	if err != nil {
		return archive.Entry{}, err
	}
	e := archive.Entry{
		ID: pane.ID, Agent: src.agent, SessionID: src.sessionID,
		Transcript: src.transcript.Path(), Rel: filepath.ToSlash(src.transcript.Rel),
		Name: ps.Name, TabName: d.closingTabName(pane), CWD: ps.CWD, Archived: time.Now(), Pane: saved,
	}
	if info, ok, _ := d.gitCache.lookup(ps.CWD); ok {
		e.Branch = info.Branch
	}
	if d.usesClaudeSessions(src.agent) {
		e.Title = claudesessions.Title(src.transcript.Path())
	}
	if hist, err := panehistory.Read(config.QuilDir(), pane.ID); err == nil && len(hist) > 0 {
		if e.Title == "" {
			e.Title = panehistory.PreviewLine(hist[0].Text, archiveTitleBytes)
		}
		e.LastPrompt = panehistory.PreviewLine(hist[len(hist)-1].Text, archiveTitleBytes)
	}
	return e, nil
}

// closingTabName is the name of the pane's tab when that tab closes with the
// pane and the user named it. A tab with other panes stays open and keeps its
// name; the names Quil gives say nothing about the session.
func (d *Daemon) closingTabName(pane *Pane) string {
	tabID := pane.CurrentTabID()
	for _, p := range d.session.Panes(tabID) {
		p.PluginMu.Lock()
		other := p != pane && !p.Overlay
		p.PluginMu.Unlock()
		if other {
			return ""
		}
	}
	switch name := d.session.TabName(tabID); name {
	case "Shell", "New Tab":
		return ""
	default:
		return name
	}
}

// handleArchiveListReq reads the manifests on a worker, one listing at a time.
// The client gets an answer in archiveListTimeout even when the disk does not.
func (d *Daemon) handleArchiveListReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.ArchiveListReqPayload
	if err := msg.DecodePayload(&req); err != nil {
		respondTo(conn, msg.ID, ipc.MsgArchiveListResp, ipc.ArchiveListRespPayload{Error: "invalid request"})
		return
	}
	if d.archiveStuck.Load() >= maxArchiveStuck || !d.archiveListing.CompareAndSwap(false, true) {
		respondTo(conn, msg.ID, ipc.MsgArchiveListResp, ipc.ArchiveListRespPayload{Error: errArchiveBusy})
		return
	}
	d.goCreateWorker(func() {
		ctx, cancel := d.archiveContext(archiveListTimeout)
		defer cancel()
		done := make(chan ipc.ArchiveListRespPayload, 1)
		_, release := d.holdArchiveSlot(ctx, &d.archiveListing)
		go func() {
			var resp ipc.ArchiveListRespPayload
			// Released ahead of the answer: the client asks for the next page
			// as soon as it has this one.
			defer func() { done <- resp }()
			defer release()
			if d.archiveReady != nil {
				select {
				case <-d.archiveReady:
				case <-ctx.Done():
					resp.Error = "the archive folder does not answer"
					return
				}
			}
			resp = d.archiveList(ctx, req.Offset)
		}()
		select {
		case resp := <-done:
			respondTo(conn, msg.ID, ipc.MsgArchiveListResp, resp)
		case <-ctx.Done():
			respondTo(conn, msg.ID, ipc.MsgArchiveListResp,
				ipc.ArchiveListRespPayload{Error: "the archive folder does not answer"})
		}
	})
}

func (d *Daemon) archiveList(ctx context.Context, offset int) ipc.ArchiveListRespPayload {
	page, more, unreadable, err := d.archiveStore(ctx).List(ctx, offset, ipc.MaxArchiveList)
	resp := ipc.ArchiveListRespPayload{Unreadable: unreadable, Truncated: more}
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	for _, e := range page {
		resp.Sessions = append(resp.Sessions, ipc.ArchivedSession{
			ID: e.ID, Rev: e.Revision(), Agent: e.Agent, Title: e.Title, LastPrompt: e.LastPrompt, Name: e.Name,
			CWD: e.CWD, Branch: e.Branch, ArchivedMs: e.Archived.UnixMilli(), SizeBytes: e.Bytes,
		})
	}
	return resp
}

func (d *Daemon) handleArchiveDeleteReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.ArchiveDeleteReqPayload
	resp := ipc.ArchiveDeleteRespPayload{}
	answer := func() { respondTo(conn, msg.ID, ipc.MsgArchiveDeleteResp, resp) }
	if err := msg.DecodePayload(&req); err != nil {
		resp.Error = "invalid request"
		answer()
		return
	}
	resp.ID = req.ID
	if !d.runArchiveOp(func(ctx context.Context) {
		if err := d.archiveStore(ctx).Remove(ctx, req.ID, req.Rev); err != nil {
			resp.Error = err.Error()
		} else {
			log.Printf("archived session deleted: %s", req.ID)
		}
		answer()
	}) {
		resp.Error = errArchiveBusy
		answer()
	}
}

func (d *Daemon) handleArchiveRestoreReq(conn *ipc.Conn, msg *ipc.Message) {
	var req ipc.ArchiveRestoreReqPayload
	resp := ipc.ArchiveRestoreRespPayload{}
	answer := func() { respondTo(conn, msg.ID, ipc.MsgArchiveRestoreResp, resp) }
	if err := msg.DecodePayload(&req); err != nil {
		resp.Error = "invalid request"
		answer()
		return
	}
	resp.ID = req.ID
	if !d.runArchiveOp(func(ctx context.Context) {
		tabID, err := d.restoreArchived(ctx, req)
		resp.TabID = tabID
		if err != nil {
			log.Printf("restore archived %s: %v", req.ID, err)
			resp.Error = err.Error()
			resp.FolderMissing = errors.Is(err, errFolderMissing)
		}
		answer()
	}) {
		resp.Error = errArchiveBusy
		answer()
	}
}

var errFolderMissing = errors.New("the folder does not exist on this machine")

// restoreArchived opens an archived session in a new tab. It never deletes the
// entry: removeWhenResumed does, once the agent has said that it opened this
// session. Until then every failure can be retried.
func (d *Daemon) restoreArchived(ctx context.Context, req ipc.ArchiveRestoreReqPayload) (tabID string, err error) {
	store := d.archiveStore(ctx)
	e, err := store.Get(req.ID)
	if err != nil {
		return "", err
	}
	if e.Revision() != req.Rev {
		return "", archive.ErrStale
	}
	if d.session.Pane(e.ID) != nil {
		return "", errors.New("this session is already open in a pane")
	}
	if holder := d.sessionHeldByOther(e.SessionID, e.ID); holder != "" {
		return "", fmt.Errorf("pane %s uses the same session", holder)
	}
	claude := d.usesClaudeSessions(e.Agent)
	if !d.registry.Availability()[e.Agent] {
		return "", fmt.Errorf("%s is not installed on this machine", e.Agent)
	}

	cwd, moved := e.CWD, req.CWD != "" && req.CWD != e.CWD
	if moved {
		cwd = req.CWD
	}
	dir := ""
	if filepath.IsAbs(cwd) {
		dir = resolveSpawnDirWithin(cwd, spawnDirProbeTimeout)
	}
	if dir == "" {
		return "", fmt.Errorf("%w: %s", errFolderMissing, cwd)
	}
	root := d.agentSessionRoot(e.Agent)
	place := archive.Place{Root: root, Rel: entryRel(e, root)}
	if moved {
		cwd = dir
		// Claude looks a session up by the folder it runs in.
		if claude {
			place.Rel = filepath.Join(claudesessions.EscapeCWD(cwd), e.SessionID+".jsonl")
		}
	}
	if root == "" || !filepath.IsLocal(place.Rel) || !strings.HasSuffix(filepath.Base(place.Rel), e.SessionID+".jsonl") {
		return "", errors.New("the archive does not name a usable session file")
	}
	transcript := place.Path()

	paneData := map[string]any{}
	if err := json.Unmarshal(e.Pane, &paneData); err != nil {
		return "", fmt.Errorf("read the archived pane: %w", err)
	}
	paneData["cwd"] = cwd
	state, _ := paneData["plugin_state"].(map[string]any)
	if state == nil {
		state = map[string]any{}
	}
	state["session_id"], state["transcript_path"] = e.SessionID, transcript
	delete(state, "resume_session_id")
	paneData["plugin_state"] = state
	delete(paneData, "marked_for_deletion")
	delete(paneData, "unseen")
	if moved {
		// The new folder is the user's own, not a worktree Quil made.
		delete(paneData, "worktree_owned")
		delete(paneData, "worktree_path")
		delete(paneData, "worktree_token")
	}

	err = store.Extract(ctx, e, place, historyPlace(e.ID))
	notDurable := errors.Is(err, archive.ErrNotDurable)
	if err != nil && !notDurable {
		return "", err
	}
	if e.Agent == plugin.CodexPluginName {
		// codexResumeTemplate reads the hook's record and nothing else.
		if err := codexhook.WritePersistedSession(config.QuilDir(), e.ID, e.SessionID, transcript); err != nil {
			return "", err
		}
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	_, before := d.recordedSession(e.Agent, e.ID)

	tab := d.session.CreateTabInProject(req.ProjectID, archiveTabName(e))
	pane := d.savedPane(e.ID, tab.ID, paneData)
	pane.ptyGen = d.nextArchivedGen(e.ID)
	if _, err = d.session.PublishPane(pane, paneSlot{TabID: tab.ID}); err == nil {
		err = d.spawnPane(pane, d.newPaneSession(pane), true)
	}
	if err == nil {
		d.session.SwitchTab(tab.ID)
		d.broadcastState()
		err = d.waitResumed(ctx, pane)
	}
	if err != nil {
		// The history and session files stay where they are: a retry finds its
		// own content there and keeps it.
		if d.session.Pane(e.ID) == pane {
			_ = d.session.DestroyPane(e.ID)
		} else {
			// Closed by someone else, maybe before the process was installed.
			releasePanes([]*Pane{pane})
		}
		d.cleanupPaneRuntime(e.ID)
		d.removeSessionRecords(e.ID)
		d.closeTabIfEmpty(nil, tab.ID)
		d.broadcastState()
		d.requestSnapshot()
		return "", fmt.Errorf("start the agent: %w", err)
	}
	d.requestSnapshot()
	log.Printf("archived session restored: %s (%s, tab=%s)", e.ID, e.Agent, tab.ID)
	if notDurable {
		log.Printf("restore archived %s: the entry is kept: this disk cannot confirm that the files are stored", e.ID)
		return tab.ID, nil
	}
	d.removeWhenResumed(pane, e, before)
	return tab.ID, nil
}

// entryRel is the session file's path inside the agent's directory. An entry
// from before Rel existed has only the absolute path.
func entryRel(e archive.Entry, root string) string {
	if e.Rel != "" || root == "" {
		return filepath.FromSlash(e.Rel)
	}
	bases := []string{root}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		bases = append(bases, resolved)
	}
	for _, base := range bases {
		if rel, err := filepath.Rel(base, e.Transcript); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return ""
}

// recordedSession is the session the pane's agent last reported through its
// SessionStart hook, and when.
func (d *Daemon) recordedSession(agent, paneID string) (id string, at time.Time) {
	if agent == plugin.CodexPluginName {
		rec, _ := readCodexSessionFn(paneID)
		return rec.ID, rec.ModTime
	}
	rec, _ := readHookSessionFn(paneID)
	return rec.ID, rec.ModTime
}

// removeWhenResumed deletes the entry once the restored agent has reported this
// session: a record written after the start (before is the one from ahead of
// it). A process that only runs proves nothing; a wrapper can still fail, or
// the agent can wait at a question. With no report the entry stays. That is
// safe: it cannot be opened twice, and archiving the pane again replaces it.
func (d *Daemon) removeWhenResumed(pane *Pane, e archive.Entry, before time.Time) {
	poll := archiveConfirmPoll
	d.archiveWatch.Add(1)
	go func() {
		defer d.archiveWatch.Done()
		tick := time.NewTicker(poll)
		defer tick.Stop()
		for {
			select {
			case <-d.shutdown:
				return
			case <-tick.C:
			}
			if d.session.Pane(e.ID) != pane {
				return
			}
			if id, at := d.recordedSession(e.Agent, e.ID); id != e.SessionID || at.Equal(before) {
				continue
			}
			if d.runArchiveOp(func(ctx context.Context) {
				if err := d.removeRestored(ctx, pane, e); err != nil {
					log.Printf("restore archived %s: the entry is kept: %v", e.ID, err)
				}
			}) {
				return
			}
		}
	}()
}

// removeRestored deletes the entry of a restored session, after everything the
// next daemon needs to resume the pane is on the disk.
func (d *Daemon) removeRestored(ctx context.Context, pane *Pane, e archive.Entry) error {
	if d.session.Pane(e.ID) != pane {
		return errors.New("the pane was closed")
	}
	if e.Agent == plugin.CodexPluginName {
		if err := persist.Flush(codexhook.SessionFile(config.QuilDir(), e.ID)); err != nil {
			return fmt.Errorf("save the session record: %w", err)
		}
	}
	if err := d.saveWorkspaceNow(); err != nil {
		return fmt.Errorf("save the workspace: %w", err)
	}
	return d.archiveStore(ctx).Remove(ctx, e.ID, e.Revision())
}

// waitResumed watches a restored agent for archiveResumeSettle. A started
// process is no proof: an agent that does not find its session exits at once.
func (d *Daemon) waitResumed(ctx context.Context, pane *Pane) error {
	settled := time.NewTimer(archiveResumeSettle)
	defer settled.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for done := false; ; {
		if d.session.Pane(pane.ID) != pane {
			return errors.New("the pane was closed")
		}
		pane.PluginMu.Lock()
		code := pane.ExitCode
		pane.PluginMu.Unlock()
		if code != nil {
			return fmt.Errorf("it stopped at once (code %d)", *code)
		}
		if done {
			return nil
		}
		select {
		case <-tick.C:
		case <-settled.C:
			done = true
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// archiveTabName is the name of the tab a session comes back in. The user's own
// tab name is kept whole; a long title is cut.
func archiveTabName(e archive.Entry) string {
	if e.TabName != "" {
		return e.TabName
	}
	for _, s := range []string{e.Name, e.Title} {
		if s == "" {
			continue
		}
		if r := []rune(s); len(r) > archiveTabRunes {
			return string(r[:archiveTabRunes-1]) + "…"
		}
		return s
	}
	return e.Agent
}
