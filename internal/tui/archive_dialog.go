package tui

import (
	"fmt"
	"log"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/plugin"
)

// Session archive, client side: "Archive pane…" closes an agent pane and keeps
// its session, and "Archived sessions…" lists what is kept, opens one again,
// or deletes it. The daemon does all the work and re-checks everything.

// confirmKindArchivePane is the confirm kind for archiving a pane.
const confirmKindArchivePane = "archive-pane"

// archiveFolderMax bounds the typed folder, in runes.
const archiveFolderMax = 1024

// archiveListTimeout bounds the list request. archiveActTimeout is longer: an
// archive waits for the agent to stop and copies its files.
var (
	archiveListTimeout = 6 * time.Second
	archiveActTimeout  = 60 * time.Second
)

const errArchiveNoAnswer = "the daemon did not answer — is it running, and new enough?"

// archiveView is the list's state. Zero value = closed (m.dialog decides).
type archiveView struct {
	dest, projectID string
	sessions        []ipc.ArchivedSession
	truncated       bool
	unreadable      int
	loading         bool
	err             string
	notice          string
	gen             string // the list request in flight
	actGen          string // the restore or delete in flight, "" when none
	cursor          int
	deleting        string // id that a `y` deletes
	folderFor       string // id the typed folder (dialogInput) is for
}

type archiveListMsg struct {
	resp ipc.ArchiveListRespPayload
	gen  string
}

type archiveRestoreMsg struct {
	resp ipc.ArchiveRestoreRespPayload
	gen  string
}

type archiveDeleteMsg struct {
	resp ipc.ArchiveDeleteRespPayload
	gen  string
}

type archivePaneMsg struct {
	resp ipc.ArchivePaneRespPayload
	gen  string
}

// archiveRefusedMsg is a daemon's error reply to one of the four requests.
type archiveRefusedMsg struct{ typ, gen, text string }

// archiveTimeoutMsg is a local timer: it must not re-arm the listen loop.
type archiveTimeoutMsg struct{ typ, gen string }

// isArchiveReq reports whether typ is one of this file's requests.
func isArchiveReq(typ string) bool {
	switch typ {
	case ipc.MsgArchivePaneReq, ipc.MsgArchiveListReq, ipc.MsgArchiveRestoreReq, ipc.MsgArchiveDeleteReq:
		return true
	}
	return false
}

// decodeArchiveMsg turns a daemon response into its message, or nil when it
// cannot be read.
func decodeArchiveMsg(msg *ipc.Message) tea.Msg {
	var out tea.Msg
	var err error
	switch msg.Type {
	case ipc.MsgArchiveListResp:
		m := archiveListMsg{gen: msg.ID}
		err = msg.DecodePayload(&m.resp)
		out = m
	case ipc.MsgArchiveRestoreResp:
		m := archiveRestoreMsg{gen: msg.ID}
		err = msg.DecodePayload(&m.resp)
		out = m
	case ipc.MsgArchiveDeleteResp:
		m := archiveDeleteMsg{gen: msg.ID}
		err = msg.DecodePayload(&m.resp)
		out = m
	case ipc.MsgArchivePaneResp:
		m := archivePaneMsg{gen: msg.ID}
		err = msg.DecodePayload(&m.resp)
		out = m
	}
	if err != nil {
		log.Printf("archive: decode %s: %v", msg.Type, err)
		return nil
	}
	return out
}

// sendArchive sends one id-bearing request with its timeout. Destination and
// client are read here, on the Update goroutine (sendAgentWT's rule).
func (m *Model) sendArchive(dest, typ string, payload any, gen string, timeout time.Duration) tea.Cmd {
	client := m.client
	send := func() tea.Msg {
		msg, err := ipc.NewMessage(typ, payload)
		if err != nil {
			log.Printf("archive: encode %s: %v", typ, err)
			return nil
		}
		msg.ID = gen
		if client == nil {
			return nil
		}
		stampDest(msg, dest)
		if err := client.Send(msg); err != nil {
			log.Printf("archive: send %s: %v", typ, err)
		}
		return nil
	}
	return tea.Batch(send, tea.Tick(timeout, func(time.Time) tea.Msg { return archiveTimeoutMsg{typ: typ, gen: gen} }))
}

