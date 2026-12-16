package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// The reconnect key dials NOW (artyomsv/quil#299). It used to re-arm the
// backoff timer only, and only for a parked link: after a laptop wake the user
// pressed the key the banner offered and still waited up to five minutes.
// Every case is driven through Update, because the defects were at the call
// site — which key reached which arm — not in the decision function.

// retryNowModel is a remote session on testDest whose ladder is waiting out a
// backoff: attempt 5 armed, its tick four minutes away.
func retryNowModel(t *testing.T, d *recordingDialer) *Model {
	t.Helper()
	m := newReconnectTestModel(t, 1)
	m.initKeymap()
	m.client = newFakeConn()
	// NewModel's "no tab drag". A bare Model has 0, which keyboardOwned reads
	// as a drag in progress, so the key would never be free.
	m.tabDragFromIdx = -1
	m.SetRedialFunc(testDest, d.dial)
	ls := m.linkFor(testDest)
	ls.active = true
	ls.gen = 2
	ls.attempt = 5
	ls.nextAt = time.Now().Add(4 * time.Minute)
	ls.downAt = time.Now().Add(-10 * time.Minute)
	ls.lastErr = errors.New("connection timed out")
	return m
}

// retryNowDials runs cmd and reports the redial results it produced.
func retryNowDials(cmd tea.Cmd) []redialResultMsg {
	var out []redialResultMsg
	for _, msg := range flattenCmd(cmd) {
		if r, ok := msg.(redialResultMsg); ok {
			out = append(out, r)
		}
	}
	return out
}

var retryKey = tea.KeyPressMsg{Code: 'r', Text: reconnectResumeKey}

func TestRetryNow_KeyDuringBackoffDialsAtOnce(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)

	updated, cmd := m.Update(retryKey)
	got := updated.(Model)

	dials := retryNowDials(cmd)
	if d.calls != 1 || len(dials) != 1 {
		t.Fatalf("dialer called %d times, %d results; want one dial now, not after the backoff",
			d.calls, len(dials))
	}
	if dials[0].gen != 2 {
		t.Errorf("result gen = %d, want 2: a bumped gen would discard this dial's own answer", dials[0].gen)
	}
	ls := got.linkOf(testDest)
	if !ls.dialing {
		t.Error("dialing not set; a second press would start a second dial")
	}
	if ls.attempt != 5 {
		t.Errorf("attempt = %d, want 5: the manual dial replaces the armed attempt, "+
			"it neither resets the ladder nor uses up a step", ls.attempt)
	}
}

// A failed press continues the ladder exactly where it was: the next automatic
// retry is the one that would have followed the armed attempt, not one doubling
// further out (review finding on PR 301).
func TestRetryNow_FailedPressDoesNotSkipALadderStep(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)

	updated, cmd := m.Update(retryKey)
	dials := retryNowDials(cmd)
	if len(dials) != 1 {
		t.Fatalf("got %d dials, want one", len(dials))
	}
	updated, _ = updated.(Model).Update(dials[0])
	got := updated.(Model)

	if a := got.linkOf(testDest).attempt; a != 6 {
		t.Errorf("attempt = %d after a failed press on armed attempt 5, want 6 — "+
			"what attempt 5 failing on its own would have armed", a)
	}
	if got.linkOf(testDest).dialing {
		t.Error("dialing survived the failed result")
	}
}

// The timer armed before the key press must not start a second dial when it
// fires. Bumping attempt is what retires it.
func TestRetryNow_ArmedTickIsRetired(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)

	updated, _ := m.Update(retryKey)
	got := updated.(Model)
	d.calls = 0

	_, cmd := got.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 5})
	if cmd != nil || d.calls != 0 {
		t.Errorf("the tick armed before the retry still dialled (cmd=%v, calls=%d)", cmd != nil, d.calls)
	}
}

