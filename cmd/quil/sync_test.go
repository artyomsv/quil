package main

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/syncformat"
)

var syncShownKey = regexp.MustCompile(`AGE-SECRET-KEY-PQ-1[0-9A-Z]+`)

const (
	syncTestAccess = "CANARY-ACCESS"
	syncTestSecret = "CANARY-SECRET"
)

// syncRig stands in for the daemon and the terminal of `quil sync`.
type syncRig struct {
	t      *testing.T
	out    bytes.Buffer
	errOut bytes.Buffer

	status ipc.SyncStatusRespPayload
	test   ipc.SyncTestRespPayload
	setup  ipc.SyncSetupRespPayload
	// setups, when not empty, answers the set-ups one by one instead.
	setups []ipc.SyncSetupRespPayload
	// setupErr stands for an answer to the set-up that never came.
	setupErr error

	lines   []string
	secrets []func() (string, error)

	sent     []string
	tested   ipc.SyncTestReqPayload
	setupReq ipc.SyncSetupReqPayload

	// The terminal: its state, its signals and what the command exited with.
	raw       atomic.Bool
	rawErr    error
	signals   chan os.Signal
	exited    chan int
	onSetup   func()
	afterLine map[string]func()
}

// interrupt is Ctrl+C from outside, and returns when the handler has ended the
// command: exitFn is stubbed and returns.
func (r *syncRig) interrupt() {
	r.signals <- os.Interrupt
	select {
	case code := <-r.exited:
		if code != 1 {
			r.t.Errorf("cancel exited with %d, want 1", code)
		}
	case <-time.After(10 * time.Second):
		r.t.Error("Ctrl+C did not end the command")
	}
}

func newSyncRig(t *testing.T) *syncRig {
	t.Helper()
	t.Setenv("QUIL_HOME", t.TempDir())
	t.Setenv(syncPreviewEnv, "1")
	r := &syncRig{
		t:     t,
		lines: []string{" https://s3.test.invalid ", "TEST-region", " TEST-bucket", ""},
	}
	r.secrets = []func() (string, error){r.typed(syncTestAccess + " "), r.typed(" " + syncTestSecret)}

	prevReq, prevTerm, prevLine, prevSecret := syncRequestFn, syncIsTerminalFn, syncLineFn, syncSecretFn
	t.Cleanup(func() {
		syncRequestFn, syncIsTerminalFn, syncLineFn, syncSecretFn = prevReq, prevTerm, prevLine, prevSecret
	})
	syncRequestFn = r.request
	syncIsTerminalFn = func(*os.File) bool { return true }
	r.signals, r.exited = make(chan os.Signal, 1), make(chan int, 8)
	prevSignals, prevGet, prevRestore, prevRaw, prevExit := syncSignalsFn, termGetStateFn, termRestoreFn, termHideFn, exitFn
	t.Cleanup(func() {
		syncSignalsFn, termGetStateFn, termRestoreFn, termHideFn, exitFn = prevSignals, prevGet, prevRestore, prevRaw, prevExit
	})
	exitFn = func(c int) { r.exited <- c }
	syncSignalsFn = func() (<-chan os.Signal, func()) { return r.signals, func() {} }
	saved := &term.State{}
	termGetStateFn = func() (*term.State, error) { return saved, nil }
	termRestoreFn = func(s *term.State) error {
		if s != saved {
			t.Error("restored another state than the one that was taken")
		}
		r.raw.Store(false)
		return nil
	}
	termHideFn = func() error {
		if r.rawErr == nil {
			r.raw.Store(true)
		}
		return r.rawErr
	}
	syncLineFn = func() (string, error) {
		if r.raw.Load() {
			t.Error("a visible line was read while the terminal was raw")
		}
		if len(r.lines) == 0 {
			return "", io.EOF
		}
		v := r.lines[0]
		r.lines = r.lines[1:]
		if hook := r.afterLine[v]; hook != nil {
			hook()
		}
		return v, nil
	}
	syncSecretFn = func() (string, error) {
		if !r.raw.Load() {
			t.Error("a secret was read while the terminal echoed")
		}
		if len(r.secrets) == 0 {
			return "", errNoEnter
		}
		next := r.secrets[0]
		r.secrets = r.secrets[1:]
		return next()
	}
	return r
}

func (r *syncRig) typed(v string) func() (string, error) {
	return func() (string, error) { return v, nil }
}

// typedKeyEnd answers the confirmation as a user who reads it off the screen.
func (r *syncRig) typedKeyEnd() (string, error) {
	key := syncShownKey.FindString(r.out.String())
	if key == "" {
		r.t.Fatal("no key on the screen to confirm")
	}
	return " " + strings.ToLower(key[len(key)-6:]) + " ", nil
}

