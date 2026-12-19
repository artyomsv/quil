package tui

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/artyomsv/quil/internal/config"
)

// lfKey builds the key press whose String() is name, for the keys the list
// filter and the lists under it switch on. A single character carries its
// Text, the way a real press does — the filter reads Text, not String().
func lfKey(t *testing.T, name string) tea.KeyPressMsg {
	t.Helper()
	var msg tea.KeyPressMsg
	switch name {
	case "shift+enter":
		msg = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}
	case "backspace":
		msg = tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "tab":
		msg = tea.KeyPressMsg{Code: tea.KeyTab}
	case "space":
		msg = tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	default:
		msg = keyPressFor(name)
	}
	if got := msg.String(); got != name {
		t.Fatalf("lfKey(%q) built a message that renders as %q", name, got)
	}
	return msg
}

// lfPress sends keys through handleDialogKey, the dialog system's own entry
// point, so a filter decision is exercised where it is made.
func lfPress(t *testing.T, m Model, keys ...string) Model {
	t.Helper()
	for _, k := range keys {
		next, _ := m.handleDialogKey(lfKey(t, k))
		got, ok := next.(Model)
		if !ok {
			t.Fatalf("handleDialogKey(%q) returned %T, want Model", k, next)
		}
		m = got
	}
	return m
}

// lfType presses "/" and then each rune of text.
func lfType(t *testing.T, m Model, text string) Model {
	t.Helper()
	keys := []string{"/"}
	for _, r := range text {
		if r == ' ' {
			keys = append(keys, "space")
			continue
		}
		keys = append(keys, string(r))
	}
	return lfPress(t, m, keys...)
}

func TestListFilter_HandleKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		start      listFilter
		key        string
		wantTyping bool
		wantQuery  string
		want       filterKeyResult
	}{
		{"slash starts typing", listFilter{}, "/", true, "", filterConsumed},
		{"slash resumes a kept filter", listFilter{query: "ab"}, "/", true, "ab", filterConsumed},
		{"esc clears a kept filter", listFilter{query: "ab"}, "esc", false, "", filterCleared},
		{"esc with no filter is not ours", listFilter{}, "esc", false, "", filterIgnored},
		{"a letter with no filter is not ours", listFilter{}, "j", false, "", filterIgnored},
		{"a letter while kept is not ours", listFilter{query: "ab"}, "j", false, "ab", filterIgnored},
		{"esc while typing clears", listFilter{typing: true, query: "ab"}, "esc", false, "", filterCleared},
		{"shift+enter keeps the list", listFilter{typing: true, query: "ab"}, "shift+enter", false, "ab", filterConsumed},
		{"shift+enter on an empty query leaves", listFilter{typing: true}, "shift+enter", false, "", filterCleared},
		{"backspace drops a rune", listFilter{typing: true, query: "ab"}, "backspace", true, "a", filterChanged},
		{"backspace on an empty query leaves", listFilter{typing: true}, "backspace", false, "", filterCleared},
		{"a letter is text", listFilter{typing: true, query: "a"}, "j", true, "aj", filterChanged},
		{"an uppercase letter is text", listFilter{typing: true}, "K", true, "K", filterChanged},
		{"a slash is text", listFilter{typing: true, query: "a"}, "/", true, "a/", filterChanged},
		{"space is text", listFilter{typing: true, query: "a"}, "space", true, "a ", filterChanged},
		// Review focus 1: a terminal that reports Shift+Enter as Enter must
		// still leave the filter usable — Enter goes to the list.
		{"enter goes to the list", listFilter{typing: true, query: "ab"}, "enter", true, "ab", filterIgnored},
		{"an arrow goes to the list", listFilter{typing: true, query: "ab"}, "down", true, "ab", filterIgnored},
		{"tab goes to the list", listFilter{typing: true, query: "ab"}, "tab", true, "ab", filterIgnored},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := tt.start
			got := f.handleKey(lfKey(t, tt.key))
			if got != tt.want || f.typing != tt.wantTyping || f.query != tt.wantQuery {
				t.Fatalf("handleKey(%q) on %+v = %v, filter %+v; want %v, typing=%v query=%q",
					tt.key, tt.start, got, f, tt.want, tt.wantTyping, tt.wantQuery)
			}
		})
	}
}

