package tui

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/memreport"
	"github.com/artyomsv/quil/internal/proctree"
)

// The Processes dialog replaces the old Memory dialog. It answers two questions
// on one surface: what is running under each pane and eating this machine, and
// what quil processes are alive right now.
//
// Everything it shows about processes is produced DAEMON-side. The previous
// attempt at this feature scanned the client's own process table and inferred
// identity from image paths, which was guesswork on the wrong machine — in
// remote mode the panes' children run on the daemon's host, not here.

// processesDialogWidth is the dialog box width. Wider than the memory dialog it
// replaces because the rows carry a CPU column and a PID.
const processesDialogWidth = 92

// resourceTickInterval is how often the TUI polls the daemon for the resource
// report. Matches the daemon's own collector cadence.
const resourceTickInterval = 5 * time.Second

// resourceRequestTimeout bounds one in-flight report request.
//
// The single-flight below suppresses a second request while one is out, and
// WITHOUT this bound one lost response would freeze refresh permanently — and
// with it the daemon's collector, whose gate is renewed by these very requests.
// The dialog would sit showing stale numbers with no way back short of closing
// it. Matches the 8 s the daemon-backed browse and discover dialogs use.
const resourceRequestTimeout = 8 * time.Second

// procMinRows and procChromeRows bound the scrolling row window.
//
// renderDialog places the box with lipgloss.Place, which does NOT clip — a box
// taller than the terminal is drawn past the edge, and what falls off this
// dialog is the footer telling the user which keys work. Without a window the
// row count is unbounded: a workspace of 33 tabs produces ~42 rows before
// anything is expanded, and one expanded pane running a build adds hundreds.
// The cursor would then walk into rows that are never painted.
//
// procMinRows is 1 for the reason historyMinRows is: any floor above the height
// actually available manufactures the overflow it looks like it prevents.
const (
	procMinRows = 1
	// procChromeRows is every row the modal spends outside the list: border (2),
	// Padding(1,2) top and bottom (2), the title, the blank row above the
	// footer, the footer, the platform footnote, and one spare so the centered
	// box never sits flush against the terminal edge.
	procChromeRows = 9
)

// procStaleAfter is how old a tree snapshot may be before the dialog says so.
//
// The daemon's collector skips a tick if the previous one is still running, so
// a wedged enumeration leaves the snapshot silently frozen. Presenting old
// numbers as current is the kind of confidently-wrong answer this whole feature
// exists to remove, so past this age the header says the data is stale.
const procStaleAfter = 30 * time.Second

// procRowKind distinguishes the row types in the flattened view.
type procRowKind int

// procStaleFlag marks a quil process running a binary that differs from the
// daemon's.
//
// U+25B3 WHITE UP-POINTING TRIANGLE, and the choice is constrained rather than
// aesthetic. This string is rendered inside a FIXED-WIDTH column, so it is bound
// by the rule sidebar.go states for its own glyph vocabulary: the codepoint must
// have NO emoji presentation available. An emoji-capable one is subject to font
// fallback — the terminal picks a colour emoji face, draws it about two cells
// and advances one, overpainting whatever follows; where it advances two
// instead, the row is painted one cell wider than every width helper here
// believes and the columns after it drift.
//
// This column originally used U+26A0 WARNING SIGN, which is the exact glyph
// sidebar.go names as "the single emoji-capable glyph in this set, and the only
// one that misbehaved" — observed here as the space between the marker and the
// word disappearing. Forcing text presentation with U+FE0E is not the fix
// either; that was tried and rejected there, because it depends on the terminal
// honouring a variation selector.
//
// Deliberately the OUTLINE triangle: the filled U+25B2 is the sidebar's
// "blocked, needs you" glyph, and a stale binary is not that.
const procStaleFlag = "△ stale"

const (
	procRowSectionQuil procRowKind = iota
	procRowQuil
	procRowQuilTotal
	procRowUnidentified
	procRowSectionWorkspace
	procRowTotal
	procRowTab
	procRowPane
	procRowProc
	procRowTUILocal
)

// procRow is one visible line.
type procRow struct {
	kind   procRowKind
	tabID  string
	paneID string
	label  string
	// pid, start and depth are only meaningful for procRowProc, and start is
	// what the kill request echoes back so the daemon can confirm the target is
	// still the same process.
	pid     int
	startMS int64
	depth   int
	rss     uint64
	cpu     float64
	// cpuPartial marks an AGGREGATE summed over a set where at least one
	// process had no answer. The sum is then an understatement, and rendering
	// it bare would claim a completeness it does not have.
	cpuPartial bool
	// inContainer marks a pane whose process runs in a container, so its
	// columns render as unknown rather than reporting the docker CLIs own
	// footprint under the pane name.
	inContainer bool
	// version, uptime and exeName are the quil-section columns. Without them
	// the section shows a role and a PID, which answers neither question it
	// exists for — "is this binary current" and "how long has it been up".
	version string
	uptime  time.Duration
	exeName string
	// statAge is how long ago this process last reported its own cpu and rss.
	// Zero means it has never reported — which is NOT "reported just now", so
	// freshness is decided by the cpu/rss values, never by this alone.
	statAge time.Duration
	// expandable and expanded drive the ▸/▾ indicator. Nothing else tells the
	// user a row can be opened; the memory dialog this replaces had them.
	expandable bool
	expanded   bool
	// killable marks a row the kill key may act on: strictly below a pane's
	// own direct child.
	killable bool
	// flag is a trailing marker (stale binary, not killable).
	flag string
}

// processesState is the dialog's own state.
type processesState struct {
	resp    *ipc.ResourceReportRespPayload
	loading bool
	cursor  int
	// expandedTabs and expandedPanes drive the tree. Kept across refreshes so a
	// 5 s poll does not collapse what the user just opened.
	expandedTabs  map[string]bool
	expandedPanes map[string]bool
	// scroll is the index of the first rendered row. Without it the dialog
	// draws every row and overflows the terminal on any real workspace.
	scroll int
	// paneCPU is each pane's whole-subtree CPU, computed ONCE when a report
	// arrives rather than on every render.
	//
	// That timing is the entire design. The rows this feeds are re-derived on
	// every keystroke while the dialog is open, so walking every pane's process
	// tree there would make render cost scale with the workspace instead of the
	// viewport — which is why the tab and total rows previously reported
	// unknown rather than a sum. Doing the walk once per 5 s response removes
	// the objection without removing the number.
	paneCPU map[string]cpuAggregate
	// inFlight and sentAt implement the single-flight and its timeout.
	inFlight bool
	sentAt   time.Time
	// notice carries the daemon's refusal reason after a kill that did not
	// happen. A refusal is a normal outcome, so it renders as a line rather
	// than an error dialog.
	notice string
}