func (r *syncRig) request(msgType string, payload any) (*ipc.Message, error) {
	r.sent = append(r.sent, msgType)
	switch msgType {
	case ipc.MsgSyncStatusReq:
		return reply(r.t, ipc.MsgSyncStatusResp, r.status), nil
	case ipc.MsgSyncTestReq:
		r.tested = payload.(ipc.SyncTestReqPayload)
		return reply(r.t, ipc.MsgSyncTestResp, r.test), nil
	case ipc.MsgSyncSetupReq:
		r.setupReq = payload.(ipc.SyncSetupReqPayload)
		if r.onSetup != nil {
			r.onSetup()
		}
		if r.setupErr != nil {
			return nil, r.setupErr
		}
		if len(r.setups) > 0 {
			next := r.setups[0]
			r.setups = r.setups[1:]
			return reply(r.t, ipc.MsgSyncSetupResp, next), nil
		}
		return reply(r.t, ipc.MsgSyncSetupResp, r.setup), nil
	case ipc.MsgSyncOffReq:
		return reply(r.t, ipc.MsgSyncOffResp, ipc.SyncOffRespPayload{}), nil
	}
	r.t.Fatalf("unexpected request %q", msgType)
	return nil, nil
}

func (r *syncRig) run() int { return runSyncSetupInterruptible(&r.out, &r.errOut) }

func (r *syncRig) assertNoSetUp() {
	r.t.Helper()
	if slices.Contains(r.sent, ipc.MsgSyncSetupReq) {
		r.t.Fatalf("a set-up was sent: %v", r.sent)
	}
}

func assertSays(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("no %q in:\n%s", p, text)
		}
	}
}

func TestSync_HiddenWithoutPreview(t *testing.T) {
	for _, value := range []string{"", "0", "true"} {
		r := newSyncRig(t)
		t.Setenv(syncPreviewEnv, value)
		for _, sub := range []string{"setup", "status", "off"} {
			r.errOut.Reset()
			if code := runSyncCommand([]string{"quil", "sync", sub}, &r.out, &r.errOut); code != 1 {
				t.Errorf("%q %s: exit %d, want 1", value, sub, code)
			}
			if got := r.errOut.String(); got != "quil sync is not available in this version\n" {
				t.Errorf("%q %s: said %q", value, sub, got)
			}
		}
		if len(r.sent) != 0 {
			t.Fatalf("%q: asked the daemon: %v", value, r.sent)
		}
	}
}

func TestSync_RefusedWithRemote(t *testing.T) {
	for _, dest := range []string{"gpu01", "tcp:127.0.0.1:7878"} {
		r := newSyncRig(t)
		prev := remoteDest
		remoteDest = dest
		t.Cleanup(func() { remoteDest = prev })
		for _, sub := range []string{"setup", "status", "off"} {
			r.errOut.Reset()
			if code := runSyncCommand([]string{"quil", "sync", sub}, &r.out, &r.errOut); code != 1 {
				t.Errorf("%s %s: exit %d, want 1", dest, sub, code)
			}
			assertSays(t, r.errOut.String(), "not available with --remote or --connect", dest)
		}
		if len(r.sent) != 0 {
			t.Fatalf("%s: asked the daemon: %v", dest, r.sent)
		}
	}
}

func TestSync_ArgumentsAfterSetupRefused(t *testing.T) {
	r := newSyncRig(t)
	code := runSyncCommand([]string{"quil", "sync", "setup", "--secret-key=CANARY"}, &r.out, &r.errOut)
	if code != 1 || len(r.sent) != 0 {
		t.Fatalf("exit %d, sent %v", code, r.sent)
	}
	assertSays(t, r.errOut.String(), "usage: quil sync")
}

func TestSyncSetup_NewKeyFlow(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append(r.secrets, r.typedKeyEnd)
	var logged bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	out := r.out.String()
	keys := syncShownKey.FindAllString(out, -1)
	if len(keys) != 1 {
		t.Fatalf("the key was shown %d times", len(keys))
	}
	want := ipc.SyncStorage{
		Endpoint: "https://s3.test.invalid", Region: "TEST-region", Bucket: "TEST-bucket", Prefix: "quil",
		AccessKey: syncTestAccess, SecretKey: syncTestSecret,
	}
	if r.tested.SyncStorage != want || r.setupReq.SyncStorage != want {
		t.Fatalf("tested %+v\nset up %+v", r.tested.SyncStorage, r.setupReq.SyncStorage)
	}
	if r.setupReq.RecoveryKey != keys[0] || !r.setupReq.CreateKey {
		t.Fatalf("the daemon did not get the shown key as a new one: create_key=%v", r.setupReq.CreateKey)
	}
	assertSays(t, out,
		"This is your recovery key. Save it now, outside this PC.\n"+
			"Without it, nobody can open your saved sessions. Quil cannot show it again.",
		"scrollback", "Sync is set up. This preview does not save sessions yet.",
		"Paste each key only when its own prompt asks for it. Other prompts show what you type.")
	if strings.Contains(out, syncKeepLine) {
		t.Error("told to keep the key twice")
	}
	for _, secret := range []string{syncTestAccess, syncTestSecret} {
		if strings.Contains(out, secret) {
			t.Errorf("%s was printed", secret)
		}
	}
	for _, secret := range []string{syncTestSecret, keys[0]} {
		if strings.Contains(r.errOut.String(), secret) || strings.Contains(logged.String(), secret) {
			t.Error("a secret reached stderr or the log")
		}
	}
}

