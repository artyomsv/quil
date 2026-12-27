package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
)

func archiveModel(sessions ...ipc.ArchivedSession) (Model, *fakeSender) {
	m := modelWithPanes(&PaneModel{ID: "pane-0000aaaa", Type: "claude-code", Name: "TEST pane"})
	m.cfg = config.Default()
	m.width, m.height = 100, 30
	fake := &fakeSender{}
	m.client = fake
	m.dialog = dialogArchive
	m.archive = archiveView{projectID: "proj-a", sessions: sessions}
	return m, fake
}

func archived(id, title string) ipc.ArchivedSession {
	return ipc.ArchivedSession{ID: id, Rev: "rev-" + title, Agent: "claude-code", Title: title, CWD: "/TEST/" + title, Branch: "b-" + title}
}

func archivePress(m Model, key string) (Model, tea.Cmd) {
	mdl, cmd := m.handleArchiveKey(keyPressFor(key))
	return mdl.(Model), cmd
}

func TestArchiveDialog_EnterRestoresTheRowUnderTheCursor(t *testing.T) {
	m, fake := archiveModel(archived("pane-00000001", "one"), archived("pane-00000002", "two"))
	m, _ = archivePress(m, "down")
	m, cmd := archivePress(m, "enter")
	runCmdNoWait(cmd)
	var req ipc.ArchiveRestoreReqPayload
	if !decodeSent(t, fake, ipc.MsgArchiveRestoreReq, &req) {
		t.Fatal("Enter sent no restore")
	}
	if req.ID != "pane-00000002" || req.Rev != "rev-two" || req.ProjectID != "proj-a" || req.CWD != "" {
		t.Errorf("request = %+v", req)
	}
	m.applyArchiveRestore(archiveRestoreMsg{gen: m.archive.actGen})
	if m.dialog != dialogNone {
		t.Error("the list stayed open after the session opened")
	}
}

func TestArchiveDialog_MissingFolderAsksForAnother(t *testing.T) {
	m, fake := archiveModel(archived("pane-00000001", "one"))
	m, _ = archivePress(m, "enter")
	m.applyArchiveRestore(archiveRestoreMsg{gen: m.archive.actGen, resp: ipc.ArchiveRestoreRespPayload{
		ID: "pane-00000001", Error: "the folder does not exist", FolderMissing: true}})
	if !m.dialogEdit || m.dialogInput != "/TEST/one" {
		t.Fatalf("edit=%v input=%q", m.dialogEdit, m.dialogInput)
	}
	if out := stripANSI(m.renderArchiveDialog()); !strings.Contains(out, "Folder: /TEST/one") {
		t.Errorf("no folder field:\n%s", out)
	}
	m.dialogInput = "/TEST/new"
	m, cmd := archivePress(m, "enter")
	runCmdNoWait(cmd)
	var req ipc.ArchiveRestoreReqPayload
	if !decodeSent(t, fake, ipc.MsgArchiveRestoreReq, &req) || req.CWD != "/TEST/new" || req.ID != "pane-00000001" || req.Rev != "rev-one" {
		t.Errorf("request = %+v", req)
	}
}

// A delete cannot be undone, so one key is never enough.
func TestArchiveDialog_DeleteNeedsY(t *testing.T) {
	m, fake := archiveModel(archived("pane-00000001", "one"))
	m, _ = archivePress(m, "d")
	m, cmd := archivePress(m, "enter")
	runCmdNoWait(cmd)
	if len(fake.sent) != 0 {
		t.Fatalf("Enter after d sent %s", fake.sent[0].Type)
	}
	m, _ = archivePress(m, "d")
	_, cmd = archivePress(m, "y")
	runCmdNoWait(cmd)
	var req ipc.ArchiveDeleteReqPayload
	if !decodeSent(t, fake, ipc.MsgArchiveDeleteReq, &req) || req.ID != "pane-00000001" {
		t.Errorf("request = %+v", req)
	}
}

func TestArchiveDialog_NoAnswerAndErrorReplyEndTheLoading(t *testing.T) {
	m, _ := archiveModel()
	m.archive.gen, m.archive.loading = "g1", true
	m.applyArchiveFailure(ipc.MsgArchiveListReq, "old", "x")
	if !m.archive.loading {
		t.Fatal("a stale answer ended the loading")
	}
	m.applyArchiveFailure(ipc.MsgArchiveListReq, "g1", errArchiveNoAnswer)
	if out := stripANSI(m.renderArchiveDialog()); !strings.Contains(out, "did not answer") {
		t.Errorf("no reason shown:\n%s", out)
	}
}