// Review focus 3: a paste is free text from another program. It must come out
// printable, bounded, and drawable inside the box.
func TestListFilter_CapAndSanitize(t *testing.T) {
	t.Parallel()
	f := listFilter{typing: true}
	// Built from code points, never written as escapes or raw runes: an OSC 52
	// (ESC ] 52 … BEL) and a right-to-left override.
	hostile := string(rune(0x1b)) + "]52;c;AAAA" + string(rune(0x07)) + string(rune(0x202e))
	if !f.paste(hostile + strings.Repeat("a", 1<<20)) {
		t.Fatal("paste while typing was not taken")
	}
	if n := utf8.RuneCountInString(f.query); n != listFilterCap {
		t.Errorf("query holds %d runes, want the cap %d", n, listFilterCap)
	}
	for _, r := range f.query {
		if r < 0x20 || r == 0x7f || r == 0x202e {
			t.Fatalf("query kept the control or bidi rune %U: %q", r, f.query)
		}
	}
	if w := lipgloss.Width(f.line(20)); w > 20 {
		t.Errorf("line(20) is %d cells wide", w)
	}
	if !strings.HasSuffix(f.line(20), "│") {
		t.Errorf("line(20) = %q, want the caret kept at the end", f.line(20))
	}

	kept := listFilter{query: "x"}
	if kept.paste("y") {
		t.Error("a paste was taken while the filter is not being typed")
	}
	if kept.query != "x" {
		t.Errorf("query = %q, a refused paste changed it", kept.query)
	}

	full := listFilter{typing: true, query: strings.Repeat("b", listFilterCap)}
	if got := full.handleKey(lfKey(t, "c")); got != filterConsumed || utf8.RuneCountInString(full.query) != listFilterCap {
		t.Errorf("a key at the cap = %v with %d runes; want it spent and the query unchanged",
			got, utf8.RuneCountInString(full.query))
	}
}

func TestFilterIndices_PrefixFirstStable(t *testing.T) {
	t.Parallel()
	rows := []string{"barfoo", "Foo", "xfoo", "food", "zzz"}
	text := func(i int) string { return rows[i] }
	if got, want := filterIndices(len(rows), "FOO", text), []int{1, 3, 0, 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("filterIndices(FOO) = %v, want %v (prefix matches first, source order inside a rank)", got, want)
	}
	if got, want := filterIndices(len(rows), "", text), []int{0, 1, 2, 3, 4}; !reflect.DeepEqual(got, want) {
		t.Errorf("filterIndices(\"\") = %v, want every index %v", got, want)
	}
	if got := filterIndices(len(rows), "nope", text); len(got) != 0 {
		t.Errorf("filterIndices(nope) = %v, want none", got)
	}
}

func TestMoveInView(t *testing.T) {
	t.Parallel()
	view := []int{2, 5, 9}
	tests := []struct {
		name       string
		view       []int
		src, delta int
		want       int
	}{
		{"one down", view, 5, 1, 9},
		{"clamped at the end", view, 9, 1, 9},
		{"clamped at the start", view, 2, -1, 2},
		{"a page past the end", view, 2, 50, 9},
		{"a source the view lacks lands on the first row", view, 7, 1, 2},
		{"an empty view leaves the source", nil, 4, 1, 4},
	}
	for _, tt := range tests {
		if got := moveInView(tt.view, tt.src, tt.delta); got != tt.want {
			t.Errorf("%s: moveInView(%v, %d, %d) = %d, want %d", tt.name, tt.view, tt.src, tt.delta, got, tt.want)
		}
	}
	if got := edgeInView(view, 5, true); got != 9 {
		t.Errorf("edgeInView(last) = %d, want 9", got)
	}
	if got := edgeInView(view, 5, false); got != 2 {
		t.Errorf("edgeInView(first) = %d, want 2", got)
	}
	if got := snapToView(view, 5, false); got != 5 {
		t.Errorf("snapToView kept=%d, want the row it was on (5)", got)
	}
	if got := snapToView(view, 5, true); got != 2 {
		t.Errorf("snapToView after a query change = %d, want the best match (2)", got)
	}
	if got := snapToView(view, 7, false); got != 2 {
		t.Errorf("snapToView for a hidden row = %d, want the first shown row (2)", got)
	}
}

