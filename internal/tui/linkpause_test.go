package tui

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
)

// Pausing one remote host's reconnects (artyomsv/quil#299). Every automatic
// redial is an ssh authentication, so a paused host must cost none: no tick
// dials, no failure arms another, no drop starts a ladder, and launch does not
// wake it. Driven through Update, because each guard sits in a different arm.

// pausedLadderModel is retryNowModel (a ladder waiting out a backoff at
// attempt 5) with QUIL_HOME pointed away from the developer's real config,
// since pausing and resuming write it.
func pausedLadderModel(t *testing.T, d *recordingDialer) *Model {
	t.Helper()
	t.Setenv("QUIL_HOME", t.TempDir())
	return retryNowModel(t, d)
}

// chooseProjectMenuRow opens the project row's menu for the active project and
// presses Enter on the row with id, through Update. It fails the test when the
// row is absent or greyed.
func chooseProjectMenuRow(t *testing.T, m *Model, id ctxMenuAction) (Model, tea.Cmd) {
	t.Helper()
	p := m.cur()
	if p == nil {
		t.Fatal("fixture: no active project")
	}
	m.openProjectCtxMenu(p, 3, 1)
	if !m.ctxMenu.open() {
		t.Fatal("the project menu did not open")
	}
	row := -1
	for i, it := range m.ctxMenu.items {
		if it.id == id {
			row = i
		}
	}
	if row < 0 {
		t.Fatalf("the project menu has no row %d: %+v", id, m.ctxMenu.items)
	}
	if !m.ctxMenu.items[row].enabled {
		t.Fatalf("menu row %q is greyed", m.ctxMenu.items[row].label)
	}
	m.ctxMenu.cursor = row
	updated, cmd := m.Update(enterKey)
	return updated.(Model), cmd
}

func menuItem(m *Model, id ctxMenuAction) (ctxMenuItem, bool) {
	for _, it := range m.ctxMenu.items {
		if it.id == id {
			return it, true
		}
	}
	return ctxMenuItem{}, false
}

// The tick armed before the pause is still current by number (pauseDest bumps
// nothing), so the tick arm itself has to drop it.
func TestPause_ArmedTickDialsNothing(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	if !got.destPaused(testDest) {
		t.Fatal("Pause reconnecting did not pause the host")
	}

	_, cmd := got.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 5})
	if cmd != nil || d.calls != 0 {
		t.Errorf("the armed tick dialled a paused host (cmd=%v, calls=%d)", cmd != nil, d.calls)
	}
}

// A dial already in flight when the user pauses is let finish. If it fails, no
// next attempt is armed — but the ladder stays active so r still acts.
func TestPause_InFlightFailureArmsNoTick(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.linkFor(testDest).dialing = true

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	updated, cmd := got.Update(redialResultMsg{gen: 2, dest: testDest, err: errors.New("timed out")})
	after := updated.(Model)

	if cmd != nil {
		t.Error("a failed dial on a paused host returned a command; it must arm no retry")
	}
	ls := after.linkOf(testDest)
	if ls.attempt != 5 {
		t.Errorf("attempt = %d, want 5: nothing was scheduled", ls.attempt)
	}
	if !ls.active || ls.dialing {
		t.Errorf("active=%v dialing=%v, want an active ladder with no dial running", ls.active, ls.dialing)
	}
}

// The in-flight dial that SUCCEEDS is adopted, and it ends the pause — in
// memory and in the config — so an up host is not skipped at the next launch.
func TestPause_InFlightSuccessIsAdoptedAndClearsThePause(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.cfg.Destinations = []config.Destination{{Dest: testDest}}
	// The pause is written through config.Mutate, which edits the file on
	// disk, so the host's [[destinations]] entry has to be there first.
	if err := config.Save(config.ConfigPath(), m.cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	m.linkFor(testDest).dialing = true

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	cfg, err := config.Load(config.ConfigPath())
	if err != nil || len(cfg.Destinations) != 1 || !cfg.Destinations[0].Paused {
		t.Fatalf("fixture: the pause was not persisted (err=%v, %+v)", err, cfg.Destinations)
	}

	fresh := newFakeConn()
	updated, _ := got.Update(redialResultMsg{gen: 2, dest: testDest, client: fresh})
	after := updated.(Model)

	if after.linkOf(testDest).active {
		t.Error("the successful dial was not adopted")
	}
	if after.destPaused(testDest) {
		t.Error("the host is still paused after reconnecting")
	}
	cfg, err = config.Load(config.ConfigPath())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Destinations) != 1 || cfg.Destinations[0].Paused {
		t.Errorf("config destinations = %+v, want the entry unpaused", cfg.Destinations)
	}
}