func TestSyncSetup_ExistingKeyFlow(t *testing.T) {
	r := newSyncRig(t)
	r.test.KeyExists = true
	key := newTypedSyncKey(t)
	r.secrets = append(r.secrets, r.typed("  "+key+" "))

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	if r.setupReq.RecoveryKey != key || r.setupReq.CreateKey {
		t.Fatalf("the typed key was not sent as an existing one: create_key=%v", r.setupReq.CreateKey)
	}
	out := r.out.String()
	if syncShownKey.MatchString(out) || strings.Contains(out, "This is your recovery key") {
		t.Fatalf("offered a new key:\n%s", out)
	}
	if strings.Contains(out, key) {
		t.Fatal("the typed key was printed")
	}
	assertSays(t, out, syncDone+"\n"+syncKeepLine+"\n")
}

func TestSyncSetup_WrongConfirmation(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append(r.secrets, r.typed("wrong1"), r.typed("wrong2"), r.typed("wrong3"), r.typedKeyEnd)

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	r.assertNoSetUp()
	if len(r.secrets) != 1 {
		t.Fatalf("%d answers left, want 1: not exactly three tries", len(r.secrets))
	}
	assertSays(t, r.errOut.String(), "did not match", "Nothing was saved.", "not in use")
}

func TestSyncSetup_InputEndsAfterKey(t *testing.T) {
	r := newSyncRig(t)

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	r.assertNoSetUp()
	if !syncShownKey.MatchString(r.out.String()) {
		t.Fatal("the input ended before a key was shown")
	}
	assertSays(t, r.errOut.String(), "\nCancelled. "+syncNotSaved+" "+syncKeyNotInUse+"\n")
}

func TestSyncSetup_AlreadySetUpAsksFirst(t *testing.T) {
	r := newSyncRig(t)
	r.status = ipc.SyncStatusRespPayload{Enabled: true, SetUp: true, Bucket: "TEST-old-bucket"}
	r.lines = []string{"n"}

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	if want := []string{ipc.MsgSyncStatusReq}; !slices.Equal(r.sent, want) {
		t.Fatalf("sent %v, want %v", r.sent, want)
	}
	assertSays(t, r.out.String(), "already set up", "TEST-old-bucket", "Set it up again?")
	if len(r.secrets) != 2 {
		t.Fatal("asked for a secret after \"n\"")
	}
}

func TestSyncSetup_NoTerminal(t *testing.T) {
	r := newSyncRig(t)
	realCheck := syncTerminalCheck
	pipeIn, pipeOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevStdin := os.Stdin
	os.Stdin = pipeIn
	t.Cleanup(func() {
		os.Stdin = prevStdin
		pipeIn.Close()
		pipeOut.Close()
	})
	// Only stdin is judged for real: a test's stdout is no terminal either,
	// which would refuse for the wrong reason.
	syncIsTerminalFn = func(f *os.File) bool { return f != pipeIn || realCheck(f) }

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if len(r.sent) != 0 || r.out.Len() != 0 || len(r.secrets) != 2 || len(r.lines) != 4 {
		t.Fatalf("went on without a terminal: sent %v, printed %q", r.sent, r.out.String())
	}
	assertSays(t, r.errOut.String(), "needs a terminal")
}

func TestSyncSetup_RedirectedOutputRefused(t *testing.T) {
	r := newSyncRig(t)
	syncIsTerminalFn = func(f *os.File) bool { return f != os.Stdout }

	if code := r.run(); code != 1 || len(r.sent) != 0 {
		t.Fatalf("exit %d, sent %v", code, r.sent)
	}
}

func TestSyncSetup_ClockMessage(t *testing.T) {
	r := newSyncRig(t)
	r.test = ipc.SyncTestRespPayload{FailedStep: "write", Code: ipc.SyncCodeClock, Error: "CANARY\x1b[31m daemon\ntext"}

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	r.assertNoSetUp()
	assertSays(t, r.errOut.String(), "This storage cannot be used: write\n",
		"Correct the clock of this PC and try again.\nDetails: CANARY[31m daemontext\n"+syncNotSaved+"\n")
}

// The cause is shown after a failed set-up too.
func TestSyncSetup_FailureDetails(t *testing.T) {
	r := newSyncRig(t)
	r.setup = ipc.SyncSetupRespPayload{FailedStep: "write", Code: ipc.SyncCodeRegion, Error: "CANARY daemon text"}
	r.secrets = append(r.secrets, r.typedKeyEnd)

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	assertSays(t, r.errOut.String(), "Check the region", "\nDetails: CANARY daemon text\nSync was not set up.\n")
}

