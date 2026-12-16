package tui

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/keymap"
)

// Bulk remote-host reconnect controls (artyomsv/quil#299): a session-wide
// pause and a reconnect-all. Every decision is driven through Update — the
// key dispatch, the palette or the ladder's own message arms — because the
// pause is honoured at the call sites, not in a decision function.

// bulkHosts is the fixture's destinations: testDest's ladder waits out a
// backoff (retryNowModel), h2 and h3 are down too, h4 is up, h5 is a stand-in
// row whose ladder never started, and the local daemon has a dialer and a
// down link of its own, which no bulk command may ever dial.
type bulkHosts struct {
	m     *Model
	dials map[string]*recordingDialer
}

func bulkModel(t *testing.T) bulkHosts {
	t.Helper()
	t.Setenv("QUIL_HOME", t.TempDir())
	dials := map[string]*recordingDialer{}
	for _, d := range []string{testDest, "h2", "h3", "h4", "h5", ""} {
		dials[d] = &recordingDialer{err: errors.New("refused")}
	}
	m := retryNowModel(t, dials[testDest])
	m.client = NewRouter(map[string]Client{
		"": newFakeConn(), testDest: newFakeConn(), "h2": newFakeConn(),
		"h3": newFakeConn(), "h4": newFakeConn(),
	})
	m.projects = append(m.projects,
		&ProjectModel{ID: "p-h2", Name: "h2", Dest: "h2"},
		&ProjectModel{ID: "p-h3", Name: "h3", Dest: "h3"},
		&ProjectModel{ID: "p-h4", Name: "h4", Dest: "h4"},
		&ProjectModel{ID: "p-h5", Name: "h5", Dest: "h5", Offline: &OfflineState{Kind: offlineRetrying}},
		&ProjectModel{ID: "p-local", Name: "local"},
	)
	for _, d := range []string{"h2", "h3", "h4", "h5", ""} {
		m.SetRedialFunc(d, dials[d].dial)
	}
	for _, d := range []string{"h2", "h3", ""} {
		ls := m.linkFor(d)
		ls.active, ls.gen, ls.attempt = true, 1, 2
		ls.nextAt = time.Now().Add(time.Minute)
		ls.downAt = time.Now().Add(-10 * time.Minute)
	}
	return bulkHosts{m: m, dials: dials}
}

// press binds id to f9 and presses it through Update.
func (b bulkHosts) press(t *testing.T, m *Model, id keymap.ActionID) (Model, tea.Cmd) {
	t.Helper()
	key := layBind(t, m, id)
	updated, cmd := m.Update(key)
	return updated.(Model), cmd
}

// dialed runs cmd and reports which destinations' dialers it called.
func (b bulkHosts) dialed(cmd tea.Cmd) map[string]int {
	for _, d := range b.dials {
		d.calls = 0
	}
	retryNowDials(cmd)
	out := map[string]int{}
	for dest, d := range b.dials {
		if d.calls > 0 {
			out[dest] = d.calls
		}
	}
	return out
}

func TestBulkPause_StopsEveryAutomaticDial(t *testing.T) {
	b := bulkModel(t)
	got, cmd := b.press(t, b.m, "remote.pause_all")
	if cmd != nil {
		t.Error("pausing returned a command; it must dial nothing")
	}
	if !got.allPaused || !strings.Contains(got.flashText, "paused") {
		t.Fatalf("allPaused=%v flash=%q, want the session-wide pause on", got.allPaused, got.flashText)
	}
	for _, dest := range []string{testDest, "h2", "h3", "h4", "h5"} {
		if !got.destPaused(dest) {
			t.Errorf("%s is not paused under the session-wide pause", dest)
		}
		if got.hostPaused(dest) {
			t.Errorf("%s gained a per-host pause from the session-wide one", dest)
		}
	}
	if got.destPaused("") {
		t.Error("the local daemon was paused")
	}

	// The tick armed before the pause dials nothing.
	if _, cmd := got.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 5}); cmd != nil || b.dials[testDest].calls != 0 {
		t.Errorf("the armed tick dialled under the session-wide pause (cmd=%v)", cmd != nil)
	}

	// A dial in flight that fails arms no next attempt.
	got.linkFor("h2").dialing = true
	updated, cmd := got.Update(redialResultMsg{gen: 1, dest: "h2", err: errors.New("timed out")})
	after := updated.(Model)
	if cmd != nil || after.linkOf("h2").attempt != 2 {
		t.Errorf("a failed dial under the session-wide pause scheduled a retry (cmd=%v attempt=%d)",
			cmd != nil, after.linkOf("h2").attempt)
	}
}

