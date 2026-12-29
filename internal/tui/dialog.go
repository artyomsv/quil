package tui

import (
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/google/uuid"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/keymap"
	"github.com/artyomsv/quil/internal/logger"
	"github.com/artyomsv/quil/internal/logtail"
	"github.com/artyomsv/quil/internal/plugin"
)

// dialogWidth is the standard width used by About, Settings, Shortcuts, and
// the non-plugin Confirm dialogs. Set wide enough that:
//   - Settings rows fit `cursor (2) + label (24) + value (24)` without
//     wrapping the longest description (e.g. "(closes this TUI window)").
//   - The Stop-daemon confirm body line "Panes will respawn from the
//     snapshot on next launch." fits on a single rendered row.
//
// Matched to disclaimerWidth so the visual style is consistent across all
// fixed-width modal dialogs.
const dialogWidth = 60
const disclaimerWidth = 60

// gitRepoPickWidth is the multi-repo lazygit picker width. Repo paths are long,
// so it runs 50% wider than the standard dialog to keep distinguishing tails
// readable without aggressive left-truncation.
const gitRepoPickWidth = 90

// disclaimerTips are shown randomly in the startup disclaimer dialog.
// Each body line is rendered as a bullet point.
var disclaimerTips = []struct {
	title string
	items []string
}{
	{"Quick Navigation", []string{
		"Ctrl+Arrow jumps words",
		"Ctrl+Alt+Arrow jumps 3 words",
		"Ctrl+Up/Down jumps paragraphs",
	}},
	{"Split Panes", []string{
		"Alt+H splits horizontal",
		"Alt+V splits vertical",
		"Tab/Shift+Tab cycles between panes",
	}},
	{"Typed Panes", []string{
		"Ctrl+N creates typed panes (SSH, Claude)",
		"Plugins configurable via F1 > Plugins",
	}},
	{"Session Persistence", []string{
		"Workspace survives reboots",
		"Tabs, panes, and history auto-restored",
	}},
	{"Pane Management", []string{
		"F2 renames tabs, Alt+F2 renames panes",
		"Ctrl+W closes pane, Alt+W closes tab",
		"Ctrl+E toggles focus mode",
	}},
	{"Text Selection", []string{
		"Shift+Arrows selects text",
		"Enter copies selection to clipboard",
		"Ctrl+V pastes from clipboard",
	}},
	{"Customization", []string{
		"Edit ~/.quil/config.toml for settings",
		"All keybindings are configurable",
		"Press F1 for help and shortcuts",
	}},
}

// RandomDisclaimerTip returns one tip, for the browser's beta notice. The
// TUI keeps its own index (disclaimerTipIdx) so its dialog shows one tip for
// its whole life.
func RandomDisclaimerTip() (title string, items []string) {
	t := disclaimerTips[rand.Intn(len(disclaimerTips))]
	return t.title, append([]string(nil), t.items...)
}

// dialogBoxChrome is what dialogBorder costs every content line: the two
// vertical border glyphs plus Padding(1, 2)'s 4 horizontal cells. lipgloss
// draws the border INSIDE Style.Width, so a dialog's usable content width is
// its box width minus this — budgeting only the padding leaves rows two cells
// too wide and reflow wraps each one onto a second line.
const dialogBoxChrome = 6

// dialogKeyColWidth is the fixed cell budget dialogKeyStyle gives the key half
// of a key/description row. Named rather than inlined into the style because
// the shortcuts list sizes its descriptions against what is LEFT of the row
// after it — two numbers that have to move together, and a description budget
// computed against a stale one wraps the row it was meant to fit.
//
// 22, not 16: "pane.rename" is the one action with two default bindings
// (the macOS-friendly Alt+Shift+R fallback beside Alt+F2), and
// Keymap.Display joins them as "alt+f2 / alt+shift+r" — 20 cells. At 16 that
// wrapped onto a second line, which is the same row-count-vs-line-count
// mismatch shortcutsDescWidth's own doc warns about, just in the other
// column. 22 leaves 2 cells of headroom on the key side.
//
// The description side is where this comment used to claim 2 cells of headroom
// that were not there: the row also pays shortcutsRowIndent, so at the old
// 74-cell box the budget was 74 - dialogBoxChrome - 2 - 22 = 44, against a
// longest description ("Remove active project (destroy / disconnect)") of
// exactly 44 — zero margin, and the next label one cell longer would have
// wrapped. The headroom comes from shortcutsDialogWidth, which the conflict
// rows widened anyway; see its own comment.
const dialogKeyColWidth = 22

// dialogInnerWidth is the usable content width for a dialog whose box is boxW
// columns wide in a termW-column terminal. It applies renderDialog's own clamp
// and then subtracts dialogBoxChrome, so a caller sizing its rows against this
// can never exceed the box lipgloss draws.
//
// One function rather than the copy each dialog used to keep: the clamp and the
// chrome have to agree with renderDialog, and a copy that drifts reintroduces
// exactly the two-cells-too-wide reflow that made the history list unreadable —
// silently, with the other copies' tests still green. termW <= 2 means the
// terminal size is not known yet (before the first WindowSizeMsg), where
// renderDialog also skips the clamp.
func dialogInnerWidth(termW, boxW int) int {
	if termW > 2 && boxW > termW-2 {
		boxW = termW - 2
	}
	if inner := boxW - dialogBoxChrome; inner > 1 {
		return inner
	}
	return 1
}

var (
	dialogBorder = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("63")).
			Padding(1, 2)

	dialogTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("230"))

	dialogSubtle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("241"))

	dialogSelected = lipgloss.NewStyle().
			Foreground(lipgloss.Color("230")).
			Bold(true)

	// dialogSelectedIdle marks a row that holds the field's committed value
	// while the field itself is NOT focused. Bold (so the choice stays
	// readable at a glance) but not the bright white of dialogSelected, so it
	// never competes with the row the cursor is actually on.
	dialogSelectedIdle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("250")).
				Bold(true)

	dialogNormal = lipgloss.NewStyle().
			Foreground(lipgloss.Color("250"))

	// dialogWarn marks the one thing in a dialog that destroys data — today,
	// the close confirm's worktree row and the uncommitted-change count under
	// it. 214 is the amber this codebase already reserves for "this needs your
	// attention" (blockedTabStyle, sidebarBlockedStyle) rather than the red it
	// uses for a failure, because an armed toggle is a choice, not an error.
	dialogWarn = lipgloss.NewStyle().
			Foreground(lipgloss.Color("214"))

	dialogKeyStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("63")).
			Width(dialogKeyColWidth)

	dialogValStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("250"))

	dialogEditStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("230")).
			Background(lipgloss.Color("238"))

	dialogLabelStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("250")).
				Width(24)

	dialogErrorStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("196")).
				Bold(true)
)

// settingsField describes one row in the Settings dialog. Each row edits a
// config value: label + get + set, optionally isBool for toggles. Non-config
// actions (e.g. "Stop daemon") live on the F1 → About root menu instead — see
// handleAboutKey.
type settingsField struct {
	label  string
	get    func(m *Model) string
	set    func(m *Model, val string)
	isBool bool
	// relayout marks a row whose value changes the pane geometry, so
	// handleSettingsKey follows the set with resizeTabs + resizeAllPanes +
	// ClearScreen. A flag rather than a label comparison at the call site:
	// the row that needs it is the row that declares it, and renaming a
	// label cannot silently drop the resize.
	relayout bool
	// submenu marks a row that OPENS ANOTHER SCREEN instead of editing a
	// value. get supplies the right-hand hint; set is never called. A flag
	// for the same reason relayout is one — the row that needs the behaviour
	// declares it, so renaming a label cannot silently break it.
	submenu          bool
	templateSettings bool
	// sandboxSettings opens F1 → Settings → Sandbox. A separate flag from
	// submenu, matching templateSettings, so settingsSubmenuIndex keeps
	// finding the Notifications row.
	sandboxSettings bool
	// keysSettings opens F1 → Settings → Keys.
	keysSettings bool
}

// settingsFields returns the editable Settings rows. Every setter that
// actually mutates persistent state must set m.configChanged = true so
// the change is written to ~/.quil/config.toml when the TUI exits — without
// it, edits are silently lost. Live re-application (e.g. switching the log
// level for the running process) is intentionally NOT done here: changes
// take effect on the next launch.
func settingsFields() []settingsField {
	return []settingsField{
		{
			label: "Snapshot interval",
			get:   func(m *Model) string { return m.cfg.Daemon.SnapshotInterval },
			set:   func(m *Model, v string) { m.applySetting("daemon.snapshot_interval", v) },
		},
		{
			label: "Ghost dimmed",
			get:   func(m *Model) string { return boolStr(m.cfg.GhostBuffer.Dimmed) },
			set: func(m *Model, _ string) {
				m.applySetting("ghost_buffer.dimmed", strconv.FormatBool(!m.cfg.GhostBuffer.Dimmed))
			},
			isBool: true,
		},
		{
			label: "Ghost buffer lines",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.GhostBuffer.MaxLines) },
			set:   func(m *Model, v string) { m.applySetting("ghost_buffer.max_lines", v) },
		},
		{
			label: "Scrollback lines",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.UI.ScrollbackLines) },
			set: func(m *Model, v string) {
				// Depth multiplies by pane count — every pane holds its own
				// emulator whether or not it is visible — so this is the
				// biggest single lever on client memory, and the one most
				// worth reaching without editing config.toml.
				//
				// Rejects 0: the config layer reads it as "unset" and falls
				// back to the adaptive default, so storing it would silently
				// mean the opposite of what the user typed. Clamps the top end
				// for the same reason SetScrollbackLines does — the setting
				// whose purpose is reducing memory must not be able to exhaust
				// it through a typo. Both rules live in the shared row.
				m.applySetting("ui.scrollback_lines", v)
			},
		},
		{
			label: "Mouse scroll lines",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.UI.MouseScrollLines) },
			set:   func(m *Model, v string) { m.applySetting("ui.mouse_scroll_lines", v) },
		},
		{
			label: "Page scroll lines",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.UI.PageScrollLines) },
			set:   func(m *Model, v string) { m.applySetting("ui.page_scroll_lines", v) },
		},
		{
			// Applies LIVE, like Unfocused dim: the mouse handlers read
			// m.cfg.UI.CopyOnSelect on every selection.
			label: "Copy on select",
			get:   func(m *Model) string { return boolStr(m.cfg.UI.CopyOnSelect) },
			set: func(m *Model, _ string) {
				m.applySetting("ui.copy_on_select", strconv.FormatBool(!m.cfg.UI.CopyOnSelect))
			},
			isBool: true,
		},
		{
			// The one Settings row that applies LIVE. The comment on
			// settingsFields says changes take effect on the next launch,
			// which is right for the log level — its file handle lives in
			// main.go and is not re-plumbed into the Model — and wrong here:
			// the sidebar width is read from m.sidebarWidth on every render,
			// so a visible layout control that did nothing until relaunch
			// would read as a broken dialog. handleSettingsKey follows the
			// set with the resize sequence toggleProjectSidebar documents.
			label: "Sidebar width",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.UI.SidebarWidth) },
			set: func(m *Model, v string) {
				n, err := strconv.Atoi(v)
				// Refused rather than written-and-corrected: sidebarWidth()
				// clamps at render, so a stored value outside the usable range
				// would be displayed while the layout used something else. The
				// dialog must never show a number the layout is not using.
				//
				// Bounded by the SAME limits the edge drag enforces —
				// minSidebarWidth below (the shared row checks it), and
				// sidebarWidth's own total-minTermWidth clamp above — so the
				// two entry points cannot disagree about what is settable.
				if err != nil {
					return
				}
				// Bounded against the CAP only, and measured at a width the
				// sidebar can actually occupy. Comparing against
				// sidebarWidth(m.width, …) directly made the row inert on any
				// terminal under minWidthForSidebar: it returns 0 there
				// whatever is asked, so every value mismatched and the
				// setting silently could not be changed — while the value is
				// still perfectly legal for the wider terminal the user will
				// resize to.
				// Measured at a width the sidebar can actually occupy.
				// Comparing against m.width alone made the row inert below
				// minWidthForSidebar (sidebarWidth returns 0 there whatever is
				// asked, so every value mismatched); skipping the check there
				// instead let 100000 be stored and shown while the layout used
				// width-minTermWidth. Both violate the setter's own rule that
				// the dialog never displays a number the layout is not using.
				usable := m.width
				if usable < minWidthForSidebar {
					usable = minWidthForSidebar
				}
				if n > usable-minTermWidth {
					return
				}
				if m.applySetting("ui.sidebar_width", v) {
					m.sidebarWidth = m.cfg.UI.SidebarWidth
				}
			},
			relayout: true,
		},
		{
			// Reports STATE, not the flag — the rule the Desktop
			// notifications row states. `unfocused_dim = 0` was the only way
			// to switch the dim off before the flag existed, so "flag on,
			// level 0" is a real config on disk, and rendering it as "on"
			// would claim the frame dims when nothing does.
			//
			// Applies LIVE, like Sidebar width and Desktop notifications
			// rather than like the rest of this table: View() calls
			// UnfocusedDimAmount on every frame, so the next repaint after an
			// unfocused window regains and loses focus already honours it.
			// The doc comment above about next-launch is about the rows whose
			// value is read once at startup.
			//
			// No relayout: only colours move. dimFrame rewrites SGR
			// parameters and nothing else, so every cell width is identical
			// by construction and there is no geometry to recompute.
			label: "Unfocused dim",
			get: func(m *Model) string {
				if m.cfg.UI.UnfocusedDimAmount() > 0 {
					return "on"
				}
				return "off"
			},
			set:    func(m *Model, _ string) { m.toggleUnfocusedDim() },
			isBool: true,
		},
		{
			// Shows UnfocusedDimLevel — the clamped level, ignoring the
			// switch — so the row keeps displaying what the user will turn
			// back ON to while the row above reads "off". Showing the raw
			// config field instead would print a hand-edited 1.5 that the
			// renderer clamps to 0.9.
			label: "Unfocused dim level",
			get:   func(m *Model) string { return formatDimLevel(m.cfg.UI.UnfocusedDimLevel()) },
			set: func(m *Model, v string) {
				// Refused rather than clamped, and a level below minDimLevel
				// refused rather than treated as off: see parseDimLevel.
				//
				// Editing the level never touches the FLAG — the two rows own
				// different keys, and a level edit that flipped the switch
				// would make the toggle impossible to keep off. It can still
				// move the effective STATE: over a legacy `unfocused_dim = 0`
				// the flag is already on, so setting a usable level makes the
				// row above read "on". That is the intended reading of "set a
				// level" and not a second switch.
				//
				// The unchanged-check compares FORMATTED values, not raw
				// ones (applySetting compares Get values). `get` renders the
				// CLAMPED, rounded level while the stored field may hold
				// neither: with a hand-edited `unfocused_dim = 1.5` the row
				// displays "0.90", and a raw compare made Enter-Enter —
				// inspecting the row and accepting what it already showed —
				// store 0.9 and flag the config dirty. config.Save writes the
				// whole file, so merely looking at this row rewrote
				// config.toml and any comments in it. Every other row in this
				// table is immune because its get/set round-trip is exact;
				// this is the only one where they are not.
				m.applySetting("ui.unfocused_dim", v)
			},
		},
		{
			// Overlay retention (idle timeout + live cap) is pushed to the
			// daemon LIVE via overlayPolicyCmd — see handleSettingsKey and
			// attachAllDests — unlike the rest of this table, which the
			// settingsFields doc comment says takes effect on the next
			// launch. The stored value here is still the persisted one; the
			// push is what makes an already-running daemon honour it now.
			label: "Overlay idle timeout (min)",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.Overlay.IdleTimeoutMinutes) },
			set: func(m *Model, v string) {
				// Refused rather than clamped, like Sidebar width: a stored
				// value the daemon would not honour must never be displayed.
				// 0 is legal and means "never evict".
				m.applySetting("overlay.idle_timeout_minutes", v)
			},
		},
		{
			// Reports STATE, not the flag. With Enabled defaulting true,
			// enabled-but-unregistered is the default on a fresh Windows
			// install — a bare "on" there would claim toasts are working when
			// no toast can be displayed at all. Same rule the Sidebar width
			// setter states: never show a value the system is not using.
			//
			// The row deliberately does NOT perform registration. Writing a
			// Start Menu shortcut and an HKCU key as a side effect of a config
			// toggle is exactly the auto-register behaviour this design
			// rejected; it names the command instead.
			//
			// Opens the Notifications screen, which holds the desktop-toast
			// toggles this row used to carry — Enabled, and the Blocked/Done
			// pair that was previously reachable only by hand-editing
			// config.toml — plus the ten sidebar event groups.
			//
			// Promoted to a submenu because renderSettingsDialog paints every
			// row unwindowed and unscrolled: thirteen more rows here would push
			// the box off the bottom of an ordinary terminal.
			label:   "Notifications",
			get:     func(m *Model) string { return "…" },
			set:     func(m *Model, _ string) {},
			submenu: true,
		},
		{
			// The Ctrl+N sandbox defaults: image and sign-in. Its own screen
			// because the sign-in row needs a warning line per choice.
			label:           "Sandbox",
			get:             func(m *Model) string { return "…" },
			set:             func(m *Model, _ string) {},
			sandboxSettings: true,
		},
		{
			// Preset and prefix, applied at once. Its own screen because the
			// conflict lines need room.
			label:        "Keys",
			get:          func(m *Model) string { return "…" },
			set:          func(m *Model, _ string) {},
			keysSettings: true,
		},
		{
			label: "Max live overlays",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.Overlay.MaxLive) },
			// 0 is legal and means "no cap".
			set: func(m *Model, v string) { m.applySetting("overlay.max_live", v) },
		},
		{
			// [reconnect], read once at launch (resolveReconnect), so like the
			// rest of this table it applies at the next launch. get goes
			// through the shared row so a hand-edited value the ladder
			// corrected shows as the value in use.
			label: "Reconnect max delay",
			get:   func(m *Model) string { return settingGet("reconnect.max_delay", m.cfg) },
			set:   func(m *Model, v string) { m.applySetting("reconnect.max_delay", v) },
		},
		{
			// 0 is legal and means "never give up".
			label: "Reconnect max attempts",
			get:   func(m *Model) string { return strconv.Itoa(m.cfg.Reconnect.MaxAttempts) },
			set:   func(m *Model, v string) { m.applySetting("reconnect.max_attempts", v) },
		},
		{
			label: "Log level",
			get:   func(m *Model) string { return m.cfg.Logging.Level },
			set:   func(m *Model, v string) { m.applySetting("logging.level", v) },
		},
		{
			label: "Show disclaimer",
			get:   func(m *Model) string { return boolStr(m.cfg.UI.ShowDisclaimer) },
			set: func(m *Model, _ string) {
				m.applySetting("ui.show_disclaimer", strconv.FormatBool(!m.cfg.UI.ShowDisclaimer))
			},
			isBool: true,
		},
		{
			label:  "Update check",
			get:    func(m *Model) string { return boolStr(m.cfg.Update.Check) },
			set:    func(m *Model, _ string) { m.applySetting("update.check", strconv.FormatBool(!m.cfg.Update.Check)) },
			isBool: true,
		},
		{
			label:  "Update auto-download",
			get:    func(m *Model) string { return boolStr(m.cfg.Update.Auto) },
			set:    func(m *Model, _ string) { m.applySetting("update.auto", strconv.FormatBool(!m.cfg.Update.Auto)) },
			isBool: true,
		},
		{label: "Templates", get: func(m *Model) string { return "…" }, set: func(m *Model, _ string) {}, templateSettings: true},
	}
}

// confirmKindShutdown is the discriminator on confirmKind for the
// "stop daemon" confirmation. Kept as a named constant so the handler and
// renderer cannot drift from each other on a typo.
const confirmKindShutdown = "shutdown"

// confirmKindRestartPane is the discriminator on confirmKind for the
// restart-pane confirm (default Alt+R): kill + respawn the pane's process
// in place via the same MsgRestartPaneReq the MCP restart_pane tool uses.
const confirmKindRestartPane = "restart-pane"

// confirmKindApplyUpdate is the discriminator on confirmKind for the
// "apply staged update now" confirm (About → Update / startup notice →
// Update now). Accepting quits the TUI with an apply-intent flag;
// cmd/quil/main.go runs the swap after tea.Program exits.
const confirmKindApplyUpdate = "apply-update"

// confirmKindDestroyProject is the discriminator on confirmKind for the
// "destroy project" confirm (sidebar context menu → Destroy project…).
// Destroying a project takes every tab and pane under it, so — unlike a
// single pane/tab close — it never fires straight off a keystroke; see
// confirmDestroyProject in projectdialog.go.
const confirmKindDestroyProject = "destroy-project"

// confirmKindUpgradeDest is the discriminator on confirmKind for the
// "this host runs an older quil" prompt. confirmID carries the DEST.
//
// The offer itself is not new — installOffer and installDest have handled both
// ErrRemoteQuilMissing and ErrRemoteVersionMismatch since the runtime-connect
// work. What was missing is an entry point for the two paths a RESTART goes
// through: the launch dial and the reconnect ladder both classified the
// mismatch, seeded an offline row, and stopped. The launch path is right not to
// install unprompted — that would make provisioning another machine a side
// effect of opening the client — but a prompt is not a side effect, and without
// one the user got a parked row and no way to act on it inside the tool.
const confirmKindUpgradeDest = "upgrade-dest"

// shortcutRow is one line of the F1 -> Shortcuts list: a chord and what it
// does, or — when full is set — one sentence that takes the whole inner width
// because it has no key half worth a fixed column.
type shortcutRow struct {
	key  string
	desc string
	full bool
}

// srow is an ordinary two-column row. Only conflicts set full, and they build
// their row explicitly, so every other call site says so by using this.
func srow(key, desc string) shortcutRow { return shortcutRow{key: key, desc: desc} }

// shortcutsList derives the F1 -> Shortcuts rows from the action registry, so
// the dialog cannot drift from what the keys actually do (it used to be a
// hand-maintained line per action — TestShortcutsList_CoversEveryProjectBinding
// existed because seven of eight project bindings were added to the config
// but never copied into this function).
func shortcutsList(m *Model) []shortcutRow {
	var list []shortcutRow

	// Conflicts first: a dropped binding is the one thing a user cannot
	// discover any other way, so it has to be the first thing they see, not
	// buried under 40-odd rows of bindings that DO work. full: the message is
	// a sentence and needs the cells the key column would take.
	for _, c := range m.keyConflicts {
		list = append(list, shortcutRow{key: "!", desc: c.String(), full: true})
	}

	// m.keymap.Display renders every binding on an action joined with " / "
	// so the help text stays readable when an action has multiple bindings
	// (e.g. the macOS-friendly fallback on Rename pane), and canonically
	// ("ctrl+v", not "Ctrl+V") because that is the chord form Display parses
	// to and reports.
	//
	// Display returns the binding an action REQUESTED, not whether it WON
	// dispatch — an action that lost a duplicate-binding conflict still
	// shows the chord it asked for, one that will never fire because the
	// conflict winner owns it at runtime. That is deliberate: the conflict
	// row above already carries the truth for that chord, and showing the
	// requested binding next to a "! duplicate binding" warning is more
	// useful than blanking the row, which would read as "unbound" rather
	// than "misconfigured" — the two are different problems with different
	// fixes.
	groups, byGroup := keymap.ActionsByGroup()
	for _, g := range groups {
		var bucket []shortcutRow
		for _, a := range byGroup[g] {
			if a.Hidden {
				continue // e.g. json.transform: registered, no dispatch site
			}
			if keys := m.keymap.Display(a.ID); keys != "" {
				bucket = append(bucket, srow(keys, a.Label))
			}
		}
		if len(bucket) == 0 {
			continue // never render an empty heading
		}
		list = append(list, srow("", g))
		list = append(list, bucket...)
	}

	// Non-action rows: behaviour with no registry action behind it —
	// handleKey intercepts these outside the two dispatch tiers (Ctrl+N,
	// Alt+1..9, F1 itself), or they belong to terminal/editor selection,
	// which the registry does not model. Carried verbatim from the
	// pre-registry list.
	list = append(list,
		srow("", ""),
		srow("", "── Built-in keys ──"),
		srow("Ctrl+N", "New typed pane"),
		srow("Alt+1..9", "Switch to tab N"),
		srow("F1", "Help / About"),
		srow("Tab / Shift+Tab", "→ PTY (shell completion, Claude Code modes)"),
		srow("Shift+Arrows", "Select text"),
		srow("Ctrl+Shift+←→", "Select word"),
		srow("Ctrl+Alt+Shift+←→", "Select 3 words"),
		srow("Ctrl+←→", "Jump word"),
		srow("Ctrl+Alt+←→", "Jump 3 words"),
		srow("Enter", "Copy selection"),
		srow("Right-click", "Copy selection"),
		srow("Esc", "Clear selection"),
		srow("", ""),
		srow("", "── Editor ──"),
		srow("Shift+Arrows", "Select text (editor)"),
		srow("Ctrl+Shift+←→", "Select word (editor)"),
		srow("Ctrl+Alt+Shift+←→", "Select 3 words (editor)"),
		srow("Enter", "Copy selection (editor)"),
		srow("Ctrl+X", "Cut selection (editor)"),
		srow("Ctrl+V", "Paste (editor)"),
		srow("Ctrl+A", "Select all (editor)"),
		srow("Ctrl+S", "Save (editor)"),
	)
	return list
}

// --- Input handling ---

// handleDialogKey routes a key to the open dialog's handler, then drains any
// deferred upgrade offer once the screen comes free.
//
// The drain is HERE rather than in each handler because promptNextUpgrade's own
// contract — "every dialog dismissal calls this again, so a deferred prompt
// arrives as soon as the screen is free" — was true of exactly one dismissal:
// the upgrade confirm's own Esc. handleDisclaimerKey, handleWhatsNewKey and the
// migration handler all return to dialogNone and drained nothing.
//
// That gap swallowed the flagship case rather than an edge. A client
// auto-update is precisely when gateExtraVersion refuses every configured host
// (cmd/quil/main.go:589 says so in as many words) AND when ResolveWhatsNew
// opens a dialog at startup — so the queue filled, the first WindowSizeMsg
// no-oped on `dialog != dialogNone`, dismissing what's-new drained nothing, and
// the 1 s size poll is echo-guarded so no later resize arrived on its own. The
// user was left with the ⚡ and no offer: the exact symptom the offer exists to
// remove.
//
// Gated on a dialog having been OPEN, so an ordinary keystroke with no dialog
// on screen cannot raise one. A dismissal that opens another dialog (the
// confirm's own Esc chaining to the next queued host) leaves dialog non-none
// and is skipped here, so the offer is never raised twice for one key.
func (m Model) handleDialogKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	wasOpen := m.dialog != dialogNone
	updated, cmd := m.dispatchDialogKey(msg)
	if !wasOpen {
		return updated, cmd
	}
	next, ok := updated.(Model)
	if !ok || next.dialog != dialogNone {
		return updated, cmd
	}
	next.promptNextUpgrade()
	// A dialog closing swaps a centred box for the whole frame, and the box is
	// almost never the width of what replaces it — the create-pane setup step
	// floors at 70, the split step is dialogWidth 60, processes 92, shortcuts
	// 100. Bubble Tea v2's cell diff leaves the box's border columns standing on
	// rows the new frame paints identically, until something else forces a full
	// repaint. That is the same rule the About sub-dialogs already follow on the
	// way IN; this is the way out.
	//
	// It shows up on the notification sidebar first, because the sidebar is NOT
	// drawn while a dialog is open (sidebarOverlayWidth returns 0 for a
	// non-None dialog) — so its columns are exactly the ones making the
	// transition, and the leftover border lands on its edge.
	//
	// Here rather than in each arm: this is the one place that sees the
	// open→closed edge, which is why promptNextUpgrade already lives here. Two
	// arms had remembered the clear (submitSetupDialog, the disconnect confirm)
	// and the one that actually closes the create-pane flow —
	// handleCreatePaneSplit — had not. A per-arm rule is a rule the next dialog
	// will miss. Batching a second ClearScreen onto an arm that already returns
	// one is harmless.
	//
	// Cost is one full repaint per dialog close, which is user-initiated and
	// never on a timer.
	return next, tea.Batch(tea.ClearScreen, cmd)
}

// dispatchDialogKey is handleDialogKey's switch, split out so the drain above
// wraps every arm without being repeated in any of them.
func (m Model) dispatchDialogKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.dialog {
	case dialogAbout:
		return m.handleAboutKey(msg)
	case dialogSettings:
		return m.handleSettingsKey(msg)
	case dialogNotifySettings:
		return m.handleNotifySettingsKey(msg)
	case dialogSandboxSettings:
		return m.handleSandboxSettingsKey(msg)
	case dialogKeySettings:
		return m.handleKeySettingsKey(msg)
	case dialogNewTemplate:
		return m.handleTemplateDialogKey(msg)
	case dialogShortcuts:
		return m.handleShortcutsKey(msg)
	case dialogConfirm:
		return m.handleConfirmKey(msg)
	case dialogAgentWorktrees:
		return m.handleAgentWTKey(msg)
	case dialogArchive:
		return m.handleArchiveKey(msg)
	case dialogCreatePane:
		return m.handleCreatePaneKey(msg)
	case dialogCreatePaneSetup:
		return m.handleCreatePaneSetupKey(msg)
	case dialogPluginError:
		return m.handlePluginErrorKey(msg)
	case dialogInstanceForm:
		return m.handleInstanceFormKey(msg)
	case dialogPlugins:
		return m.handlePluginsKey(msg)
	case dialogTOMLEditor:
		return m.handleTOMLEditorKey(msg)
	case dialogLogViewer:
		return m.handleLogViewerKey(msg)
	case dialogDisclaimer:
		return m.handleDisclaimerKey(msg)
	case dialogPluginMigration:
		return m.handleMigrationKey(msg)
	case dialogProcesses:
		return m.handleProcessesDialogKey(msg)
	case dialogGitRepoPick:
		return m.handleGitRepoPickKey(msg)
	case dialogCommandHistory:
		return m.handleCommandHistoryKey(msg)
	case dialogUpdateNotice:
		return m.handleUpdateNoticeKey(msg)
	case dialogCommandPalette:
		return m.handleCommandPaletteKey(msg)
	case dialogProjectNew, dialogProjectRename:
		return m.handleProjectDialogKey(msg)
	case dialogProjectPick:
		return m.handleProjectPickKey(msg)
	case dialogTabPick:
		return m.handleTabPickKey(msg)
	case dialogWhatsNew:
		return m.handleWhatsNewKey(msg)
	case dialogGroupName:
		return m.handleGroupEditKey(msg)
	}
	return m, nil
}

// handleCommandHistoryKey processes a key press while the input-history modal
// is open. Mirrors handleProcessesDialogKey's raw-string key idiom. Every cursor
// move ends in syncHistoryScroll: the list holds up to 200 entries against a
// window of ~30 rows, so navigation that does not move the window can only walk
// off-screen.
func (m Model) handleCommandHistoryKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The filter gets the key first, and only while there is a list to
	// narrow: its Esc clears the filter, and only an Esc with no filter closes
	// the modal.
	// A filter being typed keeps its keys even while the list is reloading:
	// a typed letter must never reach the keys below (r retries).
	if (m.listFilter.typing || m.historyListShown()) && m.filterKey(msg, (*Model).snapHistoryCursor) {
		return m, nil
	}
	last := len(m.history.entries) - 1
	// The entries as the filter leaves them. The cursor stays a source index,
	// so Enter reads entries[cursor] exactly as it did.
	view := m.historyView()
	// A page is the visible window minus one row of overlap, so the row the
	// user was reading stays on screen and gives them their bearings.
	page := m.historyVisibleRows() - 1
	if page < 1 {
		page = 1
	}
	switch msg.String() {
	case "esc":
		m.dialog = dialogNone
		return m, tea.ClearScreen
	case "r":
		// Retry after a timeout. Guarded on timedOut so "r" stays free for a
		// future binding in the normal list state.
		if m.history.timedOut {
			m.history.timedOut = false
			m.history.loading = true
			return m, m.requestHistory(m.history.paneID)
		}
		return m, nil
	case "up", "k":
		m.history.cursor = moveInView(view, m.history.cursor, -1)
	case "down", "j":
		m.history.cursor = moveInView(view, m.history.cursor, 1)
	case "pgup":
		m.history.cursor = moveInView(view, m.history.cursor, -page)
	case "pgdown":
		m.history.cursor = moveInView(view, m.history.cursor, page)
	case "home":
		m.history.cursor = edgeInView(view, m.history.cursor, false)
	case "end":
		m.history.cursor = edgeInView(view, m.history.cursor, true)
	case "enter":
		// posInView also refuses a filter that matches nothing: the cursor is
		// then on an entry that is not on screen.
		if m.history.supported && m.history.cursor >= 0 && m.history.cursor <= last &&
			posInView(view, m.history.cursor) >= 0 {
			return m, m.requestHistoryEntry(m.history.paneID, m.history.entries[m.history.cursor].TsMs)
		}
		return m, nil
	default:
		return m, nil
	}
	m.syncHistoryScroll()
	return m, nil
}