// A new key would not open the sessions that are there.
func TestSyncSetup_NoNewKeyOverSavedSessions(t *testing.T) {
	r := newSyncRig(t)
	r.test = ipc.SyncTestRespPayload{Code: ipc.SyncCodeKeyMissing, Error: "CANARY daemon text"}
	r.secrets = append(r.secrets, r.typedKeyEnd)

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	r.assertNoSetUp()
	if out := r.out.String(); syncShownKey.MatchString(out) || strings.Contains(out, "Recovery key") {
		t.Fatalf("offered or asked for a key:\n%s", out)
	}
	assertSays(t, r.errOut.String(), "choose another prefix", syncNotSaved)
}

func TestSyncFailureText(t *testing.T) {
	for _, c := range []struct{ code, step, want string }{
		{ipc.SyncCodeDenied, "", "Check the access key"},
		{ipc.SyncCodeNoBucket, "", "bucket does not exist"},
		{ipc.SyncCodeRegion, "", "Check the region"},
		{ipc.SyncCodeNotS3, "", "Check the endpoint"},
		{ipc.SyncCodeKeyMissing, "", "choose another prefix"},
		{ipc.SyncCodeUnsupported, "write", "wrong access key"},
		{ipc.SyncCodeUnavailable, "", "try again"},
		{ipc.SyncCodeWrongKey, "", "not the recovery key of this storage"},
		{ipc.SyncCodeKeyExists, "", "enter that key"},
		{ipc.SyncCodeBusy, "", "Another sync"},
		{"", "", "CANARY daemon text"},
	} {
		got := syncFailureText(c.code, c.step, "CANARY daemon text")
		if !strings.Contains(got, c.want) {
			t.Errorf("code %q: %q has no %q", c.code, got, c.want)
		}
		// Once, and as details only below an advice.
		if strings.Count(got, "CANARY daemon text") != 1 || strings.Contains(got, "\nDetails: CANARY") != (c.code != "") {
			t.Errorf("code %q: %q does not show the daemon's text once", c.code, got)
		}
	}
	const overwrites, lost = "overwriting each other. Use another provider.", "did not give back what was written. Use another provider."
	for step, want := range map[string]string{
		"write": lost, "read": lost, "list": lost, "delete": lost,
		"refuse a second first write": overwrites, "refuse an old write": overwrites, "accept a current write": overwrites,
		"accept only one of 8 writes at the same time": overwrites,
	} {
		if got := syncFailureText(ipc.SyncCodeUnsuitable, step, ""); !strings.HasSuffix(got, want) {
			t.Errorf("unsuitable at %q: %q", step, got)
		}
	}
	if got := syncFailureText(ipc.SyncCodeUnsupported, "read", ""); strings.Contains(got, "access key") {
		t.Errorf("blamed the access key after the first request: %q", got)
	}
}

func TestSyncSetup_WarningAsksFirst(t *testing.T) {
	r := newSyncRig(t)
	r.test.Warning = "CANARY not encrypted"
	r.lines = append(r.lines, "n")

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	r.assertNoSetUp()
	assertSays(t, r.out.String(), "Warning: CANARY not encrypted", "Continue?")
	if syncShownKey.MatchString(r.out.String()) {
		t.Fatal("showed a key before the user agreed to continue")
	}

	r = newSyncRig(t)
	r.test.Warning = "CANARY not encrypted"
	r.lines = append(r.lines, "y")
	r.secrets = append(r.secrets, r.typedKeyEnd)
	if code := r.run(); code != 0 || countSent(r.sent, ipc.MsgSyncSetupReq) != 1 {
		t.Fatalf("\"y\" did not continue: exit %d, sent %v: %s", code, r.sent, r.errOut.String())
	}
}

// A secret pasted with CR LF leaves the LF for the next prompt, here a question:
// that empty line must not answer it.
func TestSyncSetup_WarningAfterAPastedSecret(t *testing.T) {
	for _, c := range []struct {
		name, answers string
		goesOn        bool
	}{
		{"yes", "y\r\n", true},
		{"yes after more empty lines", strings.Repeat("\n", 8) + "yes\n", true},
		{"no", "n\n", false},
		{"another word", "CANARY\ny\n", false},
		{"end of the input", "", false},
		{"ten empty answers", strings.Repeat("\n", 9) + "y\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSyncRig(t)
			r.test.Warning = "CANARY not encrypted"
			r.test.KeyExists = true
			in := strings.NewReader(syncTestAccess + "\r\n" + syncTestSecret + "\r\n" + c.answers)
			typeLine := syncLineFn
			syncLineFn = func() (string, error) {
				if len(r.lines) > 0 {
					return typeLine()
				}
				return readInputLine(in)
			}
			key := newTypedSyncKey(t)
			syncSecretFn = func() (string, error) {
				if slices.Contains(r.sent, ipc.MsgSyncTestReq) {
					return key, nil
				}
				return readHiddenLine(in)
			}

			if code := r.run(); code != 0 {
				t.Fatalf("exit %d: %s", code, r.errOut.String())
			}
			if sent := slices.Contains(r.sent, ipc.MsgSyncSetupReq); sent != c.goesOn {
				t.Fatalf("went on: %v, want %v\n%s", sent, c.goesOn, r.out.String())
			}
			if !c.goesOn {
				assertSays(t, r.out.String(), syncNotSaved)
			}
		})
	}
}