// A drop while paused records the loss (banner, active) and starts no ladder —
// and on a router the listen loop is still re-armed, or every OTHER daemon
// goes silent behind the paused one.
func TestPause_LinkLostStartsNoLadderButStillListens(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	m, conns := routerModel("", "gpu01")
	m.SetRedialFunc("gpu01", func(Client) (Client, error) { return nil, errors.New("refused") })
	m.SetDestPaused("gpu01", true)

	updated, cmd := m.Update(linkLostMsg{gen: m.clientGen, dest: "gpu01", err: errors.New("EOF")})
	got := updated.(Model)

	ls := got.linkOf("gpu01")
	if !ls.active {
		t.Fatal("the drop was not recorded; resume would find no link to act on")
	}
	if ls.attempt != 0 || !ls.nextAt.IsZero() {
		t.Errorf("attempt=%d nextAt=%v, want no attempt armed for a paused host", ls.attempt, ls.nextAt)
	}

	out, _ := ipc.NewMessage(ipc.MsgPaneOutput, ipc.PaneOutputPayload{PaneID: "p-local", Data: []byte("alive")})
	conns[""].recv <- out
	if !batchYields(cmd, func(msg tea.Msg) bool {
		o, ok := msg.(PaneOutputMsg)
		return ok && o.PaneID == "p-local"
	}) {
		t.Fatal("the listen loop was not re-armed for the other daemons")
	}
}

// A paused host never freezes input, even inside the freeze window, while the
// same link unpaused does (the control that keeps this from passing vacuously).
func TestPause_DoesNotFreezeInput(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.linkFor(testDest).downAt = time.Now()
	key := tea.KeyPressMsg{Code: 'x', Text: "x"}
	paste := clipboardPastedMsg{paneID: "p0"}

	if _, frozen := m.freezeInput(key); !frozen {
		t.Fatal("fixture: an unpaused link inside the window does not freeze")
	}
	if _, frozen := m.freezeInput(paste); !frozen {
		t.Fatal("fixture: a paste to an unpaused down link is not frozen")
	}

	m.SetDestPaused(testDest, true)
	if _, frozen := m.freezeInput(key); frozen {
		t.Error("a paused host froze the keyboard")
	}
	if _, frozen := m.freezeInput(paste); frozen {
		t.Error("a paused host froze a delayed paste")
	}
}

// Every banner rung says paused, offers the key, and keeps ctrl+q.
func TestPause_BannerOffersReconnectOnEveryRung(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.SetDestPaused(testDest, true)

	rungs := m.bannerCandidates()
	if len(rungs) == 0 {
		t.Fatal("no banner candidates")
	}
	for i, c := range rungs {
		if !strings.Contains(c, "r reconnects") {
			t.Errorf("rung %d (%q) does not offer %q", i, c, "r reconnects")
		}
		if !strings.Contains(c, "ctrl+q") {
			t.Errorf("rung %d (%q) has no exit hint", i, c)
		}
	}
	out := stripANSI(m.renderReconnectBanner(120))
	if !strings.Contains(out, "paused") || strings.Contains(out, bannerRetryNowHint) {
		t.Errorf("banner does not read as paused:\n%s", out)
	}
	if r := m.linkDownReason(testDest); !strings.Contains(r, "reconnecting paused") {
		t.Errorf("linkDownReason = %q, want it to say reconnecting is paused", r)
	}
}

// r on a paused host with a live ladder is the resume: one dial now, pause gone.
func TestPause_ReconnectKeyResumesAndDialsOnce(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.SetDestPaused(testDest, true)

	updated, cmd := m.Update(retryKey)
	got := updated.(Model)

	if dials := retryNowDials(cmd); d.calls != 1 || len(dials) != 1 {
		t.Fatalf("dialer called %d times, %d results; want exactly one dial", d.calls, len(dials))
	}
	if got.destPaused(testDest) {
		t.Error("r did not clear the pause")
	}
}

// pausedOfflineModel is a host paused at launch: a seeded stand-in row with a
// dialer and no ladder.
func pausedOfflineModel(t *testing.T, d *recordingDialer) Model {
	t.Helper()
	t.Setenv("QUIL_HOME", t.TempDir())
	m := Model{client: NewRouter(map[string]Client{}), cfg: config.Default(), width: 80, height: 24}
	m.initKeymap()
	m.tabDragFromIdx = -1
	m.SeedOfflineDest(testDest, testDest, offlineRetrying, "paused", nil)
	m.SetRedialFunc(testDest, d.dial)
	m.SetDestPaused(testDest, true)
	return m
}