// The session-wide pause is never saved: a host dropping under it must not
// gain paused = true in its [[destinations]] entry.
func TestBulkPause_IsNeverWrittenToConfig(t *testing.T) {
	b := bulkModel(t)
	b.m.cfg.Destinations = []config.Destination{{Dest: "h4"}}
	if err := config.Save(config.ConfigPath(), b.m.cfg); err != nil {
		t.Fatal(err)
	}
	got, _ := b.press(t, b.m, "remote.pause_all")

	updated, _ := got.Update(linkLostMsg{gen: got.clientGen, dest: "h4", err: errors.New("EOF")})
	after := updated.(Model)

	if ls := after.linkOf("h4"); !ls.active || ls.attempt != 0 {
		t.Errorf("h4 active=%v attempt=%d, want the drop recorded and no attempt armed", ls.active, ls.attempt)
	}
	raw, err := os.ReadFile(config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "paused") {
		t.Errorf("the session-wide pause reached config.toml:\n%s", raw)
	}
	if after.cfg.Destinations[0].Paused {
		t.Error("the session-wide pause reached the in-memory config; the exit save would write it")
	}
}

// Turning it off dials every down host not individually paused, at once and
// in parallel — one dial each in one batch. A host paused by name stays
// paused, the up host and the local daemon are never dialled.
func TestBulkPause_ResumeDialsEveryDownHostOnce(t *testing.T) {
	b := bulkModel(t)
	b.m.SetDestPaused("h3", true)
	got, _ := b.press(t, b.m, "remote.pause_all")
	got, cmd := b.press(t, &got, "remote.pause_all")

	if got.allPaused {
		t.Fatal("the second press did not turn the session-wide pause off")
	}
	want := map[string]int{testDest: 1, "h2": 1, "h5": 1}
	if dialed := b.dialed(cmd); !sameDials(dialed, want) {
		t.Errorf("dialled %v, want %v", dialed, want)
	}
	if !got.destPaused("h3") || !got.hostPaused("h3") {
		t.Error("the individually paused host was resumed with the rest")
	}
	if ls := got.linkOf("h5"); !ls.active || !ls.dialing {
		t.Errorf("h5 active=%v dialing=%v, want a ladder with its dial in flight", ls.active, ls.dialing)
	}
	if !strings.Contains(got.flashText, "resumed") || !strings.Contains(got.flashText, "3 hosts") {
		t.Errorf("flash = %q, want it to say resumed and how many hosts", got.flashText)
	}
}

func TestBulkReconnectAll_DialsEachDownHostOnce(t *testing.T) {
	b := bulkModel(t)
	b.m.linkFor("h2").dialing = true
	b.m.SetDestPaused("h3", true)

	got, cmd := b.press(t, b.m, "remote.reconnect_all")

	want := map[string]int{testDest: 1, "h5": 1}
	if dialed := b.dialed(cmd); !sameDials(dialed, want) {
		t.Errorf("dialled %v, want %v (h2 is already dialling, h3 is paused, h4 is up, local never)", dialed, want)
	}
	if got.linkOf(testDest).attempt != 5 {
		t.Errorf("attempt = %d, want 5: the bulk dial replaces the armed attempt like r", got.linkOf(testDest).attempt)
	}
	if got.flashText != "Reconnecting 2 hosts" {
		t.Errorf("flash = %q", got.flashText)
	}
}