func TestArchiveDialog_FitsA24RowTerminal(t *testing.T) {
	var list []ipc.ArchivedSession
	for i := 0; i < 60; i++ {
		s := archived("pane-00000001", strings.Repeat("long ", 30))
		s.LastPrompt = strings.Repeat("prompt ", 30)
		list = append(list, s)
	}
	m, _ := archiveModel(list...)
	m.width, m.height = 80, 24
	m.archive.notice = "TEST"
	out := m.renderArchiveDialog()
	if h := strings.Count(out, "\n") + 1 + dialogVChrome; h > 24 {
		t.Errorf("the box is %d rows high", h)
	}
}

// No key acts on a row the user cannot see.
func TestArchiveDialog_NoActionWhileLoading(t *testing.T) {
	m, fake := archiveModel(archived("pane-00000001", "one"))
	m.archive.loading = true
	for _, k := range []string{"d", "y", "enter"} {
		var cmd tea.Cmd
		m, cmd = archivePress(m, k)
		runCmdNoWait(cmd)
	}
	if len(fake.sent) != 0 || m.archive.deleting.id != "" {
		t.Errorf("sent %d messages, deleting %q", len(fake.sent), m.archive.deleting)
	}
}

func TestArchiveDialog_FolderFieldBoundsAPasteAndHidesControls(t *testing.T) {
	m, _ := archiveModel(archived("pane-00000001", "one"))
	m.archive.folderFor, m.dialogEdit, m.dialogInput = archiveRef{id: "pane-00000001"}, true, "/a "
	m = archiveUpdate(m, tea.PasteMsg{Content: strings.Repeat("x", archiveFolderMax)})
	if m.dialogInput != "/a " {
		t.Errorf("a paste over the limit was taken: %d bytes", len(m.dialogInput))
	}
	m = archiveUpdate(m, tea.PasteMsg{Content: "b\u202e "})
	if out := m.renderArchiveDialog(); strings.Contains(out, "\u202e") {
		t.Error("a direction override reached the screen")
	}
	m, _ = archivePress(m, "enter")
	if m.archive.actGen == "" || m.dialogEdit {
		t.Error("the folder was not sent")
	}
}

// A paste on the list must not reach the hidden pane's shell.
func TestArchiveDialog_PasteDoesNotReachThePane(t *testing.T) {
	m, _ := archiveModel(archived("pane-00000001", "one"))
	m.inputCh = make(chan paneInput, 4)
	mdl, _ := m.Update(tea.PasteMsg{Content: "TEST"})
	if n := len(mdl.(Model).inputCh); n != 0 {
		t.Errorf("%d pastes went to the pane", n)
	}
}

func TestArchivePane_ConfirmSendsTheRequest(t *testing.T) {
	m, fake := archiveModel()
	m.dialog = dialogNone
	pane := m.projects[0].tabs[0].ActivePaneModel()
	pane.GitUpstream, pane.GitAhead = true, 2
	m.projects[0].Dest = "TEST-host"
	mdl, _ := m.openArchivePaneConfirm()
	m = mdl.(Model)
	if out := stripANSI(m.renderConfirmDialog()); !strings.Contains(out, "Archive pane") || !strings.Contains(out, "not pushed: 2") {
		t.Errorf("confirm text:\n%s", out)
	}
	mdl, cmd := m.handleConfirmKey(keyPressFor("enter"))
	m = mdl.(Model)
	runCmdNoWait(cmd)
	var req ipc.ArchivePaneReqPayload
	if !decodeSent(t, fake, ipc.MsgArchivePaneReq, &req) || req.PaneID != "pane-0000aaaa" {
		t.Errorf("request = %+v", req)
	}
	if m.dialog != dialogNone {
		t.Error("the confirm stayed open")
	}
	if got := fake.sent[len(fake.sent)-1].Origin; got != "TEST-host" {
		t.Errorf("sent to %q, want the pane's own daemon", got)
	}
}

func TestCtxMenu_ArchiveRowOnlyWhereItAppliesAndFits(t *testing.T) {
	has := func(m Model, p *PaneModel) bool {
		for _, it := range m.buildCtxMenuItems(p) {
			if it.id == ctxActArchive {
				return true
			}
		}
		return false
	}
	m := newSplitDragTestModel(t)
	p := m.curTabs()[0].Root.Left.Pane
	p.Type = "terminal"
	if has(*m, p) {
		t.Error("a terminal offers Archive")
	}
	p.Type = "claude-code"
	if !has(*m, p) {
		t.Error("a Claude pane does not offer Archive")
	}
	p.SandboxKind = sandboxKindDocker
	if has(*m, p) {
		t.Error("a sandbox pane offers Archive")
	}
	p.SandboxKind = ""
	m.height = ctxArchiveMinHeight - 1
	if has(*m, p) {
		t.Error("the row is there on a terminal it does not fit")
	}
}

func TestLastPathPart_BothSeparators(t *testing.T) {
	for in, want := range map[string]string{"/a/b": "b", `C:\a\b\`: "b", "b": "b", "": "", "/": ""} {
		if got := lastPathPart(in); got != want {
			t.Errorf("lastPathPart(%q) = %q, want %q", in, got, want)
		}
	}
}
