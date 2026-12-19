package tui

import (
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/ipc"
)

// The "Worktrees…" view: the daemon's record of worktrees and branches that
// appeared while agents ran, and a way to clean them up.
//
// Picking an entry opens the CLOSE dialog's own confirm (confirmKindAgentWT),
// so the file list, the branch row and the `y` rule are the
// same code a pane close uses. Every request names the entry by the daemon's
// id; the daemon re-checks it against git before acting.

// confirmKindAgentWT is the confirm kind for one record entry.
const confirmKindAgentWT = "agentwt"

// agentWTTimeout bounds the list request; the facts request uses
// worktreeStatusTimeout like the close dialog.
var agentWTTimeout = 6 * time.Second

// agentWTView is the view's state. Zero value = closed (m.dialog decides).
type agentWTView struct {
	dest    string
	entries []ipc.AgentWorktreeInfo
	// uncertain lists repositories whose record may miss items.
	uncertain []string
	loading   bool
	err       string
	notice    string
	gen       string
	cursor    int
	showGone  bool
	// entry is the one the confirm is about.
	entry ipc.AgentWorktreeInfo
}

type agentWTListMsg struct {
	Resp ipc.AgentWorktreesRespPayload
	Gen  string
}

type agentWTListTimeoutMsg struct{ gen string }

type agentWTFactsMsg struct {
	Resp ipc.AgentWorktreeFactsRespPayload
	Gen  string
}

type agentWTActMsg struct {
	Resp ipc.AgentWorktreeActRespPayload
}

// openAgentWorktrees opens the view on the active project's destination.
func (m Model) openAgentWorktrees() (tea.Model, tea.Cmd) {
	m.agentWT = agentWTView{dest: m.activeDest()}
	m.dialog = dialogAgentWorktrees
	return m, tea.Batch(tea.ClearScreen, m.requestAgentWTList())
}

// requestAgentWTList asks the daemon for the record.
func (m *Model) requestAgentWTList() tea.Cmd {
	gen := m.nextReqGen()
	m.agentWT.gen, m.agentWT.loading, m.agentWT.err = gen, true, ""
	return m.sendAgentWT(ipc.MsgAgentWorktreesReq, struct{}{}, gen,
		tea.Tick(agentWTTimeout, func(time.Time) tea.Msg { return agentWTListTimeoutMsg{gen: gen} }))
}

// sendAgentWT sends one id-bearing request to the view's destination, with
// an optional timeout command beside it. The destination and the client are
// read here, on the Update goroutine: a Cmd runs on its own goroutine and must
// not reach back into the Model (requestWorktreeStatus's rule).
func (m *Model) sendAgentWT(typ string, payload any, gen string, timeout tea.Cmd) tea.Cmd {
	dest, client := m.agentWT.dest, m.client
	send := func() tea.Msg {
		msg, err := ipc.NewMessage(typ, payload)
		if err != nil {
			log.Printf("agent worktrees: encode %s: %v", typ, err)
			return nil
		}
		msg.ID = gen
		if client == nil {
			return nil
		}
		stampDest(msg, dest)
		if err := client.Send(msg); err != nil {
			log.Printf("agent worktrees: send %s: %v", typ, err)
		}
		return nil
	}
	if timeout == nil {
		return send
	}
	return tea.Batch(send, timeout)
}

func (m *Model) applyAgentWTList(msg agentWTListMsg) {
	if msg.Gen != m.agentWT.gen {
		return
	}
	// The cursor stays on the SAME entry across a refresh: the list re-sorts
	// and rows come and go, and a key pressed right after (f forgets with no
	// confirm) must act on the row the user was looking at, not its index.
	keep := ""
	if rows := m.visibleAgentWT(); m.agentWT.cursor < len(rows) {
		keep = rows[m.agentWT.cursor].ID
	}
	m.agentWT.loading = false
	m.agentWT.err = msg.Resp.Error
	m.agentWT.entries = msg.Resp.Entries
	m.agentWT.uncertain = msg.Resp.UncertainRepos
	rows := m.visibleAgentWT()
	m.agentWT.cursor = max(0, min(m.agentWT.cursor, len(rows)-1))
	for i, e := range rows {
		if keep != "" && e.ID == keep {
			m.agentWT.cursor = i
			break
		}
	}
}