const syncKeepLine = "Keep your recovery key. Without it, nobody can open your saved sessions."

// syncKeepText is written out: the words decide whether a user keeps a key.
const syncKeepText = "KEEP the recovery key that was shown: the storage may already use it.\n" +
	"Run `quil sync setup` again, and enter this key when it asks for one.\n" +
	"Use the same endpoint, bucket and prefix.\n" +
	"If that set-up accepts this key, it is your recovery key: keep it for good.\n" +
	"Delete it only after a set-up of that same location has finished with another key.\n" +
	"Endpoint: https://s3.test.invalid\nBucket: TEST-bucket\nPrefix: quil\n"

// What the user reads about a new key when the set-up did not succeed decides
// whether they keep it.
func TestSyncSetup_WhatToDoWithTheNewKey(t *testing.T) {
	const keep, drop = "KEEP the recovery key", "is not in use. You can delete it."
	for _, c := range []struct {
		name  string
		setup ipc.SyncSetupRespPayload
		err   error
		want  string
	}{
		{"the storage may hold it", ipc.SyncSetupRespPayload{KeepKey: true, Error: "CANARY"}, nil, keep},
		{"the storage does not", ipc.SyncSetupRespPayload{Code: ipc.SyncCodeKeyExists, Error: "CANARY"}, nil, drop},
		{"no answer", ipc.SyncSetupRespPayload{}, errDaemonDidNotAnswer, keep},
		{"lost connection", ipc.SyncSetupRespPayload{}, errors.New("CANARY closed"), keep},
		{"never reached", ipc.SyncSetupRespPayload{}, notRunError{errors.New("CANARY dial")}, drop},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSyncRig(t)
			r.setup, r.setupErr = c.setup, c.err
			r.secrets = append(r.secrets, r.typedKeyEnd)

			if code := r.run(); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			got := r.errOut.String()
			assertSays(t, got, c.want)
			if c.want == keep {
				assertSays(t, got, syncKeepText)
			}
			other := keep
			if c.want == keep {
				other = drop
			}
			if strings.Contains(got, other) {
				t.Errorf("also said %q:\n%s", other, got)
			}
			if strings.Contains(r.out.String(), syncDone) {
				t.Error("claimed that sync is set up")
			}
		})
	}
}

func TestSync_StatusAndOff(t *testing.T) {
	r := newSyncRig(t)
	r.status = ipc.SyncStatusRespPayload{Enabled: true, SetUp: true,
		Endpoint: "https://s3.test.invalid", Bucket: "TEST-bucket", Prefix: "quil", Error: "CANARY error"}

	if code := runSyncCommand([]string{"quil", "sync", "status"}, &r.out, &r.errOut); code != 0 {
		t.Fatalf("status: exit %d: %s", code, r.errOut.String())
	}
	assertSays(t, r.out.String(), "Sync: on", "Endpoint: https://s3.test.invalid", "Bucket: TEST-bucket",
		"Prefix: quil", "Error: CANARY error")

	// A config the daemon cannot read does not say that sync is off.
	r.out.Reset()
	r.status = ipc.SyncStatusRespPayload{Error: "CANARY unreadable"}
	if code := runSyncCommand([]string{"quil", "sync", "status"}, &r.out, &r.errOut); code != 1 || r.out.Len() != 0 {
		t.Fatalf("status with an unreadable config: exit %d, printed %q", code, r.out.String())
	}

	if code := runSyncCommand([]string{"quil", "sync", "off"}, &r.out, &r.errOut); code != 0 {
		t.Fatalf("off: exit %d", code)
	}
	assertSays(t, r.out.String(), "Sync is off. The stored keys and the data on the storage stay.")
}

// newTypedSyncKey is a key made for the test, for a user to type.
func newTypedSyncKey(t *testing.T) string {
	t.Helper()
	k, err := syncformat.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return k.Reveal()
}

func countSent(sent []string, msgType string) int {
	n := 0
	for _, s := range sent {
		if s == msgType {
			n++
		}
	}
	return n
}