// Launch does not wake a paused host: waking it is the authentication the
// pause exists to avoid. Through the one production call site, the first resize.
func TestPause_LaunchWakeSkipsAPausedHost(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedOfflineModel(t, d)

	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	got := next.(Model)

	if got.offlineWoken[testDest] || got.linkOf(testDest).active {
		t.Error("the first resize woke a paused host")
	}
	if d.calls != 0 {
		t.Errorf("dialer called %d times at launch for a paused host", d.calls)
	}
}

// r on a host paused at launch (no ladder at all) resumes it and dials once.
func TestPause_ReconnectKeyOnPausedOfflineRowDialsOnce(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedOfflineModel(t, d)

	updated, cmd := m.Update(retryKey)
	got := updated.(Model)

	if dials := retryNowDials(cmd); d.calls != 1 || len(dials) != 1 {
		t.Fatalf("dialer called %d times, %d results; want exactly one dial", d.calls, len(dials))
	}
	if got.destPaused(testDest) {
		t.Error("r did not clear the pause")
	}
	ls := got.linkOf(testDest)
	if !ls.active || !ls.dialing {
		t.Errorf("active=%v dialing=%v, want a ladder with its dial in flight", ls.active, ls.dialing)
	}
	// The result arm continues the ordinary ladder from here.
	updated, cmd = got.Update(retryNowDials(cmd)[0])
	if cmd == nil || updated.(Model).linkOf(testDest).attempt != 1 {
		t.Error("a failed resume dial did not continue the ordinary ladder")
	}
}

// The menu on a paused stand-in offers Reconnect now and Resume; on a healthy
// host Reconnect now is greyed (not hidden) and Pause is offered.
func TestPause_MenuRowsFollowTheLinkState(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedOfflineModel(t, d)
	m.openProjectCtxMenu(m.cur(), 3, 1)
	now, ok := menuItem(&m, ctxActReconnectNow)
	toggle, ok2 := menuItem(&m, ctxActTogglePause)
	if !ok || !ok2 {
		t.Fatalf("a paused remote row lacks the reconnect rows: %+v", m.ctxMenu.items)
	}
	if !now.enabled || toggle.label != "Resume reconnecting" {
		t.Errorf("paused row: Reconnect now enabled=%v, toggle=%q", now.enabled, toggle.label)
	}
	if last := m.ctxMenu.items[len(m.ctxMenu.items)-1]; last.id != ctxActDisconnectHost {
		t.Errorf("last row = %q, want Disconnect host… to stay last", last.label)
	}

	h := pausedLadderModel(t, d)
	h.links = nil // healthy
	h.openProjectCtxMenu(h.cur(), 3, 1)
	now, _ = menuItem(h, ctxActReconnectNow)
	toggle, _ = menuItem(h, ctxActTogglePause)
	if now.enabled {
		t.Error("Reconnect now is enabled on a healthy link")
	}
	if !toggle.enabled || toggle.label != "Pause reconnecting" {
		t.Errorf("healthy row toggle = %+v, want an enabled Pause reconnecting", toggle)
	}

	local := &Model{width: 80, height: 24, projects: []*ProjectModel{{ID: "p-l", Name: "local"}}}
	local.SetRedialFunc("", d.dial)
	local.openProjectCtxMenu(local.cur(), 3, 1)
	if _, has := menuItem(local, ctxActTogglePause); has {
		t.Error("the local daemon's row offers a reconnect pause")
	}
}

// Resume from the menu on a paused stand-in dials at once.
func TestPause_MenuResumeDialsOnce(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedOfflineModel(t, d)

	got, cmd := chooseProjectMenuRow(t, &m, ctxActTogglePause)
	if dials := retryNowDials(cmd); d.calls != 1 || len(dials) != 1 {
		t.Fatalf("dialer called %d times, %d results; want exactly one dial", d.calls, len(dials))
	}
	if got.destPaused(testDest) {
		t.Error("Resume reconnecting left the host paused")
	}
}