// paneArchivable reports whether the pane's kind can be archived: Claude Code
// or Codex on the host. The daemon decides for real.
func (m Model) paneArchivable(pane *PaneModel) bool {
	if pane == nil || pane.SandboxKind != "" {
		return false
	}
	if pane.Type == plugin.ClaudeCodePluginName || pane.Type == plugin.CodexPluginName {
		return true
	}
	return m.pluginRegistry != nil && m.pluginRegistry.Get(pane.Type).UsesClaudeSessions()
}

// openArchivePaneConfirm asks before the active pane is archived.
func (m Model) openArchivePaneConfirm() (tea.Model, tea.Cmd) {
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	tab := m.activeTabModel()
	if tab == nil {
		return m, nil
	}
	pane := tab.ActivePaneModel()
	if !m.paneArchivable(pane) {
		m.setErrorFlash("only Claude Code and Codex panes can be archived")
		return m, m.flashCmd()
	}
	m.dialog = dialogConfirm
	m.confirmKind = confirmKindArchivePane
	m.confirmID = pane.ID
	m.confirmName = paneDisplayName(pane)
	m.resetConfirmWorktrees()
	return m, tea.ClearScreen
}

// sendArchivePane sends the confirmed archive.
func (m Model) sendArchivePane(paneID string) (tea.Model, tea.Cmd) {
	m.dialog = dialogNone
	gen := m.nextReqGen()
	m.archivePaneGen = gen
	cmd := m.sendArchive(m.destOfPane(paneID), ipc.MsgArchivePaneReq,
		ipc.ArchivePaneReqPayload{PaneID: paneID}, gen, archiveActTimeout)
	m.setFlash("Archiving the pane…")
	return m, tea.Batch(tea.ClearScreen, cmd, m.flashCmd())
}

// renderArchivePaneConfirm is the confirm's text.
func (m Model) renderArchivePaneConfirm(b *strings.Builder) {
	b.WriteString("  " + dialogNormal.Render(fmt.Sprintf("Archive pane %q?",
		truncateToWidth(sanitizeRemoteText(m.confirmName), confirmDetailCap))))
	b.WriteString("\n\n")
	b.WriteString("  " + dialogSubtle.Render("The agent stops and the pane closes."))
	b.WriteString("\n")
	b.WriteString("  " + dialogSubtle.Render("Quil keeps the session; open it from Archived sessions."))
	b.WriteString("\n")
	b.WriteString("  " + dialogSubtle.Render("Your folder and code stay as they are."))
	if pane, _, _ := m.findPaneAndTab(m.confirmID); pane != nil && pane.GitUpstream && pane.GitAhead > 0 {
		b.WriteString("\n")
		b.WriteString("  " + dialogWarn.Render(fmt.Sprintf("⚠ Commits not pushed: %d. The archive has no code.", pane.GitAhead)))
	}
}

// openArchive opens the list on the active project's daemon.
func (m Model) openArchive() (tea.Model, tea.Cmd) {
	if m.destRefusal(m.rightsDest()) != "" {
		cmd := m.refuseDest(m.rightsDest())
		return m, cmd
	}
	m.archive = archiveView{dest: m.rightsDest()}
	if p := m.cur(); p != nil && p.Dest == m.archive.dest {
		m.archive.projectID = p.ID
	}
	m.dialog = dialogArchive
	m.dialogEdit, m.dialogInput = false, ""
	return m, tea.Batch(tea.ClearScreen, m.requestArchiveList())
}

func (m *Model) requestArchiveList() tea.Cmd {
	gen := m.nextReqGen()
	m.archive.gen, m.archive.loading, m.archive.err = gen, true, ""
	return m.sendArchive(m.archive.dest, ipc.MsgArchiveListReq, struct{}{}, gen, archiveListTimeout)
}

// restoreArchived asks the daemon to open one session, in folder when set.
func (m *Model) restoreArchived(id, folder string) tea.Cmd {
	gen := m.nextReqGen()
	m.archive.actGen, m.archive.notice = gen, "Opening the session…"
	return m.sendArchive(m.archive.dest, ipc.MsgArchiveRestoreReq,
		ipc.ArchiveRestoreReqPayload{ID: id, ProjectID: m.archive.projectID, CWD: folder}, gen, archiveActTimeout)
}