func TestSyncSetup_StoredValuesAreTheDefaults(t *testing.T) {
	status := ipc.SyncStatusRespPayload{Enabled: true, SetUp: true, Endpoint: "https://old.test.invalid",
		Region: "TEST-old-region", Bucket: "TEST-old-bucket", Prefix: "TEST/old"}
	const moved = "This is another storage location than before. What is in the old one stays there.\n" +
		"The old location needs its own recovery key. Keep its recovery key too:\n" +
		"once this set-up has finished, this PC keeps only the recovery key of the new location.\n"
	for _, c := range []struct {
		name  string
		lines []string
		want  [4]string
		moved bool
	}{
		{"Enter at every prompt", []string{"y", "", "", "", ""},
			[4]string{status.Endpoint, status.Region, status.Bucket, status.Prefix}, false},
		{"the same, written otherwise", []string{"y", status.Endpoint + "/", "-", "", "/TEST/old/"},
			[4]string{status.Endpoint + "/", "", status.Bucket, "/TEST/old/"}, false},
		{"another endpoint", []string{"y", "https://new.test.invalid", "", "", ""},
			[4]string{"https://new.test.invalid", status.Region, status.Bucket, status.Prefix}, true},
		{"another bucket", []string{"y", "", "", "TEST-new", ""},
			[4]string{status.Endpoint, status.Region, "TEST-new", status.Prefix}, true},
		{"another prefix", []string{"y", "", "", "", "TEST-new"},
			[4]string{status.Endpoint, status.Region, status.Bucket, "TEST-new"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSyncRig(t)
			r.status, r.lines = status, c.lines
			r.test.KeyExists = true
			r.secrets = append(r.secrets, r.typed(newTypedSyncKey(t)))

			if code := r.run(); code != 0 {
				t.Fatalf("exit %d: %s", code, r.errOut.String())
			}
			got := r.setupReq.SyncStorage
			if have := [4]string{got.Endpoint, got.Region, got.Bucket, got.Prefix}; have != c.want {
				t.Fatalf("sent %v, want %v", have, c.want)
			}
			// The keys are asked for again, never taken from before.
			if got.AccessKey != syncTestAccess || got.SecretKey != syncTestSecret {
				t.Fatal("the storage keys are not the typed ones")
			}
			if said := strings.Contains(r.out.String(), moved); said != c.moved {
				t.Fatalf("said %q: %v, want %v\n%s", moved, said, c.moved, r.out.String())
			}
		})
	}
}

func TestSyncSetup_AsksForTheKeyAgain(t *testing.T) {
	wrong := ipc.SyncSetupRespPayload{Code: ipc.SyncCodeWrongKey, Error: "CANARY"}
	for _, c := range []struct {
		name   string
		typed  []string // "" stands for a key made for the test
		setups []ipc.SyncSetupRespPayload
		code   int
		sent   int
	}{
		{"the storage refuses once", []string{"", ""}, []ipc.SyncSetupRespPayload{wrong, {}}, 0, 2},
		{"not a key, then a key", []string{"CANARY-typo", "CANARY-typo", ""}, nil, 0, 1},
		{"the third refusal ends it", []string{"", "", "", ""}, []ipc.SyncSetupRespPayload{wrong, wrong, wrong, {}}, 1, 3},
		{"three texts that are no key", []string{"CANARY-a", "CANARY-b", "CANARY-c", ""}, nil, 1, 0},
		{"both kinds count", []string{"CANARY-typo", "", "", ""}, []ipc.SyncSetupRespPayload{wrong, wrong, {}}, 1, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSyncRig(t)
			r.test.KeyExists = true
			r.setups = c.setups
			var last string
			for _, v := range c.typed {
				if v == "" {
					v = newTypedSyncKey(t)
				}
				last = v
				r.secrets = append(r.secrets, r.typed(v))
			}

			if code := r.run(); code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, r.errOut.String())
			}
			if n := countSent(r.sent, ipc.MsgSyncSetupReq); n != c.sent {
				t.Fatalf("%d set-ups sent, want %d", n, c.sent)
			}
			// The other values are asked for once.
			if n := strings.Count(r.out.String(), "Access key"); n != 1 || countSent(r.sent, ipc.MsgSyncTestReq) != 1 {
				t.Fatalf("asked for the access key %d times", n)
			}
			if c.code == 0 && r.setupReq.RecoveryKey != last {
				t.Fatal("the last typed key was not sent")
			}
			if c.code != 0 && (len(r.secrets) != 1 || strings.Contains(r.out.String(), syncDone)) {
				t.Fatalf("%d answers left, want 1: not exactly three tries", len(r.secrets))
			}
		})
	}
}

func TestSyncSetup_TerminalRestored(t *testing.T) {
	for name, last := range map[string]func(*syncRig) func() (string, error){
		"normal input": func(r *syncRig) func() (string, error) { return r.typedKeyEnd },
		"input error": func(*syncRig) func() (string, error) {
			return func() (string, error) { return "", errors.New("CANARY read failed") }
		},
		"panic": func(*syncRig) func() (string, error) {
			return func() (string, error) { panic("CANARY panic") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSyncRig(t)
			r.secrets = append(r.secrets, last(r))

			func() {
				defer func() { _ = recover() }()
				runSyncCommand([]string{"quil", "sync", "setup"}, &r.out, &r.errOut)
			}()
			if r.raw.Load() {
				t.Fatal("the terminal was left raw")
			}
		})
	}
}