func (m *Model) applyAgentWTListTimeout(msg agentWTListTimeoutMsg) {
	if msg.gen != m.agentWT.gen || !m.agentWT.loading {
		return
	}
	m.agentWT.loading = false
	m.agentWT.err = "the daemon did not answer — is it running, and new enough?"
}

// applyAgentWTFacts lands the facts on the confirm's one row, through the
// close dialog's own status path.
func (m *Model) applyAgentWTFacts(msg agentWTFactsMsg) {
	st := msg.Resp.Status
	st.Path = m.agentWT.entry.Path
	m.applyWorktreeStatus(worktreeStatusMsg{
		Resp: ipc.WorktreeStatusRespPayload{Paths: []string{st.Path}, Statuses: []ipc.WorktreeStatus{st}, Error: msg.Resp.Error},
		Gen:  msg.Gen,
	})
}

func (m *Model) applyAgentWTAct(msg agentWTActMsg) tea.Cmd {
	if msg.Resp.Error != "" {
		m.agentWT.notice = "Refused: " + msg.Resp.Error
	} else {
		m.agentWT.notice = msg.Resp.Notice
	}
	// Refreshed while the view OR its confirm is up: an answer landing while
	// the confirm is open would otherwise leave the acted-on row in the list
	// the user returns to, until r.
	if m.dialog != dialogAgentWorktrees && !(m.dialog == dialogConfirm && m.confirmKind == confirmKindAgentWT) {
		return nil
	}
	return m.requestAgentWTList()
}

// visibleAgentWT is the list the cursor walks: gone entries only when asked
// for, the active project's repository first, newest first inside.
func (m Model) visibleAgentWT() []ipc.AgentWorktreeInfo {
	return m.agentWTRows(m.filterQueryFor(scopeAgentWT))
}

// agentWTRows is visibleAgentWT for a given query; "" is the whole list.
func (m Model) agentWTRows(q string) []ipc.AgentWorktreeInfo {
	root := ""
	if p := m.cur(); p != nil {
		root = filepath.Clean(p.RootDir)
	}
	// The list filter (listfilter.go) narrows by branch, path, pane name or
	// repository. It only DROPS rows: the order stays repository by
	// repository, because the rows are drawn under repository headers and a
	// best-match-first order would repeat a header for every row.
	var out []ipc.AgentWorktreeInfo
	for _, e := range m.agentWT.entries {
		if e.Gone && !m.agentWT.showGone {
			continue
		}
		if q != "" && filterRank(q, e.Branch+" "+e.Path+" "+e.PaneName+" "+e.Repo) == 0 {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := filepath.Clean(out[i].Repo) == root, filepath.Clean(out[j].Repo) == root
		if ai != aj {
			return ai
		}
		return out[i].Repo < out[j].Repo
	})
	return out
}

// agentWTLabel is what an entry is called: its branch, else its path.
func agentWTLabel(e ipc.AgentWorktreeInfo) string {
	if e.Branch != "" {
		return e.Branch
	}
	return e.Path
}

// agentWTCursorID is the id of the entry under the cursor, "" when there is
// none.
func (m Model) agentWTCursorID() string {
	if rows := m.visibleAgentWT(); m.agentWT.cursor >= 0 && m.agentWT.cursor < len(rows) {
		return rows[m.agentWT.cursor].ID
	}
	return ""
}

// agentWTSeek puts the cursor on the entry with this id, or clamps it into
// the list when that entry is not shown.
func (m *Model) agentWTSeek(id string) {
	rows := m.visibleAgentWT()
	m.agentWT.cursor = max(0, min(m.agentWT.cursor, len(rows)-1))
	for i, e := range rows {
		if id != "" && e.ID == id {
			m.agentWT.cursor = i
			return
		}
	}
}

