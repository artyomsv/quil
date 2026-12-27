package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/ipc"
)

// archiveArrives delivers a daemon message the way the listen loop does.
func archiveArrives(t *testing.T, m Model, typ, id string, payload any) Model {
	t.Helper()
	src := newFakeConn()
	msg, err := ipc.NewMessage(typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	msg.ID = id
	src.recv <- msg
	listener := m
	listener.client = src
	return archiveUpdate(m, listener.listenForMessages()())
}

// archiveUpdate drops the command: it only re-arms the listen loop or a timer.
func archiveUpdate(m Model, msg tea.Msg) Model {
	next, _ := m.Update(msg)
	return next.(Model)
}

func TestArchive_ListArrivesThroughTheListenLoop(t *testing.T) {
	m, fake := archiveModel()
	m.dialog = dialogNone
	mdl, cmd := m.executePaletteCommand(paletteCommand{action: palActArchive, enabled: true})
	m = mdl.(Model)
	runCmdNoWait(cmd)
	var req struct{}
	if m.dialog != dialogArchive || !m.archive.loading || !decodeSent(t, fake, ipc.MsgArchiveListReq, &req) {
		t.Fatalf("dialog=%v loading=%v: no list was asked for", m.dialog, m.archive.loading)
	}
	if out := stripANSI(m.renderArchiveDialog()); !strings.Contains(out, "Loading") {
		t.Errorf("no loading line:\n%s", out)
	}
	resp := ipc.ArchiveListRespPayload{Unreadable: 2, Sessions: []ipc.ArchivedSession{
		archived("pane-00000001", "one"), archived("pane-00000002", "two")}}
	if got := archiveArrives(t, m, ipc.MsgArchiveListResp, "stale", resp); !got.archive.loading {
		t.Error("an answer to another request was applied")
	}
	m = archiveArrives(t, m, ipc.MsgArchiveListResp, m.archive.gen, resp)
	out := stripANSI(m.renderArchiveDialog())
	for _, want := range []string{"one", "two", "b-one", "cannot be read: 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not shown:\n%s", want, out)
		}
	}
	m, _ = archivePress(m, "r")
	m = archiveArrives(t, m, ipc.MsgArchiveListResp, m.archive.gen, ipc.ArchiveListRespPayload{Truncated: true})
	if out := stripANSI(m.renderArchiveDialog()); !strings.Contains(out, "No archived sessions") || !strings.Contains(out, "Not all sessions") {
		t.Errorf("empty list:\n%s", out)
	}
}

func TestArchive_CtrlNKeyOpensTheList(t *testing.T) {
	m, _ := archiveModel()
	m.dialog, m.createPaneStep = dialogCreatePane, 1
	mdl, _ := m.handleCreatePaneKey(keyPressFor("a"))
	if mdl.(Model).dialog == dialogArchive {
		t.Error("the key works on a later step, where no footer names it")
	}
	m.createPaneStep = 0
	mdl, _ = m.handleCreatePaneKey(keyPressFor("a"))
	if mdl.(Model).dialog != dialogArchive {
		t.Error("the key did not open the list")
	}
}

func TestArchive_RestoreAndDeleteAnswers(t *testing.T) {
	m, _ := archiveModel(archived("pane-00000001", "one"))
	m, _ = archivePress(m, "enter")
	bad := archiveArrives(t, m, ipc.MsgArchiveRestoreResp, m.archive.actGen,
		ipc.ArchiveRestoreRespPayload{ID: "pane-00000001", Error: "TEST reason"})
	if out := stripANSI(bad.renderArchiveDialog()); bad.dialog != dialogArchive || !strings.Contains(out, "TEST reason") {
		t.Errorf("the reason is not shown:\n%s", out)
	}
	good := archiveArrives(t, m, ipc.MsgArchiveRestoreResp, m.archive.actGen,
		ipc.ArchiveRestoreRespPayload{ID: "pane-00000001", TabID: "tab-00000001"})
	if good.dialog != dialogNone {
		t.Error("the list stayed open after the session opened")
	}

	m = bad
	m, _ = archivePress(m, "d")
	m, _ = archivePress(m, "y")
	failed := archiveArrives(t, m, ipc.MsgArchiveDeleteResp, m.archive.actGen, ipc.ArchiveDeleteRespPayload{Error: "TEST busy"})
	if failed.archive.loading || !strings.Contains(failed.archive.notice, "TEST busy") {
		t.Errorf("after a failed delete: %+v", failed.archive)
	}
	m = archiveArrives(t, m, ipc.MsgArchiveDeleteResp, m.archive.actGen, ipc.ArchiveDeleteRespPayload{ID: "pane-00000001"})
	if !m.archive.loading {
		t.Error("the list was not read again after a delete")
	}
}