// Review focus 5: the filter belongs to the list that has the keyboard. Any
// way of leaving that list — here Tab to another field, which no filter code
// sees — must drop it. Driven through Update, because the reset lives in
// Update's deferred choke point and nowhere else.
func TestListFilterScope_ResetsWhenFocusMoves(t *testing.T) {
	base, _ := inputOrderTestModel(t, "pane-1", true)
	m := *base
	m.cfg = config.Default()
	m.initKeymap()
	pick := repoPickModel(t, []string{"/work/alpha", "/work/beta"})
	m.dialog, m.repoCandidates, m.cwdBrowseDir = pick.dialog, pick.repoCandidates, pick.cwdBrowseDir
	m.pluginRegistry, m.selectedPlugin = pick.pluginRegistry, pick.selectedPlugin
	m.width, m.height = 120, 40
	m.listFilterOwner = m.listFilterScope()
	if m.listFilterOwner != scopeSetupPick {
		t.Fatalf("fixture scope = %q, want the pick list", m.listFilterOwner)
	}

	step := func(m Model, msg tea.Msg) Model {
		t.Helper()
		next, _ := m.Update(msg)
		got, ok := next.(Model)
		if !ok {
			t.Fatalf("Update returned %T, want Model", next)
		}
		return got
	}
	m = step(m, lfKey(t, "/"))
	m = step(m, lfKey(t, "b"))
	if !m.listFilter.typing || m.listFilter.query != "b" {
		t.Fatalf("filter = %+v after typing, want typing with query b", m.listFilter)
	}

	m = step(m, lfKey(t, "tab"))
	if m.listFilterScope() == scopeSetupPick {
		t.Fatal("Tab did not move focus off the pick list; the test would prove nothing")
	}
	if m.listFilter != (listFilter{}) {
		t.Errorf("filter = %+v after focus moved, want it dropped", m.listFilter)
	}
}

// A paste while a filter is typed goes into the filter. Before this feature a
// paste in any of these lists fell through to sendClipboardToPane and was typed
// into the pane behind the dialog.
func TestPaste_WhileFilterTyping_NeverReachesPane(t *testing.T) {
	base, _ := inputOrderTestModel(t, "pane-1", true)
	m := *base
	m.cfg = config.Default()
	m.initKeymap()
	m.dialog = dialogCommandHistory
	m.history = historyModel(3, 100, 40).history
	m.width, m.height = 100, 40
	// What Update records once the modal has the keyboard.
	m.listFilterOwner = m.listFilterScope()
	if m.listFilterOwner != scopeHistory {
		t.Fatalf("fixture: the history list does not have the keyboard (scope %q)", m.listFilterOwner)
	}

	next, _ := m.Update(lfKey(t, "/"))
	m = next.(Model)
	next, cmd := m.Update(tea.PasteMsg{Content: "entry002\r"})
	m = next.(Model)

	if cmd != nil {
		t.Error("the paste returned a command; filter text needs none")
	}
	if m.listFilter.query != "entry002" {
		t.Errorf("query = %q, want the pasted text without its line break", m.listFilter.query)
	}
	select {
	case in := <-m.inputCh:
		t.Fatalf("the paste reached the pane behind the dialog: %q", in.data)
	default:
	}
	if m.history.cursor != 2 {
		t.Errorf("cursor = %d, want the one matching entry (2)", m.history.cursor)
	}
}
