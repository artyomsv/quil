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

	sent      []string
	tested    ipc.SyncTestReqPayload
	setupReq  ipc.SyncSetupReqPayload
	note      string
	noteAtReq string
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
	syncLineFn = func() (string, error) {
		if len(r.lines) == 0 {
			return "", io.EOF
		}
		v := r.lines[0]
		r.lines = r.lines[1:]
		return v, nil
	}
	syncSecretFn = func() (string, error) {
		if len(r.secrets) == 0 {
			return "", io.EOF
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
		r.noteAtReq = r.note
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

func (r *syncRig) run() int {
	return runSyncSetup(&r.out, &r.errOut, func(s string) { r.note = s })
}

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
		"scrollback", "Sync is set up. This preview does not save sessions yet.")
	// Stopping now can leave the key on the storage.
	assertSays(t, r.noteAtReq, "KEEP the recovery key")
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
	assertSays(t, r.errOut.String(), "Nothing was saved.", "not in use")
	// What Ctrl+C would print at the confirmation.
	assertSays(t, r.note, "not in use")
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
	r.test = ipc.SyncTestRespPayload{FailedStep: "write", Code: ipc.SyncCodeClock, Error: "CANARY daemon text"}

	if code := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	r.assertNoSetUp()
	got := r.errOut.String()
	assertSays(t, got, "This storage cannot be used: write\n", "Correct the clock of this PC")
	if strings.Contains(got, "CANARY daemon text") {
		t.Errorf("printed the daemon's text although the code says what to do:\n%s", got)
	}
}

func TestSyncFailureText(t *testing.T) {
	for _, c := range []struct{ code, step, want string }{
		{ipc.SyncCodeDenied, "", "Check the access key"},
		{ipc.SyncCodeNoBucket, "", "bucket does not exist"},
		{ipc.SyncCodeUnsuitable, "", "overwriting each other. Use another provider"},
		{ipc.SyncCodeUnsupported, "write", "wrong access key"},
		{ipc.SyncCodeUnavailable, "", "try again"},
		{ipc.SyncCodeWrongKey, "", "not the recovery key of this storage"},
		{ipc.SyncCodeKeyExists, "", "enter that key"},
		{ipc.SyncCodeBusy, "", "Another sync"},
		{"", "", "CANARY daemon text"},
	} {
		if got := syncFailureText(c.code, c.step, "CANARY daemon text"); !strings.Contains(got, c.want) {
			t.Errorf("code %q: %q has no %q", c.code, got, c.want)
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
}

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
	assertSays(t, r.out.String(), "Saving stops. The stored data and the keys stay.")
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
	const moved = "This is another storage location."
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

// stubTerminal stands in for the terminal's state calls and Ctrl+C. It returns
// the number of restores so far, and the channel that carries the signals.
func stubTerminal(t *testing.T) (restored func() int, signals chan os.Signal) {
	t.Helper()
	prevSignals, prevGet, prevRestore := syncSignalsFn, termGetStateFn, termRestoreFn
	t.Cleanup(func() { syncSignalsFn, termGetStateFn, termRestoreFn = prevSignals, prevGet, prevRestore })
	signals = make(chan os.Signal, 1)
	syncSignalsFn = func() (<-chan os.Signal, func()) { return signals, func() {} }
	saved := &term.State{}
	termGetStateFn = func() (*term.State, error) { return saved, nil }
	var n atomic.Int32
	termRestoreFn = func(s *term.State) error {
		if s != saved {
			t.Error("restored another state than the one that was taken")
		}
		n.Add(1)
		return nil
	}
	return func() int { return int(n.Load()) }, signals
}

func TestSyncSetup_TerminalRestoredAfterInput(t *testing.T) {
	for name, last := range map[string]func(*syncRig) func() (string, error){
		"normal input": func(r *syncRig) func() (string, error) { return r.typedKeyEnd },
		"input error": func(*syncRig) func() (string, error) {
			return func() (string, error) { return "", errors.New("CANARY read failed") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSyncRig(t)
			restored, _ := stubTerminal(t)
			r.secrets = append(r.secrets, last(r))

			runSyncCommand([]string{"quil", "sync", "setup"}, &r.out, &r.errOut)
			if restored() != 1 {
				t.Fatalf("restored %d times, want 1", restored())
			}
		})
	}
}

func TestSyncSetup_CtrlCRestoresTheTerminal(t *testing.T) {
	r := newSyncRig(t)
	restored, signals := stubTerminal(t)
	exited := make(chan int, 1)
	prevExit := exitFn
	exitFn = func(c int) { exited <- c }
	t.Cleanup(func() { exitFn = prevExit })
	// Ctrl+C while the confirmation of a new key is read.
	r.secrets = append(r.secrets, func() (string, error) {
		signals <- os.Interrupt
		select {
		case code := <-exited:
			// Before this returns: the restore at the end has not run yet.
			if code != 1 || restored() != 1 {
				t.Errorf("exit %d after %d restores, want 1 after 1", code, restored())
			}
		case <-time.After(10 * time.Second):
			t.Error("Ctrl+C did not end the command")
		}
		return "", io.EOF
	})

	runSyncCommand([]string{"quil", "sync", "setup"}, &r.out, &r.errOut)
	assertSays(t, r.errOut.String(), "Cancelled. Nothing was saved.", "is not in use")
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
