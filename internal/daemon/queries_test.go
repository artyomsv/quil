package daemon

import (
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/ringbuf"
)

// queryTestPane is a pane with a recording PTY at generation 1, 80x24.
// Not parallel: newTestDaemon swaps a package-level seam.
func queryTestPane(t *testing.T) (*Daemon, *Pane, *recordingSession) {
	t.Helper()
	d := newTestDaemon(t)
	tab := d.session.CreateTab("t")
	pane, err := d.session.CreatePane(tab.ID, "")
	if err != nil {
		t.Fatalf("CreatePane: %v", err)
	}
	rec := &recordingSession{}
	pane.PluginMu.Lock()
	pane.PTY = rec
	pane.ptyGen = 1
	pane.Cols, pane.Rows = 80, 24
	pane.PluginMu.Unlock()
	t.Cleanup(pane.StopInput)
	return d, pane, rec
}

// inputSoFar returns everything the pane's PTY has been sent, once every
// write queued before this call has landed: a sentinel queued now arrives
// after them, so an answer that was queued cannot be missed by looking too
// early, and one that was not cannot be mistaken for one still on its way.
func inputSoFar(t *testing.T, pane *Pane, rec *recordingSession) string {
	t.Helper()
	const sentinel = "\x00sentinel"
	if !pane.EnqueueInput([]byte(sentinel)) {
		t.Fatal("input queue full")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := rec.got(); strings.HasSuffix(got, sentinel) {
			rec.mu.Lock()
			rec.written = rec.written[:0]
			rec.mu.Unlock()
			return strings.TrimSuffix(got, sentinel)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the input writer never delivered the sentinel; got %q", rec.got())
	return ""
}

func TestQueryTracker_AnswersWhereTheQueryIs(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	t.Cleanup(tr.close)
	// "cd" after the query must not move the answer: it is where the cursor
	// was when the program asked.
	got := tr.feed([]byte("hello\r\nab\x1b[6ncd"), true)
	if len(got) != 1 || string(got[0]) != "\x1b[2;3R" {
		t.Fatalf("answers = %q, want [\"\\x1b[2;3R\"]", got)
	}
}

func TestQueryTracker_AnswersStatusWithTheVT100Reply(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	t.Cleanup(tr.close)
	got := tr.feed([]byte("\x1b[5n"), true)
	if len(got) != 1 || string(got[0]) != "\x1b[0n" {
		t.Fatalf("answers = %q, want [\"\\x1b[0n\"]", got)
	}
}

// Every other query the emulator knows how to answer goes nowhere, and must
// not block: the drain takes the emulator's replies and discards them.
func TestQueryTracker_OtherQueriesNeitherAnswerNorBlock(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	t.Cleanup(tr.close)
	done := make(chan [][]byte, 1)
	go func() {
		// DA1, DA2, DECXCPR, an OSC 11 colour query, DECRQM, and a cursor
		// query fed while not answering.
		a := tr.feed([]byte("\x1b[c\x1b[>c\x1b[?6n\x1b]11;?\x07\x1b[?2004$p"), true)
		a = append(a, tr.feed([]byte("\x1b[6n"), false)...)
		done <- a
	}()
	select {
	case got := <-done:
		if len(got) != 0 {
			t.Errorf("answers = %q, want none", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("feeding queries blocked: the emulator's reply pipe is not closed")
	}
}

func TestQueryTracker_FollowsThePaneSize(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	t.Cleanup(tr.close)
	tr.feed([]byte("\x1b[20;70H"), false)
	tr.resize(40, 10)
	got := tr.feed([]byte("\x1b[6n"), true)
	if len(got) != 1 || string(got[0]) != "\x1b[10;40R" {
		t.Fatalf("answers after shrinking to 40x10 = %q, want the cursor inside it (\\x1b[10;40R)", got)
	}
}

func TestChildOutput_CursorQueryIsAnsweredIntoThePTY(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("$ \x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;3R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;3R")
	}
}

func TestChildOutput_QuerySplitAcrossReadsIsAnsweredOnce(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("$ \x1b[6"), 1)
	d.flushChildOutput(pane.ID, []byte("n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;3R" {
		t.Fatalf("pty input = %q, want one answer %q", got, "\x1b[1;3R")
	}
}

// The first query comes after output the answerer has not followed yet: the
// tracker starts from what OutputBuf holds of this run.
func TestChildOutput_FirstQueryCountsEarlierOutput(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("one\r\ntwo\r\n"), 1)
	if pane.queryTracker != nil {
		t.Fatal("output without a query created a tracker; a pane that never asks should cost nothing")
	}
	d.flushChildOutput(pane.ID, []byte("> \x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[3;3R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[3;3R")
	}
}

// Text the daemon writes into a pane moves the cursor, but a query inside it
// is never answered, before the tracker exists or after.
func TestDaemonText_MovesTheCursorButIsNeverAnswered(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushPaneOutputGeneration(pane.ID, []byte("notice \x1b[6n\r\n"), 1)
	if got := inputSoFar(t, pane, rec); got != "" {
		t.Fatalf("daemon text was answered: pty input = %q", got)
	}
	d.flushChildOutput(pane.ID, []byte("$ \x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[2;3R" {
		t.Fatalf("pty input = %q, want one answer after the notice line, %q", got, "\x1b[2;3R")
	}
	d.flushPaneOutputGeneration(pane.ID, []byte("\x1b[6n"), 1)
	d.flushPaneOutput(pane.ID, []byte("\x1b[5n"))
	if got := inputSoFar(t, pane, rec); got != "" {
		t.Fatalf("daemon text was answered once a tracker existed: pty input = %q", got)
	}
}

// A restart in place leaves the old run's bytes in OutputBuf, but the clients
// start the new run on a reset screen; the answer has to match theirs.
func TestChildOutput_NewRunStartsOnAFreshScreen(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("a\r\nb\r\n\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[3;1R" {
		t.Fatalf("first run: pty input = %q, want %q", got, "\x1b[3;1R")
	}
	pane.PluginMu.Lock()
	pane.ptyGen = 2
	pane.PluginMu.Unlock()
	// Output first, so the new run's tracker is primed from OutputBuf, which
	// still holds the first run's lines.
	d.flushChildOutput(pane.ID, []byte("x"), 2)
	d.flushChildOutput(pane.ID, []byte("y\x1b[6n"), 2)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;3R" {
		t.Fatalf("second run: pty input = %q, want %q (its own screen, not the first run's)", got, "\x1b[1;3R")
	}
}

// An answer is for the run that asked; a restart between the flush and the
// answer must not hand it to the replacement.
func TestAnswerQueries_SupersededRunGetsNoAnswer(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	pane.PluginMu.Lock()
	pane.ptyGen = 2
	pane.PluginMu.Unlock()
	d.answerQueries(pane, []byte("\x1b[6n"), 1, true)
	if got := inputSoFar(t, pane, rec); got != "" {
		t.Fatalf("an answer for run 1 reached run 2: pty input = %q", got)
	}
}

// The answer can also be current when it is queued and stale by the time the
// writer reaches it: here it waits behind a write the first child never reads,
// and a restart replaces that child before the write gives up.
func TestAnswerQueries_AnswerQueuedAcrossARestartIsDropped(t *testing.T) {
	d, pane, _ := queryTestPane(t)
	old := newWedgedSession()
	var release sync.Once
	unwedge := func() { release.Do(func() { close(old.release) }) }
	t.Cleanup(unwedge)
	pane.PluginMu.Lock()
	pane.PTY = old
	pane.PluginMu.Unlock()

	// The writer takes this and stays in the first child's Write.
	if !pane.EnqueueInput([]byte("typed")) {
		t.Fatal("input queue full")
	}
	deadline := time.Now().Add(2 * time.Second)
	for old.writeCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the input writer never reached the first child's Write")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The first child asks; its answer is current now and queues behind the
	// stuck write.
	d.flushChildOutput(pane.ID, []byte("$ \x1b[6n"), 1)

	// A restart in place, then the stuck write returns.
	next := &recordingSession{}
	pane.PluginMu.Lock()
	pane.PTY = next
	pane.ptyGen = 2
	pane.PluginMu.Unlock()
	unwedge()

	if got := inputSoFar(t, pane, next); got != "" {
		t.Fatalf("the first child's answer reached its replacement: pty input = %q", got)
	}
}

// A size change with no output after it still reaches the tracker. Every
// client clamps the cursor into a smaller screen and keeps it there when the
// screen grows back; a tracker that only resized on output would skip the
// shrink and answer from where the cursor was before it.
func TestQueryTracker_FollowsResizesWithNoOutputBetween(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}
	d.flushChildOutput(pane.ID, []byte("\x1b[20;70H"), 1)

	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 80, Rows: 24}})

	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[10;40R" {
		t.Fatalf("pty input = %q, want the cursor where the 40x10 screen left it, %q", got, "\x1b[10;40R")
	}
}

// Two resizes can overlap, from two conns while control changes hands. Here
// the first stops after giving the tracker 40x10 and before resizing the PTY,
// and the second tries to run meanwhile. Whichever order the PTY takes the two
// sizes in, the tracker must end at the size the PTY ended at.
func TestQueryTracker_OverlappingResizesReachItInThePTYsOrder(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}

	// A counter, not a sync.Once: Once.Do makes the second call wait for the
	// first, which would hold the second back whatever the code under test does.
	parked, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	d.beforePTYResize = func(*Pane) {
		if calls.Add(1) == 1 {
			close(parked)
			<-resume
		}
	}
	small, full := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(small)
		d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	}()
	<-parked
	go func() {
		defer close(full)
		d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 80, Rows: 24}})
	}()
	select {
	case <-full: // the second got past the first
		close(resume)
		<-small
	case <-time.After(500 * time.Millisecond): // it waits for the first
		close(resume)
		<-small
		<-full
	}

	pane.queryMu.Lock()
	tc, tr := pane.queryTracker.cols, pane.queryTracker.rows
	pane.queryMu.Unlock()
	last := rec.resizes[len(rec.resizes)-1] // (rows, cols)
	if tc != int(last[1]) || tr != int(last[0]) {
		t.Fatalf("tracker at %dx%d, PTY at %dx%d (resizes %v)", tc, tr, last[1], last[0], rec.resizes)
	}
}

