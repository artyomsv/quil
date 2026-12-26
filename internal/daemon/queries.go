package daemon

import (
	"bytes"
	"io"
	"log"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"

	"github.com/artyomsv/quil/internal/logger"
)

// The daemon answers two terminal queries a pane's program can send: "where
// is the cursor?" (DSR 6, `CSI 6n`, answered with a cursor position report)
// and "are you working?" (DSR 5, `CSI 5n`, answered `CSI 0n`).
//
// Unanswered, a program that needs the answer waits out its own timeout and
// fails. atuin's inline search is the visible case: in a pane taller than its
// inline_height it fails with "The cursor position could not be read within a
// normal duration", and every crossterm or prompt_toolkit program that places
// itself relative to the cursor behaves the same way.
//
// No client answers, on purpose, and this keeps it that way: the TUI drains
// its emulators' replies (drainVTResponses) and the browser swallows them
// (web/src/lib/queries.ts), because each client is one of several views of a
// pane and also parses replayed history, so a reply from one would be input
// the program never asked that view for. The daemon is the one place that
// sees a pane's live output exactly once, in order, and never replays history
// into it, so it answers each query once.
//
// The cursor is followed by a private emulator per pane, created when the
// child first asks one of these queries and primed from OutputBuf, which holds
// this child's own stream (flushOutput resets it on the child's
// first byte). A pane that never asks costs nothing. Only the child's own
// output is answered: text the daemon writes into a pane (a plugin notice, the
// sandbox sign-in) moves the tracked cursor like any other output, but a query
// inside it is not answered, so nothing the daemon shows can type into the
// pane. The answers are built here from the cursor position alone; the
// emulator's own replies never reach the pane (see newQueryTracker).
//
// Answered by quil itself, so the replies are fixed: DSR 5 is the VT100 reply
// `CSI 0n` (x/vt's own reply is the DEC private form `CSI ? 0n`, which answers
// `CSI ? 5n` instead), and DSR 6 is `CSI row;col R`, one-based.
const (
	queryCursorPosition = "\x1b[6n"
	queryStatus         = "\x1b[5n"
	answerStatusOK      = "\x1b[0n"
)

// queryTailLen is how much of a chunk's end is kept until a tracker exists:
// one byte short of a whole query, so a query split across two reads is seen
// whole in tail+chunk, and a whole one is never counted twice.
const queryTailLen = len(queryCursorPosition) - 1

// queryTracker follows one pane's cursor through its output and collects the
// answers to the queries it sees while answering is on.
type queryTracker struct {
	em         *vt.Emulator
	cols, rows int
	answering  bool
	answers    [][]byte
}

// newQueryTracker builds a tracker at the pane's size, or returns nil when the
// emulator cannot be made safe to write to.
//
// An x/vt emulator writes its own replies to queries into an io.Pipe, and a
// pipe write blocks until something reads it; renderScreenshot and the TUI run
// a goroutine to drain it. This tracker closes the pipe's WRITER instead,
// before the first write: every reply the emulator then tries fails at once
// (x/vt ignores the error) rather than blocking, so no reader and no goroutine
// are needed, and a dropped tracker is simply collected. The emulator's own
// `closed` flag is untouched, so Write keeps working. Should a library change
// hand back something other than an *io.PipeWriter, nothing is tracked rather
// than risk a write that blocks the pane's output for good.
func newQueryTracker(cols, rows int) *queryTracker {
	if cols < 1 || rows < 1 {
		cols, rows = 80, 24 // the size a pane spawns at before its first resize
	}
	em := vt.NewEmulator(cols, rows)
	pw, ok := em.InputPipe().(*io.PipeWriter)
	if !ok {
		log.Printf("terminal queries: emulator input pipe is %T, not *io.PipeWriter: not answering queries", em.InputPipe())
		return nil
	}
	_ = pw.CloseWithError(io.EOF) // CloseWithError on an io.PipeWriter always returns nil
	em.SetScrollbackSize(0)       // only the cursor matters
	t := &queryTracker{em: em, cols: cols, rows: rows}
	// Registered last, so it runs ahead of x/vt's own DSR handler.
	em.RegisterCsiHandler('n', t.handleDSR)
	return t
}

// handleDSR answers DSR 5 and 6 while answering is on and swallows them
// otherwise, so the emulator's own handler never runs for either.
func (t *queryTracker) handleDSR(params ansi.Params) bool {
	n, _, ok := params.Param(0, 1)
	if !ok {
		return false
	}
	switch n {
	case 5:
		if t.answering {
			t.answers = append(t.answers, []byte(answerStatusOK))
		}
	case 6:
		if t.answering {
			pos := t.em.CursorPosition()
			t.answers = append(t.answers, []byte(ansi.CursorPositionReport(pos.Y+1, pos.X+1)))
		}
	default:
		return false
	}
	return true
}

// feed writes output through the tracker, at the pane's current size, and
// returns the answers to the queries in it when answer is true.
func (t *queryTracker) feed(data []byte, cols, rows int, answer bool) [][]byte {
	t.resize(cols, rows)
	t.answering, t.answers = answer, nil
	_, _ = t.em.Write(data) // an in-memory grid; it cannot fail short of a closed emulator
	answers := t.answers
	t.answering, t.answers = false, nil
	return answers
}

