package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/s3addr"
	"github.com/artyomsv/quil/internal/syncformat"
	"github.com/artyomsv/quil/internal/textsafe"
)

const (
	// syncPreviewEnv turns the command on. Without it quil has no `sync`: this
	// version sets sync up and saves no sessions.
	syncPreviewEnv = "QUIL_SYNC_PREVIEW"
	// syncRequestTimeout is above the 50 s that the daemon gives itself for a
	// storage test.
	syncRequestTimeout = 60 * time.Second
	syncConfirmChars   = 6
	syncConfirmTries   = 3
	// syncKeyTries is how often an existing recovery key is asked for.
	syncKeyTries = 3
	// syncUselessAnswers is how many empty answers, or answers of several lines,
	// in a row end a prompt that asks again after one.
	syncUselessAnswers = 10
)

// What the user reads about the recovery key and about what was saved. The key
// is the only way back to saved sessions, so none of these may claim more than
// is known.
const (
	syncKeyWarning = "This is your recovery key. Save it now, outside this PC.\n" +
		"Without it, nobody can open your saved sessions. Quil cannot show it again."
	syncDone         = "Sync is set up. This preview does not save sessions yet."
	syncKeepYourKey  = "Keep your recovery key. Without it, nobody can open your saved sessions."
	syncNotSaved     = "Nothing was saved."
	syncKeyNotInUse  = "The new key shown above, in this run, is not in use. You can delete it."
	syncKeepShownKey = "KEEP the recovery key that was shown: the storage may already use it.\n" +
		"Run `quil sync setup` again, and enter this key when it asks for one.\n" +
		"Use the same endpoint, bucket and prefix.\n" +
		"If that set-up accepts this key, it is your recovery key: keep it for good.\n" +
		"Delete it only after a set-up of that same location has finished with another key."
	// It stays true when this set-up is cancelled or fails: the old key is then
	// the one that this PC keeps.
	syncOtherLocation = "This is another storage location than before. What is in the old one stays there.\n" +
		"The old location needs its own recovery key. Keep its recovery key too:\n" +
		"once this set-up has finished, this PC keeps only the recovery key of the new location."
	syncUnknownLocation = "Quil cannot tell which storage location was set up before.\n" +
		"If you now choose another one, keep the recovery key of the old location too:\n" +
		"once this set-up has finished, this PC keeps only the recovery key of the new location."
	syncNotInPane = "quil sync setup shows a secret key, so it does not run inside Quil: what a pane shows\n" +
		"is sent to all connected clients and saved on disk. Run it in a normal terminal window."
	syncUnknownResult = "It is not known whether the set-up finished."
	syncOffUnknown    = "It is not known whether sync was turned off."
	syncSeeStatus     = "Run `quil sync status` to see the current state."
	// A disk that never confirms gives these each time, so they say what holds then.
	syncOffNotDurable = "Sync is off now, but this disk did not confirm the change. After a power cut it could be on again.\n" +
		"Run `quil sync off` again. After a power cut, check with `quil sync status`.\n" +
		"If you see this each time, this disk cannot confirm a change. Sync is off all the same."
	syncSetNotDurable = "Sync is set up now, but this disk did not confirm the change. After a power cut the\n" +
		"state from before could be back. Then `quil sync status` does not show this storage as on."
	syncNotDurableKey = "KEEP the recovery key that was shown, for good: this storage uses it now."
	syncNotDurableDo  = "You can run `quil sync setup` again now, or only if a power cut brings the old state back.\n" +
		"Use the same endpoint, bucket and prefix, and enter the recovery key of this storage.\n" +
		"If you see this each time, this disk cannot confirm a change. The set-up is in use all the same."
)

// These ask the terminal to put marks around a paste, and to stop that. The
// marks are sequences that hiddenInput knows.
const (
	syncPasteOn  = "\x1b[?2004h"
	syncPasteOff = "\x1b[?2004l"
)

func syncTerminalCheck(f *os.File) bool { return term.IsTerminal(f.Fd()) }