func TestArchive_PaneAnswersBecomeAFlash(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		resp       ipc.ArchivePaneRespPayload
	}{
		{"done", "Pane archived", ipc.ArchivePaneRespPayload{}},
		{"notice", "TEST notice", ipc.ArchivePaneRespPayload{Notice: "TEST notice"}},
		{"error", "Not archived: TEST reason", ipc.ArchivePaneRespPayload{Error: "TEST reason"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := archiveModel()
			mdl, _ := m.sendArchivePane()
			m = mdl.(Model)
			if got := archiveArrives(t, m, ipc.MsgArchivePaneResp, "stale", tt.resp); got.flashText != m.flashText {
				t.Error("an answer to another request changed the flash")
			}
			m = archiveArrives(t, m, ipc.MsgArchivePaneResp, m.archivePaneGen, tt.resp)
			if m.flashText != tt.want {
				t.Errorf("flash = %q, want %q", m.flashText, tt.want)
			}
		})
	}
}

// An older daemon answers with an error frame, a dead one with nothing.
func TestArchive_RefusalAndTimeoutReachTheUser(t *testing.T) {
	m, _ := archiveModel(archived("pane-00000001", "one"))
	mdl, _ := m.sendArchivePane()
	pane := mdl.(Model)
	got := archiveArrives(t, pane, ipc.MsgError, pane.archivePaneGen,
		ipc.ErrorPayload{Code: ipc.ErrCodeUnknownType, Type: ipc.MsgArchivePaneReq})
	if !strings.Contains(got.flashText, "too old") {
		t.Errorf("flash = %q", got.flashText)
	}
	m, _ = archivePress(m, "enter")
	m = archiveUpdate(m, archiveTimeoutMsg{typ: ipc.MsgArchiveRestoreReq, gen: m.archive.actGen})
	if m.archive.actGen != "" || m.archive.notice != errArchiveNoAnswer {
		t.Errorf("after the timeout: %+v", m.archive)
	}
}

func TestArchiveDialog_KeysAndFilter(t *testing.T) {
	var list []ipc.ArchivedSession
	for _, s := range []string{"alpha", "beta", "gamma"} {
		list = append(list, archived("pane-0000000"+string(rune('1'+len(list))), s))
	}
	m, _ := archiveModel(list...)
	for _, step := range []struct {
		key  string
		want int
	}{{"end", 2}, {"up", 1}, {"home", 0}, {"pgdown", 2}, {"down", 2}, {"pgup", 0}, {"up", 0}} {
		if m, _ = archivePress(m, step.key); m.archive.cursor != step.want {
			t.Errorf("after %s the cursor is %d, want %d", step.key, m.archive.cursor, step.want)
		}
	}
	for _, k := range []string{"/", "g", "a", "m"} {
		m, _ = archivePress(m, k)
	}
	if rows := m.visibleArchive(); len(rows) != 1 || rows[0].Title != "gamma" {
		t.Fatalf("filtered rows = %+v", rows)
	}
	for _, k := range []string{"z", "z", "z"} {
		m, _ = archivePress(m, k)
	}
	if out := stripANSI(m.renderArchiveDialog()); len(m.visibleArchive()) != 0 || strings.Contains(out, "alpha") {
		t.Errorf("a filter with no match:\n%s", out)
	}
	m.listFilter.reset()
	m, _ = archivePress(m, "r")
	if !m.archive.loading {
		t.Error("r did not read the list again")
	}
	m, _ = archivePress(m, "esc")
	if m.dialog != dialogNone {
		t.Error("Esc did not close the list")
	}
}