// The manual dial keeps the armed attempt's number, so the tick armed for it
// is still current by number. A permanent failure parks the link at that same
// number, and the late tick must not dial a parked link.
func TestRetryNow_LateTickDoesNotDialAParkedLink(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)

	updated, cmd := m.Update(retryKey)
	dials := retryNowDials(cmd)
	if len(dials) != 1 {
		t.Fatalf("got %d dials, want one", len(dials))
	}
	res := dials[0]
	res.err = fmt.Errorf("publickey: %w", ErrLinkPermanent)
	updated, _ = updated.(Model).Update(res)
	got := updated.(Model)
	if !got.linkOf(testDest).parked {
		t.Fatal("fixture: a permanent failure did not park the link")
	}
	d.calls = 0

	_, cmd = got.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 5})
	if cmd != nil || d.calls != 0 {
		t.Errorf("the late tick dialled a parked link (cmd=%v, calls=%d)", cmd != nil, d.calls)
	}
}

// A second press while a dial is in flight starts nothing: that dial cannot be
// cancelled, and a second one is a second ssh authentication.
func TestRetryNow_KeyWhileDialingStartsNothing(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)
	m.linkFor(testDest).dialing = true

	updated, cmd := m.Update(retryKey)
	got := updated.(Model)

	if len(retryNowDials(cmd)) != 0 || d.calls != 0 {
		t.Fatalf("a dial started beside the one in flight (calls=%d)", d.calls)
	}
	if !strings.Contains(got.flashText, "Already connecting") {
		t.Errorf("flash = %q, want it to say a connection is already in progress", got.flashText)
	}
	if got.linkOf(testDest).attempt != 5 {
		t.Errorf("attempt = %d, want 5 unchanged", got.linkOf(testDest).attempt)
	}
}

// The tick arm sets dialing too, so a press during a ladder-started dial is
// refused the same way.
func TestRetryNow_TickDialSetsDialing(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)

	updated, _ := m.Update(redialTickMsg{gen: 2, dest: testDest, attempt: 5})
	got := updated.(Model)
	if !got.linkOf(testDest).dialing {
		t.Fatal("the tick started a dial without marking it in flight")
	}

	updated, _ = got.Update(redialResultMsg{gen: 2, dest: testDest, err: errors.New("refused")})
	if updated.(Model).linkOf(testDest).dialing {
		t.Error("dialing survived the result of the dial it described")
	}
}

// A parked link used to resume by re-arming the timer at the plateau. It must
// dial at once, and a failure must continue the ladder, not restart it.
func TestRetryNow_ParkedLinkDialsAtOnce(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)
	ls := m.linkFor(testDest)
	ls.parked = true
	ls.attempt = 3
	ls.nextAt = time.Now().Add(-time.Hour) // stale, as a parked link's is

	updated, cmd := m.Update(retryKey)
	got := updated.(Model)

	if got.linkOf(testDest).parked {
		t.Error("the key did not leave the parked state")
	}
	dials := retryNowDials(cmd)
	if len(dials) != 1 {
		t.Fatalf("got %d dials, want one now", len(dials))
	}

	updated, _ = got.Update(dials[0])
	got = updated.(Model)
	if a := got.linkOf(testDest).attempt; a != 4 {
		t.Errorf("attempt = %d after a failed retry from parked attempt 3, want 4", a)
	}
	if !got.linkOf(testDest).active {
		t.Error("a failed retry ended the ladder")
	}
}

// The key is read before every dialog, so without the ownership gate an "r"
// typed into the palette retried the link and never reached the query.
func TestRetryNow_KeyInPaletteTypesInstead(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)
	opened, _ := m.openCommandPalette()
	m2 := opened.(Model)
	if m2.dialog != dialogCommandPalette {
		t.Fatal("fixture: the palette did not open")
	}

	// The commands are not run: a non-empty query starts a content search,
	// which this fixture has no daemon to answer. The link state is what
	// retryNow writes before it returns its dial.
	updated, _ := m2.Update(retryKey)
	got := updated.(Model)

	if ls := got.linkOf(testDest); ls.dialing || ls.attempt != 5 {
		t.Errorf("an r typed into the palette retried the link (dialing=%v attempt=%d)", ls.dialing, ls.attempt)
	}
	if got.palette.query != "r" {
		t.Errorf("palette query = %q, want %q", got.palette.query, "r")
	}
}

