package tui

import (
	"fmt"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/kubediscover"
)

// --- directory browser (setup dialog, project form, template dialog) ---

var lfBrowseEntries = []string{"..", "Desktop", "Documents", "old-repos", "repos"}

// lfBrowseDialogs builds one Model per dialog that shows the directory
// browser, each with the browser focused and the same listing loaded.
func lfBrowseDialogs(t *testing.T) map[string]Model {
	t.Helper()
	seed := func(m Model) Model {
		m.width, m.height = 120, 50
		m.cfg = config.Default()
		m.cwdBrowseDir = "/home/u"
		m.cwdBrowseParent = "/home"
		m.cwdBrowseEntries = append([]string(nil), lfBrowseEntries...)
		return m
	}
	setup := seed(Model{
		dialog:         dialogCreatePaneSetup,
		pluginRegistry: registryWithAICWD(t),
		selectedPlugin: "ai",
	})
	project := seed(Model{dialog: dialogProjectNew})
	for i, kind := range project.projectFormVisibleRows() {
		if kind == projectRowRootDir {
			project.projectFormCursor = i
		}
	}
	template := seed(Model{dialog: dialogNewTemplate})
	template.templateUI.row = templateRowDirectory
	return map[string]Model{"setup": setup, "project": project, "template": template}
}

// lfBoxRows counts the rows of the dialog box renderDialog draws. renderDialog
// places the box in the whole terminal, so the height of its OUTPUT never
// changes; the rows that carry the box's own border are what a filter must not
// add to or take from.
func lfBoxRows(m Model) int {
	n := 0
	for _, line := range strings.Split(stripANSI(m.renderDialog()), "\n") {
		if strings.ContainsAny(line, "│╭╰") {
			n++
		}
	}
	return n
}

// lfBrowseShown is the entry names the browser draws, in order.
func lfBrowseShown(m Model) []string {
	var out []string
	for _, i := range m.browseView() {
		out = append(out, m.cwdBrowseEntries[i])
	}
	return out
}

func TestDirBrowseFilter_NarrowsPrefixFirst(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			if m.listFilterScope() != m.dirBrowseScope() {
				t.Fatalf("fixture: the browser does not have the keyboard (scope %q)", m.listFilterScope())
			}
			m = lfType(t, m, "rep")
			got := lfBrowseShown(m)
			if want := []string{"repos", "old-repos"}; fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("shown = %v, want %v (prefix match first, no ..)", got, want)
			}
			if m.cwdBrowseEntries[m.cwdBrowseCursor] != "repos" {
				t.Errorf("cursor on %q, want the best match repos", m.cwdBrowseEntries[m.cwdBrowseCursor])
			}
			// h j k l are text while typing, never navigation.
			m = lfPress(t, m, "esc")
			m = lfType(t, m, "hjkl")
			if m.listFilter.query != "hjkl" {
				t.Errorf("query = %q, want hjkl typed as text", m.listFilter.query)
			}
			if m.browse.pending {
				t.Error("typing h or l navigated the browser")
			}
		})
	}
}

func TestDirBrowseFilter_EnterDescendsAndClears(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			m = lfType(t, m, "rep")
			m = lfPress(t, m, "enter")
			if !m.browse.pending || m.browse.path != "/home/u" || m.browse.child != "repos" {
				t.Fatalf("browse = %+v, want a request for child repos of /home/u", m.browse)
			}
			if m.listFilter != (listFilter{}) {
				t.Errorf("filter = %+v after Enter, want it cleared", m.listFilter)
			}
		})
	}
}

// A separator typed into a query descends into the match and keeps typing, so
// "rep/x" walks a level and then narrows the next listing.
func TestDirBrowseFilter_SlashDescendsAndKeepsTyping(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			m = lfType(t, m, "rep")
			m = lfPress(t, m, "/")
			if !m.browse.pending || m.browse.child != "repos" {
				t.Fatalf("browse = %+v, want a request for child repos", m.browse)
			}
			if !m.listFilter.typing || m.listFilter.query != "" {
				t.Fatalf("filter = %+v, want still typing with an empty query", m.listFilter)
			}
			// The next level lands.
			m.browse.pending = false
			m.applyBrowseListing("/home/u/repos", []ipc.BrowseEntry{
				{Name: "quil", IsDir: true}, {Name: "notes", IsDir: true},
			}, true, "")
			m = lfPress(t, m, "q")
			if got := lfBrowseShown(m); fmt.Sprint(got) != fmt.Sprint([]string{"quil"}) {
				t.Errorf("shown = %v after typing q in the new level, want [quil]", got)
			}

			// A separator with nothing typed, or with no match, does nothing.
			m2 := lfPress(t, lfBrowseDialogs(t)[name], "/", "/")
			if m2.browse.pending {
				t.Error("a separator on an empty query navigated")
			}
			m3 := lfPress(t, lfType(t, lfBrowseDialogs(t)[name], "zzz"), "/")
			if m3.browse.pending {
				t.Error("a separator with no match navigated")
			}
		})
	}
}

func TestDirBrowseFilter_EscClearsThenBacksOut(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			opened := m.dialog
			m = lfType(t, m, "rep")
			m = lfPress(t, m, "esc")
			if m.dialog != opened {
				t.Fatalf("the first Esc left the dialog (%v), want it to clear the filter only", m.dialog)
			}
			if m.listFilter != (listFilter{}) {
				t.Fatalf("filter = %+v after Esc, want it cleared", m.listFilter)
			}
			if len(lfBrowseShown(m)) != len(lfBrowseEntries) {
				t.Errorf("shown = %v, want the whole listing back", lfBrowseShown(m))
			}
			m = lfPress(t, m, "esc")
			if m.dialog == opened {
				t.Error("the second Esc did nothing; with no filter it is the dialog's own Esc")
			}
		})
	}
}

// Review focus 4, for the browser: nothing matched, so Enter has no row.
func TestDirBrowseFilter_NotFound(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			opened := m.dialog
			m = lfType(t, m, "zzz")
			if n := len(lfBrowseShown(m)); n != 0 {
				t.Fatalf("%d rows shown for a query that matches nothing", n)
			}
			if frame := stripANSI(m.renderDialog()); !strings.Contains(frame, `"zzz" not found`) {
				t.Errorf("the dialog does not say the query matched nothing:\n%s", frame)
			}
			m = lfPress(t, m, "enter")
			if m.browse.pending {
				t.Error("Enter navigated with no row on screen")
			}
			if m.dialog != opened {
				t.Error("Enter submitted the dialog with no row on screen")
			}
		})
	}
}