// The tracker has a new size before the PTY does, so whatever the child
// writes in answer to the resize is read at it: here the pane grows from
// 40x10 to 80x24, and output that moves to row 20, column 70 and asks arrives
// while the resize is under way.
func TestQueryTracker_OutputAfterAResizeIsReadAtTheNewSize(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}

	parked, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	d.beforePTYResize = func(*Pane) {
		if calls.Add(1) == 1 {
			close(parked)
			<-resume
		}
	}
	grown := make(chan struct{})
	go func() {
		defer close(grown)
		d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 80, Rows: 24}})
	}()
	<-parked
	d.flushChildOutput(pane.ID, []byte("\x1b[20;70H\x1b[6n"), 1)
	close(resume)
	<-grown

	if got := inputSoFar(t, pane, rec); got != "\x1b[20;70R" {
		t.Fatalf("pty input = %q, want the cursor where the child put it at 80x24, %q", got, "\x1b[20;70R")
	}
}

// A PTY's Resize can produce output on the resizing goroutine, as the probe in
// TestPaneSizes_ArriveBeforeRepaintOutput does. That output reaches
// answerQueries, so nothing may hold queryMu across the PTY call.
//
// The pane is built here rather than by queryTestPane, whose StopInput
// clean-up takes queryMu: after a deadlock it would wait on the same lock and
// hang the whole run instead of failing this test.
func TestApplyResizes_OutputDuringThePTYResizeDoesNotDeadlock(t *testing.T) {
	d := newTestDaemon(t)
	tab := d.session.CreateTab("t")
	pane, err := d.session.CreatePane(tab.ID, "")
	if err != nil {
		t.Fatalf("CreatePane: %v", err)
	}
	pane.PluginMu.Lock()
	pane.PTY = &recordingSession{}
	pane.ptyGen = 1
	pane.Cols, pane.Rows = 80, 24
	pane.PluginMu.Unlock()
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1) // a tracker, so the flush has work to do

	d.beforePTYResize = func(*Pane) { d.flushChildOutput(pane.ID, []byte("x"), 1) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	}()
	select {
	case <-done:
		pane.StopInput()
	case <-time.After(2 * time.Second):
		t.Fatal("applyResizes deadlocked on output flushed during the PTY resize")
	}
}