// Seams for tests: the daemon, the terminal and Ctrl+C.
var (
	syncSignalsFn = func() (<-chan os.Signal, func()) {
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
		return c, func() { signal.Stop(c) }
	}
	termGetStateFn = func() (*term.State, error) { return term.GetState(os.Stdin.Fd()) }
	termRestoreFn  = func(s *term.State) error { return term.Restore(os.Stdin.Fd(), s) }
	// Turns off echo and line input, so that hidden input is read here and its
	// end is known: see hiddenInput.
	termHideFn = func() error { return hideSyncInput(os.Stdin.Fd()) }

	syncInPaneFn     = insideQuilPane
	syncMarksPasteFn = syncMarksPaste
	syncRequestFn    = sendSyncRequest
	syncIsTerminalFn = syncTerminalCheck
	syncLineFn       = func() (string, error) { return readInputLine(os.Stdin) }
	syncSecretFn     = func() (string, error) { return syncHidden.readLine() }
)

func handleSync() { exitFn(runSyncCommand(os.Args, os.Stdout, os.Stderr)) }

// runSyncCommand dispatches `quil sync setup|status|off`. Like `quil clients`,
// it talks to the local daemon only: the set-up carries the storage's keys.
func runSyncCommand(args []string, out, errOut io.Writer) int {
	if os.Getenv(syncPreviewEnv) != "1" {
		fmt.Fprintln(errOut, "quil sync is not available in this version")
		return 1
	}
	if remoteMode() {
		fmt.Fprintf(errOut, "quil sync: not available with --remote or --connect (target: %s)\n"+
			"Sync is set up on the LOCAL daemon only; run it on that machine.\n", remoteDest)
		return 1
	}
	// No flags: an argument is visible to other programs, so a secret never is one.
	if len(args) == 3 {
		switch args[2] {
		case "setup":
			return runSyncSetupInterruptible(out, errOut)
		case "status":
			return runSyncStatus(out, errOut)
		case "off":
			return runSyncOff(out, errOut)
		}
	}
	fmt.Fprintln(errOut, "usage: quil sync [setup|status|off]")
	return 1
}

var (
	// errNoEnter is hidden input that ended in any way but Enter: Ctrl+C,
	// Ctrl+Break or the end of the input.
	errNoEnter       = errors.New("the input ended without Enter")
	errSyncCancelled = errors.New("cancelled")
)

// syncCancel is shared by the set-up and the signal handler, so that what a
// cancel says stays true: the message, and whether a request still goes out,
// are decided under one lock.
type syncCancel struct {
	mu      sync.Mutex
	signals <-chan os.Signal
	restore func()
	errOut  io.Writer
	// note is what is true if the command stops now.
	note string
	done bool
}

// cancel ends the command. It keeps the lock until the process has ended
// (exitFn does not return), so nothing changes after the message.
func (c *syncCancel) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelLocked()
}

func (c *syncCancel) cancelLocked() {
	if c.done {
		return
	}
	c.done = true
	c.restore()
	fmt.Fprintf(c.errOut, "\nCancelled. %s\n", c.note)
	exitFn(1)
}

// step runs fn unless the command is cancelled. A signal that waits for the
// handler cancels here.
func (c *syncCancel) step(fn func()) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.signals) > 0 {
		c.cancelLocked()
	}
	if c.done {
		return false
	}
	fn()
	return true
}

func (c *syncCancel) setNote(note string) bool { return c.step(func() { c.note = note }) }

// runSyncSetupInterruptible runs the set-up with Ctrl+C handled, and leaves the
// terminal as it found it: a process that ends during hidden input would leave
// the user's shell without echo.
func runSyncSetupInterruptible(out, errOut io.Writer) int {
	// First of all, and with no way around it: the set-up shows the recovery key,
	// repeats its end, and is given the storage's keys as pane input.
	if syncInPaneFn() {
		fmt.Fprintln(errOut, syncNotInPane)
		return 1
	}
	// An error means stdin is no terminal: there is nothing to restore.
	state, stateErr := termGetStateFn()
	var marking atomic.Bool
	restore := func() {
		if stateErr != nil {
			return
		}
		if marking.Swap(false) {
			fmt.Fprint(out, syncPasteOff)
		}
		if err := termRestoreFn(state); err != nil {
			fmt.Fprintf(errOut, "\nquil sync setup: restore the terminal: %v\n", err)
		}
	}
	// hide prints the prompt itself, and only once the echo is off: what is typed
	// as soon as the prompt is there must not be shown.
	hide := func(prompt string) error {
		if stateErr != nil {
			return stateErr
		}
		if err := termHideFn(); err != nil {
			return err
		}
		if syncMarksPasteFn() {
			marking.Store(true)
			fmt.Fprint(out, syncPasteOn)
		}
		fmt.Fprint(out, prompt)
		return nil
	}
	signals, stop := syncSignalsFn()
	c := &syncCancel{signals: signals, restore: restore, errOut: errOut, note: syncNotSaved}
	done := make(chan struct{})
	defer func() {
		stop()
		close(done)
		restore()
	}()
	go func() {
		select {
		case <-done:
		case <-signals:
			c.cancel()
		}
	}()
	return runSyncSetup(out, errOut, c, hide)
}