// Review focus 2, for the browser: a listing landing under a kept filter must
// leave the cursor on a row that is shown.
func TestDirBrowseFilter_ListingReplacedWhileFiltered(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			m = lfType(t, m, "rep")
			m.cwdBrowseCursor = 4
			m.applyBrowseListing("/srv", []ipc.BrowseEntry{{Name: "report", IsDir: true}}, true, "")
			view := m.browseView()
			if len(view) != 1 || m.cwdBrowseEntries[view[0]] != "report" {
				t.Fatalf("shown = %v, want [report]", lfBrowseShown(m))
			}
			if posInView(view, m.cwdBrowseCursor) < 0 {
				t.Errorf("cursor %d is not on a shown row", m.cwdBrowseCursor)
			}
			m.applyBrowseListing("/empty", nil, false, "")
			_ = m.renderDialog() // must not index past an empty view
		})
	}
}

// The filter must not change the dialog's height: renderDialog centres the
// box and does not clip, so a box that resizes leaves the old one painted.
func TestDirBrowseFilter_HeightStable(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			height := lfBoxRows
			base := height(m)
			if got := height(lfPress(t, m, "/")); got != base {
				t.Errorf("height while typing = %d, want %d", got, base)
			}
			if got := height(lfType(t, m, "rep")); got != base {
				t.Errorf("height with matches = %d, want %d", got, base)
			}
			if got := height(lfType(t, m, "zzz")); got != base {
				t.Errorf("height with no match = %d, want %d", got, base)
			}
		})
	}
}

// One handler serves all three dialogs: the same keys must move the same
// cursor to the same place in each.
func TestDirBrowse_ThreeDialogsShareOneHandler(t *testing.T) {
	type state struct{ cursor, scroll int }
	got := map[string]state{}
	for name, m := range lfBrowseDialogs(t) {
		long := make([]string, 0, 40)
		long = append(long, "..")
		for i := 1; i < 40; i++ {
			long = append(long, fmt.Sprintf("d%02d", i))
		}
		m.cwdBrowseEntries = long
		m = lfPress(t, m, "down", "down", "pgdown", "pgdown", "up", "end", "home", "pgdown")
		got[name] = state{m.cwdBrowseCursor, m.cwdBrowseScroll}
	}
	if got["setup"] != got["project"] || got["setup"] != got["template"] {
		t.Fatalf("the dialogs disagree after the same keys: %+v", got)
	}
	if got["setup"].cursor != browserVisibleRows {
		t.Errorf("cursor = %d, want %d after the script", got["setup"].cursor, browserVisibleRows)
	}
}

func TestPickFilter_SyncsSelectionAndHidesBrowse(t *testing.T) {
	m := recentPickModel(t, []string{"/work/alpha", "/work/beta", "/work/gamma"})
	m.width, m.height = 120, 50
	m = lfType(t, m, "/work/g")
	view := m.pickView()
	if len(view) != 1 || view[0] != 2 {
		t.Fatalf("view = %v, want only gamma (2) and no Browse row", view)
	}
	if m.cwdBrowseDir != "/work/gamma" {
		t.Errorf("cwdBrowseDir = %q, want the highlighted match", m.cwdBrowseDir)
	}
	base := lfBoxRows(recentPickModelSized(t))
	if got := lfBoxRows(m); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}
}

func recentPickModelSized(t *testing.T) Model {
	t.Helper()
	m := recentPickModel(t, []string{"/work/alpha", "/work/beta", "/work/gamma"})
	m.width, m.height = 120, 50
	return m
}

// --- setup dialog: session picker and kube contexts ---

func lfSetupField(t *testing.T, m Model, kind string) Model {
	t.Helper()
	p := m.pluginRegistry.Get(m.selectedPlugin)
	for i := 0; i < m.setupFieldCount(p); i++ {
		if k, _ := m.setupFieldKind(p, i); k == kind {
			m.setupFieldCursor = i
			return m
		}
	}
	t.Fatalf("the %q plugin has no %q field", m.selectedPlugin, kind)
	return m
}

func lfSessionModel(t *testing.T) Model {
	t.Helper()
	m := Model{
		dialog: dialogCreatePaneSetup, pluginRegistry: registryWithSessionsPlugin(t), selectedPlugin: "ai",
		width: 120, height: 50, cfg: config.Default(),
		sessionState: sessionScanReady,
		sessionRows: []ipc.ClaudeSessionInfo{
			{ID: "11111111-1111-4111-8111-111111111111", Title: "fix the resize bug"},
			{ID: "22222222-2222-4222-8222-222222222222", Title: "write release notes", InUsePaneID: "pane-x"},
			{ID: "33333333-3333-4333-8333-333333333333", Title: "release checklist"},
		},
	}
	m = lfSetupField(t, m, "session")
	// What Update records once the field has the keyboard.
	m.listFilterOwner = m.listFilterScope()
	return m
}

func TestSessionFilter_CursorIsTheFilteredSession(t *testing.T) {
	m := lfSessionModel(t)
	m = lfType(t, m, "release")
	view := m.sessionView()
	if fmt.Sprint(view) != fmt.Sprint([]int{3, 2}) {
		t.Fatalf("view = %v, want [3 2]: the prefix match first, no New session row", view)
	}
	s := m.sessionRowAt(m.sessionCursor)
	if s == nil || s.Title != "release checklist" {
		t.Fatalf("cursor row = %+v, want the release checklist session", s)
	}
	// The in-use row still holds the cursor and still refuses Enter.
	m = lfPress(t, m, "down")
	if s := m.sessionRowAt(m.sessionCursor); s == nil || s.InUsePaneID == "" {
		t.Fatalf("cursor row = %+v, want the in-use session", s)
	}
	m = lfPress(t, m, "enter")
	if m.dialog != dialogCreatePaneSetup || m.selectedSessionID != "" {
		t.Errorf("Enter on an in-use session was accepted (dialog %v, selected %q)", m.dialog, m.selectedSessionID)
	}
}