// resourceTickCmd schedules the next resourceTickMsg.
func resourceTickCmd() tea.Cmd {
	return tea.Tick(resourceTickInterval, func(time.Time) tea.Msg {
		return resourceTickMsg{}
	})
}

// openProcessesDialog transitions into the dialog and asks for a fresh report.
func (m Model) openProcessesDialog() Model {
	m.dialog = dialogProcesses
	m.proc.loading = true
	m.proc.cursor = 0
	m.proc.notice = ""
	if m.proc.expandedTabs == nil {
		m.proc.expandedTabs = map[string]bool{}
	}
	if m.proc.expandedPanes == nil {
		m.proc.expandedPanes = map[string]bool{}
	}
	return m
}

// refreshResources issues MsgResourceReportReq.
//
// withTrees is both what puts process trees in the response and what keeps the
// daemon's process collector running — it is gated on requests carrying this
// flag, so the dialog's own polling is what renews it. A status-bar poll must
// therefore never set it, or the collector would run for the life of the
// session with nobody looking.
func (m Model) refreshResources(withTrees bool) tea.Cmd {
	return func() tea.Msg {
		if m.client == nil {
			return nil
		}
		msg, err := ipc.NewMessage(ipc.MsgResourceReportReq, ipc.ResourceReportReqPayload{
			WithTrees: withTrees,
		})
		if err != nil {
			log.Printf("refreshResources: marshal: %v", err)
			return nil
		}
		msg.ID = fmt.Sprintf("res-%d", time.Now().UnixNano())
		if err := m.client.Send(msg); err != nil {
			log.Printf("refreshResources: send: %v", err)
		}
		return nil
	}
}

// requestTrees issues a tree request under single-flight, or returns nil.
//
// Suppression is bounded by resourceRequestTimeout: a response that never
// arrives releases the slot on the next tick rather than wedging the dialog and
// starving the daemon's collector gate.
func (m Model) requestTrees(now time.Time) (Model, tea.Cmd) {
	if m.proc.inFlight && now.Sub(m.proc.sentAt) < resourceRequestTimeout {
		return m, nil
	}
	m.proc.inFlight = true
	m.proc.sentAt = now
	return m, m.refreshResources(true)
}

// applyResourceReport stores a fresh report.
//
// The status-bar total is updated unconditionally, because it is fed by the
// same message whether or not the dialog is open. Everything touching the
// dialog's own state is GUARDED on the dialog being open: a response arriving
// after the user pressed Esc must not move another dialog's cursor. The memory
// dialog this replaces already guarded the same way, and the removed process
// dialog did not — which is how a late scan moved the About cursor.
func (m Model) applyResourceReport(resp ipc.ResourceReportRespPayload) Model {
	stored := resp
	m.lastResourceResp = &stored

	if m.dialog == dialogProcesses {
		// A TREELESS response must not replace a tree-bearing one, and must not
		// clear the single-flight it does not answer.
		//
		// The status bar and the dialog share this message; a status-bar poll
		// (WithTrees false) can still be in flight when the dialog opens. Its
		// response carries no Quil section and no trees, so adopting it blanks
		// the whole quil list and turns every CPU cell into an em dash for a
		// round trip — a flicker locally, a visible wipe over ssh — while
		// clearing inFlight for a request that was never the dialog's.
		if !stored.WithTrees && m.proc.resp != nil {
			return m
		}
		// The row under the cursor, by identity, before the rows are rebuilt:
		// a report can add or drop rows above it, and a cursor kept by index
		// then names a different process — under a filter, where every row is
		// a process someone searched for, that is the one K would stop.
		key := m.procCursorKey()
		m.proc.resp = &stored
		m.proc.loading = false
		m.proc.inFlight = false
		// Walk the process trees HERE, once per response, rather than in
		// procRows — which runs on every render.
		m.proc.paneCPU = computePaneCPU(stored.Panes)
		m.procSeekKey(key)
	}
	return m
}

// procRows flattens the report into visible rows.
//
// With a list filter set (listfilter.go) the rows are the quil, tab, pane and
// process rows whose name matches — searched across the WHOLE tree, expanded
// or not, since the process someone is looking for is usually under a pane
// they have not opened. Section headers and totals are dropped, and prefix
// matches come first. The cursor indexes whatever this returns, so a filter
// change moves it; the callers re-find their row by identity (procRowKey).
func (m Model) procRows() []procRow {
	q := m.filterQueryFor(scopeProcesses)
	if q == "" {
		return m.procRowsWith(false)
	}
	all := m.procRowsWith(true)
	idx := filterIndices(len(all), q, func(i int) string {
		switch all[i].kind {
		case procRowQuil, procRowTab, procRowPane, procRowProc:
			return all[i].label
		}
		return ""
	})
	rows := make([]procRow, 0, len(idx))
	for _, i := range idx {
		rows = append(rows, all[i])
	}
	return rows
}

// procRowKey identifies a row across rebuilds of the row list: a report
// landing, a filter changing, a tree expanding. An index cannot — each of
// those moves every row below the change.
func procRowKey(r procRow) string {
	return fmt.Sprintf("%d|%s|%s|%d", r.kind, r.tabID, r.paneID, r.pid)
}

// procCursorKey is the identity of the row under the cursor, "" when there is
// none.
func (m Model) procCursorKey() string {
	rows := m.procRows()
	if m.proc.cursor < 0 || m.proc.cursor >= len(rows) {
		return ""
	}
	return procRowKey(rows[m.proc.cursor])
}

// procSeekKey puts the cursor on the row identified by key, or clamps it into
// the list when that row is gone, and re-derives the scroll.
func (m *Model) procSeekKey(key string) {
	rows := m.procRows()
	if key != "" {
		for i := range rows {
			if procRowKey(rows[i]) == key {
				m.proc.cursor = i
				break
			}
		}
	}
	if m.proc.cursor > len(rows)-1 {
		m.proc.cursor = len(rows) - 1
	}
	if m.proc.cursor < 0 {
		m.proc.cursor = 0
	}
	m.proc.scroll, _ = procWindow(len(rows), m.proc.cursor, m.proc.scroll, m.procVisibleRows())
}

// snapProcCursor is the filter's "rows changed" step with no row to return
// to: the best match is the first row.
func (m *Model) snapProcCursor(changed bool) {
	if changed {
		m.proc.cursor, m.proc.scroll = 0, 0
	}
	m.procSeekKey("")
}

