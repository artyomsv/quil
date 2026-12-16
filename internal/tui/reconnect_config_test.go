package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/config"
)

// [reconnect] (artyomsv/quil#299): the configurable plateau, the attempt
// limit that parks a remote ladder, and the long-pause reset on resume.

// The default curve must be the curve that shipped before the table existed:
// 500 ms doubling, then settling at 5 minutes, half jitter.
func TestReconnectDelayWith_DefaultIsTodaysCurve(t *testing.T) {
	pins := []struct {
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{1, 1, 500 * time.Millisecond},
		{1, 0, 250 * time.Millisecond},
		{4, 1, 4 * time.Second},
		{5, 1, 8 * time.Second},
		{10, 1, 256 * time.Second},
		{11, 1, 5 * time.Minute},
		{11, 0, 150 * time.Second},
		{60, 1, 5 * time.Minute},
	}
	for _, p := range pins {
		if got := reconnectDelayWith(p.attempt, p.jitter, config.DefaultReconnectMaxDelay); got != p.want {
			t.Errorf("reconnectDelayWith(%d, %v, default) = %v, want %v", p.attempt, p.jitter, got, p.want)
		}
	}
	for a := 1; a <= 70; a++ {
		for _, j := range []float64{0, 0.37, 1} {
			old := reconnectDelay(a, j)
			if got := reconnectDelayWith(a, j, 0); got != old {
				t.Fatalf("zero plateau (a Model literal) at attempt %d = %v, want the default curve's %v", a, got, old)
			}
			if got := reconnectDelayWith(a, j, 5*time.Minute); got != old {
				t.Fatalf("5m plateau at attempt %d = %v, want %v", a, got, old)
			}
		}
	}
	if reconnectSlowMaxDelay != config.DefaultReconnectMaxDelay {
		t.Fatalf("reconnectSlowMaxDelay = %v, want config's default %v", reconnectSlowMaxDelay, config.DefaultReconnectMaxDelay)
	}
	// The config floor is the early cap, so a configured plateau never sits
	// below the fast rungs.
	if config.MinReconnectMaxDelay < reconnectMaxDelay {
		t.Fatalf("config.MinReconnectMaxDelay %v is below the early cap %v", config.MinReconnectMaxDelay, reconnectMaxDelay)
	}
}

func TestReconnectDelayWith_HonoursThePlateau(t *testing.T) {
	tests := []struct {
		name    string
		plateau time.Duration
		attempt int
		want    time.Duration
	}{
		{"smaller plateau, still doubling", 30 * time.Second, 6, 16 * time.Second},
		{"smaller plateau reached", 30 * time.Second, 7, 30 * time.Second},
		{"smaller plateau held", 30 * time.Second, 60, 30 * time.Second},
		{"larger plateau keeps doubling past 5m", time.Hour, 11, 512 * time.Second},
		{"larger plateau keeps doubling", time.Hour, 13, 2048 * time.Second},
		{"larger plateau reached", time.Hour, 14, time.Hour},
		{"larger plateau held past the shift wrap", time.Hour, 60, time.Hour},
		{"early rungs unchanged by a large plateau", time.Hour, 3, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reconnectDelayWith(tt.attempt, 1, tt.plateau); got != tt.want {
				t.Errorf("reconnectDelayWith(%d, 1, %v) = %v, want %v", tt.attempt, tt.plateau, got, tt.want)
			}
		})
	}
	// A plateau below the early cap (unreachable through config, which clamps)
	// still never lets an early rung exceed it.
	for a := 1; a <= 70; a++ {
		if got := reconnectDelayWith(a, 1, 3*time.Second); got > 3*time.Second || got <= 0 {
			t.Fatalf("attempt %d with a 3s plateau = %v", a, got)
		}
	}
}

// NewModel reads [reconnect] once; a bad value is corrected, not fatal.
func TestResolveReconnect_ClampsAtLaunch(t *testing.T) {
	d, n := resolveReconnect(config.ReconnectConfig{MaxDelay: "2s", MaxAttempts: -4})
	if d != config.MinReconnectMaxDelay || n != 0 {
		t.Fatalf("resolveReconnect = %v, %d; want %v, 0", d, n, config.MinReconnectMaxDelay)
	}
}

// limitModel is retryNowModel with the ladder at attempt 1 and a dial for it
// in flight, under max_attempts = limit.
func limitModel(t *testing.T, d *recordingDialer, limit int) *Model {
	t.Helper()
	m := retryNowModel(t, d)
	m.reconnectMaxAttempts = limit
	ls := m.linkFor(testDest)
	ls.attempt = 1
	ls.dialing = true
	return m
}