func TestSessionFilter_NoMatchAndListReplaced(t *testing.T) {
	m := lfSessionModel(t)
	m = lfType(t, m, "zzz")
	m = lfPress(t, m, "enter")
	if m.dialog != dialogCreatePaneSetup {
		t.Fatal("Enter submitted with no session on screen")
	}
	if !strings.Contains(stripANSI(m.renderDialog()), `"zzz" not found`) {
		t.Error("the picker does not say the query matched nothing")
	}

	// Review focus 2: a rescan lands under a kept filter.
	m = lfSessionModel(t)
	m = lfType(t, m, "release")
	m.sessionScanCWD = "/w"
	m = m.applyClaudeSessions(ipc.ClaudeSessionsRespPayload{CWD: "/w", Sessions: []ipc.ClaudeSessionInfo{
		{ID: "44444444-4444-4444-8444-444444444444", Title: "unrelated"},
		{ID: "55555555-5555-4555-8555-555555555555", Title: "release train"},
	}})
	if s := m.sessionRowAt(m.sessionCursor); s == nil || s.Title != "release train" {
		t.Errorf("cursor row = %+v after the list was replaced, want the one match", s)
	}
}

func TestSetupFilter_TabToAnotherFieldClears(t *testing.T) {
	m := lfSessionModel(t)
	m = lfType(t, m, "release")
	m = lfPress(t, m, "tab")
	// handleDialogKey does not run Update's choke point; do what it does.
	m.syncListFilterScope()
	if m.listFilter != (listFilter{}) {
		t.Errorf("filter = %+v after Tab, want it dropped", m.listFilter)
	}
}

func lfKubeModel(t *testing.T) Model {
	t.Helper()
	m := Model{
		dialog: dialogCreatePaneSetup, pluginRegistry: registryWithK9s(t), selectedPlugin: "k9s",
		width: 120, height: 50, cfg: config.Default(),
		kubeContexts: []kubediscover.Context{
			{Name: "dev-east"}, {Name: "prod-east", Namespace: "payments"}, {Name: "prod-west"},
		},
	}
	return lfSetupField(t, m, "kube")
}

// kubeCursor IS the committed context, so under a filter it must name the row
// on screen — never "row N of the filtered list" read as a source index.
func TestKubeFilter_CursorIsTheHighlightedContext(t *testing.T) {
	m := lfKubeModel(t)
	m = lfType(t, m, "west")
	if m.kubeCursor != 3 {
		t.Fatalf("kubeCursor = %d, want 3 (prod-west as a source row)", m.kubeCursor)
	}
	base := lfBoxRows(lfKubeModel(t))
	if got := lfBoxRows(m); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}

	m = lfPress(t, lfType(t, lfKubeModel(t), "zzz"), "enter")
	if m.dialog != dialogCreatePaneSetup {
		t.Error("Enter submitted with no context on screen")
	}
	if m.kubeCursor != 0 {
		t.Errorf("kubeCursor = %d after a query with no match, want it left at 0", m.kubeCursor)
	}
}

// --- input history and shortcuts ---

func lfHistoryModel() Model {
	m := historyModel(0, 120, 40)
	m.dialog = dialogCommandHistory
	m.history.entries = []ipc.HistoryEntryMeta{
		{TsMs: 100, Preview: "add a retry to the uploader"},
		{TsMs: 200, Preview: "retry the flaky test"},
		{TsMs: 300, Preview: "rename the config key"},
	}
	return m
}

func TestHistoryFilter_EnterFetchesTheFilteredEntry(t *testing.T) {
	m := lfHistoryModel()
	m = lfType(t, m, "retry")
	if fmt.Sprint(m.historyView()) != fmt.Sprint([]int{1, 0}) {
		t.Fatalf("view = %v, want [1 0] (prefix match first)", m.historyView())
	}
	if got := m.history.entries[m.history.cursor].TsMs; got != 200 {
		t.Fatalf("cursor entry ts = %d, want 200 — Enter opens entries[cursor]", got)
	}
	m = lfPress(t, m, "down")
	if got := m.history.entries[m.history.cursor].TsMs; got != 100 {
		t.Errorf("after down, cursor entry ts = %d, want 100 (the next SHOWN row)", got)
	}
	m = lfPress(t, m, "down")
	if got := m.history.entries[m.history.cursor].TsMs; got != 100 {
		t.Errorf("down past the last shown row moved to ts %d", got)
	}
}

func TestHistoryFilter_EscClearsThenCloses(t *testing.T) {
	m := lfType(t, lfHistoryModel(), "retry")
	m = lfPress(t, m, "esc")
	if m.dialog != dialogCommandHistory || m.listFilter != (listFilter{}) {
		t.Fatalf("after one Esc: dialog %v filter %+v; want the modal open and the filter gone", m.dialog, m.listFilter)
	}
	if got := m.history.entries[m.history.cursor].TsMs; got != 200 {
		t.Errorf("cursor entry ts = %d after clearing, want it left on the same entry (200)", got)
	}
	m = lfPress(t, m, "esc")
	if m.dialog != dialogNone {
		t.Error("the second Esc did not close the modal")
	}
}

func TestHistoryFilter_NoMatchAndWidth(t *testing.T) {
	m := lfType(t, lfHistoryModel(), "zzz")
	if got, _ := m.handleDialogKey(lfKey(t, "enter")); got.(Model).dialog != dialogCommandHistory {
		t.Error("Enter left the modal with no entry on screen")
	}
	base := lipgloss.Height(lfHistoryModel().renderCommandHistory())
	if got := lipgloss.Height(m.renderCommandHistory()); got != base {
		t.Errorf("height with no match = %d, want %d", got, base)
	}
	// At the minimum terminal width every line must still fit the box.
	narrow := lfHistoryModel()
	narrow.width = 40
	narrow = lfType(t, narrow, "retry the flaky test and more text than fits")
	inner := narrow.historyInnerWidth()
	for i, line := range strings.Split(narrow.renderCommandHistory(), "\n") {
		if w := lipgloss.Width(line); w > inner {
			t.Errorf("line %d is %d cells, inner width %d: %q", i, w, inner, stripANSI(line))
		}
	}
}