// snapAgentWTCursor is the filter's "rows changed" step with no entry to
// return to: the first row.
func (m *Model) snapAgentWTCursor(changed bool) {
	if changed {
		m.agentWT.cursor = 0
	}
	m.agentWTSeek("")
}

func (m Model) handleAgentWTKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The list filter gets the key first: its Esc clears the filter, and only
	// an Esc with no filter closes the view. The cursor indexes the filtered
	// rows, so a cleared filter returns to the same entry by id.
	//
	// A filter being typed keeps its keys even while the list is reloading or
	// in error: a typed letter must never reach the keys below, where f
	// forgets a record with no confirm.
	if m.listFilter.typing || (!m.agentWT.loading && m.agentWT.err == "") {
		keep := m.agentWTCursorID()
		if m.filterKey(msg, func(mm *Model, changed bool) {
			if changed {
				mm.snapAgentWTCursor(true)
				return
			}
			mm.agentWTSeek(keep)
		}) {
			return m, nil
		}
	}
	rows := m.visibleAgentWT()
	switch msg.String() {
	case "esc":
		m.dialog = dialogNone
		m.agentWT = agentWTView{}
		return m, tea.ClearScreen
	case "up", "k":
		if m.agentWT.cursor > 0 {
			m.agentWT.cursor--
		}
	case "down", "j":
		if m.agentWT.cursor < len(rows)-1 {
			m.agentWT.cursor++
		}
	case "g":
		m.agentWT.showGone = !m.agentWT.showGone
		m.agentWT.cursor = 0
	case "r":
		return m, m.requestAgentWTList()
	case "f":
		// Forget drops the record only; git is untouched, so no confirm.
		if len(rows) > 0 {
			e := rows[m.agentWT.cursor]
			m.agentWT.notice = "Forgetting…"
			return m, m.sendAgentWT(ipc.MsgAgentWorktreeActReq, ipc.AgentWorktreeActReqPayload{ID: e.ID, Forget: true}, m.nextReqGen(), nil)
		}
	case "enter":
		if len(rows) > 0 {
			e := rows[m.agentWT.cursor]
			// The pick is made: back to the whole list with the cursor on
			// this entry. The confirm takes the keyboard next, which drops
			// the filter anyway — and an index into the filtered rows would
			// then name a different entry when the list comes back.
			m.listFilter.reset()
			m.agentWTSeek(e.ID)
			if e.Gone {
				m.agentWT.notice = "That one is already gone; f forgets it."
				return m, nil
			}
			return m.openAgentWTConfirm(e)
		}
	}
	return m, nil
}

// openAgentWTConfirm opens the close dialog's confirm for one entry and asks
// the daemon for its facts.
func (m Model) openAgentWTConfirm(e ipc.AgentWorktreeInfo) (tea.Model, tea.Cmd) {
	m.resetConfirmWorktrees()
	m.dialog = dialogConfirm
	m.confirmKind = confirmKindAgentWT
	m.confirmID = e.ID
	m.confirmName = agentWTLabel(e)
	m.agentWT.entry = e
	m.confirmWorktrees = []confirmWorktree{{path: e.Path, label: agentWTLabel(e)}}
	if e.Kind == "branch" {
		// No worktree to tick: the branch rows stand on their own.
		m.confirmRemoveWorktree = true
		m.confirmRow = confirmRowLocal
	}
	gen := m.nextReqGen()
	m.confirmWorktreeGen = gen
	cmd := m.sendAgentWT(ipc.MsgAgentWorktreeFactsReq, ipc.AgentWorktreeFactsReqPayload{ID: e.ID}, gen,
		tea.Tick(worktreeStatusTimeout, func(time.Time) tea.Msg { return worktreeStatusTimeoutMsg{gen: gen} }))
	return m, tea.Batch(tea.ClearScreen, cmd)
}