// With the echo on, or with no way back from raw mode, nothing secret is read.
func TestSyncSetup_NoHiddenReadWithoutRawMode(t *testing.T) {
	r := newSyncRig(t)
	r.rawErr = errors.New("CANARY no raw mode")

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if len(r.secrets) != 2 || countSent(r.sent, ipc.MsgSyncTestReq) != 0 {
		t.Fatalf("read a secret: %d left, sent %v", len(r.secrets), r.sent)
	}
	assertSays(t, r.errOut.String(), "hide the input: CANARY no raw mode")
}

// The whole line: the main flow goes on here only because exitFn returns, and
// whatever it printed then would contradict the cancel.
const (
	syncCancelledNotInUse = "\nCancelled. Nothing was saved. The new key shown above, in this run, is not in use. You can delete it.\n"
	syncCancelledSending  = "\nCancelled. The daemon was still setting up.\n" + syncKeepText
)

// hookWriter runs a hook at the first write that holds mark.
type hookWriter struct {
	w    io.Writer
	mark string
	hook func()
}

func (h *hookWriter) Write(p []byte) (int, error) {
	n, err := h.w.Write(p)
	if h.hook != nil && strings.Contains(string(p), h.mark) {
		hook := h.hook
		h.hook = nil
		hook()
	}
	return n, err
}

func TestSyncSetup_CancelDuringTheConfirmation(t *testing.T) {
	r := newSyncRig(t)
	// The right characters, returned after the signal.
	r.secrets = append(r.secrets, func() (string, error) {
		r.interrupt()
		return r.typedKeyEnd()
	})

	r.run()
	r.assertNoSetUp()
	if got := r.errOut.String(); got != syncCancelledNotInUse {
		t.Fatalf("said %q", got)
	}
	if r.raw.Load() {
		t.Fatal("the terminal was left raw")
	}
	// The set-up stops at the answer: the claim before the request would stop
	// only the request.
	if strings.Contains(r.out.String(), "scrollback") {
		t.Fatalf("went on after the cancel:\n%s", r.out.String())
	}
}

// A hidden line that did not end with Enter is a cancel, signal or not.
func TestSyncSetup_HiddenInputWithoutEnterIsACancel(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append(r.secrets, func() (string, error) {
		v, _ := r.typedKeyEnd()
		return v, errNoEnter
	})

	r.run()
	r.assertNoSetUp()
	if got := r.errOut.String(); got != syncCancelledNotInUse {
		t.Fatalf("said %q", got)
	}
	select {
	case <-r.exited:
	default:
		t.Fatal("the command did not exit")
	}
}

func TestSyncSetup_CancelBeforeTheRequest(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append(r.secrets, r.typedKeyEnd)
	// Between the last answer and the request.
	out := &hookWriter{w: &r.out, mark: "scrollback", hook: r.interrupt}

	runSyncSetupInterruptible(out, &r.errOut)
	r.assertNoSetUp()
	if got := r.errOut.String(); got != syncCancelledNotInUse {
		t.Fatalf("said %q", got)
	}
}

func TestSyncSetup_CancelWhileSending(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append(r.secrets, r.typedKeyEnd)
	var said string
	r.onSetup = func() {
		r.interrupt()
		said = r.errOut.String()
	}

	r.run()
	if said != syncCancelledSending {
		t.Fatalf("said %q", said)
	}
}

func TestSyncSetup_NoHiddenReadAfterACancel(t *testing.T) {
	r := newSyncRig(t)
	r.afterLine = map[string]func(){" TEST-bucket": r.interrupt}

	r.run()
	if len(r.secrets) != 2 || r.raw.Load() {
		t.Fatalf("read a secret after the cancel: %d left", len(r.secrets))
	}
	if got := r.errOut.String(); got != "\nCancelled. Nothing was saved.\n" {
		t.Fatalf("said %q", got)
	}
}

// A signal that the handler has not taken yet stops the next step too.
func TestSyncCancel_PendingSignal(t *testing.T) {
	prevExit := exitFn
	exitFn = func(int) {}
	t.Cleanup(func() { exitFn = prevExit })
	signals := make(chan os.Signal, 1)
	var errOut bytes.Buffer
	c := &syncCancel{signals: signals, restore: func() {}, errOut: &errOut, note: "CANARY before"}
	signals <- os.Interrupt

	if c.setNote("CANARY after") {
		t.Fatal("went on with a cancel pending")
	}
	if got := errOut.String(); got != "\nCancelled. CANARY before\n" {
		t.Fatalf("said %q", got)
	}
}