// aboutUpdateIndex is the row index of the dynamic update row in the F1 →
// About (root) menu; aboutStopDaemonIndex sits below it. Named constants
// so handleAboutKey, lastAboutItem, and the confirm-dialog Esc handlers
// cannot drift on the indices.
const aboutUpdateIndex = 7

// aboutWhatsNewIndex is the row index of "What's New" in the F1 → About (root)
// menu. It sits directly below the dynamic update row because the two are the
// same subject seen from either side of an upgrade.
const aboutWhatsNewIndex = 8

// aboutStopDaemonIndex is the row index of "Stop daemon" in the F1 → About
// (root) menu. Stop daemon was promoted from the nested Settings list to the
// root menu so it sits alongside Settings/Shortcuts/Plugins. Kept as a named
// constant so handleAboutKey, lastAboutItem, and the confirm-dialog Esc
// handler cannot drift on the index.
const aboutStopDaemonIndex = 9

func (m Model) handleAboutKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	const lastAboutItem = aboutStopDaemonIndex // 0:Settings 1:Shortcuts 2:Plugins 3:Processes 4:Client 5:Daemon 6:MCP 7:Update 8:What's New 9:Stop daemon
	switch msg.String() {
	case "esc":
		m.dialog = dialogNone
	case "up", "k":
		if m.dialogCursor > 0 {
			m.dialogCursor--
		}
	case "down", "j":
		if m.dialogCursor < lastAboutItem {
			m.dialogCursor++
		}
	case "enter":
		switch m.dialogCursor {
		case 0:
			m.dialog = dialogSettings
			m.dialogCursor = 0
		case 1:
			m.dialog = dialogShortcuts
			m.dialogCursor = 0
			// Same reset as openShortcutsDialog: the list is reference
			// material, so it opens at the top however it was reached.
			m.shortcutsCursor, m.shortcutsScroll = 0, 0
			// ClearScreen because the BOX CHANGES SIZE here: About is
			// dialogWidth (60), Shortcuts is shortcutsDialogWidth (100), and
			// both are centred — so the old border sits inside the new one and
			// the new one's own edges land on cells the diff considers
			// unchanged. Bubble Tea v2's cell diff leaves that debris standing
			// until something forces a full frame (a focus change did it, in
			// the report).
			//
			// The RULE, not this one instance: an About row whose sub-dialog is
			// drawn at a width other than dialogWidth must clear. That is
			// Shortcuts (100), Processes (92) and What's New (whatsNewWidth).
			// Settings and Plugins render at dialogWidth and need nothing. The
			// palette's palActShortcuts row and the system.shortcuts key
			// already cleared; the three About rows did not.
			return m, tea.ClearScreen
		case 2:
			m.dialog = dialogPlugins
			m.dialogCursor = 0
		case 3:
			if m.destRefusal(m.rightsDest()) != "" {
				cmd := m.refuseDest(m.rightsDest())
				return m, cmd
			}
			m = m.openProcessesDialog()
			// Batched with the refresh for the same reason the Shortcuts row
			// above clears: the box goes from dialogWidth (60) to
			// processesDialogWidth (92), and the cells the About border stood
			// on are inside the new box while the new box's own edges are on
			// cells the diff never revisits.
			return m, tea.Batch(tea.ClearScreen, m.refreshResources(true))
		case 4:
			return m.openLogViewer("Client log", filepath.Join(config.QuilDir(), "quil.log"))
		case 5:
			return m.openLogViewer("Daemon log", filepath.Join(config.QuilDir(), "quild.log"))
		case 6:
			return m.openMCPLogsViewer()
		case aboutUpdateIndex:
			return m.handleUpdateAction()
		case aboutWhatsNewIndex:
			// Opened by hand rather than by an upgrade, so the window is the
			// single most recent release. Dismissal returns to this menu, as
			// every other About sub-dialog does.
			if w, ok := latestWindow(); ok {
				m.openWhatsNew(w, dialogAbout)
			}
			// Same width-change repaint as the Shortcuts and Processes rows:
			// whatsNewWidth is up to whatsNewMaxWidth against About's
			// dialogWidth. The EXIT path already cleared (whatsnew.go), so the
			// debris only ever showed on the way in — which is exactly why it
			// went unnoticed.
			return m, tea.ClearScreen
		case aboutStopDaemonIndex:
			// Stop daemon: route to the shutdown confirm. Enter here only
			// opens the confirm; the confirm itself requires `y` to fire
			// MsgShutdown (see handleConfirmKey). Greyed, and refused, on a
			// connection whose token is not full: the daemon would refuse
			// the shutdown, and the TUI would quit for nothing.
			if !m.destCanAdmin(m.rightsDest()) {
				cmd := m.refuseNoAdmin()
				return m, cmd
			}
			m.dialog = dialogConfirm
			m.confirmKind = confirmKindShutdown
			m.resetConfirmWorktrees()
			m.confirmID = ""
			m.confirmName = ""
			m.dialogCursor = 0
		}
	}
	return m, nil
}

func (m Model) handleDisclaimerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.dialog = dialogNone
		m.dialogCursor = 0
		return m, tea.ClearScreen
	case "enter":
		if m.dialogCursor == 1 {
			// "Don't show again"
			m.cfg.UI.ShowDisclaimer = false
			m.configChanged = true
		}
		m.dialog = dialogNone
		m.dialogCursor = 0
		return m, tea.ClearScreen
	case "left":
		if m.dialogCursor > 0 {
			m.dialogCursor--
		}
	case "right":
		if m.dialogCursor < 1 {
			m.dialogCursor++
		}
	case "tab":
		m.dialogCursor = (m.dialogCursor + 1) % 2
	}
	return m, nil
}

func (m Model) handleSettingsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	fields := settingsFields()
	key := msg.String()

	if m.dialogEdit {
		switch {
		case key == "esc":
			m.dialogEdit = false
			m.dialogInput = ""
		case key == "enter":
			field := fields[m.dialogCursor]
			field.set(&m, m.dialogInput)
			m.dialogEdit = false
			m.dialogInput = ""
			// Pushed after ANY settings commit, not just the two overlay
			// rows: the payload is two ints, so singling out which row was
			// edited buys nothing and risks missing a future row that also
			// wants live application. overlayPolicyCmd is nil when there is
			// no connection (tests), so this never adds a spurious command.
			policyCmd := m.overlayPolicyCmd()
			if field.relayout {
				// Same sequence, and same ordering, as toggleProjectSidebar:
				// resizeTabs FIRST because it is what WRITES pane.Width and
				// tab.CanvasW — resizeAllPanes only reads and ships them, so
				// without it every background tab keeps its pre-edit PTY
				// size. ClearScreen because every column right of the strip
				// shifts in one frame, which is the shift Bubble Tea's cell
				// diff mis-tracks.
				m.resizeTabs()
				return m, tea.Batch(tea.ClearScreen, m.resizeAllPanes(), policyCmd)
			}
			return m, policyCmd
		case key == "backspace":
			if len(m.dialogInput) > 0 {
				m.dialogInput = m.dialogInput[:len(m.dialogInput)-1]
			}
		case m.isAction(key, "pane.paste"):
			return m, m.pasteToDialog()
		default:
			if len(key) == 1 {
				m.dialogInput += key
			}
		}
		return m, nil
	}

	// The list filter gets the key first (never in edit mode, which returned
	// above: there "/" is ordinary input). Its Esc clears the filter, and
	// only an Esc with no filter goes back to About.
	if m.filterKey(msg, (*Model).snapDialogCursor) {
		return m, nil
	}
	// The rows as the filter leaves them; dialogCursor stays a source index.
	view := m.settingsView()

	switch key {
	case "esc":
		m.dialog = dialogAbout
		m.dialogCursor = 0
	case "up", "k":
		m.dialogCursor = moveInView(view, m.dialogCursor, -1)
	case "down", "j":
		m.dialogCursor = moveInView(view, m.dialogCursor, 1)
	case "enter", " ":
		// A filter that matches nothing leaves the cursor on a row that is
		// not on screen; Enter must not act on it.
		if m.filterHides(view, m.dialogCursor) {
			return m, nil
		}
		// The pick is made: back to the whole list, cursor on the chosen row.
		m.listFilter.reset()
		f := fields[m.dialogCursor]
		switch {
		case f.templateSettings:
			return m.openTemplateSettings()
		case f.keysSettings:
			return m.openKeySettings()
		case f.sandboxSettings:
			m.dialog = dialogSandboxSettings
			m.dialogCursor = 0
			m.dialogEdit = false
			// A box of a different height: force a full frame so no Settings
			// border is left painted around it.
			return m, tea.ClearScreen
		case f.submenu:
			m.dialog = dialogNotifySettings
			m.dialogCursor = firstNotifyRow(notifySettingsRows())
			// Reset on the way IN as well as on Esc: Esc is not the only exit,
			// and any other left a stale origin for the next open — the same
			// reason the Shortcuts cursor is reset at both ends.
			m.notifyScroll = 0
			// The taller box's rows land on cells the frame diff considers
			// unchanged, so without this the shorter Settings box stays
			// painted around it — the rule the Shortcuts row already follows.
			return m, tea.ClearScreen
		case f.isBool:
			f.set(&m, "")
		default:
			m.dialogEdit = true
			m.dialogInput = f.get(&m)
		}
	}
	return m, nil
}

func (m Model) handleShortcutsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The filter gets the key first: its Esc clears the filter, and only an
	// Esc with no filter goes back to About.
	if m.filterKey(msg, (*Model).snapShortcutsCursor) {
		return m, nil
	}
	// The rows as the filter leaves them; the cursor stays a source index.
	view := m.shortcutsView()
	page := m.shortcutsVisibleRows()
	switch msg.String() {
	case "esc":
		m.dialog = dialogAbout
		m.dialogCursor = 0
		// Reset so re-opening starts at the top rather than wherever the last
		// visit left off — the list is reference material, not a work queue.
		m.shortcutsCursor, m.shortcutsScroll = 0, 0
		// The same size change as the way in, in reverse: the 100-column box
		// is replaced by the 60-column one, and the wide box's border columns
		// are outside the narrow one entirely, so nothing repaints them.
		return m, tea.ClearScreen
	case "up", "k", "ctrl+p":
		m.shortcutsCursor = moveInView(view, m.shortcutsCursor, -1)
		m.syncShortcutsScroll()
	case "down", "j", "ctrl+n":
		m.shortcutsCursor = moveInView(view, m.shortcutsCursor, 1)
		m.syncShortcutsScroll()
	case "pgup":
		m.shortcutsCursor = moveInView(view, m.shortcutsCursor, -page)
		m.syncShortcutsScroll()
	case "pgdown":
		m.shortcutsCursor = moveInView(view, m.shortcutsCursor, page)
		m.syncShortcutsScroll()
	case "home", "g":
		m.shortcutsCursor = edgeInView(view, m.shortcutsCursor, false)
		m.syncShortcutsScroll()
	case "end", "G":
		m.shortcutsCursor = edgeInView(view, m.shortcutsCursor, true)
		m.syncShortcutsScroll()
	}
	return m, nil
}

// shortcutsView is the shortcut rows that match the shared filter
// (listfilter.go), as source indices into shortcutsList. A row is matched on
// its description first and its chord second, so typing what a key DOES ranks
// ahead of typing a letter that happens to be in a chord.
func (m Model) shortcutsView() []int {
	list := shortcutsList(&m)
	return filterIndices(len(list), m.filterQueryFor(scopeShortcuts), func(i int) string {
		return list[i].desc + " " + list[i].key
	})
}

// snapShortcutsCursor puts the cursor on a row the filter still shows.
func (m *Model) snapShortcutsCursor(changed bool) {
	m.shortcutsCursor = snapToView(m.shortcutsView(), m.shortcutsCursor, changed)
	if changed {
		m.shortcutsScroll = 0
	}
	m.syncShortcutsScroll()
}

func (m Model) handleConfirmKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case " ", "space", "w":
		// Both spellings, because Bubble Tea v2 reports the space key as
		// "space" while a pasted or synthesised one can arrive as " " — the
		// same pair the settings dialog matches.
		//
		// Toggles the "also delete the worktree" row. A no-op when the dialog
		// offers none, so the other confirm kinds are unaffected — and space
		// rather than a letter because it is what a checkbox answers to, with
		// `w` as the discoverable alias the footer names.
		//
		// Deliberately NOT a second key that also confirms: arming and
		// confirming must stay two separate keystrokes, or the toggle is no
		// safer than a plain destructive default.
		if len(m.confirmWorktrees) > 0 {
			m.toggleConfirmRow()
		}
		return m, nil
	case "up", "down":
		// The cursor over the worktree and branch rows. Inert for every
		// confirm that offers no worktree.
		if len(m.confirmWorktrees) > 0 {
			if msg.String() == "up" {
				m.moveConfirmRow(-1)
			} else {
				m.moveConfirmRow(1)
			}
		}
		return m, nil
	case "pgup", "pgdown":
		if len(m.confirmWorktrees) > 0 {
			if msg.String() == "pgup" {
				m.scrollConfirmFiles(-1)
			} else {
				m.scrollConfirmFiles(1)
			}
		}
		return m, nil
	case "left", "right":
		if len(m.confirmWorktrees) > 1 {
			if msg.String() == "left" {
				m.moveConfirmFocus(-1)
			} else {
				m.moveConfirmFocus(1)
			}
		}
		return m, nil
	case "esc", "n":
		// Cleared on EVERY route out, including the branches below that return
		// early to another dialog. These fields outlive the dialog, and an
		// inherited arm is a deletion the next close never offered.
		m.resetConfirmWorktrees()
		// Return to appropriate dialog based on confirm kind
		if m.confirmKind == confirmKindAgentWT {
			m.dialog = dialogAgentWorktrees
			return m, tea.ClearScreen
		}
		if m.confirmKind == "instance" {
			m.dialog = dialogCreatePane
			m.createPaneStep = 2
			m.dialogCursor = 0
			return m, nil
		}
		if m.confirmKind == confirmKindShutdown {
			// Back to the About (root) menu where Stop daemon was triggered,
			// cursor restored to that row.
			m.dialog = dialogAbout
			m.dialogCursor = aboutStopDaemonIndex
			return m, nil
		}
		if m.confirmKind == confirmKindKillProcess {
			// Back to the process list, matching this kind's ACCEPT path. The
			// removed version returned to dialogNone here while its accept
			// path went elsewhere, so cancelling dumped the user out of the
			// dialog they were working in.
			m.dialog = dialogProcesses
			return m, nil
		}
		if m.confirmKind == confirmKindApplyUpdate {
			// Back to where the press came from — the About menu with the
			// cursor on the update row when the user is still there, otherwise
			// the panes, because this confirm can open by itself. The detail
			// line describes ONE answer from the daemon, so it must not
			// outlive this dialog and reappear on an unrelated later confirm.
			m.dialog = m.applyConfirmReturn
			m.dialogCursor = 0
			if m.dialog == dialogAbout {
				m.dialogCursor = aboutUpdateIndex
			}
			m.confirmDetail = ""
			return m, tea.ClearScreen
		}
		m.dialog = dialogNone
		if m.confirmKind == confirmKindUpgradeDest {
			// Declining leaves the host parked — the row keeps saying what is
			// wrong — and does NOT mark it installed, so a later reconnect may
			// ask again. What it must not do is swallow the rest of the queue:
			// a client update leaves every configured host stale at once, and
			// dismissing the first would otherwise hide the others entirely.
			m.confirmDetail = ""
			m.promptNextUpgrade()
		}
		return m, nil
	case "enter", "y":
		// A cleanup in a repository whose record may miss items takes `y`
		// only. Checked BEFORE the reset below, or a refused Enter would drop
		// the arm the user set:
		// the `y` is the acknowledgment the daemon asks for.
		if m.agentWTUncertainOpen() && msg.String() != "y" {
			return m, nil
		}
		// A ticked worktree is removed only once its file list is on screen:
		// git status on a large repository takes seconds, and that window is
		// the ordinary case. And only when the files were READ: a timeout or
		// an error loads the row with a reason, which is no file list — an
		// armed tick is not consent to lose files nobody was shown. The row
		// then says so; unticking it closes and keeps the worktree.
		if m.confirmRemoveWorktree && !m.agentWTBranchEntry() && !m.confirmWorktreesInspected() {
			return m, nil
		}
		kind := m.confirmKind
		id := m.confirmID
		// Read BEFORE the reset below, like every other value this branch
		// carries into its command.
		removeWorktree := m.confirmRemoveWorktree
		deleteBranch, confirmedBranches := m.confirmBranchSelection()
		if !removeWorktree {
			deleteBranch, confirmedBranches = false, nil
		}
		m.resetConfirmWorktrees()
		if kind == confirmKindAgentWT {
			return m.sendAgentWTAct(removeWorktree, deleteBranch, confirmedBranches)
		}
		if kind == confirmKindArchivePane {
			return m.sendArchivePane()
		}

		// Stop-daemon requires explicit `y` — Enter is the universal
		// select/commit key across every menu and toggle, so accepting it
		// here would let finger-memory Enter (these dialogs are keyboard-only)
		// kill the daemon + SIGHUP every pane child. `y` is a deliberate
		// keystroke a user does not press accidentally.
		if kind == confirmKindShutdown && msg.String() != "y" {
			return m, nil
		}

		// Stopping a process requires explicit `y` for the same reason:
		// Enter is the commit key everywhere else, and this dialog is reached
		// from a list the user is scrolling. It kills a process tree on the
		// daemon's machine, which is not something a reflex should do.
		if kind == confirmKindKillProcess {
			if msg.String() != "y" {
				return m, nil
			}
			// Back to the list, not to nothing: the user is mid-diagnosis and
			// the outcome renders as a line in that dialog. The removed
			// version's Esc path disagreed with its own accept path here.
			m.dialog = dialogProcesses
			// Kill is admin-class: refused for a token that is not full,
			// against the destination of the pane the process runs under.
			if !m.destCanAdmin(m.destOfPane(m.confirmID)) {
				// Said in the dialog it returns to, as the first-line gate
				// does: the status-bar flash is hidden behind it.
				m.proc.notice = noAdminFlash
				cmd := m.refuseNoAdmin()
				return m, cmd
			}
			return m, m.sendKillProcess()
		}

		// Upgrade a host: the same push `quil remote setup` performs, run from
		// inside the tool so the user never leaves it for a shell.
		//
		// Requires explicit `y` for the reason shutdown does, and more so here:
		// this dialog opens BY ITSELF at launch, so it can be on screen when
		// the user's hands are already moving. Enter is the universal commit
		// key, and accepting it would let one reflex restart a remote daemon and
		// kill whatever was running in its panes.
		if kind == confirmKindUpgradeDest {
			if msg.String() != "y" {
				return m, nil
			}
			m.dialog = dialogNone
			m.confirmDetail = ""
			// The once-per-host guard is shared with the New Project dialog's
			// offer: a daemon still reporting the old version after an upgrade
			// did not restart, and pushing the same archive again cannot change
			// that — install, retry, same error, install.
			if m.installedDests == nil {
				m.installedDests = map[string]bool{}
			}
			m.installedDests[id] = true
			// Claim the completion BEFORE starting the install, or
			// destInstalledMsg arrives matching nothing and is dropped — which
			// leaves the host with its daemon stopped by the push and no dial
			// to start a new one. See Model.upgradingDests.
			if m.upgradingDests == nil {
				m.upgradingDests = map[string]bool{}
			}
			m.upgradingDests[id] = true
			if p := m.projectForDest(id); p != nil && p.Offline != nil {
				p.Offline.Detail = "upgrading — the daemon on that host restarts…"
			}
			return m, m.installDest(id)
		}

		// Stop-daemon: fire MsgShutdown and quit the TUI. The daemon's
		// MsgShutdown handler writes the final snapshot in its stop defers,
		// and panes respawn from that snapshot on next launch. Send is
		// performed synchronously (not via tea.Batch which gives no
		// ordering guarantee) so the message lands BEFORE tea.Quit returns
		// control to cmd/quil/main.go where `defer client.Close()` would
		// otherwise close the socket out from under the in-flight write.
		// One-shot ~150-byte write to a local Unix socket — no UI-thread
		// concern. Send errors are logged but do not block the quit; the
		// user explicitly asked to stop, the TUI exits either way.
		if kind == confirmKindShutdown {
			m.dialog = dialogNone
			// Second line behind the greyed About row: no shutdown is sent
			// and the TUI does not quit when the token cannot stop it.
			if !m.destCanAdmin(m.rightsDest()) {
				cmd := m.refuseNoAdmin()
				return m, cmd
			}
			if m.client != nil {
				req, _ := ipc.NewMessage(ipc.MsgShutdown, nil)
				if sendErr := m.client.Send(req); sendErr != nil {
					log.Printf("stop daemon: send shutdown: %v", sendErr)
				}
			}
			return m, tea.Quit
		}

		// Restart-pane: fire the same request the MCP restart_pane tool
		// uses — the daemon kills the old PTY and respawns with the
		// plugin's resume strategy (AI panes resume their session). Sent
		// synchronously like MsgShutdown above; the listener logs the
		// daemon's MsgRestartPaneResp.
		if kind == confirmKindRestartPane {
			m.dialog = dialogNone
			// The link can go down while the confirm is open.
			if dest := m.destOfPane(id); m.destRefusal(dest) != "" {
				cmd := m.refuseDest(dest)
				return m, cmd
			}
			if m.client != nil {
				req, reqErr := ipc.NewMessage(ipc.MsgRestartPaneReq, ipc.RestartPaneReqPayload{PaneID: id})
				if reqErr != nil {
					log.Printf("restart pane %s: marshal: %v", id, reqErr)
					return m, nil
				}
				if sendErr := m.sendForPane(id, req); sendErr != nil {
					log.Printf("restart pane %s: send: %v", id, sendErr)
				}
			}
			return m, nil
		}

		// Apply-update: quit the TUI with the apply intent set; main.go
		// performs verify → swap → respawn after the program exits (the
		// terminal must be released before the wrapper respawn).
		//
		// Requires explicit `y` for the reason shutdown does, and for one more:
		// this confirm is opened by the daemon's answer to a stage request, so
		// it can arrive a whole download after the keypress that asked for it,
		// onto a user who has gone back to typing in a pane.
		if kind == confirmKindApplyUpdate {
			if msg.String() != "y" {
				return m, nil
			}
			m.dialog = dialogNone
			m.confirmDetail = ""
			m.applyUpdateOnExit = true
			return m, tea.Quit
		}

		// Destroy-project: fires MsgDestroyProject at the OWNING daemon —
		// resolved here, not inside confirmDestroyProject, for the same
		// reason the pane/tab dest is resolved below rather than closed over:
		// a broadcast between opening the confirm and accepting it could have
		// pruned the project. sendForDest, not a raw Origin assignment — see
		// its doc comment on why an unstamped local send would be wrong the
		// moment a remote project is active.
		if kind == confirmKindDisconnectHost {
			m.dialog = dialogNone
			// confirmID carries the DEST here, not a project id: disconnecting
			// takes every project on that machine, so the one that happened to
			// be right-clicked is not the target.
			if !m.disconnectDest(id) {
				m.setErrorFlash(noDisconnectHomeFlash)
				return m, tea.Batch(tea.ClearScreen, m.flashCmd())
			}
			log.Printf("disconnected host %q", id)
			// A group rename that host never settled may have been put back
			// (leaveGroupRenames); the file follows the view.
			return m, tea.Batch(tea.ClearScreen, m.saveGroupsCmd())
		}

		if kind == confirmKindDestroyProject {
			m.dialog = dialogNone
			if m.client != nil {
				if !m.projectActionable(m.projectByID(id)) {
					log.Printf("destroy project %s: refused, its host is offline", id)
					return m, nil
				}
				if dest := m.destOfProject(id); m.destRefusal(dest) != "" {
					cmd := m.refuseDest(dest)
					return m, cmd
				}
				req, reqErr := ipc.NewMessage(ipc.MsgDestroyProject, ipc.DestroyProjectPayload{ProjectID: id})
				if reqErr != nil {
					log.Printf("destroy project %s: marshal: %v", id, reqErr)
					return m, nil
				}
				dest := m.destOfProject(id)
				// Logged on success too. A destroy that appears not to happen
				// is ambiguous from outside — the daemon cannot be left with
				// no project, so destroying the last one on a host bootstraps
				// a fresh "Default" that looks exactly like a delete which did
				// nothing. This line is what separates the two afterwards.
				if sendErr := m.sendForDest(dest, req); sendErr != nil {
					log.Printf("destroy project %s on dest %q: send: %v", id, dest, sendErr)
				} else {
					log.Printf("destroy project %s on dest %q: sent", id, dest)
				}
			}
			return m, nil
		}

		// Handle instance deletion locally (no IPC needed)
		if kind == "instance" {
			if !m.deleteInstance(m.selectedPlugin, id) {
				m.dialog = dialogCreatePane
				m.createPaneStep = 2
				m.dialogCursor = 0
				return m, m.flashCmd()
			}
			m.dialog = dialogCreatePane
			m.createPaneStep = 2
			m.dialogCursor = 0
			return m, nil
		}

		m.dialog = dialogNone
		// The dest is resolved HERE, on the Update goroutine, rather than
		// inside the command: the confirm is what named the target, and by the
		// time the command runs a broadcast may already have pruned it.
		var dest string
		switch kind {
		case "pane":
			dest = m.destOfPane(id)
			if m.closeRequested == nil {
				m.closeRequested = make(map[string]bool)
			}
			m.closeRequested[closeKey(dest, id)] = true
		case "tab":
			dest = m.destOfTab(id)
		}
		// The link can go down while the confirm is open: the destroy would
		// go into the dead conn and the pane or tab would stay.
		if m.destRefusal(dest) != "" {
			delete(m.closeRequested, closeKey(dest, id))
			cmd := m.refuseDest(dest)
			return m, cmd
		}
		return m, func() tea.Msg {
			switch kind {
			case "pane":
				req, _ := ipc.NewMessage(ipc.MsgDestroyPane, ipc.DestroyPanePayload{
					PaneID: id,
					// The only field on this wire that deletes a directory. It
					// is a bool: the daemon re-derives WHICH worktree from its
					// own ownership record, so nothing here names a path.
					RemoveWorktree: removeWorktree,
					// Bools again, and branch names the daemon only CHECKS:
					// it deletes the branch it reads from git, and only when
					// that name is one this dialog showed.
					DeleteBranch:  deleteBranch,
					Confirmations: confirmedBranches,
				})
				m.sendForDest(dest, req)
			case "tab":
				req, _ := ipc.NewMessage(ipc.MsgDestroyTab, ipc.DestroyTabPayload{
					TabID:          id,
					RemoveWorktree: removeWorktree,
					DeleteBranch:   deleteBranch,
					Confirmations:  confirmedBranches,
				})
				m.sendForDest(dest, req)
			}
			return nil
		}
	}
	return m, nil
}

// handleGitRepoPickKey drives the Alt+G / Alt+H multi-repo picker: a plain
// list of git repos found near the active pane's CWD. Enter opens the overlay
// for the highlighted repo, running whichever tool opened the picker
// (m.repoPickPlugin); Esc cancels.
func (m Model) handleGitRepoPickKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The list filter gets the key first: its Esc clears the filter, and only
	// an Esc with no filter cancels the picker.
	if m.filterKey(msg, (*Model).snapDialogCursor) {
		return m, nil
	}
	// The repos as the filter leaves them; dialogCursor stays a source index.
	view := m.repoPickView()
	key := msg.String()
	switch key {
	case "esc":
		m.dialog = dialogNone
		m.repoPickCandidates = nil
		m.repoPickPlugin = ""
		return m, tea.ClearScreen
	case "up", "k":
		m.dialogCursor = moveInView(view, m.dialogCursor, -1)
		return m, nil
	case "down", "j":
		m.dialogCursor = moveInView(view, m.dialogCursor, 1)
		return m, nil
	case "pgup":
		m.dialogCursor = moveInView(view, m.dialogCursor, -listPageRows)
		return m, nil
	case "pgdown":
		m.dialogCursor = moveInView(view, m.dialogCursor, listPageRows)
		return m, nil
	case "home":
		m.dialogCursor = edgeInView(view, m.dialogCursor, false)
		return m, nil
	case "end":
		m.dialogCursor = edgeInView(view, m.dialogCursor, true)
		return m, nil
	case "enter":
		// posInView also refuses a filter that matches nothing.
		if m.dialogCursor >= len(m.repoPickCandidates) || m.filterHides(view, m.dialogCursor) {
			return m, nil
		}
		repo := m.repoPickCandidates[m.dialogCursor]
		pick := m.repoPickPlugin
		m.dialog = dialogNone
		m.repoPickCandidates = nil
		m.repoPickPlugin = ""
		tab := m.activeTabModel()
		if tab == nil {
			return m, tea.ClearScreen
		}
		// createOverlay uses a pointer receiver so it mutates m directly
		// (Go takes &m on a value-receiver local variable). The returned m
		// reflects all mutations including pendingOverlayShow.
		return m, tea.Batch(tea.ClearScreen, m.createOverlay(tab, repo, pick))
	}
	return m, nil
}

// --- Rendering ---

func (m Model) renderDialog() string {
	// Determine dialog width: plugin-specific for instance screens only
	width := dialogWidth
	if m.dialog == dialogTOMLEditor {
		width = 74
	} else if m.dialog == dialogShortcuts {
		width = shortcutsDialogWidth
	} else if m.selectedPlugin != "" && (m.dialog == dialogInstanceForm || (m.dialog == dialogCreatePane && m.createPaneStep == 2)) {
		if p := m.pluginRegistry.Get(m.selectedPlugin); p != nil && p.Display.DialogWidth > 0 {
			width = p.Display.DialogWidth
		}
	}

	var content string

	switch m.dialog {
	case dialogAbout:
		content = m.renderAboutDialog()
	case dialogSettings:
		content = m.renderSettingsDialog()
	case dialogNotifySettings:
		content = m.renderNotifySettingsDialog()
	case dialogSandboxSettings:
		content = m.renderSandboxSettingsDialog()
	case dialogKeySettings:
		content = m.renderKeySettingsDialog()
	case dialogNewTemplate:
		content = m.renderTemplateDialog()
	case dialogShortcuts:
		content = m.renderShortcutsDialog()
	case dialogConfirm:
		content = m.renderConfirmDialog()
	case dialogAgentWorktrees:
		content = m.renderAgentWTDialog()
	case dialogArchive:
		content = m.renderArchiveDialog()
	case dialogCreatePane:
		content = m.renderCreatePaneDialog()
		// Auto-fit so plugin rows never wrap — e.g. a greyed entry that
		// appends a homepage URL can exceed the default width. Padding(1,2)
		// costs 4 cells; +2 margin guards reflow's long-token edge case.
		if w := maxContentLineWidth(content) + 6; w > width {
			width = w
		}
	case dialogCreatePaneSetup:
		width = m.setupDialogWidth() // grows to fit the longest toggle label
		content = m.renderCreatePaneSetupDialog()
	case dialogPluginError:
		content = m.renderPluginErrorDialog()
	case dialogInstanceForm:
		content = m.renderInstanceFormDialog()
	case dialogPlugins:
		content = m.renderPluginsDialog()
	case dialogTOMLEditor:
		// Rendered in View() as full-screen, not here
	case dialogDisclaimer:
		width = disclaimerWidth
		content = m.renderDisclaimerDialog()
	case dialogProcesses:
		width = processesDialogWidth
		content = m.renderProcessesDialog()
	case dialogGitRepoPick:
		width = gitRepoPickWidth
		content = m.renderGitRepoPickDialog()
	case dialogCommandHistory:
		width = historyDialogWidth
		content = m.renderCommandHistory()
	case dialogUpdateNotice:
		width = dialogWidth
		content = m.renderUpdateNoticeDialog()
	case dialogWhatsNew:
		width = whatsNewWidth(m.lastWidth)
		content = m.renderWhatsNewDialog()
	case dialogCommandPalette:
		width = paletteWidth
		content = renderCommandPalette(m)
	case dialogProjectNew, dialogProjectRename:
		content = m.renderProjectDialog()
	case dialogProjectPick:
		width = projectPickWidth
		content = m.renderProjectPickDialog()
	case dialogTabPick:
		width = tabPickWidth
		content = m.renderTabPickDialog()
	case dialogGroupName:
		width = groupNameDialogWidth
		content = m.renderGroupNameDialog()
	}

	// Never render wider than the terminal (border adds +2 outside Width).
	if m.width > 2 && width > m.width-2 {
		width = m.width - 2
	}

	box := dialogBorder.Width(width).Render(content)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}