// runSyncSetup asks for the storage and its keys. hide turns the echo off and
// then prints a prompt.
func runSyncSetup(out, errOut io.Writer, c *syncCancel, hide func(prompt string) error) int {
	// Both: a redirected stdout would put a new recovery key in a file.
	if !syncIsTerminalFn(os.Stdin) || !syncIsTerminalFn(os.Stdout) {
		fmt.Fprintln(errOut, "quil sync setup needs a terminal, because it reads secrets as hidden input.\n"+
			"Run it in a terminal window, without a pipe or a redirect.")
		return 1
	}

	fail := func(err error) int {
		// The cancel has said what there is to say.
		if !errors.Is(err, errSyncCancelled) {
			fmt.Fprintf(errOut, "quil sync setup: %v\n%s\n", err, syncNotSaved)
		}
		return 1
	}
	ask := func(prompt string) (string, error) {
		fmt.Fprint(out, prompt)
		v, err := syncLineFn()
		return strings.TrimSpace(v), err
	}
	askHidden := func(prompt string) (string, error) {
		// One step, so that a cancel comes before or after it: the prompt never
		// stands there while the echo is on. Nothing is read when it is.
		var hideErr error
		if !c.step(func() { hideErr = hide(prompt) }) {
			return "", errSyncCancelled
		}
		if hideErr != nil {
			return "", fmt.Errorf("hide the input: %w", hideErr)
		}
		v, err := syncSecretFn()
		if errors.Is(err, errNoEnter) {
			c.cancel()
			return "", errSyncCancelled
		}
		// Before any other output: a Unix terminal in raw mode does not go back to
		// the start of the line at a line break.
		if !c.step(c.restore) {
			return "", errSyncCancelled
		}
		// The Enter that ends hidden input is not echoed either.
		fmt.Fprintln(out)
		return strings.TrimSpace(v), err
	}
	// askKeyLines repeats a key prompt whose answer is empty, so that a stray
	// Enter does not use up a try.
	askKeyLines := func(prompt string) (string, error) {
		for range syncUselessAnswers {
			if v, err := askHidden(prompt); err != nil || v != "" {
				return v, err
			}
		}
		return "", fmt.Errorf("no usable answer in %d tries", syncUselessAnswers)
	}
	// askKeyText also repeats it when a paste had several lines: they are more
	// than this key, and nobody can say which of them is it.
	askKeyText := func(prompt string) (string, error) {
		for range syncUselessAnswers {
			v, err := askKeyLines(prompt)
			if err != nil || !strings.Contains(v, "\n") {
				return v, err
			}
			fmt.Fprintln(out, "That was more than one line, so nothing of it was used. Paste only this one value.")
		}
		return "", fmt.Errorf("no usable answer in %d tries", syncUselessAnswers)
	}
	yes := func(prompt string) bool {
		v, err := ask(prompt + " [y/N]: ")
		v = strings.ToLower(v)
		return err == nil && (v == "y" || v == "yes")
	}

	// Asked before anything is typed: it also finds an old or a dead daemon.
	var status ipc.SyncStatusRespPayload
	if err := syncCall(ipc.MsgSyncStatusReq, struct{}{}, &status); err != nil {
		return fail(err)
	}
	if status.Error != "" {
		fmt.Fprintf(out, "Note: %s\n", textsafe.Strip(status.Error))
	}
	fmt.Fprintln(out, "Paste each key only when its own prompt asks for it. Other prompts show what you type.")
	if status.SetUp || status.Enabled {
		what := "Sync is already set up"
		if !status.SetUp {
			what = "Sync is on, but its stored keys cannot be used"
		}
		if status.Endpoint == "" {
			fmt.Fprintf(out, "%s.\n", what)
		} else {
			fmt.Fprintf(out, "%s (endpoint %s, bucket %s, prefix %s).\n", what,
				textsafe.Strip(status.Endpoint), textsafe.Strip(status.Bucket), textsafe.Strip(status.Prefix))
		}
		if !yes("Set it up again?") {
			fmt.Fprintln(out, syncNotSaved)
			return 0
		}
	}

	// What was stored before is offered again, so that a new access key does not
	// move sync to another place by accident. The keys are never offered.
	stored := ipc.SyncStorage{Prefix: config.DefaultSyncPrefix}
	if status.Endpoint != "" {
		// A hand-edited value that cannot be shown as it is, is not offered.
		offer := func(v string) string {
			if textsafe.HasStripped(v) {
				return ""
			}
			return v
		}
		stored.Endpoint, stored.Region, stored.Bucket = offer(status.Endpoint), offer(status.Region), offer(status.Bucket)
		if status.Prefix != "" {
			stored.Prefix = offer(status.Prefix)
		}
	}
	askDefault := func(label, def, note string) (string, error) {
		if def != "" {
			label += " [" + def + note + "]"
		}
		v, err := ask(label + ": ")
		if v == "" {
			v = def
		}
		return v, err
	}
	var storage ipc.SyncStorage
	readFailed := func(err error) int { return fail(fmt.Errorf("read the input: %w", err)) }
	endpoint, err := askDefault("Endpoint (https://...)", stored.Endpoint, "")
	if err != nil {
		return readFailed(err)
	}
	storage.Endpoint = endpoint
	// The daemon makes the same check. Here it comes before anything is sent to
	// the storage: without encryption others on the way can read the names, the
	// access key and the test's data, so the user decides first.
	warning, err := s3addr.Check(s3addr.Clean(endpoint))
	if err != nil {
		return fail(err)
	}
	if warning != "" {
		fmt.Fprintf(out, "Warning: %s.\n", warning)
		if !yes("Continue?") {
			fmt.Fprintln(out, syncNotSaved)
			return 0
		}
	}
	for _, q := range []struct {
		value *string
		read  func() (string, error)
	}{
		{&storage.Region, func() (string, error) {
			// Enter keeps a stored region, so emptying it needs its own answer.
			v, err := askDefault("Region (may be empty)", stored.Region, ", - for none")
			if v == "-" {
				v = ""
			}
			return v, err
		}},
		{&storage.Bucket, func() (string, error) { return askDefault("Bucket", stored.Bucket, "") }},
		{&storage.Prefix, func() (string, error) {
			return askDefault("Prefix, the folder in the bucket", stored.Prefix, "")
		}},
		{&storage.AccessKey, func() (string, error) { return askKeyText("Access key (input is hidden): ") }},
		{&storage.SecretKey, func() (string, error) { return askKeyText("Secret key (input is hidden): ") }},
	} {
		v, err := q.read()
		if err != nil {
			return readFailed(err)
		}
		*q.value = v
	}
	if storage.Prefix == "" {
		storage.Prefix = config.DefaultSyncPrefix
	}
	// Both sides as the daemon stores them.
	location := syncLocation(storage.Endpoint, storage.Bucket, storage.Prefix)
	if status.Endpoint != "" && location != syncLocation(status.Endpoint, status.Bucket, status.Prefix) {
		fmt.Fprintln(out, syncOtherLocation)
	} else if status.Endpoint == "" && (status.SetUp || status.Enabled || status.Error != "") {
		fmt.Fprintln(out, syncUnknownLocation)
	}
	place := fmt.Sprintf("Endpoint: %s\nBucket: %s\nPrefix: %s",
		textsafe.Strip(location[0]), textsafe.Strip(location[1]), textsafe.Strip(location[2]))
	keepKey := syncKeepShownKey + "\n" + place

	fmt.Fprintln(out, "Testing the storage. This can take up to a minute.")
	var test ipc.SyncTestRespPayload
	if err := syncCall(ipc.MsgSyncTestReq, ipc.SyncTestReqPayload{SyncStorage: storage}, &test); err != nil {
		return fail(err)
	}
	if test.Warning != "" {
		fmt.Fprintf(out, "Warning: %s.\n", textsafe.Strip(test.Warning))
	}
	if test.Error != "" || test.Code != "" {
		switch {
		// A busy daemon tested nothing, so it says nothing about the storage.
		case test.Code == ipc.SyncCodeBusy:
		case test.FailedStep != "":
			fmt.Fprintf(errOut, "This storage cannot be used: %s\n", test.FailedStep)
		default:
			fmt.Fprintln(errOut, "This storage cannot be used.")
		}
		fmt.Fprintf(errOut, "%s\n%s\n", syncFailureText(test.Code, test.FailedStep, test.Error), syncNotSaved)
		return 1
	}

	req := ipc.SyncSetupReqPayload{SyncStorage: storage}
	keyTries := 0
	// askKey asks until the text is a recovery key; a typing error costs no request.
	askKey := func() (string, error) {
		for keyTries < syncKeyTries {
			// A key of this length is often copied with line breaks: ParseKey takes them.
			v, err := askKeyLines("Recovery key (input is hidden): ")
			if err != nil {
				return "", fmt.Errorf("read the input: %w", err)
			}
			keyTries++
			if _, err := syncformat.ParseKey(v); err == nil {
				return v, nil
			}
			fmt.Fprintln(out, "This is not a recovery key. It starts with AGE-SECRET-KEY-PQ-1.")
		}
		return "", fmt.Errorf("no right recovery key in %d tries", syncKeyTries)
	}
	if test.KeyExists {
		fmt.Fprintln(out, "This storage already has a recovery key.")
		v, err := askKey()
		if err != nil {
			return fail(err)
		}
		req.RecoveryKey = v
	} else {
		key, err := syncformat.NewKey()
		if err != nil {
			return fail(err)
		}
		text := key.Reveal()
		if !c.setNote(syncNotSaved + " " + syncKeyNotInUse) {
			return 1
		}
		fmt.Fprintf(out, "\n%s\n\n%s\n\n", syncKeyWarning, text)
		notUsed := func(why string) int {
			fmt.Fprintf(errOut, "quil sync setup: %s\n%s %s\n", why, syncNotSaved, syncKeyNotInUse)
			return 1
		}
		for try := 1; ; try++ {
			v, err := askKeyText(fmt.Sprintf("Type the last %d characters of the key (input is hidden): ", syncConfirmChars))
			if errors.Is(err, errSyncCancelled) {
				return 1
			}
			if err != nil {
				return notUsed("read the input: " + err.Error())
			}
			if strings.EqualFold(v, text[len(text)-syncConfirmChars:]) {
				break
			}
			if try == syncConfirmTries {
				return notUsed("the characters did not match")
			}
			fmt.Fprintln(out, "They do not match. Look at the key again.")
		}
		fmt.Fprintln(out, "Note: the key is still on this screen and in its scrollback.")
		req.RecoveryKey, req.CreateKey = text, true
	}

	var setup ipc.SyncSetupRespPayload
	for {
		sending := "The daemon was still setting up.\n" + syncSeeStatus
		if req.CreateKey {
			sending = "The daemon was still setting up.\n" + keepKey
		}
		// The last moment a cancel stops the request.
		if !c.setNote(sending) {
			return 1
		}
		fmt.Fprintln(out, "Setting up. This can take up to a minute.")
		setup = ipc.SyncSetupRespPayload{}
		if err := syncCall(ipc.MsgSyncSetupReq, req, &setup); err != nil {
			fmt.Fprintf(errOut, "quil sync setup: %v\n", err)
			var notRun notRunError
			switch {
			case errors.As(err, &notRun) && req.CreateKey:
				fmt.Fprintf(errOut, "Sync was not set up.\n%s\n", syncKeyNotInUse)
			case errors.As(err, &notRun):
				fmt.Fprintln(errOut, "Sync was not set up.")
			// The daemon may have done all of it and only the answer is missing.
			case req.CreateKey:
				fmt.Fprintf(errOut, "%s\n%s\n", syncUnknownResult, keepKey)
			default:
				fmt.Fprintf(errOut, "%s\n%s\n", syncUnknownResult, syncSeeStatus)
			}
			return 1
		}
		if !test.KeyExists || setup.Code != ipc.SyncCodeWrongKey || keyTries == syncKeyTries {
			break
		}
		if !c.setNote(syncNotSaved) {
			return 1
		}
		fmt.Fprintln(out, "This is not the recovery key of this storage. Try again.")
		v, err := askKey()
		if err != nil {
			return fail(err)
		}
		req.RecoveryKey = v
	}
	if setup.Warning != "" {
		fmt.Fprintf(out, "Warning: %s.\n", textsafe.Strip(setup.Warning))
	}
	if setup.Code == ipc.SyncCodeNoResult {
		// As without an answer: the daemon may still end it well.
		next := syncSeeStatus
		if req.CreateKey {
			next = keepKey
		}
		fmt.Fprintf(errOut, "%s\n%s\n%s\n", textsafe.Strip(setup.Error), syncUnknownResult, next)
		return 1
	}
	if setup.Code == ipc.SyncCodeNotDurable {
		key := syncKeepYourKey
		if req.CreateKey {
			key = syncNotDurableKey
		}
		fmt.Fprintf(errOut, "%s\n%s\n%s\n%s\n", syncSetNotDurable, key, syncNotDurableDo, place)
		return 1
	}
	if setup.Error != "" || setup.Code != "" {
		if setup.FailedStep != "" {
			fmt.Fprintf(errOut, "This storage cannot be used: %s\n", setup.FailedStep)
		}
		fmt.Fprintf(errOut, "%s\nSync was not set up.\n", syncFailureText(setup.Code, setup.FailedStep, setup.Error))
		switch {
		case setup.KeepKey:
			fmt.Fprintln(errOut, keepKey)
		case req.CreateKey:
			fmt.Fprintln(errOut, syncKeyNotInUse)
		}
		return 1
	}
	fmt.Fprintln(out, syncDone)
	// A new key was warned about when it was shown.
	if !req.CreateKey {
		fmt.Fprintln(out, syncKeepYourKey)
	}
	return 0
}

