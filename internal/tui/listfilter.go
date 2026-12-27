package tui

import (
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// listFilterCap bounds the filter query in runes. A query is drawn on one
// dialog row on every frame, so it must not grow with what a paste carries.
const listFilterCap = 64

// listFilter is the one "/" filter every long list shares.
//
// There is ONE value on the Model, not one per list: only one list holds the
// keyboard at a time, and a per-list copy is a copy some close path forgets to
// clear (the stale-dialog-state class tui-dialogs.md documents). The owner is
// tracked by Model.listFilterScope and reset in Update's deferred choke point
// whenever the focused list changes.
type listFilter struct {
	// typing is true after "/" until Esc, Shift+Enter or a pick: printable
	// keys edit the query instead of acting on the list.
	typing bool
	// query holds printable runes only, at most listFilterCap of them. The one
	// exception is a relative path pasted into the directory browser, which is
	// kept as pasted up to pastedPathCap — so everything that draws the query
	// strips it first (line, filterNotFound).
	query string
}

// filterKeyResult says what a key did to the filter, so the caller knows
// whether the key is spent and whether its cursor must move.
type filterKeyResult int

const (
	// filterIgnored: not a filter key. The caller handles it as usual.
	filterIgnored filterKeyResult = iota
	// filterConsumed: spent; the rows did not change.
	filterConsumed
	// filterChanged: the query changed; the caller snaps its cursor to the
	// first match.
	filterChanged
	// filterCleared: the filter was dropped; the caller keeps its cursor and
	// only re-syncs its scroll.
	filterCleared
)

// engaged reports whether the filter is on screen: being typed, or kept.
func (f listFilter) engaged() bool {
	return f.typing || f.query != ""
}

// reset drops the filter.
func (f *listFilter) reset() {
	*f = listFilter{}
}

// handleKey applies one key press. See the table in the tests for the full
// contract; in short "/" starts typing, Esc clears, Shift+Enter keeps the
// narrowed list and hands the letter keys back to the list.
func (f *listFilter) handleKey(msg tea.KeyPressMsg) filterKeyResult {
	key := msg.String()
	if !f.typing {
		switch {
		case key == "/":
			f.typing = true
			return filterConsumed
		case key == "esc" && f.query != "":
			f.reset()
			return filterCleared
		}
		return filterIgnored
	}

	switch key {
	case "esc":
		f.reset()
		return filterCleared
	case "shift+enter":
		if f.query == "" {
			f.reset()
			return filterCleared
		}
		f.typing = false
		return filterConsumed
	case "backspace":
		if f.query == "" {
			f.reset()
			return filterCleared
		}
		_, size := utf8.DecodeLastRuneInString(f.query)
		f.query = f.query[:len(f.query)-size]
		return filterChanged
	}

	text := msg.Text
	if text == "" && key == "space" {
		text = " "
	}
	if text == "" || !isPrintableText(text) {
		return filterIgnored
	}
	if !f.appendText(text) {
		return filterConsumed
	}
	return filterChanged
}

// appendText adds printable text up to the cap and reports whether the query
// grew.
func (f *listFilter) appendText(text string) bool {
	room := listFilterCap - utf8.RuneCountInString(f.query)
	if room <= 0 {
		return false
	}
	runes := []rune(text)
	if len(runes) > room {
		runes = runes[:room]
	}
	if len(runes) == 0 {
		return false
	}
	f.query += string(runes)
	return true
}

// paste folds pasted text into the query while the filter is being typed. It
// reports whether the paste is spent: a caller that gets false must route the
// paste as it did before.
//
// Sanitized like the palette's query, because the paste would otherwise reach
// the pane behind the dialog, where a trailing line break could run it.
func (f *listFilter) paste(s string) bool {
	if !f.typing {
		return false
	}
	// Bound the work before the rune walk: a megabyte paste must not be
	// sanitized whole to keep 64 runes of it.
	//
	// The cut steps back to a rune start, so it never splits a rune. It must
	// not test the whole prefix for validity: one invalid byte anywhere in it
	// would then shrink the paste to nothing, where a short paste holding the
	// same byte is kept (the sanitizer maps it to U+FFFD).
	if limit := listFilterCap * utf8.UTFMax * 4; len(s) > limit {
		cut := limit
		for cut > 0 && cut > limit-utf8.UTFMax && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	f.appendText(sanitizePaletteQuery(s))
	return true
}

// line is the one-row display of the filter, at most w cells: "/ query" with a
// caret while typing. Empty when the filter is not engaged. Cut from the LEFT,
// so the end being typed stays on screen.
func (f listFilter) line(w int) string {
	if !f.engaged() {
		return ""
	}
	s := "/ " + sanitizePaletteQuery(f.query)
	if f.typing {
		s += "│"
	}
	return lastCellsToWidth(s, w)
}

// filterNotFound is the row a list shows in place of its rows when the query
// matches nothing.
func filterNotFound(query string, w int) string {
	return truncateToWidth(`"`+sanitizePaletteQuery(query)+`" not found`, w)
}

// filterRank scores text against query, ignoring case: 2 for a prefix match,
// 1 for a match elsewhere, 0 for none. An empty query matches everything.
//
// Substring, not the palette's fuzzy score: on short names such as folders a
// subsequence match ranks rows no reader would call a match.
func filterRank(query, text string) int {
	if query == "" {
		return 1
	}
	q, t := strings.ToLower(query), strings.ToLower(text)
	switch {
	case strings.HasPrefix(t, q):
		return 2
	case strings.Contains(t, q):
		return 1
	}
	return 0
}

// filterIndices returns the source indices of the rows that match query:
// prefix matches first, source order kept inside each rank. With an empty
// query it is every index in order.
func filterIndices(n int, query string, text func(i int) string) []int {
	out := make([]int, 0, n)
	if query == "" {
		for i := 0; i < n; i++ {
			out = append(out, i)
		}
		return out
	}
	var rest []int
	for i := 0; i < n; i++ {
		switch filterRank(query, text(i)) {
		case 2:
			out = append(out, i)
		case 1:
			rest = append(rest, i)
		}
	}
	return append(out, rest...)
}

// posInView is the position of source index src in view, or -1.
func posInView(view []int, src int) int {
	for i, v := range view {
		if v == src {
			return i
		}
	}
	return -1
}

// viewPos is posInView for a window calculation: a src the view does not hold
// counts as the first row, so the window stays valid while nothing matches.
func viewPos(view []int, src int) int {
	if pos := posInView(view, src); pos > 0 {
		return pos
	}
	return 0
}

// moveInView returns the source index delta rows away from src inside view,
// clamped at both ends. A src the view does not hold lands on the first row;
// an empty view leaves src where it is.
func moveInView(view []int, src, delta int) int {
	if len(view) == 0 {
		return src
	}
	pos := posInView(view, src)
	if pos < 0 {
		return view[0]
	}
	pos += delta
	if pos < 0 {
		pos = 0
	}
	if pos > len(view)-1 {
		pos = len(view) - 1
	}
	return view[pos]
}

// edgeInView returns the first (or, with last, the final) source index of
// view. An empty view leaves src where it is.
func edgeInView(view []int, src int, last bool) int {
	if len(view) == 0 {
		return src
	}
	if last {
		return view[len(view)-1]
	}
	return view[0]
}

// snapToView returns the cursor a list takes after its rows changed under a
// filter: the first match when the query just changed or the old row is gone,
// else the row it was on.
func snapToView(view []int, src int, changed bool) int {
	if len(view) == 0 {
		return src
	}
	if changed || posInView(view, src) < 0 {
		return view[0]
	}
	return src
}

// syncListFilterScope drops the filter when the list that owns it lost the
// keyboard. Called from Update's deferred choke point, for the reason the
// tab-scroll anchor is: a dialog closing, Tab moving to another field, a
// dialog replaced by another — each is a site a per-path reset forgets.
// It reports whether it changed the Model.
func (m *Model) syncListFilterScope() bool {
	scope := m.listFilterScope()
	if scope == m.listFilterOwner {
		return false
	}
	m.listFilterOwner = scope
	if m.listFilter.engaged() {
		m.listFilter.reset()
		m.onListFilterReset()
	}
	return true
}

// filterKey runs the shared filter for the focused list. It reports whether
// the key is spent. reposition is the list's own "rows changed" step; changed
// is true when the query changed and false when the filter was only cleared.
func (m *Model) filterKey(msg tea.KeyPressMsg, reposition func(m *Model, changed bool)) bool {
	switch m.listFilter.handleKey(msg) {
	case filterConsumed:
		return true
	case filterChanged:
		reposition(m, true)
		return true
	case filterCleared:
		reposition(m, false)
		return true
	}
	return false
}

// filterHides reports whether a query is set and src is not among the rows it
// left. Enter and the action keys refuse in that case: the cursor is then on a
// row that is not on screen. With no query it is always false, so a list
// behaves exactly as it did before the filter existed.
func (m Model) filterHides(view []int, src int) bool {
	return m.listFilter.query != "" && posInView(view, src) < 0
}
