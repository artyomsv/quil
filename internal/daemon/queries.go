package daemon

import (
	"errors"
	"io"
	"log"
	"time"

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
// this child's own stream (flushOutput resets it on the child's first byte),
// at the sizes that output was written at (querySizes). A pane that never
// asks costs nothing, and the idle sweep drops a tracker the child has
// stopped asking through. Only the child's own output is answered: text the
// daemon writes into a pane (a plugin notice, the sandbox sign-in) moves the
// tracked cursor like any other output, but a query inside it is not
// answered, so nothing the daemon shows can type into the pane. The answers
// are built here from the cursor position alone; the emulator's own replies
// are drained and never reach the pane (see newQueryTracker).
//
// The tracker follows the sizes the PTY is given, in the order it is given
// them: the child reads its size from the PTY, and applyResizes records the
// size a PTY was actually given as the pane's. Under the pane's resizeMu,
// applyResizes gives the tracker a size before the PTY, so whatever the child
// writes in answer to the resize is read at the new size, and puts the old
// size back if the PTY refuses it.
//
// Answered by quil itself, so the replies are fixed: DSR 5 is the VT100 reply
// `CSI 0n` (x/vt's own reply is the DEC private form `CSI ? 0n`, which answers
// `CSI ? 5n` instead), and DSR 6 is `CSI row;col R`, one-based.
const answerStatusOK = "\x1b[0n"

// maxQueryParamLen bounds the parameter bytes of a query this file finds
// ("6", "06", "6;1"), so a query split across reads is found from a short
// tail and a run of digits is never scanned to its end.
const maxQueryParamLen = 13

// queryTailLen is how much of a chunk's end is kept until a tracker exists:
// one byte short of the longest query, so a query split across two reads is
// seen whole across the boundary.
const queryTailLen = 2 + maxQueryParamLen // ESC [ and the parameters, not the final n

// maxQueryTrackerCells bounds the screen a tracker follows. Sizes come from
// clients and reach 65535x65535 on Unix, and an emulator costs about 240
// bytes a cell on top of a fixed 4.5 MB, so a pane larger than this is not
// tracked and its queries go unanswered, as they did before this existed.
// 131072 cells is 640x204: a 4K screen at a 6-pixel font.
const maxQueryTrackerCells = 1 << 17

// queryTrackerIdle is how long a tracker outlives the child's last query. A
// tracker keeps about 4.7 MB however small the pane (x/vt allocates a 4 MB
// parser buffer up front, with no way to ask for less), and the child asks
// rarely: atuin once per search. sweepIdleQueryTrackers drops it from the
// idle tick; the next query builds a new one from OutputBuf and querySizes.
const queryTrackerIdle = time.Minute

// maxQuerySizes bounds a run's size log. A burst of resizes with no output
// between them takes one entry; past the cap the oldest go, and a tracker
// primed from before the first left starts at that one's size.
const maxQuerySizes = 64

// querySize is one size a run's output was written at, from byte at of the
// run on. minCols and minRows are the smallest it passed through at that
// same byte count: a shrink and a grow with no output between them leave one
// entry, and the shrink still clamps the cursor.
type querySize struct {
	at               int
	cols, rows       int
	minCols, minRows int
}

// queryTracker follows one pane's cursor through its output and collects the
// answers to the queries it sees while answering is on.
type queryTracker struct {
	em         *vt.Emulator
	pw         *io.PipeWriter // the emulator's reply pipe; closing it ends the drain
	drained    chan struct{}  // closed when the drain goroutine returns
	cols, rows int
	answering  bool
	answers    [][]byte
}

// trackableSize reports whether a tracker may follow a screen of this size.
func trackableSize(cols, rows int) bool {
	return cols > 0 && rows > 0 && int64(cols)*int64(rows) <= maxQueryTrackerCells
}

// newQueryTracker builds a tracker at a size, or returns nil when the size is
// too large to follow or the emulator's reply pipe is not one close can stop.
//
// An x/vt emulator writes its own replies to queries (DA1, DECRQM, OSC
// colours) into an io.Pipe, and a pipe write blocks until something reads it.
// Like renderScreenshot, the tracker drains that pipe on a goroutine of its
// own, and close stops the drain by closing the pipe's writer, never with
// em.Close, whose flag the drain's Read would race. Every place a tracker goes
// away calls close: a new run, the idle sweep, a size too large to follow, and
// the pane's teardown (stopQueries). Should a library change hand back
// something other than an *io.PipeWriter, nothing is tracked rather than run a
// drain nothing can stop.
func newQueryTracker(cols, rows int) *queryTracker {
	if !trackableSize(cols, rows) {
		return nil
	}
	em := vt.NewEmulator(cols, rows)
	pw, ok := em.InputPipe().(*io.PipeWriter)
	if !ok {
		log.Printf("terminal queries: emulator input pipe is %T, not *io.PipeWriter: not answering queries", em.InputPipe())
		return nil
	}
	em.SetScrollbackSize(0) // only the cursor matters
	t := &queryTracker{em: em, pw: pw, drained: make(chan struct{}), cols: cols, rows: rows}
	go t.drain()
	// Registered last, so it runs ahead of x/vt's own DSR handler.
	em.RegisterCsiHandler('n', t.handleDSR)
	return t
}

// drain reads and discards the emulator's own replies until close.
func (t *queryTracker) drain() {
	defer close(t.drained)
	buf := make([]byte, 256)
	for {
		if _, err := t.em.Read(buf); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				log.Printf("terminal queries: VT drain exited unexpectedly: %v", err)
			}
			return
		}
	}
}