// syncFailureText is what the user can do about a failure, and then the daemon's
// own text: the advice names the usual cause, which need not be the one here.
func syncFailureText(code, step, daemonText string) string {
	advice, details := syncAdvice(code, step), textsafe.Strip(daemonText)
	switch {
	case advice == "":
		return details
	case details == "":
		return advice
	}
	return advice + "\nDetails: " + details
}

// syncAdvice is "" for a code that has none.
func syncAdvice(code, step string) string {
	switch code {
	case ipc.SyncCodeDenied:
		return "The storage refused access. Check the access key, the secret key, and that this key\n" +
			"may read, write, list and delete in this bucket."
	case ipc.SyncCodeClock:
		return "The storage refused the time of the request. Correct the clock of this PC and try again."
	case ipc.SyncCodeNoBucket:
		return "This bucket does not exist. Check the bucket name and the endpoint."
	case ipc.SyncCodeRegion:
		return "The region is not the right one for this bucket. Check the region.\n" +
			"If you gave none, enter the region of the bucket."
	case ipc.SyncCodeNotS3:
		return "The endpoint did not answer like an S3 storage. Check the endpoint."
	case ipc.SyncCodeKeyMissing:
		return "This storage has saved sessions but no recovery key object.\n" +
			"Run `quil sync setup` again and choose another prefix."
	case ipc.SyncCodeUnsuitable:
		switch step {
		// The other steps test the conditions of a write.
		case "write", "read", "list", "delete":
			return "This storage did not give back what was written. Use another provider."
		}
		return "This storage cannot stop two PCs from overwriting each other. Use another provider."
	case ipc.SyncCodeUnsupported:
		text := "The storage does not support a request that sync needs. Use another provider."
		// Some storages answer a key they do not know in this way, at the first request.
		if step == "write" {
			text += "\nAt this step a wrong access key can also be the cause: check the access key and the secret key."
		}
		return text
	case ipc.SyncCodeUnavailable:
		return "The storage could not be reached, or gave no usable answer. Check the endpoint and try again."
	case ipc.SyncCodeWrongKey:
		return "This is not the recovery key of this storage. Run `quil sync setup` again and enter the right key."
	case ipc.SyncCodeKeyExists:
		return "This storage got a recovery key meanwhile, from another PC or an earlier set-up.\n" +
			"Run `quil sync setup` again and enter that key."
	case ipc.SyncCodeBusy:
		return "Another sync set-up, test or off is running. Try again when it has finished."
	}
	return ""
}