// failDial feeds one failed dial result for the current attempt and returns
// the Model and the command Update produced.
func failDial(t *testing.T, m Model, gen int) (Model, bool) {
	t.Helper()
	updated, cmd := m.Update(redialResultMsg{gen: gen, dest: testDest, err: errors.New("connection timed out")})
	return updated.(Model), cmd != nil
}

// fireTick feeds the armed attempt's tick, which starts its dial.
func fireTick(t *testing.T, m Model, gen int) Model {
	t.Helper()
	attempt := m.linkOf(testDest).attempt
	updated, cmd := m.Update(redialTickMsg{gen: gen, dest: testDest, attempt: attempt})
	if cmd == nil {
		t.Fatalf("the tick for attempt %d started no dial", attempt)
	}
	return updated.(Model)
}

func TestMaxAttempts_ParksAfterTheLimitThroughUpdate(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := *limitModel(t, d, 3)

	for attempt := 1; attempt <= 2; attempt++ {
		var armed bool
		m, armed = failDial(t, m, 2)
		if !armed || m.linkOf(testDest).parked {
			t.Fatalf("failure %d: armed=%v parked=%v; want the next attempt armed", attempt, armed, m.linkOf(testDest).parked)
		}
		m = fireTick(t, m, 2)
	}
	if got := m.linkOf(testDest).attempt; got != 3 {
		t.Fatalf("fixture: attempt = %d, want 3", got)
	}

	m, armed := failDial(t, m, 2)
	ls := m.linkOf(testDest)
	if armed {
		t.Error("the third failure armed another attempt; the limit is 3")
	}
	if !ls.parked || !ls.active || ls.dialing {
		t.Fatalf("parked=%v active=%v dialing=%v; want a parked, still-active ladder", ls.parked, ls.active, ls.dialing)
	}
	if !errors.Is(ls.lastErr, errReconnectGaveUp) {
		t.Errorf("lastErr = %v, want the attempt-limit reason", ls.lastErr)
	}
	banner := stripANSI(m.renderReconnectBanner(200))
	for _, want := range []string{bannerResumeHint, "gave up after 3 attempts", "connection timed out"} {
		if !strings.Contains(banner, want) {
			t.Errorf("banner %q lacks %q", banner, want)
		}
	}
	// No further automatic attempt: the tick for this attempt is dropped.
	if _, cmd := m.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 3}); cmd != nil {
		t.Error("a tick dialled a link parked by the attempt limit")
	}
}

// A manual r on a link parked by the limit is ONE try: its failure re-parks at
// once, without moving the attempt number.
func TestMaxAttempts_FailedManualRetryReparksAtOnce(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := *limitModel(t, d, 1)
	m, _ = failDial(t, m, 2)
	if !m.linkOf(testDest).parked {
		t.Fatal("fixture: the first failure did not park under max_attempts = 1")
	}

	updated, cmd := m.Update(retryKey)
	m = updated.(Model)
	if dials := retryNowDials(cmd); d.calls != 1 || len(dials) != 1 {
		t.Fatalf("r on a parked link: %d dial(s), %d result(s); want one", d.calls, len(dials))
	}
	if ls := m.linkOf(testDest); ls.parked || !ls.dialing {
		t.Fatalf("during the manual dial: parked=%v dialing=%v", ls.parked, ls.dialing)
	}

	m, armed := failDial(t, m, 2)
	ls := m.linkOf(testDest)
	if armed || !ls.parked || ls.attempt != 1 {
		t.Errorf("after the failed manual dial: armed=%v parked=%v attempt=%d; want re-parked at attempt 1",
			armed, ls.parked, ls.attempt)
	}
}

func TestMaxAttempts_ZeroNeverParks(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := *limitModel(t, d, 0)
	m.linkFor(testDest).attempt = 500
	m, armed := failDial(t, m, 2)
	if !armed || m.linkOf(testDest).parked {
		t.Fatalf("max_attempts = 0 at attempt 500: armed=%v parked=%v; want the ladder to keep climbing",
			armed, m.linkOf(testDest).parked)
	}
}

// The local daemon keeps its own bound (localRedialAttempts in cmd/quil).
func TestMaxAttempts_DoesNotApplyToTheLocalDaemon(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := Model{reconnectMaxAttempts: 2}
	m.SetRedialFunc("", d.dial)
	m.SetRedialFunc(testDest, d.dial)
	m.linkFor("").attempt = 10
	m.linkFor(testDest).attempt = 10
	if m.attemptLimitReached("") {
		t.Error("the local daemon's ladder hit the remote attempt limit")
	}
	if !m.attemptLimitReached(testDest) {
		t.Error("a remote ladder past the limit did not report it")
	}
}

