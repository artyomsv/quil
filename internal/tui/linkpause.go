package tui

import (
	"errors"
	"log"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/config"
)

// Pausing one remote host's reconnects (artyomsv/quil#299).
//
// Every automatic redial is a full ssh authentication. With an agent that
// confirms each use (`ssh-add -c`) that is a prompt on the desktop every time
// the ladder fires, for a host the user may know is switched off. A pause
// stops the automatic attempts for that host alone; the user's own "r" or the
// menu's Resume dials it again.
//
// Client-side only: the daemon is not told, and the link table is untouched
// by the pause itself. What a pause changes is which of the ladder's own arms
// act — the tick arm drops a tick, a failed result arms no new one,
// beginReconnect records the drop without scheduling, and wakeOfflineDests
// skips the host at launch.

// errReconnectResumed is the cause recorded when resuming a destination whose
// ladder never started (paused at launch): handleLinkLost needs one, and the
// banner renders it until the dial answers.
var errReconnectResumed = errors.New("reconnect resumed")

// destPaused reports whether dest's automatic reconnects are paused: by its
// own per-host pause, or by the session-wide one (remote.pause_all), which
// covers every destination canPauseDest admits and never the local daemon.
//
// Every reader of "may the ladder act" goes through this function. Readers of
// "did the user pause THIS host" — what is saved, what a success clears, what
// the menu's per-host toggle says — use hostPaused instead, because the
// session-wide flag is neither saved nor cleared by anything one host does.
func (m Model) destPaused(dest string) bool {
	return m.hostPaused(dest) || (m.allPaused && m.canPauseDest(dest))
}

// hostPaused reports whether dest itself was paused (the per-host pause),
// whatever the session-wide flag says.
func (m Model) hostPaused(dest string) bool {
	return m.pausedDests[dest]
}

// canPauseDest reports whether dest is one whose reconnects can be paused:
// a remote destination with a dialer. The local daemon never — its ladder is
// the socket redial that parks by itself, and no ssh prompt rides on it.
func (m Model) canPauseDest(dest string) bool {
	return dest != "" && m.canReconnect(dest)
}

// pauseDest stops automatic reconnects for dest and records it in the config.
//
// No gen bump: the armed tick is retired by the tick arm reading the pause,
// and a dial already in flight is let finish (its result arm decides — see
// the redialResultMsg arm in Update).
//
// Tests hostPaused, not destPaused: under the session-wide pause a per-host
// pause is still a separate choice — it outlives turning the global one off,
// and it is the one that is saved.
func (m *Model) pauseDest(dest string) {
	if !m.canPauseDest(dest) || m.hostPaused(dest) {
		return
	}
	m.SetDestPaused(dest, true)
	log.Printf("remote: reconnecting to %s paused by the user", m.linkHost(dest))
	// Saved only for a host that is DOWN. A pause on a healthy host means "if
	// it drops, don't retry": nothing clears it while the link stays up, so a
	// saved flag would skip a host that never went down at the next launch.
	// beginReconnect saves it when the link does drop.
	if m.destDown(dest) {
		m.persistDestPaused(dest, true)
	}
	m.setFlash("Reconnecting to " + sanitizeRemoteText(m.linkHost(dest)) + " paused")
}

// destDown reports whether dest's link is down: a ladder (active or parked)
// or an offline stand-in row. The same test linkGlyph uses for the ‖ marker.
func (m Model) destDown(dest string) bool {
	ls := m.linkOf(dest)
	if ls.active || ls.parked {
		return true
	}
	p := m.projectForDest(dest)
	return p != nil && p.Offline != nil
}

// clearDestPause drops dest's PER-HOST pause from memory and from the config.
// A no-op for a destination that is not itself paused, so every caller can
// call it unconditionally. It never touches the session-wide pause: a success,
// a connect or an r on one host says nothing about the others.
func (m *Model) clearDestPause(dest string) {
	if !m.hostPaused(dest) {
		return
	}
	// The session-wide pause goes on covering this host, so its pause has not
	// ended: keep when it began, or the session-wide resume measures only its
	// own part of one continuous pause.
	if m.allPaused {
		if since := m.pausedAt[dest]; !since.IsZero() && since.Before(m.allPausedAt) {
			if m.coveredSince == nil {
				m.coveredSince = map[string]time.Time{}
			}
			m.coveredSince[dest] = since
		}
	}
	m.SetDestPaused(dest, false)
	m.persistDestPaused(dest, false)
}

// earlierPause is the earlier of two pause starts; a zero one is absent.
func earlierPause(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	}
	return b
}