func runSyncStatus(out, errOut io.Writer) int {
	var p ipc.SyncStatusRespPayload
	if err := syncCall(ipc.MsgSyncStatusReq, struct{}{}, &p); err != nil {
		fmt.Fprintf(errOut, "quil sync status: %v\n", err)
		return 1
	}
	// An error with nothing else is a config that the daemon could not read, or one
	// without a usable storage: it does not say what the state of sync is.
	if p.Error != "" && !p.Enabled && p.Endpoint == "" {
		fmt.Fprintf(errOut, "quil sync status: %s\n", textsafe.Strip(p.Error))
		return 1
	}
	if p.Enabled {
		fmt.Fprintln(out, "Sync: on (this preview does not save sessions yet)")
	} else {
		fmt.Fprintln(out, "Sync: off")
	}
	for _, line := range [][2]string{
		{"Endpoint", p.Endpoint}, {"Bucket", p.Bucket}, {"Prefix", p.Prefix}, {"Error", p.Error},
	} {
		if line[1] != "" {
			fmt.Fprintf(out, "%s: %s\n", line[0], textsafe.Strip(line[1]))
		}
	}
	return 0
}

func runSyncOff(out, errOut io.Writer) int {
	var p ipc.SyncOffRespPayload
	if err := syncCall(ipc.MsgSyncOffReq, struct{}{}, &p); err != nil {
		fmt.Fprintf(errOut, "quil sync off: %v\n", err)
		var notRun notRunError
		if !errors.As(err, &notRun) {
			fmt.Fprintf(errOut, "%s\n%s\n", syncOffUnknown, syncSeeStatus)
		}
		return 1
	}
	if p.Code == ipc.SyncCodeNotDurable {
		fmt.Fprintln(errOut, syncOffNotDurable)
		return 1
	}
	if p.Error != "" || p.Code != "" {
		fmt.Fprintf(errOut, "quil sync off: %s\n", syncFailureText(p.Code, "", p.Error))
		if p.Code == ipc.SyncCodeNoResult {
			fmt.Fprintf(errOut, "%s\n%s\n", syncOffUnknown, syncSeeStatus)
		}
		return 1
	}
	fmt.Fprintln(out, "Sync is off. The stored keys and the data on the storage stay.")
	return 0
}