// revealProcRow drops the filter and opens the tree far enough to show row,
// leaving the cursor on it. A row found by searching is usually inside a tab
// or a pane the user never expanded; acting on it and then showing a list it
// is not in would lose the thing they just found.
func (m Model) revealProcRow(row procRow) Model {
	m = m.ensureExpandMaps()
	switch row.kind {
	case procRowPane:
		m.proc.expandedTabs[row.tabID] = true
	case procRowProc:
		m.proc.expandedTabs[row.tabID] = true
		m.proc.expandedPanes[row.paneID] = true
	}
	m.listFilter.reset()
	m.procSeekKey(procRowKey(row))
	return m
}

// procRowsWith builds the rows. expandAll opens every tab and pane without
// touching the user's own expand state, for the filter's whole-tree search.
func (m Model) procRowsWith(expandAll bool) []procRow {
	var rows []procRow
	if m.proc.resp == nil {
		return rows
	}
	resp := m.proc.resp

	// --- quil's own processes ---
	rows = append(rows, procRow{kind: procRowSectionQuil, label: "QUIL"})
	quil := append([]ipc.QuilProcInfo(nil), resp.Quil...)
	sort.SliceStable(quil, func(i, j int) bool {
		return procRoleRank(quil[i].Role) < procRoleRank(quil[j].Role)
	})
	for _, q := range quil {
		flag := ""
		if q.Stale {
			flag = procStaleFlag
		}
		rows = append(rows, procRow{
			kind:    procRowQuil,
			label:   q.Role,
			pid:     q.PID,
			version: q.Version,
			uptime:  time.Duration(q.UptimeMS) * time.Millisecond,
			exeName: q.ExeName,
			cpu:     q.CPUPct,
			rss:     q.RSSBytes,
			statAge: time.Duration(q.StatAgeMS) * time.Millisecond,
			flag:    flag,
		})
	}
	// Quil's own total, so "what is quil itself costing me" — the question this
	// section exists to answer — does not require adding a TUI, a daemon and
	// thirty bridges by hand. It is also what keeps the WORKSPACE total below
	// unambiguous: that one covers panes, and with both sections showing
	// numbers a reader needs to see the two sums side by side to believe it.
	//
	// Rendered only when something reported. A section of em dashes totalling to
	// an em dash is noise.
	var quilAgg cpuAggregate
	var quilRSS uint64
	for _, q := range quil {
		if statIsStale(time.Duration(q.StatAgeMS) * time.Millisecond) {
			quilAgg.add(proctree.UnknownCPU)
			continue
		}
		quilAgg.add(q.CPUPct)
		quilRSS += q.RSSBytes
	}
	if quilAgg.known > 0 {
		rows = append(rows, procRow{
			kind:       procRowQuilTotal,
			label:      "Total",
			rss:        quilRSS,
			cpu:        quilAgg.pct(),
			cpuPartial: quilAgg.partial(),
		})
	}

	if resp.Unidentified > 0 {
		rows = append(rows, procRow{
			kind: procRowUnidentified,
			label: fmt.Sprintf("%d unidentified client(s) — predates this feature or failed to identify",
				resp.Unidentified),
		})
	}

	// --- the workspace ---
	rows = append(rows, procRow{kind: procRowSectionWorkspace, label: "WORKSPACE"})

	byTab := map[string][]ipc.PaneResourceInfo{}
	tabTotals := map[string]uint64{}
	tabCPU := map[string]cpuAggregate{}
	var allCPU cpuAggregate
	for _, p := range resp.Panes {
		byTab[p.TabID] = append(byTab[p.TabID], p)
		if !p.InContainer {
			// Its bytes describe the docker CLI, so adding them would put a
			// wrong number into a total that otherwise means something.
			tabTotals[p.TabID] += p.TotalBytes
		}
		// Reading precomputed per-pane totals, so this loop is O(panes) — the
		// tree walk already happened in applyResourceReport.
		agg := m.proc.paneCPU[p.PaneID]
		merged := tabCPU[p.TabID]
		merged.merge(agg)
		tabCPU[p.TabID] = merged
		allCPU.merge(agg)
	}

	// Appended after the loop above, because the grand total is what that loop
	// produces. It still renders directly under the section header.
	rows = append(rows, procRow{
		kind: procRowTotal,
		// Names what it covers. Quil's own processes are totalled in the QUIL
		// section above and are deliberately NOT in this figure, so a bare
		// "Total" sitting under a second section of numbers reads as the whole
		// dialog's total when it is the panes' alone.
		label:      "All panes",
		rss:        resp.Total + m.tuiLocalMemTotal(),
		cpu:        allCPU.pct(),
		cpuPartial: allCPU.partial(),
	})

	order, names := m.tabOrderAndNames()
	seen := map[string]bool{}
	tabIDs := make([]string, 0, len(byTab))
	for _, id := range order {
		if _, ok := byTab[id]; ok {
			tabIDs = append(tabIDs, id)
			seen[id] = true
		}
	}
	for id := range byTab {
		if !seen[id] {
			tabIDs = append(tabIDs, id)
		}
	}
	sort.SliceStable(tabIDs, func(i, j int) bool {
		return tabTotals[tabIDs[i]] > tabTotals[tabIDs[j]]
	})

	for _, tabID := range tabIDs {
		name := names[tabID]
		if name == "" {
			name = tabID
		}
		rows = append(rows, procRow{
			kind:       procRowTab,
			tabID:      tabID,
			label:      name,
			rss:        tabTotals[tabID],
			cpu:        tabCPU[tabID].pct(),
			cpuPartial: tabCPU[tabID].partial(),
			expandable: true,
			expanded:   m.proc.expandedTabs[tabID],
		})
		if !expandAll && !m.proc.expandedTabs[tabID] {
			continue
		}

		panes := byTab[tabID]
		sort.SliceStable(panes, func(i, j int) bool {
			return panes[i].TotalBytes > panes[j].TotalBytes
		})
		for _, p := range panes {
			expanded := m.proc.expandedPanes[p.PaneID]
			rows = append(rows, procRow{
				kind:   procRowPane,
				tabID:  tabID,
				paneID: p.PaneID,
				label:  m.paneRowLabel(p.PaneID),
				rss:    p.TotalBytes + m.tuiLocalMem(p.PaneID),
				// Read, not walked. The subtree total was computed when the
				// response arrived, so a collapsed pane can show its subtotal
				// without making render cost scale with the workspace — the
				// constraint that previously forced this to report unknown.
				cpu:         m.proc.paneCPU[p.PaneID].pct(),
				cpuPartial:  m.proc.paneCPU[p.PaneID].partial(),
				inContainer: p.InContainer,
				expandable:  p.Tree != nil,
				expanded:    expanded,
			})
			if (!expanded && !expandAll) || p.Tree == nil {
				continue
			}
			rows = appendProcNodeRows(rows, p.Tree, p.PaneID, tabID)
		}
	}

	if tuiLocal := m.tuiLocalMemTotal(); tuiLocal > 0 {
		rows = append(rows, procRow{
			kind:  procRowTUILocal,
			label: "TUI-local",
			rss:   tuiLocal,
			cpu:   proctree.UnknownCPU,
		})
	}
	return rows
}

