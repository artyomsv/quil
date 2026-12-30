package daemon

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/clientauth"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/objstore"
	"github.com/artyomsv/quil/internal/syncsecret"
)

// watchSyncSteps calls seen after each step of a save, with what a daemon that
// starts right then finds: a kill leaves exactly these files behind.
func watchSyncSteps(seen func(step string, st ipc.SyncStatusRespPayload)) {
	save, mutate := saveSecretsFn, mutateConfigFn
	saveSecretsFn = func(dir string, s syncsecret.Secrets, others []syncsecret.Secrets) error {
		err := save(dir, s, others)
		seen("secrets", syncStatus())
		return err
	}
	mutateConfigFn = func(path string, fn func(*config.Config)) error {
		err := mutate(path, fn)
		seen("config", syncStatus())
		return err
	}
}

// A kill at any point of a set-up leaves the old one or the new one working.
func TestSyncSetup_KilledAtAnyPoint(t *testing.T) {
	r := newSyncRig(t)
	a, b := syncStorageAt("a"), syncStorageAt("b")
	b.AccessKey, b.SecretKey = "CANARY-ACCESS-B", "CANARY-SECRET-B"
	var got []string
	watchSyncSteps(func(step string, st ipc.SyncStatusRespPayload) {
		switch {
		case st.Error != "":
			step += ": " + st.Error
		case st.SetUp:
			step += ": " + st.Endpoint
		default:
			step += ": not set up"
		}
		got = append(got, step)
	})
	for _, c := range []struct {
		name string
		s    ipc.SyncStorage
		want []string
	}{
		{"first", a, []string{"secrets: not set up", "config: " + a.Endpoint}},
		{"other storage", b, []string{"secrets: " + a.Endpoint, "config: " + b.Endpoint, "secrets: " + b.Endpoint}},
	} {
		got = nil
		if resp := r.setup(t, c.s, newSyncKey(t).Reveal(), true); resp.Error != "" {
			t.Fatalf("%s: setup = %+v", c.name, resp)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	secrets, _ := syncFiles(t)
	if strings.Contains(string(secrets), syncTestSecret) {
		t.Error("the keys of the first storage are still in the file")
	}
}

func TestSyncSetup_KilledWhileTheKeysChange(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	key := newSyncKey(t)
	if got := r.setup(t, s, key.Reveal(), true); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}
	steps := 0
	watchSyncSteps(func(step string, st ipc.SyncStatusRespPayload) {
		steps++
		if !st.SetUp || st.Error != "" {
			t.Errorf("after %s: %+v", step, st)
		}
	})
	s.SecretKey = "CANARY-SECRET-NEW"
	if got := r.setup(t, s, key.Reveal(), false); got.Error != "" {
		t.Fatalf("setup with a new key = %+v", got)
	}
	if steps != 2 {
		t.Errorf("%d steps, want 2", steps)
	}
	if got, err := loadSyncSecrets(loadSyncConfig(t)); err != nil || got.SecretKey != s.SecretKey {
		t.Errorf("the new key is not the one in use: %v", err)
	}
}

// The old keys go only once the new config is saved; when that clean-up fails,
// the set-up has still succeeded.
func TestSyncSetup_OldKeysThatStayAreNoFailure(t *testing.T) {
	r := newSyncRig(t)
	if got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup A = %+v", got)
	}
	saveSecretsFn = func(dir string, s syncsecret.Secrets, others []syncsecret.Secrets) error {
		if others == nil {
			return errors.New("TEST-cleanup-failure")
		}
		return syncsecret.Save(dir, s, others)
	}
	b := syncStorageAt("b")
	if got := r.setup(t, b, newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup B = %+v", got)
	}
	if st := r.status(t); !st.SetUp || st.Endpoint != b.Endpoint {
		t.Errorf("status = %+v", st)
	}
}

// writeUnconfirmed changes config.toml as a disk does that confirms nothing.
func writeUnconfirmed(path string, fn func(*config.Config)) error {
	if err := config.Mutate(path, fn); err != nil {
		return err
	}
	return config.ErrNotConfirmed
}