// Reconnect all is an explicit act, so it dials under the session-wide pause
// too — and the pause stays on, so a failure arms no automatic retry.
func TestBulkReconnectAll_UnderGlobalPauseDialsOnceAndDoesNotRetry(t *testing.T) {
	b := bulkModel(t)
	got, _ := b.press(t, b.m, "remote.pause_all")
	got, cmd := b.press(t, &got, "remote.reconnect_all")

	results := retryNowDials(cmd)
	if len(results) != 4 {
		t.Fatalf("got %d dials, want 4 (gpu01, h2, h3, h5)", len(results))
	}
	if !got.allPaused {
		t.Fatal("reconnect all turned the session-wide pause off")
	}
	for _, r := range results {
		updated, next := got.Update(r)
		got = updated.(Model)
		if next != nil {
			t.Errorf("a failed dial to %s under the session-wide pause armed a retry", r.dest)
		}
	}
}

func TestBulkReconnectAll_NothingDownSaysSo(t *testing.T) {
	b := bulkModel(t)
	b.m.links = nil
	for _, p := range b.m.projects {
		p.Offline = nil
	}
	got, cmd := b.press(t, b.m, "remote.reconnect_all")
	if cmd != nil {
		t.Error("reconnect all with nothing down returned a command")
	}
	if got.flashText != "No remote host is down" {
		t.Errorf("flash = %q", got.flashText)
	}
}

// Both commands are in the palette; the pause row says what Enter will do.
func TestBulkPause_PaletteRowsRunTheActions(t *testing.T) {
	b := bulkModel(t)
	runRow := func(m Model, label string) (Model, tea.Cmd) {
		t.Helper()
		m.dialog = dialogCommandPalette
		m.palette.commands = m.buildPaletteCommands()
		m.palette.query = label
		m.palette.filtered = filterPalette(label, m.palette.commands)
		m.palette.cursor = -1
		for i, c := range m.palette.filtered {
			if c.label == label {
				m.palette.cursor = i
			}
		}
		if m.palette.cursor < 0 {
			t.Fatalf("no palette row %q", label)
		}
		updated, cmd := m.Update(enterKey)
		return updated.(Model), cmd
	}

	got, _ := runRow(*b.m, "Pause reconnecting to all remote hosts")
	if !got.allPaused {
		t.Fatal("the palette's Pause row did not pause")
	}
	got, cmd := runRow(got, "Resume reconnecting to all remote hosts")
	if n := len(retryNowDials(cmd)); got.allPaused || n != 4 {
		t.Errorf("the palette's Resume row: allPaused=%v dials=%d, want off and 4 (gpu01, h2, h3, h5)", got.allPaused, n)
	}
	got.links = nil
	got, _ = runRow(got, "Reconnect all remote hosts now")
	if !strings.Contains(got.flashText, "Reconnecting") {
		t.Errorf("flash = %q, want the reconnect-all answer", got.flashText)
	}
}

func TestBulkPause_StatusBarTag(t *testing.T) {
	b := bulkModel(t)
	b.m.links = nil // nothing down: no banner, an ordinary bar
	b.m.width = 140
	b.m.notifications = NewNotificationCenter(30, 50) // the bar reads its count
	if strings.Contains(b.m.renderStatusBar(), remotesPausedBadge) {
		t.Fatal("the tag shows with the pause off")
	}
	got, _ := b.press(t, b.m, "remote.pause_all")
	got.flashText = ""
	if !strings.Contains(got.renderStatusBar(), remotesPausedBadge) {
		t.Errorf("status bar lacks %s:\n%s", remotesPausedBadge, got.renderStatusBar())
	}

	// A long flash keeps it, like the other fixed badges.
	got.devMode = true
	got.setFlash(`pane not created: unknown toggle "driftx" for plugin claude-code (see list_plugins)`)
	got.flashUntil = time.Now().Add(time.Minute)
	for _, width := range []int{100, 60} {
		got.width = width
		bar := got.renderStatusBar()
		for _, want := range []string{remotesPausedBadge, "[dev]", "[remote ", "pane not created"} {
			if !strings.Contains(bar, want) {
				t.Errorf("width %d: status bar %q lacks %q", width, bar, want)
			}
		}
		if strings.Contains(bar, "\n") {
			t.Errorf("width %d: status bar wrapped", width)
		}
	}

	// With NO flash on a narrow bar the hints are dropped, but the badges
	// stay: the pause is still in force once the flash has expired.
	got.flashText = ""
	for _, width := range []int{60, 40} {
		got.width = width
		bar := got.renderStatusBar()
		for _, want := range []string{remotesPausedBadge, "[dev]"} {
			if !strings.Contains(bar, want) {
				t.Errorf("width %d, no flash: status bar %q lacks %q", width, bar, want)
			}
		}
		if strings.Contains(bar, "F1 help") {
			t.Errorf("width %d: the hints fit after all, so this case proves nothing: %q", width, bar)
		}
		if strings.Contains(bar, "\n") || lipgloss.Width(bar) != width {
			t.Errorf("width %d: status bar is %d cells or wrapped: %q", width, lipgloss.Width(bar), bar)
		}
	}

	got.width = 140
	got, _ = b.press(t, &got, "remote.pause_all")
	got.flashText = ""
	if strings.Contains(got.renderStatusBar(), remotesPausedBadge) {
		t.Error("the tag outlived the pause")
	}
}