// syncCall sends one request and decodes its answer into resp.
func syncCall(msgType string, payload, resp any) error {
	msg, err := syncRequestFn(msgType, payload)
	if err != nil {
		return err
	}
	if err := msg.DecodePayload(resp); err != nil {
		return fmt.Errorf("read the daemon's answer: %w", err)
	}
	return nil
}

// sendSyncRequest never logs the payload: it holds keys.
func sendSyncRequest(msgType string, payload any) (*ipc.Message, error) {
	// The status reads two files, so silence there means an old daemon; the
	// other requests wait for a storage.
	timeout := syncRequestTimeout
	if msgType == ipc.MsgSyncStatusReq {
		timeout = tokenRequestTimeout
	}
	resp, err := requestDaemon(msgType, payload, timeout)
	if errors.Is(err, errDaemonClosedConn) {
		// The token commands' text names a token command.
		return nil, errors.New("the daemon closed the connection")
	}
	return resp, err
}

// readInputLine reads one line a byte at a time. A buffered reader would take
// the next, hidden answer out of the terminal when the user pastes several lines.
func readInputLine(r io.Reader) (string, error) {
	var line []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				return strings.TrimSuffix(string(line), "\r"), nil
			}
			line = append(line, b[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return string(line), nil
			}
			return "", err
		}
	}
}

// syncLocation is the place a set-up writes to, as the daemon stores it.
func syncLocation(endpoint, bucket, prefix string) [3]string {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		prefix = config.DefaultSyncPrefix
	}
	return [3]string{s3addr.Clean(endpoint), strings.TrimSpace(bucket), prefix}
}