// appendProcNodeRows walks one pane's tree into rows.
//
// Depth 1 is the pane's own direct child and is NOT killable — that is
// restart-pane, which already exists. Everything below it was started by the
// user inside their own pane, which is where the kill's blast radius stops.
func appendProcNodeRows(rows []procRow, n *ipc.ProcNode, paneID, tabID string) []procRow {
	if n == nil {
		return rows
	}
	killable := n.Depth >= 2
	flag := ""
	if !killable {
		flag = "not killable"
	}
	rows = append(rows, procRow{
		kind:     procRowProc,
		tabID:    tabID,
		paneID:   paneID,
		label:    n.Name,
		pid:      n.PID,
		startMS:  n.StartMS,
		depth:    clampDepth(n.Depth),
		rss:      n.RSSBytes,
		cpu:      n.CPUPct,
		killable: killable,
		flag:     flag,
	})
	for i := range n.Children {
		rows = appendProcNodeRows(rows, &n.Children[i], paneID, tabID)
	}
	return rows
}

// maxProcIndentDepth bounds how far a process row is indented.
const maxProcIndentDepth = 12

// clampDepth bounds a wire-supplied depth into a renderable range.
//
// This is not defensive tidiness. `Depth` is a plain int decoded straight off
// the socket, and the indent is `strings.Repeat("  ", depth+2)` — which PANICS
// on a negative count. A daemon answering with `"depth": -3` therefore kills the
// TUI outright the moment the user expands a pane, which is the dialog's own
// happy path; verified empirically. In remote mode that daemon is a machine the
// user may not control. A large positive value is the other half: it allocates
// a multi-megabyte indent string per row, per render.
//
// A legitimate daemon emits neither — proctree's walk starts at 1 and only
// increments — which is exactly why nothing else catches it.
func clampDepth(d int) int {
	if d < 1 {
		return 1
	}
	if d > maxProcIndentDepth {
		return maxProcIndentDepth
	}
	return d
}

// cpuAggregate is a CPU sum plus whether anything in it went unanswered.
//
// The two fields are not redundant: `known == 0` means there is no number at
// all, while `unknown > 0` alongside a positive sum means the number is real
// but an understatement. Those render differently and mean different things.
type cpuAggregate struct {
	sum     float64
	known   int
	unknown int
}

// add folds one process's reading in.
func (a *cpuAggregate) add(pct float64) {
	if pct >= 0 {
		a.sum += pct
		a.known++
		return
	}
	a.unknown++
}

// merge folds another aggregate in, for building a tab total from its panes.
func (a *cpuAggregate) merge(b cpuAggregate) {
	a.sum += b.sum
	a.known += b.known
	a.unknown += b.unknown
}

// pct returns the sum, or UnknownCPU when nothing in the set had an answer.
func (a cpuAggregate) pct() float64 {
	if a.known == 0 {
		return proctree.UnknownCPU
	}
	return a.sum
}

// partial reports whether the sum understates the set it covers.
func (a cpuAggregate) partial() bool { return a.known > 0 && a.unknown > 0 }

// aggregateTree totals one pane's whole process subtree.
func aggregateTree(n *ipc.ProcNode) cpuAggregate {
	var a cpuAggregate
	var walk func(*ipc.ProcNode)
	walk = func(x *ipc.ProcNode) {
		if x == nil {
			return
		}
		a.add(x.CPUPct)
		for i := range x.Children {
			walk(&x.Children[i])
		}
	}
	walk(n)
	return a
}

// computePaneCPU totals every pane's tree once, for the row builder to read.
func computePaneCPU(panes []ipc.PaneResourceInfo) map[string]cpuAggregate {
	out := make(map[string]cpuAggregate, len(panes))
	for _, p := range panes {
		out[p.PaneID] = aggregateTree(p.Tree)
	}
	return out
}

// procRoleRank orders the quil section: TUI, daemon, then bridges.
func procRoleRank(role string) int {
	switch role {
	case "tui":
		return 0
	case "daemon":
		return 1
	case "bridge":
		return 2
	}
	return 3
}

// paneRowLabel names a pane for the dialog.
func (m Model) paneRowLabel(paneID string) string {
	if pane := m.findPaneModel(paneID); pane != nil {
		if name := paneDisplayName(pane); name != "" {
			return name
		}
	}
	return paneID
}

// procVisibleRows is how many rows fit under this terminal height.
func (m Model) procVisibleRows() int {
	if avail := m.height - procChromeRows; avail > procMinRows {
		return avail
	}
	return procMinRows
}

// procWindow returns the half-open row range to render.
//
// Pure, and called by BOTH the cursor sync and the renderer, because render
// must not depend on Update having run — a WindowSizeMsg can change the row
// budget between them. Same shape and same reasoning as historyWindow.
func procWindow(total, cursor, scroll, visible int) (start, end int) {
	if total <= 0 || visible <= 0 {
		return 0, 0
	}
	if visible > total {
		visible = total
	}
	if cursor < 0 {
		cursor = 0
	}
	if cursor > total-1 {
		cursor = total - 1
	}
	// Keep the cursor inside the window, then pull the window back inside the
	// list. Order matters: a list that shrank under a refresh can leave a
	// stored scroll past the last valid origin, which draws blank rows under
	// the final row.
	if cursor < scroll {
		scroll = cursor
	}
	if cursor >= scroll+visible {
		scroll = cursor - visible + 1
	}
	if scroll > total-visible {
		scroll = total - visible
	}
	if scroll < 0 {
		scroll = 0
	}
	return scroll, scroll + visible
}

// syncProcScroll re-derives the scroll origin after a cursor move.
func (m Model) syncProcScroll(total int) Model {
	start, _ := procWindow(total, m.proc.cursor, m.proc.scroll, m.procVisibleRows())
	m.proc.scroll = start
	return m
}