// Disconnecting a host forgets its pause; a host connected again starts fresh.
func TestPause_DisconnectForgetsThePause(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	m := Model{
		client:        NewRouter(map[string]Client{"": newFakeConn(), "gpu01": newFakeConn()}),
		projects:      []*ProjectModel{{ID: "p-local", Name: "local"}, {ID: "p-gpu", Name: "remote", Dest: "gpu01"}},
		redialFns:     map[string]RedialFunc{"gpu01": func(Client) (Client, error) { return nil, nil }},
		closeClientFn: func(Client) {},
	}
	m.SetDestPaused("gpu01", true)

	m.disconnectDest("gpu01")

	if m.destPaused("gpu01") {
		t.Error("the pause survived disconnecting the host")
	}
}

// Pause writes paused = true to the host's [[destinations]] entry and resume
// removes it; other entries are untouched.
func TestPause_PersistsToTheDestinationEntry(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	// The host is down (the fixture ladder is active): only a down host is saved.
	m.cfg.Destinations = []config.Destination{{Dest: "other"}, {Dest: testDest}}
	if err := config.Save(config.ConfigPath(), m.cfg); err != nil {
		t.Fatal(err)
	}

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	cfg, err := config.Load(config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Destinations[0].Paused || !cfg.Destinations[1].Paused {
		t.Errorf("after pause: %+v, want only %s paused", cfg.Destinations, testDest)
	}
	if !got.cfg.Destinations[1].Paused {
		t.Error("the in-memory config was not updated; the exit save would write the stale flag")
	}

	got, _ = chooseProjectMenuRow(t, &got, ctxActTogglePause)
	if got.destPaused(testDest) {
		t.Fatal("Resume reconnecting left the host paused")
	}
	raw, err := os.ReadFile(config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "paused") {
		t.Errorf("config still names paused after resume:\n%s", raw)
	}
}

// A host that is not a [[destinations]] entry (the --remote host) pauses for
// the session only: nothing is written, and no error is shown.
func TestPause_NonDestinationHostPersistsNothing(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.links = nil

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)

	if !got.destPaused(testDest) {
		t.Fatal("the host was not paused")
	}
	if _, err := os.Stat(config.ConfigPath()); !os.IsNotExist(err) {
		t.Errorf("a config file was written for a host with no [[destinations]] entry (stat err=%v)", err)
	}
	if got.flashErr {
		t.Errorf("an error flash was shown: %q", got.flashText)
	}
}

// The offline pane area says paused and offers the key only when it fits;
// PlaceVertical does not clip.
func TestPause_OfflineAreaSaysPaused(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedOfflineModel(t, d)
	p := m.cur()

	out := m.offlineTabAreaMsg(p, 100, 30)
	if !strings.Contains(out, "Reconnecting paused.") || !strings.Contains(out, "Press r to reconnect.") {
		t.Errorf("offline area does not read as paused:\n%s", out)
	}
	for _, h := range []int{3, 4, 5} {
		out := m.offlineTabAreaMsg(p, 100, h)
		if rows := strings.Count(out, "\n") + 1; rows > h {
			t.Errorf("h=%d produced %d rows:\n%q", h, rows, out)
		}
		if want := h >= 4; strings.Contains(out, "to reconnect") != want {
			t.Errorf("h=%d: hint shown = %v, want %v:\n%q", h, !want, want, out)
		}
	}
}

// The sidebar marks a paused down host with its own glyph and dims the name;
// a healthy host paused in advance shows nothing.
func TestPause_SidebarGlyph(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedOfflineModel(t, d)
	if g := m.linkGlyph(testDest, m.cur().Offline); g != glyphLinkPaused {
		t.Errorf("paused stand-in glyph = %q, want %q", g, glyphLinkPaused)
	}
	h := &Model{}
	h.SetDestPaused(testDest, true)
	if g := h.linkGlyph(testDest, nil); g != "" {
		t.Errorf("healthy paused host glyph = %q, want none", g)
	}

	if styleSGR(t, sidebarLinkPausedStyle) == "" {
		return
	}
	sgr := styleSGR(t, sidebarLinkPausedStyle)
	row := projectRow("alpha", paneStateCounts{}, 0, glyphLinkPaused, false, 30, &OfflineState{}, rowHighlightNone)
	if i, j := strings.Index(row, sgr), strings.Index(row, "alpha"); i < 0 || i > j {
		t.Errorf("the paused project's name is not dimmed: %q", row)
	}
	plain := projectRow("alpha", paneStateCounts{}, 0, "", false, 30, nil, rowHighlightNone)
	if strings.Contains(plain, sgr) {
		t.Errorf("an unpaused row carries the paused style: %q", plain)
	}
}