// A resize that finishes after a restart replaced the PTY it resized records
// nothing: the new child was not given that size. Recorded, it would make the
// same-size guard skip the client's next re-send, and the new child would
// never get it.
func TestApplyResizes_ReplacedPTYIsNotRecorded(t *testing.T) {
	d, pane, _ := queryTestPane(t)
	next := &recordingSession{}
	var restarted atomic.Bool
	d.beforePTYResize = func(*Pane) {
		if restarted.Swap(true) {
			return
		}
		pane.PluginMu.Lock()
		pane.PTY, pane.ptyGen = next, 2
		pane.appliedCols, pane.appliedRows = 0, 0
		pane.PluginMu.Unlock()
	}
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	pane.PluginMu.Lock()
	cols, rows, applied := pane.Cols, pane.Rows, [2]int{pane.appliedCols, pane.appliedRows}
	pane.PluginMu.Unlock()
	if cols != 80 || rows != 24 || applied != [2]int{0, 0} {
		t.Fatalf("recorded %dx%d, applied %v for the replaced PTY; want 80x24 and nothing applied", cols, rows, applied)
	}

	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	if len(next.resizes) != 1 || next.resizes[0] != [2]uint16{10, 40} {
		t.Fatalf("new PTY resizes = %v, want the re-sent 40x10 applied to it", next.resizes)
	}
}

