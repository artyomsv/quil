package tui

import (
	"fmt"
	"log"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/plugin"
)

// dirBrowseOps is what differs between the three dialogs that show the
// directory browser: how a navigation request is stamped, and what Enter does
// when there is nothing to navigate. Everything else — the keys, the cursor,
// the scroll, the filter — is one handler (handleDirBrowseKey).
//
// The functions take the Model explicitly rather than closing over one: the
// handlers have value receivers, so a closure would capture the caller's copy
// and navigate with state the handler has already moved on from.
type dirBrowseOps struct {
	to     func(m *Model, dir, child, selectName string) tea.Cmd
	up     func(m *Model) tea.Cmd
	submit func(m Model) (tea.Model, tea.Cmd)
	logTag string
}

func setupBrowseOps(p *plugin.PanePlugin) dirBrowseOps {
	return dirBrowseOps{
		to:     (*Model).browseTo,
		up:     (*Model).browseUp,
		submit: func(m Model) (tea.Model, tea.Cmd) { return m.submitSetupDialog(p) },
		logTag: "setup dialog",
	}
}

func projectBrowseOps() dirBrowseOps {
	return dirBrowseOps{
		to:     (*Model).projectBrowseTo,
		up:     (*Model).projectBrowseUp,
		submit: Model.submitProjectForm,
		logTag: "project dialog",
	}
}

func templateBrowseOps() dirBrowseOps {
	return dirBrowseOps{
		to:     (*Model).templateBrowseTo,
		up:     (*Model).templateBrowseUp,
		submit: Model.submitTemplateDialog,
		logTag: "template dialog",
	}
}

// dirBrowseScope is the filter scope of whichever dialog is showing the
// browser. The browser state is shared, so the dialog decides.
func (m Model) dirBrowseScope() string {
	switch m.dialog {
	case dialogProjectNew, dialogProjectRename:
		return scopeProjectRoot
	case dialogNewTemplate:
		return scopeTemplateDir
	}
	return scopeSetupCWD
}

// browseView is the directory listing as the filter leaves it: source indices
// into cwdBrowseEntries. ".." is not a folder anyone searches for, so it is
// hidden while a query is set — unless the query IS "..", so that Enter can
// take it.
func (m Model) browseView() []int {
	entries := m.cwdBrowseEntries
	q := m.filterQueryFor(m.dirBrowseScope())
	if q == "" {
		return filterIndices(len(entries), "", nil)
	}
	view := filterIndices(len(entries), q, func(i int) string { return entries[i] })
	out := view[:0]
	for _, i := range view {
		if entries[i] != ".." || q == ".." {
			out = append(out, i)
		}
	}
	return out
}

// adjustBrowseScroll keeps the cursor inside the visible window. The scroll
// offset counts VIEW rows, so a filtered listing scrolls over what is shown.
func (m *Model) adjustBrowseScroll() {
	view := m.browseView()
	pos := posInView(view, m.cwdBrowseCursor)
	if pos < 0 {
		pos = 0
	}
	if pos < m.cwdBrowseScroll {
		m.cwdBrowseScroll = pos
	}
	if pos >= m.cwdBrowseScroll+browserVisibleRows {
		m.cwdBrowseScroll = pos - browserVisibleRows + 1
	}
	if maxScroll := len(view) - browserVisibleRows; m.cwdBrowseScroll > maxScroll {
		m.cwdBrowseScroll = maxScroll
	}
	if m.cwdBrowseScroll < 0 {
		m.cwdBrowseScroll = 0
	}
}

// snapBrowseCursor puts the cursor on a row the filter still shows. changed
// is true when the query itself changed, which sends it to the best match.
func (m *Model) snapBrowseCursor(changed bool) {
	m.cwdBrowseCursor = snapToView(m.browseView(), m.cwdBrowseCursor, changed)
	if changed {
		m.cwdBrowseScroll = 0
	}
	m.adjustBrowseScroll()
}

// dirBrowseDescend navigates into the entry under the cursor.
func (m *Model) dirBrowseDescend(entry string, ops dirBrowseOps) tea.Cmd {
	switch {
	case entry == "..":
		return ops.up(m)
	case m.cwdBrowseDir == "":
		// Root list: every row is already a full root path, so it is asked
		// about directly rather than joined onto anything.
		return ops.to(m, entry, "", "")
	default:
		// Child, not a join. The daemon joins with its own separator — see
		// BrowseDirReqPayload — so a Windows TUI against a Linux daemon
		// cannot ask for a path shaped like its own filesystem.
		return ops.to(m, m.cwdBrowseDir, entry, "")
	}
}