// maxContentLineWidth returns the widest visible line in content (ANSI-aware),
// used to auto-size a dialog box to its content.
func maxContentLineWidth(content string) int {
	max := 0
	for _, line := range strings.Split(content, "\n") {
		if w := lipgloss.Width(line); w > max {
			max = w
		}
	}
	return max
}

func (m Model) renderAboutDialog() string {
	var b strings.Builder

	title := dialogTitle.Render("Quil v" + m.version)
	link := dialogSubtle.Render("github.com/artyomsv/quil")

	b.WriteString(lipgloss.PlaceHorizontal(dialogWidth, lipgloss.Center, title))
	b.WriteByte('\n')
	b.WriteString(lipgloss.PlaceHorizontal(dialogWidth, lipgloss.Center, link))
	b.WriteString("\n\n")

	items := []string{
		"Settings",
		"Shortcuts",
		"Plugins",
		"Processes",
		"View client log",
		"View daemon log",
		"View MCP logs",
		aboutUpdateLabel(m.activeUpdateInfo(), m.version, m.remoteModeFor(m.activeDest())),
		"What's New",
		"Stop daemon",
	}
	// Stop daemon is greyed (not hidden) for a token that cannot stop it.
	noAdmin := !m.destCanAdmin(m.rightsDest())
	for i, item := range items {
		cursor := "  "
		style := dialogNormal
		if i == aboutStopDaemonIndex && noAdmin {
			style = dialogSubtle
		}
		if i == m.dialogCursor {
			cursor = "> "
			style = dialogSelected
		}
		b.WriteString(cursor + style.Render(item) + "\n")
	}

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render("Esc close"))

	return b.String()
}

func (m Model) renderDisclaimerDialog() string {
	var b strings.Builder
	w := disclaimerWidth

	// Title
	title := dialogTitle.Render("Welcome to Quil v" + m.version)
	b.WriteString(lipgloss.PlaceHorizontal(w, lipgloss.Center, title))
	b.WriteString("\n\n")

	// Random tip
	tip := disclaimerTips[m.disclaimerTipIdx]
	b.WriteString(dialogSelected.Render("  Tip: " + tip.title))
	b.WriteByte('\n')
	for _, item := range tip.items {
		b.WriteString(dialogNormal.Render("    - " + item))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')

	// Separator
	b.WriteString(dialogSubtle.Render("  " + strings.Repeat("-", w-4)))
	b.WriteByte('\n')

	// Buttons
	okLabel := "  OK  "
	dontShowLabel := "  Don't show again  "
	if m.dialogCursor == 0 {
		okLabel = dialogSelected.Render("[" + okLabel + "]")
		dontShowLabel = dialogSubtle.Render(" " + dontShowLabel + " ")
	} else {
		okLabel = dialogSubtle.Render(" " + okLabel + " ")
		dontShowLabel = dialogSelected.Render("[" + dontShowLabel + "]")
	}
	buttons := okLabel + "    " + dontShowLabel
	b.WriteString(lipgloss.PlaceHorizontal(w, lipgloss.Center, buttons))
	b.WriteByte('\n')

	// Hint
	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render("  Tab/Arrows navigate   Enter select   Esc close"))

	return b.String()
}

func (m Model) renderSettingsDialog() string {
	var b strings.Builder

	b.WriteString(dialogTitle.Render("Settings"))
	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render("  some changes persist to config.toml"))
	b.WriteString("\n\n")

	fields := settingsFields()
	// The rows as the list filter leaves them; dialogCursor is a source index.
	view := m.settingsView()
	filtering := m.filterActiveFor(scopeSettings)
	visible := max(1, m.height-13)
	start, end := historyWindow(len(view), viewPos(view, m.dialogCursor), 0, visible)
	row := func(i int) string {
		f := fields[i]
		cursor := "  "
		labelStyle := dialogLabelStyle
		if i == m.dialogCursor {
			cursor = "> "
			labelStyle = labelStyle.Foreground(lipgloss.Color("230")).Bold(true)
		}

		val := f.get(&m)
		var valRendered string
		if m.dialogEdit && i == m.dialogCursor {
			valRendered = dialogEditStyle.Render(m.dialogInput + "│")
		} else {
			valRendered = dialogValStyle.Render(val)
		}

		return cursor + labelStyle.Render(f.label) + valRendered + "\n"
	}
	shownLines := 0
	for pos := start; pos < end; pos++ {
		r := row(view[pos])
		shownLines += strings.Count(r, "\n")
		b.WriteString(r)
	}
	// Rows a filter hid are padded back, so narrowing the list does not
	// resize the box. Counted in LINES, not rows: a long value wraps, so a
	// row can be taller than one line.
	settingsInner := dialogInnerWidth(m.width, dialogWidth)
	fullLines := shownLines
	if filtering {
		fullLines = 0
		fs, fe := historyWindow(len(fields), m.dialogCursor, 0, visible)
		for i := fs; i < fe; i++ {
			fullLines += strings.Count(row(i), "\n")
		}
	}
	writeFilterPad(&b, shownLines, fullLines, m.listFilter, filtering && end == start, "  ", settingsInner-2)

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render("  Update check/auto-download apply on next daemon restart"))
	b.WriteByte('\n')
	// Not "applies to new panes": nothing re-applies the depth to the running
	// process, and settingsFields' own doc states live re-application is
	// deliberately not done here. Saying otherwise would describe behaviour the
	// dialog does not have.
	b.WriteString(dialogSubtle.Render("  Scrollback depth applies on next launch"))
	b.WriteByte('\n')
	hint := m.filterFooter(scopeSettings, "↑↓ navigate  Enter edit  / filter  Esc back", settingsInner)
	b.WriteString(dialogSubtle.Render(hint))

	return b.String()
}

// shortcutsChromeRows is every row the Shortcuts modal spends outside the list:
// the rounded border (2), dialogBorder's Padding(1,2) top and bottom (2), the
// title, the blank row under it, the blank row above the footer, the footer,
// and one spare so the centered box never sits flush against the terminal edge.
const shortcutsChromeRows = 8

// shortcutsDialogWidth runs wider than the standard 60. dialogKeyStyle is a
// fixed dialogKeyColWidth cells, so at 60 a description gets 32 — and eight
// entries already exceeded that, including "Command palette (fuzzy-find any
// action)" and the Tab → PTY note. Each wrapped onto a second line, which is
// why counting ENTRIES against the height budget under-counted the box and let
// it overflow even after a window was added. One entry must be one line for
// the row arithmetic to mean anything.
//
// 100, not the 74 that was enough for the bindings alone: the conflict rows
// carry a sentence, not a label — kind, chord, winner, loser and consequence —
// and 74 cut every one of them mid-clause ("duplicate binding: \"ctrl+w\"
// resolves to pan…"), which is the half of the message that says what to do.
// The longest one the registry can produce runs ~88 cells; a conflict row
// spends nothing on the key column (shortcutsFullRowWidth), so at 100 it gets
// 90 and that sentence lands whole. It also takes the ordinary description
// budget from 44 — exactly the longest label, i.e. no headroom at all — to 70.
// 100 is the width historyDialogWidth already uses for the same reason.
const shortcutsDialogWidth = 100

// shortcutsRowIndent is the two spaces every shortcut row starts with.
const shortcutsRowIndent = 2

// shortcutsDescWidth is what is left for the description after the box chrome,
// the row indent and the fixed-width key column — at the width the box ACTUALLY
// gets, which on a narrow terminal is not the preferred one.
//
// It goes through dialogInnerWidth for the reason that helper exists: renderDialog
// clamps the box to m.width-2, and a budget derived from the preferred 74 keeps
// truncating to a width the box no longer has. The rows then wrap, and the height
// arithmetic that counts one line per entry under-counts — which is the overflow
// the window was added to fix, returning below 76 columns. Measured at 40: nine
// rows past the bottom edge.
func (m Model) shortcutsDescWidth() int {
	if w := dialogInnerWidth(m.width, shortcutsDialogWidth) - shortcutsRowIndent - dialogKeyColWidth; w > 1 {
		return w
	}
	return 1
}

// shortcutsFullRowWidth is the budget for a row that has no key half — the
// conflict warnings, whose "key" is a bare "!". Spending dialogKeyColWidth on
// one exclamation mark cost those rows 22 of the cells their message needed,
// and they are the only rows in this dialog whose text a user cannot get any
// other way: a binding row that truncates still shows its chord and its label,
// a truncated conflict shows neither the winner nor the consequence.
func (m Model) shortcutsFullRowWidth() int {
	if w := dialogInnerWidth(m.width, shortcutsDialogWidth) - shortcutsRowIndent; w > 1 {
		return w
	}
	return 1
}

// shortcutsMinRows is 1 for the reason historyMinRows is: renderDialog's
// lipgloss.Place does NOT clip, so any floor above the height actually
// available manufactures the overflow it looks like it prevents.
const shortcutsMinRows = 1

// shortcutsVisibleRows is how many shortcut lines fit at the current terminal
// height. The list is the only element that can give, so it absorbs a short
// terminal rather than pushing the footer off-screen.
func (m Model) shortcutsVisibleRows() int {
	if avail := m.height - shortcutsChromeRows; avail > shortcutsMinRows {
		return avail
	}
	return shortcutsMinRows
}

// syncShortcutsScroll stores the origin shortcutsWindow would pick. Called
// after every cursor move.
//
// The window is over the VIEW (shortcutsView): a filtered list scrolls over
// the rows it shows.
func (m *Model) syncShortcutsScroll() {
	view := m.shortcutsView()
	m.shortcutsScroll, _ = historyWindow(
		len(view), viewPos(view, m.shortcutsCursor), m.shortcutsScroll, m.shortcutsVisibleRows())
}

// renderShortcutsDialog draws one window of the shortcut list.
//
// It used to write every row unconditionally — 60-odd of them once the project
// bindings were added — and lipgloss.Place does not clip, so on any terminal
// shorter than the list the box was drawn past the bottom edge. What fell off
// was the footer and, worse, whichever rows the user opened the dialog to find:
// the newest entries are appended last, so a shortcut was unreachable in exactly
// the release that introduced it.
func (m Model) renderShortcutsDialog() string {
	var b strings.Builder

	list := shortcutsList(&m)
	visible := m.shortcutsVisibleRows()
	// historyWindow rather than a second implementation: it already re-derives
	// the origin from the cursor and clamps to the end of a shrunken list, in
	// that order, and render must not depend on Update having run — a
	// WindowSizeMsg can change the row budget between them.
	view := m.shortcutsView()
	filtering := m.filterActiveFor(scopeShortcuts)
	start, end := historyWindow(len(view), viewPos(view, m.shortcutsCursor), m.shortcutsScroll, visible)

	b.WriteString(dialogTitle.Render("Shortcuts"))
	b.WriteString("\n\n")

	desc := m.shortcutsDescWidth()
	full := m.shortcutsFullRowWidth()
	indent := strings.Repeat(" ", shortcutsRowIndent)
	for pos := start; pos < end; pos++ {
		src := view[pos]
		s := list[src]
		// The cursor row is marked "> ", the way the About menu, the palette
		// and every other list in Quil mark theirs. Without it the arrow keys
		// had no visible effect at all until the cursor reached the window's
		// edge and the whole list slid by one — which reads as a scroll with no
		// selection rather than as a cursor.
		//
		// The marker REPLACES the indent rather than being prepended to it: the
		// indent is the row's whole left margin, and adding two more cells
		// would push the cursor row's key column out of line with every other
		// row's and overflow the width budget the truncations below spend.
		lead := indent
		if src == m.shortcutsCursor {
			// padOrTrunc, not truncateToWidth: that helper cuts but never PADS,
			// so it holds the key column in line only because "> " happens to
			// be exactly shortcutsRowIndent cells wide today. Raise the
			// constant and the cursor row's key column would shift left — the
			// precise misalignment this comment claims to prevent.
			lead = padOrTrunc("> ", shortcutsRowIndent)
		}
		// A conflict row is one sentence, not a key/label pair — it takes the
		// whole inner width, marker included, and is red because it reports
		// something the user has to go and fix.
		if s.full {
			b.WriteString(lead)
			b.WriteString(dialogErrorStyle.Render(truncateToWidth(s.key+" "+s.desc, full)))
			b.WriteByte('\n')
			continue
		}
		// At the preferred width this truncation is a guard — every current
		// description fits — but on a narrower terminal it is the mechanism, and
		// that is why the budget has to be the box's real one. Either way a row
		// that wraps breaks the height arithmetic, which counts one line per
		// entry; that is the failure this dialog already had.
		// The key half is truncated too, and lipgloss.Width is why: dialogKeyStyle
		// is Width(dialogKeyColWidth), which PADS a short value and does nothing
		// at all to a long one. A legal chord list overflows it by honest typo —
		// `rename_pane = "alt+f2,alt+shift+r,alt+shift+q,ctrl+alt+shift+f4"`
		// renders 42 lines against a height of 40 at 100x40, wrapping one entry
		// across three and breaking the one-row-one-line arithmetic this whole
		// dialog is built on. (Escapes are handled at the parser — see
		// keymap.ParseChord — because truncateToWidth is ANSI-aware and would
		// carry one through intact.)
		// The cursor row's description is bright rather than reverse-video: a
		// full-width highlight on a 100-column box is a bar across the screen,
		// and the marker already says which row it is. Same pairing the About
		// menu uses (marker + dialogSelected).
		valStyle := dialogValStyle
		if src == m.shortcutsCursor {
			valStyle = dialogSelected
		}
		b.WriteString(fmt.Sprintf("%s%s%s\n",
			lead,
			dialogKeyStyle.Render(truncateToWidth(s.key, dialogKeyColWidth)),
			valStyle.Render(truncateToWidth(s.desc, desc))))
	}
	// Rows a filter hid are padded back, so narrowing the list does not resize
	// the box; the first of them says so when the query matched nothing.
	height := len(list)
	if height > visible {
		height = visible
	}
	for n := end - start; n < height; n++ {
		if n == 0 && filtering && m.listFilter.query != "" {
			b.WriteString(indent + dialogSubtle.Render(filterNotFound(m.listFilter.query, full)))
		}
		b.WriteByte('\n')
	}

	b.WriteByte('\n')
	inner := dialogInnerWidth(m.width, shortcutsDialogWidth)
	if filtering {
		footer := m.listFilter.line(inner)
		if len(view) > 0 {
			footer += fmt.Sprintf(" · %d/%d", viewPos(view, m.shortcutsCursor)+1, len(view))
		}
		b.WriteString(dialogSubtle.Render(truncateToWidth(footer, inner)))
		return b.String()
	}
	footer := "/ filter · Esc back"
	// Say so when there is more, and where you are — otherwise a clipped list
	// is indistinguishable from a complete one, which is the state this dialog
	// was already in.
	if len(list) > visible {
		footer = fmt.Sprintf("↑↓ scroll · / filter · %d-%d of %d · Esc back", start+1, end, len(list))
		if lipgloss.Width(footer) > inner {
			// A shorter FORM rather than a cut, because the tail is the half
			// that says how to leave. At minTermWidth the full one is a cell
			// too wide and reflows onto a second line — which costs a row the
			// height budget already spent, so the box overflows by exactly the
			// line that was supposed to report the overflow.
			footer = fmt.Sprintf("%d-%d/%d · Esc back", start+1, end, len(list))
		}
	}
	b.WriteString(dialogSubtle.Render(truncateToWidth(footer, inner)))

	return b.String()
}

func (m Model) renderConfirmDialog() string {
	var b strings.Builder

	b.WriteString(dialogTitle.Render("Confirm"))
	b.WriteString("\n\n")

	// Footer text varies by kind: shutdown requires explicit `y` to
	// distinguish it from the Enter that commits Settings toggles, so the
	// help line must say `y confirm` to match the handler.
	footer := "Enter confirm    Esc cancel"
	switch m.confirmKind {
	case confirmKindShutdown:
		b.WriteString("  " + dialogNormal.Render("Stop the daemon?"))
		b.WriteString("\n\n")
		b.WriteString("  " + dialogSubtle.Render("This TUI window will close."))
		b.WriteString("\n")
		b.WriteString("  " + dialogSubtle.Render("Panes will respawn from the snapshot on next launch."))
		footer = "y confirm    Esc cancel"
	case confirmKindRestartPane:
		b.WriteString("  " + dialogNormal.Render(fmt.Sprintf("Restart pane %q?", m.confirmName)))
		b.WriteString("\n\n")
		b.WriteString("  " + dialogSubtle.Render("The process is killed and respawned in place."))
		b.WriteString("\n")
		b.WriteString("  " + dialogSubtle.Render("AI panes resume their recorded session."))
	case confirmKindArchivePane:
		m.renderArchivePaneConfirm(&b)
	case confirmKindKillProcess:
		// The name comes from the daemon's process table, which under --remote
		// is a machine the user may not control, so it is sanitized and bounded
		// exactly like confirmKindApplyUpdate's and confirmKindDestroyProject's.
		b.WriteString("  " + dialogNormal.Render(fmt.Sprintf("Stop %s (pid %d)?",
			truncateToWidth(sanitizeRemoteText(m.confirmName), confirmDetailCap), m.killPID)))
		b.WriteString("\n\n")
		b.WriteString("  " + dialogSubtle.Render("This process and everything it started are stopped."))
		b.WriteString("\n")
		if killIsGraceful {
			b.WriteString("  " + dialogSubtle.Render("They are asked to stop first, then forced after a moment."))
		} else {
			// Windows has no graceful tier for an arbitrary process, so the
			// text must not promise one. Saying "asked to stop first" where
			// TerminateProcess is the only option would be a straightforward
			// lie about what the button does.
			b.WriteString("  " + dialogSubtle.Render("On Windows they are terminated immediately, with no chance to save."))
		}
		footer = "y confirm    Esc cancel"
	case confirmKindApplyUpdate:
		// Sanitized and bounded like confirmKindDestroyProject's and
		// confirmKindUpgradeDest's names: this one now comes from a stage
		// RESPONSE, and under --remote that is a host the user may not control.
		// It is also the consent text for swapping the binaries on this machine.
		b.WriteString("  " + dialogNormal.Render(fmt.Sprintf("Apply update v%s now?",
			truncateToWidth(sanitizeRemoteText(m.confirmName), confirmDetailCap))))
		b.WriteString("\n\n")
		// Present only when the newest-release check did not settle — the
		// version above is then what is on disk rather than a confirmed
		// latest, and that is the one thing the user needs to know before
		// spending a restart on it. Same sanitize+bound treatment as the
		// upgrade confirm: under --remote this text came off another host.
		if d := m.confirmDetail; d != "" {
			b.WriteString("  " + dialogSubtle.Render(truncateToWidth(sanitizeRemoteText(d), confirmDetailCap)))
			b.WriteString("\n\n")
		}
		b.WriteString("  " + dialogSubtle.Render("The TUI restarts and the daemon respawns all panes."))
		b.WriteString("\n")
		b.WriteString("  " + dialogSubtle.Render("Claude sessions resume; running shell commands are killed."))
		// `y`, not Enter — this confirm can now appear on its own, seconds or
		// minutes after the press that started the download, by which time the
		// user's hands are back on a pane. Enter is the universal commit key,
		// so accepting it would let one reflex quit the TUI and swap binaries.
		// Same rule, and the same reason, as the shutdown and upgrade confirms.
		footer = "y confirm    Esc cancel"
	case confirmKindDestroyProject:
		b.WriteString("  " + dialogNormal.Render(fmt.Sprintf("Destroy project %q?", sanitizeRemoteText(m.confirmName))))
		b.WriteString("\n\n")
		b.WriteString("  " + dialogSubtle.Render("Every tab and pane in this project is destroyed too."))
	case confirmKindUpgradeDest:
		// Two states queue this confirm and they do not cost the same thing.
		// SeedOfflineDest enqueues for needsInstall as well as needsUpgrade, and
		// once the launch-path ask actually fired, a host that has never run
		// quil started being told its panes would be killed — there are none,
		// and no daemon to restart. That is a reason to decline something that
		// was free. installOffer already splits these two sentences; this is the
		// same split at the place the user is asked.
		firstInstall := m.confirmOfflineKind == offlineNeedsInstall
		title := "Upgrade quil on %s?"
		if firstInstall {
			title = "Install quil on %s?"
		}
		b.WriteString("  " + dialogNormal.Render(fmt.Sprintf(title, sanitizeRemoteText(m.confirmName))))
		b.WriteString("\n\n")
		// The version pair comes from the daemon's own handshake and is the
		// answer to "why can I not reach it" — the reason the row parked. It is
		// remote-influenced text, so it is sanitized AND bounded at render like
		// every other value from a host the user may not control.
		if d := m.confirmDetail; d != "" {
			b.WriteString("  " + dialogSubtle.Render(truncateToWidth(sanitizeRemoteText(d), confirmDetailCap)))
			b.WriteString("\n\n")
		}
		b.WriteString("  " + dialogSubtle.Render("Quil pushes this build over ssh."))
		b.WriteString("\n")
		if firstInstall {
			// Nothing is running over there yet, so there is nothing to warn
			// about — saying otherwise invents a cost and buys a decline.
			b.WriteString("  " + dialogSubtle.Render("Nothing is running there yet, so nothing is lost."))
			footer = "y install    Esc not now"
		} else {
			// Named explicitly because an upgrade is not free the way a first
			// install is: the push stops the remote daemon, so panes over there
			// respawn and whatever was running in their shells is killed. The CLI
			// says the same before asking; this is the same warning in the place
			// the user is actually being asked.
			b.WriteString("  " + dialogSubtle.Render("Its daemon RESTARTS: panes there respawn and"))
			b.WriteString("\n")
			b.WriteString("  " + dialogSubtle.Render("anything running in their shells is killed."))
			footer = "y upgrade    Esc not now"
		}
	case confirmKindDisconnectHost:
		b.WriteString("  " + dialogNormal.Render(fmt.Sprintf("Disconnect %q?", sanitizeRemoteText(m.confirmName))))
		b.WriteString("\n\n")
		// Says what is NOT destroyed, because that is the question the user is
		// actually asking after trying Destroy and watching a fresh "Default"
		// take its place.
		b.WriteString("  " + dialogSubtle.Render("Its projects leave the sidebar. Nothing on that"))
		b.WriteString("\n")
		b.WriteString("  " + dialogSubtle.Render("machine stops — reconnect to get it all back."))
	case confirmKindAgentWT:
		e := m.agentWT.entry
		inner := dialogInnerWidth(m.width, dialogWidth)
		kindWord := "worktree"
		if e.Kind == "branch" {
			kindWord = "branch"
		}
		b.WriteString("  " + dialogNormal.Render(truncateToWidth(
			fmt.Sprintf("Clean up %s %q?", kindWord, sanitizeRemoteText(m.confirmName)), inner-2)))
		who := sanitizeRemoteText(e.PaneName)
		if who == "" {
			who = "a pane"
		}
		// "appeared while", never "made by": a user can make one by hand
		// while an agent runs.
		b.WriteString("\n  " + dialogSubtle.Render(truncateToWidth("Appeared while "+who+" ran.", inner-2)))
		if rows := m.renderConfirmWorktrees(); rows != "" {
			b.WriteString("\n\n")
			b.WriteString(rows)
		}
		footer = "space toggle  ↑↓ row  Enter confirm  Esc back"
		if m.agentWTUncertainOpen() {
			b.WriteString("\n\n  " + dialogWarn.Render(truncateToWidth(
				"⚠ This repository's record may miss items (read late).", inner-2)))
			footer = "space toggle  ↑↓ row  y confirm  Esc back"
		}
	default:
		label := fmt.Sprintf("Close %s %q?", m.confirmKind, m.confirmName)
		b.WriteString("  " + dialogNormal.Render(label))
		// The daemon closes a tab with its last pane (#262). Said here because
		// Ctrl+W used to refill the tab with a shell instead, and this is the
		// place the user is being asked. Read at render, not at open: a
		// broadcast can add or remove a sibling while the dialog is open.
		// One newline, not two, and 30 cells: at minTermWidth x minTermHeight
		// the box leaves exactly 30 cells beside the indent and one spare row,
		// and lipgloss.Place clips neither a wrapped line nor an extra row.
		if m.confirmKind == "pane" && m.paneIsTabsLast(m.confirmID) {
			b.WriteString("\n")
			notice := truncateToWidth(lastPaneNotice, dialogInnerWidth(m.width, dialogWidth)-confirmRowIndent)
			b.WriteString("  " + dialogSubtle.Render(notice))
		}
		if rows := m.renderConfirmWorktrees(); rows != "" {
			b.WriteString("\n\n")
			b.WriteString(rows)
			// "space also delete worktree …" is 57 cells, 59 with the indent,
			// against a 54-cell budget — lipgloss wraps rather than clips, so it
			// stranded `Esc cancel` on a row the box never budgeted, stacked on
			// top of the worktree list. dialogBoxChrome documents this exact
			// hazard; this footer is the one that walked into it.
			// "toggle" rather than "worktree": a footer lists key → ACTION, and
			// there is exactly one checkbox on screen for it to refer to.
			footer = "space toggle  ↑↓ row  Enter confirm  Esc cancel"
			if len(m.confirmWorktrees) > 1 {
				footer = "space toggle  ↑↓ row  ←→ files  Enter ok  Esc cancel"
			}
			// Enter waits for the file list while the worktree is ticked.
			if m.confirmRemoveWorktree && !m.confirmWorktreesLoaded() {
				footer = "space toggle  ↑↓ row  checking…  Esc cancel"
			}
		}
	}
	b.WriteString("\n\n")

	// Truncated like every other value-bearing row in this package's dialogs:
	// the box pads but never clips, so a footer that outgrows the budget wraps
	// and adds a row nothing accounted for.
	b.WriteString("  " + dialogSubtle.Render(truncateToWidth(footer, dialogWidth-dialogBoxChrome-confirmRowIndent)))

	return b.String()
}

// confirmRowIndent is the two-space gutter every confirm row is written with.
// Counted against the width budget because it is part of the rendered line.
const confirmRowIndent = 2

// renderConfirmWorktrees draws the "also delete the worktree" checkbox and one
// line per worktree, or "" when the close would delete none.
//
// Returning "" for the ordinary case is the point: every close that touches no
// worktree renders exactly the dialog it always has, down to the footer.
func (m Model) renderConfirmWorktrees() string {
	if len(m.confirmWorktrees) == 0 {
		return ""
	}
	inner := dialogInnerWidth(m.width, dialogWidth)
	var b strings.Builder
	if m.agentWTBranchEntry() {
		// A branch with no worktree: only the branch rows apply.
		b.WriteString("  " + dialogSubtle.Render(truncateToWidth("Branch "+sanitizeRemoteText(m.confirmName)+", no worktree", inner-2)))
		b.WriteString(m.renderBranchRows(inner))
		return b.String()
	}
	b.WriteString(m.confirmCheckRow(confirmRowWorktree, m.confirmRemoveWorktree,
		"Also delete "+pluralWorktrees(len(m.confirmWorktrees)), m.worktreeRowReason(), inner))
	focus, _ := m.focusedWorktree()
	// CAPPED, because lipgloss pads but never clips and renderDialog's
	// lipgloss.Place does not either: two lines per worktree grows the box past
	// the terminal and pushes the footer — and the Enter it documents — off
	// screen. The cap is a DISPLAY bound only; the header counts every worktree
	// and the toggle still covers all of them.
	from, to := m.confirmWindow()
	shown := m.confirmWorktrees[from:to]
	for _, w := range shown {
		b.WriteString("\n")
		// With several worktrees only the FOCUSED one is drawn in full; the
		// rest take one row each (label and count), so a tab of worktrees
		// still fits a 24-row terminal with a file list.
		if len(shown) > 1 && w.path != focus.path {
			line := elideMiddle(sanitizeRemoteText(w.label), confirmWorktreeLabelCap) + "  " + worktreeChangesShort(w)
			b.WriteString("      " + dialogSubtle.Render(truncateToWidth(line, inner-6)))
			continue
		}
		if len(shown) > 1 {
			b.WriteString("    ▸ ")
		} else {
			b.WriteString("      ")
		}
		// The label is daemon-chosen text — a branch name, or a path when the
		// pane's shell has drifted — so it is sanitized AND bounded at render,
		// like every other value from a machine the user may not control.
		// Bounding is a separate job from sanitizing: sanitizeRemoteText
		// removes escapes without shortening anything.
		//
		// Elided in the MIDDLE, because the identifying half of a path is its
		// TAIL: truncateCells cuts the end, so every worktree under one parent
		// would render as the same `E:\Projects\…\quil-worktrees\…` prefix. The
		// pane's own spawn-error line elides for exactly this reason.
		b.WriteString(dialogSubtle.Render(
			elideMiddle(sanitizeRemoteText(w.label), confirmWorktreeLabelCap)))
		b.WriteString("\n")
		b.WriteString("      " + m.renderWorktreeChanges(w))
		b.WriteString(m.renderConfirmFiles(w, inner))
	}
	if rest := len(m.confirmWorktrees) - len(shown); rest > 0 {
		b.WriteString("\n")
		// ONE line however the window sits, so the box height the cap was
		// measured for holds; ←/→ reaches every hidden worktree.
		b.WriteString("      " + dialogSubtle.Render(fmt.Sprintf("…%d more not shown (←/→)", rest)))
	}
	// Said once, under the list, because it is a property of the operation
	// rather than of any one worktree — and said whether or not the check
	// answered, since it is true either way. "everything else here" is deliberate
	// and covers the case a count alone hides: ignored files, a .env among them,
	// which exist in no branch and cannot be recovered from one.
	//
	// Separated by a BLANK line: butted against the last row it reads as that
	// worktree's own status line rather than as a statement about the operation.
	b.WriteString(m.renderBranchRows(inner))
	b.WriteString("\n\n")
	if local, _ := m.confirmBranchSelection(); local {
		b.WriteString("  " + dialogSubtle.Render("Everything marked here goes."))
	} else {
		b.WriteString("  " + dialogSubtle.Render("The branch is kept; everything else here goes."))
	}
	return b.String()
}

// confirmWorktreeMaxRows bounds the rendered list. A tab can legitimately hold
// more worktree panes than a dialog has room for, and the box does not clip.
const confirmWorktreeMaxRows = 6

// renderWorktreeChanges is the one line that says what the removal would cost.
//
// Four states, all rendered apart, because collapsing any two of them tells the
// user something that is not true: still checking, could not check, clean, and
// a count. "Could not check" must never look like "clean" — clean is the one
// answer that invites the toggle.
func (m Model) renderWorktreeChanges(w confirmWorktree) string {
	switch {
	case !w.loaded:
		return dialogSubtle.Render("checking for uncommitted work…")
	case w.err != "":
		return dialogWarn.Render("⚠ " + truncateCells(sanitizeRemoteText(w.err), confirmWorktreeLabelCap))
	case w.changes == 0:
		return dialogSubtle.Render("clean")
	case w.changes == 1:
		return dialogWarn.Render("⚠ 1 uncommitted or ignored file will be lost")
	default:
		// "or ignored" is not padding: the count includes ignored entries
		// (gitworktree.Status), and those are the ones with no branch to
		// recover them from. Saying only "uncommitted" would have the number
		// describe something narrower than what the removal takes.
		return dialogWarn.Render(fmt.Sprintf("⚠ %d uncommitted or ignored files will be lost", w.changes))
	}
}

func pluralWorktrees(n int) string {
	if n == 1 {
		return "its worktree"
	}
	return fmt.Sprintf("%d worktrees", n)
}

// confirmWorktreeLabelCap bounds a branch name and a daemon-supplied error in
// the dialog. The confirm box does not truncate on its own and lipgloss WRAPS,
// so an unbounded value becomes many rendered lines — the same reason the
// project form caps its message line.
const confirmWorktreeLabelCap = 46