// close ends the drain. The tracker is not written to afterwards.
func (t *queryTracker) close() {
	_ = t.pw.Close() // Close on an io.PipeWriter always returns nil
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

// feed writes output through the tracker at its current size, and returns the
// answers to the queries in it when answer is true.
func (t *queryTracker) feed(data []byte, answer bool) [][]byte {
	if len(data) == 0 {
		return nil
	}
	t.answering, t.answers = answer, nil
	_, _ = t.em.Write(data) // an in-memory grid; it cannot fail short of a closed emulator
	answers := t.answers
	t.answering, t.answers = false, nil
	return answers
}

// resize gives the tracker's screen a new size, and reports false, leaving the
// tracker as it was, when the size is too large to follow. A shrink clamps the
// cursor into it, as it does on every client, and growing back does not undo
// that.
func (t *queryTracker) resize(cols, rows int) bool {
	if !trackableSize(cols, rows) {
		return false
	}
	if cols != t.cols || rows != t.rows {
		t.em.Resize(cols, rows)
		t.cols, t.rows = cols, rows
	}
	return true
}

// apply follows one size log entry: through its smallest size, so a cursor
// that shrink clamped stays clamped, then to its last.
func (t *queryTracker) apply(s querySize) bool {
	return t.resize(s.minCols, s.minRows) && t.resize(s.cols, s.rows)
}

// queryEndsIn reports whether b holds a DSR 5 or DSR 6 query whose final byte
// is at index from or later. A query is matched as the tracker's handler reads
// it: ESC [, parameters of digits and semicolons, n, and a first parameter of
// 5 or 6 however many leading zeros it has.
func queryEndsIn(b []byte, from int) bool {
	for i := 0; i+2 < len(b); i++ {
		if b[i] != 0x1b || b[i+1] != '[' {
			continue
		}
		first, digits, inFirst := 0, 0, true
		for j := i + 2; j < len(b) && j-(i+2) <= maxQueryParamLen; j++ {
			c := b[j]
			if c >= '0' && c <= '9' {
				if inFirst {
					digits++
					if first < 100 {
						first = first*10 + int(c-'0')
					}
				}
				continue
			}
			if c == ';' {
				inFirst = false
				continue
			}
			if c == 'n' && j >= from && digits > 0 && (first == 5 || first == 6) {
				return true
			}
			break
		}
	}
	return false
}

// queryAsked reports whether the child asked a query in data, including one
// that began in tail, the end of its previous chunk. data is searched where it
// is; only the few bytes either side of the boundary are copied, to the stack.
func queryAsked(tail, data []byte) bool {
	if queryEndsIn(data, 0) {
		return true
	}
	if len(tail) == 0 {
		return false
	}
	var buf [2 * queryTailLen]byte
	window := append(buf[:0], tail[max(len(tail)-queryTailLen, 0):]...)
	from := len(window)
	window = append(window, data[:min(len(data), queryTailLen)]...)
	return queryEndsIn(window, from)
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

// paneQuerySize is the pane's recorded size, or the size a pane spawns at
// before its first resize when none is recorded. Takes PluginMu.
func paneQuerySize(pane *Pane) (cols, rows int) {
	cols, rows = paneSize(pane)
	if cols < 1 || rows < 1 {
		return 80, 24
	}
	return cols, rows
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
	if pane.queryStopped {
		// The pane is being torn down: a late chunk must not start a
		// tracker, and with it a drain, that nothing would stop.
		pane.queryMu.Unlock()
		return
	}
	if generation != 0 && generation != pane.queryGen {
		if generation < pane.queryGen {
			// A replaced run's chunk, late from its output goroutine after
			// flushOutput's generation check: its screen is gone, and
			// starting over for it would lose the current run's state.
			pane.queryMu.Unlock()
			return
		}
		pane.startQueryRunLocked(generation)
	}
	before := pane.queryGenBytes
	pane.queryGenBytes += len(data)
	t := pane.queryTracker
	if t == nil {
		if fromChild && queryAsked(pane.queryTail, data) {
			t = pane.newRunTrackerLocked(len(data), before)
		}
		if t == nil {
			if fromChild {
				pane.queryTail = lastBytes(pane.queryTail, data, queryTailLen)
			}
			pane.queryMu.Unlock()
			return
		}
	}
	answers := t.feed(data, fromChild)
	if len(answers) > 0 {
		pane.queryAskedAt = time.Now()
	}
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

// startQueryRunLocked begins a run's state. The clients start a new run on a
// reset screen, at the size the pane has now; any resize from here on is
// logged against the run's byte count. Caller holds queryMu.
func (p *Pane) startQueryRunLocked(gen uint64) {
	cols, rows := paneQuerySize(p)
	p.dropQueryTrackerLocked()
	p.queryTail = nil
	p.queryGen, p.queryGenBytes = gen, 0
	p.querySizes = []querySize{{cols: cols, rows: rows, minCols: cols, minRows: rows}}
}

// newRunTrackerLocked builds the run's tracker when the child first asks. It
// is primed with the run's output before this chunk, at the sizes that output
// was written at, and not answering: a query in there was the child's earlier,
// already-timed-out question, and answering it now would type into whatever
// runs there today. Returns nil, tracking nothing, when a size is too large to
// follow. Caller holds queryMu.
func (p *Pane) newRunTrackerLocked(chunkLen, before int) *queryTracker {
	primer := queryPrimer(p, chunkLen, before)
	// The ring can have lost the bytes just before this chunk, the first half
	// of a query split across reads among them; the tail still holds those.
	if len(primer) < len(p.queryTail) {
		primer = p.queryTail
	}
	start := before - len(primer) // where primer begins in the run

	sizes := p.querySizes
	if len(sizes) == 0 {
		cols, rows := paneQuerySize(p)
		sizes = []querySize{{cols: cols, rows: rows, minCols: cols, minRows: rows}}
	}
	// Output written while the pane was too large to follow cannot be
	// replayed: start at the first size after the last such one, or track
	// nothing when the pane is too large now.
	for k := len(sizes) - 1; k >= 0; k-- {
		if trackableSize(sizes[k].cols, sizes[k].rows) {
			continue
		}
		if k == len(sizes)-1 {
			return nil
		}
		sizes = sizes[k+1:]
		if skip := sizes[0].at - start; skip > 0 {
			primer = primer[min(skip, len(primer)):]
			start += skip
		}
		break
	}
	base := sizes[0]
	i := 0
	for i < len(sizes) && sizes[i].at <= start {
		base = sizes[i]
		i++
	}
	t := newQueryTracker(base.cols, base.rows)
	if t == nil {
		return nil
	}
	pos := 0
	for ; i < len(sizes); i++ {
		cut := min(max(sizes[i].at-start, pos), len(primer))
		t.feed(primer[pos:cut], false)
		pos = cut
		if !t.apply(sizes[i]) {
			t.close()
			return nil
		}
	}
	t.feed(primer[pos:], false)
	p.queryTracker, p.queryTail = t, nil
	return t
}

// noteQueryResizeLocked follows a size the PTY of run gen is about to be
// given, and returns the size it replaces: the run's size log takes it, and so
// does the tracker when there is one. The log is kept while a tracker exists
// too, because a tracker dropped and rebuilt replays output written before the
// drop. A size too large to follow drops the tracker.
//
// applyResizes calls it under the pane's resizeMu, before the PTY resize, and
// again with the returned size when the PTY refuses the new one. Not called
// for resizeKick's PTY-only nudge, which leaves the recorded size as it was. A
// run answerQueries has not seen yet is left alone: it starts at the size
// recorded by then. Caller holds queryMu.
func (p *Pane) noteQueryResizeLocked(gen uint64, cols, rows int) (prevCols, prevRows int) {
	if gen != p.queryGen {
		return cols, rows
	}
	if n := len(p.querySizes); n > 0 {
		prevCols, prevRows = p.querySizes[n-1].cols, p.querySizes[n-1].rows
	} else {
		prevCols, prevRows = paneQuerySize(p)
	}
	if n := len(p.querySizes); n > 0 && p.querySizes[n-1].at == p.queryGenBytes {
		last := &p.querySizes[n-1]
		last.cols, last.rows = cols, rows
		last.minCols, last.minRows = min(last.minCols, cols), min(last.minRows, rows)
	} else {
		if len(p.querySizes) >= maxQuerySizes {
			p.querySizes = append(p.querySizes[:0], p.querySizes[1:]...)
		}
		p.querySizes = append(p.querySizes, querySize{at: p.queryGenBytes, cols: cols, rows: rows, minCols: cols, minRows: rows})
	}
	if t := p.queryTracker; t != nil && !t.resize(cols, rows) {
		p.dropQueryTrackerLocked()
	}
	return prevCols, prevRows
}

// dropQueryTrackerLocked lets the tracker go and stops its drain. The run's
// size log stays, for the next tracker to replay with.
func (p *Pane) dropQueryTrackerLocked() {
	if p.queryTracker != nil {
		p.queryTracker.close()
		p.queryTracker = nil
	}
}

// stopQueries ends query answering for a pane being torn down: its tracker
// and drain go, and no later chunk starts another. StopInput, the teardown
// funnel's first step, and Daemon.Stop call it. Takes queryMu; the caller
// must not hold PluginMu.
func (p *Pane) stopQueries() {
	p.queryMu.Lock()
	defer p.queryMu.Unlock()
	p.queryStopped = true
	p.dropQueryTrackerLocked()
}

// sweepIdleQueryTrackers drops every tracker the child has not asked through
// for queryTrackerIdle. Run from idleChecker's tick, so it needs no goroutine
// of its own.
func (d *Daemon) sweepIdleQueryTrackers(now time.Time) {
	for _, p := range d.session.AllPanes() {
		p.queryMu.Lock()
		if p.queryTracker != nil && now.Sub(p.queryAskedAt) >= queryTrackerIdle {
			p.dropQueryTrackerLocked()
		}
		p.queryMu.Unlock()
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
