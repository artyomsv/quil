package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/claudesessions"
	"github.com/artyomsv/quil/internal/ipc"
)

// Driven over a real socket: archive, list, restore and delete, each with its
// own answer. Mutates package seams: no t.Parallel().
func TestArchiveRequests_OverIPC(t *testing.T) {
	d, client := mcpTestDaemon(t)
	shortenArchiveSettle(t)
	t.Cleanup(d.archiveWatch.Wait) // the test deletes the pane that it watches
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	d.registry.Get("claude-code").Available = true
	cwd := t.TempDir()
	tab := d.session.CreateTab("t")
	pane, err := d.session.CreatePane(tab.ID, cwd)
	if err != nil {
		t.Fatal(err)
	}
	transcript := claudesessions.TranscriptPathIn(claudesessions.ConfigDir(), cwd, archiveTestSession)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("TEST line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pane.PluginMu.Lock()
	pane.Type = "claude-code"
	pane.PluginState = map[string]string{"session_id": archiveTestSession, "transcript_path": transcript}
	pane.PluginMu.Unlock()

	list := func() ipc.ArchiveListRespPayload {
		return decodeInto[ipc.ArchiveListRespPayload](t,
			roundTrip(t, client, ipc.MsgArchiveListReq, ipc.MsgArchiveListResp, ipc.ArchiveListReqPayload{}))
	}
	archivePane := func() {
		t.Helper()
		got := decodeInto[ipc.ArchivePaneRespPayload](t, roundTrip(t, client, ipc.MsgArchivePaneReq,
			ipc.MsgArchivePaneResp, ipc.ArchivePaneReqPayload{PaneID: pane.ID, StopUnknown: true}))
		if got.Error != "" || got.PaneID != pane.ID {
			t.Fatalf("archive = %+v", got)
		}
		waitCreateWorkers(t, d) // the answer is sent before the slot is free
	}
	rev := func() string {
		t.Helper()
		got := list()
		if len(got.Sessions) != 1 || got.Sessions[0].Rev == "" {
			t.Fatalf("list = %+v, want one session with a revision", got)
		}
		return got.Sessions[0].Rev
	}
	restore := func(cwd string) ipc.ArchiveRestoreRespPayload {
		got := decodeInto[ipc.ArchiveRestoreRespPayload](t, roundTrip(t, client, ipc.MsgArchiveRestoreReq,
			ipc.MsgArchiveRestoreResp, ipc.ArchiveRestoreReqPayload{ID: pane.ID, Rev: rev(), CWD: cwd}))
		waitCreateWorkers(t, d)
		return got
	}

	archivePane()
	if got := list(); len(got.Sessions) != 1 || got.Sessions[0].ID != pane.ID {
		t.Fatalf("list = %+v", got)
	}
	if got := restore(filepath.Join(cwd, "TEST-missing")); !got.FolderMissing || got.Error == "" {
		t.Errorf("a missing folder answered %+v", got)
	}
	if got := restore(""); got.Error != "" || got.TabID == "" {
		t.Fatalf("restore = %+v", got)
	}
	// The restored agent said nothing yet, so only the user can say "stop it".
	asked := decodeInto[ipc.ArchivePaneRespPayload](t, roundTrip(t, client, ipc.MsgArchivePaneReq,
		ipc.MsgArchivePaneResp, ipc.ArchivePaneReqPayload{PaneID: pane.ID}))
	if !asked.WorkUnknown || asked.Error == "" {
		t.Errorf("an unknown state answered %+v", asked)
	}
	waitCreateWorkers(t, d)
	old := rev()
	archivePane()
	stale := decodeInto[ipc.ArchiveDeleteRespPayload](t, roundTrip(t, client, ipc.MsgArchiveDeleteReq,
		ipc.MsgArchiveDeleteResp, ipc.ArchiveDeleteReqPayload{ID: pane.ID, Rev: old}))
	if stale.Error == "" {
		t.Error("a delete for the first entry took the second")
	}
	waitCreateWorkers(t, d)
	del := decodeInto[ipc.ArchiveDeleteRespPayload](t, roundTrip(t, client, ipc.MsgArchiveDeleteReq,
		ipc.MsgArchiveDeleteResp, ipc.ArchiveDeleteReqPayload{ID: pane.ID, Rev: rev()}))
	if del.Error != "" || del.ID != pane.ID {
		t.Fatalf("delete = %+v", del)
	}
	waitCreateWorkers(t, d)
	if got := list(); len(got.Sessions) != 0 {
		t.Errorf("list after the delete = %+v", got)
	}
}

// A request that cannot run is answered with the reason, never with silence.
func TestArchiveRequests_RefusalsAreAnswered(t *testing.T) {
	d, client := mcpTestDaemon(t)
	const gone = "pane-0000dead"
	ask := func(req, resp string, payload any) string {
		t.Helper()
		got := decodeInto[struct {
			Error string `json:"error"`
		}](t, roundTrip(t, client, req, resp, payload))
		waitCreateWorkers(t, d)
		return got.Error
	}
	reqs := []struct {
		req, resp string
		ok        any
	}{
		{ipc.MsgArchivePaneReq, ipc.MsgArchivePaneResp, ipc.ArchivePaneReqPayload{PaneID: gone}},
		{ipc.MsgArchiveRestoreReq, ipc.MsgArchiveRestoreResp, ipc.ArchiveRestoreReqPayload{ID: gone}},
		{ipc.MsgArchiveDeleteReq, ipc.MsgArchiveDeleteResp, ipc.ArchiveDeleteReqPayload{ID: gone}},
	}
	for _, r := range reqs {
		if got := ask(r.req, r.resp, []int{1}); got != "invalid request" {
			t.Errorf("%s with a bad payload: %q", r.req, got)
		}
		if got := ask(r.req, r.resp, r.ok); got == "" {
			t.Errorf("%s for an unknown id reported success", r.req)
		}
		d.archiveBusy.Store(true)
		if got := ask(r.req, r.resp, r.ok); got != errArchiveBusy {
			t.Errorf("%s while another action runs: %q", r.req, got)
		}
		d.archiveBusy.Store(false)
	}
	d.archiveListing.Store(true)
	if got := ask(ipc.MsgArchiveListReq, ipc.MsgArchiveListResp, struct{}{}); got == "" {
		t.Error("a second listing was not refused")
	}
	d.archiveListing.Store(false)
	d.archiveStuck.Store(maxArchiveStuck)
	if got := ask(ipc.MsgArchiveListReq, ipc.MsgArchiveListResp, struct{}{}); got == "" {
		t.Error("a listing ran beside the maximum of stuck ones")
	}
	d.archiveStuck.Store(0)

	// A list from before the recovery is done could miss an entry.
	ready := make(chan struct{})
	d.archiveReady = ready
	time.AfterFunc(50*time.Millisecond, func() {
		if !d.archiveListing.Load() {
			t.Error("the listing did not wait for the recovery")
		}
		close(ready)
	})
	if got := ask(ipc.MsgArchiveListReq, ipc.MsgArchiveListResp, struct{}{}); got != "" {
		t.Errorf("a listing after the recovery: %q", got)
	}
}

// Two panes on one session: archiving one would take the file from the other.
func TestArchive_SharedSessionIsRefused(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	other, err := f.d.session.CreatePane(f.pane.CurrentTabID(), f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	other.PluginMu.Lock()
	other.PluginState = map[string]string{"session_id": archiveTestSession}
	other.PluginMu.Unlock()
	if err := f.archive(); err == nil || !strings.Contains(err.Error(), other.ID) {
		t.Fatalf("err = %v, want the other pane named", err)
	}
}

func TestRestoreArchived_AgentNotInstalled(t *testing.T) {
	f := newArchiveFixture(t, "claude-code")
	if err := f.archive(); err != nil {
		t.Fatal(err)
	}
	f.d.registry.Get("claude-code").Available = false
	_, err := f.restore("")
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("err = %v", err)
	}
	if fileThere(f.transcript) || len(f.listed()) != 1 {
		t.Error("a refused restore moved the session")
	}
}
