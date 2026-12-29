package tui

import (
	"strconv"

	tea "charm.land/bubbletea/v2"
)

// Filter scopes: one name per list that can own the shared filter. The scope
// is derived from where the keyboard is (listFilterScope), never stored by
// the list, so a list cannot keep a filter it no longer shows.
const (
	scopeSetupCWD       = "setup:cwd"
	scopeSetupPick      = "setup:pick"
	scopeSetupSession   = "setup:session"
	scopeSetupKube      = "setup:kube"
	scopeProjectRoot    = "project:root"
	scopeTemplateDir    = "template:dir"
	scopeHistory        = "history"
	scopeShortcuts      = "shortcuts"
	scopeProcesses      = "processes"
	scopeAgentWT        = "agentwt"
	scopeArchive        = "archive"
	scopeSidebar        = "sidebar"
	scopeCreatePane     = "createpane:" // + step
	scopePlugins        = "plugins"
	scopeGitRepoPick    = "gitrepopick"
	scopeSettings       = "settings"
	scopeNotifySettings = "notifysettings"
)

// listFilterScope names the list that has the keyboard, or "" when no
// filterable list does. Cheap by design: Update's deferred choke point calls
// it on every message, PTY output included.
func (m Model) listFilterScope() string {
	switch m.dialog {
	case dialogNone:
		// Not under the context menu or a rename: they take the keys while
		// the sidebar still reads as focused.
		if m.sidebarFocused && m.notifications != nil && m.notifications.visible &&
			!m.ctxMenu.open() && !m.renaming {
			return scopeSidebar
		}
		return ""
	case dialogCreatePaneSetup:
		p := m.pluginRegistry.Get(m.selectedPlugin)
		if p == nil {
			return ""
		}
		kind, _ := m.setupFieldKind(p, m.setupFieldCursor)
		switch kind {
		case "cwd":
			if pick, _ := m.activeCWDPick(); len(pick) > 0 {
				return scopeSetupPick
			}
			return scopeSetupCWD
		case "kube":
			return scopeSetupKube
		case "session":
			return scopeSetupSession
		}
		return ""
	case dialogProjectNew, dialogProjectRename:
		if m.projectFormRowKind() == projectRowRootDir {
			return scopeProjectRoot
		}
		return ""
	case dialogNewTemplate:
		if m.templateUI.row == templateRowDirectory && !m.templateUI.pending {
			return scopeTemplateDir
		}
		return ""
	case dialogCommandHistory:
		return scopeHistory
	case dialogShortcuts:
		return scopeShortcuts
	case dialogProcesses:
		return scopeProcesses
	case dialogAgentWorktrees:
		return scopeAgentWT
	case dialogArchive:
		// While the folder is being typed "/" is ordinary input.
		if m.dialogEdit {
			return ""
		}
		return scopeArchive
	case dialogCreatePane:
		// Step 3 is three fixed placement rows: nothing to search.
		if m.createPaneStep >= 0 && m.createPaneStep <= 2 {
			return scopeCreatePane + strconv.Itoa(m.createPaneStep)
		}
		return ""
	case dialogPlugins:
		return scopePlugins
	case dialogGitRepoPick:
		return scopeGitRepoPick
	case dialogSettings:
		// While a value is being edited "/" is ordinary input.
		if m.dialogEdit {
			return ""
		}
		return scopeSettings
	case dialogNotifySettings:
		return scopeNotifySettings
	}
	return ""
}

// filterActiveFor reports whether the shared filter is on screen for the list
// named by scope. The scope is read live rather than from listFilterOwner, so
// a handler that moved focus earlier in the same Update is already believed.
func (m Model) filterActiveFor(scope string) bool {
	return m.listFilter.engaged() && m.listFilterScope() == scope
}

// filterQueryFor is the query a list named by scope must narrow by: the shared
// query when that list owns the filter, "" otherwise. Two lists can be on
// screen in one dialog (the setup dialog's browser and its kube list), and
// only the focused one may be narrowed.
func (m Model) filterQueryFor(scope string) string {
	if m.listFilter.query == "" || m.listFilterScope() != scope {
		return ""
	}
	return m.listFilter.query
}

// listFilterReposition is the focused list's "rows changed" step, for the
// paths that change the query without going through the list's own key
// handler (a paste).
func (m Model) listFilterReposition() func(m *Model, changed bool) {
	scope := m.listFilterScope()
	switch scope {
	case scopeSetupCWD, scopeProjectRoot, scopeTemplateDir:
		return (*Model).snapBrowseCursor
	case scopeSetupPick:
		return (*Model).snapPickCursor
	case scopeSetupSession:
		return (*Model).snapSessionCursor
	case scopeSetupKube:
		return (*Model).snapKubeCursor
	case scopeHistory:
		return (*Model).snapHistoryCursor
	case scopeShortcuts:
		return (*Model).snapShortcutsCursor
	case scopeProcesses:
		return (*Model).snapProcCursor
	case scopeAgentWT:
		return (*Model).snapAgentWTCursor
	case scopeArchive:
		return (*Model).snapArchiveCursor
	case scopeSidebar:
		return (*Model).snapNotificationFilter
	case scopePlugins, scopeGitRepoPick, scopeSettings, scopeNotifySettings:
		return (*Model).snapDialogCursor
	}
	if len(scope) > len(scopeCreatePane) && scope[:len(scopeCreatePane)] == scopeCreatePane {
		return (*Model).snapDialogCursor
	}
	return func(*Model, bool) {}
}