func (m *Model) applyArchiveList(msg archiveListMsg) {
	if msg.gen != m.archive.gen {
		return
	}
	keep := m.archiveCursorID()
	m.archive.loading = false
	m.archive.err = msg.resp.Error
	m.archive.sessions = msg.resp.Sessions
	m.archive.truncated, m.archive.unreadable = msg.resp.Truncated, msg.resp.Unreadable
	m.archiveSeek(keep)
}

func (m *Model) applyArchiveRestore(msg archiveRestoreMsg) tea.Cmd {
	if msg.gen != m.archive.actGen {
		return nil
	}
	m.archive.actGen = ""
	if msg.resp.Error == "" {
		if m.dialog != dialogArchive {
			return nil
		}
		// The daemon made the new tab active; its broadcast shows it.
		m.closeArchive()
		return tea.ClearScreen
	}
	m.archive.notice = "Not opened: " + msg.resp.Error
	if msg.resp.FolderMissing && m.dialog == dialogArchive {
		m.archive.folderFor = msg.resp.ID
		m.dialogEdit, m.dialogInput = true, ""
		for _, s := range m.archive.sessions {
			if s.ID == msg.resp.ID {
				m.dialogInput = sanitizeDialogInput(s.CWD)
			}
		}
	}
	return nil
}

func (m *Model) applyArchiveDelete(msg archiveDeleteMsg) tea.Cmd {
	if msg.gen != m.archive.actGen {
		return nil
	}
	m.archive.actGen = ""
	if msg.resp.Error != "" {
		m.archive.notice = "Not deleted: " + msg.resp.Error
		return nil
	}
	m.archive.notice = "Deleted."
	return m.requestArchiveList()
}

func (m *Model) applyArchivePane(msg archivePaneMsg) tea.Cmd {
	if msg.gen != m.archivePaneGen {
		return nil
	}
	m.archivePaneGen = ""
	switch {
	case msg.resp.Error != "":
		m.setErrorFlash("Not archived: " + sanitizeRemoteText(msg.resp.Error))
	case msg.resp.Notice != "":
		m.setFlash(sanitizeRemoteText(msg.resp.Notice))
	default:
		m.setFlash("Pane archived")
	}
	return m.flashCmd()
}

// applyArchiveFailure settles the request gen names with text: an error reply,
// or no reply in time.
func (m *Model) applyArchiveFailure(typ, gen, text string) tea.Cmd {
	switch typ {
	case ipc.MsgArchiveListReq:
		if gen == m.archive.gen && m.archive.loading {
			m.archive.loading, m.archive.err = false, text
		}
	case ipc.MsgArchivePaneReq:
		if gen == m.archivePaneGen {
			m.archivePaneGen = ""
			m.setErrorFlash("Archive: " + sanitizeRemoteText(text))
			return m.flashCmd()
		}
	default:
		if gen == m.archive.actGen {
			m.archive.actGen, m.archive.notice = "", text
		}
	}
	return nil
}

func (m *Model) closeArchive() {
	m.dialog = dialogNone
	m.dialogEdit, m.dialogInput = false, ""
	m.archive = archiveView{}
}

// visibleArchive is the list the cursor walks: newest first, narrowed by the
// list filter without changing the order.
func (m Model) visibleArchive() []ipc.ArchivedSession {
	q := m.filterQueryFor(scopeArchive)
	if q == "" {
		return m.archive.sessions
	}
	var out []ipc.ArchivedSession
	for _, s := range m.archive.sessions {
		if filterRank(q, strings.Join([]string{s.Title, s.Name, s.LastPrompt, s.Agent, s.CWD, s.Branch}, " ")) > 0 {
			out = append(out, s)
		}
	}
	return out
}

func (m Model) archiveCursorID() string {
	if rows := m.visibleArchive(); m.archive.cursor >= 0 && m.archive.cursor < len(rows) {
		return rows[m.archive.cursor].ID
	}
	return ""
}

// archiveSeek puts the cursor on id, or clamps it when id is not shown.
func (m *Model) archiveSeek(id string) {
	rows := m.visibleArchive()
	m.archive.cursor = max(0, min(m.archive.cursor, len(rows)-1))
	for i, s := range rows {
		if id != "" && s.ID == id {
			m.archive.cursor = i
			return
		}
	}
}

