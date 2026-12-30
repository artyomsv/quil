package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/syncformat"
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
)

// What the user reads about the recovery key and about what was saved. The key
// is the only way back to saved sessions, so none of these may claim more than
// is known.
const (
	syncKeyWarning = "This is your recovery key. Save it now, outside this PC.\n" +
		"Without it, nobody can open your saved sessions. Quil cannot show it again."
	syncDone         = "Sync is set up. This preview does not save sessions yet."
	syncNotSaved     = "Nothing was saved."
	syncKeyNotInUse  = "The recovery key that was shown is not in use. You can delete it."
	syncKeepShownKey = "KEEP the recovery key that was shown: the storage may already use it.\n" +
		"Run `quil sync setup` again, and enter this key when it asks for one.\n" +
		"If it shows a new key instead, the old one is not in use."
	syncUnknownResult = "It is not known whether the set-up finished."
	syncSeeStatus     = "Run `quil sync status` to see the current state."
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

	syncRequestFn    = sendSyncRequest
	syncIsTerminalFn = syncTerminalCheck
	syncLineFn       = func() (string, error) { return readInputLine(os.Stdin) }
	syncSecretFn     = func() (string, error) {
		b, err := term.ReadPassword(os.Stdin.Fd())
		return string(b), err
	}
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

// runSyncSetupInterruptible runs the set-up and leaves the terminal as it found
// it. ReadPassword restores it only when it returns, and a signal that ends the
// process would leave the user's shell without echo.
func runSyncSetupInterruptible(out, errOut io.Writer) int {
	var note atomic.Pointer[string]
	// An error means stdin is no terminal: there is nothing to restore.
	state, stateErr := termGetStateFn()
	restore := func() {
		if stateErr != nil {
			return
		}
		if err := termRestoreFn(state); err != nil {
			fmt.Fprintf(errOut, "\nquil sync setup: restore the terminal: %v\n", err)
		}
	}
	signals, stop := syncSignalsFn()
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
			restore()
			text := syncNotSaved
			if p := note.Load(); p != nil {
				text = *p
			}
			fmt.Fprintf(errOut, "\nCancelled. %s\n", text)
			exitFn(1)
		}
	}()
	return runSyncSetup(out, errOut, func(s string) { note.Store(&s) })
}