// A successful reconnect resets the count, so the next outage gets the whole
// allowance again.
func TestMaxAttempts_SuccessResetsTheCount(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := *limitModel(t, d, 3)
	m, _ = failDial(t, m, 2)
	m = fireTick(t, m, 2)
	m, _ = failDial(t, m, 2)
	m = fireTick(t, m, 2)
	if got := m.linkOf(testDest).attempt; got != 3 {
		t.Fatalf("fixture: attempt = %d, want 3", got)
	}

	updated, _ := m.Update(redialResultMsg{gen: 2, dest: testDest, client: newFakeConn()})
	m = updated.(Model)
	if ls := m.linkOf(testDest); ls.active || ls.attempt != 0 {
		t.Fatalf("after success: active=%v attempt=%d", ls.active, ls.attempt)
	}

	// Past the flap window, so the next drop is a fresh outage.
	m.linkFor(testDest).lastUpAt = time.Now().Add(-time.Minute)
	updated, _ = m.Update(linkLostMsg{gen: m.clientGen, dest: testDest, err: errors.New("EOF")})
	m = updated.(Model)
	gen := m.linkOf(testDest).gen
	if got := m.linkOf(testDest).attempt; got != 1 {
		t.Fatalf("new outage starts at attempt %d, want 1", got)
	}
	m, armed := failDial(t, m, gen)
	if !armed || m.linkOf(testDest).parked {
		t.Error("the first failure of a new outage parked: the count was not reset by the success")
	}
}

// pauseClockModel is pausedLadderModel (attempt 5, gen 2) with a clock the
// test moves.
func pauseClockModel(t *testing.T, d *recordingDialer) (*Model, *time.Time) {
	t.Helper()
	m := pausedLadderModel(t, d)
	now := time.Now()
	m.now = func() time.Time { return now }
	return m, &now
}

func TestLongPause_ResumeRestartsTheLadder(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m, now := pauseClockModel(t, d)
	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)
	if !got.hostPaused(testDest) {
		t.Fatal("fixture: the host was not paused")
	}

	*now = now.Add(longPauseReset + time.Minute)
	updated, cmd := got.Update(retryKey)
	got = updated.(Model)
	dials := retryNowDials(cmd)
	if len(dials) != 1 {
		t.Fatalf("resume dialled %d time(s), want 1", len(dials))
	}
	ls := got.linkOf(testDest)
	if ls.attempt != 0 || ls.gen != 3 || dials[0].gen != 3 {
		t.Fatalf("attempt=%d gen=%d dial gen=%d; want the ladder restarted (attempt 0, gen 3)", ls.attempt, ls.gen, dials[0].gen)
	}
	// The tick armed before the pause is retired by the gen bump.
	if _, c := got.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 5}); c != nil {
		t.Error("the tick armed before the pause still dialled")
	}

	got, armed := failDial(t, got, 3)
	ls = got.linkOf(testDest)
	if !armed || ls.attempt != 1 {
		t.Fatalf("after the resume dial failed: armed=%v attempt=%d; want attempt 1", armed, ls.attempt)
	}
	if wait := time.Until(ls.nextAt); wait > time.Second {
		t.Errorf("next attempt in %v, want the first fast rung (at most 500ms)", wait)
	}
}

func TestLongPause_ShortPauseKeepsItsPlace(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m, now := pauseClockModel(t, d)
	got, _ := chooseProjectMenuRow(t, m, ctxActTogglePause)

	*now = now.Add(longPauseReset - time.Minute)
	updated, cmd := got.Update(retryKey)
	got = updated.(Model)
	if dials := retryNowDials(cmd); len(dials) != 1 || dials[0].gen != 2 {
		t.Fatalf("resume after a short pause: %d dial(s); want one at gen 2", len(dials))
	}
	if ls := got.linkOf(testDest); ls.attempt != 5 || ls.gen != 2 {
		t.Errorf("attempt=%d gen=%d; a short pause must keep attempt 5 and gen 2", ls.attempt, ls.gen)
	}
}

func TestLongPause_SessionWideResumeRestartsTheLadder(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m, now := pauseClockModel(t, d)
	updated, _ := m.toggleRemotesPaused()
	got := updated.(Model)
	if !got.allPaused {
		t.Fatal("fixture: the session-wide pause did not turn on")
	}

	*now = now.Add(longPauseReset)
	updated, cmd := got.toggleRemotesPaused()
	got = updated.(Model)
	if dials := retryNowDials(cmd); len(dials) != 1 || dials[0].gen != 3 {
		t.Fatalf("session-wide resume: %d dial(s); want one at gen 3", len(dials))
	}
	if ls := got.linkOf(testDest); ls.attempt != 0 {
		t.Errorf("attempt = %d after a %v session-wide pause, want 0", ls.attempt, longPauseReset)
	}
	if !got.allPausedAt.IsZero() {
		t.Error("allPausedAt outlived the pause")
	}
}