// dirBrowseOpsForScope returns the browser operations of the dialog that owns
// the filter, and whether the focused list is a directory browser at all.
func (m Model) dirBrowseOpsForScope() (dirBrowseOps, bool) {
	switch m.listFilterScope() {
	case scopeSetupCWD:
		if p := m.pluginRegistry.Get(m.selectedPlugin); p != nil {
			return setupBrowseOps(p), true
		}
	case scopeProjectRoot:
		return projectBrowseOps(), true
	case scopeTemplateDir:
		return templateBrowseOps(), true
	}
	return dirBrowseOps{}, false
}

// pasteIntoListFilter takes every paste made while a filterable list has the
// keyboard. It reports whether the paste is spent; when it is not, the caller
// routes the paste as it always did.
//
// The paste starts the filter when "/" was not pressed first. Without this it
// fell through to sendClipboardToPane and was typed into the pane behind the
// dialog, where a trailing line break could run it. For the same reason a
// paste the list cannot use (empty, or the list is still loading) is dropped
// rather than handed back.
func (m *Model) pasteIntoListFilter(text string) (bool, tea.Cmd) {
	scope := m.listFilterScope()
	if scope == "" {
		return false, nil
	}
	// Also while its filter is typed: an overlay can open over a sidebar that
	// is being filtered, and the keys go to the overlay from then on.
	if scope == scopeSidebar && m.sidebarYieldsKeys() {
		return false, nil
	}
	// Also while typing: "/" works during a scan, and the scan line hides what
	// a paste would add to the query.
	if !m.listFilterReady(scope) {
		return true, nil
	}
	if ops, ok := m.dirBrowseOpsForScope(); ok {
		return true, m.dirBrowsePaste(text, ops)
	}
	if m.startFilterWith(text) {
		m.listFilterReposition()(m, true)
	}
	return true, nil
}

// startFilterWith adds pasted text to the query, starting the filter when it
// is not being typed yet. It reports whether the query changed; when it did
// not, the filter is left exactly as it was.
func (m *Model) startFilterWith(text string) bool {
	before := m.listFilter
	m.listFilter.typing = true
	m.listFilter.paste(text)
	if m.listFilter.query == before.query {
		m.listFilter = before
		return false
	}
	return true
}

// listFilterReady reports whether a paste may go into the filter of the list
// named by scope right now, typing or not. A list that is loading or in error has nothing to
// narrow, and a filter would hide the line that says so. The session detail
// panel covers its list. The directory browser has its own check in
// dirBrowsePaste, because its Ctrl+V does not come through here.
func (m Model) listFilterReady(scope string) bool {
	switch scope {
	case scopeHistory:
		return m.historyListShown()
	case scopeAgentWT:
		return !m.agentWT.loading && m.agentWT.err == ""
	case scopeProcesses:
		return m.proc.resp != nil
	case scopeSetupSession:
		switch m.sessionState {
		case sessionScanning, sessionScanFailed, sessionScanTimedOut:
			return false
		}
		return !m.sessionDetail.open
	case scopeSetupKube:
		return m.kubeScan.phase != kubeScanning && m.kubeScan.phase != kubeScanFailed
	}
	return true
}

// sidebarYieldsKeys reports whether something else takes the keys while the
// sidebar still reads as focused: a visible overlay tool, a pane rename, or
// the notes editor. A paste must follow the keys there, not the sidebar.
func (m Model) sidebarYieldsKeys() bool {
	if m.renamingPane || (m.notesMode && m.notesEditor != nil && !m.notesPaneFocused) {
		return true
	}
	tab := m.activeTabModel()
	return tab != nil && tab.overlayVisible && tab.overlayPane != nil
}

// onListFilterReset runs after the filter was dropped because its list lost
// the keyboard. Cursors are source indices and need nothing; what has to be
// brought back in line is state that counted FILTERED rows.
func (m *Model) onListFilterReset() {
	m.adjustBrowseScroll()
	m.adjustSessionScroll()
	m.syncNotificationFilter()
}

// syncNotificationFilter mirrors the shared filter into the notification
// centre, which is its own type and cannot read the Model: the query it
// narrows by, and the line its hints row shows. Both are empty unless the
// sidebar is the list that owns the filter.
func (m *Model) syncNotificationFilter() {
	nc := m.notifications
	if nc == nil {
		return
	}
	nc.SetQuery(m.filterQueryFor(scopeSidebar))
	line := ""
	if m.filterActiveFor(scopeSidebar) {
		line = m.listFilter.line(nc.width - 2)
	}
	nc.SetFilterLine(line)
}

// snapNotificationFilter is the sidebar's "rows changed" step: push the new
// query to the centre (which keeps the selection by event id) and bring the
// selected card into view.
//
// A changed query puts the selection on the first card it leaves, as every
// other list does.
func (m *Model) snapNotificationFilter(changed bool) {
	m.syncNotificationFilter()
	if m.notifications != nil {
		if changed {
			m.notifications.cursor = 0
		}
		m.notifications.revealCursor(m.tabAreaHeight())
	}
}
