package daemon

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/ipc"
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
	// "cd" after the query must not move the answer: it is where the cursor
	// was when the program asked.
	got := tr.feed([]byte("hello\r\nab\x1b[6ncd"), 80, 24, true)
	if len(got) != 1 || string(got[0]) != "\x1b[2;3R" {
		t.Fatalf("answers = %q, want [\"\\x1b[2;3R\"]", got)
	}
}

func TestQueryTracker_AnswersStatusWithTheVT100Reply(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	got := tr.feed([]byte("\x1b[5n"), 80, 24, true)
	if len(got) != 1 || string(got[0]) != "\x1b[0n" {
		t.Fatalf("answers = %q, want [\"\\x1b[0n\"]", got)
	}
}

// Every other query the emulator knows how to answer goes nowhere, and must
// not block: its reply pipe is closed, so each reply fails at once.
func TestQueryTracker_OtherQueriesNeitherAnswerNorBlock(t *testing.T) {
	t.Parallel()
	tr := newQueryTracker(80, 24)
	done := make(chan [][]byte, 1)
	go func() {
		// DA1, DA2, DECXCPR, an OSC 11 colour query, DECRQM, and a cursor
		// query fed while not answering.
		a := tr.feed([]byte("\x1b[c\x1b[>c\x1b[?6n\x1b]11;?\x07\x1b[?2004$p"), 80, 24, true)
		a = append(a, tr.feed([]byte("\x1b[6n"), 80, 24, false)...)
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
	tr.feed([]byte("\x1b[20;70H"), 80, 24, false)
	got := tr.feed([]byte("\x1b[6n"), 40, 10, true)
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

// Two resizes can overlap, from two conns while control changes hands, and
// the size recorded last is the pane's size. Here the first stops between
// recording 40x10 and reaching the tracker, the second records 80x24, and the
// child moves its cursor before the first carries on. The tracker must not
// take the 40x10 after the 80x24: that clamps a cursor no client clamped.
func TestQueryTracker_OverlappingResizesReachItInRecordOrder(t *testing.T) {
	d, pane, rec := queryTestPane(t)
	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[1;1R" {
		t.Fatalf("pty input = %q, want %q", got, "\x1b[1;1R")
	}

	// A counter, not a sync.Once: Once.Do makes the second call wait for the
	// first, which would hold the second back whatever the code under test does.
	parked, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	d.afterResizeRecord = func(*Pane) {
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
	case <-full:
		// The second got past the first: the child moves its cursor at
		// 80x24 before the first reaches the tracker.
		d.flushChildOutput(pane.ID, []byte("\x1b[20;70H"), 1)
		close(resume)
		<-small
	case <-time.After(500 * time.Millisecond):
		// The second waits for the first, the order they were recorded in.
		close(resume)
		<-small
		<-full
		d.flushChildOutput(pane.ID, []byte("\x1b[20;70H"), 1)
	}

	d.flushChildOutput(pane.ID, []byte("\x1b[6n"), 1)
	if got := inputSoFar(t, pane, rec); got != "\x1b[20;70R" {
		t.Fatalf("pty input = %q, want the cursor the child moved at 80x24, %q", got, "\x1b[20;70R")
	}
}