// While the disk has not confirmed a new config, a power cut can bring back any
// one from before, so the keys of each must still be there: also after a second
// set-up of the same storage, and after one of a third storage. The first
// confirmed config ends that.
func TestSyncSetup_OtherKeysStayUntilTheDiskHasTheConfig(t *testing.T) {
	r := newSyncRig(t)
	if got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup A = %+v", got)
	}
	configs := []config.SyncConfig{loadSyncConfig(t)}
	keyB, keyC := newSyncKey(t).Reveal(), newSyncKey(t).Reveal()
	mutateConfigFn = writeUnconfirmed
	for _, step := range []struct {
		at, key string
		create  bool
	}{{"b", keyB, true}, {"b", keyB, false}, {"c", keyC, true}} {
		s := syncStorageAt(step.at)
		got := r.setup(t, s, step.key, step.create)
		want := ipc.SyncSetupRespPayload{Code: ipc.SyncCodeNotDurable, Error: config.ErrNotConfirmed.Error(), KeepKey: step.create}
		if got != want {
			t.Fatalf("setup %s = %+v, want %+v", step.at, got, want)
		}
		if st := r.status(t); !st.SetUp || !st.Enabled || st.Endpoint != s.Endpoint {
			t.Errorf("status after %s = %+v", step.at, st)
		}
		configs = append(configs, loadSyncConfig(t))
		for _, c := range configs {
			if _, err := loadSyncSecrets(c); err != nil {
				t.Errorf("after %s: no keys for %s: %v", step.at, c.Endpoint, err)
			}
		}
	}
	mutateConfigFn = config.MutateDurable
	if got := r.setup(t, syncStorageAt("c"), keyC, false); got.Error != "" {
		t.Fatalf("confirmed setup = %+v", got)
	}
	for _, c := range configs {
		_, err := loadSyncSecrets(c)
		if current := c.Endpoint == syncStorageAt("c").Endpoint; (err == nil) != current {
			t.Errorf("after the confirmed set-up, %s: %v", c.Endpoint, err)
		}
	}
}

// Off says what is known: the setting is written, and may not stay.
func TestSyncOff_TellsWhenTheDiskDidNotConfirm(t *testing.T) {
	r := newSyncRig(t)
	off := func() ipc.SyncOffRespPayload {
		t.Helper()
		return decodeInto[ipc.SyncOffRespPayload](t, roundTrip(t, r.c, ipc.MsgSyncOffReq, ipc.MsgSyncOffResp, struct{}{}))
	}
	if got := off(); got != (ipc.SyncOffRespPayload{}) {
		t.Errorf("off = %+v", got)
	}
	mutateConfigFn = writeUnconfirmed
	want := ipc.SyncOffRespPayload{Code: ipc.SyncCodeNotDurable, Error: config.ErrNotConfirmed.Error()}
	if got := off(); got != want {
		t.Errorf("off on a disk that does not confirm = %+v, want %+v", got, want)
	}
}

// Both changes of [sync] that a user is told are done wait for the disk.
func TestSync_ConfigIsSavedDurably(t *testing.T) {
	if reflect.ValueOf(mutateConfigFn).Pointer() != reflect.ValueOf(config.MutateDurable).Pointer() {
		t.Error("the set-up and off do not use config.MutateDurable")
	}
}

func stopInBackground(d *Daemon) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Stop()
	}()
	return done
}

func wantClosed(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(20 * time.Second):
		t.Fatal(what)
	}
}

func TestStop_WaitsForAStartedSyncSave(t *testing.T) {
	r := newSyncRig(t)
	saving, release := make(chan struct{}), make(chan struct{})
	mutateConfigFn = func(path string, fn func(*config.Config)) error {
		close(saving)
		<-release
		return config.Mutate(path, fn)
	}
	s := syncStorageAt("a")
	sendWithID(t, r.c, ipc.MsgSyncSetupReq, "setup",
		ipc.SyncSetupReqPayload{SyncStorage: s, RecoveryKey: newSyncKey(t).Reveal(), CreateKey: true})
	wantClosed(t, "the set-up never reached the save", saving)
	stopped := stopInBackground(r.h.d)
	select {
	case <-stopped:
		t.Error("Stop returned in the middle of a save")
	case <-time.After(syncStopWait + 300*time.Millisecond): // past the wait for the network
	}
	close(release)
	wantClosed(t, "Stop did not return after the save", stopped)
	if st := syncStatus(); !st.SetUp || !st.Enabled {
		t.Errorf("after Stop: %+v", st)
	}
}