// resumeDest clears the pause and dials dest at once; a failure afterwards
// continues the ordinary ladder.
//
// A destination paused at LAUNCH has no ladder at all — its offline row was
// seeded and never woken — so handleLinkLost runs first to give retryNow the
// active link it acts on. The offline row's bookkeeping mirrors
// retryOfflineDest: the user pressing resume is new information.
//
// Under the session-wide pause this clears only the host's own pause: the
// dial still runs (the user asked for it), but a failure arms no ladder,
// because destPaused is still true — the same as r on a globally paused host.
func (m Model) resumeDest(dest string) (tea.Model, tea.Cmd) {
	// Read before clearDestPause forgets it.
	since := m.pausedAt[dest]
	m.clearDestPause(dest)
	if !m.canReconnect(dest) {
		return m, nil
	}
	if !m.linkOf(dest).active && !m.startStandInLadder(dest) {
		// Paused in advance on a link that never dropped: it is up, so
		// resuming only re-arms the ladder for the next drop.
		m.setFlash("Reconnecting to " + sanitizeRemoteText(m.linkHost(dest)) + " resumed")
		return m, nil
	}
	m.resetAfterLongPause(dest, since)
	return m.retryNow(dest)
}

// longPauseReset is how long a pause must have lasted for its resume to
// restart the ladder from the first rung.
//
// Without it a host paused for an evening resumes at the plateau: its first
// dial (the resume itself) fails, and the next automatic one waits up to
// max_delay — for a host the user just said is back. A pause this long says
// the outage is over in the user's mind, which is what the fast rungs are for.
// Shorter pauses keep their place on the ladder, so pause/resume cannot be
// used to undo the rate decay that protects a fail2ban-guarded host.
const longPauseReset = 10 * time.Minute

// resetAfterLongPause zeroes dest's attempt count when the pause that began
// at since lasted at least longPauseReset. Called on the resume paths only:
// retryNow (r, Reconnect now) and resumeDest for a host's own pause, and the
// session-wide resume for every host it covered.
//
// Skipped while a dial is in flight: gen is bumped to retire the tick armed
// before the pause (it would otherwise be current again once the new ladder
// reaches its attempt number), and bumping it under a live dial would discard
// that dial's result and leave dialing set for good. A zero since — a pause
// with no recorded start, or none at all — never resets. Resetting also
// restores a max_attempts allowance, since the count IS the attempt number.
func (m *Model) resetAfterLongPause(dest string, since time.Time) {
	if since.IsZero() || m.clock().Sub(since) < longPauseReset {
		return
	}
	ls := m.links[dest]
	if ls == nil || !ls.active || ls.dialing || ls.attempt == 0 {
		return
	}
	log.Printf("remote: %s was paused for %v; restarting its reconnect ladder from the first attempt (was attempt %d)",
		m.linkHost(dest), m.clock().Sub(since).Round(time.Second), ls.attempt)
	ls.attempt = 0
	ls.gen++
}

// startStandInLadder gives an offline stand-in row with no ladder the active
// link retryNow acts on, reporting false when dest has no stand-in row (its
// link is up). Shared by resumeDest and the bulk resume in linkbulk.go.
func (m *Model) startStandInLadder(dest string) bool {
	p := m.projectForDest(dest)
	if p == nil || p.Offline == nil {
		return false
	}
	p.Offline.Kind = offlineRetrying
	p.Offline.Detail = "retrying…"
	delete(m.installedDests, dest)
	log.Printf("remote: user resumed reconnecting to %s", m.linkHost(dest))
	m.handleLinkLost(dest, errReconnectResumed)
	return true
}

// persistDestPaused writes the pause to the host's [[destinations]] entry.
//
// Through config.Mutate, never a Save of m.cfg: m.cfg is the launch-time copy
// and a whole-file save would revert whatever another writer stored since
// (persistDestination states the same rule). m.cfg's own entry is updated too,
// because the exit save writes Destinations as one leaf whenever it differs
// from launch — a stale flag here would overwrite the one written below.
//
// A destination that is not a [[destinations]] entry (the --remote host) is
// paused for this session only: nothing to write, and no error.
func (m *Model) persistDestPaused(dest string, paused bool) {
	// The host this client was started against (`--remote`/`--connect`) is
	// session-only even when it is ALSO a [[destinations]] entry, which is
	// common: m.cfg is the whole file, and only the launch dial skips the
	// primary. Writing it would skip that host at the next plain launch.
	if dest == m.homeDest {
		return
	}
	found := false
	for i := range m.cfg.Destinations {
		if m.cfg.Destinations[i].Dest == dest {
			m.cfg.Destinations[i].Paused = paused
			found = true
		}
	}
	if !found {
		return
	}
	if err := config.Mutate(config.ConfigPath(), func(c *config.Config) {
		for i := range c.Destinations {
			if c.Destinations[i].Dest == dest {
				c.Destinations[i].Paused = paused
			}
		}
	}); err != nil {
		// The in-memory state stands: the pause works for this session, it is
		// only not remembered.
		log.Printf("pause %s: could not record it in config: %v", dest, err)
		if m.retryAtExit(err) {
			return
		}
		m.setErrorFlash("Could not save the reconnect pause for " + sanitizeRemoteText(m.linkHost(dest)))
	}
}