// Like a per-host pause, the session-wide one never freezes input.
func TestBulkPause_DoesNotFreezeInput(t *testing.T) {
	b := bulkModel(t)
	key := tea.KeyPressMsg{Code: 'x', Text: "x"}
	// Pressed while the outage is old (past the freeze window), or the
	// freeze would swallow the key that turns the pause on.
	got, _ := b.press(t, b.m, "remote.pause_all")
	// The link table is shared by pointer, so this moves the outage for both
	// models; b.m (Update copies the Model) is the unpaused control.
	got.linkFor(testDest).downAt = time.Now()
	if _, frozen := b.m.freezeInput(key); !frozen {
		t.Fatal("fixture: a down link inside the window does not freeze")
	}
	if _, frozen := got.freezeInput(key); frozen {
		t.Error("the session-wide pause froze the keyboard")
	}
}

// Under the session-wide pause the project menu's toggle reads the host's own
// pause: it offers Pause (a per-host pause that outlives the global one), and
// Reconnect now stays enabled. A success under it never ends the global pause.
func TestBulkPause_ProjectMenuUnderGlobalPause(t *testing.T) {
	b := bulkModel(t)
	got, _ := b.press(t, b.m, "remote.pause_all")

	got.openProjectCtxMenu(got.cur(), 3, 1)
	toggle, _ := menuItem(&got, ctxActTogglePause)
	now, _ := menuItem(&got, ctxActReconnectNow)
	if toggle.label != "Pause reconnecting" || !now.enabled {
		t.Fatalf("toggle=%q reconnect-now enabled=%v, want Pause and an enabled Reconnect now", toggle.label, now.enabled)
	}
	got.closeCtxMenu()

	got, _ = chooseProjectMenuRow(t, &got, ctxActTogglePause)
	if !got.hostPaused(testDest) {
		t.Fatal("Pause reconnecting under the session-wide pause did not pause the host itself")
	}

	// Reconnect now dials once; the host's own pause ends, the global one stays.
	got, cmd := chooseProjectMenuRow(t, &got, ctxActReconnectNow)
	if n := len(retryNowDials(cmd)); n != 1 {
		t.Fatalf("Reconnect now dialled %d times, want 1", n)
	}
	if got.hostPaused(testDest) || !got.allPaused || !got.destPaused(testDest) {
		t.Errorf("hostPaused=%v allPaused=%v destPaused=%v, want only the session-wide pause left",
			got.hostPaused(testDest), got.allPaused, got.destPaused(testDest))
	}
}

func TestBulkPause_SuccessDoesNotEndTheGlobalPause(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	got, _ := bulkHosts{}.press(t, m, "remote.pause_all")
	got.linkFor(testDest).dialing = true

	updated, _ := got.Update(redialResultMsg{gen: 2, dest: testDest, client: newFakeConn()})
	after := updated.(Model)
	if after.linkOf(testDest).active {
		t.Fatal("the successful dial was not adopted")
	}
	if !after.allPaused {
		t.Error("one host connecting ended the session-wide pause")
	}
}

func sameDials(got, want map[string]int) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