// A disk that hangs in the middle of a change from storage A to B: Stop ends in
// time all the same, and the daemon that starts then finds A working.
func TestStop_DoesNotWaitForAStuckDisk(t *testing.T) {
	r := newSyncRig(t)
	a := syncStorageAt("a")
	if got := r.setup(t, a, newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup A = %+v", got)
	}
	saving, release := make(chan struct{}), make(chan struct{})
	mutateConfigFn = func(string, func(*config.Config)) error {
		close(saving)
		<-release
		return errors.New("TEST-stuck-disk")
	}
	defer waitSyncEnd(r.h.d) // before the seams are put back
	defer close(release)
	sendWithID(t, r.c, ipc.MsgSyncSetupReq, "setup",
		ipc.SyncSetupReqPayload{SyncStorage: syncStorageAt("b"), RecoveryKey: newSyncKey(t).Reveal(), CreateKey: true})
	wantClosed(t, "the set-up never reached the save", saving)
	start := time.Now()
	wantClosed(t, "Stop did not return", stopInBackground(r.h.d))
	if took := time.Since(start); took >= 5*time.Second {
		t.Errorf("Stop took %v; a restart kills the daemon after 5 s", took)
	}
	// The save hangs between its two files, so the disk is as a kill leaves it.
	if secrets, _ := syncFiles(t); !strings.Contains(string(secrets), syncStorageAt("b").Endpoint) {
		t.Fatal("the new keys are not in the file: the test interrupts too early")
	}
	if st := syncStatus(); !st.SetUp || !st.Enabled || st.Endpoint != a.Endpoint || st.Error != "" {
		t.Errorf("the next start finds %+v", st)
	}
	if got, err := loadSyncSecrets(loadSyncConfig(t)); err != nil || got.SecretKey != a.SecretKey {
		t.Errorf("the keys of A: %v", err)
	}
}

// waitSyncEnd returns when the running set-up, test or off has ended.
func waitSyncEnd(d *Daemon) {
	d.syncSlot <- struct{}{}
	<-d.syncSlot
}

// stuckCleanup never answers a delete, so Probe's cleanup uses all of its time.
type stuckCleanup struct {
	objstore.Memory
	deleting chan struct{}
}

