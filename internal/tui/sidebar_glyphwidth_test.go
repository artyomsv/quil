package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
)

// The sidebar's state glyphs must each measure exactly one cell, and must not
// be emoji-capable codepoints.
//
// The width half is what every row builder's arithmetic assumes. The
// emoji-capable half is not expressible as a width assertion at all, which is
// why it is pinned as an explicit codepoint list: a terminal that font-falls
// back to a colour emoji face draws about two cells and advances one, so the
// glyph overpaints whatever follows it while every measurement here stays
// happy. That is how the project badge rendered its blocked count underneath
// its own icon (U+26A0 WARNING SIGN, replaced by U+25B2).
func TestSidebarGlyphs_OneCellAndNotEmojiCapable(t *testing.T) {
	t.Parallel()
	// Codepoints with Emoji=Yes that a font may render as a colour emoji.
	// Not exhaustive — it names the ones a state vocabulary would plausibly
	// reach for, so a future edit that reintroduces one fails here.
	emojiCapable := map[rune]string{
		0x26A0:  "U+26A0 WARNING SIGN",
		0x26A1:  "U+26A1 HIGH VOLTAGE",
		0x2757:  "U+2757 EXCLAMATION MARK",
		0x2753:  "U+2753 QUESTION MARK",
		0x2B55:  "U+2B55 HEAVY LARGE CIRCLE",
		0x274C:  "U+274C CROSS MARK",
		0x2705:  "U+2705 WHITE HEAVY CHECK MARK",
		0x23F3:  "U+23F3 HOURGLASS",
		0x1F534: "U+1F534 RED CIRCLE",
	}
	glyphs := map[string]string{
		"glyphBlocked":  glyphBlocked,
		"glyphDone":     glyphDone,
		"glyphIdle":     glyphIdle,
		"glyphPinned":   glyphPinned,
		"glyphDeletion": glyphDeletion,
		// Not a state glyph, but it sits in the same const block and is
		// budgeted the same way: the scroll markers pad to an exact column
		// count around it, and paneRow already spends it on the subagent
		// count, so a font drawing it wide would overpaint there too.
		"glyphMore": glyphMore,
		// The group-header markers sit at the start of a header row and are
		// budgeted as one cell each, exactly like the state glyphs.
		"glyphGroupOpen":   glyphGroupOpen,
		"glyphGroupClosed": glyphGroupClosed,
		// The drop-target arrow leads a header or the PROJECTS heading and is
		// budgeted as one cell.
		"glyphDropTarget": glyphDropTarget,
		// The sandbox marks ride the pane row as a reserved suffix and the
		// pane border as a fixed segment, each budgeted as one cell.
		"glyphSandboxDocker": glyphSandboxDocker,
		"glyphSandboxSbx":    glyphSandboxSbx,
		// The paused link marker rides the project row's badge run and is
		// budgeted as one cell; U+2016 is East-Asian-ambiguous.
		"glyphLinkPaused": glyphLinkPaused,
	}
	// The WORKING state animates (workingGlyph), so it is a SET of glyphs where
	// the others are one — and the row arithmetic budgets whichever frame is
	// current as a single cell. Every frame is swept rather than the one a
	// constant would have pinned: a sequence is exactly the place a wide or
	// emoji-capable codepoint slips in unnoticed, since it only paints for a
	// tenth of each second.
	for i, frame := range spinnerFrames {
		glyphs[fmt.Sprintf("spinnerFrames[%d]", i)] = frame
	}
	for name, g := range glyphs {
		if got := lipgloss.Width(g); got != 1 {
			t.Errorf("%s (%q) measures %d cells, want exactly 1 — "+
				"every row builder budgets it as one", name, g, got)
		}
		if n := len([]rune(g)); n != 1 {
			t.Errorf("%s (%q) is %d runes, want 1 — a multi-rune glyph "+
				"(a variation-selector pair) can be split by truncateCells, "+
				"which changes its width", name, g, n)
		}
		for _, r := range g {
			if which, bad := emojiCapable[r]; bad {
				t.Errorf("%s uses %s, which a font may render as a wide colour "+
					"emoji while advancing one cell — it will overpaint the "+
					"text after it", name, which)
			}
		}
	}
}

