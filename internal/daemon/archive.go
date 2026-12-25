package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/artyomsv/quil/internal/archive"
	"github.com/artyomsv/quil/internal/claudesessions"
	"github.com/artyomsv/quil/internal/codexhook"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/hookevents"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/panehistory"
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

// archiveStopTimeout bounds the wait for a stopped agent. Close has no
// deadline of its own, and the copy must not start while the agent can write.
var archiveStopTimeout = 10 * time.Second

func (d *Daemon) archiveStore() *archive.Store { return archive.NewStore(config.ArchiveDir()) }

// runArchiveOp runs f on a worker while it holds the daemon's one slot for
// changing the archive, or reports false when the slot is taken.
func (d *Daemon) runArchiveOp(f func()) bool {
	if !d.archiveBusy.CompareAndSwap(false, true) {
		return false
	}
	d.goCreateWorker(func() {
		defer d.archiveBusy.Store(false)
		f()
	})
	return true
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
	if !d.runArchiveOp(func() {
		notice, err := d.archivePane(req.PaneID)
		if err != nil {
			log.Printf("archive pane %s: %v", req.PaneID, err)
			resp.Error = err.Error()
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
	agent, sessionID, transcript string
}

// archivePane stops the pane's agent, stores its session, and only when the
// stored copy was read back closes the pane and deletes the originals. Any
// failure before that leaves the pane and every file in place.
func (d *Daemon) archivePane(paneID string) (notice string, err error) {
	pane := d.session.Pane(paneID)
	if pane == nil {
		return "", errors.New("the pane is gone")
	}
	src, err := d.archivableSession(pane)
	if err != nil {
		return "", err
	}
	stopped, err := d.beginArchive(pane)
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
	if err := d.stopForArchive(pane); err != nil {
		return fail(err)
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
	session := sources
	history := panehistory.Path(config.QuilDir(), paneID)
	if fi, err := os.Lstat(history); err == nil && fi.Mode().IsRegular() {
		sources = append(sources[:len(sources):len(sources)], archive.Source{Path: history, Name: archive.HistoryName})
	}
	entry, err := d.archiveEntry(pane, src)
	if err != nil {
		return fail(err)
	}
	store := d.archiveStore()
	entry, err = store.Put(entry, sources)
	if err != nil {
		return fail(err)
	}
	if err := archive.Unchanged(entry, session); err != nil {
		_ = store.Remove(entry.ID)
		return fail(err)
	}

	tabID := pane.CurrentTabID()
	d.notifyPaneDestroyed(pane, "archive")
	d.cleanupPaneArtifacts(paneID)
	if err := d.session.DestroyPane(paneID); err != nil && !errors.Is(err, ErrPaneNotFound) {
		log.Printf("archive pane %s: close: %v", paneID, err)
	}
	d.closeTabIfEmpty(nil, tabID)
	d.broadcastState()
	d.requestSnapshot()

	// Last, and never fatal: the archive is complete and the pane is gone.
	if err := archive.RemoveOriginals(entry, session); err != nil {
		log.Printf("archive pane %s: %v", paneID, err)
		notice = "Archived. The original session file could not be removed."
	}
	log.Printf("pane archived: %s (%s, %d files, %d bytes)", paneID, src.agent, len(entry.Files), entry.Size())
	return notice, nil
}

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
	switch {
	case d.usesClaudeSessions(typ):
		// The first candidate only. A later one is an OLDER session of this
		// pane, and storing that in place of the current one would lose it.
		cands, _ := claudeResumeCandidates(pane)
		if len(cands) > 0 {
			src.sessionID, src.transcript = cands[0].id, cands[0].transcript
			if cands[0].state != candidateLocated {
				src.transcript = claudesessions.TranscriptPathIn(claudesessions.ConfigDir(), cwd, src.sessionID)
			}
		}
	case typ == plugin.CodexPluginName:
		if rec, err := readCodexSessionFn(pane.ID); err == nil && codexhook.IsValidSessionID(rec.ID) {
			src.sessionID, src.transcript = rec.ID, rec.TranscriptPath
		}
	default:
		return archivedSource{}, errors.New("only Claude Code and Codex panes can be archived")
	}
	if src.sessionID == "" {
		return archivedSource{}, errors.New("this pane has no saved session yet")
	}
	// The path comes from a file the pane's own child wrote, and the file it
	// names is deleted in the end: it must be named after the session.
	if !filepath.IsAbs(src.transcript) || !strings.HasSuffix(filepath.Base(src.transcript), src.sessionID+".jsonl") {
		return archivedSource{}, errors.New("the session file of this pane is not known")
	}
	if fi, err := os.Lstat(src.transcript); err != nil || !fi.Mode().IsRegular() {
		return archivedSource{}, errors.New("this pane has no saved session yet")
	}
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
func (d *Daemon) beginArchive(pane *Pane) (stopped bool, err error) {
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

// stopForArchive ends the pane's process and waits for it, bounded.
func (d *Daemon) stopForArchive(pane *Pane) error {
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
		return errors.New("the agent did not stop in time")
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
		ID: pane.ID, Agent: src.agent, SessionID: src.sessionID, Transcript: src.transcript,
		Name: ps.Name, CWD: ps.CWD, Archived: time.Now(), Pane: saved,
	}
	if info, ok, _ := d.gitCache.lookup(ps.CWD); ok {
		e.Branch = info.Branch
	}
	if d.usesClaudeSessions(src.agent) {
		e.Title = claudesessions.Title(src.transcript)
	}
	if hist, err := panehistory.Read(config.QuilDir(), pane.ID); err == nil && len(hist) > 0 {
		if e.Title == "" {
			e.Title = panehistory.PreviewLine(hist[0].Text, archiveTitleBytes)
		}
		e.LastPrompt = panehistory.PreviewLine(hist[len(hist)-1].Text, archiveTitleBytes)
	}
	return e, nil
}

// handleArchiveListReq reads the manifests on a worker, one listing at a time.
func (d *Daemon) handleArchiveListReq(conn *ipc.Conn, msg *ipc.Message) {
	if !d.archiveListing.CompareAndSwap(false, true) {
		respondTo(conn, msg.ID, ipc.MsgArchiveListResp, ipc.ArchiveListRespPayload{Error: errArchiveBusy})
		return
	}
	d.goCreateWorker(func() {
		defer d.archiveListing.Store(false)
		respondTo(conn, msg.ID, ipc.MsgArchiveListResp, d.archiveList())
	})
}

func (d *Daemon) archiveList() ipc.ArchiveListRespPayload {
	entries, unreadable, err := d.archiveStore().List()
	resp := ipc.ArchiveListRespPayload{Unreadable: unreadable}
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	if len(entries) > ipc.MaxArchiveList {
		entries, resp.Truncated = entries[:ipc.MaxArchiveList], true
	}
	for _, e := range entries {
		resp.Sessions = append(resp.Sessions, ipc.ArchivedSession{
			ID: e.ID, Agent: e.Agent, Title: e.Title, LastPrompt: e.LastPrompt, Name: e.Name,
			CWD: e.CWD, Branch: e.Branch, ArchivedMs: e.Archived.UnixMilli(), SizeBytes: e.Size(),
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
	if !d.runArchiveOp(func() {
		if err := d.archiveStore().Remove(req.ID); err != nil {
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
	if !d.runArchiveOp(func() {
		tabID, err := d.restoreArchived(req)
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

// restoreArchived opens an archived session in a new tab. The entry is deleted
// last, once the agent has started: until then every failure can be retried.
func (d *Daemon) restoreArchived(req ipc.ArchiveRestoreReqPayload) (tabID string, err error) {
	store := d.archiveStore()
	e, err := store.Get(req.ID)
	if err != nil {
		return "", err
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
	transcript := e.Transcript
	if moved {
		cwd = dir
		// Claude looks a session up by the folder it runs in.
		if claude {
			transcript = claudesessions.TranscriptPathIn(claudesessions.ConfigDir(), cwd, e.SessionID)
		}
	}
	if !filepath.IsAbs(transcript) || !strings.HasSuffix(filepath.Base(transcript), e.SessionID+".jsonl") {
		return "", errors.New("the archive does not name a usable session file")
	}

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

	if err := store.Extract(e, transcript, panehistory.Path(config.QuilDir(), e.ID)); err != nil {
		return "", err
	}
	if e.Agent == plugin.CodexPluginName {
		// codexResumeTemplate reads the hook's record and nothing else.
		if err := codexhook.WritePersistedSession(config.QuilDir(), e.ID, e.SessionID, transcript); err != nil {
			d.cleanupPaneArtifacts(e.ID)
			return "", err
		}
	}

	tab := d.session.CreateTabInProject(req.ProjectID, archiveTabName(e))
	pane := d.savedPane(e.ID, tab.ID, paneData)
	if _, err = d.session.PublishPane(pane, paneSlot{TabID: tab.ID}); err == nil {
		err = d.spawnPane(pane, d.newPaneSession(pane), true)
	}
	if err != nil {
		d.cleanupPaneArtifacts(e.ID)
		_ = d.session.DestroyPane(e.ID)
		d.closeTabIfEmpty(nil, tab.ID)
		d.broadcastState()
		d.requestSnapshot()
		return "", fmt.Errorf("start the agent: %w", err)
	}
	d.session.SwitchTab(tab.ID)
	d.broadcastState()
	d.requestSnapshot()
	if err := store.Remove(e.ID); err != nil {
		log.Printf("restore archived %s: remove the entry: %v", e.ID, err)
	}
	log.Printf("archived session restored: %s (%s, tab=%s)", e.ID, e.Agent, tab.ID)
	return tab.ID, nil
}

func archiveTabName(e archive.Entry) string {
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