func TestShortcutsFilter_MatchesAndKeepsLettersAsText(t *testing.T) {
	fresh := func() Model {
		m := Model{dialog: dialogShortcuts, width: 120, height: 40, cfg: config.Default()}
		m.initKeymap()
		return m
	}
	m := fresh()
	list := shortcutsList(&m)
	// A plain word from some row's own description: at least four ASCII
	// letters, so it is typable and narrows the list.
	word := ""
	for _, row := range list {
		for _, f := range strings.Fields(row.desc) {
			if len(f) >= 4 && strings.Trim(strings.ToLower(f), "abcdefghijklmnopqrstuvwxyz") == "" {
				word = strings.ToLower(f)
			}
		}
	}
	if word == "" {
		t.Fatalf("no plain word found in %d shortcut descriptions", len(list))
	}

	// g and G are navigation unfiltered, text while typing.
	m = lfType(t, m, "gG")
	if m.listFilter.query != "gG" {
		t.Fatalf("query = %q, want gG typed as text", m.listFilter.query)
	}
	m = lfPress(t, m, "esc")
	m = lfType(t, m, word)
	view := m.shortcutsView()
	if len(view) == 0 {
		t.Fatalf("no row matched %q, a word from a row's own description", word)
	}
	for _, i := range view {
		if !strings.Contains(strings.ToLower(list[i].desc+" "+list[i].key), word) {
			t.Errorf("row %d (%q / %q) is shown but does not contain %q", i, list[i].key, list[i].desc, word)
		}
	}
	if posInView(view, m.shortcutsCursor) < 0 {
		t.Errorf("cursor %d is not on a shown row", m.shortcutsCursor)
	}
	base := lipgloss.Height(fresh().renderShortcutsDialog())
	if got := lipgloss.Height(m.renderShortcutsDialog()); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}
}

// --- lists on dialogCursor ---

func TestCreatePaneFilter_SelectsTheFilteredRow(t *testing.T) {
	m := Model{dialog: dialogCreatePane, pluginRegistry: registryWithOverlayTools(t), width: 120, height: 40, cfg: config.Default()}
	cats := m.createPaneCategories()
	// The category holding the yazi fixture plugin, and yazi's row in it.
	ci := -1
	for i, c := range cats {
		for _, p := range c.plugins {
			if p.Name == "yazi" {
				ci = i
			}
		}
	}
	if ci < 0 {
		t.Fatalf("fixture: no category holds yazi (%d categories)", len(cats))
	}
	m = lfType(t, m, strings.ToLower(cats[ci].label))
	if cats[m.dialogCursor].label != cats[ci].label {
		t.Fatalf("dialogCursor on %q, want the category typed (%q)", cats[m.dialogCursor].label, cats[ci].label)
	}
	m = lfPress(t, m, "enter")
	if m.createPaneStep != 1 || cats[m.selectedCategory].label != cats[ci].label {
		t.Fatalf("step %d category %d, want step 1 in %q", m.createPaneStep, m.selectedCategory, cats[ci].label)
	}
	if m.listFilter != (listFilter{}) {
		t.Errorf("filter = %+v on the next step, want it dropped with the pick", m.listFilter)
	}

	// Step 1: the cursor is a source index, so it names the plugin on screen.
	plugins := m.createPaneCategories()[m.selectedCategory].plugins
	base := lipgloss.Height(m.renderCreatePaneDialog())
	m = lfType(t, m, "yaz")
	if plugins[m.dialogCursor].Name != "yazi" {
		t.Fatalf("dialogCursor on %q, want yazi", plugins[m.dialogCursor].Name)
	}
	if got := lipgloss.Height(m.renderCreatePaneDialog()); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}

	// Nothing matched: Enter selects nothing.
	none := Model{dialog: dialogCreatePane, pluginRegistry: m.pluginRegistry, width: 120, height: 40, cfg: config.Default()}
	none = lfPress(t, lfType(t, none, "zzzz"), "enter")
	if none.createPaneStep != 0 {
		t.Error("Enter advanced with no category on screen")
	}
}

func TestGitRepoPickFilter_CursorIsTheFilteredRepo(t *testing.T) {
	m := Model{
		dialog: dialogGitRepoPick, width: 120, height: 40, cfg: config.Default(),
		repoPickCandidates: []string{"/src/alpha", "/src/beta", "/src/gamma"},
		repoPickPlugin:     "lazygit",
	}
	m = lfType(t, m, "/src/b")
	if m.dialogCursor != 1 {
		t.Fatalf("dialogCursor = %d, want 1 (beta as a source row)", m.dialogCursor)
	}
	base := lipgloss.Height((Model{dialog: dialogGitRepoPick, width: 120, height: 40,
		repoPickCandidates: m.repoPickCandidates, repoPickPlugin: "lazygit"}).renderGitRepoPickDialog())
	if got := lipgloss.Height(m.renderGitRepoPickDialog()); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}
	m = lfPress(t, lfType(t, lfPress(t, m, "esc"), "zzz"), "enter")
	if m.dialog != dialogGitRepoPick {
		t.Error("Enter picked a repo with none on screen")
	}
}

func TestSettingsFilter_SlashIsInputInEditMode(t *testing.T) {
	m := Model{dialog: dialogSettings, width: 120, height: 40, cfg: config.Default()}
	fields := settingsFields()
	edit := -1
	for i, f := range fields {
		if !f.isBool && !f.submenu && !f.templateSettings && !f.keysSettings && !f.sandboxSettings {
			edit = i
			break
		}
	}
	if edit < 0 {
		t.Fatal("Settings has no plain editable row")
	}
	m.dialogCursor = edit
	m = lfPress(t, m, "enter")
	if !m.dialogEdit {
		t.Fatal("Enter did not start editing the row")
	}
	m.dialogInput = ""
	m = lfPress(t, m, "/")
	if m.listFilter.engaged() {
		t.Error("a slash typed into a value started the list filter")
	}
	if m.dialogInput != "/" {
		t.Errorf("dialogInput = %q, want the slash as ordinary input", m.dialogInput)
	}
}

func TestSettingsFilter_CursorIsTheFilteredRow(t *testing.T) {
	m := Model{dialog: dialogSettings, width: 120, height: 40, cfg: config.Default()}
	fields := settingsFields()
	target := len(fields) - 1
	m = lfType(t, m, strings.ToLower(fields[target].label))
	if fields[m.dialogCursor].label != fields[target].label {
		t.Fatalf("dialogCursor on %q, want %q", fields[m.dialogCursor].label, fields[target].label)
	}
	base := lipgloss.Height((Model{dialog: dialogSettings, width: 120, height: 40, cfg: config.Default()}).renderSettingsDialog())
	if got := lipgloss.Height(m.renderSettingsDialog()); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}
}