// resize gives the tracker's screen a new size. A shrink clamps the cursor
// into it, as it does on every client, and growing back does not undo that.
func (t *queryTracker) resize(cols, rows int) {
	if cols > 0 && rows > 0 && (cols != t.cols || rows != t.rows) {
		t.em.Resize(cols, rows)
		t.cols, t.rows = cols, rows
	}
}

// resizeQueryTrackerLocked applies a size the pane was just given to its
// tracker, when it has one. applyResizes calls it for every size it records,
// so a shrink and a grow with no output between them both reach the tracker:
// feed alone sees only the size at the next chunk, and would answer from a
// cursor no client clamped. Not called for resizeKick's PTY-only nudge, which
// no client is told about.
//
// The caller holds queryMu, taken before it recorded the size, so the tracker
// takes sizes in the order they were recorded.
func (p *Pane) resizeQueryTrackerLocked(cols, rows int) {
	if p.queryTracker != nil {
		p.queryTracker.resize(cols, rows)
	}
}

// containsQuery reports whether a query this file answers appears in
// tail+data.
func containsQuery(tail, data []byte) bool {
	s := data
	if len(tail) > 0 {
		s = append(append(make([]byte, 0, len(tail)+len(data)), tail...), data...)
	}
	return bytes.Contains(s, []byte(queryCursorPosition)) || bytes.Contains(s, []byte(queryStatus))
}

// lastBytes returns a copy of the last n bytes of tail+data.
func lastBytes(tail, data []byte, n int) []byte {
	if len(data) >= n {
		return append([]byte(nil), data[len(data)-n:]...)
	}
	s := append(append(make([]byte, 0, len(tail)+len(data)), tail...), data...)
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return s
}

// answerQueries follows a flushed chunk through the pane's tracker and queues
// the answers to the queries in it. fromChild says the bytes came from the
// pane's own program (streamPTYOutput); only those are answered.
//
// Called after the chunk is in OutputBuf and outside every other pane lock:
// queryMu is taken before PluginMu (paneSize, queryPrimer) and never under it.
// The answers go through EnqueueInputForRun, the pane's one PTY writer, which
// never blocks; a full queue drops the answer, and the program then times out
// as it did before this existed.
func (d *Daemon) answerQueries(pane *Pane, data []byte, generation uint64, fromChild bool) {
	pane.queryMu.Lock()
	if generation != 0 && generation != pane.queryGen {
		// A newer run, which the clients start on a reset screen: the old
		// tracker followed a screen that is gone.
		pane.queryTracker, pane.queryTail = nil, nil
		pane.queryGen, pane.queryGenBytes = generation, 0
	}
	before := pane.queryGenBytes
	pane.queryGenBytes += len(data)
	t := pane.queryTracker
	if t == nil {
		if !fromChild || !containsQuery(pane.queryTail, data) {
			if fromChild {
				pane.queryTail = lastBytes(pane.queryTail, data, queryTailLen)
			}
			pane.queryMu.Unlock()
			return
		}
		cols, rows := paneSize(pane)
		if t = newQueryTracker(cols, rows); t == nil {
			pane.queryMu.Unlock()
			return
		}
		// Primed with this run's output before this chunk, not answering: a
		// query in there was the child's earlier, already-timed-out question,
		// and answering it now would type into whatever runs there today.
		t.feed(queryPrimer(pane, len(data), before), cols, rows, false)
		pane.queryTracker, pane.queryTail = t, nil
	}
	cols, rows := paneSize(pane)
	answers := t.feed(data, cols, rows, fromChild)
	pane.queryMu.Unlock()

	// The answer belongs to the child that asked, never to its replacement. A
	// restart can land after this chunk's flush, or while the answer waits
	// behind input the child has not read yet, so the writer is what checks:
	// it drops an answer whose run has been replaced when it gets to it.
	for _, a := range answers {
		if !pane.EnqueueInputForRun(a, generation) {
			logger.Debug("pane %s: terminal query answer dropped: input queue full", pane.ID)
		}
	}
}

// queryPrimer returns the current run's output before the chunk being
// answered: the runLen bytes that precede the last chunkLen bytes of
// OutputBuf, which holds the chunk at its end. Only this run's bytes, because
// a restart in place leaves the previous run's output in OutputBuf while the
// clients start the new run on a reset screen. A ring that has wrapped gives
// what it still holds, which leaves the cursor as right as a screenshot of
// the same bytes would be.
func queryPrimer(pane *Pane, chunkLen, runLen int) []byte {
	pane.PluginMu.Lock()
	buf := pane.OutputBuf
	pane.PluginMu.Unlock()
	if buf == nil || runLen <= 0 {
		return nil
	}
	all := buf.Bytes() // a copy
	end := len(all) - chunkLen
	if end <= 0 {
		return nil
	}
	return all[max(end-runLen, 0):end]
}