// A host paused at launch can still be connected by hand (New Project → that
// host): destDialedMsg adopts it through adoptDest, not the redial result arm.
// It is up, so its pause ends there too — in memory and in the config —
// or the next launch skips a host the user just connected to.
func TestPause_ConnectingThePausedHostClearsThePause(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	m := Model{
		width: 100, height: 30,
		client:   NewRouter(map[string]Client{"": newFakeConn()}),
		attached: map[string]bool{},
	}
	m.cfg.Destinations = []config.Destination{{Dest: "gpu01", Paused: true}}
	if err := config.Save(config.ConfigPath(), m.cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	m.SetDestPaused("gpu01", true)
	m.projectFormDialing = "gpu01" // the New Project dialog asked for this host

	updated, _ := m.Update(destDialedMsg{dest: "gpu01", client: newFakeConn()})
	got := updated.(Model)

	if got.destPaused("gpu01") {
		t.Error("the host is still paused after the user connected it")
	}
	cfg, err := config.Load(config.ConfigPath())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Destinations) != 1 || cfg.Destinations[0].Paused {
		t.Errorf("config destinations = %+v, want the entry unpaused", cfg.Destinations)
	}
}

// A pause on a HEALTHY host means "if it drops, don't retry". Nothing clears
// it while the link stays up, so it is not saved then — a saved flag would
// skip a host that never went down at the next launch. When the link does
// drop, the pause is saved, because that is when the next launch must honour it.
func TestPause_HealthyHostIsSavedOnlyWhenItDrops(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	m, _ := routerModel("", "gpu01")
	m.SetRedialFunc("gpu01", func(Client) (Client, error) { return nil, errors.New("refused") })
	m.cfg.Destinations = []config.Destination{{Dest: "gpu01"}}
	if err := config.Save(config.ConfigPath(), m.cfg); err != nil {
		t.Fatal(err)
	}

	m.pauseDest("gpu01")
	if !m.destPaused("gpu01") {
		t.Fatal("fixture: the healthy host was not paused")
	}
	if cfg, err := config.Load(config.ConfigPath()); err != nil || cfg.Destinations[0].Paused {
		t.Fatalf("a pause on a healthy host was saved (err=%v, %+v)", err, cfg.Destinations)
	}
	if m.cfg.Destinations[0].Paused {
		t.Fatal("a pause on a healthy host reached the in-memory config; the exit save would write it")
	}

	updated, _ := m.Update(linkLostMsg{gen: m.clientGen, dest: "gpu01", err: errors.New("EOF")})
	got := updated.(Model)
	cfg, err := config.Load(config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Destinations[0].Paused {
		t.Errorf("the host dropped while paused but the pause was not saved: %+v", cfg.Destinations)
	}
	if !got.cfg.Destinations[0].Paused {
		t.Error("the in-memory config was not updated on the drop")
	}
}

// The host this client was started against (--remote) is paused for the
// session only, even when it is ALSO a [[destinations]] entry: writing it
// would skip that host at the next plain launch.
func TestPause_HomeDestIsNeverSaved(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d) // the fixture ladder is active: the host is down
	m.SetHomeDest(testDest)
	m.cfg.Destinations = []config.Destination{{Dest: testDest}}
	if err := config.Save(config.ConfigPath(), m.cfg); err != nil {
		t.Fatal(err)
	}

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	if !got.destPaused(testDest) {
		t.Fatal("the --remote host was not paused for the session")
	}
	cfg, err := config.Load(config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Destinations[0].Paused || got.cfg.Destinations[0].Paused {
		t.Errorf("the --remote host's pause was saved (file %+v, memory %+v)", cfg.Destinations, got.cfg.Destinations)
	}
}

// Resume on a healthy host paused in advance only lifts the pause: the link is
// up, so there is nothing to dial and no ladder to start.
func TestPause_ResumeOnAHealthyHostDialsNothing(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := pausedLadderModel(t, d)
	m.links = nil // the host is up

	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	if !got.destPaused(testDest) {
		t.Fatal("fixture: the healthy host was not paused")
	}
	got, cmd := chooseProjectMenuRow(t, &got, ctxActTogglePause)

	if got.destPaused(testDest) {
		t.Error("Resume reconnecting left the healthy host paused")
	}
	if n := len(retryNowDials(cmd)); n != 0 || d.calls != 0 {
		t.Errorf("resuming a healthy host dialled it (dials=%d, calls=%d)", n, d.calls)
	}
	if got.linkOf(testDest).active {
		t.Error("resuming a healthy host started a reconnect ladder")
	}
	if !strings.Contains(got.flashText, "resumed") {
		t.Errorf("flash = %q, want it to say reconnecting resumed", got.flashText)
	}
}