func TestNotifySettingsFilter_HeadingsHiddenAndHeightStable(t *testing.T) {
	rows := notifySettingsRows()
	m := Model{dialog: dialogNotifySettings, width: 120, height: 40, cfg: config.Default(),
		dialogCursor: firstNotifyRow(rows)}
	last := -1
	for i, r := range rows {
		if !r.heading {
			last = i
		}
	}
	base := lipgloss.Height(m.renderNotifySettingsDialog())
	m = lfType(t, m, strings.ToLower(rows[last].label))
	for _, i := range m.notifyRowsView() {
		if rows[i].heading {
			t.Errorf("heading %q is shown under a filter", rows[i].label)
		}
	}
	if rows[m.dialogCursor].label != rows[last].label {
		t.Fatalf("dialogCursor on %q, want %q", rows[m.dialogCursor].label, rows[last].label)
	}
	if got := lipgloss.Height(m.renderNotifySettingsDialog()); got != base {
		t.Errorf("height with a filter = %d, want %d", got, base)
	}
	// Unfiltered, the cursor still steps over headings.
	m = lfPress(t, m, "esc", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up", "up")
	if rows[m.dialogCursor].heading {
		t.Error("the cursor came to rest on a heading")
	}
}

// --- processes and agent worktrees ---

func TestProcFilter_FindsAProcessUnderACollapsedPane(t *testing.T) {
	m := procModel()
	m.proc.expandedTabs["tab-1"] = false
	m.proc.expandedPanes["pane-a"] = false
	if _, ok := rowWithPID(m.procRows(), 5301); ok {
		t.Fatal("fixture: esbuild is visible with the tree collapsed")
	}
	m = lfType(t, m, "esb")
	rows := m.procRows()
	if len(rows) != 1 || rows[0].pid != 5301 {
		t.Fatalf("rows = %+v, want only esbuild (5301)", rows)
	}
	if m.proc.expandedTabs["tab-1"] || m.proc.expandedPanes["pane-a"] {
		t.Error("searching changed what the user had expanded")
	}

	// K is text while typing: it must never open the kill confirm.
	typed := lfPress(t, m, "K")
	if typed.dialog == dialogConfirm {
		t.Fatal("K typed into the filter opened the kill confirm")
	}
	if typed.listFilter.query != "esbK" {
		t.Errorf("query = %q, want esbK", typed.listFilter.query)
	}
}

func TestProcFilter_KillTargetsTheFilteredRow(t *testing.T) {
	m := procModel()
	m.proc.expandedTabs["tab-1"] = false
	m.proc.expandedPanes["pane-a"] = false
	m = lfType(t, m, "esb")
	m = lfPress(t, m, "shift+enter", "K")
	if m.dialog != dialogConfirm || m.killPID != 5301 {
		t.Fatalf("dialog %v killPID %d, want the confirm for esbuild (5301)", m.dialog, m.killPID)
	}
	if m.listFilter.engaged() {
		t.Error("the filter survived the action")
	}
	// The row is shown in the tree for the return from the confirm.
	rows := m.procRows()
	if m.proc.cursor < 0 || m.proc.cursor >= len(rows) || rows[m.proc.cursor].pid != 5301 {
		t.Errorf("cursor is not on esbuild in the unfiltered tree (cursor %d of %d rows)", m.proc.cursor, len(rows))
	}
}

// Review focus 4: nothing matched, so K has no row.
func TestProcFilter_KDoesNothingWhenNotFound(t *testing.T) {
	m := lfPress(t, lfType(t, procModel(), "zzzz"), "shift+enter")
	if len(m.procRows()) != 0 {
		t.Fatalf("%d rows shown for a query that matches nothing", len(m.procRows()))
	}
	m = lfPress(t, m, "K", "enter")
	if m.dialog != dialogProcesses || m.killPID != 0 {
		t.Errorf("dialog %v killPID %d; want nothing to happen", m.dialog, m.killPID)
	}
	if !strings.Contains(stripANSI(m.renderProcessesDialog()), `"zzzz" not found`) {
		t.Error("the dialog does not say the query matched nothing")
	}
}

// Review focus 2: a report lands under a filter and adds a row above the
// cursor. The cursor must stay on the same process, not on the same index.
func TestProcFilter_ReportWhileFilteredKeepsTheRow(t *testing.T) {
	m := lfPress(t, lfType(t, procModel(), "e"), "shift+enter")
	rows := m.procRows()
	at := -1
	for i, r := range rows {
		if r.pid == 5301 {
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("fixture: esbuild is not among the rows matching e: %+v", rows)
	}
	m.proc.cursor = at

	next := procReport()
	next.Panes[0].Tree.Children = append([]ipc.ProcNode{{
		PID: 7000, Name: "eslint", Depth: 2, StartMS: 1,
	}}, next.Panes[0].Tree.Children...)
	m = m.applyResourceReport(next)

	rows = m.procRows()
	if m.proc.cursor >= len(rows) || rows[m.proc.cursor].pid != 5301 {
		t.Fatalf("cursor row pid = %d, want it still on esbuild (5301)", rows[m.proc.cursor].pid)
	}
}

func lfAgentWTModel() Model {
	m := Model{dialog: dialogAgentWorktrees, width: 120, height: 40, cfg: config.Default()}
	m.agentWT.entries = []ipc.AgentWorktreeInfo{
		{ID: "a", Kind: "worktree", Repo: "/r/one", Path: "/wt/login", Branch: "feat/login", PaneName: "agent-1", PaneLive: true},
		{ID: "b", Kind: "worktree", Repo: "/r/one", Path: "/wt/billing", Branch: "feat/billing", PaneName: "agent-2", PaneLive: true},
		{ID: "c", Kind: "branch", Repo: "/r/two", Branch: "fix/crash", PaneName: "agent-1", PaneLive: true},
	}
	return m
}

func TestAgentWTFilter_MatchesBranchPathOrPane(t *testing.T) {
	ids := func(m Model) string {
		var out []string
		for _, e := range m.visibleAgentWT() {
			out = append(out, e.ID)
		}
		return strings.Join(out, ",")
	}
	if got := ids(lfType(t, lfAgentWTModel(), "billing")); got != "b" {
		t.Errorf("billing shows %q, want b", got)
	}
	if got := ids(lfType(t, lfAgentWTModel(), "agent-1")); got != "a,c" {
		t.Errorf("agent-1 shows %q, want a,c in repository order", got)
	}
	if got := ids(lfType(t, lfAgentWTModel(), "/r/two")); got != "c" {
		t.Errorf("/r/two shows %q, want c", got)
	}
}

// f forgets with no confirm, so it must be text while typing and inert when
// nothing matched (review focus 4).
func TestAgentWTFilter_ForgetIsTextWhileTyping(t *testing.T) {
	m := lfType(t, lfAgentWTModel(), "f")
	if m.agentWT.notice != "" {
		t.Fatalf("typing f into the filter acted on a row (notice %q)", m.agentWT.notice)
	}
	if m.listFilter.query != "f" {
		t.Errorf("query = %q, want f", m.listFilter.query)
	}
	none := lfPress(t, lfType(t, lfAgentWTModel(), "zzz"), "shift+enter", "f", "enter")
	if none.agentWT.notice != "" || none.dialog != dialogAgentWorktrees {
		t.Errorf("a key acted with no row on screen (notice %q, dialog %v)", none.agentWT.notice, none.dialog)
	}
	if !strings.Contains(stripANSI(none.renderAgentWTDialog()), `"zzz" not found`) {
		t.Error("the view does not say the query matched nothing")
	}
}

func TestAgentWTFilter_EnterConfirmsTheFilteredEntry(t *testing.T) {
	base, _ := inputOrderTestModel(t, "pane-1", false)
	m := *base
	m.dialog, m.width, m.height, m.cfg = dialogAgentWorktrees, 120, 40, config.Default()
	m.agentWT.entries = lfAgentWTModel().agentWT.entries
	m = lfType(t, m, "crash")
	m = lfPress(t, m, "enter")
	if m.dialog != dialogConfirm || m.confirmID != "c" {
		t.Fatalf("dialog %v confirmID %q, want the confirm for entry c", m.dialog, m.confirmID)
	}
	if m.listFilter.engaged() {
		t.Error("the filter survived the pick")
	}
	if rows := m.visibleAgentWT(); m.agentWT.cursor >= len(rows) || rows[m.agentWT.cursor].ID != "c" {
		t.Errorf("cursor is not on entry c in the whole list (cursor %d)", m.agentWT.cursor)
	}
}

// --- notification sidebar ---

func lfSidebarModel(t *testing.T) Model {
	t.Helper()
	base, _ := inputOrderTestModel(t, "pane-1", true)
	m := *base
	m.cfg = config.Default()
	m.initKeymap()
	m.width, m.height = 120, 40
	m.notifications = NewNotificationCenter(40, 200)
	m.notifications.visible = true
	m.notifications.focused = true
	m.sidebarFocused = true
	m.notifications.AddEvent(ipc.PaneEventPayload{ID: "e1", PaneID: "pane-1", PaneName: "builder", Title: "Command completed", Message: "make test"})
	m.notifications.AddEvent(ipc.PaneEventPayload{ID: "e2", PaneID: "pane-1", PaneName: "agent", Title: "Needs input", Message: "approve the plan"})
	m.notifications.AddEvent(ipc.PaneEventPayload{ID: "e3", PaneID: "pane-1", PaneName: "agent", Title: "Process exited", Message: "exit 1"})
	// What Update records once the sidebar has the keyboard.
	m.listFilterOwner = m.listFilterScope()
	if m.listFilterOwner != scopeSidebar {
		t.Fatalf("fixture: the sidebar does not have the keyboard (scope %q)", m.listFilterOwner)
	}
	return m
}

func lfUpdate(t *testing.T, m Model, keys ...string) Model {
	t.Helper()
	for _, k := range keys {
		next, _ := m.Update(lfKey(t, k))
		got, ok := next.(Model)
		if !ok {
			t.Fatalf("Update(%q) returned %T, want Model", k, next)
		}
		m = got
	}
	return m
}

func lfEventIDs(nc *NotificationCenter) string {
	var out []string
	for _, e := range nc.visibleEvents() {
		out = append(out, e.ID)
	}
	return strings.Join(out, ",")
}

func TestNotifFilter_NarrowsAndKeepsLettersAsText(t *testing.T) {
	m := lfSidebarModel(t)
	if got := lfEventIDs(m.notifications); got != "e3,e2,e1" {
		t.Fatalf("fixture order = %q, want newest first e3,e2,e1", got)
	}
	// d dismisses unfiltered; typed into the filter it is text.
	m = lfUpdate(t, m, "/", "d")
	if got := len(m.notifications.events); got != 3 {
		t.Fatalf("typing d into the filter dismissed a card (%d left)", got)
	}
	m = lfUpdate(t, m, "backspace", "a", "g", "e", "n", "t")
	if got := lfEventIDs(m.notifications); got != "e3,e2" {
		t.Errorf("agent shows %q, want e3,e2 (matched on the pane name, time order kept)", got)
	}
	if got := m.notifications.Count(); got != 3 {
		t.Errorf("Count = %d under a filter, want 3 — the badge counts notifications, not matches", got)
	}
	if !strings.Contains(stripANSI(m.notifications.View(30, nil)), "/ agent") {
		t.Error("the sidebar does not show the filter on its hints row")
	}
}

func TestNotifFilter_EscClearsThenUnfocuses(t *testing.T) {
	m := lfUpdate(t, lfSidebarModel(t), "/", "e", "x", "i", "t")
	if got := lfEventIDs(m.notifications); got != "e3" {
		t.Fatalf("exit shows %q, want e3", got)
	}
	m = lfUpdate(t, m, "esc")
	if !m.sidebarFocused {
		t.Fatal("the first Esc unfocused the sidebar; it must only clear the filter")
	}
	if got := lfEventIDs(m.notifications); got != "e3,e2,e1" {
		t.Errorf("after clearing: %q, want every card back", got)
	}
	m = lfUpdate(t, m, "esc")
	if m.sidebarFocused {
		t.Error("the second Esc did not unfocus the sidebar")
	}
	if m.notifications.query != "" || m.notifications.filterLine != "" {
		t.Errorf("the centre kept filter state after unfocus: query %q line %q", m.notifications.query, m.notifications.filterLine)
	}
}

// Review focus 4: dismiss-all reaches cards the filter hides, and with no
// match there is no card for d or Enter.
func TestNotifFilter_DestructiveKeysAreInertUnderAFilter(t *testing.T) {
	m := lfUpdate(t, lfSidebarModel(t), "/", "e", "x", "i", "t", "shift+enter", "D")
	if got := len(m.notifications.events); got != 3 {
		t.Fatalf("D under a filter dismissed cards (%d left); it reaches the hidden ones too", got)
	}
	m = lfUpdate(t, lfSidebarModel(t), "/", "z", "z", "z", "shift+enter", "d", "enter")
	if got := len(m.notifications.events); got != 3 || !m.sidebarFocused {
		t.Errorf("a key acted with no card on screen (%d cards, focused %v)", got, m.sidebarFocused)
	}
	if !strings.Contains(stripANSI(m.notifications.View(30, nil)), `"zzz" not found`) {
		t.Error("the sidebar does not say the query matched nothing")
	}
}

// Review focus 2: a new event arrives under a filter. The selection stays on
// the card it was on, by id.
func TestNotifFilter_NewEventWhileFilteredKeepsSelection(t *testing.T) {
	m := lfUpdate(t, lfSidebarModel(t), "/", "a", "g", "e", "n", "t", "shift+enter", "down")
	if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e2" {
		t.Fatalf("selected = %+v, want e2", e)
	}
	m.notifications.AddEvent(ipc.PaneEventPayload{ID: "e4", PaneID: "pane-1", PaneName: "agent", Title: "Turn finished"})
	if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e2" {
		t.Errorf("selected = %+v after a new matching event, want it still e2", e)
	}
}