// Overlapping pauses are ONE pause to the host. Session-wide at t0, the
// host's own at t9, session-wide resume at t10 (the host stays paused), the
// host's resume at t11: eleven minutes without a retry, so the ladder
// restarts — measuring only the host's own two minutes would not
// (review finding on PR 304).
func TestLongPause_OwnPauseCarriesAnEarlierSessionWidePause(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m, now := pauseClockModel(t, d)
	start := *now
	updated, _ := m.toggleRemotesPaused()
	got := updated.(Model)

	*now = start.Add(9 * time.Minute)
	got.pauseDest(testDest)
	*now = start.Add(10 * time.Minute)
	updated, cmd := got.toggleRemotesPaused()
	got = updated.(Model)
	if n := len(retryNowDials(cmd)); n != 0 {
		t.Fatalf("the session-wide resume dialled a host still paused on its own (%d dials)", n)
	}

	*now = start.Add(11 * time.Minute)
	updated, cmd = got.resumeDest(testDest)
	got = updated.(Model)
	if n := len(retryNowDials(cmd)); n != 1 {
		t.Fatalf("resume dialled %d time(s), want 1", n)
	}
	if a := got.linkOf(testDest).attempt; a != 0 {
		t.Errorf("attempt = %d after 11 minutes of overlapping pauses, want 0", a)
	}
}

// The other order: the host's own pause at t0, the session-wide one at t3,
// the host resumed at t5 (still covered; five minutes, no reset), the
// session-wide resume at t11 — eleven minutes from the host's own start.
func TestLongPause_SessionWideResumeCarriesAnEarlierOwnPause(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m, now := pauseClockModel(t, d)
	start := *now
	m.pauseDest(testDest)

	*now = start.Add(3 * time.Minute)
	updated, _ := m.toggleRemotesPaused()
	got := updated.(Model)

	*now = start.Add(5 * time.Minute)
	updated, cmd := got.resumeDest(testDest)
	got = updated.(Model)
	dials := retryNowDials(cmd)
	if len(dials) != 1 {
		t.Fatalf("the host's resume dialled %d time(s), want 1", len(dials))
	}
	if a := got.linkOf(testDest).attempt; a != 5 {
		t.Fatalf("attempt = %d after a five-minute own pause, want 5 (no reset yet)", a)
	}
	// The dial fails; under the session-wide pause it arms nothing.
	got, armed := failDial(t, got, dials[0].gen)
	if armed {
		t.Fatal("a failure under the session-wide pause armed a retry")
	}

	*now = start.Add(11 * time.Minute)
	updated, cmd = got.toggleRemotesPaused()
	got = updated.(Model)
	if n := len(retryNowDials(cmd)); n != 1 {
		t.Fatalf("the session-wide resume dialled %d time(s), want 1", n)
	}
	if a := got.linkOf(testDest).attempt; a != 0 {
		t.Errorf("attempt = %d after 11 minutes of overlapping pauses, want 0", a)
	}
	if got.coveredSince != nil {
		t.Error("coveredSince outlived the session-wide pause")
	}
}

// Own pause at t0, session-wide at t3, host resumed at t5 and paused again at
// t6, session-wide resume at t8, host resume at t11: one continuous pause
// from t0, so the ladder restarts (review finding on PR 304).
func TestLongPause_RepauseUnderSessionWideKeepsTheFirstStart(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m, now := pauseClockModel(t, d)
	start := *now
	m.pauseDest(testDest)

	*now = start.Add(3 * time.Minute)
	updated, _ := m.toggleRemotesPaused()
	got := updated.(Model)

	*now = start.Add(5 * time.Minute)
	updated, cmd := got.resumeDest(testDest)
	got = updated.(Model)
	dials := retryNowDials(cmd)
	if len(dials) != 1 {
		t.Fatalf("the host's resume dialled %d time(s), want 1", len(dials))
	}
	got, _ = failDial(t, got, dials[0].gen)

	*now = start.Add(6 * time.Minute)
	got.pauseDest(testDest)
	*now = start.Add(8 * time.Minute)
	updated, _ = got.toggleRemotesPaused()
	got = updated.(Model)

	*now = start.Add(11 * time.Minute)
	updated, cmd = got.resumeDest(testDest)
	got = updated.(Model)
	if n := len(retryNowDials(cmd)); n != 1 {
		t.Fatalf("the final resume dialled %d time(s), want 1", n)
	}
	if a := got.linkOf(testDest).attempt; a != 0 {
		t.Errorf("attempt = %d after 11 minutes of continuous pause, want 0", a)
	}
}