// procTreesStale reports whether the tree snapshot is old enough to say so.
func (m Model) procTreesStale(now time.Time) bool {
	if m.proc.resp == nil || m.proc.resp.TreesAt == 0 {
		return false
	}
	return now.Sub(time.Unix(0, m.proc.resp.TreesAt)) > procStaleAfter
}

// handleProcessesDialogKey handles a key press while the dialog is open.
func (m Model) handleProcessesDialogKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The list filter gets the key first: its Esc clears the filter, and only
	// an Esc with no filter closes the dialog. The cursor indexes the filtered
	// rows here, so the row it was on is carried across by identity — a query
	// change goes to the best match, a cleared filter returns to the same row.
	if m.proc.resp != nil {
		key := m.procCursorKey()
		// The row under the cursor while a query is set. Clearing the search
		// opens the tree to it first: a row found inside a collapsed tab is
		// not in the unfiltered rows, and seeking it there would leave the
		// highlight on an unrelated row.
		var found *procRow
		if rows := m.procRows(); m.listFilter.query != "" && m.proc.cursor >= 0 && m.proc.cursor < len(rows) {
			found = &rows[m.proc.cursor]
		}
		if m.filterKey(msg, func(mm *Model, changed bool) {
			if changed {
				mm.snapProcCursor(true)
				return
			}
			if found != nil && mm.listFilter.query == "" {
				*mm = mm.revealProcRow(*found)
				return
			}
			mm.procSeekKey(key)
		}) {
			return m, nil
		}
	}
	rows := m.procRows()
	// A key that ACTS on a row found by the filter first shows that row in
	// the tree and drops the filter, so the action and what the user sees
	// afterwards are about the same row.
	filtered := m.listFilter.query != "" && m.proc.cursor >= 0 && m.proc.cursor < len(rows)

	switch msg.String() {
	case "esc":
		m.dialog = dialogNone
		return m, nil

	case "r", "R":
		m.proc.notice = ""
		return m.requestTreesNow()

	case "up", "k":
		if m.proc.cursor > 0 {
			m.proc.cursor--
		}
		return m.syncProcScroll(len(rows)), nil

	case "down", "j":
		if m.proc.cursor < len(rows)-1 {
			m.proc.cursor++
		}
		return m.syncProcScroll(len(rows)), nil

	case "pgup":
		m.proc.cursor -= m.procVisibleRows()
		if m.proc.cursor < 0 {
			m.proc.cursor = 0
		}
		return m.syncProcScroll(len(rows)), nil

	case "pgdown":
		m.proc.cursor += m.procVisibleRows()
		if m.proc.cursor > len(rows)-1 {
			m.proc.cursor = len(rows) - 1
		}
		if m.proc.cursor < 0 {
			m.proc.cursor = 0
		}
		return m.syncProcScroll(len(rows)), nil

	case "home":
		m.proc.cursor = 0
		return m.syncProcScroll(len(rows)), nil

	case "end":
		m.proc.cursor = len(rows) - 1
		if m.proc.cursor < 0 {
			m.proc.cursor = 0
		}
		return m.syncProcScroll(len(rows)), nil

	case "enter", "right", "l":
		if filtered {
			m = m.revealProcRow(rows[m.proc.cursor])
			rows = m.procRows()
		}
		m = m.toggleProcRow(rows, true)
		return m.syncProcScroll(len(m.procRows())), nil

	case "left", "h":
		if filtered {
			m = m.revealProcRow(rows[m.proc.cursor])
			rows = m.procRows()
		}
		m = m.toggleProcRow(rows, false)
		return m.syncProcScroll(len(m.procRows())), nil

	case "K":
		// Uppercase K only. Lowercase k is the vim-style cursor-up binding
		// three cases above, and binding a destructive action to a navigation
		// key is how a user kills a process while scrolling.
		//
		// A filter that matches nothing leaves no row to act on: rows is then
		// empty and confirmKillProcess refuses on its own bounds check.
		if filtered {
			// The confirm dialog takes the keyboard, which drops the filter;
			// revealing first keeps the cursor on this process for the return.
			m = m.revealProcRow(rows[m.proc.cursor])
			rows = m.procRows()
		}
		return m.confirmKillProcess(rows)
	}
	return m, nil
}

// requestTreesNow refreshes immediately, bypassing the tick.
func (m Model) requestTreesNow() (tea.Model, tea.Cmd) {
	m.proc.loading = m.proc.resp == nil
	updated, cmd := m.requestTrees(time.Now())
	return updated, cmd
}

// ensureExpandMaps makes the expand maps writable.
//
// Reading a nil map is fine; WRITING to one panics. The maps are created in
// openProcessesDialog, but two paths reach dialogProcesses without passing
// through it — the kill confirm's accept and cancel arms both return to the
// dialog directly. Neither is reachable today without having opened the dialog
// first, so this is not a live crash; it is a guarantee that does not depend on
// that reachability argument staying true. The previous version of this feature
// was full of correct-by-reachability claims, and they are what broke.
func (m Model) ensureExpandMaps() Model {
	if m.proc.expandedTabs == nil {
		m.proc.expandedTabs = map[string]bool{}
	}
	if m.proc.expandedPanes == nil {
		m.proc.expandedPanes = map[string]bool{}
	}
	return m
}

// toggleProcRow expands or collapses the row under the cursor.
func (m Model) toggleProcRow(rows []procRow, expand bool) Model {
	if m.proc.cursor < 0 || m.proc.cursor >= len(rows) {
		return m
	}
	m = m.ensureExpandMaps()
	row := rows[m.proc.cursor]
	switch row.kind {
	case procRowTab:
		m.proc.expandedTabs[row.tabID] = expand
	case procRowPane:
		m.proc.expandedPanes[row.paneID] = expand
	}
	return m
}

// confirmKillProcess routes a kill through the standard confirm dialog.
//
// The confirm carries the PID and the start time the dialog is looking at, so
// the daemon can refuse if either has changed by the time the user says yes.
func (m Model) confirmKillProcess(rows []procRow) (tea.Model, tea.Cmd) {
	if m.proc.cursor < 0 || m.proc.cursor >= len(rows) {
		return m, nil
	}
	row := rows[m.proc.cursor]
	if row.kind != procRowProc || !row.killable {
		m.proc.notice = "only processes started inside a pane can be stopped here"
		return m, nil
	}
	// Said in the dialog, where the user is: the status-bar flash is hidden
	// behind it. The confirm refuses again for the same reason.
	if !m.destCanAdmin(m.destOfPane(row.paneID)) {
		m.proc.notice = noAdminFlash
		cmd := m.refuseNoAdmin()
		return m, cmd
	}

	m.dialog = dialogConfirm
	m.confirmKind = confirmKindKillProcess
	m.confirmName = sanitizeRemoteText(row.label)
	m.confirmID = row.paneID
	m.killPID = row.pid
	m.killStartMS = row.startMS
	return m, nil
}