// The tracker is made on the first query, after earlier output was written at
// other sizes, and must replay that output at those sizes: on a 40x10 pane a
// move to row 20, column 70 lands in the corner, and the pane growing to 80x24
// afterwards does not move it.
func TestChildOutput_FirstQueryReplaysEarlierOutputAtItsOwnSize(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	d.flushChildOutput(pane.ID, []byte("\x1b[20;70H"), 1)
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 80, Rows: 24}})
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[10;40R" {
		t.Fatalf("pty input = %q, want the corner of the 40x10 screen, %q", got, "\x1b[10;40R")
	}
}

// A replaced run's chunk can reach answerQueries after the new run's output:
// flushOutput checks the run, and answerQueries runs after that lock is gone.
// It must not start the state over for the old run, or the new run's first
// query is answered without the output before it.
func TestAnswerQueries_ReplacedRunsLateOutputIsIgnored(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	pane.PluginMu.Lock()
	pane.ptyGen = 2
	pane.PluginMu.Unlock()
	d.flushChildOutput(pane.ID, []byte("a\r\nb\r\n"), 2)
	d.answerQueries(pane, []byte("late"), 1, true)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 2)
	if got := inputSoFar(t, pane, rec); got != "\x1b[3;1R" {
		t.Fatalf("pty input = %q, want %q, below the new run's own two lines", got, "\x1b[3;1R")
	}
}

// A query split across reads is found from the end of the previous chunk, but
// a chunk larger than the output ring pushes that end out of it before the
// tracker is primed. The saved tail stands in for it.
func TestChildOutput_SplitQueryAnsweredWhenTheRingLostItsStart(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	pane.PluginMu.Lock()
	pane.OutputBuf = ringbuf.NewRingBuffer(16)
	pane.PluginMu.Unlock()
	d.flushChildOutput(pane.ID, []byte("$ \x1b[6"), 1)
	d.flushChildOutput(pane.ID, []byte("n"+strings.Repeat("x", 32)), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;3R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;3R")
	}
}

func TestChildOutput_QueryWithLeadingZerosIsAnswered(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("$ \x1b[06n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;3R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;3R")
	}
}

// queryAsked finds a query as the tracker's handler reads it, including one
// split across reads, and nothing it would not answer.
func TestQueryAsked(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		tail, data string
		want       bool
	}{
		{"", "\x1b[6n", true},
		{"", "\x1b[5n", true},
		{"", "out\x1b[06n", true},
		{"", "\x1b[6;1n", true},
		{"", "\x1b[0000000000006n", true}, // the longest it looks for
		{"", "\x1b[00000000000006n", false},
		{"", "\x1b[?6n", false}, // DECXCPR, not answered
		{"", "\x1b[16n", false},
		{"", "\x1b[n", false},
		{"", "\x1b[;6n", false},
		{"$ \x1b[0", "6n", true},
		{"\x1b", "[6n", true},
		{"\x1b[6n", "", false}, // seen with its own chunk
		{"\x1b[6n", "x", false},
	} {
		if got := queryAsked([]byte(c.tail), []byte(c.data)); got != c.want {
			t.Errorf("queryAsked(%q, %q) = %v, want %v", c.tail, c.data, got, c.want)
		}
	}
}

// A client can size a pane up to 65535x65535. A tracker that large would take
// the daemon's memory, so none is kept and the query goes unanswered, as it
// did before this existed; back at a normal size, queries are answered again.
func TestQueryTracker_PaneTooLargeIsNotTracked(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 65535, Rows: 65535}})
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "" {
		t.Fatalf("a 65535x65535 pane was answered: pty input = %q", got)
	}
	pane.queryMu.Lock()
	tracked := pane.queryTracker != nil
	pane.queryMu.Unlock()
	if tracked {
		t.Fatal("a 65535x65535 pane has a tracker")
	}

	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 80, Rows: 24}})
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("back at 80x24: pty input = %q, want %q", got, "\x1b[1;1R")
	}
}