func (s *stuckCleanup) Delete(ctx context.Context, _ string) error {
	select {
	case s.deleting <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestStop_DoesNotWaitForAStuckStorage(t *testing.T) {
	r := newSyncRig(t)
	store := &stuckCleanup{deleting: make(chan struct{}, 1)}
	store.Fault = func(op, _ string) error {
		if op == "get" {
			return objstore.ErrDenied
		}
		return nil
	}
	openStoreFn = func(objstore.Config) (objstore.Store, error) { return store, nil }
	sendWithID(t, r.c, ipc.MsgSyncTestReq, "test", ipc.SyncTestReqPayload{SyncStorage: syncStorageAt("a")})
	wantClosed(t, "the test never came to its clean-up", store.deleting)
	start := time.Now()
	wantClosed(t, "Stop did not return", stopInBackground(r.h.d))
	if d := time.Since(start); d > syncStopWait+5*time.Second {
		t.Errorf("Stop took %v", d)
	}
}

func TestLocalSyncSave_NotOnceTheDaemonStops(t *testing.T) {
	r := newSyncRig(t)
	r.h.d.shutdownOnce.Do(func() { close(r.h.d.shutdown) })
	err := r.h.d.localSyncSave(func() error { t.Error("a save was started"); return nil })
	if !errors.Is(err, errSyncStopping) || syncCode(err) != ipc.SyncCodeUnavailable {
		t.Errorf("got %v", err)
	}
}

// A disk that hangs holds up the status alone, not the conn's other requests.
func TestSyncStatus_NotOnTheDispatchGoroutine(t *testing.T) {
	r := newSyncRig(t)
	release := make(chan struct{})
	loadConfigFn = func(path string) (config.Config, error) {
		<-release
		return config.Load(path)
	}
	sendWithID(t, r.c, ipc.MsgSyncStatusReq, "status", struct{}{})
	roundTrip(t, r.c, ipc.MsgListTabsReq, ipc.MsgListTabsResp, struct{}{})
	close(release)
	if st := decodeInto[ipc.SyncStatusRespPayload](t, waitFrameWithID(t, r.c, "status", 5*time.Second)); st.Error != "" {
		t.Errorf("status = %+v", st)
	}
}

func TestSyncStatus_IsBounded(t *testing.T) {
	r := newSyncRig(t)
	release := make(chan struct{})
	loadConfigFn = func(path string) (config.Config, error) {
		<-release
		return config.Load(path)
	}
	ids := []string{"TEST-1", "TEST-2", "TEST-3", "TEST-4"}
	for _, id := range ids {
		sendWithID(t, r.c, ipc.MsgSyncStatusReq, id, struct{}{})
	}
	if st := r.status(t); !strings.Contains(st.Error, "try again") {
		t.Errorf("one more status = %+v", st)
	}
	close(release)
	waitFrames(t, r.c, ids)
	if st := r.status(t); st.Error != "" {
		t.Errorf("status after them = %+v", st)
	}
}

// waitFrames reads until every id was answered, in any order.
func waitFrames(t *testing.T, c *ipc.Client, ids []string) {
	t.Helper()
	missing := slices.Clone(ids)
	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer c.SetReadDeadline(time.Time{})
	for len(missing) > 0 {
		m, err := c.Receive()
		if err != nil {
			t.Fatalf("no answer to %v: %v", missing, err)
		}
		missing = slices.DeleteFunc(missing, func(id string) bool { return id == m.ID })
	}
}

// A set-up that ends between the two reads of a status is no error.
func TestSyncStatus_ReadsAgainAfterASetupBetweenItsReads(t *testing.T) {
	r := newSyncRig(t)
	a, b := syncStorageAt("a"), syncStorageAt("b")
	if got := r.setup(t, a, newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup A = %+v", got)
	}
	old, err := config.Load(config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := r.setup(t, b, newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup B = %+v", got)
	}
	reads := 0
	loadConfigFn = func(path string) (config.Config, error) {
		if reads++; reads == 1 {
			return old, nil
		}
		return config.Load(path)
	}
	if st := syncStatus(); !st.SetUp || st.Endpoint != b.Endpoint || st.Error != "" {
		t.Errorf("status = %+v", st)
	}
}

// config.toml can be edited by hand, and a browser may read the status.
func TestSyncStatus_SendsOnlyACheckedLocation(t *testing.T) {
	r := newSyncRig(t)
	if got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}
	_, saved := syncFiles(t)
	for name, change := range map[string]func(*config.SyncConfig){
		"password":           func(c *config.SyncConfig) { c.Endpoint = "https://CANARY-user:CANARY-pass@TEST-host.invalid" },
		"key in the query":   func(c *config.SyncConfig) { c.Endpoint = "https://TEST-host.invalid?key=CANARY" },
		"public http":        func(c *config.SyncConfig) { c.Endpoint = "http://CANARY.invalid" },
		"no endpoint":        func(c *config.SyncConfig) { c.Endpoint = "" },
		"space in region":    func(c *config.SyncConfig) { c.Region = "CANARY region" },
		"bucket":             func(c *config.SyncConfig) { c.Bucket = "CANARY/bucket" },
		"prefix":             func(c *config.SyncConfig) { c.Prefix = "../CANARY" },
		"escape in a prefix": func(c *config.SyncConfig) { c.Prefix = "CANARY\x1b[31m" },
	} {
		if err := os.WriteFile(config.ConfigPath(), saved, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := config.Mutate(config.ConfigPath(), func(c *config.Config) { change(&c.Sync) }); err != nil {
			t.Fatal(err)
		}
		st := r.status(t)
		if st != (ipc.SyncStatusRespPayload{Enabled: true, Error: errSyncLocation.Error()}) {
			t.Errorf("%s: status = %+v", name, st)
		}
	}
}

// What the test could not delete is told, and changes nothing else.
func TestSync_TellsWhatTheTestLeft(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	m.Fault = func(op, name string) error {
		if op == "delete" && strings.HasSuffix(name, "/outside") {
			return objstore.ErrDenied
		}
		return nil
	}
	wantWarning := func(what, warning string) {
		t.Helper()
		if !strings.Contains(warning, " quil/v1/probe/") || !strings.Contains(warning, "access denied") {
			t.Errorf("%s: warning %q", what, warning)
		}
	}
	tested := r.test(t, s)
	if tested.Error != "" {
		t.Fatalf("test = %+v", tested)
	}
	wantWarning("test", tested.Warning)
	set := r.setup(t, s, newSyncKey(t).Reveal(), true)
	if set.Error != "" {
		t.Fatalf("setup = %+v", set)
	}
	wantWarning("setup", set.Warning)
	// The set-up fails after its storage test.
	set = r.setup(t, s, newSyncKey(t).Reveal(), false)
	if set.Code != ipc.SyncCodeWrongKey {
		t.Fatalf("setup with a wrong key = %+v", set)
	}
	wantWarning("failed setup", set.Warning)
}

// An object with the folder's own name is no saved session.
func TestSync_AFolderMarkerIsNoSession(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	if _, _, err := m.Put(context.Background(), "v1/heads/", nil, objstore.Cond{}); err != nil {
		t.Fatal(err)
	}
	if got := r.test(t, s); got.Error != "" || got.KeyExists {
		t.Fatalf("test = %+v", got)
	}
	seedSyncHead(t, m)
	if got := r.test(t, s); got.Code != ipc.SyncCodeKeyMissing {
		t.Fatalf("test with a session = %+v", got)
	}
}

// A read that hangs is answered with an error, and the client can ask again.
func TestSyncStatus_IsAnsweredWhenTheDiskHangs(t *testing.T) {
	r := newSyncRig(t)
	syncStatusWait = 50 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	loadConfigFn = func(path string) (config.Config, error) {
		<-release
		return config.Load(path)
	}
	for range 2 {
		if st := r.status(t); st != (ipc.SyncStatusRespPayload{Error: syncDiskStuck}) {
			t.Errorf("status = %+v", st)
		}
	}
}

// The wait for a result ends with the conn, not with its time limit.
func TestAnswerSync_EndsWithTheConn(t *testing.T) {
	h := newAuthHarness(t)
	c, _ := h.login(t, h.mint(t, "TEST-gone", clientauth.LevelFull, nil))
	conn := viewerConn(t, h, "TEST-gone")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		answerSync(conn, "TEST-1", ipc.MsgSyncStatusResp, make(chan ipc.SyncStatusRespPayload), time.Hour, ipc.SyncStatusRespPayload{})
	}()
	c.Close()
	wantClosed(t, "it still waits for a client that is gone", ended)
}

// Nobody needs a storage test whose client is gone, and it would keep the next
// client out until its deadline.
func TestSyncTest_EndsWithItsClient(t *testing.T) {
	r := newSyncRig(t)
	store := &blockedStore{started: make(chan time.Time, 1)}
	openStoreFn = func(objstore.Config) (objstore.Store, error) { return store, nil }
	gone := r.h.local(t)
	sendWithID(t, gone, ipc.MsgSyncTestReq, "gone", ipc.SyncTestReqPayload{SyncStorage: syncStorageAt("a")})
	select {
	case <-store.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the test never reached the storage")
	}
	gone.Close()
	ended := make(chan struct{})
	go func() {
		waitSyncEnd(r.h.d)
		close(ended)
	}()
	wantClosed(t, "the test goes on without its client", ended)
}

// A set-up goes on: ended between the storage's key and the save here, it would
// leave a storage with a key and a PC without one.
func TestSyncSetup_GoesOnWithoutItsClient(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	h := r.h
	opened, release := make(chan struct{}), make(chan struct{})
	open := openStoreFn
	openStoreFn = func(c objstore.Config) (objstore.Store, error) {
		close(opened)
		<-release
		return open(c)
	}
	gone := h.local(t)
	sendWithID(t, gone, ipc.MsgSyncSetupReq, "gone",
		ipc.SyncSetupReqPayload{SyncStorage: s, RecoveryKey: newSyncKey(t).Reveal(), CreateKey: true})
	wantClosed(t, "the set-up never reached the storage", opened)
	before := len(h.d.server.ConnsSnapshot())
	gone.Close()
	waitUntil(t, "the end of the client's conn", func() bool { return len(h.d.server.ConnsSnapshot()) < before })
	close(release)
	waitSyncEnd(h.d)
	if st := syncStatus(); !st.SetUp || !st.Enabled || st.Endpoint != s.Endpoint {
		t.Errorf("status = %+v", st)
	}
}

// A set-up on a disk that hangs is answered before the command gives up. The
// answer says neither that it failed nor that the new key is of no use.
func TestSyncSetup_IsAnsweredWhenTheDiskHangs(t *testing.T) {
	r := newSyncRig(t)
	syncAnswerWait = 50 * time.Millisecond
	release := make(chan struct{})
	mutateConfigFn = func(string, func(*config.Config)) error {
		<-release
		return errors.New("TEST-stuck-disk")
	}
	defer waitSyncEnd(r.h.d)
	defer close(release)
	got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true)
	if got.Code != ipc.SyncCodeNoResult || !got.KeepKey || got.Error == "" {
		t.Errorf("setup = %+v", got)
	}
}