// --- found in review ---

// lfLand answers the browser's pending request with a listing, through the
// same function the IPC answer takes.
func lfLand(t *testing.T, m Model, resolved string, names ...string) Model {
	t.Helper()
	if !m.browse.pending {
		t.Fatalf("lfLand(%s): no request is pending", resolved)
	}
	resp := ipc.BrowseDirRespPayload{Path: m.browse.path, Child: m.browse.child, Resolved: resolved, Parent: "/home"}
	for _, n := range names {
		resp.Entries = append(resp.Entries, ipc.BrowseEntry{Name: n, IsDir: true})
	}
	m.applyBrowseResponse(resp, m.browse.gen)
	return m
}

// "rep/qu/src" typed faster than one listing round trip. The rows on screen
// are the previous level until the answer lands, so a separator typed then
// must neither descend there nor be lost: the text is kept and walked one
// level per listing.
func TestDirBrowseFilter_TypeAheadWalksOneLevelPerListing(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			m = lfType(t, m, "rep")
			m = lfPress(t, m, "/")
			if !m.browse.pending || m.browse.child != "repos" {
				t.Fatalf("browse = %+v, want a pending request for repos", m.browse)
			}
			// The old listing still holds old-repos; "ol" would match it.
			m = lfPress(t, m, "o", "l", "/")
			if m.browse.child != "repos" {
				t.Fatalf("a separator typed while loading replaced the request: child = %q", m.browse.child)
			}
			m = lfPress(t, m, "enter")
			if m.browse.child != "repos" {
				t.Fatalf("Enter typed while loading replaced the request: child = %q", m.browse.child)
			}
			m = lfPress(t, m, "s", "r", "c")
			if m.listFilter.query != "ol/src" {
				t.Fatalf("query = %q, want ol/src kept as typed", m.listFilter.query)
			}

			m = lfLand(t, m, "/home/u/repos", "alpha", "old")
			if !m.browse.pending || m.browse.path != "/home/u/repos" || m.browse.child != "old" {
				t.Fatalf("browse = %+v, want a pending request for old under repos", m.browse)
			}
			if m.listFilter.query != "src" {
				t.Fatalf("query = %q, want src left for the next level", m.listFilter.query)
			}

			m = lfLand(t, m, "/home/u/repos/old", "docs", "src")
			if m.browse.pending {
				t.Fatal("a third request was sent; the text held no more separators")
			}
			if got := m.cwdBrowseEntries[m.cwdBrowseCursor]; got != "src" {
				t.Errorf("cursor on %q, want src", got)
			}
			if !m.listFilter.typing || m.listFilter.query != "src" {
				t.Errorf("filter = %+v, want still typing src", m.listFilter)
			}
		})
	}
}

