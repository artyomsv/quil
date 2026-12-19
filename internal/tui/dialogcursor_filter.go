package tui

import (
	"strconv"
	"strings"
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
// Rows that are not things to search for — "+ New Connection", the Plugins
// buttons, the Notifications headings — are hidden while a query is set.
func (m Model) dialogListView() []int {
	switch m.dialog {
	case dialogCreatePane:
		q := m.filterQueryFor(scopeCreatePane + strconv.Itoa(m.createPaneStep))
		cats := m.createPaneCategories()
		switch m.createPaneStep {
		case 0:
			return filterIndices(len(cats), q, func(i int) string { return cats[i].label })
		case 1:
			if m.selectedCategory >= len(cats) {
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

	case dialogPlugins:
		q := m.filterQueryFor(scopePlugins)
		all := m.sortedPlugins()
		return filterIndices(len(all)+pluginsButtonRows, q, func(i int) string {
			if i >= len(all) {
				return ""
			}
			return all[i].DisplayName + " " + all[i].Category
		})

	case dialogGitRepoPick:
		repos := m.repoPickCandidates
		return filterIndices(len(repos), m.filterQueryFor(scopeGitRepoPick), func(i int) string {
			return repos[i]
		})

	case dialogSettings:
		fields := settingsFields()
		return filterIndices(len(fields), m.filterQueryFor(scopeSettings), func(i int) string {
			return fields[i].label
		})

	case dialogNotifySettings:
		rows := notifySettingsRows()
		q := m.filterQueryFor(scopeNotifySettings)
		view := filterIndices(len(rows), q, func(i int) string {
			if rows[i].heading {
				return ""
			}
			return rows[i].label
		})
		if q != "" {
			return view
		}
		// Unfiltered, the cursor still steps over the headings.
		out := view[:0]
		for _, i := range view {
			if !rows[i].heading {
				out = append(out, i)
			}
		}
		return out
	}
	return nil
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