func (m *Model) snapArchiveCursor(changed bool) {
	if changed {
		m.archive.cursor = 0
	}
	m.archiveSeek("")
}

func (m Model) handleArchiveKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.dialogEdit {
		return m.handleArchiveFolderKey(msg)
	}
	// An armed delete takes the next key: y deletes, anything else keeps it.
	if id := m.archive.deleting; id != "" {
		m.archive.deleting, m.archive.notice = "", ""
		if msg.String() != "y" {
			return m, nil
		}
		gen := m.nextReqGen()
		m.archive.actGen, m.archive.notice = gen, "Deleting…"
		cmd := m.sendArchive(m.archive.dest, ipc.MsgArchiveDeleteReq,
			ipc.ArchiveDeleteReqPayload{ID: id}, gen, archiveActTimeout)
		return m, cmd
	}
	// The filter gets the key first, also while the list reloads: a typed
	// letter must never reach the keys below (handleAgentWTKey's rule).
	if m.listFilter.typing || (!m.archive.loading && m.archive.err == "") {
		keep := m.archiveCursorID()
		if m.filterKey(msg, func(mm *Model, changed bool) {
			if changed {
				mm.snapArchiveCursor(true)
				return
			}
			mm.archiveSeek(keep)
		}) {
			return m, nil
		}
	}
	rows := m.visibleArchive()
	last := max(0, len(rows)-1)
	switch msg.String() {
	case "esc":
		m.closeArchive()
		return m, tea.ClearScreen
	case "up", "k":
		m.archive.cursor = max(0, m.archive.cursor-1)
	case "down", "j":
		m.archive.cursor = min(last, m.archive.cursor+1)
	case "pgup":
		m.archive.cursor = max(0, m.archive.cursor-listPageRows)
	case "pgdown":
		m.archive.cursor = min(last, m.archive.cursor+listPageRows)
	case "home":
		m.archive.cursor = 0
	case "end":
		m.archive.cursor = last
	case "r":
		cmd := m.requestArchiveList()
		return m, cmd
	case "enter", "d":
		if m.archive.actGen != "" || m.archive.cursor >= len(rows) {
			return m, nil
		}
		id := rows[m.archive.cursor].ID
		m.listFilter.reset()
		m.archiveSeek(id)
		if msg.String() == "d" {
			m.archive.deleting = id
			m.archive.notice = "Delete this session for good? y delete, any other key keeps it."
			return m, nil
		}
		cmd := m.restoreArchived(id, "")
		return m, cmd
	}
	return m, nil
}

// handleArchiveFolderKey edits the folder a session is opened in when its own
// is gone. A paste lands in dialogInput through the generic dialogEdit arm.
func (m Model) handleArchiveFolderKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.dialogEdit, m.dialogInput = false, ""
		m.archive.folderFor, m.archive.notice = "", ""
	case "enter":
		folder := strings.TrimSpace(m.dialogInput)
		if folder == "" {
			return m, nil
		}
		id := m.archive.folderFor
		m.dialogEdit, m.dialogInput = false, ""
		m.archive.folderFor = ""
		cmd := m.restoreArchived(id, folder)
		return m, cmd
	case "backspace":
		if r := []rune(m.dialogInput); len(r) > 0 {
			m.dialogInput = string(r[:len(r)-1])
		}
	default:
		if t := msg.Text; t != "" && isPrintableText(t) &&
			len([]rune(m.dialogInput))+len([]rune(t)) <= archiveFolderMax {
			m.dialogInput += t
		}
	}
	return m, nil
}