func (m Model) renderGitRepoPickDialog() string {
	var b strings.Builder

	// Names the tool the picker will actually spawn: both overlay toggles share
	// this dialog, and a title that always said "lazygit" would be a lie half
	// the time — on the one screen where the user commits to a repository.
	//
	// Deliberately NO fallback for an empty repoPickPlugin. Substituting a tool
	// name here would have the title disagree with Enter, which passes the raw
	// value to createOverlay and refuses it — a dialog that named a tool and
	// then did nothing. The field is set immediately before this dialog opens
	// and cleared on both exits, so an empty value is a wiring bug, and a
	// visibly broken title is how it should surface.
	b.WriteString(dialogTitle.Render("Open " + m.repoPickPlugin + " for which repo?"))
	b.WriteString("\n\n")

	// gitRepoPickWidth - 4: 2 for cursor marker, 2 for dialog border padding.
	const pickMaxWidth = gitRepoPickWidth - 4
	view := m.repoPickView()
	for _, i := range view {
		repo := m.repoPickCandidates[i]
		cursor := "  "
		style := dialogNormal
		if i == m.dialogCursor {
			cursor = "> "
			style = dialogSelected
		}
		b.WriteString(cursor + style.Render(leftTruncPath(repo, pickMaxWidth)) + "\n")
	}
	writeFilterPad(&b, len(view), len(m.repoPickCandidates), m.listFilter,
		m.filterActiveFor(scopeGitRepoPick), "  ", pickMaxWidth)

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render(m.filterFooter(scopeGitRepoPick, "Enter open · / filter · Esc cancel", pickMaxWidth)))

	return b.String()
}

// leftTruncPath truncates s to at most maxWidth runes, preserving the
// rightmost characters (the repo basename / distinguishing tail).
// A leading "…" is prepended when truncation occurs.
//
// Both of this function's callers draw daemon-supplied repository paths (the
// setup dialog's CWD pick list and the Alt+G repo picker both render
// GitReposRespPayload.Repos), so s is sanitized here rather than at each call
// site — one point neither caller can forget, and it is a no-op for the
// local, already-trusted strings the pick list also carries (recent CWDs).
//
// Sanitized BEFORE truncating, not after: maxWidth is a budget on the runes
// that will actually be drawn, and truncating first would spend that budget
// on runes sanitizeRemoteText is about to delete anyway. A name front-loaded
// with control bytes ahead of a few real characters would have those real
// characters truncated away by a length count that includes bytes with no
// final width at all — the same "confidently wrong" failure this codebase's
// other truncate-vs-cap orderings already avoid (see browseDirResponse's
// sort-before-cap in internal/daemon/browse.go). Sanitizing first also means
// the "…" prefix always sits against genuinely visible text.
func leftTruncPath(s string, maxWidth int) string {
	s = sanitizeRemoteText(s)
	runes := []rune(s)
	if len(runes) <= maxWidth {
		return s
	}
	return "…" + string(runes[len(runes)-maxWidth+1:])
}

func boolStr(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// --- Pane creation dialog ---

// createPaneCategories returns the ordered list of categories with their plugins
// for the pane creation dialog.
func (m *Model) createPaneCategories() []struct {
	key     string
	label   string
	plugins []*plugin.PanePlugin
} {
	if m.pluginRegistry == nil {
		return nil
	}
	// All plugins (not just available): unavailable ones are shown greyed with
	// their homepage so users discover what to install, instead of silently
	// vanishing from the list.
	byCategory := m.pluginRegistry.ByCategory()
	order := plugin.CategoryOrder()
	// Availability is resolved for the machine the pane is going to, not for
	// whichever daemon answered last. See createPaneDialogDest.
	dest := m.createPaneDialogDest()
	avail := func(p *plugin.PanePlugin) bool { return m.pluginAvailableFor(dest, p.Name) }

	var result []struct {
		key     string
		label   string
		plugins []*plugin.PanePlugin
	}
	for _, cat := range order {
		plugins := byCategory[cat.Key]
		if len(plugins) == 0 {
			continue
		}
		// Available plugins first, then alphabetical — keeps the actionable
		// entries on top and greyed (not-installed) ones below.
		sortPluginsAvailableFirst(plugins, avail)
		result = append(result, struct {
			key     string
			label   string
			plugins []*plugin.PanePlugin
		}{cat.Key, cat.Label, plugins})
	}

	// Add any categories not in the standard order
	for cat, plugins := range byCategory {
		found := false
		for _, o := range order {
			if o.Key == cat {
				found = true
				break
			}
		}
		if !found {
			sortPluginsAvailableFirst(plugins, avail)
			result = append(result, struct {
				key     string
				label   string
				plugins []*plugin.PanePlugin
			}{cat, cat, plugins})
		}
	}
	return result
}

// sortPluginsAvailableFirst orders available plugins ahead of unavailable
// ones, alphabetical by display name within each group.
//
// Availability arrives as a function rather than being read off p.Available:
// the field describes the LOCAL machine, and this list is being built for
// whichever daemon the dialog is creating a pane on.
func sortPluginsAvailableFirst(plugins []*plugin.PanePlugin, avail func(*plugin.PanePlugin) bool) {
	sort.SliceStable(plugins, func(i, j int) bool {
		ai, aj := avail(plugins[i]), avail(plugins[j])
		if ai != aj {
			return ai // available (true) sorts before unavailable
		}
		return plugins[i].DisplayName < plugins[j].DisplayName
	})
}

func (m Model) handleCreatePaneKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// The list filter gets the key first on the three list steps (the
	// placement step has three fixed rows and no scope). Its Esc clears the
	// filter, and only an Esc with no filter steps back.
	if m.listFilterScope() != "" && m.filterKey(msg, (*Model).snapDialogCursor) {
		return m, nil
	}
	// The step's rows as the filter leaves them. dialogCursor stays a source
	// index, so handleCreatePaneSelect reads it exactly as it did.
	view := m.createPaneView()

	switch key {
	case "esc":
		if m.createPaneStep > 0 {
			// Go back one step; skip instance list if plugin has no form fields
			m.createPaneStep--
			if m.createPaneStep == 2 {
				p := m.pluginRegistry.Get(m.selectedPlugin)
				if p == nil || len(p.Command.FormFields) == 0 {
					m.createPaneStep = 1 // skip instance step
				}
			}
			m.dialogCursor = 0
			return m, nil
		}
		// Cancelling the picker cancels the create, for a new tab exactly as for
		// a split. This branch used to send a bare create_tab so that Ctrl+T Esc
		// stayed the two-keystroke path to the shell tab the key produced before
		// the picker existed — but that made Esc the one key in the whole dialog
		// system that could not back out of what it opened, and a user who
		// changed their mind had no way to say so. The step-0 footer below
		// renders "Esc cancel" and always has, so this is the handler being
		// taught to keep a promise the screen was already making.
		//
		// The old shortcut survives as Ctrl+T Enter Enter — Terminal is the
		// first category in plugin.CategoryOrder — and that promise is pinned
		// by TestNewTab_EnterEnterCreatesAPlainTerminalTab, because the category
		// holds two plugins and the plain one wins on a display-name prefix.
		m.dialog = dialogNone
		m.createPaneStep = 0
		return m, nil

	case "a":
		if m.createPaneStep == 0 {
			return m.openArchive()
		}
		return m, nil

	case "up", "k":
		m.dialogCursor = moveInView(view, m.dialogCursor, -1)
		return m, nil

	case "down", "j":
		m.dialogCursor = moveInView(view, m.dialogCursor, 1)
		return m, nil

	case "pgup":
		m.dialogCursor = moveInView(view, m.dialogCursor, -listPageRows)
		return m, nil

	case "pgdown":
		m.dialogCursor = moveInView(view, m.dialogCursor, listPageRows)
		return m, nil

	case "home":
		m.dialogCursor = edgeInView(view, m.dialogCursor, false)
		return m, nil

	case "end":
		m.dialogCursor = edgeInView(view, m.dialogCursor, true)
		return m, nil

	case "enter":
		// A filter that matches nothing leaves the cursor on a row that is
		// not on screen; Enter must not select it.
		if m.filterHides(view, m.dialogCursor) {
			return m, nil
		}
		// The pick is made. Dropped here rather than left to the scope check:
		// the next step is a different list and must open unfiltered.
		m.listFilter.reset()
		return m.handleCreatePaneSelect()

	case "delete", "backspace":
		// Delete saved instance from the list (step 2, cursor > 0). Never for
		// a row the filter is not showing.
		if m.createPaneStep == 2 && m.dialogCursor > 0 && posInView(view, m.dialogCursor) >= 0 {
			instances := m.instanceStore[m.selectedPlugin]
			idx := m.dialogCursor - 1
			if idx < len(instances) {
				m.confirmKind = "instance"
				m.resetConfirmWorktrees()
				m.confirmID = instances[idx].ID
				m.confirmName = instances[idx].Name
				m.dialog = dialogConfirm
			}
			return m, nil
		}
	}

	return m, nil
}

func (m *Model) createPaneItemCount() int {
	cats := m.createPaneCategories()
	switch m.createPaneStep {
	case 0:
		return len(cats)
	case 1:
		if m.selectedCategory < len(cats) {
			return len(cats[m.selectedCategory].plugins)
		}
	case 2: // instance list
		return 1 + len(m.instanceStore[m.selectedPlugin]) // "+ New" + saved
	case 3: // split direction
		if m.createPaneTarget == paneTargetNewTab {
			// Unreachable through advanceFromPluginChoice, which submits rather
			// than landing here — answered anyway so a future path that does
			// reach it renders no rows instead of three that cannot act.
			return 0
		}
		return 3 // Horizontal, Vertical, Replace
	}
	return 0
}

func (m Model) handleCreatePaneSelect() (tea.Model, tea.Cmd) {
	cats := m.createPaneCategories()

	if m.createPaneStep == 0 {
		// Selected a category
		if m.dialogCursor < len(cats) {
			m.selectedCategory = m.dialogCursor
			m.createPaneStep = 1
			m.dialogCursor = 0
		}
		return m, nil
	}

	if m.createPaneStep == 1 {
		// Selected a plugin — check if it has form fields (instance management)
		if m.selectedCategory >= len(cats) {
			return m, nil
		}
		plugins := cats[m.selectedCategory].plugins
		if m.dialogCursor >= len(plugins) {
			return m, nil
		}
		// Unavailable plugins are greyed and not selectable — the binary isn't
		// installed on the machine this pane is going to, so there's nothing to
		// spawn. The inline footer hint (rendered while the cursor is on it)
		// tells the user where to get it.
		if !m.pluginAvailableFor(m.createPaneDialogDest(), plugins[m.dialogCursor].Name) {
			return m, nil
		}
		// A plugin with form fields is started by INSTANCE, whose arguments go
		// to the daemon raw — refused for a token without that right. Said
		// here, before the form is filled in, rather than after it.
		if len(plugins[m.dialogCursor].Command.FormFields) > 0 && !m.destCanRawArgs(m.createPaneSendDest()) {
			return m, m.refuseInstanceCreate()
		}
		m.selectedPlugin = plugins[m.dialogCursor].Name
		m.selectedInstanceArgs = nil
		m.selectedInstanceName = ""
		m.selectedToggles = nil
		m.selectedKubeContext = ""
		m.dialogCursor = 0

		// If plugin has form fields → instance list (step 2)
		p := m.pluginRegistry.Get(m.selectedPlugin)
		if p != nil && len(p.Command.FormFields) > 0 {
			// If no saved instances, jump directly to the form
			if len(m.instanceStore[m.selectedPlugin]) == 0 {
				m.openInstanceForm(p)
				return m, tea.ClearScreen // width changes — force full redraw
			}
			m.createPaneStep = 2
		} else {
			// No form fields — either show setup dialog (CWD/toggles) or jump to split.
			cmd := m.enterSetupOrSplit(p)
			if cmd != nil {
				return m, cmd
			}
		}
		// Plugin may have custom dialog_width — force redraw to avoid stale border cells
		if p != nil && p.Display.DialogWidth > 0 {
			return m, tea.ClearScreen
		}
		return m, nil
	}

	if m.createPaneStep == 2 {
		// Selected from instance list
		instances := m.instanceStore[m.selectedPlugin]
		if m.dialogCursor == 0 {
			// "+ New" — open instance form
			p := m.pluginRegistry.Get(m.selectedPlugin)
			if p != nil {
				m.openInstanceForm(p)
			}
			return m, tea.ClearScreen // width changes — force full redraw
		}
		// Select existing instance
		idx := m.dialogCursor - 1
		var p *plugin.PanePlugin
		if idx < len(instances) {
			inst := instances[idx]
			p = m.pluginRegistry.Get(m.selectedPlugin)
			if p != nil {
				m.selectedInstanceArgs = BuildArgs(p.Command.ArgTemplate, inst.Fields)
			}
			m.selectedInstanceName = inst.Name
		}
		m.dialogCursor = 0
		// Either show setup dialog (CWD/toggles) or jump straight to split.
		// Mirror the same routing as the no-form-fields branch above and the
		// instance form submit path; otherwise saved instances would silently
		// skip the setup dialog while "+ New" wouldn't.
		// enterSetupOrSplit routes to the setup dialog, the placement step or a
		// new-tab submit — no step assignment belongs here.
		return m, m.enterSetupOrSplit(p)
	}

	// Step 3: selected placement (split direction)
	return m.handleCreatePaneSplit()
}

// createPaneDialogDest is the machine the create-pane dialog is working
// against: the one whose disk it browsed, whose plugins it offers, and where
// the pane is about to be spawned.
//
// createPaneDest when the dialog pinned one (createPanePin — "" can be a pin,
// the local daemon). Not pinned means one of the startup windows (see
// pinnableDest), where the router picks the destination and the client cannot
// know which — falling back to the active dest is the same guess Router.Send
// makes.
//
// Two callers, and the answer has to be the same for both. A committed
// directory is filed under it (filing under "" would put the entry in the
// unscoped list, which is the LOCAL daemon's), and plugin availability is
// resolved against it (see pluginAvailableFor).
func (m Model) createPaneDialogDest() string {
	if dest, pinned := m.createPanePin(); pinned {
		return dest
	}
	return m.activeDest()
}

// createPanePin is the destination the dialog pinned at open, and whether it
// pinned one. "" with pinned true is the LOCAL daemon — in a session with a
// remote too, the active project can move there while the dialog is open, and
// reading "" as "not pinned" would aim the gate, the send and the worktree key
// at the remote. A non-empty dest is a pin whoever set it.
func (m Model) createPanePin() (string, bool) {
	return m.createPaneDest, m.createPanePinned || m.createPaneDest != ""
}

// createPaneSendDest is the destination this dialog's create goes to, for the
// rights checks and for keying what its answer settles. It differs from
// createPaneDialogDest only in the startup windows: there the unstamped send
// reaches the router's sole-conn fallback, which is rightsDest's homeDest —
// while activeDest answers "", which reads a --connect session as local and
// full until its first broadcast.
func (m Model) createPaneSendDest() string {
	if dest, pinned := m.createPanePin(); pinned {
		return dest
	}
	return m.rightsDest()
}

// setupDiscoveryBase is the directory the setup dialog starts looking from.
//
// For a SPLIT it is the active pane's OSC 7 CWD: the pane being split is the
// context, and that is where the user already is. Deliberately not
// lastSelectedCWD — that memory belongs to the generic browser, and a stale
// last-choice from another project seeds candidates for the wrong repository.
//
// For a NEW TAB the context is the PROJECT. A new tab is not "beside this
// pane", and the daemon roots one at projectCWD for exactly the same reason, so
// discovering from wherever the last shell happened to cd to would put the two
// halves of one create on different directories. The active pane is still the
// fallback, for a project with no root recorded.
func (m Model) setupDiscoveryBase() string {
	if m.createPaneTarget == paneTargetNewTab {
		if p := m.cur(); p != nil && p.RootDir != "" {
			return p.RootDir
		}
	}
	if tab := m.activeTabModel(); tab != nil {
		if pane := tab.ActivePaneModel(); pane != nil {
			return pane.CWD
		}
	}
	return ""
}

// advanceFromPluginChoice runs once the plugin, its instance and its setup
// answers have all been collected — the one place that decides what "done
// choosing" means for each target.
//
// For a split there is a step left: WHERE the pane goes relative to the active
// one. A new tab has no pane to be relative to, so those three rows cannot mean
// anything and the choice is complete — it submits instead. Routing both
// through one function is what stops the four call sites that used to assign
// createPaneStep = 3 from having to agree about it.
func (m *Model) advanceFromPluginChoice() tea.Cmd {
	if m.createPaneTarget == paneTargetNewTab {
		out, cmd := m.handleCreatePaneSplit()
		*m = out.(Model)
		return cmd
	}
	m.dialog = dialogCreatePane
	m.createPaneStep = 3
	m.dialogCursor = 0
	return nil
}

// openInstanceForm initializes the instance form dialog with default values.
func (m *Model) openInstanceForm(p *plugin.PanePlugin) {
	m.instanceFormValues = make([]string, len(p.Command.FormFields))
	for i, ff := range p.Command.FormFields {
		m.instanceFormValues[i] = ff.Default
	}
	m.instanceFormCursor = 0
	m.dialogEdit = false
	m.dialogInput = ""
	m.dialog = dialogInstanceForm
}

// refuseInstanceCreate closes the create-pane dialog and flashes why: the
// destination's token may not send a plugin instance's raw arguments. The
// dialog is closed rather than left open because it covers the status bar the
// flash is drawn on.
func (m *Model) refuseInstanceCreate() tea.Cmd {
	m.dialog = dialogNone
	m.createPaneStep = 0
	m.dialogCursor = 0
	m.selectedInstanceArgs = nil
	m.selectedInstanceName = ""
	return m.refuseNoRawArgs()
}

// handleCreatePaneSplit handles the final split direction selection (step 3).
func (m Model) handleCreatePaneSplit() (tea.Model, tea.Cmd) {
	// The submit itself refuses too, for an instance reached some other way:
	// the daemon would refuse it as well, but only after a placeholder was
	// armed (and, for a new tab, with no answer at all).
	if len(m.selectedInstanceArgs) > 0 && !m.destCanRawArgs(m.createPaneSendDest()) {
		cmd := m.refuseInstanceCreate()
		return m, cmd
	}
	target := m.createPaneTarget
	pluginName := m.selectedPlugin
	instanceName := m.selectedInstanceName
	instanceArgs := m.selectedInstanceArgs
	toggles, kubeContext := m.selectedToggles, m.selectedKubeContext
	resumeSessionID := m.selectedSessionID
	cwd := m.selectedCWD
	// The sandbox choice is captured here for exactly the reason the paragraph
	// below gives for the worktree one — and it shipped WITHOUT that capture,
	// so every create sent a nil spec and every sandbox pane ran on the host.
	// A reset landed in this teardown by mistake; reading the row after it
	// yields the zero value, which is "off".
	sbox := m.sandboxSpec()
	// Filed under the dialog's PINNED destination, like the recent CWDs: the
	// image is pulled by THAT host's docker. Captured now, called only at the
	// three points that actually send a create — a create refused before it
	// leaves created nothing, so its image was not used on that host.
	imageDest := m.createPaneDialogDest()
	rememberImage := func(m Model) {
		if sbox != nil {
			m.rememberSandboxImage(imageDest, sbox.Image)
		}
	}
	// Captured with the other choices, BEFORE the teardown below clears them.
	// Reading these after that reset yields the zero value, so the spec would
	// silently never be sent and every "new branch" would spawn an ordinary
	// pane in the repository root — the exact silent relocation this feature
	// exists to prevent.
	//
	// The repo root is the DAEMON's answer (worktreeState.root, the main
	// checkout it reported), never the browsed directory. `git worktree list`
	// succeeds from any subdirectory, so the field is offered while browsing
	// e.g. <repo>/internal/tui — and DerivePath would then put a full second
	// checkout at <repo>/internal/tui-worktrees/<branch>, NESTED inside the
	// first. That is precisely what the sibling layout exists to prevent: a
	// `git clean -xfd` in the main checkout deletes another pane's live work,
	// and every tree-walking tool traverses it. protocol.go says outright that
	// the client must never compute this value.
	newBranch, newBranchRepo := m.worktreeNewBranch, m.worktrees.root
	if cwd != "" {
		m.lastSelectedCWD = cwd
		// A shared daemon records this itself and sends the list back
		// on its frame, so neither the client list nor its file is touched.
		if !m.sharedData[m.createPaneDialogDest()] {
			m.recentCWDs = pushRecentCWD(m.recentCWDs, cwd, recentCWDMax)
			// Scoped to the daemon the DIALOG was opened against, not the active
			// project's: the directory was browsed on that machine's disk, so
			// filing it anywhere else offers a path that does not exist there.
			// The two differ exactly when createPaneDest exists to matter — the
			// active project moved while the dialog was open — and the pane
			// itself goes to createPaneDest, so the recent list has to follow it.
			if err := SaveRecentCWDs(config.RecentCWDsPath(m.createPaneDialogDest()), m.recentCWDs); err != nil {
				log.Printf("create pane: save recent cwds: %v", err)
			}
		}
	}
	m.dialog = dialogNone
	m.createPaneStep = 0
	m.selectedCWD = ""
	m.cwdInputError = ""
	m.toggleStates = nil
	m.selectedToggles = nil
	m.selectedKubeContext = ""
	m.setupFieldCursor = 0
	m.cwdBrowseDir = ""
	m.cwdBrowseEntries = nil
	m.cwdBrowseCursor = 0
	m.cwdBrowseScroll = 0
	// The worktree field's state joins the teardown for the same reason the
	// rest of it does: without this the NEXT Ctrl+N inherits the branch name
	// and the chosen worktree from the pane just created, and spawns in a
	// repository the dialog is no longer showing. Third recurrence of this
	// class in one feature.
	m.selectedWorktree = ""
	m.worktreeNewBranch = ""
	m.worktreeNaming = false
	m.worktreeErr = ""
	m.worktreeFilter = ""
	m.worktreeCursor = 0
	m.worktreeScroll = 0
	m.worktrees = worktreeState{}
	m.resetSessionSelection()

	// The new-tab branch returns HERE — after the teardown, before everything
	// below it — and both halves of that position are load-bearing.
	//
	// After the teardown, so a new-tab create leaves exactly as little behind as
	// a split does. Before the rest, because none of it applies: m.dialogCursor
	// is read below to pick horizontal/vertical/replace and holds whatever the
	// last list left there (the placement step never ran), the active-tab and
	// active-pane requirements describe a pane to split FROM — which is also
	// what keeps this working during the startup window, when there is no tab
	// yet — and every piece of bookkeeping past this point (pendingSplit,
	// worktreeCreates, worktreeReplaced, the give-up tick) is keyed by a tab id
	// that will not exist until the daemon answers. Nothing is detached and no
	// leaf is reserved, so there is nothing to unwind and nothing to time out:
	// the tab arrives whole on the next broadcast.
	//
	// A link that went down while the dialog was open is refused here, after
	// the teardown and before anything is armed: the send cannot report its
	// own failure in time to unwind a placeholder (see linkDownReason).
	if why := m.linkDownReason(m.createPaneSendDest()); why != "" {
		logger.Debug("create: REFUSED, %s", why)
		m.setErrorFlash(createNotDone(target) + why)
		return m, m.flashCmd()
	}
	if target == paneTargetNewTab {
		var spec *ipc.WorktreeSpec
		if newBranch != "" {
			if newBranchRepo == "" {
				// Same refusal the split path makes just below, for the same
				// reason: falling back to the browsed directory is the nested-
				// worktree bug.
				logger.Debug("create tab: REFUSED, branch %q has no known repository root", newBranch)
				m.setErrorFlash("worktree not created: the repository root is not known yet")
				return m, m.flashCmd()
			}
			spec = &ipc.WorktreeSpec{RepoRoot: newBranchRepo, Branch: newBranch}
			// Armed so the daemon's answer can be reported. Keyed by BRANCH, not
			// by tab: this create has no tab id until the daemon mints one, which
			// is also why it arms none of the tab-keyed bookkeeping the split
			// path uses. And by the destination it is sent to, because a branch
			// name is not unique across daemons: another host's answer for its
			// own same-named branch must not consume or report this one.
			// applyCreatePaneResp consumes it.
			if m.newTabWorktrees == nil {
				m.newTabWorktrees = make(map[string]bool)
			}
			m.newTabWorktrees[newTabWorktreeKey(m.createPaneSendDest(), newBranch)] = true
		}
		logger.Debug("create tab: submitting cwd=%q type=%s instance=%s branch=%q repo=%q",
			cwd, pluginName, instanceName, newBranch, newBranchRepo)
		rememberImage(m)
		// Named like the split path's ids; not armed (see sendCreateTab).
		reqID := "create-" + m.nextReqGen()
		cmd := m.sendCreateTab(&ipc.FirstPaneSpec{
			Type:            pluginName,
			CWD:             cwd,
			InstanceName:    instanceName,
			InstanceArgs:    instanceArgs,
			Toggles:         toggles,
			KubeContext:     kubeContext,
			ResumeSessionID: resumeSessionID,
			Worktree:        spec,
			Sandbox:         sbox,
		}, reqID)
		return m, cmd
	}

	tab := m.activeTabModel()
	if tab == nil {
		return m, nil
	}
	pane := tab.ActivePaneModel()
	if pane == nil {
		return m, nil
	}

	// The new pane belongs to the tab it is being created in, so the tab's own
	// dest is the routing answer — not the active project's, which a background
	// tab does not share.
	tabID, tabDest := tab.ID, tab.Dest

	// The dialog pinned its destination at open, and the raw-arguments gate
	// above checked THAT daemon's rights — while the split and replace below
	// go to the active tab's. When the active project moved to another daemon
	// under the open dialog (MCP set_active_pane needs no keystroke), the two
	// differ: the gate would have checked one machine's token and the form's
	// paths would land on another. Refused before anything is armed or
	// detached, like the refusals below.
	if pinDest, pinned := m.createPanePin(); pinned && pinDest != tabDest {
		logger.Debug("create pane: REFUSED, dialog pinned to %q but the active tab is on %q", pinDest, tabDest)
		m.setErrorFlash("pane not created: the project changed while the dialog was open")
		return m, m.flashCmd()
	}

	// "submitting", NOT "sending IPC". Three paths below return without ever
	// sending, so a line claiming the send has happened is a lie the log tells
	// on exactly the runs somebody is reading the log to explain. It cost a
	// full investigation once: the daemon had no create_pane, the client
	// insisted it had sent one, and the truth was a silent refusal underneath.
	// Each of those paths now logs its own reason, so the next occurrence is
	// one grep rather than a bisect of the handler.
	logger.Debug("create pane: submitting cwd=%q type=%s instance=%s branch=%q repo=%q split=%d",
		cwd, pluginName, instanceName, newBranch, newBranchRepo, m.dialogCursor)

	// Refused BEFORE anything destructive or stateful happens — before the
	// replace path disposes a pane, and before the split path arms a
	// placeholder. Refusing after the split would leave pendingSplit armed
	// with nothing to retire it (no send, so no response and no timeout),
	// which is the stranded-placeholder bug this feature already had once.
	if newBranch != "" && newBranchRepo == "" {
		// The listing never answered, so the repository root is unknown.
		// Refused rather than falling back to the browsed directory: that
		// fallback is exactly the nested-worktree bug.
		logger.Debug("create pane: REFUSED, branch %q has no known repository root (worktrees loaded=%v pending=%v repo=%v path=%q)",
			newBranch, m.worktrees.loaded, m.worktrees.pending, m.worktrees.repo, m.worktrees.path)
		m.setErrorFlash("worktree not created: the repository root is not known yet")
		return m, m.flashCmd()
	}

	// ONE worktree create per tab at a time. worktreeCreates, worktreeReplaced
	// and pendingSplit are all keyed by TAB, so a second create on the same tab
	// overwrites all three: the first create's held pane is never disposed and
	// never restored, and its reserved leaf is replaced by the second's — so
	// the first's response restores a pane into the wrong slot.
	//
	// Widening the maps to hold both was the alternative and is the wrong
	// trade: the daemon runs one add at a time (later ones wait in a queue),
	// so a second create on the same tab only stacks a second placeholder on
	// one that is still waiting. Refusing here says so at the moment the user
	// asks. Reachable from the keyboard because the
	// dialog closes on submit and ActivePaneModel falls back to another leaf
	// once the first replace detaches its pane.
	if inflight := m.worktreeCreates[tab.ID]; inflight != "" {
		logger.Debug("create pane: REFUSED, tab %s already has a worktree create in flight (branch %q)", tab.ID, inflight)
		m.setErrorFlash("still creating the worktree for " + truncateCells(sanitizeRemoteText(inflight), createErrFlashCap) + " — wait for it to finish")
		return m, m.flashCmd()
	}

	// Option 2: Replace current pane
	if m.dialogCursor == 2 {
		oldPaneID := pane.ID
		// The spec, when the user asked for a new branch — replace carries one
		// exactly as split does. The daemon creates the worktree BEFORE it
		// touches the pane being replaced, so a failed add costs nothing there.
		var spec *ipc.WorktreeSpec
		if newBranch != "" {
			spec = &ipc.WorktreeSpec{RepoRoot: newBranchRepo, Branch: newBranch}
		}

		reserved := false
		if leaf := tab.Root.FindLeaf(oldPaneID); leaf != nil {
			// This re-arms the tab's reservation, so an earlier ordinary create
			// in it stops being unwindable by its refusal (retireOrdinaryCreate).
			// Here, not before the arms: a create that reserves nothing must
			// leave the earlier one's id and held pane alone.
			m.retireOrdinaryCreate(tab.ID)
			reserved = true
			// Detach immediately either way: the leaf must be reserved so the
			// arriving pane lands WHERE THE OLD ONE WAS rather than through the
			// root-insert fallback, and rendering resolves panes via FindLeaf,
			// which skips nil-Pane leaves.
			old := leaf.Pane
			leaf.Pane = nil
			tab.invalidateLeaves()
			if spec == nil {
				// Ordinary replace: the daemon destroys the old pane the moment
				// it handles this message — unless it REFUSES the create, which
				// it does before touching the pane. So the model is held, out
				// of the tree (which keeps the leaves cache honest: a stale
				// cache was previously what fed the detached pane into the
				// sweep's existingPanes), until the create settles: a refusal
				// puts it back, and so does a broadcast that still lists it
				// (takeOrdinaryHeld); the broadcast that fills the leaf
				// disposes it (settleOrdinaryCreates).
				if old != nil {
					m.holdReplacedPane(tab.ID, old)
				}
			} else if old != nil {
				// A worktree replace is ANSWERED, not fire-and-forget, and the
				// answer can be a failure seconds later. Disposing now would
				// make a failed `git worktree add` cost a live pane — the exact
				// hazard this combination used to be refused over, which is a
				// property of WHEN we dispose rather than of the operation. The
				// model is held until the daemon says the swap really happened;
				// applyCreatePaneResp disposes it on success and puts it back on
				// failure.
				if m.worktreeReplaced == nil {
					m.worktreeReplaced = make(map[string]*PaneModel)
				}
				m.worktreeReplaced[tab.ID] = old
			}
			if m.pendingSplit == nil {
				m.pendingSplit = make(map[string]*LayoutNode)
			}
			m.pendingSplit[tab.ID] = leaf
			tab.noteReservation(oldPaneID, 0, true)
			// What the reserved leaf is waiting for, recorded on the node so it
			// dies with it. A replace disposes the pane it stands in for at send
			// time, so on a single-pane tab this placeholder IS the tab.
			leaf.phType = pluginName
		}

		if spec != nil {
			// Same bookkeeping the split path arms: keyed by tab, because two
			// creates can be in flight and their responses can arrive in either
			// order.
			if m.worktreeCreates == nil {
				m.worktreeCreates = make(map[string]string)
			}
			m.worktreeCreates[tab.ID] = newBranch
			// Pushed HERE as well as in rebuildTabs, and the rebuildTabs copy
			// alone was not enough: it runs only on a broadcast, and a worktree
			// create is the one request that guarantees none. handleCreatePane
			// hands it to a worker without broadcasting, and gitWatcher stays
			// silent unless a fingerprint moved — so the next broadcast is
			// typically the one the finished add produces, and the placeholder
			// was blank for the entire wait it exists to explain.
			tab.CreatingBranch = newBranch
		}

		// An ordinary create is answered only when the daemon refuses it; the
		// id is what that answer names. Armed only with a reservation to
		// unwind; without one the refusal is still flashed, and an earlier
		// create's id in this tab is not overwritten.
		reqID := ""
		if spec == nil {
			if reserved {
				reqID = m.armOrdinaryCreate(tab.ID)
			} else {
				reqID = "create-" + m.nextReqGen()
			}
		}
		send := func() tea.Msg {
			msg, _ := ipc.NewMessage(ipc.MsgCreatePane, ipc.CreatePanePayload{
				TabID:           tabID,
				FromPaneID:      pane.ID,
				CWD:             cwd,
				Type:            pluginName,
				InstanceName:    instanceName,
				InstanceArgs:    instanceArgs,
				Toggles:         toggles,
				KubeContext:     kubeContext,
				ReplacePaneID:   oldPaneID,
				ResumeSessionID: resumeSessionID,
				Worktree:        spec,
				Sandbox:         sbox,
			})
			msg.ID = reqID
			if err := m.sendForDestStrict(tabDest, msg); err != nil {
				return createSendFailed(tabDest, tabID, reqID, spec != nil, err)
			}
			rememberImage(m)
			return nil
		}
		if spec == nil {
			return m, send
		}
		return m, tea.Batch(send, tea.Tick(createPaneTimeout, func(time.Time) tea.Msg {
			return createPaneTimeoutMsg{tabID: tabID}
		}))
	}

	// Options 0/1: Split horizontal or vertical
	var dir SplitDir
	if m.dialogCursor == 0 {
		dir = SplitHorizontal
	} else {
		dir = SplitVertical
	}

	placeholder := tab.SplitAtPane(pane.ID, dir)
	if placeholder == nil {
		// The only one of these paths that used to surface NOTHING — no send,
		// no flash, no log. The dialog closed on submit, so the user saw it
		// vanish and no pane appear, which is indistinguishable from the pane
		// having been created somewhere they cannot see. It means the active
		// pane is not in its own tab's layout tree, so say so.
		logger.Debug("create pane: REFUSED, SplitAtPane found no leaf for pane %s in tab %s", pane.ID, tabID)
		m.setErrorFlash("pane not created: the active pane is not in this tab's layout")
		return m, m.flashCmd()
	}
	// The reservation is re-armed below; see the replace arm.
	m.retireOrdinaryCreate(tab.ID)

	if m.pendingSplit == nil {
		m.pendingSplit = make(map[string]*LayoutNode)
	}
	m.pendingSplit[tab.ID] = placeholder
	tab.noteReservation(pane.ID, dir, false)
	// See the replace arm: recorded on the node, so it needs no unwinding.
	placeholder.phType = pluginName

	// The spec, when the user asked for a new branch. RepoRoot is the main
	// checkout the DAEMON reported, so no path built on this machine reaches
	// the far one and the worktree cannot land inside the repository.
	var spec *ipc.WorktreeSpec
	if newBranch != "" {
		// newBranchRepo is non-empty here: the unknown-root case was refused
		// above, before the split armed a placeholder.
		spec = &ipc.WorktreeSpec{RepoRoot: newBranchRepo, Branch: newBranch}
		// Keyed by TAB, not a single slot: two worktree creates can be in
		// flight at once (the dialog closes on submit, so a second Ctrl+N is
		// immediate), and the daemon's single-flight rejects the second
		// INSTANTLY while the first is still checking out — so responses
		// routinely arrive out of order. A scalar would be overwritten by the
		// second create and leave the first's placeholder stranded forever.
		if m.worktreeCreates == nil {
			m.worktreeCreates = make(map[string]string)
		}
		m.worktreeCreates[tab.ID] = newBranch
		// See the replace arm: the first broadcast is typically the one that
		// arrives when the checkout is already over.
		tab.CreatingBranch = newBranch
	}

	// See the replace arm: the id is what a refusal names.
	reqID := ""
	if spec == nil {
		reqID = m.armOrdinaryCreate(tab.ID)
	}
	send := func() tea.Msg {
		msg, _ := ipc.NewMessage(ipc.MsgCreatePane, ipc.CreatePanePayload{
			TabID:           tabID,
			FromPaneID:      pane.ID,
			CWD:             cwd,
			Type:            pluginName,
			InstanceName:    instanceName,
			InstanceArgs:    instanceArgs,
			Toggles:         toggles,
			KubeContext:     kubeContext,
			ResumeSessionID: resumeSessionID,
			Worktree:        spec,
			Sandbox:         sbox,
		})
		msg.ID = reqID
		if err := m.sendForDestStrict(tabDest, msg); err != nil {
			return createSendFailed(tabDest, tabID, reqID, spec != nil, err)
		}
		rememberImage(m)
		return nil
	}
	if spec == nil {
		return m, send
	}
	// Only a worktree create is armed with a give-up: an ordinary create is
	// answered by the next workspace broadcast and holds its placeholder for
	// microseconds, so a timer there would be a timer that never usefully
	// fires.
	return m, tea.Batch(send, tea.Tick(createPaneTimeout, func(time.Time) tea.Msg {
		return createPaneTimeoutMsg{tabID: tabID}
	}))
}