func TestSyncSetup_EmptyKeyAnswers(t *testing.T) {
	for _, c := range []struct {
		name      string
		keyExists bool
		empty     int
		code      int
	}{
		{"existing key after nine", true, 9, 0},
		{"existing key, ten", true, 10, 1},
		{"confirmation after nine", false, 9, 0},
		{"confirmation, ten", false, 10, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSyncRig(t)
			r.test.KeyExists = c.keyExists
			for range c.empty {
				r.secrets = append(r.secrets, r.typed(""))
			}
			if c.keyExists {
				r.secrets = append(r.secrets, r.typed(newTypedSyncKey(t)))
			} else {
				// Two wrong ones after them: the empty answers used no try.
				r.secrets = append(r.secrets, r.typed("wrong1"), r.typed("wrong2"), r.typedKeyEnd)
			}

			if code := r.run(); code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, r.errOut.String())
			}
			if c.code != 0 {
				r.assertNoSetUp()
				assertSays(t, r.errOut.String(), "10 empty answers in a row")
			}
		})
	}
}

func TestSyncSetup_StoredValuesFromAHandEditedConfig(t *testing.T) {
	r := newSyncRig(t)
	r.status = ipc.SyncStatusRespPayload{Enabled: true, Endpoint: "https://old.test.invalid/",
		Bucket: "TEST\x1b[2Jbucket", Prefix: " TEST/old/ ", Error: "CANARY\x1b[31m error"}
	// A new bucket has to be typed, the others are kept.
	r.lines = []string{"y", "", "", "TEST-new", ""}
	r.test.KeyExists = true
	r.secrets = append(r.secrets, r.typed(newTypedSyncKey(t)))

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	out := r.out.String()
	if strings.Contains(out, "\x1b") {
		t.Fatalf("a control character reached the terminal:\n%q", out)
	}
	assertSays(t, out, "Sync is on, but its stored keys cannot be used", "Note: CANARY[31m error", "Bucket: ")
	if strings.Contains(out, "Sync is already set up") || strings.Contains(out, "Bucket [") {
		t.Fatalf("claimed a set-up, or offered the value that cannot be shown:\n%s", out)
	}

	// The same place written by hand is not another one.
	r = newSyncRig(t)
	r.status = ipc.SyncStatusRespPayload{SetUp: true, Endpoint: "https://old.test.invalid/", Bucket: " TEST-bucket ", Prefix: "/TEST/old/"}
	r.lines = []string{"y", "https://old.test.invalid", "", "TEST-bucket", "TEST/old"}
	r.test.KeyExists = true
	r.secrets = append(r.secrets, r.typed(newTypedSyncKey(t)))
	if code := r.run(); code != 0 || strings.Contains(r.out.String(), "another storage location") {
		t.Fatalf("exit %d:\n%s", code, r.out.String())
	}
}

// A pasted "access\r\n" leaves the LF for the next prompt: it must not answer it.
func TestSyncSetup_PastedCRLF(t *testing.T) {
	r := newSyncRig(t)
	r.test.KeyExists = true
	key := newTypedSyncKey(t)
	in := strings.NewReader(syncTestAccess + "\r\n" + syncTestSecret + "\r\n" + key + "\r\n")
	syncSecretFn = func() (string, error) { return readHiddenLine(in) }

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	got := r.setupReq
	if got.AccessKey != syncTestAccess || got.SecretKey != syncTestSecret || got.RecoveryKey != key {
		t.Fatalf("sent access %q, secret %q", got.AccessKey, got.SecretKey)
	}
}

func TestReadHiddenLine(t *testing.T) {
	for _, c := range []struct {
		in, want string
		err      error
	}{
		{"CANARY\r", "CANARY", nil},
		{"CANARY\n", "CANARY", nil},
		{"CANARX\x7fY\x08Y\r", "CANARY", nil},
		{"typo\x15CANARY\r", "CANARY", nil},
		{"\u00e9x\x7f\r", "\u00e9", nil},
		// What was typed is not a value without Enter.
		{"CANARY", "", errNoEnter},
		{"CANARY\x03\r", "", errNoEnter},
		{"CANARY\x04\r", "", errNoEnter},
		{"CANARY\x1a\r", "", errNoEnter},
		{"CANARY\x1c\r", "", errNoEnter},
	} {
		got, err := readHiddenLine(strings.NewReader(c.in))
		if got != c.want || !errors.Is(err, c.err) {
			t.Errorf("%q: got %q, %v", c.in, got, err)
		}
	}
}

// The next answer may be hidden input, so a line read must leave it unread.
func TestReadInputLine_LeavesTheRest(t *testing.T) {
	in := strings.NewReader("TEST-bucket\r\nCANARY-SECRET\n")
	got, err := readInputLine(in)
	if err != nil || got != "TEST-bucket" {
		t.Fatalf("got %q, %v", got, err)
	}
	rest, _ := io.ReadAll(in)
	if string(rest) != "CANARY-SECRET\n" {
		t.Fatalf("left %q", rest)
	}
	if _, err := readInputLine(strings.NewReader("")); !errors.Is(err, io.EOF) {
		t.Fatalf("an ended input: %v", err)
	}
}