// killRequestPayload is what the accepted confirm will send.
//
// Pulled out of the Cmd so a test can assert the PANE, PID and START TIME that
// actually leave — the removed version of this feature had a kill path no test
// reached at all, and disabling its confirm branch left the whole suite green.
// Reading these from the confirm's own fields is what carries the identity the
// user was shown across the dialog.
func (m Model) killRequestPayload() ipc.KillProcessReqPayload {
	return ipc.KillProcessReqPayload{
		PaneID:  m.confirmID,
		PID:     m.killPID,
		StartMS: m.killStartMS,
	}
}

// sendKillProcess issues the kill request the confirm accepted.
func (m Model) sendKillProcess() tea.Cmd {
	payload := m.killRequestPayload()
	return func() tea.Msg {
		if m.client == nil {
			return nil
		}
		msg, err := ipc.NewMessage(ipc.MsgKillProcessReq, payload)
		if err != nil {
			log.Printf("kill process %d: marshal: %v", payload.PID, err)
			return nil
		}
		msg.ID = fmt.Sprintf("kill-%d", time.Now().UnixNano())
		if err := m.sendForPane(payload.PaneID, msg); err != nil {
			log.Printf("kill process %d: send: %v", payload.PID, err)
		}
		return nil
	}
}

// applyKillProcessResp surfaces the outcome as a line in the dialog.
//
// Guarded on the dialog being open for the same reason applyResourceReport is:
// a response landing after Esc would otherwise set a notice that surfaces the
// next time the dialog opens, describing something the user did earlier.
func (m Model) applyKillProcessResp(resp ipc.KillProcessRespPayload) Model {
	if m.dialog != dialogProcesses {
		return m
	}
	if resp.Refused != "" {
		m.proc.notice = resp.Refused
		return m
	}
	m.proc.notice = fmt.Sprintf("stopped %d process(es)", resp.Signalled)
	if resp.Escalated > 0 {
		m.proc.notice += fmt.Sprintf(" (%d forced)", resp.Escalated)
	}
	return m
}

// --- rendering ---

func (m Model) renderProcessesDialog() string {
	var b strings.Builder
	inner := dialogInnerWidth(m.lastWidth, processesDialogWidth)

	b.WriteString(dialogTitle.Render("Processes"))
	b.WriteByte('\n')

	if m.proc.resp == nil {
		if m.proc.loading {
			b.WriteString("Loading...\n")
		} else {
			b.WriteString(dialogSubtle.Render("No report yet.\n"))
		}
		b.WriteByte('\n')
		b.WriteString(dialogSubtle.Render("Esc close"))
		return b.String()
	}

	now := time.Now()
	if m.procTreesStale(now) {
		b.WriteString(dialogSubtle.Render(truncateToWidth(
			"process data is stale — the daemon has not completed a scan recently", inner)))
		b.WriteByte('\n')
	}

	rows := m.procRows()
	filtering := m.filterActiveFor(scopeProcesses)
	start, end := procWindow(len(rows), m.proc.cursor, m.proc.scroll, m.procVisibleRows())
	for i := start; i < end; i++ {
		b.WriteString(renderProcRow(rows[i], i == m.proc.cursor, inner))
		b.WriteByte('\n')
	}
	if len(rows) == 0 && filtering && m.listFilter.query != "" {
		b.WriteString(dialogSubtle.Render("  " + filterNotFound(m.listFilter.query, inner-2)))
		b.WriteByte('\n')
	}
	// Say what is off-screen rather than letting the list end silently — a
	// workspace with more panes than rows otherwise looks like it has fewer.
	if hidden := len(rows) - end + start; hidden > 0 && end > start {
		if above, below := start, len(rows)-end; above > 0 || below > 0 {
			b.WriteString(dialogSubtle.Render(truncateToWidth(
				fmt.Sprintf("  … %d above, %d below", above, below), inner)))
			b.WriteByte('\n')
		}
	}

	if m.proc.notice != "" {
		b.WriteByte('\n')
		b.WriteString(dialogSubtle.Render(truncateToWidth(
			sanitizeRemoteText(m.proc.notice), inner)))
		b.WriteByte('\n')
	}

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render(m.filterFooter(scopeProcesses,
		"r refresh · enter/←→ expand · / filter · K stop process · esc close", inner)))
	if m.proc.resp != nil && m.proc.resp.CPUSupported && !m.proc.resp.CPUSampled {
		b.WriteByte('\n')
		b.WriteString(dialogSubtle.Render(truncateToWidth(
			"CPU here is a kernel average, not usage over the sample window.", inner)))
	}
	return b.String()
}

// Column widths for a process row. The name column takes whatever is left, so
// every row is exactly inner cells wide.
const (
	procColMem  = 10
	procColCPU  = 8
	procColPID  = 7
	procColFlag = 14
)

