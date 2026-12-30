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
	off    ipc.SyncOffRespPayload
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
	prevInPane := syncInPaneFn
	t.Cleanup(func() { syncInPaneFn = prevInPane })
	syncInPaneFn = func() bool { return false }
	syncRequestFn = r.request
	syncIsTerminalFn = func(*os.File) bool { return true }
	r.signals, r.exited = make(chan os.Signal, 1), make(chan int, 8)
	prevSignals, prevGet, prevRestore, prevRaw, prevExit, prevMarks := syncSignalsFn, termGetStateFn, termRestoreFn, termHideFn, exitFn, syncMarksPasteFn
	t.Cleanup(func() {
		syncSignalsFn, termGetStateFn, termRestoreFn, termHideFn, exitFn, syncMarksPasteFn = prevSignals, prevGet, prevRestore, prevRaw, prevExit, prevMarks
	})
	syncMarksPasteFn = func() bool { return false }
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
		return reply(r.t, ipc.MsgSyncOffResp, r.off), nil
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
	r.status = ipc.SyncStatusRespPayload{Enabled: true, SetUp: true, Endpoint: "https://old.test.invalid", Bucket: "TEST-old-bucket"}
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

// The user decides about a connection without encryption before anything goes to
// the storage, and before the keys are typed.
func TestSyncSetup_PlainHTTPAsksFirst(t *testing.T) {
	for _, c := range []struct {
		name, answer string
		goesOn       bool
	}{{"no", "n", false}, {"Enter", "", false}, {"yes", "y", true}} {
		t.Run(c.name, func(t *testing.T) {
			r := newSyncRig(t)
			r.lines = append([]string{"http://127.0.0.1:9000/", c.answer}, r.lines[1:]...)
			r.secrets = append(r.secrets, r.typedKeyEnd)

			if code := r.run(); code != 0 {
				t.Fatalf("exit %d: %s", code, r.errOut.String())
			}
			assertSays(t, r.out.String(), "Warning: the connection to the storage is not encrypted.\nContinue? [y/N]: ")
			if c.goesOn {
				if countSent(r.sent, ipc.MsgSyncSetupReq) != 1 {
					t.Fatalf("\"y\" did not continue: sent %v", r.sent)
				}
				return
			}
			if want := []string{ipc.MsgSyncStatusReq}; !slices.Equal(r.sent, want) {
				t.Fatalf("sent %v, want %v", r.sent, want)
			}
			if len(r.secrets) != 3 {
				t.Fatal("asked for a key before the user agreed")
			}
			assertSays(t, r.out.String(), syncNotSaved)
		})
	}
}

func TestSyncSetup_RefusesABadEndpointAtOnce(t *testing.T) {
	for _, endpoint := range []string{"http://TEST-host.invalid", "TEST-host", ""} {
		r := newSyncRig(t)
		r.lines[0] = endpoint
		if code := r.run(); code != 1 {
			t.Fatalf("%q: exit %d, want 1", endpoint, code)
		}
		if countSent(r.sent, ipc.MsgSyncTestReq) != 0 || len(r.secrets) != 2 {
			t.Errorf("%q: went on, sent %v", endpoint, r.sent)
		}
		assertSays(t, r.errOut.String(), "http", syncNotSaved)
	}
}

