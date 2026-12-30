package main

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"
	"unicode/utf8"
)

// syncPasteQuiet is how long the input must be quiet after a line break before
// the answer is taken as complete. The lines of one paste arrive far closer
// together, and a person who pressed Enter does not notice the wait.
const syncPasteQuiet = 100 * time.Millisecond

// hiddenInput reads hidden answers from a terminal that hideSyncInput prepared.
//
// A pasted key can hold line breaks. All of one paste is one answer: the rest of
// it must not answer the next prompt, nor reach the shell when quil ends.
//
// One goroutine reads for all answers, because a read of the terminal cannot be
// given up: the one that finds out that nothing follows an Enter is still
// waiting when the next prompt comes. So nothing else may read the terminal
// once the first hidden answer was asked for.
type hiddenInput struct {
	r     io.Reader
	quiet time.Duration

	start sync.Once
	input chan byte
	err   error // why input was closed
}

var syncHidden = &hiddenInput{r: os.Stdin, quiet: syncPasteQuiet}

func (h *hiddenInput) read() {
	defer close(h.input)
	// One byte at a time: what is not asked for stays in the terminal.
	var b [1]byte
	for {
		n, err := h.r.Read(b[:])
		if n > 0 {
			h.input <- b[0]
		}
		if err != nil {
			h.err = err
			return
		}
	}
}

// next is the next byte. With atEnd it waits only for the quiet time, and quiet
// says that nothing came.
func (h *hiddenInput) next(atEnd bool) (b byte, quiet bool, err error) {
	var timeout <-chan time.Time
	if atEnd {
		timer := time.NewTimer(h.quiet)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case b, ok := <-h.input:
		if !ok {
			return 0, false, h.err
		}
		return b, false, nil
	case <-timeout:
		return 0, true, nil
	}
}

// readLine reads one answer. Only Enter ends it with a value, and a cancel is
// errNoEnter. The library's ReadPassword cannot say how its line ended: on
// Windows Ctrl+Break ends a console read, and it returns what was typed so far
// as if Enter had been pressed. Ctrl+C is a byte on Unix; on Windows it stays a
// signal, which the handler takes while the read waits.
//
// An answer of several lines has "\n" between them. Where the terminal marks a
// paste (syncPasteOn), its end is known; elsewhere it is the quiet time.
func (h *hiddenInput) readLine() (string, error) {
	h.start.Do(func() {
		h.input = make(chan byte)
		go h.read()
	})
	var (
		line    []rune
		pending []byte
		// broke: the last thing read is a line break. It becomes part of the
		// answer only when more follows.
		broke   bool
		inPaste bool
		escape  escapeSequence
	)
	for {
		b, quiet, err := h.next(broke && !inPaste)
		switch {
		case quiet, broke && errors.Is(err, io.EOF):
			return string(line), nil
		case errors.Is(err, io.EOF):
			return "", errNoEnter
		case err != nil:
			return "", err
		}
		if b == 0x03 || b == 0x04 || b == 0x1a || b == 0x1c { // Ctrl+C, Ctrl+D, Ctrl+Z, Ctrl+\
			return "", errNoEnter
		}
		if taken, sequence := escape.take(b); taken {
			switch sequence {
			case "[200~":
				inPaste = true
			case "[201~":
				inPaste = false
			}
			continue
		}
		if b == '\r' || b == '\n' {
			broke = true
			continue
		}
		if broke {
			broke = false
			line = append(line, '\n')
		}
		switch b {
		case 0x08, 0x7f: // Backspace
			if len(line) > 0 {
				line = line[:len(line)-1]
			}
		case 0x15: // Ctrl+U
			line = line[:0]
		default:
			pending = append(pending, b)
			if utf8.FullRune(pending) {
				c, _ := utf8.DecodeRune(pending)
				line, pending = append(line, c), pending[:0]
			}
		}
	}
}

// escapeSequence collects what a terminal sends for an arrow key or around a
// paste, so that it does not become a part of a key.
type escapeSequence struct {
	open bool
	text []byte
}

// take reports whether b belongs to a sequence, and the sequence when b ends it.
func (e *escapeSequence) take(b byte) (taken bool, sequence string) {
	switch {
	case b == 0x1b:
		e.open, e.text = true, nil
		return true, ""
	case !e.open:
		return false, ""
	case len(e.text) == 0 && b != '[' && b != 'O':
		// The Escape key alone, and then b.
		e.open = false
		return false, ""
	case len(e.text) > 0 && b < 0x20:
		// No sequence holds a control character: it was cut off.
		e.open = false
		return false, ""
	}
	e.text = append(e.text, b)
	if len(e.text) == 1 || b < 0x40 {
		return true, ""
	}
	e.open = false
	return true, string(e.text)
}