// agentWTBranchEntry reports that the open confirm is about a branch entry.
func (m Model) agentWTBranchEntry() bool {
	return m.confirmKind == confirmKindAgentWT && m.agentWT.entry.Kind == "branch"
}

// sendAgentWTAct sends the confirm's choice and returns to the list.
func (m Model) sendAgentWTAct(removeWorktree, local bool, confirmed []ipc.BranchConfirmation) (tea.Model, tea.Cmd) {
	e := m.agentWT.entry
	m.dialog = dialogAgentWorktrees
	req := ipc.AgentWorktreeActReqPayload{ID: e.ID, DeleteBranch: local,
		AcceptUncertain: m.agentWTEntryUncertain()}
	if e.Kind != "branch" {
		req.RemoveWorktree = removeWorktree
	}
	if len(confirmed) > 0 {
		req.Confirmation = confirmed[0]
	}
	if !req.RemoveWorktree && !local {
		m.agentWT.notice = "Nothing was ticked."
		return m, tea.ClearScreen
	}
	m.agentWT.notice = "Working…"
	return m, tea.Batch(tea.ClearScreen,
		m.sendAgentWT(ipc.MsgAgentWorktreeActReq, req, m.nextReqGen(), nil))
}

// renderAgentWTDialog draws the list.
func (m Model) renderAgentWTDialog() string {
	inner := dialogInnerWidth(m.width, dialogWidth)
	var b strings.Builder
	b.WriteString(dialogTitle.Render("Worktrees and branches from agents"))
	b.WriteString("\n")
	b.WriteString(dialogSubtle.Render(truncateToWidth("Each appeared while the named pane ran.", inner)))
	// One line, whatever the count: a repository whose baseline was read
	// only after an agent could have acted may be missing what it made, and
	// the record says so rather than looking complete.
	extra := 0
	if n := len(m.agentWT.uncertain); n > 0 {
		line := fmt.Sprintf("⚠ May miss items in %s: Quil could not read it before an agent started.",
			elideMiddle(sanitizeRemoteText(m.agentWT.uncertain[0]), 40))
		if n > 1 {
			line = fmt.Sprintf("⚠ May miss items in %d repositories: Quil could not read them before an agent started.", n)
		}
		b.WriteString("\n" + dialogWarn.Render(truncateToWidth(line, inner)))
		extra = 1
	}
	b.WriteString("\n\n")

	rows := m.visibleAgentWT()
	// Lines left for rows and repository headers: the terminal minus the
	// box chrome and the seven fixed lines (title, subtitle, blank,
	// blank + notice, blank, footer).
	budget := 24
	if m.height > 0 {
		budget = max(2, m.height-dialogVChrome-7-extra)
	}
	// listLines is how many lines a list takes inside the budget: one per
	// row, plus one per repository header.
	listLines := func(list []ipc.AgentWorktreeInfo, cursor int) int {
		start, _ := historyWindow(len(list), cursor, 0, max(1, budget/2))
		used, lastRepo := 0, ""
		for i := start; i < len(list); i++ {
			need := 1
			if list[i].Repo != lastRepo {
				need = 2
			}
			if used+need > budget {
				break
			}
			lastRepo = list[i].Repo
			used += need
		}
		return used
	}
	// Under a filter the list is padded back to the height of the whole
	// list, so narrowing it does not move the centred box.
	filterQuery := m.filterQueryFor(scopeAgentWT)
	padTo := 0
	if filterQuery != "" && !m.agentWT.loading && m.agentWT.err == "" {
		padTo = max(1, listLines(m.agentWTRows(""), 0))
	}
	drawn := 1
	switch {
	case m.agentWT.loading:
		b.WriteString("  " + dialogSubtle.Render("Loading…"))
	case m.agentWT.err != "":
		b.WriteString("  " + dialogWarn.Render(truncateToWidth("⚠ "+sanitizeRemoteText(m.agentWT.err), inner-2)))
	case len(rows) == 0 && m.filterQueryFor(scopeAgentWT) != "":
		b.WriteString("  " + dialogSubtle.Render(filterNotFound(m.listFilter.query, inner-2)))
	case len(rows) == 0:
		b.WriteString("  " + dialogSubtle.Render("Nothing recorded."))
	default:
		// Each row may bring a header, so the window is half the budget —
		// which keeps the cursor row on screen — and rows are drawn until
		// the budget is spent.
		start, _ := historyWindow(len(rows), m.agentWT.cursor, 0, max(1, budget/2))
		used, lastRepo := 0, ""
		for i := start; i < len(rows); i++ {
			e := rows[i]
			need := 1
			if e.Repo != lastRepo {
				need = 2
			}
			if used+need > budget {
				break
			}
			if e.Repo != lastRepo {
				lastRepo = e.Repo
				b.WriteString(dialogSubtle.Render(truncateToWidth(elideMiddle(sanitizeRemoteText(e.Repo), inner), inner)) + "\n")
			}
			b.WriteString(m.agentWTRow(e, i == m.agentWT.cursor, inner) + "\n")
			used += need
		}
		// Every row line ends in a line break, so the block is one line
		// taller than the single-line states above.
		drawn = used + 1
	}
	for ; drawn < padTo+1; drawn++ {
		b.WriteByte('\n')
	}
	if m.agentWT.notice != "" {
		b.WriteString("\n" + dialogSubtle.Render(truncateToWidth(sanitizeRemoteText(m.agentWT.notice), inner)))
	}
	b.WriteString("\n\n")
	b.WriteString(dialogSubtle.Render(m.filterFooter(scopeAgentWT,
		"⏎ clean up  f forget  g gone  r refresh  /  Esc close", inner)))
	return b.String()
}