func (m Model) renderCreatePaneDialog() string {
	var b strings.Builder

	cats := m.createPaneCategories()
	// The step's rows as the list filter leaves them (source indices), and
	// the text budget of the box they are drawn in.
	view := m.createPaneView()
	filterScope := m.listFilterScope()
	filtering := filterScope != "" && m.filterActiveFor(filterScope)
	inner := dialogInnerWidth(m.width, dialogWidth)

	switch m.createPaneStep {
	case 0:
		// Step 0: Select category
		b.WriteString(dialogTitle.Render("New Pane"))
		b.WriteString("\n\n")

		for _, i := range view {
			cat := cats[i]
			cursor := "  "
			style := dialogNormal
			if i == m.dialogCursor {
				cursor = "> "
				style = dialogSelected
			}
			b.WriteString(cursor + style.Render(cat.label) + "\n")
		}
		writeFilterPad(&b, len(view), len(cats), m.listFilter, filtering, "  ", inner-2)

		if len(cats) == 0 {
			b.WriteString("  " + dialogSubtle.Render("No plugins available") + "\n")
		}

		b.WriteByte('\n')
		b.WriteString(dialogSubtle.Render(m.filterFooter(filterScope, "/ filter  a archived sessions  Esc cancel", inner)))

	case 1:
		// Step 1: Select plugin within category
		if m.selectedCategory < len(cats) {
			cat := cats[m.selectedCategory]
			b.WriteString(dialogTitle.Render(cat.label))
			b.WriteString("\n\n")

			cursorOnUnavailable := false
			availDest := m.createPaneDialogDest()
			row := func(i int) string {
				p := cat.plugins[i]
				cursor := "  "
				selected := i == m.dialogCursor
				var line string
				if !m.pluginAvailableFor(availDest, p.Name) {
					// Greyed, not selectable — show why and where to get it.
					if selected {
						cursor = "> "
					}
					note := "(not installed"
					if p.Homepage != "" {
						note += " — " + p.Homepage
					}
					note += ")"
					line = dialogSubtle.Render(p.DisplayName + "  " + note)
				} else {
					style := dialogNormal
					if selected {
						cursor = "> "
						style = dialogSelected
					}
					line = style.Render(p.DisplayName)
					if p.Description != "" {
						line += "  " + dialogSubtle.Render(p.Description)
					}
				}
				return cursor + line
			}
			if c := m.dialogCursor; posInView(view, c) >= 0 && c < len(cat.plugins) {
				cursorOnUnavailable = !m.pluginAvailableFor(availDest, cat.plugins[c].Name)
			}
			m.writeFilteredRows(&b, view, len(cat.plugins), row, filtering, inner)

			b.WriteByte('\n')
			if cursorOnUnavailable {
				b.WriteString(dialogErrorStyle.Render("Not installed — install it (link above), then restart") + "\n")
			}
			b.WriteString(dialogSubtle.Render(m.filterFooter(filterScope, "/ filter  Esc back", inner)))
		}

	case 2:
		// Step 2: Instance list
		p := m.pluginRegistry.Get(m.selectedPlugin)
		title := "Instances"
		if p != nil {
			title = p.DisplayName
		}
		b.WriteString(dialogTitle.Render(title))
		b.WriteString("\n\n")

		instances := m.instanceStore[m.selectedPlugin]

		// Rows in the filter's order: source index 0 is "+ New" (hidden while
		// a query is set), index i+1 is saved instance i.
		instRow := func(row int) string {
			cursor := "  "
			style := dialogNormal
			if row == 0 {
				// First item: "+ New"
				if m.dialogCursor == 0 {
					cursor = "> "
					style = dialogSelected
				}
				return cursor + style.Render("+ New Connection")
			}
			i := row - 1
			if i >= len(instances) {
				return ""
			}
			inst := instances[i]
			if i+1 == m.dialogCursor {
				cursor = "> "
				style = dialogSelected
			}
			line := style.Render(inst.Name)
			if addr := inst.DisplayAddr(); addr != "" {
				line += "  " + dialogSubtle.Render(addr)
			}
			if inst.Description != "" {
				line += "  " + dialogSubtle.Render(inst.Description)
			}
			return cursor + line
		}
		// This step's box can be wider than the standard one (the plugin's
		// own dialog width), and rows wrap at the box's text width.
		instInner := inner
		if p != nil && p.Display.DialogWidth > 0 {
			instInner = dialogInnerWidth(m.width, p.Display.DialogWidth)
		}
		m.writeFilteredRows(&b, view, len(instances)+1, instRow, filtering, instInner)

		b.WriteByte('\n')
		b.WriteString(dialogSubtle.Render(m.filterFooter(filterScope, "Enter select  Del remove  / filter  Esc back", inner)))

	case 3:
		// Step 3: Select split direction
		b.WriteString(dialogTitle.Render("Split Direction"))
		b.WriteString("\n\n")

		dirs := []string{"Horizontal  (left | right)", "Vertical    (top / bottom)", "Replace current pane"}
		for i, d := range dirs {
			cursor := "  "
			style := dialogNormal
			if i == m.dialogCursor {
				cursor = "> "
				style = dialogSelected
			}
			b.WriteString(cursor + style.Render(d) + "\n")
		}

		b.WriteByte('\n')
		b.WriteString(dialogSubtle.Render("Esc back"))
	}

	return b.String()
}

// --- Instance form dialog ---

func (m Model) handleInstanceFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.pluginRegistry.Get(m.selectedPlugin)
	if p == nil {
		m.dialog = dialogNone
		return m, nil
	}
	fields := p.Command.FormFields
	totalItems := len(fields) + 1 // fields + "Create" button
	key := msg.String()

	if m.dialogEdit {
		switch {
		case key == "esc":
			m.dialogEdit = false
			m.dialogInput = ""
		case key == "enter":
			if m.instanceFormCursor < len(fields) {
				m.instanceFormValues[m.instanceFormCursor] = m.dialogInput
			}
			m.dialogEdit = false
			m.dialogInput = ""
		case key == "backspace":
			if len(m.dialogInput) > 0 {
				m.dialogInput = m.dialogInput[:len(m.dialogInput)-1]
			}
		case key == "tab":
			// Commit and advance
			if m.instanceFormCursor < len(fields) {
				m.instanceFormValues[m.instanceFormCursor] = m.dialogInput
			}
			m.dialogEdit = false
			m.dialogInput = ""
			if m.instanceFormCursor < totalItems-1 {
				m.instanceFormCursor++
			}
		case m.isAction(key, "pane.paste"):
			return m, m.pasteToDialog()
		default:
			if len(key) == 1 {
				m.dialogInput += key
			} else if key == "space" {
				m.dialogInput += " "
			}
		}
		return m, nil
	}

	switch key {
	case "esc":
		// Return to instance list or plugin selection
		m.dialog = dialogCreatePane
		if len(m.instanceStore[m.selectedPlugin]) > 0 {
			m.createPaneStep = 2
		} else {
			m.createPaneStep = 1
		}
		m.dialogCursor = 0
		return m, nil

	case "up", "k":
		if m.instanceFormCursor > 0 {
			m.instanceFormCursor--
		}
		return m, nil

	case "down", "j":
		if m.instanceFormCursor < totalItems-1 {
			m.instanceFormCursor++
		}
		return m, nil

	case "tab":
		m.instanceFormCursor = (m.instanceFormCursor + 1) % totalItems
		return m, nil

	case "enter":
		if m.instanceFormCursor < len(fields) {
			// Start editing this field
			m.dialogEdit = true
			m.dialogInput = m.instanceFormValues[m.instanceFormCursor]
			return m, nil
		}
		// "Create" button — validate and save
		return m.submitInstanceForm(p)
	}

	return m, nil
}

func (m Model) submitInstanceForm(p *plugin.PanePlugin) (tea.Model, tea.Cmd) {
	fields := p.Command.FormFields

	// Validate required fields
	fieldMap := make(map[string]string)
	for i, ff := range fields {
		val := m.instanceFormValues[i]
		if ff.Required && val == "" {
			// Move cursor to the first empty required field
			m.instanceFormCursor = i
			return m, nil
		}
		fieldMap[ff.Name] = val
	}

	// Create saved instance
	name := fieldMap["name"]
	if name == "" {
		name = "unnamed"
	}
	desc := fieldMap["description"]

	inst := SavedInstance{
		ID:          uuid.New().String()[:8],
		Name:        name,
		Fields:      fieldMap,
		Description: desc,
	}

	// Save to store. A refused save still opens the pane with what the user
	// typed; only the saved list is left as it was, and the flash says so.
	saved := m.addInstance(m.selectedPlugin, inst)

	// Build args from template
	m.selectedInstanceArgs = BuildArgs(p.Command.ArgTemplate, fieldMap)
	m.selectedInstanceName = name

	// Either show setup dialog (CWD/toggles) or finish choosing.
	cmd := m.enterSetupOrSplit(p)
	if !saved {
		cmd = tea.Batch(cmd, m.flashCmd())
	}
	return m, cmd
}

func (m Model) renderInstanceFormDialog() string {
	var b strings.Builder

	p := m.pluginRegistry.Get(m.selectedPlugin)
	if p == nil {
		return ""
	}
	fields := p.Command.FormFields

	title := "New " + p.DisplayName
	b.WriteString(dialogTitle.Render(title))
	b.WriteString("\n\n")

	for i, ff := range fields {
		cursor := "  "
		labelStyle := dialogLabelStyle
		if i == m.instanceFormCursor {
			cursor = "> "
			labelStyle = labelStyle.Foreground(lipgloss.Color("230")).Bold(true)
		}

		val := m.instanceFormValues[i]
		var valRendered string
		if m.dialogEdit && i == m.instanceFormCursor {
			valRendered = dialogEditStyle.Render(m.dialogInput + "│")
		} else if val != "" {
			valRendered = dialogValStyle.Render(val)
		} else {
			valRendered = dialogSubtle.Render("—")
		}

		label := ff.Label
		if ff.Required {
			label += "*"
		}

		b.WriteString(cursor + labelStyle.Render(label) + valRendered + "\n")
	}

	// "Create" button
	b.WriteByte('\n')
	btnCursor := "  "
	btnStyle := dialogNormal
	if m.instanceFormCursor == len(fields) {
		btnCursor = "> "
		btnStyle = dialogSelected
	}
	b.WriteString(btnCursor + btnStyle.Render("[Create]") + "\n")

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render("Tab next  Enter edit/confirm  Esc back"))

	return b.String()
}

// --- Plugins management dialog ---

func (m Model) handlePluginsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The list filter gets the key first: its Esc clears the filter, and only
	// an Esc with no filter goes back to About.
	if m.filterKey(msg, (*Model).snapDialogCursor) {
		return m, nil
	}
	allPlugins := m.sortedPlugins()
	// The plugins plus the two buttons (Reload, Reset) as the filter leaves
	// them; dialogCursor stays a source index, so the button arithmetic below
	// is unchanged.
	view := m.pluginsView()

	switch msg.String() {
	case "esc":
		m.dialog = dialogAbout
		m.dialogCursor = 2
		return m, nil

	case "up", "k":
		m.dialogCursor = moveInView(view, m.dialogCursor, -1)
		return m, nil

	case "down", "j":
		m.dialogCursor = moveInView(view, m.dialogCursor, 1)
		return m, nil

	case "enter":
		// A filter that matches nothing leaves the cursor on a row that is
		// not on screen; Enter must not act on it.
		if m.filterHides(view, m.dialogCursor) {
			return m, nil
		}
		if m.dialogCursor < len(allPlugins) {
			// Open TOML editor for selected plugin
			p := allPlugins[m.dialogCursor]
			if p.Name == "terminal" {
				// Terminal is built-in Go, no TOML to edit
				return m, nil
			}
			filePath := filepath.Join(config.PluginsDir(), p.Name+".toml")
			data, err := os.ReadFile(filePath)
			if err != nil {
				return m, nil
			}
			// Calculate editor viewport from available space
			viewH := m.height - 10 // title + footer + borders + padding
			if viewH < 5 {
				viewH = 5
			}
			viewW := 70
			m.tomlEditor = NewTextEditor(string(data), filePath, viewW, viewH)
			m.templateEditor = false
			m.dialog = dialogTOMLEditor
			return m, nil
		}

		btnIdx := m.dialogCursor - len(allPlugins)
		// Both buttons end in a daemon plugin reload, which is admin-class.
		if !m.destCanAdmin(m.rightsDest()) {
			cmd := m.refuseNoAdmin()
			return m, cmd
		}
		if btnIdx == 1 {
			plugin.EnsureDefaultPlugins(config.PluginsDir())
		}
		// Both buttons: reload plugins
		if err := m.pluginRegistry.LoadFromDir(config.PluginsDir()); err != nil {
			log.Printf("reload plugins: %v", err)
		}
		// UNCONDITIONAL, and it has to be. LoadFromDir above replaces every
		// TOML-backed plugin with a freshly parsed one and Available is a
		// runtime-only field, so without this pass the registry reads false for
		// everything. It used to be skipped in remote mode, because the
		// registry was also where the daemon's answer was stored and a local
		// detection pass would clobber it — that is no longer true: remote
		// answers live in Model.destAvail, keyed by the daemon that gave them,
		// and the registry describes this machine alone. Skipping it now would
		// grey out every plugin in the LOCAL project instead.
		m.pluginRegistry.DetectAvailability()
		m.dialog = dialogNone
		return m, reloadPluginsThenAskCmd(m.client)
	}

	return m, nil
}

// sortedPlugins returns all plugins sorted by display name.
func (m Model) sortedPlugins() []*plugin.PanePlugin {
	all := m.pluginRegistry.All()
	sort.Slice(all, func(i, j int) bool {
		return all[i].DisplayName < all[j].DisplayName
	})
	return all
}

func (m Model) renderPluginsDialog() string {
	var b strings.Builder

	b.WriteString(dialogTitle.Render("Plugins"))
	b.WriteString("\n\n")

	allPlugins := m.sortedPlugins()
	// Hoisted: the destination is the same for every row, and renderCreatePaneDialog
	// resolves its own the same way.
	//
	// The ACTIVE dest, deliberately, and it is the one call site where the
	// choice is not obvious. This dialog lists and edits the CLIENT's own
	// plugin definitions (RD-035 — the editor reads and writes
	// config.PluginsDir() here, never the daemon's), so in remote mode the row
	// pairs a local definition with a remote host's availability. That is the
	// answer the marker should give: it says "can I run this in the project I
	// am looking at", which is the same question Ctrl+N answers two dialogs
	// away. Marking this list against "" instead would have the two dialogs
	// disagree about the same tool on the same screen, and a user reading [ok]
	// here and "(not installed)" there has no way to tell which one is lying.
	//
	// That is the whole argument. "It preserves the pre-split behaviour" is NOT
	// a second one and was wrong when this comment first claimed it:
	// SetAvailability overwrote the registry globally, so there was no
	// per-destination behaviour to preserve — only one answer that happened to
	// coincide with this one.
	//
	// Pinned by TestRenderPluginsDialog_MarksAgainstTheActiveDaemon, because a
	// decision recorded only in a comment is one refactor away from flipping
	// with every test still green.
	availDest := m.activeDest()

	// Plugin list (selectable — Enter opens editor), as the list filter leaves
	// it. The view also holds the two button rows, which are drawn below.
	view := m.pluginsView()
	filtering := m.filterActiveFor(scopePlugins)
	pluginsInner := dialogInnerWidth(m.width, dialogWidth)
	shown := 0
	for _, i := range view {
		if i >= len(allPlugins) {
			continue
		}
		shown++
		p := allPlugins[i]
		cursor := "  "
		style := dialogNormal
		if i == m.dialogCursor {
			cursor = "> "
			style = dialogSelected
		}

		avail := dialogSubtle.Render("[x]")
		if m.pluginAvailableFor(availDest, p.Name) {
			avail = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Render("[ok]")
		}

		name := style.Render(p.DisplayName)
		cat := dialogSubtle.Render(p.Category)
		label := ""
		if p.Name == "terminal" {
			label = dialogSubtle.Render("  (built-in)")
		}
		b.WriteString(fmt.Sprintf("%s%s  %s  %s%s\n", cursor, name, cat, avail, label))
	}
	// Rows a filter hid are padded back, so narrowing the list does not
	// resize the box.
	writeFilterPad(&b, shown, len(allPlugins), m.listFilter, filtering, "  ", pluginsInner-2)

	// Action buttons. Hidden while a query is set — a button is not a plugin
	// to search for — with their two rows kept, for the same height reason.
	b.WriteByte('\n')
	btnLabels := []string{"Reload Plugins", "Restore Missing Defaults"}
	for i, label := range btnLabels {
		btnIdx := len(allPlugins) + i
		if m.filterHides(view, btnIdx) {
			b.WriteByte('\n')
			continue
		}
		cursor := "  "
		style := dialogNormal
		if btnIdx == m.dialogCursor {
			cursor = "> "
			style = dialogSelected
		}
		b.WriteString(cursor + style.Render(label) + "\n")
	}

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render(m.filterFooter(scopePlugins, "Enter edit/action  / filter  Esc back", pluginsInner)))

	return b.String()
}

// --- TOML editor dialog ---

func (m Model) handleTOMLEditorKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.tomlEditor == nil {
		m.dialog = dialogPlugins
		return m, nil
	}

	saved, closed, cmd := m.tomlEditor.HandleKey(msg.String())
	if m.templateEditor {
		if saved {
			reload, err := ipc.NewMessage(ipc.MsgReloadPlugins, nil)
			if err == nil {
				if m.client == nil {
					err = fmt.Errorf("daemon is not connected")
				} else {
					// The edited file is local, even when a remote project is
					// selected. Never send its reload to another host.
					err = m.sendForDestStrict("", reload)
				}
			}
			if err != nil {
				m.tomlEditor.SaveErr = "Saved; reload failed: " + err.Error()
				return m, cmd
			}
		}
		if saved || closed {
			m.tomlEditor, m.templateEditor = nil, false
			m.dialog, m.dialogCursor = dialogSettings, 0
		}
		return m, cmd
	}

	if saved {
		// Reload plugins after save, re-enable mouse
		if err := m.pluginRegistry.LoadFromDir(config.PluginsDir()); err != nil {
			log.Printf("reload plugins: %v", err)
		}
		// Unconditional — see the identical call on the Plugins dialog's
		// Reload/Restore buttons above for why the remote-mode guard went.
		m.pluginRegistry.DetectAvailability()
		m.tomlEditor = nil
		m.dialog = dialogPlugins
		m.dialogCursor = 0
		// The file is this client's own and stays saved, and the local
		// registry above is reloaded; only the daemon's reload is admin-class.
		if !m.destCanAdmin(m.rightsDest()) {
			refuse := m.refuseNoAdmin()
			return m, tea.Batch(refuse, cmd)
		}
		reloadCmd := reloadPluginsThenAskCmd(m.client)
		if cmd != nil {
			return m, tea.Batch(reloadCmd, cmd)
		}
		return m, tea.Batch(reloadCmd)
	}

	if closed {
		m.tomlEditor = nil
		m.dialog = dialogPlugins
		return m, nil
	}

	return m, cmd
}

// --- Log viewer dialog ---
//
// Reuses TextEditor in ReadOnly + HighlightPlain mode to show client/daemon/MCP
// log files. Opened from F1 → "View ... log". Esc returns to the F1 About menu.
// The tail reader and its byte cap live in internal/logtail (logtail.MaxBytes).

// openLogViewer reads the file at path (last logtail.MaxBytes bytes) and opens
// the read-only TextEditor in dialogLogViewer mode. label is shown in the file
// path field so the user sees what they're looking at.
// logViewerViewport returns the viewport dimensions used by every log-viewer
// editor (client log, daemon log, MCP logs). Centralized so future tweaks to
// padding apply uniformly.
func (m Model) logViewerViewport() (w, h int) {
	w = m.width - 4
	if w < 40 {
		w = 40
	}
	h = m.height - 4
	if h < 5 {
		h = 5
	}
	return w, h
}

// newLogViewerEditor builds a read-only TextEditor pre-positioned at the end
// of the buffer (so the freshest log lines are in view) and stamped with the
// configured log-viewer page size.
// The receiver is a POINTER so this can also be the one place a stale mouse
// drag is cleared. Terminals routinely drop the release when the button comes
// up outside the window, and nothing on the close path resets viewerMouseDown —
// so without this, the first hover over the NEXT buffer resumed the previous
// one's drag, anchoring a selection at a document position from a different
// prompt with no button held. Every viewer entry point funnels through here, so
// clearing here cannot be forgotten by a future one.
func (m *Model) newLogViewerEditor(content, path string) *TextEditor {
	m.clearDragState()
	viewW, viewH := m.logViewerViewport()
	editor := NewTextEditor(content, path, viewW, viewH)
	editor.Highlight = HighlightPlain
	editor.ReadOnly = true
	editor.PageSize = m.cfg.UI.LogViewerPageLines
	editor.CursorRow = len(editor.Lines) - 1
	if editor.CursorRow < 0 {
		editor.CursorRow = 0
	}
	editor.CursorCol = 0
	editor.ensureCursorVisible()
	return editor
}

// openReadonlyText opens arbitrary in-memory content in the same full-screen
// read-only TextEditor used by the log viewer. label appears in the editor's
// path field.
//
// Two deliberate differences from the log viewer, both because the content is a
// prompt rather than a log: it soft-wraps, and it opens at the TOP.
//
// A prompt is frequently one very long logical line (a pasted paragraph, a
// stack trace, a JSON blob). Hard truncation puts everything past the right
// edge permanently out of reach — including out of reach of the selection the
// user opened the entry to copy, since there is no horizontal scroll. A log's
// lines are already short and its interesting end is the bottom, so it keeps
// truncation and its end-of-buffer landing.
func (m Model) openReadonlyText(label, content string) (tea.Model, tea.Cmd) {
	e := m.newLogViewerEditor(content, label)
	// Order matters: with SoftWrap on, ScrollTop is a VISUAL row index, so the
	// flag has to be set before the position is chosen.
	e.SoftWrap = true
	e.CursorRow = 0
	e.CursorCol = 0
	e.ScrollTop = 0
	m.tomlEditor = e
	m.dialog = dialogLogViewer
	// Esc returns to the history list this was opened from, not the About menu
	// (the log viewer's default parent).
	m.logViewerReturn = dialogCommandHistory
	return m, tea.ClearScreen
}

func (m Model) openLogViewer(label, path string) (tea.Model, tea.Cmd) {
	content, err := logtail.Tail(path, logtail.MaxBytes)
	if err != nil {
		// Show the error inline in an empty editor so the user knows
		// what went wrong (file missing, permission denied, etc.).
		content = fmt.Sprintf("# %s\n# %s\n#\n# Could not read log file: %v\n",
			label, path, err)
	}
	m.tomlEditor = m.newLogViewerEditor(content, path)
	m.dialog = dialogLogViewer
	m.logViewerReturn = dialogAbout
	return m, tea.ClearScreen
}

// openMCPLogsViewer aggregates the per-pane MCP interaction logs from
// config.MCPLogDir() into a single read-only buffer with file-name headers,
// most-recently-modified file first.
func (m Model) openMCPLogsViewer() (tea.Model, tea.Cmd) {
	m.logViewerReturn = dialogAbout
	dir := config.MCPLogDir(m.cfg.MCP)
	// The listing, the newest-first order and the per-file share live in
	// internal/logtail, which the browser's Logs page reads with too.
	text, files, err := logtail.JoinDir(dir, logtail.MaxBytes)
	if err != nil {
		return m.openLogViewer("MCP logs", filepath.Join(dir, "(unavailable)"))
	}
	if files == 0 {
		empty := fmt.Sprintf("# MCP logs\n# %s\n#\n# No MCP interactions logged yet.\n", dir)
		m.tomlEditor = m.newLogViewerEditor(empty, dir)
		m.dialog = dialogLogViewer
		return m, tea.ClearScreen
	}
	m.tomlEditor = m.newLogViewerEditor(text, dir)
	m.dialog = dialogLogViewer
	return m, tea.ClearScreen
}

// handleLogViewerKey routes editor keys to the read-only TextEditor for
// log viewing. Esc closes the viewer and returns to the F1 About menu.
// Save (Ctrl+S) is suppressed by TextEditor.ReadOnly so we never overwrite
// a log file by accident.
func (m Model) handleLogViewerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Return target depends on where the viewer was opened from: the About menu
	// for logs, the history list for a history entry. Default to About for
	// safety if a caller forgot to set it.
	ret := m.logViewerReturn
	if ret == dialogNone {
		ret = dialogAbout
	}
	if m.tomlEditor == nil {
		m.dialog = ret
		m.logViewerReturn = dialogNone
		return m, nil
	}
	_, closed, cmd := m.tomlEditor.HandleKey(msg.String())
	if closed {
		m.tomlEditor = nil
		m.dialog = ret
		m.logViewerReturn = dialogNone
		// Cursor is at the position of the menu item the user came from
		// (3, 4, or 5). Don't reset it — feels jarring.
		return m, tea.ClearScreen
	}
	return m, cmd
}

// --- Plugin error dialog: pluginfix.go (handlePluginErrorKey, renderPluginErrorDialog) ---

// --- Pane setup dialog (CWD prompt + runtime toggles) ---
//
// Receiver convention for the helpers below: Bubble Tea's Update loop expects
// `func (m Model) Update(msg) (Model, Cmd)`, so the top-level handlers
// (handleCreatePaneSetupKey, handleSetupCWDKey, submitSetupDialog,
// renderCreatePaneSetupDialog, setupFieldCount, setupFieldKind) all use a
// value receiver and return the (modified) `m` for the framework to install
// as the next state. Helpers they call internally — enterSetupOrSplit,
// initSetupBrowser, browseTo, browseUp, adjustBrowseScroll — mutate state
// in place and use a pointer receiver, since they're invoked via the
// addressable local `m` inside a value-receiver method (Go takes its address
// implicitly). Mixing the two styles is intentional and matches the pattern
// already used for handleInstanceFormKey + openInstanceForm in this file.