// What the daemon could not clean up is told and changes nothing else.
func TestSyncSetup_ShowsTheDaemonsWarnings(t *testing.T) {
	for _, failed := range []bool{false, true} {
		r := newSyncRig(t)
		r.test.Warning = "CANARY\x1b[31m test"
		r.setup.Warning = "CANARY\x1b[31m set-up"
		want := 0
		if failed {
			r.setup.Error, want = "CANARY failure", 1
		}
		r.secrets = append(r.secrets, r.typedKeyEnd)
		if code := r.run(); code != want {
			t.Fatalf("exit %d, want %d: %s", code, want, r.errOut.String())
		}
		assertSays(t, r.out.String(), "Warning: CANARY[31m test.\n", "Warning: CANARY[31m set-up.\n")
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
		{"no result in time", ipc.SyncSetupRespPayload{Code: ipc.SyncCodeNoResult, Error: "CANARY"}, nil, keep},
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

// A daemon whose disk hangs cannot say how it ended, so the command must not.
func TestSync_NoResultClaimsNothing(t *testing.T) {
	r := newSyncRig(t)
	r.setup = ipc.SyncSetupRespPayload{Code: ipc.SyncCodeNoResult, Error: "CANARY", KeepKey: true}
	r.secrets = append(r.secrets, r.typedKeyEnd)
	if code := r.run(); code != 1 {
		t.Errorf("setup: exit %d, want 1", code)
	}
	assertSays(t, r.errOut.String(), "CANARY", syncUnknownResult)
	if strings.Contains(r.errOut.String(), "Sync was not set up") {
		t.Errorf("claims a failure:\n%s", r.errOut.String())
	}

	r.errOut.Reset()
	r.off = ipc.SyncOffRespPayload{Code: ipc.SyncCodeNoResult, Error: "CANARY"}
	if code := runSyncCommand([]string{"quil", "sync", "off"}, &r.out, &r.errOut); code != 1 {
		t.Errorf("off: exit %d, want 1", code)
	}
	assertSays(t, r.errOut.String(), "CANARY", syncOffUnknown)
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
				assertSays(t, r.errOut.String(), "no usable answer in 10 tries")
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

// Pasted with the line break of the copied text: each paste answers its own
// prompt, and what is left of it does not answer the next one.
func TestSyncSetup_PastedCRLF(t *testing.T) {
	r := newSyncRig(t)
	r.test.KeyExists = true
	key := newTypedSyncKey(t)
	in, terminal := io.Pipe()
	t.Cleanup(func() { terminal.Close() })
	hidden := &hiddenInput{r: in, quiet: 300 * time.Millisecond}
	pastes := []string{syncTestAccess + "\r\n", syncTestSecret + "\r\n", key[:40] + "\r\n" + key[40:] + "\r\n"}
	syncSecretFn = func() (string, error) {
		if len(pastes) == 0 {
			return "", errors.New("CANARY asked once more")
		}
		next := pastes[0]
		pastes = pastes[1:]
		go io.WriteString(terminal, next)
		return hidden.readLine()
	}

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	got := r.setupReq
	if got.AccessKey != syncTestAccess || got.SecretKey != syncTestSecret {
		t.Fatalf("sent access %q, secret %q", got.AccessKey, got.SecretKey)
	}
	if strings.Join(strings.Fields(got.RecoveryKey), "") != key {
		t.Fatal("the key of two lines was not sent whole")
	}
}

// Both keys pasted at the first prompt: neither is used, and none of it answers
// the second one.
func TestSyncSetup_SeveralLinesAreNoStorageKey(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append([]func() (string, error){r.typed(syncTestAccess + "\n" + syncTestSecret)}, r.secrets...)
	r.secrets = append(r.secrets, r.typedKeyEnd)

	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	if got := r.setupReq; got.AccessKey != syncTestAccess || got.SecretKey != syncTestSecret {
		t.Fatalf("sent access %q, secret %q", got.AccessKey, got.SecretKey)
	}
	assertSays(t, r.out.String(), "That was more than one line")
}

// A prompt is on the screen only while the echo is off.
func TestSyncSetup_HiddenPromptsComeAfterTheEchoIsOff(t *testing.T) {
	r := newSyncRig(t)
	r.secrets = append(r.secrets, r.typedKeyEnd)
	prompts := 0
	out := writerFunc(func(p []byte) (int, error) {
		if hidden := strings.Contains(string(p), "(input is hidden): "); hidden {
			prompts++
			if !r.raw.Load() {
				t.Errorf("printed %q while the terminal echoes", p)
			}
		} else if r.raw.Load() && strings.Contains(string(p), "\n") {
			t.Errorf("printed the line %q in raw mode", p)
		}
		return r.out.Write(p)
	})
	if code := runSyncSetupInterruptible(out, &r.errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	if prompts != 3 {
		t.Errorf("%d hidden prompts, want 3", prompts)
	}

	// Without a way to hide the input there is no prompt to answer.
	r = newSyncRig(t)
	r.rawErr = errors.New("CANARY no raw mode")
	if r.run(); strings.Contains(r.out.String(), "Access key") {
		t.Error("asked for a key with the echo on")
	}
}

// The marks are turned off again on every path, or the shell gets them.
func TestSyncSetup_PasteMarksEndWithTheAnswer(t *testing.T) {
	for name, last := range map[string]func(*syncRig) func() (string, error){
		"an answer": func(r *syncRig) func() (string, error) { return r.typedKeyEnd },
		"a cancel": func(r *syncRig) func() (string, error) {
			return func() (string, error) { return "", errNoEnter }
		},
		"a signal": func(r *syncRig) func() (string, error) {
			return func() (string, error) { r.interrupt(); return "", errNoEnter }
		},
		"an error": func(*syncRig) func() (string, error) {
			return func() (string, error) { return "", errors.New("CANARY read failed") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSyncRig(t)
			syncMarksPasteFn = func() bool { return true }
			r.secrets = append(r.secrets, last(r))
			r.run()
			out := r.out.String()
			if on, off := strings.Count(out, syncPasteOn), strings.Count(out, syncPasteOff); on != 3 || off != 3 {
				t.Errorf("turned on %d times and off %d times, want 3", on, off)
			}
			if strings.LastIndex(out, syncPasteOff) < strings.LastIndex(out, syncPasteOn) {
				t.Error("the marks stay on")
			}
		})
	}
}

// With no location to compare, the command does not claim that it is the same.
func TestSyncSetup_UnknownOldLocation(t *testing.T) {
	r := newSyncRig(t)
	r.status = ipc.SyncStatusRespPayload{Enabled: true, Error: "CANARY no valid storage"}
	r.lines = append([]string{"y"}, r.lines...)
	r.secrets = append(r.secrets, r.typedKeyEnd)
	if code := r.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, r.errOut.String())
	}
	out := r.out.String()
	assertSays(t, out, "Sync is on, but its stored keys cannot be used.\n",
		"Quil cannot tell which storage location was set up before.\n"+
			"If you now choose another one, keep the recovery key of the old location too:\n")
	if strings.Contains(out, "(endpoint") || strings.Contains(out, "another storage location than before") {
		t.Errorf("named a location it does not know:\n%s", out)
	}
}

func TestHiddenInput(t *testing.T) {
	accented := string(rune(0xE9))
	for _, c := range []struct {
		in, want string
		err      error
	}{
		{"CANARY\r", "CANARY", nil},
		{"CANARY\n", "CANARY", nil},
		{"CANARX\x7fY\x08Y\r", "CANARY", nil},
		{"typo\x15CANARY\r", "CANARY", nil},
		{accented + "x\x7f\r", accented, nil},
		// What was typed is not a value without Enter.
		{"CANARY", "", errNoEnter},
		{"CANARY\x03\r", "", errNoEnter},
		{"CANARY\x04\r", "", errNoEnter},
		{"CANARY\x1a\r", "", errNoEnter},
		{"CANARY\x1c\r", "", errNoEnter},
		// One paste is one answer.
		{"CANARY\r\n", "CANARY", nil},
		{"CANARY\r\nTEST\r\n", "CANARY\nTEST", nil},
		{"CANARY\nTEST", "", errNoEnter},
		{"CANARY\r\n\x03", "", errNoEnter},
		// With the marks of a paste.
		{"\x1b[200~CANARY\x1b[201~\r", "CANARY", nil},
		{"\x1b[200~CANARY\r\nTEST\x1b[201~\r", "CANARY\nTEST", nil},
		{"\x1b[200~CANARY\r\n\x1b[201~", "CANARY", nil},
		{"\x1b[200~CANARY\x03", "", errNoEnter},
		// Arrow keys, a function key and Escape alone.
		{"CAN\x1b[A\x1b[1;5CARY\x1bOP\x1b\r", "CANARY", nil},
	} {
		h := &hiddenInput{r: strings.NewReader(c.in), quiet: time.Minute}
		if got, err := h.readLine(); got != c.want || !errors.Is(err, c.err) {
			t.Errorf("%q: got %q, %v", c.in, got, err)
		}
	}
}

// One typed Enter is enough, and the read that waits then serves the next prompt.
func TestHiddenInput_OneEnterEndsATypedAnswer(t *testing.T) {
	in, terminal := io.Pipe()
	defer terminal.Close()
	h := &hiddenInput{r: in, quiet: 20 * time.Millisecond}
	for _, want := range []string{"CANARY-A", "CANARY-B"} {
		type answer struct {
			text string
			err  error
		}
		got := make(chan answer, 1)
		go func() {
			text, err := h.readLine()
			got <- answer{text, err}
		}()
		io.WriteString(terminal, want+"\r")
		select {
		case a := <-got:
			if a.text != want || a.err != nil {
				t.Fatalf("got %q, %v; want %q", a.text, a.err, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("one Enter did not end the answer")
		}
	}
}

// Inside a marked paste no pause ends the answer.
func TestHiddenInput_AMarkedPasteHasNoTimeLimit(t *testing.T) {
	in, terminal := io.Pipe()
	defer terminal.Close()
	h := &hiddenInput{r: in, quiet: time.Millisecond}
	go func() {
		io.WriteString(terminal, "\x1b[200~CANARY\r\n")
		time.Sleep(100 * time.Millisecond)
		io.WriteString(terminal, "TEST\x1b[201~\r")
	}()
	if got, err := h.readLine(); got != "CANARY\nTEST" || err != nil {
		t.Fatalf("got %q, %v", got, err)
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

// A change that the disk did not confirm is no plain success, and no failure
// either: it is in use, and a set-up's key is the storage's key.
func TestSync_NotDurable(t *testing.T) {
	never := []string{"Sync was not set up", syncNotSaved, "not in use", syncDone, "It is not known",
		"Sync is off. The stored keys"}
	check := func(t *testing.T, r *syncRig, code int, want ...string) {
		t.Helper()
		if code != 1 {
			t.Errorf("exit %d, want 1", code)
		}
		assertSays(t, r.errOut.String(), want...)
		for _, text := range never {
			if strings.Contains(r.out.String()+r.errOut.String(), text) {
				t.Errorf("said %q:\n%s%s", text, r.out.String(), r.errOut.String())
			}
		}
	}
	const place = "Endpoint: https://s3.test.invalid\nBucket: TEST-bucket\nPrefix: quil"
	t.Run("off", func(t *testing.T) {
		r := newSyncRig(t)
		r.off = ipc.SyncOffRespPayload{Code: ipc.SyncCodeNotDurable, Error: "CANARY"}
		code := runSyncCommand([]string{"quil", "sync", "off"}, &r.out, &r.errOut)
		check(t, r, code, "Sync is off now, but this disk did not confirm the change.", "could be on again",
			"`quil sync off` again", "each time")
	})
	t.Run("new key", func(t *testing.T) {
		r := newSyncRig(t)
		r.setup = ipc.SyncSetupRespPayload{Code: ipc.SyncCodeNotDurable, Error: "CANARY", KeepKey: true, Warning: "CANARY left"}
		r.secrets = append(r.secrets, r.typedKeyEnd)
		check(t, r, r.run(), "Sync is set up now, but this disk did not confirm the change.",
			"KEEP the recovery key that was shown, for good", "each time", place)
		assertSays(t, r.out.String(), "Warning: CANARY left.")
	})
	t.Run("existing key", func(t *testing.T) {
		r := newSyncRig(t)
		key, err := syncformat.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		r.test.KeyExists = true
		r.setup = ipc.SyncSetupRespPayload{Code: ipc.SyncCodeNotDurable, Error: "CANARY"}
		r.secrets = append(r.secrets, r.typed(key.Reveal()))
		check(t, r, r.run(), "Sync is set up now, but this disk did not confirm the change.", syncKeepYourKey, "each time", place)
		if strings.Contains(r.errOut.String(), "key that was shown") {
			t.Errorf("speaks of a key that was not shown:\n%s", r.errOut.String())
		}
	})
}