// agentWTRow draws one entry: the cursor mark, the name, who it appeared
// under, its age, and its state.
func (m Model) agentWTRow(e ipc.AgentWorktreeInfo, selected bool, inner int) string {
	mark := "  "
	if selected {
		mark = "> "
	}
	who := sanitizeRemoteText(e.PaneName)
	if who == "" {
		who = "a pane"
	}
	if !e.PaneLive {
		who += " (closed)"
	}
	kind := "worktree"
	if e.Kind == "branch" {
		kind = "branch"
	}
	text := fmt.Sprintf("%s %s · while %s ran", kind, sanitizeRemoteText(agentWTLabel(e)), who)
	if e.Source != "" {
		text += " (" + sanitizeRemoteText(e.Source) + ")"
	}
	if age := agentWTAge(e.FirstSeen); age != "" {
		text += " · " + age
	}
	switch {
	case e.Gone:
		text += " · gone"
	case e.InUseBy != "":
		text += " · in use"
	}
	style := dialogNormal
	if selected {
		style = dialogSelected
	}
	if e.Gone {
		style = dialogSubtle
	}
	return mark + style.Render(truncateToWidth(text, inner-len(mark)))
}

// agentWTAge is a short age: 5m, 3h, 2d.
func agentWTAge(firstSeenMs int64) string {
	if firstSeenMs <= 0 {
		return ""
	}
	d := time.Since(time.UnixMilli(firstSeenMs))
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", max(1, int(d.Minutes())))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// agentWTEntryUncertain reports that the entry the view acts on is in a
// repository whose record may miss items.
func (m Model) agentWTEntryUncertain() bool {
	for _, r := range m.agentWT.uncertain {
		if r == m.agentWT.entry.Repo {
			return true
		}
	}
	return false
}

// agentWTUncertainOpen reports that the open confirm is about such an
// entry: its accept then takes `y` only and carries AcceptUncertain.
func (m Model) agentWTUncertainOpen() bool {
	return m.confirmKind == confirmKindAgentWT && m.agentWTEntryUncertain()
}
