package tui

// The setup dialog's session picker and kube-context list, as the shared
// filter (listfilter.go) leaves them. Both keep their cursor as a SOURCE
// index: submitSetupDialog reads kubeCursor directly to inject --context, and
// commitSessionSelection reads sessionCursor, so neither may start meaning
// "the Nth row on screen".

// sessionView is the session rows that match the filter. Row 0 ("New
// session") is not a session anyone searches for, so it is hidden while a
// query is set. A session is matched on its title — the age column in front of
// it would make "5m" a match for every recent row.
func (m Model) sessionView() []int {
	q := m.filterQueryFor(scopeSetupSession)
	return filterIndices(m.sessionRowCount(), q, func(i int) string {
		s := m.sessionRowAt(i)
		if s == nil {
			return ""
		}
		if s.Title != "" {
			return s.Title
		}
		return sessionRowLabel(*s)
	})
}

// snapSessionCursor puts the session cursor on a row the filter still shows.
func (m *Model) snapSessionCursor(changed bool) {
	m.sessionCursor = snapToView(m.sessionView(), m.sessionCursor, changed)
	if changed {
		m.sessionScroll = 0
	}
	m.adjustSessionScroll()
}

// kubeView is the kube-context rows that match the filter. Row 0 ("Default
// context") is hidden while a query is set; a context is matched on its name
// and namespace.
func (m Model) kubeView() []int {
	q := m.filterQueryFor(scopeSetupKube)
	return filterIndices(len(m.kubeContexts)+1, q, func(i int) string {
		if i == 0 {
			return ""
		}
		c := m.kubeContexts[i-1]
		return c.Name + " " + c.Namespace
	})
}

// snapKubeCursor puts the kube cursor on a row the filter still shows.
func (m *Model) snapKubeCursor(changed bool) {
	m.kubeCursor = snapToView(m.kubeView(), m.kubeCursor, changed)
}