func (m Model) renderArchiveDialog() string {
	inner := dialogInnerWidth(m.width, dialogWidth)
	var b strings.Builder
	b.WriteString(dialogTitle.Render("Archived sessions"))
	b.WriteString("\n\n")

	rows := m.visibleArchive()
	// The terminal minus the box chrome and the fixed lines: title, blank,
	// two detail lines, notice, footer and the blanks between them.
	visible := 15
	if m.height > 0 {
		visible = max(1, min(visible, m.height-dialogVChrome-9))
	}
	padTo := 1
	if m.filterQueryFor(scopeArchive) != "" {
		padTo = max(1, min(visible, len(m.archive.sessions)))
	}
	drawn := 1
	switch {
	case m.archive.loading:
		b.WriteString("  " + dialogSubtle.Render("Loading…") + "\n")
	case m.archive.err != "":
		b.WriteString("  " + dialogWarn.Render(truncateToWidth("⚠ "+sanitizeRemoteText(m.archive.err), inner-2)) + "\n")
	case len(rows) == 0 && m.filterQueryFor(scopeArchive) != "":
		b.WriteString("  " + dialogSubtle.Render(filterNotFound(m.listFilter.query, inner-2)) + "\n")
	case len(rows) == 0:
		b.WriteString("  " + dialogSubtle.Render("No archived sessions.") + "\n")
	default:
		start, end := historyWindow(len(rows), m.archive.cursor, 0, visible)
		for i := start; i < end; i++ {
			b.WriteString(archiveRow(rows[i], i == m.archive.cursor, inner) + "\n")
		}
		drawn = end - start
	}
	for ; drawn < padTo; drawn++ {
		b.WriteByte('\n')
	}

	b.WriteByte('\n')
	if m.archive.cursor < len(rows) && !m.archive.loading && m.archive.err == "" {
		s := rows[m.archive.cursor]
		b.WriteString(dialogSubtle.Render(truncateToWidth(elideMiddle(sanitizeRemoteText(s.CWD), inner), inner)) + "\n")
		if s.LastPrompt != "" {
			b.WriteString(dialogSubtle.Render(truncateToWidth("Last: "+sanitizeRemoteText(s.LastPrompt), inner)) + "\n")
		}
	}
	switch {
	case m.archive.notice != "":
		b.WriteString(dialogWarn.Render(truncateToWidth(sanitizeRemoteText(m.archive.notice), inner)) + "\n")
	case m.archive.unreadable > 0:
		b.WriteString(dialogWarn.Render(truncateToWidth(
			fmt.Sprintf("⚠ Entries that cannot be read: %d", m.archive.unreadable), inner)) + "\n")
	case m.archive.truncated:
		b.WriteString(dialogSubtle.Render(truncateToWidth("Only the newest sessions are shown.", inner)) + "\n")
	}
	b.WriteByte('\n')
	if m.dialogEdit {
		// The END of a long path is what the user is typing.
		in := []rune(m.dialogInput)
		for len(in) > 0 && lipgloss.Width("Folder: ")+lipgloss.Width(string(in))+1 > inner {
			in = in[1:]
		}
		b.WriteString("Folder: " + dialogSelected.Render(string(in)+"█") + "\n")
		b.WriteString(dialogSubtle.Render(truncateToWidth("⏎ open here  Esc cancel", inner)))
		return b.String()
	}
	b.WriteString(dialogSubtle.Render(m.filterFooter(scopeArchive,
		"⏎ open  d delete  r refresh  / filter  Esc close", inner)))
	return b.String()
}

// archiveRow draws one session: title, agent, folder name, branch, age.
func archiveRow(s ipc.ArchivedSession, selected bool, inner int) string {
	title := s.Name
	if title == "" {
		title = s.Title
	}
	if title == "" {
		title = s.ID
	}
	tail := []string{s.Agent}
	if dir := lastPathPart(s.CWD); dir != "" {
		tail = append(tail, dir)
	}
	if s.Branch != "" {
		tail = append(tail, s.Branch)
	}
	if age := agentWTAge(s.ArchivedMs); age != "" {
		tail = append(tail, age)
	}
	mark, style := "  ", dialogNormal
	if selected {
		mark, style = "> ", dialogSelected
	}
	// The title gives way first, so where and when stay readable.
	rest := " · " + sanitizeRemoteText(strings.Join(tail, " · "))
	room := max(inner-2-lipgloss.Width(rest), (inner-2)/2)
	return mark + style.Render(truncateToWidth(truncateToWidth(sanitizeRemoteText(title), room)+rest, inner-2))
}

// lastPathPart is the last element of a path from ANY machine, so it splits
// on both separators.
func lastPathPart(p string) string {
	p = strings.TrimRight(p, `/\`)
	return p[strings.LastIndexAny(p, `/\`)+1:]
}