// remoteTextSamples are strings a REMOTE daemon can put into a sidebar row.
// sanitizeRemoteText strips control characters and bidi overrides but
// deliberately preserves printable non-ASCII byte-identically, so every one of
// these reaches the row builders intact.
var remoteTextSamples = []string{
	"quil",
	"",
	"a-very-long-project-name-that-will-certainly-truncate",
	"构建服务",    // wide CJK
	"⚠️",      // the exact pair that made truncateCells overflow
	"a️b",     // a variation selector after a narrow ASCII rune
	"️",       // a bare variation selector
	"🔥️",      // emoji plus an explicit presentation request
	"feat/中文", // mixed-width branch name
	strings.Repeat("⚡", 30),
}

// Every sidebar row is padded to an exact cell count, because renderSidebar's
// closing .Width(w) WRAPS an over-wide line onto a new one rather than cutting
// it — which shifts every row below while sidebarRowAt still maps screen row y
// to rows[y], so the user clicks one project and selects its neighbour.
//
// The widths swept include ones far below the default: sidebarWidth() clamps a
// configured value against the terminal, so a narrow terminal genuinely
// produces them.
func TestSidebarRows_MeasureExactlyTheirWidth(t *testing.T) {
	t.Parallel()
	widths := []int{4, 8, 12, defaultSidebarWidth, 40}
	// FIVE axes now: the pin and the deletion mark are badge segments of their
	// own, and both stack ON TOP of the other three rather than competing with
	// them (a marked or pinned pane is usually also working or blocked), so the
	// all-five case is the widest badge the row can be asked to fit and is not
	// reachable by varying the first three.
	//
	// The two hand-set marks are mutually exclusive on one PANE but not on one
	// PROJECT — this row counts across every pane in a project, so one pinned
	// and one marked is ordinary, and it is what sizes projectRow's segment
	// slice at 7.
	counts := []paneStateCounts{
		{},
		{working: 1},
		{blocked: 1},
		{done: 1},
		{pinned: 1},
		{marked: 1},
		{pinned: 1, marked: 1},
		{working: 1, blocked: 2, done: 3},
		{working: 1, blocked: 2, done: 3, pinned: 4},
		{working: 1, blocked: 2, done: 3, pinned: 4, marked: 5},
		{working: 12, blocked: 345, done: 6, pinned: 7890, marked: 123},
	}

	for _, w := range widths {
		for _, name := range remoteTextSamples {
			for _, c := range counts {
				for _, link := range []string{"", glyphLinkParked, glyphLinkRetry, glyphLinkPaused} {
					// Both arms of `active`. It was worth little when it chose
					// only between two one-cell markers; it now also chooses the
					// STYLE that paints the head segment, and the row is built by
					// concatenating independently styled runs — so the two arms
					// are different renders, not the same render with a different
					// first character.
					for _, active := range []bool{true, false} {
						// One mid-sequence frame rather than a sweep of all ten:
						// the frame changes only WHICH working glyph is drawn,
						// and every frame measuring one cell is what the test
						// above pins — so sweeping here would multiply an
						// already four-deep loop to re-assert that.
						got := projectRow(name, c, 7 /*workFrame*/, link, active, w, nil, rowHighlightNone)
						if n := lipgloss.Width(got); n != w {
							t.Errorf("projectRow(%q, %+v, link=%q, active=%v, w=%d) "+
								"measures %d cells, want exactly %d",
								name, c, link, active, w, n, w)
						}
					}
				}
			}
			if n := lipgloss.Width(projectDestRow(name, w, rowHighlightNone)); n != w {
				t.Errorf("projectDestRow(%q, %d) measures %d cells, want %d", name, w, n, w)
			}
		}
	}
}