// The waiting banner offers the key, but only where it can act.
func TestRetryNow_WaitingBannerOffersTheKey(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)

	out := stripANSI(m.renderReconnectBanner(120))
	if !strings.Contains(out, bannerRetryNowHint) {
		t.Errorf("waiting banner does not offer %q:\n%s", bannerRetryNowHint, out)
	}
	for i, c := range m.bannerCandidates() {
		if !strings.Contains(c, "ctrl+q") {
			t.Errorf("rung %d (%q) has no exit hint", i, c)
		}
	}

	m.redialFns = nil
	out = stripANSI(m.renderReconnectBanner(120))
	if strings.Contains(out, bannerRetryNowHint) {
		t.Errorf("banner offers the key with no dialer behind it:\n%s", out)
	}
}

// The offline pane area offers the key while the ladder waits — and only then:
// not while a dial runs (the key would only flash "Already connecting"), not
// with no dialer (the key does nothing), and not when the row does not fit
// (PlaceVertical does not clip, so an extra row pushes the status bar off).
func TestRetryNow_OfflineAreaOffersTheKeyOnlyWhenItCanAct(t *testing.T) {
	const hint = "to retry now"
	newModel := func(dialer bool, dialing bool) (Model, *ProjectModel) {
		p := &ProjectModel{ID: "proj-1", Name: "api", Dest: testDest,
			Offline: &OfflineState{Kind: OfflineRetrying}}
		m := Model{projects: []*ProjectModel{p}}
		if dialer {
			m.SetRedialFunc(testDest, func(Client) (Client, error) { return nil, errors.New("refused") })
		}
		ls := m.linkFor(testDest)
		ls.active, ls.dialing = true, dialing
		return m, p
	}

	m, p := newModel(true, false)
	if out := m.offlineTabAreaMsg(p, 100, 30); !strings.Contains(out, hint) {
		t.Errorf("a waiting ladder with a dialer does not offer the key:\n%s", out)
	}
	m, p = newModel(true, true)
	if out := m.offlineTabAreaMsg(p, 100, 30); strings.Contains(out, hint) {
		t.Errorf("the key is offered while a dial is already running:\n%s", out)
	}
	m, p = newModel(false, false)
	if out := m.offlineTabAreaMsg(p, 100, 30); strings.Contains(out, hint) {
		t.Errorf("the key is offered with no dialer behind it:\n%s", out)
	}

	// Name, blank, "Reconnecting…" take three rows; the hint needs a fourth.
	m, p = newModel(true, false)
	for _, h := range []int{3, 4, 5} {
		out := m.offlineTabAreaMsg(p, 100, h)
		if rows := strings.Count(out, "\n") + 1; rows > h {
			t.Errorf("h=%d produced %d rows — PlaceVertical will not clip them:\n%q", h, rows, out)
		}
		if want := h >= 4; strings.Contains(out, hint) != want {
			t.Errorf("h=%d: hint shown = %v, want %v:\n%q", h, !want, want, out)
		}
	}
}

// While a dial is in flight the banner says so, even though nextAt is the
// moment of the dial rather than a stale past value.
func TestRetryNow_DialingBannerSaysConnecting(t *testing.T) {
	d := &recordingDialer{err: errors.New("refused")}
	m := retryNowModel(t, d)
	ls := m.linkFor(testDest)
	ls.dialing = true
	ls.nextAt = time.Now().Add(time.Minute)

	out := stripANSI(m.renderReconnectBanner(120))
	if !strings.Contains(out, "Connecting") || strings.Contains(out, "retry in") {
		t.Errorf("in-flight dial not shown as connecting:\n%s", out)
	}
}
