package tui

import (
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
)

// The lists that share Model.dialogCursor — the Ctrl+N category / plugin /
// instance steps, F1 → Plugins, the git repo picker, F1 → Settings and its
// Notifications page — as the shared filter (listfilter.go) leaves them.
//
// dialogCursor stays a SOURCE index in all of them. That is what lets the
// index arithmetic these dialogs already do keep its meaning under a filter:
// selectedCategory = dialogCursor, dialogCursor-1 for an instance,
// dialogCursor-len(plugins) for a button, settingsSubmenuIndex().

// dialogListView is the rows of the open dialogCursor list, as source indices.
// Each list has its own view function, which the renders and handlers call
// directly: a render must not depend on m.dialog naming it.
func (m Model) dialogListView() []int {
	switch m.dialog {
	case dialogCreatePane:
		return m.createPaneView()
	case dialogPlugins:
		return m.pluginsView()
	case dialogGitRepoPick:
		return m.repoPickView()
	case dialogSettings:
		return m.settingsView()
	case dialogNotifySettings:
		return m.notifyRowsView()
	}
	return nil
}

// createPaneView is the rows of the current Ctrl+N step. "+ New Connection"
// is hidden while a query is set; steps past the lists are never narrowed.
func (m Model) createPaneView() []int {
	q := m.filterQueryFor(scopeCreatePane + strconv.Itoa(m.createPaneStep))
	cats := m.createPaneCategories()
	switch m.createPaneStep {
	case 0:
		return filterIndices(len(cats), q, func(i int) string { return cats[i].label })
	case 1:
		if m.selectedCategory < 0 || m.selectedCategory >= len(cats) {
			return nil
		}
		plugins := cats[m.selectedCategory].plugins
		return filterIndices(len(plugins), q, func(i int) string {
			return plugins[i].DisplayName + " " + plugins[i].Description
		})
	case 2:
		instances := m.instanceStore[m.selectedPlugin]
		return filterIndices(len(instances)+1, q, func(i int) string {
			if i == 0 {
				return ""
			}
			inst := instances[i-1]
			return inst.Name + " " + inst.DisplayAddr() + " " + inst.Description
		})
	}
	return filterIndices(m.createPaneItemCount(), "", nil)
}

// pluginsView is the F1 → Plugins rows: the plugins, then the two buttons,
// which are hidden while a query is set.
func (m Model) pluginsView() []int {
	all := m.sortedPlugins()
	return filterIndices(len(all)+pluginsButtonRows, m.filterQueryFor(scopePlugins), func(i int) string {
		if i >= len(all) {
			return ""
		}
		return all[i].DisplayName + " " + all[i].Category
	})
}

// repoPickView is the git repo picker rows.
func (m Model) repoPickView() []int {
	repos := m.repoPickCandidates
	return filterIndices(len(repos), m.filterQueryFor(scopeGitRepoPick), func(i int) string {
		return repos[i]
	})
}

// settingsView is the F1 → Settings rows.
func (m Model) settingsView() []int {
	fields := settingsFields()
	return filterIndices(len(fields), m.filterQueryFor(scopeSettings), func(i int) string {
		return fields[i].label
	})
}

// notifyRowsView is the Notifications page rows the cursor can rest on: never
// a heading, filtered or not.
func (m Model) notifyRowsView() []int {
	rows := notifySettingsRows()
	var out []int
	for _, i := range filterIndices(len(rows), m.filterQueryFor(scopeNotifySettings), func(i int) string {
		if rows[i].heading {
			return ""
		}
		return rows[i].label
	}) {
		if !rows[i].heading {
			out = append(out, i)
		}
	}
	return out
}

// pluginsButtonRows is the number of action rows under the F1 → Plugins list
// (Reload Plugins, Restore Missing Defaults).
const pluginsButtonRows = 2

// snapDialogCursor puts dialogCursor on a row the filter still shows.
func (m *Model) snapDialogCursor(changed bool) {
	m.dialogCursor = snapToView(m.dialogListView(), m.dialogCursor, changed)
	if m.dialog == dialogNotifySettings {
		if changed {
			m.notifyScroll = 0
		}
		m.syncNotifyScroll(len(notifySettingsRows()))
	}
}

// writeFilterPad writes the blank rows that stand in for the rows a filter
// hid, so narrowing a list never changes its dialog's height. shown is how
// many rows were drawn, total how many the unfiltered list draws. The first
// pad row carries the not-found message when the query matched nothing.
func writeFilterPad(b *strings.Builder, shown, total int, f listFilter, filtering bool, indent string, w int) {
	for n := shown; n < total; n++ {
		if n == 0 && filtering && f.query != "" {
			b.WriteString(indent + dialogSubtle.Render(filterNotFound(f.query, w)))
		}
		b.WriteByte('\n')
	}
}

// filterFooter is a dialog's footer line: the filter while one is set, else
// the dialog's own hint with the filter key named in it.
func (m Model) filterFooter(scope, hint string, w int) string {
	if m.filterActiveFor(scope) {
		return m.listFilter.line(w)
	}
	return truncateToWidth(hint, w)
}

// listPageRows is one PgUp / PgDn step in the lists that have no window of
// their own to take a page size from.
const listPageRows = 10

// wrappedLines is how many lines s takes in a box whose text is w cells wide.
// A dialog row longer than that is wrapped by the box, so one row can be
// several lines.
func wrappedLines(s string, w int) int {
	if w < 1 {
		w = 1
	}
	return lipgloss.Height(lipgloss.NewStyle().Width(w).Render(s))
}

// writeFilteredRows draws the rows of view and, under a filter, pads the list
// back to the height of all total rows. The pad is counted in WRAPPED lines:
// hiding a row with a long description would otherwise make the box shorter,
// and renderDialog centres the box without clearing what the old one covered.
func (m Model) writeFilteredRows(b *strings.Builder, view []int, total int, row func(i int) string, filtering bool, inner int) {
	shown := 0
	for _, i := range view {
		r := row(i)
		shown += wrappedLines(r, inner)
		b.WriteString(r + "\n")
	}
	if !filtering {
		return
	}
	full := 0
	for i := 0; i < total; i++ {
		full += wrappedLines(row(i), inner)
	}
	writeFilterPad(b, shown, full, m.listFilter, true, "  ", inner-2)
}
