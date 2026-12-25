package daemon

import (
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
	prev := newSessionFn
	newSessionFn = func(cols, rows int) apty.Session {
		s := newLiveFakeSession()
		f.mu.Lock()
		f.sessions = append(f.sessions, s)
		f.mu.Unlock()
		return s
	}
	t.Cleanup(func() {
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
		f.transcript = filepath.Join(t.TempDir(), "rollout-TEST-"+archiveTestSession+".jsonl")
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

			if _, err := f.d.archivePane(id); err != nil {
				t.Fatalf("archive: %v", err)
			}
			if f.d.session.Pane(id) != nil {
				t.Error("the pane is still open")
			}
			if fileThere(f.transcript) {
				t.Error("the original session file is still there")
			}
			list := f.d.archiveList()
			if len(list.Sessions) != 1 || list.Sessions[0].ID != id || list.Sessions[0].LastPrompt != "TEST prompt" {
				t.Fatalf("list = %+v", list)
			}

			tabID, err := f.d.restoreArchived(ipc.ArchiveRestoreReqPayload{ID: id})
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
			if list := f.d.archiveList(); len(list.Sessions) != 0 {
				t.Errorf("the entry is still listed: %+v", list.Sessions)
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
			_, err := f.d.archivePane(f.pane.ID)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			f.pane.PluginMu.Lock()
			running, archiving := f.pane.PTY != nil, f.pane.archiving
			f.pane.PluginMu.Unlock()
			if !running || archiving {
				t.Errorf("running=%v archiving=%v after a refusal", running, archiving)
			}
			if len(f.d.archiveList().Sessions) != 0 {
				t.Error("a refused archive stored an entry")
			}
		})
	}
}

// A store that cannot be written must cost nothing but the agent's process.
func TestArchive_FailedCopyKeepsThePaneAndTheFile(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if err := os.WriteFile(config.ArchiveDir(), []byte("TEST"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.archivePane(f.pane.ID); err == nil {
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

	if _, err := f.d.archivePane(f.pane.ID); err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("err = %v", err)
	}
	if !fileThere(f.transcript) || len(f.d.archiveList().Sessions) != 0 {
		t.Error("the session was touched while its agent was alive")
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
	if _, err := f.d.archivePane(id); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.cwd); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.restoreArchived(ipc.ArchiveRestoreReqPayload{ID: id}); err == nil || !strings.Contains(err.Error(), errFolderMissing.Error()) {
		t.Fatalf("err = %v, want a missing folder", err)
	}
	if len(f.d.archiveList().Sessions) != 1 {
		t.Fatal("a refused restore lost the entry")
	}

	other := t.TempDir()
	if _, err := f.d.restoreArchived(ipc.ArchiveRestoreReqPayload{ID: id, CWD: other}); err != nil {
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
	if _, err := f.d.archivePane(id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.transcript, []byte("TEST other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.restoreArchived(ipc.ArchiveRestoreReqPayload{ID: id}); err == nil || !strings.Contains(err.Error(), archive.ErrConflict.Error()) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if b, _ := os.ReadFile(f.transcript); string(b) != "TEST other\n" {
		t.Error("the file in the way was changed")
	}
	if f.d.session.Pane(id) != nil || len(f.d.archiveList().Sessions) != 1 {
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
	if !d.runArchiveOp(func() { <-gate }) {
		t.Fatal("the first action was refused")
	}
	if d.runArchiveOp(func() {}) {
		t.Error("a second action ran beside the first")
	}
	close(gate)
}