// A tracker keeps about 4.7 MB, so one the child has not asked through for a
// while is dropped, and the next query builds a new one from OutputBuf.
func TestQueryTracker_IdleTrackerIsDroppedAndRebuilt(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("a\r\n\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[2;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[2;1R")
	}
	tracked := func() bool {
		pane.queryMu.Lock()
		defer pane.queryMu.Unlock()
		return pane.queryTracker != nil
	}
	d.sweepIdleQueryTrackers(time.Now())
	if !tracked() {
		t.Fatal("a tracker the child has just asked through was dropped")
	}
	d.sweepIdleQueryTrackers(time.Now().Add(queryTrackerIdle))
	if tracked() {
		t.Fatal("an idle tracker was kept")
	}
	d.flushChildOutput(pane.ID, []byte("b\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[2;2R" {
		t.Fatalf("after the idle drop: pty input = %q, want %q", got, "\x1b[2;2R")
	}
}

// scriptedSession is a PTY whose child writes each chunk sent on out, and
// exits when out is closed.
type scriptedSession struct {
	recordingSession
	out chan []byte
}

func (s *scriptedSession) Read(buf []byte) (int, error) {
	chunk, ok := <-s.out
	if !ok {
		return 0, io.EOF
	}
	return copy(buf, chunk), nil
}

// Through the real output path: streamPTYOutput must hand the child's output
// to the answering flush, or every query from a real child goes unanswered
// while the tests that call flushChildOutput directly still pass.
func TestStreamPTYOutput_AnswersTheChildsCursorQuery(t *testing.T) {
	d, pane, _ := queryTestPane(t)
	sess := &scriptedSession{out: make(chan []byte, 1)}
	pane.PluginMu.Lock()
	pane.PTY = sess
	pane.PluginMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.streamPTYOutput(pane.ID, sess, 1)
	}()
	sess.out <- []byte("$ \x1b[6n")
	if !waitForInput(t, &sess.recordingSession, "\x1b[1;3R") {
		t.Errorf("pty input = %q, want %q", sess.got(), "\x1b[1;3R")
	}
	close(sess.out)
	<-done
}

// A tracker dropped while idle is rebuilt from OutputBuf, and the output in
// there was written at every size the run had, not only the size at the drop:
// a cursor clamped by a shrink and grow before the drop stays clamped.
func TestQueryTracker_RebuildAfterIdleKeepsEarlierSizes(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}
	d.flushChildOutput(pane.ID, []byte("\x1b[20;70H"), 1)
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 80, Rows: 24}})
	d.sweepIdleQueryTrackers(time.Now().Add(queryTrackerIdle))

	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[10;40R" {
		t.Fatalf("after the idle drop: pty input = %q, want the cursor the 40x10 screen clamped, %q", got, "\x1b[10;40R")
	}
}

// The tracker drains its emulator's own replies on a goroutine, and close is
// what ends that goroutine.
func TestQueryTracker_DrainEndsWithTheTracker(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	tr.feed([]byte("\x1b[c\x1b]11;?\x07"), true) // replies for the drain
	tr.close()
	select {
	case <-tr.drained:
	case <-time.After(2 * time.Second):
		t.Fatal("the drain goroutine outlived close")
	}
}

// Teardown ends the pane's tracker and its drain, and a chunk that arrives
// after it starts no new one.
func TestQueryTracker_StoppedWithThePane(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}
	pane.queryMu.Lock()
	tr := pane.queryTracker
	pane.queryMu.Unlock()

	pane.StopInput()
	select {
	case <-tr.drained:
	case <-time.After(2 * time.Second):
		t.Fatal("the drain goroutine outlived the pane's teardown")
	}
	d.answerQueries(pane, []byte("\x1b[6n"), 1, true)
	pane.queryMu.Lock()
	restarted := pane.queryTracker != nil
	pane.queryMu.Unlock()
	if restarted {
		t.Fatal("a chunk after teardown started a tracker")
	}
}

// The tracker takes a size before the PTY does, so a PTY that refuses it puts
// the tracker back at the size the PTY kept.
func TestApplyResizes_RefusedResizeLeavesTheTrackerAtTheOldSize(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}
	refusing := &resizeProbeSession{fail: true}
	pane.PluginMu.Lock()
	pane.PTY = refusing
	pane.PluginMu.Unlock()

	d.applyResizes(nil, []ipc.ResizePanePayload{{PaneID: pane.ID, Cols: 40, Rows: 10}})
	pane.queryMu.Lock()
	tc, tr := pane.queryTracker.cols, pane.queryTracker.rows
	pane.queryMu.Unlock()
	if tc != 80 || tr != 24 {
		t.Fatalf("tracker at %dx%d after the PTY refused 40x10, want the 80x24 it kept", tc, tr)
	}
}