// renderProcRow draws one row at exactly inner cells.
//
// Sized against dialogInnerWidth rather than a hardcoded number. The removed
// process dialog emitted 89-cell rows into an 86-cell budget, so every row
// wrapped and the dialog rendered at double height.
func renderProcRow(row procRow, selected bool, inner int) string {
	style := dialogNormal
	if selected {
		style = dialogSelected
	}

	switch row.kind {
	case procRowSectionQuil:
		// Column headers, so the values below are not unlabelled numbers.
		return dialogSubtle.Render(procQuilLine(
			"QUIL", "MEM", "CPU", "VERSION", "UPTIME", "PID", "BINARY", inner))

	case procRowSectionWorkspace:
		return dialogSubtle.Render(procLine("WORKSPACE", "MEM", "CPU", 0, "", inner))

	case procRowUnidentified:
		return dialogSubtle.Render(truncateToWidth("    "+sanitizeRemoteText(row.label), inner))

	case procRowQuilTotal:
		// Laid out on the quil grid so its MEM and CPU land under the columns
		// they total, with the trailing columns left empty — a version or a PID
		// for a sum would be meaningless.
		return style.Render(procQuilLine(
			"  "+row.label,
			formatQuilMem(row.rss, 0),
			formatCPUAggregate(row.cpu, row.cpuPartial),
			"", "", "", "",
			inner,
		))

	case procRowQuil:
		// Version, uptime and the binary name are the whole point of this
		// section: a bridge still executing quil.exe.old.3 after an in-place
		// upgrade renamed the binary aside is what it exists to surface, and a
		// role plus a PID cannot show that.
		role := "    " + sanitizeRemoteText(row.label)
		if row.flag != "" {
			role = "  " + row.flag + " " + sanitizeRemoteText(row.label)
		}
		return style.Render(procQuilLine(
			role,
			formatQuilMem(row.rss, row.statAge),
			formatQuilCPU(row.cpu, row.statAge),
			sanitizeRemoteText(row.version),
			formatUptime(row.uptime),
			strconv.Itoa(row.pid),
			sanitizeRemoteText(row.exeName),
			inner,
		))
	}

	indent := ""
	switch row.kind {
	case procRowTab:
		indent = "  "
	case procRowPane:
		indent = "    "
	case procRowProc:
		// depth 1 sits under the pane; each level below indents further.
		indent = strings.Repeat("  ", clampDepth(row.depth)+2)
	case procRowTotal, procRowTUILocal:
		indent = "  "
	}

	// The expand indicator. Nothing else tells the user a row can be opened.
	marker := ""
	if row.expandable {
		if row.expanded {
			marker = "▾ "
		} else {
			marker = "▸ "
		}
	} else if row.kind == procRowTab || row.kind == procRowPane {
		marker = "  "
	}

	name := indent + marker + sanitizeRemoteText(row.label)
	// A sandbox pane's figures describe the docker CLI, not the agent: the
	// collector walks the HOST process tree from the pane's PID, and the
	// agent lives in the Docker VM or a containerd cgroup, never beneath it.
	// An em dash is the honest answer, exactly as it is for an unsampled CPU
	// reading — a number here would be confidently wrong rather than absent.
	mem := memreport.HumanBytes(row.rss)
	cpu := formatCPUAggregate(row.cpu, row.cpuPartial)
	if row.inContainer {
		mem, cpu = "—", "—"
	}
	return style.Render(procLine(name, mem, cpu, row.pid, row.flag, inner))
}