// paneRow's own sweep: its label and its suffix are independent remote-sourced
// strings, and the suffix is the one the label's floor truncates INTO — so the
// pair has to be swept together rather than one at a time.
func TestPaneRow_MeasuresExactlyItsWidth(t *testing.T) {
	t.Parallel()
	for _, w := range []int{4, 8, 12, defaultSidebarWidth, 40} {
		for _, label := range remoteTextSamples {
			for _, reason := range remoteTextSamples {
				// The "pinned+X" cases are the ones that grew teeth: the ◆ is a
				// segment of its own now, and its width is RESERVED out of the
				// budget BEFORE the label floor applies — so the pin
				// participates in the label/suffix arithmetic instead of being
				// appended to the end of a string that is then cut.
				// The "marked+X" cases exist for the same reason the "pinned+X"
				// ones do, and the "pinned+marked+X" pair for one more: it is
				// the only shape where BOTH suffix widths come out of the same
				// budget, so it is where the two reservations can compete. The
				// daemon keeps the pair off a single pane, but paneRow
				// deliberately does not depend on that, and this is what holds
				// the independence honest.
				for _, state := range []string{
					"blocked", "working", "unseen", "idle",
					"pinned", "pinned+blocked", "pinned+working", "pinned+unseen",
					"marked", "marked+blocked", "marked+working", "marked+unseen",
					"pinned+marked", "pinned+marked+blocked", "pinned+marked+working",
				} {
					pane := &PaneModel{Name: label, ID: "pane-b16e3850"}
					switch state {
					case "pinned+unseen":
						pane.pinnedAttention = true
						pane.unseen = true
					case "marked":
						pane.markedForDeletion = true
					case "marked+unseen":
						pane.markedForDeletion = true
						pane.unseen = true
					case "marked+blocked":
						pane.markedForDeletion = true
						pane.blockedSince = time.Now()
						pane.blockedReason = reason
					case "marked+working":
						pane.markedForDeletion = true
						pane.working = true
						pane.workFrame = 7
						pane.subagents = map[string]int{"impl": 3}
					case "pinned+marked":
						pane.pinnedAttention = true
						pane.markedForDeletion = true
					case "pinned+marked+blocked":
						pane.pinnedAttention = true
						pane.markedForDeletion = true
						pane.blockedSince = time.Now()
						pane.blockedReason = reason
					case "pinned+marked+working":
						pane.pinnedAttention = true
						pane.markedForDeletion = true
						pane.working = true
						pane.workFrame = 7
						pane.subagents = map[string]int{"impl": 3}
					case "blocked":
						pane.blockedSince = time.Now()
						pane.blockedReason = reason
					case "working":
						pane.working = true
						// Mid-sequence, so the sweep runs against an animated
						// frame rather than only spinnerFrames[0].
						pane.workFrame = 7
						pane.subagents = map[string]int{"impl": 3}
					case "unseen":
						pane.unseen = true
					case "pinned":
						pane.pinnedAttention = true
					case "pinned+blocked":
						pane.pinnedAttention = true
						pane.blockedSince = time.Now()
						pane.blockedReason = reason
					case "pinned+working":
						pane.pinnedAttention = true
						pane.working = true
						pane.workFrame = 7
						pane.subagents = map[string]int{"impl": 3}
					}
					for _, focused := range []bool{true, false} {
						got := paneRow(pane, focused, w)
						if n := lipgloss.Width(got); n != w {
							t.Errorf("paneRow(state=%s label=%q reason=%q focused=%v, w=%d) "+
								"measures %d cells, want exactly %d",
								state, label, reason, focused, w, n, w)
						}
					}
				}
			}
		}
	}
}

// sidebarTabHeading's own sweep. It does its own budget arithmetic over a
// remote-sourced tab name — three independent pieces (marker, ordinal, elided
// name) summed and handed to one closing cut — and it was the only row builder
// in this file without one.
//
// The indices sweep past 9 deliberately: the ordinal is "%d:", so it is two
// cells for a single-digit tab and three from the tenth on, and the extra cell
// comes out of the same budget the marker and the name are already sharing.
func TestSidebarTabHeading_MeasuresExactlyItsWidth(t *testing.T) {
	t.Parallel()
	// 1, 2, 3 are exactly where the ordinal stops fitting — the same
	// hand-edited-sidebar_width reachability argument as the wider values, and
	// where the second assertion below self-skips rather than failing.
	for _, w := range []int{1, 2, 3, 4, 8, 12, defaultSidebarWidth, 40} {
		for _, name := range remoteTextSamples {
			for _, idx := range []int{0, 8, 9, 11, 98, 998} {
				for _, active := range []bool{true, false} {
					for _, color := range []string{"", "205"} {
						got := sidebarTabHeading(name, idx, active, color, w)
						if n := lipgloss.Width(got); n != w {
							t.Errorf("sidebarTabHeading(%q, idx=%d, active=%v, color=%q, w=%d) "+
								"measures %d cells, want exactly %d",
								name, idx, active, color, w, n, w)
						}
						// The ordinal is the row's one actionable piece of
						// information — it is what maps the tab to Alt+1..9 —
						// so the name gives way to it, never the reverse.
						if ord := fmt.Sprintf("%d:", idx+1); lipgloss.Width(ord) <= w &&
							!strings.Contains(got, ord) {
							t.Errorf("sidebarTabHeading(%q, idx=%d, active=%v, color=%q, w=%d) = %q, "+
								"want it to keep the ordinal %q",
								name, idx, active, color, w, got, ord)
						}
					}
				}
			}
		}
	}
}