// dirBrowseFilterKey gives the shared filter first refusal on a key aimed at
// the directory browser. It reports whether the key is spent.
//
// Two keys are the browser's own. A path separator typed into a non-empty
// query descends into the highlighted match and keeps typing, so "foo/bar"
// walks two levels. Each level is its own browse request — the daemon takes a
// single path element as the child and refuses anything holding a separator.
// Backspace on an empty query is the way back: it goes up one folder and keeps
// typing, where the other lists leave the filter.
func (m *Model) dirBrowseFilterKey(msg tea.KeyPressMsg, ops dirBrowseOps) (bool, tea.Cmd) {
	if m.listFilter.typing && m.listFilter.query == "" && msg.String() == "backspace" {
		// Not while a listing is on its way: "up" is counted from the folder on
		// screen, which is still the PREVIOUS level, so it would go one too far.
		if m.browse.pending {
			return true, nil
		}
		return true, ops.up(m)
	}
	if m.listFilter.typing && (msg.Text == "/" || msg.Text == `\`) {
		// Not while a listing is on its way: the rows on screen are then the
		// PREVIOUS level, so "foo/ba/" typed faster than one round trip would
		// descend into a match beside foo, and replace the request for foo.
		// The text typed so far is kept and narrows the listing when it lands.
		if m.browse.pending {
			// Kept in the query as typed. dirBrowseTypeAhead walks it when
			// the listing lands, so "rep/qu/src" typed faster than the round
			// trips still ends in rep*/qu* narrowed by src.
			if m.listFilter.query != "" {
				m.listFilter.appendText("/")
			}
			return true, nil
		}
		if m.listFilter.query == "." {
			// "./" is the folder on screen, not the first name with a dot.
			m.listFilter.query = ""
			m.snapBrowseCursor(true)
			return true, nil
		}
		if m.listFilter.query == ".." {
			// The parent, whatever row is highlighted: a folder named "..cache"
			// matches the query too, and a filesystem root has no ".." row.
			m.listFilter.query = ""
			m.snapBrowseCursor(true)
			return true, ops.up(m)
		}
		if m.listFilter.query == "" || posInView(m.browseView(), m.cwdBrowseCursor) < 0 {
			return true, nil
		}
		entry := m.cwdBrowseEntries[m.cwdBrowseCursor]
		m.listFilter.query = ""
		return true, m.dirBrowseDescend(entry, ops)
	}
	return m.filterKey(msg, (*Model).snapBrowseCursor), nil
}

// dirBrowseTypeAhead runs when a listing lands, and when a relative path is
// pasted. A query that holds a separator is a path from the folder on screen:
// the part before the separator picks a folder HERE, and the rest is for the
// level after it. One level per listing, because the daemon takes one path
// element per request.
//
// A part that matches nothing stops the walk: the query becomes that part, so
// the list says which name was not found, and the rest is dropped.
func (m *Model) dirBrowseTypeAhead() tea.Cmd {
	if !m.listFilter.typing || m.filterQueryFor(m.dirBrowseScope()) == "" {
		return nil
	}
	ops, ok := m.dirBrowseOpsForScope()
	if !ok {
		return nil
	}
	// Every turn takes one part off the query, so the loop ends.
	for {
		head, rest, found := strings.Cut(m.listFilter.query, "/")
		if !found {
			m.snapBrowseCursor(true)
			return nil
		}
		if head == "" || head == "." {
			m.listFilter.query = rest // "a//b" and "./a" name the same level
			continue
		}
		if head == ".." {
			// Never looked up by name; see dirBrowseFilterKey.
			m.listFilter.query = rest
			if cmd := ops.up(m); cmd != nil {
				return cmd
			}
			// No request was needed: above a drive is the drive list, shown at
			// once, and above "/" is "/" itself. No listing will land to
			// continue the walk, so continue here.
			continue
		}
		m.listFilter.query = head
		m.snapBrowseCursor(true)
		if posInView(m.browseView(), m.cwdBrowseCursor) < 0 {
			return nil
		}
		entry := m.cwdBrowseEntries[m.cwdBrowseCursor]
		m.listFilter.query = rest
		return m.dirBrowseDescend(entry, ops)
	}
}

// dropBrowseAhead forgets the text meant for a folder that could not be
// opened. The listing on screen is still the previous one, and the text left
// in the query would be matched, or walked, against the wrong level.
//
// Not while the pre-fill chain still has candidates: the dialog is then only
// looking for its opening folder, and the text is for whichever one answers.
func (m *Model) dropBrowseAhead() {
	// filterQueryFor, not the bare query: the answer can come after the user
	// moved on to another list, and the filter is then that list's.
	if m.filterQueryFor(m.dirBrowseScope()) == "" || len(m.browseCandidates) > 0 {
		return
	}
	m.listFilter.query = ""
	m.snapBrowseCursor(false)
}

// pastedPathCap bounds a pasted relative path, in runes. Larger than
// listFilterCap because the walk takes a level off it per listing. A longer
// path is refused, never cut: a cut path names a different folder.
const pastedPathCap = 1024

// isRootedPath reports whether a pasted path says where it starts: "/", "\",
// "~" or a Windows drive. Textual, and the same on every OS, because the
// daemon that holds the filesystem may run another one than this client.
func isRootedPath(p string) bool {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	if len(p) < 3 || p[1] != ':' || (p[2] != '/' && p[2] != '\\') {
		return false
	}
	return (p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')
}

// dirBrowsePaste routes a paste aimed at the directory browser, from the
// terminal or from the browser's own Ctrl+V.
//
// Only a rooted path is a jump. Anything else is handled as if it was typed: a
// relative path walks from the folder on screen, one level at a time. Sent as
// a jump, the daemon would resolve it against its OWN working directory, which
// is a folder nobody is looking at.
//
// Dropped while a listing is on its way: a jump would race the request in
// flight (the daemon lists one directory at a time and refuses the second),
// and a relative path would be matched against the previous level. Dropped too
// while the setup dialog still looks for its opening folder: that answer sets
// the folder field and would replace the one the paste asked for.
func (m *Model) dirBrowsePaste(text string, ops dirBrowseOps) tea.Cmd {
	if m.browse.pending || m.setupFolderScanning() {
		return nil
	}
	m.cwdInputError = ""
	path := sanitizePastedPath(text)
	if isRootedPath(path) {
		m.listFilter.reset()
		return ops.to(m, path, "", "")
	}
	// Not reduced to printable runes: that would look up a different name than
	// the one pasted. The filter line does it when it draws the query.
	rel := strings.ReplaceAll(path, `\`, "/")
	if rel == ".." || strings.HasSuffix(rel, "/..") {
		rel += "/" // the last ".." is a step to take, not a name to look for
	}
	if !strings.Contains(rel, "/") {
		// The text as pasted, not path: a space at its edge joins it to what
		// is already typed ("my" + " folder").
		if m.startFilterWith(text) {
			m.snapBrowseCursor(true)
		}
		return nil
	}
	query := m.listFilter.query + rel
	if utf8.RuneCountInString(query) > pastedPathCap {
		m.cwdInputError = "pasted path is too long"
		return nil
	}
	m.listFilter.typing = true
	m.listFilter.query = query
	return m.dirBrowseTypeAhead()
}

// setupFolderScanning reports whether the setup dialog waits for the answer that
// fills its folder field: git discovery, or the check of the recent folders.
// Both have a timeout, so this always ends. The dialog is checked because a scan
// outlives the dialog that started it, and must not block another browser.
func (m Model) setupFolderScanning() bool {
	if m.dialog != dialogCreatePaneSetup {
		return false
	}
	return m.recentScan.gen != "" ||
		(m.repoScan.gen != "" && m.repoScan.purpose == repoScanPickList)
}

// handleDirBrowseKey is the directory browser's key handler, shared by the
// pane setup dialog, the project form and the template dialog. Arrows
// navigate, Enter descends, and Ctrl+V pastes a path to jump there.
//
// The cursor is a SOURCE index into cwdBrowseEntries whether or not a filter
// is set; every move goes through the view, so a filtered listing is walked
// row by visible row while everything that reads the cursor stays as it was.
func (m Model) handleDirBrowseKey(key string, ops dirBrowseOps) (tea.Model, tea.Cmd) {
	if len(m.cwdBrowseEntries) == 0 {
		switch key {
		case "enter":
			// Nothing to navigate — Enter still moves on, with whatever
			// cwdBrowseDir currently holds (commonly "").
			return ops.submit(m)
		case "ctrl+v":
			// Falls through to the paste branch below. There is nothing to
			// navigate, but a pasted path can still get the browser somewhere —
			// and after a listing that failed it is the only way out.
		default:
			return m, nil
		}
	}

	view := m.browseView()
	switch key {
	case "up", "k":
		m.cwdBrowseCursor = moveInView(view, m.cwdBrowseCursor, -1)
		m.adjustBrowseScroll()
		return m, nil

	case "down", "j":
		m.cwdBrowseCursor = moveInView(view, m.cwdBrowseCursor, 1)
		m.adjustBrowseScroll()
		return m, nil

	case "pgup":
		m.cwdBrowseCursor = moveInView(view, m.cwdBrowseCursor, -browserVisibleRows)
		m.adjustBrowseScroll()
		return m, nil

	case "pgdown":
		m.cwdBrowseCursor = moveInView(view, m.cwdBrowseCursor, browserVisibleRows)
		m.adjustBrowseScroll()
		return m, nil

	case "home":
		m.cwdBrowseCursor = edgeInView(view, m.cwdBrowseCursor, false)
		m.adjustBrowseScroll()
		return m, nil

	case "end":
		m.cwdBrowseCursor = edgeInView(view, m.cwdBrowseCursor, true)
		m.adjustBrowseScroll()
		return m, nil

	case "enter", "right", "l":
		// A filter that matches nothing leaves the cursor on a row that is
		// not on screen. Acting on it would descend into a folder the user
		// cannot see.
		if m.filterHides(view, m.cwdBrowseCursor) || m.cwdBrowseCursor < 0 || m.cwdBrowseCursor >= len(m.cwdBrowseEntries) {
			return m, nil
		}
		// Under a filter the highlighted row was chosen by text typed against
		// the rows on screen. While a listing is on its way those rows are
		// the previous level, so the match is not the one the user means.
		if m.listFilter.engaged() && m.browse.pending {
			return m, nil
		}
		entry := m.cwdBrowseEntries[m.cwdBrowseCursor]
		m.listFilter.reset()
		cmd := m.dirBrowseDescend(entry, ops)
		return m, cmd

	case "backspace", "left", "h":
		m.listFilter.reset()
		cmd := ops.up(&m)
		return m, cmd

	case "ctrl+v":
		// Through the clipboardReadText seam, like the pane paste path: the
		// real reader touches the OS clipboard, which no test can rely on.
		text, err := clipboardReadText()
		if err != nil {
			log.Printf("%s: clipboard read: %v", ops.logTag, err)
			m.cwdInputError = fmt.Sprintf("clipboard: %v", err)
			return m, nil
		}
		// sanitizePastedPath is the whole of the client-side cleaning: trim,
		// unquote (Windows "Copy as path" wraps in double quotes), and strip
		// control bytes so a clipboard payload cannot inject escapes into the
		// error line. Everything else — ~ expansion, Abs, the existence check —
		// is the DAEMON's answer to give: statting locally is what made a
		// perfectly valid remote path unpasteable, and the response's Error
		// reports a bad path honestly.
		// Ctrl+V follows the same rule a terminal paste does.
		cmd := m.dirBrowsePaste(text, ops)
		return m, cmd
	}
	return m, nil
}

// dirBrowseHint is the browser's key hint.
const dirBrowseHint = "↑↓ move  Enter descend  ← up  / filter  Ctrl+V paste"

// renderDirBrowseListing paints the browser's rows and the one status line
// under them, for all three dialogs. It always writes browserVisibleRows+1
// lines, so the dialog's height does not depend on the listing, on the filter,
// or on which status applies.
//
// rowWidth is the cell budget of one entry name; hintStyle renders the status
// line and owns its truncation.
func (m Model) renderDirBrowseListing(focused bool, rowWidth int, hintStyle func(string) string) string {
	var b strings.Builder
	entries := m.cwdBrowseEntries
	view := m.browseView()
	filtering := focused && m.filterActiveFor(m.dirBrowseScope())

	for i := 0; i < browserVisibleRows; i++ {
		pos := m.cwdBrowseScroll + i
		if pos >= len(view) {
			if i == 0 && filtering && len(view) == 0 && m.listFilter.query != "" {
				b.WriteString("    " + dialogSubtle.Render(filterNotFound(m.listFilter.query, rowWidth)))
			}
			b.WriteString("\n")
			continue
		}
		idx := view[pos]
		name := entries[idx]
		displayName := name
		if name != ".." && !strings.HasSuffix(name, `\`) {
			displayName = name + "/"
		}
		// name is BrowseEntry.Name off the wire and may be remote — sanitized
		// here, at render, on the DISPLAY copy only. The ".." / trailing-"\"
		// checks above run against the raw value on purpose: they compare
		// against the synthetic ".." marker this package adds itself.
		// Truncated as well as sanitized: sanitizeRemoteText imposes no budget
		// and renderDialog's lipgloss.Place does not clip, so one very long
		// remote filename would soft-wrap the box out of its own height.
		displayName = truncateToWidth(sanitizeRemoteText(displayName), rowWidth)
		if focused && idx == m.cwdBrowseCursor {
			b.WriteString("  > " + dialogSelected.Render(displayName) + "\n")
		} else {
			b.WriteString("    " + dialogNormal.Render(displayName) + "\n")
		}
	}

	// One line, whatever the state. The error comes FIRST because it is the
	// only branch reporting that something went wrong, and it is reachable
	// with a listing still on screen: a failed descend deliberately leaves the
	// previous listing in place. Pending outranks the rest for the same reason
	// — it is the only feedback that the keypress registered at all.
	switch {
	case m.browse.err != "":
		// browse.err is usually BrowseDirRespPayload.Error, which can embed a
		// remote path — sanitize on the way out.
		b.WriteString(hintStyle("    ✗ "+sanitizeRemoteText(m.browse.err)) + "\n")
	case m.browse.pending:
		b.WriteString(dialogSubtle.Render("    (loading…)") + "\n")
	case filtering:
		line := "    " + m.listFilter.line(rowWidth)
		if len(view) > 0 {
			line += fmt.Sprintf("  %d/%d", posInView(view, m.cwdBrowseCursor)+1, len(view))
		}
		b.WriteString(hintStyle(line) + "\n")
	case len(entries) > 0:
		hint := dirBrowseHint
		if len(entries) > browserVisibleRows {
			// Scroll indicator — position inside the list.
			hint = fmt.Sprintf("%d/%d  %s", m.cwdBrowseCursor+1, len(entries), hint)
		}
		if m.cwdBrowseTruncated {
			// LEADING, so the width clamp can only ever eat the navigation
			// hints — which the user has already read — rather than the one
			// part of this line that is news.
			hint = truncatedHintPrefix + hint
		}
		b.WriteString(hintStyle("    "+hint) + "\n")
	case m.cwdBrowseTruncated:
		// Capped, yet nothing to show: every entry that survived the cap was
		// a file. The answer is still partial and saying nothing would imply
		// otherwise.
		b.WriteString(hintStyle("    "+truncatedHintPrefix) + "\n")
	default:
		b.WriteString(dialogSubtle.Render("    (empty directory)") + "\n")
	}
	return b.String()
}

// pickView is the setup dialog's pick list (git repos or recent locations) as
// the filter leaves it. The trailing "Browse…" row is index len(pick); it is
// an escape hatch, not a folder, so it is hidden while a query is set.
func (m Model) pickView() []int {
	pick, _ := m.activeCWDPick()
	q := m.filterQueryFor(scopeSetupPick)
	view := filterIndices(len(pick), q, func(i int) string { return pick[i] })
	if q == "" {
		view = append(view, len(pick))
	}
	return view
}

// snapPickCursor puts the pick cursor on a row the filter still shows, and
// keeps cwdBrowseDir on the highlighted candidate as a plain cursor move does.
func (m *Model) snapPickCursor(changed bool) {
	pick, _ := m.activeCWDPick()
	next := snapToView(m.pickView(), m.cwdBrowseCursor, changed)
	if next == m.cwdBrowseCursor {
		return
	}
	m.cwdBrowseCursor = next
	if next < len(pick) {
		m.onSetupCWDChanged(pick[next])
	}
}
