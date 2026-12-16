package tui

import (
	"fmt"
	"log"
	"sort"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Bulk reconnect controls for every remote host at once (artyomsv/quil#299):
// remote.pause_all toggles a session-wide pause, remote.reconnect_all dials
// every down host now. Both act only on destinations with a dialer
// (canPauseDest), never the local daemon.
//
// The session-wide pause is Model.allPaused, read through destPaused like the
// per-host pause, so the ladder's own arms (tick, result, beginReconnect,
// wakeOfflineDests) need nothing new. It is never written to the config: a
// host's [[destinations]] paused flag records only that host's own pause.

// remotesPausedBadge is the status-bar tag shown while the session-wide pause
// is on.
const remotesPausedBadge = "[remotes paused]"

// remoteDests lists every remote destination with a dialer, sorted so a bulk
// dial (and its log lines) runs in a stable order.
func (m Model) remoteDests() []string {
	out := make([]string, 0, len(m.redialFns))
	for dest := range m.redialFns {
		if m.canPauseDest(dest) {
			out = append(out, dest)
		}
	}
	sort.Strings(out)
	return out
}

// dialDownRemotes dials every remote destination that is down, at once and in
// parallel (one retryNow-style dial each, batched by the caller). Skipped:
// a host paused by its own per-host pause (the user paused THAT host), a host
// whose dial is already in flight (retryNow is single-flight), and a stand-in
// row that is not a ladder at all (needs an install or an upgrade — a dial
// re-fails there until the far side changes; r on that row is the way).
//
// down counts every remote host that is down, dialled or not, so the caller
// can tell "nothing is down" from "everything down was skipped".
func (m Model) dialDownRemotes() (Model, []tea.Cmd, int) {
	var cmds []tea.Cmd
	down := 0
	for _, dest := range m.remoteDests() {
		if !m.destDown(dest) {
			continue
		}
		down++
		if m.hostPaused(dest) {
			continue
		}
		ls := m.linkOf(dest)
		if ls.dialing {
			continue
		}
		if !ls.active {
			// A stand-in row with no ladder: give retryNow one to act on,
			// as resumeDest does. Only a laddered kind — see above.
			p := m.projectForDest(dest)
			if p == nil || p.Offline == nil || !p.Offline.Kind.laddered() {
				continue
			}
			m.startStandInLadder(dest)
		}
		updated, cmd := m.retryNow(dest)
		m = updated.(Model)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return m, cmds, down
}

// reconnectAllRemotes is remote.reconnect_all: dial every down remote host
// now. It is an explicit act, so it dials under the session-wide pause too;
// the pause stays on, and a dial that fails therefore arms no automatic
// retry (destPaused is still true for it). A host paused by its own per-host
// pause is left alone — the user paused that one by name.
func (m Model) reconnectAllRemotes() (tea.Model, tea.Cmd) {
	m, cmds, down := m.dialDownRemotes()
	switch {
	case down == 0:
		m.setFlash("No remote host is down")
	case len(cmds) == 0:
		m.setFlash("No remote host to reconnect (paused or already connecting)")
	default:
		log.Printf("remote: user reconnecting %d remote hosts now", len(cmds))
		m.setFlash(reconnectingHostsFlash(len(cmds)))
	}
	return m, tea.Batch(cmds...)
}

// toggleRemotesPaused is remote.pause_all.
//
// ON affects only automatic attempts, exactly like a per-host pause: no gen
// bump, the armed tick is dropped by the tick arm, and a dial in flight is let
// finish (a success is adopted and does not end the session-wide pause).
//
// OFF resumes every remote host that is down and not paused by its own
// per-host pause: each is dialled at once, as a per-host Resume would, and a
// failure afterwards continues its ordinary ladder. Individually paused hosts
// stay paused.
func (m Model) toggleRemotesPaused() (tea.Model, tea.Cmd) {
	if !m.allPaused {
		m.allPaused = true
		m.allPausedAt = m.clock()
		log.Printf("remote: reconnecting to all remote hosts paused by the user")
		m.setFlash("Reconnecting to all remote hosts paused")
		return m, nil
	}
	m.allPaused = false
	// A long session-wide pause restarts each covered ladder from the first
	// rung (resetAfterLongPause). An individually paused host stays paused,
	// and its own resume measures its own pause.
	// Overlapping pauses are ONE pause to the host: a host resumed on its own
	// while this pause went on is measured from its own earlier start
	// (coveredSince), and a host still paused on its own carries this pause's
	// start into its own if this one began first, so its later resume measures
	// the whole stretch.
	for _, dest := range m.remoteDests() {
		if m.hostPaused(dest) {
			// coveredSince too: resumed on its own and paused again while
			// this pause went on, the host's pause began at its FIRST start.
			m.pausedAt[dest] = earlierPause(earlierPause(m.pausedAt[dest], m.allPausedAt), m.coveredSince[dest])
			continue
		}
		m.resetAfterLongPause(dest, earlierPause(m.allPausedAt, m.coveredSince[dest]))
	}
	m.allPausedAt = time.Time{}
	m.coveredSince = nil
	log.Printf("remote: reconnecting to all remote hosts resumed by the user")
	m, cmds, _ := m.dialDownRemotes()
	flash := "Reconnecting to all remote hosts resumed"
	if len(cmds) > 0 {
		flash += " — " + reconnectingHostsFlash(len(cmds))
	}
	m.setFlash(flash)
	return m, tea.Batch(cmds...)
}

// remotesPausedPaletteLabel is the palette row for remote.pause_all, which
// says what Enter will do.
func remotesPausedPaletteLabel(allPaused bool) string {
	if allPaused {
		return "Resume reconnecting to all remote hosts"
	}
	return "Pause reconnecting to all remote hosts"
}

func reconnectingHostsFlash(n int) string {
	if n == 1 {
		return "Reconnecting 1 host"
	}
	return fmt.Sprintf("Reconnecting %d hosts", n)
}