// enterSetupOrSplit routes after a plugin or instance is picked: either show
// the setup dialog (if the plugin prompts for a CWD or has toggles) or finish
// choosing via advanceFromPluginChoice — which means the placement step for a
// split, and the submit itself for a new tab. Callers must NOT advance the step
// themselves; four of them used to, and keeping them in agreement is exactly
// what that helper exists to remove.
//
// Receiver is *Model because this method always mutates state — even on the
// "no setup" branch it must clear stale CWD/toggle state from a prior plugin
// (otherwise picking plugin A → setup → Esc → plugin B leaks A's CWD into
// B's spawn). See the matching comment near the rest of the setup helpers.
func (m *Model) enterSetupOrSplit(p *plugin.PanePlugin) tea.Cmd {
	// Always clear setup state first — even when the new plugin has no setup
	// dialog, leftover state from a prior plugin must not survive into the
	// next CreatePanePayload.
	m.selectedCWD = ""
	m.cwdInputError = ""
	m.toggleStates = nil
	m.setupFieldCursor = 0
	// Routes through onSetupCWDChanged rather than a bare assignment: a prior
	// plugin's chosen worktree (selectedWorktree, its cursor/scroll, and the
	// cached listing) is otherwise still sitting in Model when this dialog
	// session opens, and none of the resets below touch it. Re-entering
	// Ctrl+N after picking a worktree in repo A, then having repo B pre-fill
	// through the pick list without ever focusing the worktree field, would
	// submit repo A's worktree path for repo B.
	m.onSetupCWDChanged("")
	m.cwdBrowseEntries = nil
	m.cwdBrowseCursor = 0
	m.cwdBrowseScroll = 0
	m.cwdBrowseParent = ""
	m.cwdBrowseRoots = nil
	m.cwdBrowseTruncated = false
	m.cwdBrowseRootsTruncated = false
	m.browseCandidates = nil
	// Also drop any in-flight browse from the previous plugin, so its answer
	// cannot land in this dialog's listing. Safe to zero: no call site ever
	// requests the empty Path, so the zero value cannot match a real response.
	m.browse = browseState{}
	// Same reasoning for an in-flight git-repo scan — whether it was this
	// dialog's own pick-list request for a prior plugin, or a still-running
	// Alt+G overlay discovery, its answer must not land in whatever setup
	// session is open when it finally arrives. Losing an in-flight Alt+G scan
	// this way is a deliberate trade: the user has since moved into Ctrl+N, and
	// pressing Alt+G again costs one keypress against a wrong-repo overlay.
	m.repoScan = repoScanState{}
	m.repoCandidates = nil
	m.recentCandidates = nil
	// Same reasoning as the repoScan reset above: an existence check still in
	// flight from the previous plugin must not land in this dialog's pick list.
	m.recentScan = recentScanState{}
	m.kubeContexts = nil
	m.kubeCursor = 0
	m.kubeScan = kubeScanState{}
	m.kubeTruncated = false
	m.resetSessionSelection()

	// Reset the sandbox row HERE — on the way IN, never on a close path, and
	// BEFORE the no-setup branch below. Three dialog exits skip the teardown,
	// and a flag surviving one of them would put the next plain create in a
	// container. The no-setup branch is the fourth: it never shows the row,
	// but handleCreatePaneSplit still reads it, so a terminal picked after an
	// sbx pane rode into that pane's sandbox (CB-14185, 2026-10-22 — "is not
	// in a writable folder of sbx sandbox" on a plain shell tab). This is
	// also where the row's visibility answer is PINNED, so a capability
	// response landing mid-dialog cannot add or remove a field under a live
	// cursor.
	m.resetSandboxField(m.createPaneDialogDest())

	// The sandbox row is not listed here on purpose: it is gated on
	// PromptsCWD, which is already the first term, so a plugin that can show
	// it always needs the dialog anyway.
	needsSetup := p != nil && (p.Command.PromptsCWD || len(p.Command.Toggles) > 0 ||
		p.Command.Discover == "kube" || p.Command.Sessions != "")
	if !needsSetup {
		return m.advanceFromPluginChoice()
	}

	// The browser's pre-fill now costs a round trip, so the dialog opens first
	// and fills in when the daemon answers.
	var browseCmd tea.Cmd
	// Refresh the capability alongside it. Docker Desktop is frequently not
	// running at login and started later, so an answer cached at attach is the
	// wrong one for most of a daemon's life. The answer lands in destSandbox
	// for the NEXT open — this dialog keeps the pinned one, deliberately.
	sandboxCmd := m.requestSandboxCap(m.createPaneDialogDest())

	if p.Command.PromptsCWD {
		if p.Command.Discover == "git" {
			base := m.setupDiscoveryBase()
			// Asked of the DAEMON, never resolved here — gitdiscover run in this
			// process stats the machine drawing the UI, which is the wrong disk
			// whenever the daemon is remote (RD-021). Whether there turn out to
			// be any candidates isn't known until the answer lands, so the
			// recent-locations/browser fallback that used to run right below
			// this branch now runs in applyGitReposPickList instead.
			browseCmd = m.requestGitRepos(m.createPaneDialogDest(), base, "", repoScanPickList, "")
		} else {
			browseCmd = m.fallbackToRecentOrBrowser()
		}
	}

	var kubeCmd tea.Cmd
	if p.Command.Discover == "kube" {
		kubeCmd = m.requestKubeContexts()
	}

	// Initialize toggle states from defaults. For mutually-exclusive groups
	// (toggles that share a non-empty Group value), at most one member can
	// default to true — if multiple are declared with default = true, the
	// last one in declaration order wins and earlier members are forced off.
	// This preserves the group invariant (at most one on) from the very
	// first render of the dialog.
	m.toggleStates = make([]bool, len(p.Command.Toggles))
	for i, t := range p.Command.Toggles {
		m.toggleStates[i] = t.Default
	}
	enforceToggleGroups(p.Command.Toggles, m.toggleStates, -1)

	m.dialogEdit = false // browser doesn't use edit mode
	m.dialog = dialogCreatePaneSetup
	return tea.Batch(tea.ClearScreen, browseCmd, kubeCmd, sandboxCmd)
}

// fallbackToRecentOrBrowser offers the recent-locations quick pick, falling
// back to the directory-browser pre-fill chain if none of those still exist
// (or there is nothing remembered at all).
//
// Shared by two callers: a PromptsCWD plugin with no git discovery goes
// straight here from enterSetupOrSplit, and the git pick list falls back to
// the exact same choice — from applyGitReposPickList — once a scan comes back
// with nothing to offer, whether that's a real "no repo here" or a failed
// scan. The two used to be one inline switch; discovery moving behind an RPC
// split it, because "did the scan find anything" is no longer known at the
// point enterSetupOrSplit returns.
func (m *Model) fallbackToRecentOrBrowser() tea.Cmd {
	// A shared destination's list comes from its own frame.
	if list := m.recentListFor(m.createPaneDialogDest()); len(list) > 0 {
		// Which of the remembered directories still exist is a question about
		// the DAEMON's disk. Answered here with os.Stat until RD-024, which
		// reads the machine drawing the UI: against a remote host every server
		// path failed that test and the pick list rendered silently empty —
		// indistinguishable from a feature that had never been used, because
		// structurally nothing had failed.
		//
		// The fallback to the browser moves with it, into applyExistingDirs:
		// whether anything survives is no longer known when this returns.
		return m.requestExistingDirs(list)
	}
	return m.initSetupBrowser()
}

// initSetupBrowser seeds the directory browser using the standard pre-fill
// chain: last selected CWD -> active pane OSC7 CWD -> home.
//
// The daemon answers each candidate, so what was a loop is now a chain: this
// asks about the first candidate and applyBrowseDir advances to the next one
// when the answer carries an Error. Stale entries are still skipped (and
// lastSelectedCWD still cleared), just one round trip apart.
//
// The home fallback is the literal "~", expanded by the DAEMON. os.UserHomeDir
// names a directory on the machine DRAWING the dialog — against a remote host
// that path does not exist there, so the chain would exhaust on every remote
// session and leave the browser empty. Locally the two are the same directory.
func (m *Model) initSetupBrowser() tea.Cmd {
	candidates := []string{m.lastSelectedCWD}
	if tab := m.activeTabModel(); tab != nil {
		if pane := tab.ActivePaneModel(); pane != nil {
			candidates = append(candidates, pane.CWD)
		}
	}
	// The LITERAL "~", deliberately — not os.UserHomeDir(). See above.
	candidates = append(candidates, "~")

	// Consecutive duplicates are dropped. The remembered directory is very
	// often the active pane's CWD, and asking twice costs a round trip to be
	// told the same thing — or, when it fails, to fail identically. It also
	// keeps the chain from ever issuing two requests with the same (Path,
	// Child) key back to back, which is the one shape the browse client's
	// staleness key cannot tell apart.
	m.browseCandidates = dedupeAdjacent(candidates)
	return m.nextBrowseCandidate()
}

// dedupeAdjacent drops runs of equal strings, preserving order. Compared
// verbatim: these are candidate paths bound for the daemon, and case-folding or
// separator-normalising them here would be this machine answering for the one
// holding the filesystem.
func dedupeAdjacent(in []string) []string {
	out := in[:0:0]
	for i, s := range in {
		if i > 0 && s == in[i-1] {
			continue
		}
		out = append(out, s)
	}
	return out
}

// nextBrowseCandidate asks about the next pre-fill candidate, skipping empty
// ones without spending a round trip on them.
//
// Returns nil once the chain is exhausted, which is what stops the browser from
// looping: the last error stays on screen and the listing stays empty, rather
// than the chain restarting from the top.
func (m *Model) nextBrowseCandidate() tea.Cmd {
	for len(m.browseCandidates) > 0 {
		dir := m.browseCandidates[0]
		m.browseCandidates = m.browseCandidates[1:]
		if dir == "" {
			continue
		}
		return m.requestBrowseDir(dir, "", "")
	}
	return nil
}

// applyBrowseResponse is the setup dialog's whole reaction to one browse
// answer: apply it, then let the pre-fill chain react to what it turned out to
// be.
//
// The chain policy lives HERE rather than inside applyBrowseDir so the
// direction of knowledge runs dialog → client and not the other way: the client
// half reports what it observed, and only this side knows what a failure means
// to a dialog that is still choosing its opening directory.
func (m *Model) applyBrowseResponse(resp ipc.BrowseDirRespPayload, gen string) tea.Cmd {
	switch m.applyBrowseDir(resp, gen) {
	case browseFailed:
		m.dropBrowseAhead()
		return m.advanceBrowseCandidates(resp.Path)
	case browseFilled:
		m.browseCandidates = nil // a candidate answered; the chain is done
		// The worktree field's choice and listing are scoped to whichever
		// directory this response just landed on. This is the directory
		// browser's actual commit point for Enter/Backspace navigation —
		// handleSetupCWDKey only issues the request, the answer lands here,
		// asynchronously — so it is where a worktree chosen for the
		// directory just left must be cleared, or submitSetupDialog would
		// read a stale worktree path against the new cwdBrowseDir. Gated
		// like applyGitReposPickList: this same client machinery answers the
		// project dialog's browser too, which has no worktree field to go
		// stale.
		// Text typed ahead of this listing may name the next level too.
		ahead := m.dirBrowseTypeAhead()
		if m.dialog == dialogCreatePaneSetup {
			return tea.Batch(m.onSetupCWDChanged(m.cwdBrowseDir), ahead)
		}
		return ahead
	}
	return nil
}

// advanceBrowseCandidates continues the pre-fill chain past a candidate the
// daemon could not list. `failed` is the request path the response echoed.
//
// An empty chain means this failure was not a pre-fill attempt — the user
// navigated somewhere unreadable — so nothing advances and nothing is
// forgotten. That check comes first for exactly that reason: browseTo abandons
// the chain, so "chain non-empty" IS "we are still pre-filling", and only there
// does a failure say something about the REMEMBERED directory rather than about
// where the user just tried to go.
func (m *Model) advanceBrowseCandidates(failed string) tea.Cmd {
	if len(m.browseCandidates) == 0 {
		return nil
	}
	if failed != "" && failed == m.lastSelectedCWD {
		m.lastSelectedCWD = "" // clear stale memory
	}
	return m.nextBrowseCandidate()
}

// applyGitReposPickList is the setup dialog's whole reaction to a git pick-list
// discovery response that came back without an error: populate the candidate
// list, or — if the scan genuinely found nothing — fall back to the same
// recent-locations/browser chain a non-git PromptsCWD plugin uses.
//
// discover_client.go's applyGitRepos deliberately holds none of this policy —
// see its doc comment — because the pick list is only one of two callers and
// what a response MEANS to it (a candidate list to render, a cap to enforce,
// a fallback to run) is dialog-specific knowledge the client half has no
// business carrying.
//
// Dropped if the setup dialog has since closed (Esc, submit, or a different
// plugin selected — all of which change m.dialog away from
// dialogCreatePaneSetup): applying it would populate a pick list nobody is
// looking at, or worse, one belonging to whatever setup the user opened next.
func (m *Model) applyGitReposPickList(repos []string) tea.Cmd {
	if m.dialog != dialogCreatePaneSetup {
		return nil
	}
	m.repoCandidates = repos
	if len(m.repoCandidates) > maxRepoCandidates {
		m.repoCandidates = m.repoCandidates[:maxRepoCandidates]
	}
	if len(m.repoCandidates) == 0 {
		return m.fallbackToRecentOrBrowser()
	}
	// Pre-select the first git candidate so Enter-through submits it. Routed
	// through onSetupCWDChanged like every other site that commits a browsed
	// directory — reachable on dialog RE-ENTRY (a prior plugin's worktree
	// choice is otherwise still sitting in m.selectedWorktree here) even
	// though enterSetupOrSplit already clears it on ordinary entry; one call
	// site cannot get this wrong twice.
	m.onSetupCWDChanged(m.repoCandidates[0])
	m.cwdBrowseCursor = 0
	return nil
}

// applyGitReposPickListError is the pick list's reaction to a failed scan.
//
// The fallback is identical to applyGitReposPickList's "found nothing" case —
// the dialog still needs a CWD from somewhere — but a failure must not be
// indistinguishable from "no repositories here", which is a real, confidently
// reportable finding. The flash is what keeps the two apart; discover_client.go
// has already logged the underlying error.
func (m *Model) applyGitReposPickListError() tea.Cmd {
	if m.dialog != dialogCreatePaneSetup {
		return nil
	}
	// Already nil from enterSetupOrSplit's reset — set explicitly anyway so
	// this function states the "empty pick list" guarantee itself rather than
	// relying on that reset never changing.
	m.repoCandidates = nil
	m.setErrorFlash("repo scan failed")
	return tea.Batch(m.flashCmd(), m.fallbackToRecentOrBrowser())
}

// browseTo issues a user-driven navigation request.
//
// It abandons any pre-fill chain still in flight: the user has said where they
// want to be, and bouncing them to a fallback directory because THIS request
// failed would move the browser somewhere nobody asked for. Also clears the
// clipboard error, which belongs to the previous keystroke.
func (m *Model) browseTo(path, child, selectName string) tea.Cmd {
	m.browseCandidates = nil
	m.cwdInputError = ""
	return m.requestBrowseDir(path, child, selectName)
}

// browseUp navigates one level up, using the daemon's own answer for what that
// means. Nothing here computes a parent: separators and the set of filesystem
// roots are properties of the machine holding the disk.
func (m *Model) browseUp() tea.Cmd {
	if m.cwdBrowseDir == "" {
		return nil // already showing the root list; nothing above it
	}
	if m.cwdBrowseParent == "" {
		// At a filesystem root. Above it is the root list when the daemon
		// reported one (Windows drives) and nothing at all when it did not
		// (Unix, where "/" has no parent).
		if len(m.cwdBrowseRoots) > 0 {
			m.showRootsList()
		}
		return nil
	}
	// selectName keeps the user oriented: the cursor lands on the folder they
	// just left rather than at the top of the parent listing.
	return m.browseTo(m.cwdBrowseParent, "", browseLeaf(m.cwdBrowseDir, m.cwdBrowseParent))
}