func TestArchiveDialog_FolderFieldEdits(t *testing.T) {
	m, fake := archiveModel(archived("pane-00000001", "one"))
	m.archive.folderFor, m.dialogEdit, m.dialogInput = archiveRef{id: "pane-00000001"}, true, "/a"
	m, _ = archivePress(m, "/")
	m, _ = archivePress(m, "d")
	mdl, _ := m.handleArchiveKey(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if m = mdl.(Model); m.dialogInput != "/a/" {
		t.Errorf("input = %q", m.dialogInput)
	}
	m.dialogInput = " "
	if m, _ = archivePress(m, "enter"); !m.dialogEdit || len(fake.sent) != 0 {
		t.Error("an empty folder was accepted")
	}
	if m, _ = archivePress(m, "esc"); m.dialogEdit || m.dialog != dialogArchive || m.archive.folderFor.id != "" {
		t.Error("Esc did not go back to the list")
	}
}

func TestArchivePane_NotOfferedForATerminal(t *testing.T) {
	m := modelWithPanes(&PaneModel{ID: "pane-0000aaaa", Type: "terminal"})
	mdl, _ := m.executePaletteCommand(paletteCommand{action: palActArchivePane, enabled: true})
	if got := mdl.(Model); got.dialog == dialogConfirm || !strings.Contains(got.flashText, "only Claude Code and Codex") {
		t.Errorf("dialog=%v flash=%q", got.dialog, got.flashText)
	}
}

// The list arrives in pages, so the filter covers every session.
func TestArchive_NextPageIsAddedToTheList(t *testing.T) {
	m, fake := archiveModel()
	runCmdNoWait(m.requestArchiveList())
	cmd := m.applyArchiveList(archiveListMsg{gen: m.archive.gen, resp: ipc.ArchiveListRespPayload{
		Truncated: true, Sessions: []ipc.ArchivedSession{archived("pane-00000001", "one")}}})
	fake.sent = nil
	runCmdNoWait(cmd)
	var req ipc.ArchiveListReqPayload
	if !decodeSent(t, fake, ipc.MsgArchiveListReq, &req) || req.Offset != 1 {
		t.Fatalf("next page request = %+v", req)
	}
	m.applyArchiveList(archiveListMsg{gen: m.archive.gen, resp: ipc.ArchiveListRespPayload{
		Sessions: []ipc.ArchivedSession{archived("pane-00000001", "one"), archived("pane-00000002", "two")}}})
	if len(m.archive.sessions) != 2 || m.archive.truncated {
		t.Errorf("sessions = %+v, truncated %v", m.archive.sessions, m.archive.truncated)
	}
}

// The restored tab is this client's own request: the typing guard must let the
// first keys through to it, and a restore that failed must not leave a token.
func TestArchive_RestoreRecordsItsTabRequest(t *testing.T) {
	m, _ := archiveModel(archived("pane-00000001", "one"))
	key := requestedTabKey("", "proj-a")
	m, _ = archivePress(m, "enter")
	if m.requestedTab[key].target != pendingTabCreateToken {
		t.Fatal("no tab request was recorded")
	}
	m = archiveArrives(t, m, ipc.MsgArchiveRestoreResp, m.archive.actGen, ipc.ArchiveRestoreRespPayload{Error: "TEST"})
	if _, there := m.requestedTab[key]; there {
		t.Error("the request outlived the failed restore")
	}
}

func TestArchivePane_UnknownWorkStateAsksAgain(t *testing.T) {
	m, fake := archiveModel()
	m.dialog = dialogNone
	mdl, _ := m.openArchivePaneConfirm()
	mdl, _ = mdl.(Model).handleConfirmKey(keyPressFor("enter"))
	m = mdl.(Model)
	m = archiveArrives(t, m, ipc.MsgArchivePaneResp, m.archivePaneGen,
		ipc.ArchivePaneRespPayload{PaneID: "pane-0000aaaa", Error: "TEST", WorkUnknown: true})
	if out := stripANSI(m.renderConfirmDialog()); m.dialog != dialogConfirm || !strings.Contains(out, "cannot see whether") {
		t.Fatalf("no second question:\n%s", out)
	}
	fake.sent = nil
	_, cmd := m.handleConfirmKey(keyPressFor("enter"))
	runCmdNoWait(cmd)
	var req ipc.ArchivePaneReqPayload
	if !decodeSent(t, fake, ipc.MsgArchivePaneReq, &req) || !req.StopUnknown || req.PaneID != "pane-0000aaaa" {
		t.Errorf("request = %+v", req)
	}
}

func TestArchive_ListErrors(t *testing.T) {
	m, _ := archiveModel()
	m.requestArchiveList()
	m.applyArchiveList(archiveListMsg{gen: m.archive.gen, resp: ipc.ArchiveListRespPayload{Error: "TEST error"}})
	if m.archive.err != "TEST error" || m.archive.loading {
		t.Fatalf("err = %q, loading %v", m.archive.err, m.archive.loading)
	}
	// A later page that fails keeps the rows that arrived.
	m.requestArchiveList()
	m.applyArchiveList(archiveListMsg{gen: m.archive.gen, resp: ipc.ArchiveListRespPayload{
		Truncated: true, Sessions: []ipc.ArchivedSession{archived("pane-00000001", "one")}}})
	m.applyArchiveList(archiveListMsg{gen: m.archive.gen, resp: ipc.ArchiveListRespPayload{Error: "TEST error"}})
	if len(m.archive.sessions) != 1 || !m.archive.truncated || m.archive.err != "" {
		t.Errorf("sessions %d, truncated %v, err %q", len(m.archive.sessions), m.archive.truncated, m.archive.err)
	}
}

// The answer can come after Esc. The token must go then too, or another
// client's next tab passes for ours and takes the user's keys.
func TestArchive_FailedRestoreForgetsItsTabAfterTheDialogClosed(t *testing.T) {
	key := requestedTabKey("", "proj-a")
	for _, how := range []string{"refused", "no answer"} {
		m, _ := archiveModel(archived("pane-00000001", "one"))
		m, _ = archivePress(m, "enter")
		gen := m.archive.actGen
		m.closeArchive()
		if how == "refused" {
			m.applyArchiveRestore(archiveRestoreMsg{gen: gen, resp: ipc.ArchiveRestoreRespPayload{Error: "TEST"}})
		} else {
			m.applyArchiveFailure(ipc.MsgArchiveRestoreReq, gen, errArchiveNoAnswer)
		}
		if _, there := m.requestedTab[key]; there || len(m.archiveTabs) != 0 {
			t.Errorf("%s: the tab request is still there", how)
		}
	}
	// A tab the user asked for since then is another request.
	m, _ := archiveModel(archived("pane-00000001", "one"))
	m, _ = archivePress(m, "enter")
	gen := m.archive.actGen
	m.recordRequestedTab("", "proj-a", "tab-0000aaaa", "")
	m.applyArchiveRestore(archiveRestoreMsg{gen: gen, resp: ipc.ArchiveRestoreRespPayload{Error: "TEST"}})
	if m.requestedTab[key].target != "tab-0000aaaa" {
		t.Error("a newer request was dropped")
	}
}

// Another confirm between the two questions must not lend its name.
func TestArchivePane_SecondQuestionNamesItsOwnPane(t *testing.T) {
	m, _ := archiveModel()
	m.dialog = dialogNone
	mdl, _ := m.openArchivePaneConfirm()
	mdl, _ = mdl.(Model).handleConfirmKey(keyPressFor("enter"))
	m = mdl.(Model)
	m.confirmName = "TEST other"
	m.applyArchivePane(archivePaneMsg{gen: m.archivePaneGen, resp: ipc.ArchivePaneRespPayload{
		PaneID: "pane-0000aaaa", Error: "TEST", WorkUnknown: true}})
	out := stripANSI(m.renderConfirmDialog())
	if !strings.Contains(out, "TEST pane") || strings.Contains(out, "TEST other") {
		t.Errorf("the question names another pane:\n%s", out)
	}
}

// The list can be read again between the two keys. The delete is for the row
// the user saw, not for what now has its id.
func TestArchiveDialog_DeleteKeepsTheRevisionTheUserSaw(t *testing.T) {
	m, fake := archiveModel(archived("pane-00000001", "one"))
	m, _ = archivePress(m, "d")
	m.archive.sessions = []ipc.ArchivedSession{archived("pane-00000001", "newer")}
	_, cmd := archivePress(m, "y")
	runCmdNoWait(cmd)
	var req ipc.ArchiveDeleteReqPayload
	if !decodeSent(t, fake, ipc.MsgArchiveDeleteReq, &req) || req.Rev != "rev-one" {
		t.Errorf("request = %+v, want the first revision", req)
	}
}