// A long run of printable ZERO-WIDTH codepoints never advances the width
// budget, so neither cutter can exit its loop early on one — it walks the whole
// string. The first fix for the variation-selector overflow re-measured a
// growing prefix (and a growing suffix) on every step, which turned that walk
// quadratic: on a render path, over text supplied by another machine, with
// sanitizeRemoteText deliberately preserving printable non-ASCII. Segmenting
// into grapheme clusters and measuring each once makes it linear.
//
// U+200B ZERO WIDTH SPACE is the input because it is printable — a control
// filter does not touch it — and measures zero. The visible tail is what makes
// the string exceed the budget, so the early return is not taken and the loop
// really runs.
//
// Asserted as completion inside a generous bound rather than as a timing
// measurement. The gap is orders of magnitude — microseconds against minutes —
// so a coarse deadline is not flaky, and a regression fails here rather than
// hanging until the whole test binary times out.
func TestCellCutters_SurviveAZeroWidthFlood(t *testing.T) {
	t.Parallel()
	const w = 5
	flood := strings.Repeat("​", 50000) + "visible text"

	// elideMiddle is included rather than assumed. It delegates its head and
	// tail to the other two, so today it inherits their cost by composition —
	// but that is an inference about the current body, not a property anyone
	// enforces, and an edit that measures something over s before delegating
	// would reintroduce the blowup here alone.
	type result struct{ trunc, last, elide string }
	done := make(chan result, 1)
	go func() {
		done <- result{
			trunc: truncateCells(flood, w),
			last:  lastCellsToWidth(flood, w),
			elide: elideMiddle(flood, w),
		}
	}()

	select {
	case got := <-done:
		if n := lipgloss.Width(got.trunc); n > w {
			t.Errorf("truncateCells returned %d cells, over the %d budget", n, w)
		}
		if n := lipgloss.Width(got.last); n > w {
			t.Errorf("lastCellsToWidth returned %d cells, over the %d budget", n, w)
		}
		if n := lipgloss.Width(got.elide); n > w {
			t.Errorf("elideMiddle returned %d cells, over the %d budget", n, w)
		}
		// The tail is what is visible, so the backward cut must reach it
		// rather than stopping in the zero-width run.
		if !strings.Contains(got.last, "text") {
			t.Errorf("lastCellsToWidth = %q, want it to reach the visible tail", got.last)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cell cutters did not finish on a zero-width flood in 15s — " +
			"the per-step re-measurement is back and the cost is quadratic in len(s)")
	}
}

// truncateCells and lastCellsToWidth are the two ends of the same cut, and
// both summed runes INDEPENDENTLY. A variation selector measures 0 alone while
// making the pair it follows measure 2, so both returned strings WIDER than
// the budget they were handed — truncateCells("x⚠️", 2) was three cells.
//
// Asserted as an inequality over a sweep rather than as exact outputs: the
// contract is "never exceeds", and pinning exact strings for every sequence
// would freeze decisions (which half of a pair survives) that are not part of
// it. TestTruncateCellsDropsStraddlingWideGlyphs keeps the exact-output cases.
func TestCellCutters_NeverExceedTheirBudget(t *testing.T) {
	t.Parallel()
	for _, in := range remoteTextSamples {
		for w := 0; w <= 12; w++ {
			if got := truncateCells(in, w); lipgloss.Width(got) > w {
				t.Errorf("truncateCells(%q, %d) = %q, which is %d cells — over budget",
					in, w, got, lipgloss.Width(got))
			}
			if got := lastCellsToWidth(in, w); lipgloss.Width(got) > w {
				t.Errorf("lastCellsToWidth(%q, %d) = %q, which is %d cells — over budget",
					in, w, got, lipgloss.Width(got))
			}
			// elideMiddle composes both, so it is the one that would surface a
			// regression in either half as an overlapping, doubled-width row.
			if got := elideMiddle(in, w); lipgloss.Width(got) > w {
				t.Errorf("elideMiddle(%q, %d) = %q, which is %d cells — over budget",
					in, w, got, lipgloss.Width(got))
			}
		}
	}
}