// runSyncSetup asks for the storage and its keys. onInterrupt receives, each
// time it changes, what is true if the user stops the command now.
func runSyncSetup(out, errOut io.Writer, onInterrupt func(string)) int {
	// Both: a redirected stdout would put a new recovery key in a file.
	if !syncIsTerminalFn(os.Stdin) || !syncIsTerminalFn(os.Stdout) {
		fmt.Fprintln(errOut, "quil sync setup needs a terminal, because it reads secrets as hidden input.\n"+
			"Run it in a terminal window, without a pipe or a redirect.")
		return 1
	}
	onInterrupt(syncNotSaved)

	fail := func(err error) int {
		fmt.Fprintf(errOut, "quil sync setup: %v\n%s\n", err, syncNotSaved)
		return 1
	}
	ask := func(prompt string) (string, error) {
		fmt.Fprint(out, prompt)
		v, err := syncLineFn()
		return strings.TrimSpace(v), err
	}
	askHidden := func(prompt string) (string, error) {
		fmt.Fprint(out, prompt)
		v, err := syncSecretFn()
		// The Enter that ends hidden input is not echoed either.
		fmt.Fprintln(out)
		return strings.TrimSpace(v), err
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
		fmt.Fprintf(out, "Note: %s\n", status.Error)
	}
	if status.SetUp || status.Enabled {
		fmt.Fprintf(out, "Sync is already set up (endpoint %s, bucket %s, prefix %s).\n",
			status.Endpoint, status.Bucket, status.Prefix)
		if !yes("Set it up again?") {
			fmt.Fprintln(out, syncNotSaved)
			return 0
		}
	}

	// What was stored before is offered again, so that a new access key does not
	// move sync to another place by accident. The keys are never offered.
	stored := ipc.SyncStorage{Prefix: config.DefaultSyncPrefix}
	if status.Endpoint != "" {
		stored.Endpoint, stored.Region, stored.Bucket = status.Endpoint, status.Region, status.Bucket
		if status.Prefix != "" {
			stored.Prefix = status.Prefix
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
	for _, q := range []struct {
		value *string
		read  func() (string, error)
	}{
		{&storage.Endpoint, func() (string, error) { return askDefault("Endpoint (https://...)", stored.Endpoint, "") }},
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
		{&storage.AccessKey, func() (string, error) { return askHidden("Access key (input is hidden): ") }},
		{&storage.SecretKey, func() (string, error) { return askHidden("Secret key (input is hidden): ") }},
	} {
		v, err := q.read()
		if err != nil {
			return fail(fmt.Errorf("read the input: %w", err))
		}
		*q.value = v
	}
	// Compared as the daemon stores them.
	if status.Endpoint != "" && (strings.TrimSuffix(storage.Endpoint, "/") != stored.Endpoint ||
		storage.Bucket != stored.Bucket || strings.Trim(storage.Prefix, "/") != stored.Prefix) {
		fmt.Fprintln(out, "This is another storage location. Sessions saved in the old one stay there.")
	}

	fmt.Fprintln(out, "Testing the storage. This can take up to a minute.")
	var test ipc.SyncTestRespPayload
	if err := syncCall(ipc.MsgSyncTestReq, ipc.SyncTestReqPayload{SyncStorage: storage}, &test); err != nil {
		return fail(err)
	}
	if test.Warning != "" {
		fmt.Fprintf(out, "Warning: %s.\n", test.Warning)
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
	if test.Warning != "" && !yes("Continue?") {
		fmt.Fprintln(out, syncNotSaved)
		return 0
	}

	req := ipc.SyncSetupReqPayload{SyncStorage: storage}
	keyTries := 0
	// askKey asks until the text is a recovery key; a typing error costs no request.
	askKey := func() (string, error) {
		for keyTries < syncKeyTries {
			v, err := askHidden("Recovery key (input is hidden): ")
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
		onInterrupt(syncNotSaved + " " + syncKeyNotInUse)
		fmt.Fprintf(out, "\n%s\n\n%s\n\n", syncKeyWarning, text)
		notUsed := func(why string) int {
			fmt.Fprintf(errOut, "quil sync setup: %s\n%s %s\n", why, syncNotSaved, syncKeyNotInUse)
			return 1
		}
		for try := 1; ; try++ {
			v, err := askHidden(fmt.Sprintf("Type the last %d characters of the key (input is hidden): ", syncConfirmChars))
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
		if req.CreateKey {
			onInterrupt("The daemon was still setting up.\n" + syncKeepShownKey)
		} else {
			onInterrupt("The daemon was still setting up.\n" + syncSeeStatus)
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
				fmt.Fprintf(errOut, "%s\n%s\n", syncUnknownResult, syncKeepShownKey)
			default:
				fmt.Fprintf(errOut, "%s\n%s\n", syncUnknownResult, syncSeeStatus)
			}
			return 1
		}
		if !test.KeyExists || setup.Code != ipc.SyncCodeWrongKey || keyTries == syncKeyTries {
			break
		}
		onInterrupt(syncNotSaved)
		fmt.Fprintln(out, "This is not the recovery key of this storage. Try again.")
		v, err := askKey()
		if err != nil {
			return fail(err)
		}
		req.RecoveryKey = v
	}
	if setup.Error != "" || setup.Code != "" {
		if setup.FailedStep != "" {
			fmt.Fprintf(errOut, "This storage cannot be used: %s\n", setup.FailedStep)
		}
		fmt.Fprintf(errOut, "%s\nSync was not set up.\n", syncFailureText(setup.Code, setup.FailedStep, setup.Error))
		switch {
		case setup.KeepKey:
			fmt.Fprintln(errOut, syncKeepShownKey)
		case req.CreateKey:
			fmt.Fprintln(errOut, syncKeyNotInUse)
		}
		return 1
	}
	fmt.Fprintln(out, syncDone)
	return 0
}

// syncFailureText is what the user can do about a failure. It acts on the code;
// the daemon's text is shown only when there is none it knows.
func syncFailureText(code, step, daemonText string) string {
	switch code {
	case ipc.SyncCodeDenied:
		return "The storage refused access. Check the access key, the secret key, and that this key\n" +
			"may read, write, list and delete in this bucket."
	case ipc.SyncCodeClock:
		return "The storage refused the time of the request. Correct the clock of this PC and try again."
	case ipc.SyncCodeNoBucket:
		return "This bucket does not exist. Check the bucket name and the endpoint."
	case ipc.SyncCodeUnsuitable:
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
		return "Another PC made a recovery key on this storage meanwhile.\n" +
			"Run `quil sync setup` again and enter that key."
	case ipc.SyncCodeBusy:
		return "Another sync set-up, test or off is running. Try again when it has finished."
	}
	return daemonText
}

func runSyncStatus(out, errOut io.Writer) int {
	var p ipc.SyncStatusRespPayload
	if err := syncCall(ipc.MsgSyncStatusReq, struct{}{}, &p); err != nil {
		fmt.Fprintf(errOut, "quil sync status: %v\n", err)
		return 1
	}
	// An error with nothing else is a config the daemon could not read: it does
	// not know whether sync is on.
	if p.Error != "" && !p.Enabled && p.Endpoint == "" {
		fmt.Fprintf(errOut, "quil sync status: %s\n", p.Error)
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
			fmt.Fprintf(out, "%s: %s\n", line[0], line[1])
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
			fmt.Fprintf(errOut, "It is not known whether sync was turned off.\n%s\n", syncSeeStatus)
		}
		return 1
	}
	if p.Error != "" || p.Code != "" {
		fmt.Fprintf(errOut, "quil sync off: %s\n", syncFailureText(p.Code, "", p.Error))
		return 1
	}
	fmt.Fprintln(out, "Sync is off. Saving stops. The stored data and the keys stay.")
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