// browseLeaf returns the final element of dir, given the parent the daemon
// reported for it.
//
// Derived by subtracting one daemon-supplied string from the other rather than
// with filepath.Base, which splits on the LOCAL platform's separators: a Unix
// client would read `C:\srv\work` as a single element and a Windows client
// would mis-split a path containing a literal backslash. Both inputs come from
// the same machine, so their difference is the leaf whatever its separator is.
//
// Degrades to "" when the two do not line up, which simply leaves the cursor at
// the top of the parent listing.
func browseLeaf(dir, parent string) string {
	if parent == "" || !strings.HasPrefix(dir, parent) {
		return ""
	}
	return strings.Trim(dir[len(parent):], `/\`)
}

// showRootsList renders the daemon-reported filesystem roots as the listing.
// cwdBrowseDir = "" is the existing "showing the root list, not inside any
// directory" sentinel.
func (m *Model) showRootsList() {
	m.cwdBrowseDir = ""
	m.cwdBrowseParent = ""
	m.cwdBrowseEntries = m.cwdBrowseRoots
	m.cwdBrowseCursor = 0
	m.cwdBrowseScroll = 0
	m.cwdInputError = ""
	m.browse.err = ""
	// Swapped, not cleared. Carrying the previous directory's cap forward would
	// warn about a listing no longer on screen, but the root list is not
	// automatically complete either: the daemon abandons the sweep after a
	// couple of unresponsive drives, and a drive missing for that reason is
	// indistinguishable from one that was never mapped.
	m.cwdBrowseTruncated = m.cwdBrowseRootsTruncated

	// The root list IS a new browsed "directory" (cwdBrowseDir just changed to
	// "" above), reached by ordinary "up" navigation from a filesystem root —
	// browseUp calls this directly, without a round trip, so the reset belongs
	// here rather than only in applyBrowseResponse. Gated like that site: this
	// function is ALSO called from the project dialog's browseUp
	// (projectdialog.go), which has no worktree field to go stale, and must
	// stay untouched by setup-dialog policy.
	if m.dialog == dialogCreatePaneSetup {
		m.onSetupCWDChanged("")
	}
}

// applyBrowseListing fills the directory browser from an already-resolved
// listing. Only directories are shown; ".." is prepended when showUp is set.
//
// Split from the read above so the browser can be fed from the daemon (RD-020)
// without duplicating any of this. The signature is deliberately the shape a
// BrowseDirRespPayload arrives in — entries carry IsDir because the daemon
// reports files too, and showUp is a decision the SERVER makes: it owns both
// the "is this a root" test and, on Windows, the drive list, neither of which
// the client can compute for a filesystem it cannot see.
//
// Sorting is case-insensitive here rather than relying on the daemon's order.
// The daemon sorts directories first so its entry cap cannot strip every
// folder from a large listing; that is a cap-safety measure, not a
// presentation choice, and presentation belongs on this side.
func (m *Model) applyBrowseListing(resolved string, entries []ipc.BrowseEntry, showUp bool, selectName string) {
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir {
			dirs = append(dirs, e.Name)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i]) < strings.ToLower(dirs[j])
	})

	listing := make([]string, 0, len(dirs)+1)
	if showUp {
		listing = append(listing, "..")
	}
	listing = append(listing, dirs...)

	m.cwdBrowseDir = resolved
	m.cwdBrowseEntries = listing
	m.cwdBrowseCursor = 0
	m.cwdBrowseScroll = 0

	// Position the cursor on the requested entry if asked.
	if selectName != "" {
		for i, name := range listing {
			if name == selectName {
				m.cwdBrowseCursor = i
				break
			}
		}
	}
	// A filter can still be set when a listing lands (a pre-fill answer, or
	// the level a typed separator just descended into): the cursor must be on
	// a row the filter shows, and the scroll counts those rows.
	// A query typed while this listing was on its way was matched against the
	// previous level; put the cursor on its best match here. That outranks
	// selectName: after "../rep" the user asked for rep, not for the folder
	// they came from.
	m.snapBrowseCursor(m.filterQueryFor(m.dirBrowseScope()) != "")
}

// browserVisibleRows is the height of the directory browser viewport.
const browserVisibleRows = 12

// truncatedHintPrefix marks a listing the daemon capped.
//
// Deliberately says "hidden" rather than naming a number: the cap counts
// ENTRIES, the browser shows DIRECTORIES, and the daemon sorts directories
// ahead of files before capping — so a capped listing may have lost only files
// and still show every folder. The client cannot tell the two apart, and the
// honest claim it can always make is that the answer is partial. Quoting a
// count here would be precise about the wrong thing.
const truncatedHintPrefix = "⚠ capped, some entries hidden  "

// maxRepoCandidates bounds the setup-dialog pick list: the dialog has no
// scroll machinery for this mode, so the list must fit the box. Overflow
// repos remain reachable via the Browse… escape hatch.
const maxRepoCandidates = 10

// maxKubeContexts bounds the kube-context pick list (discover="kube"). Like
// the repo list it has no scroll machinery; "Default context" is always
// available, so an overflowing kubeconfig still spawns a usable pane.
const maxKubeContexts = 50

// enforceToggleGroups applies the mutual-exclusion invariant to `states`:
// within each non-empty Group, at most one member may be true. When a
// specific toggle has just been turned on, pass its index as `winner` so
// the other members of its group are turned off. When called without a
// specific winner (initial defaults), `winner` should be -1 and each
// group is collapsed to its last-declared true member (so declaration
// order acts as a tiebreaker when multiple defaults are true).
//
// Toggles whose Group is empty are never touched — they remain
// independent checkboxes.
func enforceToggleGroups(toggles []plugin.Toggle, states []bool, winner int) {
	if len(toggles) == 0 || len(states) == 0 {
		return
	}
	if winner >= 0 && winner < len(toggles) {
		group := toggles[winner].Group
		if group == "" {
			return
		}
		for i, t := range toggles {
			if i == winner {
				continue
			}
			if i < len(states) && t.Group == group {
				states[i] = false
			}
		}
		return
	}
	// No explicit winner: per group, keep only the last true member.
	lastOn := make(map[string]int)
	for i, t := range toggles {
		if t.Group == "" || i >= len(states) || !states[i] {
			continue
		}
		lastOn[t.Group] = i
	}
	for i, t := range toggles {
		if t.Group == "" || i >= len(states) || !states[i] {
			continue
		}
		if lastOn[t.Group] != i {
			states[i] = false
		}
	}
}

// setupFieldCount returns the number of focusable fields in the setup dialog:
// CWD (if PromptsCWD) + kube context (if discover="kube") + one per toggle +
// worktree picker (if PromptsCWD) + session picker (if sessions is set) + 1
// for the Continue button.
func (m Model) setupFieldCount(p *plugin.PanePlugin) int {
	n := len(p.Command.Toggles) + 1 // +1 for Continue
	if p.Command.PromptsCWD {
		n++
	}
	if p.Command.Discover == "kube" {
		n++
	}
	if p.Command.PromptsCWD {
		n++ // the worktree field, scoped to the CWD above it
	}
	if m.showSandboxField(p) {
		n++
	}
	if m.showSandboxAuthField(p) {
		n++
	}
	if m.showSessionField(p) {
		n++
	}
	return n
}

// showSessionField reports whether the setup dialog offers the resume picker.
//
// Hidden while the sandbox row is ON, and that is a correctness rule rather
// than tidiness. The picker lists the sessions of whichever Claude config
// directory the DAEMON resolves — its own — while a sandbox pane gets a fresh
// per-pane directory created at spawn. A brand-new container has no prior
// sessions by construction, so offering the host's would let the user pick a
// conversation the container has never seen and get "No conversation found".
// Showing nothing is the honest answer.
//
// All three enumerations of the field list route through here, for the reason
// the sandbox row's own gate does: the count, the kind and the renderer's
// separate walk must agree, or the cursor lands on a row nothing draws.
func (m Model) showSessionField(p *plugin.PanePlugin) bool {
	return p.Command.Sessions != "" && !m.sandboxOn
}

// showSandboxField reports whether the setup dialog offers the sandbox row.
//
// Gated on the PINNED answer, not the live one: the capability is fetched
// asynchronously and re-probed on a timer, so reading it live would add or
// remove a row while the user's cursor is on the field list — changing what
// setupFieldKind means for an index the key handler is already holding.
//
// Gated on PromptsCWD because a sandbox mounts the checkout the CWD step
// settles on; a plugin that never asks for one has nothing to mount.
func (m Model) showSandboxField(p *plugin.PanePlugin) bool {
	return p.Command.PromptsCWD && m.sandboxDialogAvail
}

// setupFieldKind reports what field is at the given cursor index in the setup
// dialog. Returns "cwd", "kube", "toggle" (with toggleIdx), "worktree", "sandbox",
// "session", or "continue".
//
// Order is CWD → kube → toggles → worktree → sandbox → session → Continue. The worktree
// picker stays downstream of CWD because its contents are scoped to that
// directory, and upstream of the session picker because the session listing is
// scoped to whichever directory the worktree choice settles on. The session
// picker sits last because it is the only field that expands: keeping it below
// the fixed-height rows means focusing it does not shift them.
func (m Model) setupFieldKind(p *plugin.PanePlugin, cursor int) (kind string, toggleIdx int) {
	i := cursor
	if p.Command.PromptsCWD {
		if i == 0 {
			return "cwd", -1
		}
		i--
	}
	if p.Command.Discover == "kube" {
		if i == 0 {
			return "kube", -1
		}
		i--
	}
	if i < len(p.Command.Toggles) {
		return "toggle", i
	}
	i -= len(p.Command.Toggles)
	if p.Command.PromptsCWD {
		if i == 0 {
			return "worktree", -1
		}
		i--
	}
	// Between worktree and session on purpose: the sandbox mounts whatever
	// directory the worktree choice settles on, and the session listing is
	// scoped to the directory the sandbox choice then relocates.
	if m.showSandboxField(p) {
		if i == 0 {
			return "sandbox", -1
		}
		i--
	}
	// Directly under the switch it belongs to, and present only while that
	// switch is on — it describes how THAT container authenticates.
	if m.showSandboxAuthField(p) {
		if i == 0 {
			return "sandboxauth", -1
		}
		i--
	}
	if m.showSessionField(p) {
		if i == 0 {
			return "session", -1
		}
		i--
	}
	return "continue", -1
}

// handleCreatePaneSetupKey handles keystrokes in dialogCreatePaneSetup.
func (m Model) handleCreatePaneSetupKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.pluginRegistry.Get(m.selectedPlugin)
	if p == nil {
		m.dialog = dialogCreatePane
		m.createPaneStep = 1
		return m, tea.ClearScreen
	}

	key := msg.String()
	kind, togIdx := m.setupFieldKind(p, m.setupFieldCursor)

	// The session detail panel takes Esc before the dialog does — while it is
	// open Esc means "close this panel", not "abandon the whole setup dialog".
	// Checked ahead of the shared Esc branch below because that one returns
	// unconditionally.
	if kind == "session" && m.sessionDetail.open && key == "esc" {
		m.closeSessionDetail()
		return m, nil
	}

	// The open name field takes Esc for the same reason, and needs it for a
	// sharper one: handleWorktreeNameKey documents Esc as abandoning the
	// new-branch row, but the shared branch below returns unconditionally, so
	// that case was unreachable from the keyboard — Esc backed out of pane
	// creation entirely and the typed branch was never abandoned at all. It is
	// the only way to undo a name now that tabbing away commits one; backspace
	// to empty was otherwise the whole vocabulary. Routed INTO the field
	// handler rather than clearing here, so "abandon" has one definition and
	// the field handler's own coverage describes something reachable.
	if kind == "worktree" && m.worktreeNaming && key == "esc" {
		return m.handleWorktreeNameKey(key)
	}

	// A live search takes Esc for the same reason: the first Esc clears it,
	// and only an Esc on an empty search backs out of pane creation.
	if kind == "worktree" && m.worktreeFilter != "" && key == "esc" {
		return m.handleSetupWorktreeKey(p, key)
	}

	// The list filter gets first refusal on the three list fields, after the
	// pre-checks above (the detail panel's Esc is its own) and BEFORE the
	// shared Esc branch below, which returns unconditionally: the first Esc
	// clears a filter, and only an Esc with no filter backs out of the dialog.
	// The sub-handlers take the key as a string, so this is the last point
	// that still holds the typed text.
	switch kind {
	case "cwd":
		if pick, _ := m.activeCWDPick(); len(pick) > 0 {
			if m.filterKey(msg, (*Model).snapPickCursor) {
				return m, nil
			}
		} else if spent, cmd := m.dirBrowseFilterKey(msg, setupBrowseOps(p)); spent {
			return m, cmd
		}
	case "kube":
		if m.filterKey(msg, (*Model).snapKubeCursor) {
			return m, nil
		}
	case "session":
		if !m.sessionDetail.open && m.filterKey(msg, (*Model).snapSessionCursor) {
			return m, nil
		}
	}

	// Esc and Tab/Shift+Tab work the same regardless of which field is focused.
	switch key {
	case "esc":
		if len(p.Command.FormFields) > 0 {
			m.dialog = dialogInstanceForm
			// The instance-form flow lives at step 2; restore that explicitly
			// rather than relying on whatever value happened to be left in
			// createPaneStep before the setup dialog was opened.
			m.createPaneStep = 2
		} else {
			m.dialog = dialogCreatePane
			m.createPaneStep = 1
		}
		m.cwdInputError = ""
		m.dialogEdit = false
		m.dialogCursor = 0
		return m, tea.ClearScreen

	case "tab":
		return m.moveSetupCursor(p, 1)

	case "shift+tab":
		return m.moveSetupCursor(p, -1)
	}

	// Field-specific behavior.
	switch kind {
	case "cwd":
		return m.handleSetupCWDKey(p, key)

	case "kube":
		return m.handleSetupKubeKey(p, key)

	case "toggle":
		switch key {
		case " ", "space":
			if togIdx >= 0 && togIdx < len(m.toggleStates) {
				m.toggleStates[togIdx] = !m.toggleStates[togIdx]
				// If this toggle belongs to a mutual-exclusion group and
				// was just turned ON, turn OFF the other members of the
				// same group. Turning OFF is always safe (leaves the
				// group fully unselected — a valid state).
				if m.toggleStates[togIdx] {
					enforceToggleGroups(p.Command.Toggles, m.toggleStates, togIdx)
				}
			}
			return m, nil
		case "up", "k":
			return m.moveSetupCursor(p, -1)
		case "down", "j":
			return m.moveSetupCursor(p, 1)
		case "enter":
			return m.submitSetupDialog(p)
		}
		return m, nil

	case "worktree":
		return m.handleSetupWorktreeKey(p, key)

	case "sandboxauth":
		// A two-way choice: arrows and space, never typing. Tab and Enter fall
		// through to the shared branches below, like every other row.
		if m.handleSandboxAuthFieldKey(msg) {
			return m, nil
		}
		switch key {
		case "up", "k":
			return m.moveSetupCursor(p, -1)
		case "down", "j":
			return m.moveSetupCursor(p, 1)
		case "enter":
			return m.submitSetupDialog(p)
		}
		return m, nil

	case "sandbox":
		// The row consumes space and, while enabled, printable text. It
		// deliberately does NOT consume Tab or Enter, so navigation and
		// submit always reach the branches below.
		if m.handleSandboxFieldKey(msg) {
			if key == "left" || key == "right" {
				return m, m.followSbxAttachFolder()
			}
			return m, nil
		}
		switch key {
		case "up", "k":
			return m.moveSetupCursor(p, -1)
		case "down", "j":
			return m.moveSetupCursor(p, 1)
		case "enter":
			return m.submitSetupDialog(p)
		}
		return m, nil

	case "session":
		return m.handleSetupSessionKey(p, key)

	case "continue":
		switch key {
		case "up", "k":
			return m.moveSetupCursor(p, -1)
		case "down", "j":
			return m.moveSetupCursor(p, 1)
		case "enter":
			return m.submitSetupDialog(p)
		}
		return m, nil
	}
	return m, nil
}

// moveSetupCursor advances the setup-dialog field cursor by delta (wrapping)
// and runs whatever the newly focused field needs on arrival.
//
// Every cursor move routes through here — Tab, Shift+Tab, and the up/down keys
// on the toggle and Continue rows — which is what makes the session field's
// lazy scan fire no matter which direction the cursor arrives from.
func (m Model) moveSetupCursor(p *plugin.PanePlugin, delta int) (tea.Model, tea.Cmd) {
	n := m.setupFieldCount(p)
	if n <= 0 {
		return m, nil
	}
	// Leaving the worktree field with a new branch name checks it, so a name
	// that was never Entered shows its error too. The unfocused row keeps
	// drawing it (renderSetupWorktreeField) while the name is invalid.
	if kind, _ := m.setupFieldKind(p, m.setupFieldCursor); kind == "worktree" && m.worktreeNewBranch != "" {
		m.worktreeErr = m.worktrees.validateNewBranch(m.worktreeNewBranch)
	}
	m.setupFieldCursor = ((m.setupFieldCursor+delta)%n + n) % n
	// Sequenced deliberately rather than inlined into the return: the call has
	// a pointer receiver and mutates the same `m` being returned, and Go does
	// not specify the evaluation order of a return statement's operands
	// relative to a call among them. It happens to work inlined today; written
	// this way it cannot silently stop working, which would leave the field
	// stuck with a request in flight whose echoed CWD never matches.
	cmd := m.onSetupFieldFocused(p)
	return m, cmd
}

// onSetupFieldFocused runs the side effect the now-focused field needs. Two
// fields fetch lazily, on first focus, rather than when the dialog opens: a
// fresh pane with no worktree and no resumed session — the common case —
// performs no extra I/O at all.
func (m *Model) onSetupFieldFocused(p *plugin.PanePlugin) tea.Cmd {
	switch kind, _ := m.setupFieldKind(p, m.setupFieldCursor); kind {
	case "session":
		return m.ensureSessionScan()
	case "worktree":
		if m.cwdBrowseDir == "" {
			// Nothing browsed yet — or the Windows roots list, where every
			// row IS a root rather than a child of some directory. Asking
			// here would have the daemon answer from ITS OWN default CWD,
			// listing worktrees of a repository nothing on screen names.
			return nil
		}
		if m.worktrees.pending {
			return nil
		}
		if m.worktrees.loaded && m.worktrees.err == "" && m.worktrees.path == m.cwdBrowseDir {
			return nil
		}
		return m.requestWorktrees(m.cwdBrowseDir)
	}
	return nil
}

// handleSetupSessionKey processes keystrokes when the session picker is
// focused. Row 0 is "New session" (no --resume); rows 1..N are the sessions
// recorded for the selected directory, newest first.
//
// Enter on a selectable row commits it and submits the dialog, matching the
// kube field. Enter on a row another live pane already holds is refused — the
// cursor still lands there so the footer can explain why.
func (m Model) handleSetupSessionKey(p *plugin.PanePlugin, key string) (tea.Model, tea.Cmd) {
	// The rows as the filter leaves them. The cursor stays a source index, so
	// commitSessionSelection and the detail panel read it unchanged.
	view := m.sessionView()
	// Paging matters more here than in the directory browser: a long-lived
	// project can hold 200 sessions, and arrow-only navigation would cost 200
	// keypresses to reach the oldest.
	page := m.sessionVisibleRows()

	// Moving with the detail panel open re-reads for the newly highlighted row,
	// so the panel is a mode you browse in rather than something to reopen per
	// session. ensureSessionDetail is a no-op when the row has not changed, so
	// a clamped move at either end costs nothing.
	move := func(to int) (tea.Model, tea.Cmd) {
		m.sessionCursor = to
		m.adjustSessionScroll()
		if m.sessionDetail.open {
			return m, m.ensureSessionDetail()
		}
		return m, nil
	}

	switch key {
	case "i":
		if m.sessionDetail.open {
			m.closeSessionDetail()
			return m, nil
		}
		// A filter that matches nothing leaves the cursor on a row that is
		// not on screen; there is nothing to show details of.
		if m.filterHides(view, m.sessionCursor) {
			return m, nil
		}
		m.sessionDetail.open = true
		return m, m.ensureSessionDetail()

	case "up", "k":
		return move(moveInView(view, m.sessionCursor, -1))

	case "down", "j":
		return move(moveInView(view, m.sessionCursor, 1))

	case "pgup":
		return move(moveInView(view, m.sessionCursor, -page))

	case "pgdown":
		return move(moveInView(view, m.sessionCursor, page))

	case "home":
		return move(edgeInView(view, m.sessionCursor, false))

	case "end":
		return move(edgeInView(view, m.sessionCursor, true))

	case "enter":
		if m.filterHides(view, m.sessionCursor) {
			return m, nil
		}
		if !m.commitSessionSelection() {
			return m, nil
		}
		return m.submitSetupDialog(p)
	}
	return m, nil
}

// handleSetupCWDKey processes keystrokes when the CWD browser field is focused.
// The browser shows a scrollable directory listing; arrows navigate, Enter
// descends/ascends, and Ctrl+V pastes a path to jump there.
func (m Model) handleSetupCWDKey(p *plugin.PanePlugin, key string) (tea.Model, tea.Cmd) {
	if pick, _ := m.activeCWDPick(); len(pick) > 0 {
		return m.handleSetupPickKey(p, key)
	}
	return m.handleDirBrowseKey(key, setupBrowseOps(p))
}

// activeCWDPick returns the pick list currently offered by the CWD field and
// whether it is the recent-locations list (vs. discovered git repos). Git
// candidates take priority when both are present. An empty result means the
// field is in directory-browser mode.
func (m Model) activeCWDPick() (pick []string, isRecent bool) {
	if len(m.repoCandidates) > 0 {
		return m.repoCandidates, false
	}
	return m.recentCandidates, len(m.recentCandidates) > 0
}

// handleSetupPickKey processes keystrokes when the CWD field is in pick-list
// mode — either discover="git" repo candidates or recent locations. Rows are
// the candidates plus one trailing "Browse…" escape hatch. cwdBrowseCursor is
// the row cursor and cwdBrowseDir mirrors the highlighted candidate so
// submitSetupDialog's selectedCWD = setupSpawnDir() capture sees it (via
// cwdBrowseDir, unless a worktree is also chosen — see setupSpawnDir).
func (m Model) handleSetupPickKey(p *plugin.PanePlugin, key string) (tea.Model, tea.Cmd) {
	pick, _ := m.activeCWDPick()
	// Rows are the candidates plus one trailing "Browse…" (index len(pick)),
	// as the filter leaves them. The cursor stays a source index.
	view := m.pickView()

	// move keeps cwdBrowseDir aligned with the highlighted candidate row. Not
	// synced when the cursor is on the "Browse…" row. Routed through
	// onSetupCWDChanged, not a bare assignment: previewing a different
	// candidate is exactly "the browsed directory moved", and a worktree
	// chosen for the PREVIOUS highlight must not survive onto this one.
	move := func(to int) {
		if to == m.cwdBrowseCursor {
			return
		}
		m.cwdBrowseCursor = to
		if to < len(pick) {
			m.onSetupCWDChanged(pick[to])
		}
	}

	switch key {
	case "up", "k":
		move(moveInView(view, m.cwdBrowseCursor, -1))
		return m, nil

	case "down", "j":
		move(moveInView(view, m.cwdBrowseCursor, 1))
		return m, nil

	case "pgup":
		move(moveInView(view, m.cwdBrowseCursor, -listPageRows))
		return m, nil

	case "pgdown":
		move(moveInView(view, m.cwdBrowseCursor, listPageRows))
		return m, nil

	case "home":
		move(edgeInView(view, m.cwdBrowseCursor, false))
		return m, nil

	case "end":
		move(edgeInView(view, m.cwdBrowseCursor, true))
		return m, nil

	case "enter":
		// A filter that matches nothing leaves the cursor on a row that is
		// not on screen; Enter must not open it.
		if m.filterHides(view, m.cwdBrowseCursor) {
			return m, nil
		}
		if m.cwdBrowseCursor == len(pick) {
			// Browse… — drop pick mode, fall back to the directory browser
			// with its normal pre-fill chain.
			m.repoCandidates = nil
			m.recentCandidates = nil
			m.onSetupCWDChanged("")
			m.cwdBrowseCursor = 0
			return m, m.initSetupBrowser()
		}
		// Selecting a candidate submits the dialog (the folder IS the answer
		// to the CWD question; toggles keep their defaults unless the user
		// tabbed to them first).
		m.onSetupCWDChanged(pick[m.cwdBrowseCursor])
		return m.submitSetupDialog(p)
	}
	return m, nil
}

// handleSetupKubeKey processes keystrokes when the kube-context field is
// focused (discover="kube"). Row 0 is the "Default context" (no --context
// flag — k9s uses the kubeconfig current-context); rows 1..N are the
// discovered contexts. kubeCursor is the row index; submitSetupDialog reads it
// to inject --context.
func (m Model) handleSetupKubeKey(p *plugin.PanePlugin, key string) (tea.Model, tea.Cmd) {
	// Rows as the filter leaves them. kubeCursor stays a source index — it IS
	// the committed value submitSetupDialog reads.
	view := m.kubeView()
	switch key {
	case "up", "k":
		m.kubeCursor = moveInView(view, m.kubeCursor, -1)
		return m, nil

	case "down", "j":
		m.kubeCursor = moveInView(view, m.kubeCursor, 1)
		return m, nil

	case "pgup":
		m.kubeCursor = moveInView(view, m.kubeCursor, -listPageRows)
		return m, nil

	case "pgdown":
		m.kubeCursor = moveInView(view, m.kubeCursor, listPageRows)
		return m, nil

	case "home":
		m.kubeCursor = edgeInView(view, m.kubeCursor, false)
		return m, nil

	case "end":
		m.kubeCursor = edgeInView(view, m.kubeCursor, true)
		return m, nil

	case "enter":
		// A filter that matches nothing leaves the cursor on a context that is
		// not on screen; submitting would launch with it unseen.
		if m.filterHides(view, m.kubeCursor) {
			return m, nil
		}
		return m.submitSetupDialog(p)
	}
	return m, nil
}

// handleSetupWorktreeKey moves the cursor within the worktree list and commits
// a choice.
//
// A disabled row still ACCEPTS the cursor and refuses Enter, rather than being
// skipped: the row exists to explain why that worktree is unavailable, and a
// row the cursor cannot reach explains nothing. Same choice the resume picker
// makes for an in-use session.
//
// Enter here only COMMITS the choice — unlike the kube/session/pick fields it
// does not submit the dialog, since a chosen worktree is still one of several
// fields the user may want to adjust (toggles, session) before Continue.
//
// Any other printable key TYPES INTO THE SEARCH (worktreeFilter), which narrows
// the rows to the worktrees whose branch or path contains the text. That costs
// j/k as cursor keys — the same trade the name field makes, for the same reason:
// a list that can be typed into cannot also move on two of the letters a name
// contains. Up/Down still move.
func (m Model) handleSetupWorktreeKey(p *plugin.PanePlugin, key string) (tea.Model, tea.Cmd) {
	// Inert in the four one-line states — the same gate the renderer applies —
	// rather than silently accumulating keystrokes into a search or a name
	// nothing is displaying. Gated on the STATE and not on an empty row list: a
	// search that matches nothing has no rows either, and the way out of it is
	// a backspace this handler must still take.
	if !m.worktreeFieldInteractive() {
		return m, nil
	}
	// Naming a new branch swallows the list keys: j/k are letters a branch name
	// may legitimately contain, so cursor movement and typing cannot share the
	// same handler state.
	if m.worktreeNaming {
		return m.handleWorktreeNameKey(key)
	}
	rows := m.worktreeRows()
	// The listing can be replaced under a cursor set against the old one
	// (applyWorktreeList does not reset it), so the index is clamped before it
	// is ever used as one.
	if m.worktreeCursor > len(rows)-1 {
		m.worktreeCursor = max(len(rows)-1, 0)
	}
	switch key {
	case "up":
		if m.worktreeCursor > 0 {
			m.worktreeCursor--
		}
	case "down":
		if m.worktreeCursor < len(rows)-1 {
			m.worktreeCursor++
		}
	case "enter":
		if len(rows) == 0 {
			return m, nil // a search with nothing to commit
		}
		row := rows[m.worktreeCursor]
		if row.disabled {
			return m, nil
		}
		if row.path == worktreeNewRowPath {
			// Enter opens the name field rather than committing: the branch
			// IS the identity of the work, so it has to be typed before this
			// row means anything.
			m.worktreeNaming = true
			m.selectedWorktree = ""
			m.selectedSessionID = ""
			return m, nil
		}
		m.worktreeNaming = false
		m.worktreeNewBranch = ""
		m.selectedWorktree = row.path
		// The session listing is scoped to the directory the pane will spawn
		// in, which this just changed. Clearing here is the responsive half;
		// submitSetupDialog's guard is the load-bearing one, since the user
		// can reach Continue without re-focusing the session field.
		m.selectedSessionID = ""
		// A search that found its row is done. It is dropped here rather than
		// left standing, and the cursor lands on the chosen row of the FULL
		// list, so what the field shows next is the choice in its context — a
		// narrowed list with one mark in it says nothing about what else there
		// was.
		if m.worktreeFilter != "" {
			m.worktreeFilter = ""
			rows = m.worktreeRows()
			m.worktreeCursor = 0
			for i, r := range rows {
				if r.path == row.path {
					m.worktreeCursor = i
					break
				}
			}
			m.worktreeScroll, _ = historyWindow(len(rows), m.worktreeCursor, 0, m.worktreeVisibleRows())
		}
		return m, nil
	case "backspace":
		if n := len(m.worktreeFilter); n > 0 {
			// Rune-safe, for the reason the name field's backspace is.
			_, size := utf8.DecodeLastRuneInString(m.worktreeFilter)
			m.worktreeFilter = m.worktreeFilter[:n-size]
		}
		m.worktreeCursor, m.worktreeScroll = 0, 0
		return m, nil
	case "esc":
		// Reached only with a search on screen: handleCreatePaneSetupKey
		// routes Esc here ahead of its own dialog-closing branch exactly then.
		m.worktreeFilter = ""
		m.worktreeCursor, m.worktreeScroll = 0, 0
		return m, nil
	default:
		// BOTH spellings of the space key, the pair handleConfirmKey and
		// handleRenameKey already match: Bubble Tea v2 reports a real press as
		// the NAME "space" while a pasted or synthesised one arrives as " ".
		// The rune-count test below accepts the second and silently drops the
		// first, and a directory name may legitimately contain a space — so
		// without this the search can never reach such a worktree.
		if key == "space" {
			key = " "
		}
		// One rune per key is what separates a typed character from a named
		// key ("f5", "ctrl+a") — the same test the name field applies.
		// Bounded at ingest: the value is rendered on every frame, and the
		// row it renders on truncates rather than wraps, so an unbounded one
		// would be invisible past the edge and costly to draw regardless.
		if utf8.RuneCountInString(key) == 1 && utf8.RuneCountInString(m.worktreeFilter) < worktreeFilterCap {
			m.worktreeFilter += key
			// Every change starts the cursor over on the first match: the row
			// it was on may no longer be in the list, and the first match is
			// the one Enter is most often meant for.
			m.worktreeCursor, m.worktreeScroll = 0, 0
		}
		return m, nil
	}
	// Reuses historyWindow rather than a second, near-identical
	// implementation: same shape — re-derive the scroll origin from the
	// cursor, don't trust a stored one, because render must not depend on
	// Update having run (a WindowSizeMsg can shrink worktreeVisibleRows()
	// between the two).
	m.worktreeScroll, _ = historyWindow(len(rows), m.worktreeCursor, m.worktreeScroll, m.worktreeVisibleRows())
	return m, nil
}

// handleWorktreeNameKey edits the new branch's name.
//
// Validated on Enter through worktreeState.validateNewBranch: the same
// gitworktree.ValidateBranch the daemon runs, plus a test against the branches
// the listing reported. The daemon is the authority (any IPC client can send
// anything), but a round trip to learn about a typo is a bad dialog, and here
// the message lands beside the field the user typed into — where a name git will
// refuse costs a keystroke to correct rather than a create that produces no pane.
//
// Esc abandons the new-branch row entirely rather than merely closing the
// input: a half-typed name left behind would be committed by the next Enter on
// Continue, spawning a pane on a branch the user backed out of.
func (m Model) handleWorktreeNameKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc":
		m.worktreeNaming = false
		m.worktreeNewBranch = ""
		m.worktreeErr = ""
		return m, nil
	case "enter":
		if msg := m.worktrees.validateNewBranch(m.worktreeNewBranch); msg != "" {
			m.worktreeErr = msg
			return m, nil
		}
		m.worktreeErr = ""
		m.worktreeNaming = false
		return m, nil
	case "backspace":
		if n := len(m.worktreeNewBranch); n > 0 {
			// Rune-safe: a branch name may carry non-ASCII, and lopping a byte
			// off a multi-byte rune leaves invalid UTF-8 for lipgloss to
			// measure.
			_, size := utf8.DecodeLastRuneInString(m.worktreeNewBranch)
			m.worktreeNewBranch = m.worktreeNewBranch[:n-size]
		}
		m.worktreeErr = ""
		return m, nil
	default:
		if len(key) == 1 || utf8.RuneCountInString(key) == 1 {
			m.worktreeNewBranch += key
			m.worktreeErr = ""
		}
		return m, nil
	}
}

// submitSetupDialog commits the browser-selected directory and toggle states,
// then advances the create-pane flow to the split-direction step.
func (m Model) submitSetupDialog(p *plugin.PanePlugin) (tea.Model, tea.Cmd) {
	if p.Command.PromptsCWD {
		m.selectedCWD = m.setupSpawnDir()
		// Tab and Shift+Tab are handled by handleCreatePaneSetupKey BEFORE the
		// field dispatch, so they never reach handleWorktreeNameKey — the name
		// field cannot swallow them. Tabbing away therefore arrives here with
		// worktreeNaming still set and the branch intact, and the field goes on
		// RENDERING it: any non-empty name draws the "new branch <name>"
		// summary once the field is blurred.
		//
		// This used to clear the name on that basis ("still being typed is not
		// a choice"), which contradicted what was on screen — the create fell
		// through to an ordinary one and the pane spawned in the REPOSITORY
		// ROOT, with no worktree, no git invocation and no error. That is the
		// silent relocation the whole feature exists to prevent, reached by
		// nothing more exotic than Tab.
		//
		// Closing the mode is still right; keeping the name is what makes the
		// dialog do what it shows. A genuinely incomplete name is caught by the
		// validation below, which refuses the submit and says why.
		m.worktreeNaming = false
		// Validated again at submit, not only on the name field's Enter: the
		// user can change the browsed directory afterwards, and this is the
		// last point before the pane is created.
		if m.worktreeNewBranch != "" {
			if msg := m.worktrees.validateNewBranch(m.worktreeNewBranch); msg != "" {
				// Back to the name, with the field open and the reason
				// under it: the submit used to store the message and return,
				// so Enter did nothing and said nothing (manual retest, PR
				// #256). The sandbox refusal below moves the cursor the
				// same way.
				m.worktreeErr = msg
				m.setupFieldCursor = m.setupFieldIndex(p, "worktree")
				m.worktreeNaming = true
				return m, nil
			}
		}
		logger.Debug("setup dialog: captured cwd=%q from browser (plugin=%s)", m.selectedCWD, p.Name)
	}
	m.cwdInputError = ""

	// Refused here, not defaulted. Quil publishes no image and ships none, so
	// there is nothing it could honestly substitute — running the user's
	// agent in a container they never chose would be worse than the refusal.
	// Checked at submit rather than only on the row, for the same reason the
	// worktree name is: the user can turn the sandbox on and then move on
	// without ever coming back to it.
	// Written to the SANDBOX row's own error, not worktreeErr: that one is
	// painted only while the worktree name editor is open, so on a dialog with
	// a settled worktree this refusal was stored and never drawn — Continue
	// did nothing and explained nothing.
	if msg := m.sandboxSubmitError(); msg != "" {
		m.sandboxErr = msg
		// The cursor may be anywhere. Move it to the row that has to change
		// before the dialog will submit, so the message appears where the
		// user is already looking.
		m.setupFieldCursor = m.setupSandboxFieldIndex(p)
		return m, nil
	}

	// A resume target is only valid for the directory it was listed under. The
	// user can pick a session, Shift+Tab back to the browser, move to another
	// project — or change the worktree choice — and press Continue without
	// ever re-focusing the session field, so the authoritative check belongs
	// here, at the moment the choice is committed, not only on the field's own
	// focus path. Compared against setupSpawnDir(), not cwdBrowseDir: a
	// session listed for a worktree the user has since deselected (or
	// changed) is exactly as stale as one listed for a directory browsed away
	// from.
	if m.selectedSessionID != "" && m.sessionScanCWD != m.setupSpawnDir() {
		logger.Debug("setup dialog: dropping resume session (listed for %q, submitting %q)", m.sessionScanCWD, m.setupSpawnDir())
		m.selectedSessionID = ""
	}

	// The kube context and the checked toggles are recorded as NAMES; the
	// daemon turns them into arguments, in the same order this dialog used to
	// build them (instance args, --context, toggles). Row 0 = Default = none.
	m.selectedKubeContext = ""
	if p.Command.Discover == "kube" && m.kubeCursor > 0 && m.kubeCursor-1 < len(m.kubeContexts) {
		m.selectedKubeContext = m.kubeContexts[m.kubeCursor-1].Name
	}
	m.selectedToggles = nil
	for i, t := range p.Command.Toggles {
		if i < len(m.toggleStates) && m.toggleStates[i] {
			m.selectedToggles = append(m.selectedToggles, t.Name)
		}
	}

	m.dialogEdit = false
	cmd := m.advanceFromPluginChoice()
	return m, tea.Batch(tea.ClearScreen, cmd)
}

// renderSetupSessionField draws the resume-session picker.
//
// Collapsed to a single summary line while unfocused, so a dialog that already
// carries a 12-row directory browser does not grow another 12 rows for a field
// most panes never touch; it expands into the scrolling list on focus.
func (m Model) renderSetupSessionField(focused bool) string {
	var b strings.Builder

	label := "Session:"
	if focused {
		b.WriteString(dialogSelected.Render("> "+label) + "\n")
	} else {
		// Collapsed: label and current value share one line.
		b.WriteString(dialogNormal.Render("  "+label) + "  " +
			dialogValStyle.Render(m.sessionSummaryLine()) +
			dialogSubtle.Render("   (Tab here to resume)") + "\n\n")
		return b.String()
	}

	switch m.sessionState {
	case sessionScanning:
		b.WriteString(dialogSubtle.Render("    Scanning session history…") + "\n\n")
		return b.String()
	case sessionScanTimedOut:
		b.WriteString(dialogSubtle.Render("    Timed out — is the daemon running?") + "\n\n")
		return b.String()
	case sessionScanFailed:
		b.WriteString(dialogErrorStyle.Render("    ✗ "+m.sessionError) + "\n\n")
		return b.String()
	}

	// The detail panel replaces the list rather than drawing over it: the field
	// keeps one height budget, and there is no compositing to get wrong.
	if m.sessionDetail.open {
		b.WriteString(m.renderSessionDetail())
		return b.String()
	}

	// Row budget matches the CWD pick list: box text area minus the "  > "
	// row prefix.
	maxWidth := m.setupTextWidth() - setupRowIndent
	rows := m.sessionRowCount()
	visible := m.sessionVisibleRows()
	view := m.sessionView()
	filtering := m.filterActiveFor(scopeSetupSession)
	start := m.sessionScroll
	if start > len(view) {
		start = len(view)
	}
	end := start + visible
	if end > len(view) {
		end = len(view)
	}
	// The height the unfiltered list takes. Rows a filter hid are padded back
	// below, so narrowing the list does not move [Continue].
	height := rows
	if height > visible {
		height = visible
	}

	for pos := start; pos < end; pos++ {
		i := view[pos]
		text := "New session"
		blocked := false
		if s := m.sessionRowAt(i); s != nil {
			text = sessionRowLabel(*s)
			if s.InUsePaneID != "" {
				blocked = true
				marker := "  [open in another pane]"
				if label, ok := m.paneNavLabel(s.InUsePaneID); ok {
					marker = "  [open in " + label + "]"
				}
				// Truncate the title, not the marker. Appending first and
				// truncating the whole row drops the marker off any row with a
				// long title, leaving it indistinguishable from a selectable
				// one until Enter silently refuses it.
				text = truncateToWidth(text, maxWidth-lipgloss.Width(marker)) + marker
			}
		}
		text = truncateToWidth(text, maxWidth)
		switch {
		case i == m.sessionCursor && blocked:
			// Cursor may rest here so the footer can explain the block; the
			// row itself stays subdued to signal it is not actionable.
			b.WriteString("  > " + dialogSubtle.Render(text) + "\n")
		case i == m.sessionCursor:
			b.WriteString("  > " + dialogSelected.Render(text) + "\n")
		case blocked:
			b.WriteString("    " + dialogSubtle.Render(text) + "\n")
		default:
			b.WriteString("    " + dialogNormal.Render(text) + "\n")
		}
	}
	for n := end - start; n < height; n++ {
		if n == 0 && filtering && m.listFilter.query != "" {
			b.WriteString("    " + dialogSubtle.Render(filterNotFound(m.listFilter.query, maxWidth)))
		}
		b.WriteString("\n")
	}

	// Footer: the filter while one is set; otherwise explain a blocked row
	// when the cursor is on it, or show position and keys.
	switch {
	case filtering:
		line := "    " + m.listFilter.line(maxWidth)
		if pos := posInView(view, m.sessionCursor); pos >= 0 {
			line += fmt.Sprintf("  %d/%d", pos+1, len(view))
			if !m.sessionRowSelectable(m.sessionCursor) {
				line += "  already open in another pane"
			}
		}
		b.WriteString(m.renderSetupHint(line) + "\n")
	case !m.sessionRowSelectable(m.sessionCursor):
		b.WriteString(m.renderSetupHint("    Already open in another pane — close it first, or pick another") + "\n")
	case len(m.sessionRows) == 0:
		b.WriteString(dialogSubtle.Render("    (no earlier sessions for this folder)") + "\n")
	case rows > visible:
		hint := fmt.Sprintf("    %d/%d  ↑↓ PgUp/PgDn move  Enter select  i details  / filter", m.sessionCursor+1, rows)
		if m.sessionTruncated {
			hint += "  (older sessions not listed)"
		}
		b.WriteString(m.renderSetupHint(hint) + "\n")
	default:
		b.WriteString(m.renderSetupHint("    ↑↓ move  Enter select  i details  / filter") + "\n")
	}
	b.WriteString("\n")
	return b.String()
}

// renderSetupWorktreeField draws the worktree picker.
//
// Collapsed to one summary line while unfocused, for the reason the session
// field is: a dialog already carrying a directory browser must not grow a
// second full-height list for a field most panes never touch.
//
// Four states render DIFFERENTLY on purpose. A scan still in flight showing
// "no worktrees" is a confidently wrong answer, and "this is not a
// repository" is a different fact from "the scan failed" — only one of them
// justifies telling the user there is nothing here.
func (m Model) renderSetupWorktreeField(focused bool) string {
	var b strings.Builder
	label := "  Worktree"
	if focused {
		label = "> Worktree"
	}

	switch {
	case m.worktrees.pending:
		b.WriteString(dialogNormal.Render(label + "    scanning…"))
		return b.String()
	case !m.worktrees.loaded:
		b.WriteString(dialogSubtle.Render(label + "    —"))
		return b.String()
	case m.worktrees.err != "":
		b.WriteString(dialogNormal.Render(label + "    "))
		b.WriteString(dialogSubtle.Render(truncateToWidth(
			sanitizeRemoteText(m.worktrees.err), m.setupTextWidth()-lipgloss.Width(label)-4)))
		return b.String()
	case !m.worktrees.repo:
		b.WriteString(dialogSubtle.Render(label + "    not a git repository"))
		return b.String()
	}

	if !focused {
		summary := "off"
		switch {
		case m.worktreeNewBranch != "":
			summary = "new branch " + sanitizeRemoteText(m.worktreeNewBranch)
		case m.selectedWorktree != "":
			summary = sanitizeRemoteText(worktreeLabel(m.worktrees.list, m.selectedWorktree))
		}
		b.WriteString(dialogNormal.Render(label + "    " + truncateToWidth(summary, m.setupTextWidth()-lipgloss.Width(label)-4)))
		// An invalid name keeps its error in view after focus moves on, on
		// the row under it, as the open name field draws it. Two rows are
		// still fewer than the focused field takes, so moving focus away
		// cannot grow the dialog.
		if m.worktreeErr != "" && m.worktreeNewBranch != "" {
			b.WriteString("\n")
			b.WriteString(dialogErrorStyle.Render("    " + truncateToWidth(m.worktreeErr, m.setupTextWidth()-setupRowIndent)))
		}
		return b.String()
	}

	// The search rides the LABEL row, so it costs no list row and the budget
	// worktreeVisibleRows computes is untouched. With nothing typed the row
	// says the list can be typed into — nothing on screen said so before, and a
	// list that can be searched but does not look it is one nobody searches.
	// The search text is the user's own typing, but it goes through the same
	// sanitizer as every other value on these rows: this is its one draw site,
	// and a C1 introducer or a bidi override is printable.
	switch {
	case m.worktreeNaming:
		b.WriteString(dialogNormal.Render(label))
	case m.worktreeFilter != "":
		b.WriteString(dialogNormal.Render(label + "    "))
		b.WriteString(dialogEditStyle.Render(truncateToWidth(
			"search: "+sanitizeRemoteText(m.worktreeFilter)+"│", m.setupTextWidth()-lipgloss.Width(label)-4)))
	default:
		b.WriteString(dialogNormal.Render(label + "    "))
		b.WriteString(dialogSubtle.Render("type to search"))
	}
	b.WriteString("\n")
	// Naming REPLACES the list rather than sitting under it, so focusing the
	// field cannot grow the dialog — the same constraint worktreeVisibleRows
	// exists for, and the pattern the session detail panel already follows.
	if m.worktreeNaming {
		// Budgeted against the LIST's own row count, not written out in full.
		// worktreeVisibleRows floors at 1, so on a short terminal the list is
		// two lines (label + one row) and an unconditional three-line block
		// here would be taller than the field it replaced — pushing
		// [Continue] off screen, which lipgloss.Place does not clip.
		budget := m.worktreeVisibleRows()
		b.WriteString(dialogNormal.Render("    new branch: "))
		b.WriteString(dialogEditStyle.Render(sanitizeRemoteText(m.worktreeNewBranch) + "│"))
		// The error outranks the hint: it says why Enter did nothing, where
		// the hint only repeats keys the footer already carries.
		if m.worktreeErr != "" && budget >= 2 {
			b.WriteString("\n")
			b.WriteString(dialogErrorStyle.Render("    " + truncateToWidth(m.worktreeErr, m.setupTextWidth()-setupRowIndent)))
			budget--
		}
		if budget >= 2 {
			b.WriteString("\n")
			b.WriteString(dialogSubtle.Render("    Enter accept   Esc cancel"))
		}
		return b.String()
	}
	rows := m.worktreeRows()
	if len(rows) == 0 {
		// Only a search can empty an interactive list. Said in words rather
		// than drawn as nothing: a blank list under a search reads as a list
		// that has not answered.
		b.WriteString(dialogSubtle.Render("    no worktree matches"))
		b.WriteString("\n")
		return b.String()
	}
	visible := m.worktreeVisibleRows()
	// Re-derives the window from the cursor rather than trusting the stored
	// scroll, like renderCommandHistory: render must not depend on Update
	// having run first, since a WindowSizeMsg can shrink worktreeVisibleRows()
	// between the key handler that set worktreeScroll and this render.
	start, end := historyWindow(len(rows), m.worktreeCursor, m.worktreeScroll, visible)
	for i := start; i < end; i++ {
		mark := "    "
		switch {
		case i == m.worktreeCursor:
			mark = "  > "
		case m.worktreeNewBranch != "":
			// With a new branch pending, the committed choice is the
			// "+ new branch…" row — NOT the off row. Matching on
			// selectedWorktree alone marked "off" (both are ""), so the
			// expanded list contradicted the collapsed summary.
			if rows[i].path == worktreeNewRowPath {
				mark = setupRowIdleMark
			}
		case rows[i].path == m.selectedWorktree:
			mark = setupRowIdleMark
		}
		text := worktreeRowText(rows[i], m.setupTextWidth()-setupRowIndent)
		if rows[i].disabled {
			b.WriteString(dialogSubtle.Render(mark + text))
		} else {
			b.WriteString(dialogNormal.Render(mark + text))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// worktreeRowText fits one row to w cells.
//
// A worktree row is "<branch>  <path>", and the PATH is cut at its HEAD, never
// its tail. The head is the same for every row — every worktree of one
// repository shares a parent — and the tail is the folder name, the one part
// of the row the user recognises from the pane header and from disk. A tail
// cut threw exactly that away: on a 58-worktree repository the wanted row
// read `feature/verification-996-followups  E:/Projects/Stukans/monorepo-wo…`
// and the user scrolled past it looking for `fix-verification-service`. The
// branch keeps its full text; when it leaves no room for any of the path the
// row degrades to the plain cut rather than to a bare ellipsis.
//
// The fixed rows and the disabled ones carry no path and take the plain cut.
func worktreeRowText(r worktreeRow, w int) string {
	if r.branch == "" || r.disabled {
		return truncateToWidth(sanitizeRemoteText(r.label), w)
	}
	head := sanitizeRemoteText(r.branch)
	if r.current {
		head += " " + worktreeCurrentNote
	}
	head += "  "
	rest := w - lipgloss.Width(head)
	if rest < 4 {
		return truncateToWidth(sanitizeRemoteText(r.label), w)
	}
	return head + elideHead(sanitizeRemoteText(r.path), rest)
}

// elideHead shortens s to w cells by dropping its HEAD, keeping the tail.
// elideMiddle's opposite, for values whose identity lives at the end.
func elideHead(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	return "…" + lastCellsToWidth(s, w-1)
}

// worktreeRow is one selectable line: row 0 is always "off".
type worktreeRow struct {
	// label is the whole row as text: what the two fixed rows and the
	// disabled rows render, and what tests read.
	label    string
	path     string // "" for the off row
	disabled bool
	// branch is the display name of the checked-out branch ("(detached)"
	// when there is none); "" on the two fixed rows, which is how
	// worktreeRowText tells them apart.
	branch string
	// current marks the worktree the pane being split sits in.
	current bool
	// commitTime orders the list; see worktreeRows.
	commitTime int64
}

// worktreeCurrentNote tags the row of the worktree the active pane sits in.
const worktreeCurrentNote = "(current)"

// worktreeFilterCap bounds the search text, in runes. Generous against any
// name a user would type to find a worktree, and small against the row that
// renders it.
const worktreeFilterCap = 64

// worktreeRows builds the field's rows. The MAIN checkout is excluded: it is
// not a worktree to attach to, it is the directory the CWD field already
// chose. Locked and prunable entries are shown but refused, so the user learns
// why a row is unavailable rather than wondering where it went.
// worktreeNewRowPath is the sentinel path of the "+ new branch…" row. A
// sentinel rather than a bool on worktreeRow so the row list stays one flat
// slice the cursor walks — the same reason the sidebar builds paint order and
// hit-testing from a single slice.
//
// It cannot collide with a real worktree path: git reports absolute paths, and
// this is not one.
const worktreeNewRowPath = "\x00new"

// worktreeFieldInteractive reports whether the field is showing a LIST the
// cursor can walk, as opposed to one of the four one-line states
// (scanning / never asked / errored / not a repository).
//
// The renderer early-returns on those; the key handler must agree, or Down
// then Enter while the field reads "scanning…" arms naming mode with no UI at
// all and every later keystroke is silently appended to a branch name the user
// cannot see.
func (m Model) worktreeFieldInteractive() bool {
	return !m.worktrees.pending && m.worktrees.loaded && m.worktrees.err == "" && m.worktrees.repo
}

// worktreeRows builds the field's rows; the doc comment above worktreeNewRowPath
// says what is excluded and why.
//
// ORDER: the worktree the pane being split sits in first, then newest commit
// first, ties in git's own order. git lists linked worktrees in admin-directory
// order — alphabetical by folder — which puts the one being worked on today
// wherever its name falls; on a 58-worktree repository that was row 49 of a
// six-row window. The current one outranks even a newer commit because it is
// the row this dialog is most often opened for: a second agent beside the
// first, on the same checkout. CommitTime is zero from a daemon too old to
// send it, and all-zero ties leave the listing order intact.
//
// A SEARCH (worktreeFilter) replaces the whole list with the worktrees whose
// branch or path contains the text, case-insensitively. The two fixed rows go
// too: a search is a search for a worktree, and a cursor that starts on "off"
// is two keystrokes from every result. The path matches because that is where
// the FOLDER name lives, and the folder is what the user scans for — it can
// share no word with the branch.
func (m Model) worktreeRows() []worktreeRow {
	if !m.worktreeFieldInteractive() {
		return nil
	}
	here := m.setupDiscoveryBase()
	var trees []worktreeRow
	for _, w := range m.worktrees.list {
		if w.Main {
			continue
		}
		name := w.Branch
		if name == "" {
			name = "(detached)"
		}
		row := worktreeRow{branch: name, path: w.Path, commitTime: w.CommitTime}
		row.current = here != "" && worktreePathInside(here, w.Path)
		head := name
		if row.current {
			head += " " + worktreeCurrentNote
		}
		switch {
		case w.Prunable:
			row.label, row.disabled = head+"  (directory is gone)", true
		case w.Locked:
			row.label, row.disabled = head+"  (locked)", true
		default:
			row.label = head + "  " + w.Path
		}
		trees = append(trees, row)
	}
	sort.SliceStable(trees, func(i, j int) bool {
		if trees[i].current != trees[j].current {
			return trees[i].current
		}
		return trees[i].commitTime > trees[j].commitTime
	})
	if m.worktreeFilter != "" {
		q := strings.ToLower(m.worktreeFilter)
		var hits []worktreeRow
		for _, r := range trees {
			if strings.Contains(strings.ToLower(r.branch), q) || strings.Contains(strings.ToLower(r.path), q) {
				hits = append(hits, r)
			}
		}
		return hits
	}
	rows := []worktreeRow{{label: "off — use the directory above", path: ""}}
	// FIRST of the actionable rows, directly under the neutral default.
	//
	// It shipped last, to spare stage A's row fixtures an index shift — a
	// reason about the tests rather than about the dialog, and the wrong trade:
	// a repository with a dozen worktrees buries the row you reach for most,
	// and "off" is the only row that earns its place above it by being the
	// default rather than a choice. The fixtures moved instead.
	rows = append(rows, worktreeRow{label: "+ new branch…", path: worktreeNewRowPath})
	return append(rows, trees...)
}

// worktreePathInside reports whether dir is root or sits under it.
//
// Both strings describe the DAEMON's disk, so filepath — which speaks for the
// CLIENT's platform — cannot be used. Separators are unified and case is
// folded on both sides: the pane's CWD is whatever OSC 7 reported and the
// worktree path is what git printed, and on Windows the two differ in both
// (`e:\Projects\...\Fix-X` against `E:/Projects/.../fix-x`). Folding case on a
// case-sensitive host can misfile only two directories that differ by case
// alone, and the cost is a wrong "(current)" tag and a row out of order —
// nothing that spawns anything reads this.
//
// Boundary on a separator, or a pane in feat-ab reads as inside feat-a — the
// same rule the daemon's pathWithin applies before a force-delete.
func worktreePathInside(dir, root string) bool {
	norm := func(s string) string {
		s = strings.ReplaceAll(s, `\`, "/")
		s = strings.TrimRight(s, "/")
		return strings.ToLower(s)
	}
	d, r := norm(dir), norm(root)
	if d == "" || r == "" {
		return false
	}
	return d == r || strings.HasPrefix(d, r+"/")
}

// worktreeLabel resolves a stored path back to its display name for the
// collapsed summary.
func worktreeLabel(list []ipc.WorktreeInfo, path string) string {
	for _, w := range list {
		if w.Path == path {
			if w.Branch != "" {
				return w.Branch
			}
			return w.Path
		}
	}
	return path
}

// setupSpawnDir is the directory the pane will actually start in: the chosen
// worktree when there is one, else the browsed directory. Every consumer of
// "where will this pane spawn" reads THIS, not cwdBrowseDir directly — the
// submitted CWD (submitSetupDialog) and the session-listing scope
// (ensureSessionScan) are the two that matter.
func (m Model) setupSpawnDir() string {
	if m.selectedWorktree != "" {
		return m.selectedWorktree
	}
	return m.cwdBrowseDir
}

// onSetupCWDChanged reacts to the browsed directory moving: the worktree
// choice and its listing both belong to the repository just left. Called from
// every site that commits a NEW browsed directory while the setup dialog is
// open — the pick-list field's cursor moves and selections, and
// applyBrowseResponse's browseFilled case, which is where the directory
// browser's own Enter/Backspace navigation actually lands (asynchronously,
// after the daemon round trip — handleSetupCWDKey itself only issues the
// request).
//
// Takes no plugin argument: an earlier version did, unused, and half its call
// sites had to pass nil for it anyway — a response-handler call site (like
// applyExistingDirs) is exercised by tests that build a Model with no
// pluginRegistry at all, so resolving a plugin just to hand it to a function
// that never reads it was a nil-pointer panic waiting for the day someone
// reached for it inside here.
func (m *Model) onSetupCWDChanged(dir string) tea.Cmd {
	m.cwdBrowseDir = dir
	m.selectedWorktree = ""
	// The new-branch state belongs to the repository that was on screen when
	// it was typed. Leaving it behind is the same class of bug the rest of
	// this reset exists for — the pane would branch from a repository the
	// dialog is no longer showing.
	m.worktreeNewBranch = ""
	m.worktreeNaming = false
	m.worktreeErr = ""
	// The search belongs to the listing it narrowed, which is being dropped.
	m.worktreeFilter = ""
	m.worktreeCursor = 0
	m.worktreeScroll = 0
	m.worktrees = worktreeState{}
	return nil
}

// setupChromeRows is the fixed chrome the setup dialog spends on everything
// that is NOT one of the two expanding lists — title, CWD browser + hint,
// toggles, the Continue button, borders and padding — measured against the
// shipped claude-code layout. Both worktreeVisibleRows and sessionVisibleRows
// derive from this ONE constant so the two lists' budgets cannot drift apart.
// The sandbox row costs up to three of these when it is shown: the switch, the
// image line, and a focused hint. It is counted in unconditionally rather than
// added when visible — the two list budgets derive from this constant and a
// budget that grew and shrank with an asynchronous capability answer would
// resize the dialog under the user.
const setupChromeRows = 29

// worktreeVisibleRows caps the worktree list. The floor is 1, never a
// friendlier number: lipgloss.Place does not clip, so any floor above the
// height actually available manufactures the overflow it looks like it
// prevents — the same reasoning as historyMinRows.
func (m Model) worktreeVisibleRows() int {
	// The worktree and session lists never render expanded at the same
	// time: only one setup-dialog field is focused at once (cursor ==
	// fieldIdx, a single int), and a field's list collapses to a one-line
	// summary while it is not the focused one. So the constraint the
	// terminal actually imposes is the MAX of the two lists' heights, not
	// their sum.
	//
	// The reservation below is SUM-based anyway: this list claims one row
	// more than the session field's own chrome (the collapsed worktree row
	// is always drawn, whether or not its list is), PLUS the session list's
	// floor, up front — regardless of whether the session field is even
	// focused right now. That is more conservative than the true
	// mutually-exclusive bound requires, but it is kept because it is
	// simple, safe for every terminal height, and pinned by tests —
	// master's looser bound overflowed by 3 rows across h=30..39.
	//
	// The reservation makes the combined SUM exact, not merely sufficient:
	// while this list is still ramping (this function's own "default:
	// return avail" branch — below its cap, above its floor),
	// worktreeVisibleRows(h) == h - surroundingRows, so sessionVisibleRows'
	// own avail (m.height - setupChromeRows - worktreeVisibleRows()) has
	// m.height cancel out of the subtraction entirely, leaving the CONSTANT
	// surroundingRows - setupChromeRows = 1 + sessionListMinRows. That
	// constant sits one row ABOVE the session floor — session is not
	// clamped there, it returns that value via its own default branch — so
	// worktree(h) + session(h) reduces to (h - surroundingRows) + (1 +
	// sessionListMinRows) = h - setupChromeRows: the arithmetic reserves
	// exactly the combined SUM for every height in the ramp — a safe
	// over-reservation, since the two lists are never both on screen.
	const surroundingRows = setupChromeRows + 1 + sessionListMinRows
	avail := m.height - surroundingRows
	switch {
	case avail >= worktreeListVisibleRows:
		return worktreeListVisibleRows
	case avail < worktreeListMinRows:
		return worktreeListMinRows
	default:
		return avail
	}
}

const (
	worktreeListVisibleRows = 6
	worktreeListMinRows     = 1
)

// renderSessionDetail draws the info panel that replaces the list while it is
// open. Sized against the same row budget the list uses, so opening it does not
// change the dialog's height.
func (m Model) renderSessionDetail() string {
	var b strings.Builder
	labelW := m.setupTextWidth() - setupRowIndent
	// The panel occupies the list's rows plus the footer line it also replaces.
	budget := m.sessionVisibleRows() + 1

	line := func(s string) {
		b.WriteString("    " + dialogNormal.Render(truncateToWidth(s, labelW)) + "\n")
		budget--
	}
	subtle := func(s string) {
		b.WriteString("    " + dialogSubtle.Render(truncateToWidth(s, labelW)) + "\n")
		budget--
	}
	footer := func(s string) {
		b.WriteString(m.renderSetupHint("    "+s) + "\n\n")
	}

	switch {
	case m.sessionDetail.id == "":
		subtle("New session — starts a fresh conversation in this folder.")
		footer("i or Esc back to the list")
		return b.String()
	case m.sessionDetail.state == sessionScanning:
		subtle("Reading transcript…")
		footer("i or Esc back to the list")
		return b.String()
	case m.sessionDetail.state == sessionScanTimedOut:
		subtle("Timed out — is the daemon running?")
		footer("i or Esc back  ·  ↑↓ another session")
		return b.String()
	case m.sessionDetail.state == sessionScanFailed:
		b.WriteString("    " + dialogErrorStyle.Render(truncateToWidth("✗ "+m.sessionDetail.data.Error, labelW)) + "\n")
		budget--
		footer("i or Esc back  ·  ↑↓ another session")
		return b.String()
	}

	d := m.sessionDetail.data
	line(d.SessionID)
	subtle(fmt.Sprintf("%-10s %s  (%s)", "Started", absoluteTime(d.StartedMs), relativeAge(d.StartedMs)))
	subtle(fmt.Sprintf("%-10s %s  (%s)", "Last used", absoluteTime(d.ModifiedMs), relativeAge(d.ModifiedMs)))
	// Size shares this row rather than taking one of its own: every row spent
	// on metadata is a row of prompt text the panel cannot show.
	subtle(fmt.Sprintf("%-10s %d typed · %s", "Prompts", d.UserPrompts, formatBytes(d.SizeBytes)))
	if s := m.sessionRowAt(m.sessionCursor); s != nil && s.InUsePaneID != "" {
		where := "another pane"
		if label, ok := m.paneNavLabel(s.InUsePaneID); ok {
			where = label
		}
		subtle(fmt.Sprintf("%-10s %s", "Open in", where))
	}

	// Every row left over goes to prompt text. The label lives in the left
	// gutter of the block's first row rather than on a header line of its own —
	// at this size a header plus a separating blank costs more rows than the
	// text it introduces.
	budget -= 2 // the footer, and the blank line above it
	b.WriteString("\n")
	if d.FirstPrompt == "" && d.LastPrompt == "" {
		subtle("(no typed prompt recorded)")
		footer("i or Esc back  ·  ↑↓ another session  ·  Enter select")
		return b.String()
	}

	// The first prompt is capped because it is already the row's title in the
	// list; the last prompt takes the remainder because "where did I leave off"
	// is what the panel is for and it appears nowhere else.
	const firstPromptCap = 3
	firstRows, lastRows := 0, 0
	switch {
	case d.FirstPrompt == "":
		lastRows = budget
	case d.LastPrompt == "":
		firstRows = budget
	default:
		firstRows = min(firstPromptCap, budget/2)
		lastRows = budget - firstRows
	}

	gutter := "  %-7s"
	promptW := m.setupTextWidth() - setupRowIndent - 7
	block := func(label, text string, rows int) {
		for i, ln := range wrapToLines(text, promptW, rows) {
			g := ""
			if i == 0 {
				g = label
			}
			b.WriteString("  " + dialogSubtle.Render(fmt.Sprintf(gutter, g)) +
				dialogValStyle.Render(ln) + "\n")
			budget--
		}
	}
	block("First", d.FirstPrompt, firstRows)
	block("Last", d.LastPrompt, lastRows)

	footer("i or Esc back  ·  ↑↓ another session  ·  Enter select")
	return b.String()
}

// wrapToLines word-wraps text to width and returns at most max lines, marking
// the last one with an ellipsis when text was cut. Trailing padding is stripped:
// lipgloss pads every wrapped line out to the full width, which would push each
// row to exactly the wrap limit and leave the panel one stray cell from the
// reflow that setupTextWidth exists to prevent.
func wrapToLines(text string, width, max int) []string {
	if text == "" || width <= 0 || max <= 0 {
		return nil
	}
	wrapped := lipgloss.NewStyle().Width(width).Render(text)
	lines := strings.Split(wrapped, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	if len(lines) > max {
		lines = lines[:max]
		lines[max-1] = truncateToWidth(lines[max-1]+" …", width)
	}
	return lines
}

// sanitizePastedPath strips common clipboard noise (whitespace, surrounding
// quotes, and any control bytes) so paths copied from GUI file managers are
// accepted cleanly. Control bytes are dropped to prevent terminal-escape
// injection: a clipboard payload containing OSC/CSI sequences would otherwise
// be echoed back inside a daemon error message and reach the rendered dialog.
//
// This is the whole of the client-side cleaning for a pasted path. It
// deliberately does NOT expand ~, make the path absolute, or check that it
// exists: all three are answers only the machine holding the filesystem can
// give, and giving them here is what made a valid remote path unpasteable.
func sanitizePastedPath(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"`)
	// Some Linux file managers wrap paths in single quotes too.
	s = strings.Trim(s, `'`)

	// Drop any non-printable control bytes. We keep tab (0x09) since some
	// shells legitimately produce it inside paths via completion, even though
	// it is uncommon.
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// setupBoxChrome is what the dialog box costs every content line: the two
// border columns plus Padding(1,2)'s 2 cells per side. lipgloss draws the
// border INSIDE Style.Width, so a content line wider than width-6 wraps —
// width-4 leaves the line sitting two cells past the limit, which reflow then
// word-wraps, dropping the last word onto its own line at column 0. Aliases the
// shared dialogBoxChrome; kept as its own name because
// TestSetupBoxChrome_MatchesLipglossWrapLimit pins it two-sidedly against
// lipgloss's actual behaviour for the setup dialog.
const setupBoxChrome = dialogBoxChrome

// setupRowIndent is the cell cost of a list row's cursor prefix ("  > " or
// four spaces) in the CWD pick list and the session picker.
const setupRowIndent = 4

// setupRowIdleMark prefixes the row holding a field's committed value when the
// cursor caret is not already on it — the field is blurred, or it is focused
// with the cursor parked on a row that will never be submitted ("Browse…").
// Reads as a dimmer caret next to the "  > " cursor row, which is the intended
// relationship: one is where you are, the other is what you picked.
//
// Exactly setupRowIndent cells wide, so it costs a row no path budget
// (TestSetupRowIdleMark_MatchesRowIndent). Deliberately not "  • ": the kube
// list prefixes its current context with "● ", and "  • ● prod" puts two
// near-identical glyphs side by side with the newly-added one leading.
const setupRowIdleMark = "  ▸ "

// setupDialogWidth returns the box width for the pane setup dialog. Each toggle
// row costs 6 cells of chrome — the 2-char cursor prefix plus "[x] " — on top
// of its label, so a long label wraps onto a second line once the row exceeds
// the text area. Grow the box to fit the widest toggle row instead of
// hardcoding a constant that the next long label silently breaks. Floored at 70
// (keeps CWD paths comfortable) and capped to the terminal width so the box
// never renders off-screen.
func (m Model) setupDialogWidth() int {
	const (
		floor        = 70
		toggleChrome = 6 // 2 prefix ("> "/"  ") + 4 box+space ([x]/[ ]/(•)/( ) are all 4)
	)
	width := floor
	if p := m.pluginRegistry.Get(m.selectedPlugin); p != nil {
		for _, t := range p.Command.Toggles {
			if need := toggleChrome + lipgloss.Width(t.Label) + setupBoxChrome; need > width {
				width = need
			}
		}
	}
	// Skip the clamp until the first WindowSizeMsg sets m.width (>2 keeps
	// m.width-2 ≥ 1). The border counts inside Width, so the box occupies
	// exactly `width` columns; -2 leaves a one-cell margin on each side.
	if m.width > 2 && width > m.width-2 {
		width = m.width - 2
	}
	return width
}

// setupTextWidth is the widest a content line may be before the box wraps it.
// Every budget in this dialog derives from here — deriving them separately is
// what let the session picker's rows sit exactly two cells over the limit.
func (m Model) setupTextWidth() int {
	// setupDialogWidth has already applied the terminal clamp; dialogInnerWidth
	// is idempotent over it and is where the chrome subtraction lives for every
	// dialog, so the two cannot drift apart.
	return dialogInnerWidth(m.width, m.setupDialogWidth())
}

// renderSetupHint renders a subtle footer hint clamped to the box's text area
// so a long hint truncates with an ellipsis instead of wrapping onto a second
// line.
func (m Model) renderSetupHint(text string) string {
	return dialogSubtle.Render(truncateToWidth(text, m.setupTextWidth()))
}

// renderCreatePaneSetupDialog renders the setup dialog: a CWD directory
// browser (optional) + one checkbox per plugin Toggle + a Continue button.
// The focused field is highlighted; inside the browser the selected entry
// is highlighted.
func (m Model) renderCreatePaneSetupDialog() string {
	p := m.pluginRegistry.Get(m.selectedPlugin)
	if p == nil {
		return ""
	}

	var b strings.Builder
	b.WriteString(dialogTitle.Render(p.DisplayName + " — Setup"))
	b.WriteString("\n\n")

	cursor := m.setupFieldCursor
	fieldIdx := 0

	if p.Command.PromptsCWD {
		focused := cursor == fieldIdx
		label := "Working directory:"
		if focused {
			label = dialogSelected.Render("> " + label)
		} else {
			label = dialogNormal.Render("  " + label)
		}
		b.WriteString(label + "\n")

		pick, pickIsRecent := m.activeCWDPick()

		// In directory-browser mode, show the current path on its own line for
		// context above the listing. In pick-list mode the highlighted row IS
		// the selected path, so a separate line would duplicate it and merge
		// visually with the list — skip it and let the highlight do the work.
		if len(pick) == 0 {
			// Resolved is the daemon's answer (BrowseDirRespPayload.Resolved) and
			// may be remote — sanitize before it reaches a rendered row. The raw
			// value stays in m.cwdBrowseDir; this is what the CWD field itself
			// browsed to, not necessarily the actual spawn CWD (setupSpawnDir()
			// prefers a chosen worktree, rendered separately by the worktree
			// field below).
			path, prefix := sanitizeRemoteText(m.cwdBrowseDir), "    "
			switch {
			// No runtime.GOOS check: the roots come from the daemon, and only a
			// Windows daemon reports any, so their presence IS the condition.
			// Testing this machine's OS answered for the wrong one.
			case path == "" && len(m.cwdBrowseEntries) > 0:
				path = dialogSubtle.Render("Select drive:")
			case path == "":
				path = dialogSubtle.Render("(no directory loaded — daemon default will be used)")
			case focused:
				// While focused this line is just "where the listing is" — the
				// cursor row below owns the emphasis.
				path = dialogValStyle.Render(path)
			default:
				// Blurred: this line is now the only evidence of the chosen
				// directory, so it takes the same mark the pick list uses.
				// Bold alone would not carry it — dialogValStyle and
				// dialogNormal are the same declaration, and dialogSelectedIdle
				// differs from both by SGR 1 only, so on a terminal that drops
				// bold the mark is the entire signal.
				prefix = setupRowIdleMark
				path = dialogSelectedIdle.Render(path)
			}
			b.WriteString(prefix + path + "\n")
		}

		if m.cwdInputError != "" {
			b.WriteString("    " + dialogErrorStyle.Render("✗ "+m.cwdInputError) + "\n")
		}

		if len(pick) > 0 {
			// Pick-list mode: show discovered git repos or recent locations
			// plus a trailing "Browse…" escape hatch. Uses the same cursor-row
			// prefix/style as the directory browser. Path budget is the box
			// text area minus the 4-cell "  > " row prefix.
			setupPickMaxWidth := m.setupTextWidth() - setupRowIndent
			rows := len(pick) + 1 // +1 for Browse…
			view := m.pickView()
			filtering := focused && m.filterActiveFor(scopeSetupPick)
			for _, i := range view {
				var displayName string
				if i < len(pick) {
					displayName = leftTruncPath(pick[i], setupPickMaxWidth)
				} else {
					displayName = "Browse…"
				}
				switch {
				case focused && i == m.cwdBrowseCursor:
					b.WriteString("  > " + dialogSelected.Render(displayName) + "\n")
				case i < len(pick) && pick[i] == m.cwdBrowseDir:
					// The directory this field has committed, marked whenever
					// the caret above is not already on it: the field is
					// blurred, OR it is focused with the cursor parked on the
					// trailing "Browse…" row, which syncSelection deliberately
					// never commits. Both states otherwise read as "nothing
					// chosen" — the same hole, one just happens to be reachable
					// without leaving the field. (What the pane will actually
					// spawn in is setupSpawnDir(), which prefers a chosen
					// worktree over this value — that choice is marked
					// separately, on the worktree field below.)
					//
					// Matched on cwdBrowseDir rather than on the cursor, which
					// is what makes the Browse… case work at all. In pick mode
					// cwdBrowseDir is only ever assigned by copying an element
					// out of this same slice, so == is exact by construction
					// and never depends on pathEqual's case folding.
					//
					// Same 4-cell prefix width as the other rows, so
					// leftTruncPath's budget is unchanged.
					b.WriteString(setupRowIdleMark + dialogSelectedIdle.Render(displayName) + "\n")
				default:
					b.WriteString("    " + dialogNormal.Render(displayName) + "\n")
				}
			}
			// Rows the filter hid are padded back, so narrowing the list never
			// changes the dialog's height. The first of them says so when the
			// query matched nothing.
			for i := len(view); i < rows; i++ {
				if i == 0 && filtering && m.listFilter.query != "" {
					b.WriteString("    " + dialogSubtle.Render(filterNotFound(m.listFilter.query, setupPickMaxWidth)))
				}
				b.WriteString("\n")
			}
			hint := "    ↑↓ move  Enter select  / filter  Browse… to type a path"
			if pickIsRecent {
				hint = "    ↑↓ move  Enter open  / filter  Browse… for another folder"
			}
			if filtering {
				hint = "    " + m.listFilter.line(setupPickMaxWidth)
			}
			b.WriteString(m.renderSetupHint(hint) + "\n")
		} else {
			// The listing and its status line, shared with the project form and
			// the template dialog (dirbrowse.go). It always writes
			// browserVisibleRows+1 lines, so the dialog height stays stable
			// across navigation and across the filter.
			b.WriteString(m.renderDirBrowseListing(focused, m.setupTextWidth()-setupRowIndent, m.renderSetupHint))
		}
		b.WriteString("\n")
		fieldIdx++
	}

	if p.Command.Discover == "kube" {
		focused := cursor == fieldIdx
		label := "Kube context:"
		if focused {
			label = dialogSelected.Render("> " + label)
		} else {
			label = dialogNormal.Render("  " + label)
		}
		b.WriteString(label + "\n")

		// Row 0 = Default context (current-context, no --context flag); rows
		// 1..N = discovered contexts, current-context marked with ●. The
		// namespace suffix is passed separately (not pre-rendered) so a
		// focused row's selection styling covers the whole line instead of
		// being truncated by a nested ANSI reset from dialogSubtle.
		renderRow := func(rowIdx int, text, suffix string) {
			switch {
			case focused && rowIdx == m.kubeCursor:
				b.WriteString("  > " + dialogSelected.Render(text+suffix) + "\n")
			case !focused && rowIdx == m.kubeCursor:
				// Blurred but still the context this pane will launch with —
				// same reasoning as the CWD pick list above. Unlike that list
				// there is no non-committal row (row 0, "Default context", is a
				// real choice), so kubeCursor IS the committed value and needs
				// no value indirection. The !focused is redundant with the case
				// order above and spelled out regardless: without it, reordering
				// these two cases would silently draw the idle mark on the
				// focused row, and nothing would fail.
				b.WriteString(setupRowIdleMark + dialogSelectedIdle.Render(text+suffix) + "\n")
			default:
				line := dialogNormal.Render(text)
				if suffix != "" {
					line += dialogSubtle.Render(suffix)
				}
				b.WriteString("    " + line + "\n")
			}
		}
		// Rows as the filter leaves them, in the filter's order (prefix matches
		// first). Rows it hid are padded back below, so narrowing the list
		// does not change the dialog's height.
		kubeView := m.kubeView()
		kubeFiltering := focused && m.filterActiveFor(scopeSetupKube)
		for _, row := range kubeView {
			if row == 0 {
				renderRow(0, "Default context", "")
				continue
			}
			i, c := row-1, m.kubeContexts[row-1]
			// Budgeted as well as sanitized, for the same reason as the browser
			// entries above: sanitizeRemoteText imposes no length limit and
			// lipgloss.Place does not clip, so an over-long remote context name
			// would soft-wrap the box apart. applyKubeContexts already clamps
			// what enters state; this is the render-side half.
			budget := m.setupTextWidth() - setupRowIndent
			name := sanitizeRemoteText(c.Name)
			if c.Current {
				name = "● " + name
			}
			suffix := ""
			if ns := sanitizeRemoteText(c.Namespace); ns != "" {
				suffix = "  (" + ns + ")"
			}
			if lipgloss.Width(name+suffix) > budget {
				name = truncateToWidth(name, budget-lipgloss.Width(suffix))
			}
			renderRow(i+1, name, suffix)
		}
		for n := len(kubeView); n < len(m.kubeContexts)+1; n++ {
			if n == 0 && kubeFiltering && m.listFilter.query != "" {
				b.WriteString("    " + dialogSubtle.Render(filterNotFound(m.listFilter.query, m.setupTextWidth()-setupRowIndent)))
			}
			b.WriteString("\n")
		}
		switch {
		case kubeFiltering:
			b.WriteString(m.renderSetupHint("    "+m.listFilter.line(m.setupTextWidth()-setupRowIndent)) + "\n")
		case len(m.kubeContexts) > 0:
			hint := "↑↓ navigate  Enter select  / filter"
			if m.kubeTruncated {
				// LEADING, same reasoning as the CWD browser's
				// truncatedHintPrefix use: the width clamp can only ever eat
				// the navigation hints, which the user has already read,
				// rather than the one part of this line that is news.
				hint = truncatedHintPrefix + hint
			}
			b.WriteString(dialogSubtle.Render("    "+hint) + "\n")
		case m.kubeScan.phase == kubeScanning:
			b.WriteString(dialogSubtle.Render("    Scanning for kube contexts…") + "\n")
		case m.kubeScan.phase == kubeScanFailed:
			b.WriteString(dialogSubtle.Render("    (kube context scan failed — k9s uses its current context)") + "\n")
		default:
			b.WriteString(dialogSubtle.Render("    (no kube contexts found — k9s uses its current context)") + "\n")
		}
		b.WriteString("\n")
		fieldIdx++
	}

	for i, t := range p.Command.Toggles {
		focused := cursor == fieldIdx
		// Grouped toggles render as radio buttons to signal mutual
		// exclusion; ungrouped ones stay as checkboxes.
		on := i < len(m.toggleStates) && m.toggleStates[i]
		var box string
		switch {
		case t.Group != "" && on:
			box = "(•)"
		case t.Group != "":
			box = "( )"
		case on:
			box = "[x]"
		default:
			box = "[ ]"
		}
		prefix := "  "
		lineStyle := dialogNormal
		if focused {
			prefix = "> "
			lineStyle = dialogSelected
		}
		b.WriteString(prefix + lineStyle.Render(box+" "+t.Label) + "\n")
		fieldIdx++
	}

	// Downstream of the toggles and upstream of the session field: the
	// worktree choice scopes what directory the session listing (if any) is
	// read from.
	if p.Command.PromptsCWD {
		b.WriteByte('\n')
		b.WriteString(m.renderSetupWorktreeField(cursor == fieldIdx))
		fieldIdx++
	}

	// Between worktree and session: the container mounts whatever directory
	// the worktree choice settles on, and the session listing is scoped to
	// the directory this choice then relocates.
	//
	// This walk is a SECOND enumeration of the field list — it never calls
	// setupFieldKind — so its order and its conditions must match that
	// function exactly. A cursor landing on a row nothing draws is the
	// symptom when they drift.
	if m.showSandboxField(p) {
		b.WriteByte('\n')
		b.WriteString(m.renderSetupSandboxField(cursor == fieldIdx))
		fieldIdx++
		// Same condition as the walk above, in the same order.
		if m.showSandboxAuthField(p) {
			b.WriteByte('\n')
			b.WriteString(m.renderSetupSandboxAuthField(cursor == fieldIdx))
			fieldIdx++
		}
	} else if p.Command.PromptsCWD {
		// The row is hidden. Say why, when the daemon told us — a feature that
		// silently is not there reads as a feature that was never built, and
		// the user cannot tell "Docker is off" from "quil dropped it".
		// Deliberately NOT a field: fieldIdx is untouched, so this line cannot
		// put the cursor on a row setupFieldKind does not know about.
		if line := m.renderSetupSandboxUnavailable(); line != "" {
			b.WriteByte('\n')
			b.WriteString(line)
		}
	}

	// Last field before Continue: the picker expands into a tall scrolling list
	// on focus, so it sits below the short fixed-height rows rather than pushing
	// them up and down as it opens and closes.
	if m.showSessionField(p) {
		b.WriteByte('\n')
		b.WriteString(m.renderSetupSessionField(cursor == fieldIdx))
		fieldIdx++
	}

	b.WriteByte('\n')
	btnCursor := "  "
	btnStyle := dialogNormal
	if cursor == fieldIdx {
		btnCursor = "> "
		btnStyle = dialogSelected
	}
	b.WriteString(btnCursor + btnStyle.Render("[Continue]") + "\n")

	b.WriteByte('\n')
	b.WriteString(dialogSubtle.Render("Tab next field  Space toggle  Enter submit  Esc back"))

	return b.String()
}

// confirmKindKillProcess is the discriminator on confirmKind for the
// stop-process confirm opened from F1 -> Processes.
//
// Its own kind, with its own case in renderConfirmDialog below the other
// arms, because the removed version of this feature had NO renderer case: it
// fell through to `default:` and drew `Close kill-process "..."?` with a footer
// promising Enter while the handler required `y`. A confirm whose text and
// whose footer disagree with its own handler is worse than no confirm.
const confirmKindKillProcess = "kill-process"