// formatUptime renders a duration compactly: 6d 03h, 2h 14m, 12m, 45s.
func formatUptime(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %02dh", int(d.Hours())/24, int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}

// padCell pads or truncates s to exactly w CELLS.
//
// fmt's %-*s pads to a RUNE count, which is not the same thing and is wrong for
// every value on this path. A pane named 构建 is 2 runes and 4 cells; truncating
// it to a cell budget and then padding by runes overshoots, the row exceeds the
// dialog's content width, and it soft-wraps — the exact 89-cells-into-86 defect
// this dialog's predecessor was pulled for. sanitizeRemoteText deliberately
// preserves printable non-ASCII byte-identically, so a remote host's process
// names arrive here unchanged and this is not a rare path.
//
// Mirrors padOrTrunc in sidebar.go, which exists for the same reason.
func padCell(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = truncateToWidth(s, w)
	if pad := w - lipgloss.Width(s); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

// padCellRight is padCell, right-aligned.
func padCellRight(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = truncateToWidth(s, w)
	if pad := w - lipgloss.Width(s); pad > 0 {
		s = strings.Repeat(" ", pad) + s
	}
	return s
}

// procLine lays out one row's columns to exactly inner cells.
//
// EVERY column goes through the cell-exact padders, numeric ones included. The
// numbers come off the wire from a daemon that in remote mode is a machine the
// user may not control: a PID of math.MaxInt64 is 19 characters into a 7-cell
// column, and an absurd CPU float formats to hundreds. Bounding only the
// strings would leave the row width dependent on values nobody validates.
func procLine(name, mem, cpu string, pid int, flag string, inner int) string {
	pidStr := ""
	if pid > 0 {
		pidStr = strconv.Itoa(pid)
	}
	nameW := inner - procColMem - procColCPU - procColPID - procColFlag
	if nameW < 8 {
		nameW = 8
	}
	line := padCell(name, nameW) +
		padCellRight(mem, procColMem) +
		padCellRight(cpu, procColCPU) +
		padCellRight(pidStr, procColPID) +
		"  " + padCell(flag, procColFlag-2)

	// The final, unconditional bound.
	//
	// The column arithmetic above cannot satisfy a narrow terminal on its own:
	// nameW has a floor, so below ~48 cells the FIXED columns already exceed
	// the budget and the row came out 47 cells wide whatever `inner` said.
	// Clamping the assembled line is a guarantee that holds regardless of how
	// the columns are later retuned — which matters, because every previous
	// version of this row overflowed for a different reason each time.
	return truncateToWidth(line, inner)
}

// Quil-section column widths.
//
// quilNameCol is the role column. Fixed and narrow because the roles are "tui",
// "daemon" and "bridge"; the widest line it must hold is the indent plus a
// stale marker plus the longest role ("  ⚠ stale daemon"), and the space that
// buys goes to the binary name.
//
// quilMemCol and quilCPUCol are DELIBERATELY narrower than the workspace
// section's procColMem/procColCPU. Adding two columns to this row cut the
// binary column from 37 cells to 19 at the dialog's own width, and from 23 to 5
// on an 80-column terminal — where "quil.exe.old.3" stopped fitting entirely.
// That string is the whole reason the section exists (a bridge still executing
// a binary an in-place update renamed aside), so the space comes out of the
// columns that do not need it: a memory figure is at most "703.2 MB" and a
// percentage at most "~100%".
//
// quilVersionCol/quilUptimeCol are aliases rather than reuses of the workspace
// constants, so a reader can see which column each width belongs to.
// The version and uptime columns are sized to their real contents rather than
// inherited from the workspace section: a version is "1.63.4" and an uptime is
// "1d 21h" or "45m", so the cells the workspace layout gives them were slack
// that the binary column needed.
const (
	quilNameCol    = 18
	quilMemCol     = 9
	quilCPUCol     = 6
	quilVersionCol = 8
	quilUptimeCol  = 7
)

// quilFixedCols is every fixed cell in a quil row, including the two-space gap
// before the binary name. Named so the width test and procQuilLine cannot drift
// apart.
const quilFixedCols = quilNameCol + quilMemCol + quilCPUCol +
	quilVersionCol + quilUptimeCol + procColPID + 2

// procStatStaleAfter is how old a self-reported stat may be before the dialog
// stops showing it.
//
// Clients push on statPushInterval (5 s), so two missed pushes plus slack. The
// case this exists for is a WEDGED process: it keeps its connection open, so
// nothing else about the row changes, and its last reading would otherwise sit
// on screen looking current for as long as the dialog stayed open — which is
// exactly the process someone opened this dialog to investigate.
const procStatStaleAfter = 12 * time.Second

// statIsStale reports whether a reading is too old to show.
//
// A zero age means NEVER REPORTED, not "reported this instant" — that row's
// values are already the unknown markers, so it is deliberately not treated as
// stale here and the value formatters handle it.
func statIsStale(age time.Duration) bool {
	return age > procStatStaleAfter
}

// formatQuilCPU renders a self-reported percentage, or an em dash.
func formatQuilCPU(pct float64, age time.Duration) string {
	if statIsStale(age) {
		return "—"
	}
	return formatCPU(pct)
}

// formatQuilMem renders a self-reported RSS, or an em dash.
//
// Zero is the unknown marker rather than a measurement: a live process cannot
// occupy zero bytes, so rendering "0 B" would state something no reading ever
// said. Same reasoning as formatCPU's em dash, one field over.
func formatQuilMem(rss uint64, age time.Duration) string {
	if rss == 0 || statIsStale(age) {
		return "—"
	}
	return memreport.HumanBytes(rss)
}

// procQuilLine lays out one quil-section row to exactly inner cells.
//
// Seven columns now. MEM and CPU sit immediately after the role because they
// are what the section exists to answer since quil's own processes started
// reporting themselves; version, uptime and the binary name follow, and BINARY
// keeps the flexible width because "quil.exe.old.3" is the string that has to
// survive truncation.
//
// These do NOT line up with the workspace section's MEM/CPU columns, and cannot:
// that section's name column is flexible where this one's role column is fixed,
// so the two only coincide at one specific terminal width. Each section carries
// its own header row for that reason.
func procQuilLine(role, mem, cpu, version, uptime, pid, binary string, inner int) string {
	binW := inner - quilFixedCols
	if binW < 4 {
		binW = 4
	}
	line := padCell(role, quilNameCol) +
		padCellRight(mem, quilMemCol) +
		padCellRight(cpu, quilCPUCol) +
		padCellRight(version, quilVersionCol) +
		padCellRight(uptime, quilUptimeCol) +
		padCellRight(pid, procColPID) +
		"  " + padCell(binary, binW)
	return truncateToWidth(line, inner)
}

// cpuDisplayCeiling bounds what the CPU column will render.
//
// A machine cannot exceed 100% per core and no plausible box has 10,000 of
// them, so anything above this is a wire value nobody should be formatting —
// %.0f on 1e308 produces a 300-character column.
const cpuDisplayCeiling = 1_000_000.0

// formatCPU renders a percentage, or an em dash when there is no answer.
//
// The em dash is the whole point of proctree's UnknownCPU convention reaching
// the screen: a process we have not sampled twice, or one on a platform with no
// CPU source, must not render as "0%" — that reads as idle, which is precisely
// the wrong claim in a dialog for finding something that is spinning.
func formatCPU(pct float64) string {
	if pct < 0 || math.IsNaN(pct) {
		return "—"
	}
	if pct > cpuDisplayCeiling || math.IsInf(pct, 1) {
		return "!"
	}
	return fmt.Sprintf("%.0f%%", pct)
}

// formatCPUAggregate renders a percentage, marking an incomplete sum.
//
// The tilde is the aggregate counterpart of the em dash. A tab total summed
// over five processes where two have not been sampled twice yet is a REAL
// number that is nonetheless an understatement, and the two facts have to reach
// the screen together: "7%" claims the tab uses 7%, "~7%" claims it uses at
// least that. Rendering the first would repeat, one level up, exactly the
// overclaim that formatCPU's em dash exists to prevent.
//
// An entirely unsampled set is unknown rather than partial — there is no number
// to qualify — so the marker never appears next to an em dash.
func formatCPUAggregate(pct float64, partial bool) string {
	s := formatCPU(pct)
	// The marker qualifies a NUMBER. Where formatCPU returned a symbol instead
	// — an em dash for unknown, "!" for a value past the display ceiling —
	// there is nothing to qualify, and "~!" would mean nothing at all.
	if !partial || pct < 0 || pct > cpuDisplayCeiling {
		return s
	}
	return "~" + s
}

// --- helpers carried over from the memory dialog this replaces ---

// tabOrderAndNames extracts the current tab order and name map so rows render
// with user-visible tab names rather than IDs.
func (m Model) tabOrderAndNames() ([]string, map[string]string) {
	tabs := m.allTabs()
	order := make([]string, 0, len(tabs))
	names := make(map[string]string, len(tabs))
	for _, t := range tabs {
		if t == nil {
			continue
		}
		order = append(order, t.ID)
		names[t.ID] = t.Name
	}
	return order, names
}

// tuiLocalMem returns TUI-side memory attributable to a pane.
//
// Today that is the notes editor buffer when the pane has one open. VT grid
// state is not counted — the emulator owns it and exposes no accessor.
func (m Model) tuiLocalMem(paneID string) uint64 {
	if m.notesEditor != nil && m.notesEditor.PaneID() == paneID {
		return m.notesEditor.ApproxBytes()
	}
	return 0
}

// tuiLocalMemTotal returns the single non-zero contribution from a notes
// editor, if any.
//
// Kept from the memory dialog deliberately: it is the ONLY surface for
// TUI-local bytes, and it also feeds the status-bar total. Deleting the dialog
// without carrying this forward would have silently dropped both.
func (m Model) tuiLocalMemTotal() uint64 {
	if m.notesEditor != nil {
		return m.notesEditor.ApproxBytes()
	}
	return 0
}

// findPaneModel returns the pane with the given ID across every project.
func (m Model) findPaneModel(paneID string) *PaneModel {
	for _, tab := range m.allTabs() {
		if tab == nil {
			continue
		}
		for _, p := range tab.Leaves() {
			if p != nil && p.ID == paneID {
				return p
			}
		}
	}
	return nil
}

// --- messages ---

// resourceTickMsg drives the 5 s poll for the resource report.
//
// One tick serves both consumers: the status-bar total (always) and the
// dialog's trees (only while it is open). Two tickers would poll the same
// daemon twice for overlapping data.
type resourceTickMsg struct{}

// resourceReportMsg carries the daemon's resource report.
type resourceReportMsg struct{ Resp ipc.ResourceReportRespPayload }

// killProcessRespMsg carries the outcome of a kill request, including a
// refusal — which is a normal outcome here, not an error.
type killProcessRespMsg struct{ Resp ipc.KillProcessRespPayload }
