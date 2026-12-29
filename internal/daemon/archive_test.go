package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/archive"
	"github.com/artyomsv/quil/internal/claudesessions"
	"github.com/artyomsv/quil/internal/codexhook"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/panehistory"
	"github.com/artyomsv/quil/internal/persist"
	apty "github.com/artyomsv/quil/internal/pty"
)

const archiveTestSession = "00000000-0000-4000-8000-00000000aaaa"

// archiveFixture is a daemon with one idle agent pane that has a session file.
// Mutates package seams, so no caller may use t.Parallel().
type archiveFixture struct {
	d          *Daemon
	pane       *Pane
	cwd        string
	transcript string

	mu       sync.Mutex
	sessions []*liveFakeSession
}

func (f *archiveFixture) lastSession() *liveFakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[len(f.sessions)-1]
}

func newArchiveFixture(t *testing.T, agent string) *archiveFixture {
	t.Helper()
	f := &archiveFixture{d: newTestDaemon(t), cwd: t.TempDir()}
	registerShippedPlugins(t, f.d)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	shortenArchiveSettle(t)
	prev := newSessionFn
	newSessionFn = func(cols, rows int) apty.Session {
		s := newLiveFakeSession()
		f.mu.Lock()
		f.sessions = append(f.sessions, s)
		f.mu.Unlock()
		return s
	}
	t.Cleanup(func() {
		// removeWhenResumed ends with its pane.
		if f.pane != nil {
			_ = f.d.session.DestroyPane(f.pane.ID)
		}
		f.d.archiveWatch.Wait()
		newSessionFn = prev
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sessions {
			s.Close()
		}
	})
	p := f.d.registry.Get(agent)
	if p == nil {
		t.Fatalf("no %s plugin", agent)
	}
	p.Available = true // the test host has no agent installed

	tab := f.d.session.CreateTab("t")
	pane, err := f.d.session.CreatePane(tab.ID, f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	f.pane = pane
	if agent == "codex" {
		f.transcript = filepath.Join(codexHome, "sessions", "TEST", "rollout-TEST-"+archiveTestSession+".jsonl")
		if err := codexhook.WritePersistedSession(config.QuilDir(), pane.ID, archiveTestSession, f.transcript); err != nil {
			t.Fatal(err)
		}
	} else {
		f.transcript = claudesessions.TranscriptPathIn(claudesessions.ConfigDir(), f.cwd, archiveTestSession)
	}
	if err := os.MkdirAll(filepath.Dir(f.transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.transcript, []byte("TEST line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pane.PluginMu.Lock()
	pane.Type, pane.Name = agent, "TEST pane"
	pane.PluginState = map[string]string{"session_id": archiveTestSession, "transcript_path": f.transcript}
	pane.PluginMu.Unlock()
	sess := newSessionFn(80, 24)
	if err := f.d.spawnPane(pane, sess, true); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	return f
}

// shortenArchiveSettle keeps every restore from waiting its full two seconds.
func shortenArchiveSettle(t *testing.T) {
	t.Helper()
	prev := archiveResumeSettle
	archiveResumeSettle = 30 * time.Millisecond
	prevPoll := archiveConfirmPoll
	archiveConfirmPoll = 5 * time.Millisecond
	t.Cleanup(func() { archiveResumeSettle, archiveConfirmPoll = prev, prevPoll })
}

func (f *archiveFixture) archive() error {
	_, err := f.d.archivePane(context.Background(), f.pane.ID, true)
	return err
}

func (f *archiveFixture) restore(cwd string) (string, error) {
	e, _ := f.d.archiveStore(context.Background()).Get(f.pane.ID)
	return f.d.restoreArchived(context.Background(),
		ipc.ArchiveRestoreReqPayload{ID: f.pane.ID, Rev: e.Revision(), CWD: cwd})
}

// agentReports does what the agent's SessionStart hook does.
func (f *archiveFixture) agentReports(t *testing.T, session string) {
	t.Helper()
	id := f.pane.ID
	if f.pane.Type == "codex" {
		if err := codexhook.WritePersistedSession(config.QuilDir(), id, session, f.transcript); err != nil {
			t.Fatal(err)
		}
		return
	}
	path := filepath.Join(config.SessionsDir(), id+".id")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(session+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *archiveFixture) entryGoes() bool {
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if len(f.listed()) == 0 {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func (f *archiveFixture) listed() []ipc.ArchivedSession {
	return f.d.archiveList(context.Background(), 0).Sessions
}

func fileThere(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// The whole round trip keeps the pane id, so the note and the history that are
// filed under it belong to the restored pane with nothing copied.
func TestArchive_RoundTrip(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			f := newArchiveFixture(t, agent)
			id := f.pane.ID
			if err := persist.SaveNotes(config.NotesDir(), id, "TEST note"); err != nil {
				t.Fatal(err)
			}
			if err := panehistory.Append(config.QuilDir(), id, panehistory.Entry{V: 1, Text: "TEST prompt"}); err != nil {
				t.Fatal(err)
			}

			if err := f.archive(); err != nil {
				t.Fatalf("archive: %v", err)
			}
			if f.d.session.Pane(id) != nil {
				t.Error("the pane is still open")
			}
			if fileThere(f.transcript) {
				t.Error("the original session file is still there")
			}
			list := f.listed()
			if len(list) != 1 || list[0].ID != id || list[0].LastPrompt != "TEST prompt" {
				t.Fatalf("list = %+v", list)
			}

			tabID, err := f.restore("")
			if err != nil {
				t.Fatalf("restore: %v", err)
			}
			pane := f.d.session.Pane(id)
			if pane == nil || pane.CurrentTabID() != tabID {
				t.Fatal("the pane did not come back in the new tab")
			}
			if pane.Name != "TEST pane" || pane.Type != agent || pane.CWD != f.cwd {
				t.Errorf("pane = name %q type %q cwd %q", pane.Name, pane.Type, pane.CWD)
			}
			if !fileThere(f.transcript) {
				t.Error("the session file is not back in its place")
			}
			if args := f.lastSession().startArgs; !slices.Contains(args, archiveTestSession) || slices.Contains(args, "--session-id") {
				t.Errorf("the agent was not resumed: %v", args)
			}
			if h, err := panehistory.Read(config.QuilDir(), id); err != nil || len(h) != 1 {
				t.Errorf("history = %v, %v", h, err)
			}
			if n, _ := persist.LoadNotes(config.NotesDir(), id); n != "TEST note" {
				t.Errorf("note = %q", n)
			}
			// A running process is no proof; only the agent's own report is.
			f.agentReports(t, "00000000-0000-4000-8000-00000000cccc")
			time.Sleep(50 * time.Millisecond)
			if len(f.listed()) != 1 {
				t.Fatal("the entry went before the agent opened the session")
			}
			f.agentReports(t, archiveTestSession)
			if !f.entryGoes() {
				t.Error("the entry is still listed after the agent opened the session")
			}
		})
	}
}

// Every refusal leaves the pane running and its file in place.
func TestArchive_Refusals(t *testing.T) {
	tests := []struct {
		name, want string
		set        func(f *archiveFixture)
	}{
		{"working", "working", func(f *archiveFixture) {
			f.pane.workMu.Lock()
			f.pane.Work.Apply("hook.claude.UserPromptSubmit", nil, time.Now())
			f.pane.workMu.Unlock()
		}},
		{"no session file", "no saved session", func(f *archiveFixture) { os.Remove(f.transcript) }},
		{"terminal", "only Claude Code and Codex", func(f *archiveFixture) { f.pane.Type = "terminal" }},
		{"sandbox", "sandbox", func(f *archiveFixture) { f.pane.SandboxImage = "TEST" }},
		{"overlay", "overlay", func(f *archiveFixture) { f.pane.Overlay = true }},
		{"path of another file", "not known", func(f *archiveFixture) {
			f.pane.CWD = ""
			f.pane.PluginState["transcript_path"] = filepath.Join(f.cwd, "other.jsonl")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newArchiveFixture(t, "claude-code")
			f.pane.PluginMu.Lock()
			if tt.name != "working" {
				tt.set(f)
			}
			f.pane.PluginMu.Unlock()
			if tt.name == "working" {
				tt.set(f)
			}
			err := f.archive()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			f.pane.PluginMu.Lock()
			running, archiving := f.pane.PTY != nil, f.pane.archiving
			f.pane.PluginMu.Unlock()
			if !running || archiving {
				t.Errorf("running=%v archiving=%v after a refusal", running, archiving)
			}
			if len(f.listed()) != 0 {
				t.Error("a refused archive stored an entry")
			}
		})
	}
}

// An archive folder that cannot be made is found before the agent is stopped.
func TestArchive_NoFolderLeavesTheAgentRunning(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if err := os.WriteFile(config.ArchiveDir(), []byte("TEST"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.archive(); err == nil {
		t.Fatal("the archive reported success")
	}
	f.pane.PluginMu.Lock()
	defer f.pane.PluginMu.Unlock()
	if f.pane.PTY == nil || f.pane.archiving || f.pane.SpawnError != "" {
		t.Errorf("the pane was touched: archiving=%v SpawnError=%q", f.pane.archiving, f.pane.SpawnError)
	}
}

// A copy that fails after the stop costs nothing but the agent's process.
func TestArchive_FailedCopyKeepsThePaneAndTheFile(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.d.archivePane(ctx, f.pane.ID, true); err == nil {
		t.Fatal("the archive reported success")
	}
	if f.d.session.Pane(f.pane.ID) == nil || !fileThere(f.transcript) {
		t.Fatal("the pane or its session file is gone")
	}
	f.pane.PluginMu.Lock()
	defer f.pane.PluginMu.Unlock()
	if f.pane.archiving || !strings.Contains(f.pane.SpawnError, "archive failed") {
		t.Errorf("archiving=%v SpawnError=%q", f.pane.archiving, f.pane.SpawnError)
	}
}

// An agent that does not exit is never copied: it could still be writing.
func TestArchive_StopTimeoutKeepsTheFile(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	prev := archiveStopTimeout
	archiveStopTimeout = 20 * time.Millisecond
	t.Cleanup(func() { archiveStopTimeout = prev })
	stuck := &stuckSession{liveFakeSession: newLiveFakeSession()}
	t.Cleanup(func() { stuck.liveFakeSession.Close() })
	f.pane.PluginMu.Lock()
	f.pane.PTY = stuck
	f.pane.PluginMu.Unlock()

	if err := f.archive(); err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("err = %v", err)
	}
	if !fileThere(f.transcript) || len(f.listed()) != 0 {
		t.Error("the session was touched while its agent was alive")
	}
	// A retry must not copy beside the agent that still runs.
	if err := f.archive(); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Errorf("a retry while the agent runs: %v", err)
	}
	stuck.liveFakeSession.Close()
	if !waitUntilTrue(t, func() bool {
		f.pane.PluginMu.Lock()
		defer f.pane.PluginMu.Unlock()
		return !f.pane.archiving
	}, 5*time.Second) {
		t.Fatal("the pane stayed reserved after its agent exited")
	}
	if err := f.archive(); err != nil {
		t.Errorf("a retry after the agent exited: %v", err)
	}
}

// stuckSession ignores Close, so its WaitExit never returns.
type stuckSession struct{ *liveFakeSession }

func (s *stuckSession) Close() error { return nil }

func TestRestoreArchived_MissingFolderThenAnother(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	f.pane.PluginMu.Lock()
	f.pane.WorktreeOwned, f.pane.WorktreePath = true, f.cwd
	f.pane.PluginMu.Unlock()
	id := f.pane.ID
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.cwd); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(""); err == nil || !strings.Contains(err.Error(), errFolderMissing.Error()) {
		t.Fatalf("err = %v, want a missing folder", err)
	}
	if len(f.listed()) != 1 {
		t.Fatal("a refused restore lost the entry")
	}

	other := t.TempDir()
	if _, err := f.restore(other); err != nil {
		t.Fatalf("restore in another folder: %v", err)
	}
	pane := f.d.session.Pane(id)
	if pane == nil {
		t.Fatal("no pane")
	}
	if pane.WorktreeOwned || pane.WorktreePath != "" {
		t.Error("the user's folder is marked as a worktree Quil made")
	}
	if want := claudesessions.TranscriptPathIn(claudesessions.ConfigDir(), pane.CWD, archiveTestSession); !fileThere(want) {
		t.Errorf("no session file at %s, where Claude looks for it", want)
	}
}

// A different session file in the way is never overwritten.
func TestRestoreArchived_ConflictKeepsBoth(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	id := f.pane.ID
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.transcript, []byte("TEST other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(""); err == nil || !strings.Contains(err.Error(), archive.ErrConflict.Error()) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if b, _ := os.ReadFile(f.transcript); string(b) != "TEST other\n" {
		t.Error("the file in the way was changed")
	}
	if f.d.session.Pane(id) != nil || len(f.listed()) != 1 {
		t.Error("a refused restore opened a pane or lost the entry")
	}
}

// While a pane is being archived nothing may start a child in it.
func TestEnsurePaneSpawned_SkipsAPaneBeingArchived(t *testing.T) {
	d := newTestDaemon(t)
	tab := d.session.CreateTab("t")
	pane, err := d.session.CreatePane(tab.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pane.Pending.Store(true)
	pane.archiving = true
	d.ensurePaneSpawned(pane)
	if pane.PTY != nil || !pane.Pending.Load() {
		t.Error("the deferred pane was started")
	}
}

func TestRunArchiveOp_OneAtATime(t *testing.T) {
	d := newTestDaemon(t)
	gate := make(chan struct{})
	if !d.runArchiveOp(func(context.Context) { <-gate }) {
		t.Fatal("the first action was refused")
	}
	if d.runArchiveOp(func(context.Context) {}) {
		t.Error("a second action ran beside the first")
	}
	close(gate)
}

func TestArchive_UnknownWorkStateNeedsTheUsersWord(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if _, err := f.d.archivePane(context.Background(), f.pane.ID, false); !errors.Is(err, errWorkUnknown) {
		t.Fatalf("err = %v, want errWorkUnknown", err)
	}
	if len(f.listed()) != 0 {
		t.Error("the session was archived anyway")
	}
}

// The path is written by the pane's child and names a file that gets deleted.
func TestArchive_FileOutsideTheAgentsFolderIsRefused(t *testing.T) {
	f := newArchiveFixture(t, "codex")
	outside := filepath.Join(t.TempDir(), "rollout-TEST-"+archiveTestSession+".jsonl")
	if err := os.WriteFile(outside, []byte("TEST\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := codexhook.WritePersistedSession(config.QuilDir(), f.pane.ID, archiveTestSession, outside); err != nil {
		t.Fatal(err)
	}
	if err := f.archive(); !errors.Is(err, errOutsideSessions) {
		t.Fatalf("err = %v, want errOutsideSessions", err)
	}
	if !fileThere(outside) {
		t.Error("the file was deleted")
	}
}

// Codex moved its home between the archive and the restore: the session goes
// where codex looks for it now.
func TestRestoreArchived_FollowsAMovedCodexHome(t *testing.T) {
	f := newArchiveFixture(t, "codex")
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if _, err := f.restore(""); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "sessions", "TEST", filepath.Base(f.transcript)); !fileThere(want) {
		t.Errorf("no session file at %s", want)
	}
}

// An agent that exits at once did not open the session, so the entry stays.
func TestRestoreArchived_AgentThatExitsKeepsTheEntry(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	archiveResumeSettle = 5 * time.Second // restored by the fixture
	live := newSessionFn
	newSessionFn = func(cols, rows int) apty.Session {
		s := live(cols, rows)
		s.Close()
		return s
	}
	first := f.d.archivedGens[f.pane.ID] + 1
	if _, err := f.restore(""); err == nil || !strings.Contains(err.Error(), "stopped at once") {
		t.Fatalf("err = %v", err)
	}
	newSessionFn = live
	if f.d.session.Pane(f.pane.ID) != nil || len(f.listed()) != 1 {
		t.Fatal("the failed restore left a pane or lost the entry")
	}
	if _, err := f.restore(""); err != nil {
		t.Fatalf("a retry: %v", err)
	}
	pane := f.d.session.Pane(f.pane.ID)
	f.d.onPaneExitGeneration(pane, 0, first)
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	if pane.ExitCode != nil {
		t.Error("the failed attempt's exit was taken for the running agent's")
	}
}

// A plugin can give its agent another config folder than the daemon's own.
func TestArchive_UsesThePluginsOwnConfigFolder(t *testing.T) {
	for agent, env := range map[string]string{"claude-code": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"} {
		t.Run(agent, func(t *testing.T) {
			f := newArchiveFixture(t, agent)
			p := f.d.registry.Get(agent)
			p.Command.Env = append(p.Command.Env, env+"="+os.Getenv(env))
			t.Setenv(env, t.TempDir())
			if err := f.archive(); err != nil {
				t.Fatal(err)
			}
			if _, err := f.restore(""); err != nil {
				t.Fatal(err)
			}
			if !fileThere(f.transcript) {
				t.Error("the session is not back in the plugin's folder")
			}
		})
	}
}

// The next daemon must find what this one promised: the pane gone after an
// archive, and there again before the entry is deleted.
func TestArchive_WorkspaceIsOnDiskBeforeAnythingIsDeleted(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	saved := func() bool {
		b, err := os.ReadFile(config.WorkspacePath())
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(b), f.pane.ID)
	}
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	if saved() {
		t.Error("the saved workspace still names the archived pane")
	}
	if _, err := f.restore(""); err != nil {
		t.Fatal(err)
	}
	f.agentReports(t, archiveTestSession)
	if !f.entryGoes() {
		t.Fatal("the entry stays")
	}
	if !saved() {
		t.Error("the entry is gone and the saved workspace has no pane")
	}
}

func TestArchive_UnsavedWorkspaceKeepsBothCopies(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	// A directory in the way makes every save fail.
	if err := os.MkdirAll(filepath.Join(config.WorkspacePath()+".tmp", "TEST"), 0o700); err != nil {
		t.Fatal(err)
	}
	notice, err := f.d.archivePane(context.Background(), f.pane.ID, true)
	if err != nil || !strings.Contains(notice, "original session file is kept") {
		t.Fatalf("notice = %q, err = %v", notice, err)
	}
	if !fileThere(f.transcript) {
		t.Error("the original is gone")
	}
	if _, err := f.restore(""); err != nil {
		t.Fatal(err)
	}
	err = f.d.removeRestored(context.Background(), f.d.session.Pane(f.pane.ID), archive.Entry{ID: f.pane.ID, Agent: "claude-code"})
	if err == nil || len(f.listed()) != 1 {
		t.Errorf("the entry was deleted before the pane was saved: %v", err)
	}
}

// The old child's stream can finish after the pane is back under the same id.
func TestRestoreArchived_OldChildCannotEndTheNewOne(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	f.pane.PluginMu.Lock()
	old := f.pane.ptyGen
	f.pane.PluginMu.Unlock()
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(""); err != nil {
		t.Fatal(err)
	}
	pane := f.d.session.Pane(f.pane.ID)
	f.d.onPaneExitGeneration(pane, 0, old)
	pane.PluginMu.Lock()
	defer pane.PluginMu.Unlock()
	if pane.ExitCode != nil {
		t.Error("the old child's exit was taken for the new one's")
	}
}

func TestArchive_RefusesABusyPane(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	set := func(preparing, fixing string) {
		f.pane.PluginMu.Lock()
		defer f.pane.PluginMu.Unlock()
		f.pane.PreparingWorktree, f.pane.FixLabel = preparing, fixing
	}
	set("TEST-branch", "")
	if err := f.archive(); err == nil || !strings.Contains(err.Error(), "worktree") {
		t.Errorf("preparing: %v", err)
	}
	set("", "TEST fix")
	if err := f.archive(); err == nil || !strings.Contains(err.Error(), "fix") {
		t.Errorf("fixing: %v", err)
	}
	set("", "")
	if !fileThere(f.transcript) || len(f.listed()) != 0 {
		t.Error("a refused archive changed something")
	}
}

func TestRestoreArchived_RefusesASessionThatIsOpen(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	other, err := f.d.session.CreatePane(f.d.session.CreateTab("other").ID, f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	other.PluginMu.Lock()
	other.Type = "claude-code"
	other.PluginState = map[string]string{"session_id": archiveTestSession}
	other.PluginMu.Unlock()
	if _, err := f.restore(""); err == nil || !strings.Contains(err.Error(), "same session") {
		t.Errorf("err = %v", err)
	}
	if len(f.listed()) != 1 {
		t.Error("the entry is gone")
	}
}

// Without its record on the disk a codex pane starts a new session after a
// power cut, so no record means no delete.
func TestRemoveRestored_CodexNeedsItsRecord(t *testing.T) {
	f := newArchiveFixture(t, "codex")
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(""); err != nil {
		t.Fatal(err)
	}
	pane, e := f.d.session.Pane(f.pane.ID), archive.Entry{ID: f.pane.ID, Agent: "codex"}
	if err := codexhook.RemovePersistedSession(config.QuilDir(), f.pane.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.d.removeRestored(context.Background(), pane, e); err == nil || len(f.listed()) != 1 {
		t.Errorf("err = %v, %d entries", err, len(f.listed()))
	}
	if err := f.d.removeRestored(context.Background(), f.pane, e); err == nil {
		t.Error("the entry of another pane was deleted")
	}
}

func TestEntryRel_OlderEntryHasOnlyTheFullPath(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join("TEST", "s.jsonl")
	if got := entryRel(archive.Entry{Transcript: filepath.Join(root, in)}, root); got != in {
		t.Errorf("rel = %q, want %q", got, in)
	}
	if got := entryRel(archive.Entry{Transcript: filepath.Join(filepath.Dir(root), "s.jsonl")}, root); got != "" {
		t.Errorf("a file outside the root gave %q", got)
	}
	if got := entryRel(archive.Entry{Rel: "TEST/s.jsonl", Transcript: "/elsewhere"}, root); got != in {
		t.Errorf("rel = %q, want the stored one", got)
	}
}

// A disk call that never returns must not close the archive for good, and dead
// calls must not pile up without end.
func TestHoldArchiveSlot_GivesTheSlotBackBeforeTheCommit(t *testing.T) {
	d := newTestDaemon(t)
	prev := archiveSlotGrace
	archiveSlotGrace = time.Millisecond
	t.Cleanup(func() { archiveSlotGrace = prev })
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	var releases []func()
	for range maxArchiveStuck {
		if !d.archiveBusy.CompareAndSwap(false, true) {
			t.Fatal("the slot is taken")
		}
		ctx, release := d.holdArchiveSlot(ended, &d.archiveBusy)
		releases = append(releases, release)
		if !waitUntilTrue(t, func() bool { return !d.archiveBusy.Load() }, 5*time.Second) {
			t.Fatal("the slot did not come back")
		}
		if err := commitArchive(ctx); err == nil {
			t.Error("work without its slot may still change the archive")
		}
	}
	if d.runArchiveOp(func(context.Context) {}) {
		t.Error("another action ran beside the maximum of stuck ones")
	}
	d.archiveBusy.Store(true) // a new owner
	releases[0]()
	if !d.archiveBusy.Load() {
		t.Error("a stuck call that returned took the slot from its new owner")
	}
	d.archiveBusy.Store(false)
	for _, release := range releases[1:] {
		release()
	}
	if n := d.archiveStuck.Load(); n != 0 {
		t.Errorf("stuck = %d after all returned", n)
	}
}

// A change that hangs after its commit can still complete later. A second one
// beside it could lose the newer entry.
func TestHoldArchiveSlot_KeepsTheSlotAfterTheCommit(t *testing.T) {
	d := newTestDaemon(t)
	prev := archiveSlotGrace
	archiveSlotGrace = time.Millisecond
	t.Cleanup(func() { archiveSlotGrace = prev })
	d.archiveBusy.Store(true)
	parent, cancel := context.WithCancel(context.Background())
	ctx, release := d.holdArchiveSlot(parent, &d.archiveBusy)
	if err := commitArchive(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	if d.runArchiveOp(func(context.Context) {}) {
		t.Error("a second writer ran beside one that can still change the archive")
	}
	release()
	if d.archiveBusy.Load() || d.archiveStuck.Load() != 0 {
		t.Error("the slot is still taken after the change returned")
	}
}

// Another client can restore and archive the pane again while this one still
// shows the first entry.
func TestRestoreArchived_RefusesANewerEntry(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	_, err := f.d.restoreArchived(context.Background(), ipc.ArchiveRestoreReqPayload{ID: f.pane.ID, Rev: "TEST-old"})
	if !errors.Is(err, archive.ErrStale) || f.d.session.Pane(f.pane.ID) != nil {
		t.Errorf("err = %v, want ErrStale", err)
	}
}

// When the disk cannot confirm a copy, both copies stay: the originals after an
// archive, the entry after a restore, also when the agent reports the session.
func TestArchive_ADiskThatCannotFlushKeepsBothCopies(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	prev := archiveFlush
	archiveFlush = func(...string) error { return errors.ErrUnsupported }
	t.Cleanup(func() { archiveFlush = prev })
	notice, err := f.d.archivePane(context.Background(), f.pane.ID, true)
	if err != nil || !strings.Contains(notice, "original session file is kept") {
		t.Fatalf("archive = %q, %v", notice, err)
	}
	if !fileThere(f.transcript) || len(f.listed()) != 1 || f.d.session.Pane(f.pane.ID) != nil {
		t.Fatal("want the original, the entry, and no pane")
	}
	if _, err := f.restore(""); err != nil {
		t.Fatalf("restore: %v", err)
	}
	f.agentReports(t, archiveTestSession)
	time.Sleep(50 * time.Millisecond)
	if len(f.listed()) != 1 {
		t.Error("the entry went, but the restored files may not be on the disk")
	}
}

// The tab goes with its last pane, so a name the user gave it must come back.
func TestArchive_KeepsTheNameOfATabThatCloses(t *testing.T) {
	long := "TEST a tab name that is longer than a title may be"
	for _, tt := range []struct {
		what, tab, want string
		overlay, second bool
	}{
		{what: "the user's name", tab: long, want: long},
		{what: "an overlay goes with the tab", tab: long, overlay: true, want: long},
		{what: "a tab that stays open", tab: long, second: true, want: "TEST pane"},
		{what: "a name Quil gave", tab: "Shell", want: "TEST pane"},
		{what: "the other name Quil gives", tab: "New Tab", want: "TEST pane"},
	} {
		t.Run(tt.what, func(t *testing.T) {
			f := newArchiveFixture(t, "claude-code")
			old := f.pane.CurrentTabID()
			f.d.session.UpdateTab(old, tt.tab, "", false)
			if tt.overlay || tt.second {
				other, err := f.d.session.CreatePane(old, f.cwd)
				if err != nil {
					t.Fatal(err)
				}
				other.PluginMu.Lock()
				other.Overlay = tt.overlay
				other.PluginMu.Unlock()
			}
			if err := f.archive(); err != nil {
				t.Fatal(err)
			}
			if open := f.d.session.Tab(old) != nil; open != tt.second {
				t.Errorf("the old tab is open: %v", open)
			}
			tabID, err := f.restore("")
			if err != nil {
				t.Fatal(err)
			}
			if got := f.d.session.TabName(tabID); got != tt.want {
				t.Errorf("tab name = %q, want %q", got, tt.want)
			}
		})
	}
}