// A typed-ahead name that the level does not hold stops the walk and says so.
func TestDirBrowseFilter_TypeAheadStopsAtAMissingName(t *testing.T) {
	m := lfBrowseDialogs(t)["project"]
	m = lfPress(t, lfType(t, m, "rep"), "/", "z", "z", "/", "x")
	m = lfLand(t, m, "/home/u/repos", "alpha", "old")
	if m.browse.pending {
		t.Fatal("a request was sent for a name the level does not hold")
	}
	if m.listFilter.query != "zz" {
		t.Errorf("query = %q, want zz — the name that was not found", m.listFilter.query)
	}
	if !strings.Contains(stripANSI(m.renderDialog()), `"zz" not found`) {
		t.Error("the browser does not say which name was not found")
	}
}

// One invalid byte near the start of a long paste must not empty it: a short
// paste with the same byte is kept.
func TestListFilter_LongPasteWithAnInvalidByteIsKept(t *testing.T) {
	bad := "caf" + string([]byte{0xE9}) + " "
	short := listFilter{typing: true}
	short.paste(bad + "tail")
	long := listFilter{typing: true}
	long.paste(bad + strings.Repeat("x", 4096))
	if short.query == "" {
		t.Fatal("fixture: the short paste was dropped too")
	}
	if !strings.HasPrefix(long.query, "caf") {
		t.Errorf("long paste query = %q, want it to start with caf like the short one (%q)", long.query, short.query)
	}
}

// Esc after a search that found a process inside a collapsed tab must leave
// the highlight on that process.
func TestProcFilter_EscKeepsTheFoundProcess(t *testing.T) {
	m := procModel()
	m.proc.expandedTabs["tab-1"] = false
	m.proc.expandedPanes["pane-a"] = false
	m = lfPress(t, lfType(t, m, "esb"), "esc")
	if m.dialog != dialogProcesses || m.listFilter.engaged() {
		t.Fatalf("dialog %v filter %+v, want the dialog open with no filter", m.dialog, m.listFilter)
	}
	rows := m.procRows()
	if m.proc.cursor < 0 || m.proc.cursor >= len(rows) || rows[m.proc.cursor].pid != 5301 {
		t.Errorf("cursor is not on esbuild after Esc (cursor %d of %d rows)", m.proc.cursor, len(rows))
	}
}

// Narrowing the worktree list must not change the height of its box.
func TestAgentWTFilter_HeightStable(t *testing.T) {
	base := lipgloss.Height(lfAgentWTModel().renderAgentWTDialog())
	for _, q := range []string{"billing", "agent-1", "zzz"} {
		if got := lipgloss.Height(lfType(t, lfAgentWTModel(), q).renderAgentWTDialog()); got != base {
			t.Errorf("height with %q = %d, want %d", q, got, base)
		}
	}
}

// A plugin row with a long description wraps in the box. Hiding it under a
// filter must not make the box shorter.
func TestCreatePaneFilter_PadCountsWrappedLines(t *testing.T) {
	m := Model{dialog: dialogCreatePane, pluginRegistry: registryWithOverlayTools(t), width: 120, height: 40, cfg: config.Default()}
	cats := m.createPaneCategories()
	ci := -1
	for i, c := range cats {
		for _, p := range c.plugins {
			if p.Name == "yazi" {
				ci = i
			}
		}
	}
	if ci < 0 || len(cats[ci].plugins) < 2 {
		t.Fatalf("fixture: need the yazi category with two plugins")
	}
	for _, p := range cats[ci].plugins {
		if p.Name != "yazi" {
			p.Description = strings.Repeat("TEST long description ", 8)
		}
	}
	m.createPaneStep, m.selectedCategory = 1, ci
	boxRows := func(m Model) int {
		return lipgloss.Height(dialogBorder.Width(dialogWidth).Render(m.renderCreatePaneDialog()))
	}
	base := boxRows(m)
	if base <= lipgloss.Height(m.renderCreatePaneDialog())+dialogVChrome {
		t.Fatalf("fixture: no row wraps, so the test would prove nothing (box %d rows)", base)
	}
	if got := boxRows(lfType(t, m, "yaz")); got != base {
		t.Errorf("box is %d rows with the long rows hidden, want %d", got, base)
	}
}

// The key table promises PgUp, PgDn, Home and End in every filtered list.
func TestListKeys_PageAndEdgeKeys(t *testing.T) {
	t.Run("notify settings", func(t *testing.T) {
		rows := notifySettingsRows()
		first, last := firstNotifyRow(rows), -1
		for i, r := range rows {
			if !r.heading {
				last = i
			}
		}
		m := Model{dialog: dialogNotifySettings, width: 120, height: 40, cfg: config.Default(), dialogCursor: first}
		if m = lfPress(t, m, "end"); m.dialogCursor != last {
			t.Errorf("End: cursor %d, want %d", m.dialogCursor, last)
		}
		if m = lfPress(t, m, "home"); m.dialogCursor != first {
			t.Errorf("Home: cursor %d, want %d", m.dialogCursor, first)
		}
		if m = lfPress(t, m, "pgdown"); m.dialogCursor == first || rows[m.dialogCursor].heading {
			t.Errorf("PgDn: cursor %d, want a toggle below the first", m.dialogCursor)
		}
		if m = lfPress(t, m, "pgup", "pgup", "pgup"); m.dialogCursor != first {
			t.Errorf("PgUp: cursor %d, want %d", m.dialogCursor, first)
		}
	})
	t.Run("create pane", func(t *testing.T) {
		m := Model{dialog: dialogCreatePane, pluginRegistry: registryWithOverlayTools(t), width: 120, height: 40, cfg: config.Default()}
		last := len(m.createPaneCategories()) - 1
		if last < 1 {
			t.Fatalf("fixture: need two categories")
		}
		if m = lfPress(t, m, "end"); m.dialogCursor != last {
			t.Errorf("End: cursor %d, want %d", m.dialogCursor, last)
		}
		if m = lfPress(t, m, "pgup"); m.dialogCursor != 0 {
			t.Errorf("PgUp: cursor %d, want 0", m.dialogCursor)
		}
		if m = lfPress(t, m, "pgdown"); m.dialogCursor != last {
			t.Errorf("PgDn: cursor %d, want %d", m.dialogCursor, last)
		}
		if m = lfPress(t, m, "home"); m.dialogCursor != 0 {
			t.Errorf("Home: cursor %d, want 0", m.dialogCursor)
		}
	})
	t.Run("sidebar", func(t *testing.T) {
		m := lfUpdate(t, lfSidebarModel(t), "end")
		if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e1" {
			t.Errorf("End: selected %+v, want the oldest card e1", e)
		}
		m = lfUpdate(t, m, "home")
		if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e3" {
			t.Errorf("Home: selected %+v, want the newest card e3", e)
		}
		m = lfUpdate(t, m, "pgdown")
		if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e1" {
			t.Errorf("PgDn: selected %+v, want e1 (clamped at the end)", e)
		}
		m = lfUpdate(t, m, "pgup")
		if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e3" {
			t.Errorf("PgUp: selected %+v, want e3 (clamped at the start)", e)
		}
	})
}

// f forgets a record with no confirm. A reload that starts while a filter is
// being typed must not hand the typed letters to that key.
func TestAgentWTFilter_TypingKeepsKeysWhileLoading(t *testing.T) {
	for _, state := range []string{"loading", "error"} {
		t.Run(state, func(t *testing.T) {
			m := lfType(t, lfAgentWTModel(), "fe")
			if state == "loading" {
				m.agentWT.loading = true
			} else {
				m.agentWT.err = "TEST listing failed"
			}
			m = lfPress(t, m, "f", "g", "r")
			if m.listFilter.query != "fefgr" {
				t.Fatalf("query = %q, want fefgr — the letters are filter text", m.listFilter.query)
			}
			if m.agentWT.notice != "" || len(m.agentWT.entries) != 3 {
				t.Errorf("a typed letter acted on the list (notice %q, %d entries)", m.agentWT.notice, len(m.agentWT.entries))
			}
		})
	}
}

// A reload under a kept filter must leave the cursor on a row that is shown.
func TestHistoryFilter_ReloadUnderFilterKeepsCursorOnAShownRow(t *testing.T) {
	m := lfPress(t, lfType(t, lfHistoryModel(), "retry"), "shift+enter")
	m.history.cursor = 0
	m = m.applyHistoryList(ipc.PaneHistoryRespPayload{PaneID: m.history.paneID, Entries: []ipc.HistoryEntryMeta{
		{TsMs: 1, Preview: "unrelated"},
		{TsMs: 2, Preview: "retry once more"},
	}})
	if got := m.history.entries[m.history.cursor].TsMs; got != 2 {
		t.Errorf("cursor entry ts = %d, want 2 — the only row the filter shows", got)
	}
}

// A changed query selects the first card it leaves, like every other list.
func TestNotifFilter_ChangedQuerySelectsTheFirstMatch(t *testing.T) {
	m := lfUpdate(t, lfSidebarModel(t), "down", "down")
	if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e1" {
		t.Fatalf("selected = %+v, want e1", e)
	}
	m = lfUpdate(t, m, "/", "a", "g", "e", "n", "t")
	if e := m.notifications.SelectedEvent(); e == nil || e.ID != "e3" {
		t.Errorf("selected = %+v, want the first match e3", e)
	}
}
