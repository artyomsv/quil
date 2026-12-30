package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/clientauth"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/logger"
	"github.com/artyomsv/quil/internal/objstore"
	"github.com/artyomsv/quil/internal/syncformat"
	"github.com/artyomsv/quil/internal/syncsecret"
)

const (
	syncTestAccess = "CANARY-ACCESS-KEY"
	syncTestSecret = "CANARY-SECRET-KEY"
)

// syncRig is a daemon on a real socket whose storages are held in memory, one
// per endpoint.
type syncRig struct {
	h *authHarness
	c *ipc.Client

	mu     sync.Mutex
	stores map[string]*objstore.Memory
	opened []objstore.Config
}

func newSyncRig(t *testing.T) *syncRig {
	t.Helper()
	r := &syncRig{stores: map[string]*objstore.Memory{}}
	prevOpen, prevBackup, prevSave, prevMutate, prevLoad, prevFlush := openStoreFn, backupSecretsFn, saveSecretsFn, mutateConfigFn, loadConfigFn, flushConfigFn
	prevStatusWait, prevAnswerWait := syncStatusWait, syncAnswerWait
	t.Cleanup(func() {
		openStoreFn, backupSecretsFn, saveSecretsFn, mutateConfigFn, loadConfigFn, flushConfigFn = prevOpen, prevBackup, prevSave, prevMutate, prevLoad, prevFlush
		syncStatusWait, syncAnswerWait = prevStatusWait, prevAnswerWait
	})
	openStoreFn = func(c objstore.Config) (objstore.Store, error) {
		r.mu.Lock()
		r.opened = append(r.opened, c)
		r.mu.Unlock()
		return r.store(c.Endpoint), nil
	}
	r.h = newAuthHarness(t)
	r.c = r.h.local(t)
	return r
}

func (r *syncRig) store(endpoint string) *objstore.Memory {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stores[endpoint] == nil {
		r.stores[endpoint] = &objstore.Memory{}
	}
	return r.stores[endpoint]
}

func (r *syncRig) openedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.opened)
}

func (r *syncRig) test(t *testing.T, s ipc.SyncStorage) ipc.SyncTestRespPayload {
	t.Helper()
	return decodeInto[ipc.SyncTestRespPayload](t, roundTrip(t, r.c, ipc.MsgSyncTestReq, ipc.MsgSyncTestResp,
		ipc.SyncTestReqPayload{SyncStorage: s}))
}

func (r *syncRig) setup(t *testing.T, s ipc.SyncStorage, recoveryKey string, create bool) ipc.SyncSetupRespPayload {
	t.Helper()
	return decodeInto[ipc.SyncSetupRespPayload](t, roundTrip(t, r.c, ipc.MsgSyncSetupReq, ipc.MsgSyncSetupResp,
		ipc.SyncSetupReqPayload{SyncStorage: s, RecoveryKey: recoveryKey, CreateKey: create}))
}

func (r *syncRig) status(t *testing.T) ipc.SyncStatusRespPayload {
	t.Helper()
	return decodeInto[ipc.SyncStatusRespPayload](t,
		roundTrip(t, r.c, ipc.MsgSyncStatusReq, ipc.MsgSyncStatusResp, struct{}{}))
}

func syncStorageAt(name string) ipc.SyncStorage {
	return ipc.SyncStorage{
		Endpoint: "https://TEST-" + name + ".invalid", Region: "test-region", Bucket: "test-bucket",
		AccessKey: syncTestAccess, SecretKey: syncTestSecret,
	}
}

func newSyncKey(t *testing.T) syncformat.Key {
	t.Helper()
	k, err := syncformat.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// seedSyncKey stores the key object that another PC's set-up would have made.
func seedSyncKey(t *testing.T, m *objstore.Memory, k syncformat.Key) []byte {
	t.Helper()
	sealed, err := k.Seal([]byte("quil sync v1 TEST-other-pc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Put(context.Background(), "v1/key", sealed, objstore.Cond{}); err != nil {
		t.Fatal(err)
	}
	return sealed
}

// storedSyncKey is the key object, nil when the storage has none.
func storedSyncKey(t *testing.T, m *objstore.Memory) []byte {
	t.Helper()
	data, _, err := m.Get(context.Background(), "v1/key", 1<<20)
	if errors.Is(err, objstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// syncFiles is the two files of a set-up, nil for one that is not there.
func syncFiles(t *testing.T) (secrets, cfg []byte) {
	t.Helper()
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return data
	}
	return read(filepath.Join(config.SyncDir(), "quil-secrets.json")), read(config.ConfigPath())
}

func loadSyncConfig(t *testing.T) config.SyncConfig {
	t.Helper()
	cfg, err := config.Load(config.ConfigPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return cfg.Sync
}

func wantNoSetup(t *testing.T) {
	t.Helper()
	if secrets, _ := syncFiles(t); secrets != nil {
		t.Fatal("a secrets file was written")
	}
	if loadSyncConfig(t).Enabled {
		t.Fatal("sync was turned on")
	}
}

func TestSyncSetup_FirstPC(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	if st := r.status(t); st.SetUp || st.Enabled || st.Error != "" {
		t.Fatalf("status before set-up = %+v", st)
	}
	if got := r.test(t, s); got.Error != "" || got.KeyExists || got.Warning != "" {
		t.Fatalf("test = %+v", got)
	}
	key := newSyncKey(t)
	// As pasted: spaces around each value.
	pasted := ipc.SyncStorage{
		Endpoint: "  " + s.Endpoint + "/ ", Region: " test-region ", Bucket: " test-bucket\n",
		AccessKey: " " + s.AccessKey + " ", SecretKey: "\t" + s.SecretKey + "\n",
	}
	if got := r.setup(t, pasted, " "+key.Reveal()+"\n", true); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}

	m := r.store(s.Endpoint)
	if _, err := key.Open(storedSyncKey(t, m), 1<<20); err != nil {
		t.Fatalf("the key object does not open with the key: %v", err)
	}
	wantStorage := syncsecret.Storage{Endpoint: s.Endpoint, Region: "test-region", Bucket: "test-bucket", Prefix: "quil"}
	got, err := syncsecret.Load(config.SyncDir(), syncStorageOf(loadSyncConfig(t)))
	if err != nil {
		t.Fatal(err)
	}
	if got.RecoveryKey != key.Reveal() || got.AccessKey != syncTestAccess || got.SecretKey != syncTestSecret || got.Storage != wantStorage {
		t.Fatalf("stored secrets are not what was sent (storage %+v)", got.Storage)
	}
	want := config.SyncConfig{Enabled: true, Endpoint: s.Endpoint, Region: "test-region",
		Bucket: "test-bucket", Prefix: "quil", SessionInterval: "1m"}
	if c := loadSyncConfig(t); c != want {
		t.Fatalf("[sync] = %+v, want %+v", c, want)
	}
	_, cfg := syncFiles(t)
	for _, secret := range []string{syncTestAccess, syncTestSecret, key.Reveal()} {
		if bytes.Contains(cfg, []byte(secret)) {
			t.Fatal("config.toml holds a secret")
		}
	}
	r.mu.Lock()
	last := r.opened[len(r.opened)-1]
	r.mu.Unlock()
	if last.Prefix != "quil/" || last.AccessKey != syncTestAccess || last.SecretKey != syncTestSecret {
		t.Fatalf("storage opened with prefix %q", last.Prefix)
	}
	if st := r.status(t); !st.SetUp || !st.Enabled || st.Error != "" || st.Endpoint != s.Endpoint ||
		st.Bucket != "test-bucket" || st.Prefix != "quil" {
		t.Fatalf("status = %+v", st)
	}

	// Off keeps everything but the switch.
	secretsBefore, _ := syncFiles(t)
	keyBefore := storedSyncKey(t, m)
	off := decodeInto[ipc.SyncOffRespPayload](t, roundTrip(t, r.c, ipc.MsgSyncOffReq, ipc.MsgSyncOffResp, struct{}{}))
	if off.Error != "" {
		t.Fatalf("off = %+v", off)
	}
	want.Enabled = false
	if c := loadSyncConfig(t); c != want {
		t.Fatalf("[sync] after off = %+v", c)
	}
	if secretsAfter, _ := syncFiles(t); !bytes.Equal(secretsBefore, secretsAfter) {
		t.Fatal("off changed the secrets")
	}
	if !bytes.Equal(keyBefore, storedSyncKey(t, m)) {
		t.Fatal("off changed the storage")
	}
	if st := r.status(t); st.Enabled || !st.SetUp {
		t.Fatalf("status after off = %+v", st)
	}
}

func TestSyncSetup_SecondPC(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	key := newSyncKey(t)
	before := seedSyncKey(t, r.store(s.Endpoint), key)
	if got := r.test(t, s); got.Error != "" || !got.KeyExists {
		t.Fatalf("test = %+v", got)
	}
	// As a person pastes it: lower case, wrapped by a terminal.
	text := strings.ToLower(key.Reveal())
	if got := r.setup(t, s, text[:40]+"\r\n  "+text[40:], false); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}
	if !bytes.Equal(before, storedSyncKey(t, r.store(s.Endpoint))) {
		t.Fatal("the key object changed")
	}
	got, err := syncsecret.Load(config.SyncDir(), syncStorageOf(loadSyncConfig(t)))
	if err != nil || got.RecoveryKey != key.Reveal() {
		t.Fatalf("the key was not stored: %v", err)
	}
	if !loadSyncConfig(t).Enabled {
		t.Fatal("sync is not on")
	}
}

func TestSyncSetup_WrongKey(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)

	// A storage with no key has nothing to join.
	if got := r.setup(t, s, newSyncKey(t).Reveal(), false); !strings.Contains(got.Error, "no recovery key") {
		t.Fatalf("join an empty storage = %+v", got)
	}
	wantNoSetup(t)

	before := seedSyncKey(t, m, newSyncKey(t))
	if got := r.setup(t, s, newSyncKey(t).Reveal(), false); got.Code != ipc.SyncCodeWrongKey || got.Error == "" {
		t.Fatalf("setup = %+v", got)
	}
	wantNoSetup(t)
	if !bytes.Equal(before, storedSyncKey(t, m)) {
		t.Fatal("the key object changed")
	}

	// A text that is no key is refused before the storage is asked.
	opened := r.openedCount()
	for _, create := range []bool{false, true} {
		if got := r.setup(t, s, "CANARY-NOT-A-KEY", create); got.Code != ipc.SyncCodeWrongKey || got.Error == "" {
			t.Fatalf("setup with no key = %+v", got)
		}
	}
	if r.openedCount() != opened {
		t.Fatal("the storage was opened for a text that is no key")
	}
	wantNoSetup(t)
}

func TestSyncSetup_CreateNeverReplacesKey(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	before := seedSyncKey(t, m, newSyncKey(t))
	got := r.setup(t, s, newSyncKey(t).Reveal(), true)
	if got.Code != ipc.SyncCodeKeyExists || got.KeepKey ||
		got.Error != "this storage already has a recovery key; enter that key" {
		t.Fatalf("setup = %+v", got)
	}
	if !bytes.Equal(before, storedSyncKey(t, m)) {
		t.Fatal("the key object was replaced")
	}
	wantNoSetup(t)
}

func TestSyncSetup_FailureKeepsOldSetup(t *testing.T) {
	r := newSyncRig(t)
	a, b := syncStorageAt("a"), syncStorageAt("b")
	b.AccessKey, b.SecretKey = "CANARY-ACCESS-B", "CANARY-SECRET-B"
	keyA, keyB := newSyncKey(t), newSyncKey(t)

	// With nothing before, a failed save leaves nothing.
	mutateConfigFn = func(string, func(*config.Config)) error { return errors.New("TEST-config-failure") }
	if got := r.setup(t, a, keyA.Reveal(), true); !strings.Contains(got.Error, "TEST-config-failure") {
		t.Fatalf("first set-up = %+v", got)
	}
	wantNoSetup(t)
	mutateConfigFn = config.Mutate

	if got := r.setup(t, a, keyA.Reveal(), false); got.Error != "" {
		t.Fatalf("set up A = %+v", got)
	}
	secretsA, cfgA := syncFiles(t)
	if secretsA == nil || cfgA == nil {
		t.Fatal("A was not stored")
	}
	wantA := func(what string) {
		t.Helper()
		secrets, cfg := syncFiles(t)
		if !bytes.Equal(secrets, secretsA) {
			t.Fatalf("%s: the secrets file changed", what)
		}
		if !bytes.Equal(cfg, cfgA) {
			t.Fatalf("%s: config.toml changed:\n%s", what, cfg)
		}
		if st := r.status(t); !st.SetUp || st.Endpoint != a.Endpoint {
			t.Fatalf("%s: status = %+v", what, st)
		}
	}

	m := r.store(b.Endpoint)
	m.Fault = func(op, _ string) error {
		if op == "put" {
			return objstore.ErrDenied
		}
		return nil
	}
	if got := r.setup(t, b, keyB.Reveal(), true); got.Code != ipc.SyncCodeDenied || got.FailedStep != "write" {
		t.Fatalf("probe failure = %+v", got)
	}
	wantA("probe")
	m.Fault = nil

	seedSyncKey(t, m, newSyncKey(t))
	if got := r.setup(t, b, keyB.Reveal(), false); got.Code != ipc.SyncCodeWrongKey {
		t.Fatalf("key failure = %+v", got)
	}
	wantA("key")
	seedSyncKey(t, m, keyB)

	// The file is replaced and then the save fails, as when protecting it fails.
	saveSecretsFn = func(dir string, s syncsecret.Secrets, previous *syncsecret.Secrets) error {
		if err := syncsecret.Save(dir, s, previous); err != nil {
			return err
		}
		if secrets, _ := syncFiles(t); bytes.Equal(secrets, secretsA) {
			return errors.New("TEST-setup: the file did not change")
		}
		return errors.New("TEST-secrets-failure")
	}
	if got := r.setup(t, b, keyB.Reveal(), false); got.Error != "TEST-secrets-failure" {
		t.Fatalf("secrets failure = %+v", got)
	}
	wantA("save of secrets")
	saveSecretsFn = syncsecret.Save

	mutateConfigFn = func(string, func(*config.Config)) error { return errors.New("TEST-config-failure") }
	if got := r.setup(t, b, keyB.Reveal(), false); !strings.Contains(got.Error, "TEST-config-failure") ||
		strings.Contains(got.Error, "what it was") {
		t.Fatalf("config failure = %+v", got)
	}
	wantA("save of config")

	// The undo fails too: it is said, and A works all the same, because the file
	// still holds A's keys beside B's.
	backupSecretsFn = func(string) (func() error, error) {
		return func() error { return errors.New("TEST-restore-failure") }, nil
	}
	got := r.setup(t, b, keyB.Reveal(), false)
	if !strings.Contains(got.Error, "TEST-config-failure") || !strings.Contains(got.Error, "could not be made what it was") ||
		!strings.Contains(got.Error, "TEST-restore-failure") {
		t.Fatalf("restore failure = %+v", got)
	}
	if st := r.status(t); !st.SetUp || st.Endpoint != a.Endpoint || st.Error != "" {
		t.Fatalf("status after a failed undo = %+v", st)
	}
}

func TestSyncStatus_KeysOfAnotherStorage(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	if got := r.setup(t, s, newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}
	_, saved := syncFiles(t)
	opened := r.openedCount()
	for field, change := range map[string]func(*config.SyncConfig){
		"endpoint": func(c *config.SyncConfig) { c.Endpoint = "https://TEST-other.invalid" },
		"region":   func(c *config.SyncConfig) { c.Region = "test-other" },
		"bucket":   func(c *config.SyncConfig) { c.Bucket = "test-other" },
		"prefix":   func(c *config.SyncConfig) { c.Prefix = "test-other" },
	} {
		if err := os.WriteFile(config.ConfigPath(), saved, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := config.Mutate(config.ConfigPath(), func(c *config.Config) { change(&c.Sync) }); err != nil {
			t.Fatal(err)
		}
		st := r.status(t)
		if st.SetUp || !st.Enabled || !strings.Contains(st.Error, "run `quil sync setup` again") {
			t.Fatalf("%s: status = %+v", field, st)
		}
		if _, err := loadSyncSecrets(loadSyncConfig(t)); err == nil {
			t.Fatalf("%s: the keys are given out for another storage", field)
		}
	}
	if r.openedCount() != opened {
		t.Fatal("a storage was opened")
	}
}

func TestSyncSetup_LostAnswerOnKey(t *testing.T) {
	r := newSyncRig(t)

	// The read-back finds the key: the first try succeeds.
	a := syncStorageAt("a")
	ma := r.store(a.Endpoint)
	ma.LoseAnswer = func(_, name string) bool { return name == "v1/key" }
	key := newSyncKey(t)
	if got := r.setup(t, a, key.Reveal(), true); got.Error != "" {
		t.Fatalf("setup with a lost answer = %+v", got)
	}

	// The read-back fails too: the second try joins the key that was written.
	b := syncStorageAt("b")
	mb := r.store(b.Endpoint)
	mb.LoseAnswer = func(_, name string) bool { return name == "v1/key" }
	mb.Fault = func(op, name string) error {
		if op == "get" && name == "v1/key" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	got := r.setup(t, b, key.Reveal(), true)
	if got.Code != ipc.SyncCodeUnavailable {
		t.Fatalf("setup without a connection = %+v", got)
	}
	mb.Fault, mb.LoseAnswer = nil, nil
	before := storedSyncKey(t, mb)
	if before == nil {
		t.Fatal("setup: the key object was not written")
	}
	if got := r.test(t, b); got.Error != "" || !got.KeyExists {
		t.Fatalf("second test = %+v", got)
	}
	if got := r.setup(t, b, key.Reveal(), false); got.Error != "" {
		t.Fatalf("second try = %+v", got)
	}
	if !bytes.Equal(before, storedSyncKey(t, mb)) {
		t.Fatal("the key object changed")
	}

	// No answer, and what is there is another PC's key.
	c := syncStorageAt("c")
	mc := r.store(c.Endpoint)
	seedSyncKey(t, mc, newSyncKey(t))
	mc.Fault = func(op, name string) error {
		if op == "put" && name == "v1/key" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	if got := r.setup(t, c, key.Reveal(), true); got.Code != ipc.SyncCodeKeyExists {
		t.Fatalf("setup over another key = %+v", got)
	}
}

// repeatingStore sends the write of the key object twice, as a proxy does that
// repeats a request: the second one is refused because the first one succeeded.
type repeatingStore struct{ *objstore.Memory }

func (s repeatingStore) Put(ctx context.Context, name string, data []byte, c objstore.Cond) (string, time.Time, error) {
	if name == "v1/key" {
		if _, _, err := s.Memory.Put(ctx, name, data, c); err != nil {
			return "", time.Time{}, err
		}
	}
	return s.Memory.Put(ctx, name, data, c)
}

func TestSyncSetup_RefusedRepeatOfOurOwnWrite(t *testing.T) {
	r := newSyncRig(t)
	openStoreFn = func(c objstore.Config) (objstore.Store, error) {
		return repeatingStore{r.store(c.Endpoint)}, nil
	}
	key := newSyncKey(t)

	// What cannot be read back may be ours, so it must be kept.
	a := syncStorageAt("a")
	ma := r.store(a.Endpoint)
	ma.Fault = func(op, name string) error {
		if op == "get" && name == "v1/key" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	got := r.setup(t, a, key.Reveal(), true)
	if !got.KeepKey || got.Code == ipc.SyncCodeKeyExists || !strings.Contains(got.Error, syncKeepKey) {
		t.Fatalf("setup that cannot read the key back = %+v", got)
	}
	wantNoSetup(t)

	// Read back and ours: the set-up goes on.
	b := syncStorageAt("b")
	if got := r.setup(t, b, key.Reveal(), true); got.Error != "" || got.Code != "" {
		t.Fatalf("setup with a repeated write = %+v", got)
	}
	if _, err := key.Open(storedSyncKey(t, r.store(b.Endpoint)), 1<<20); err != nil {
		t.Fatalf("the key object does not open with the key: %v", err)
	}
	if !loadSyncConfig(t).Enabled {
		t.Fatal("sync is not on")
	}
}

func TestSyncTest_KeyLookupFailureIsNotNoKey(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	m.Fault = func(op, name string) error {
		if op == "get" && name == "v1/key" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	got := r.test(t, s)
	if got.Error == "" || got.Code != ipc.SyncCodeUnavailable || got.KeyExists {
		t.Fatalf("test = %+v", got)
	}
}

// seedSyncHead stores a session that another PC saved.
func seedSyncHead(t *testing.T, m *objstore.Memory) {
	t.Helper()
	if _, _, err := m.Put(context.Background(), "v1/heads/TEST-entry", []byte("TEST-head"), objstore.Cond{}); err != nil {
		t.Fatal(err)
	}
}

// Saved sessions without a key object: a new key would not open them.
func TestSync_SessionsWithoutAKey(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	seedSyncHead(t, m)

	got := r.test(t, s)
	if got.Code != ipc.SyncCodeKeyMissing || got.KeyExists || got.FailedStep != "" ||
		got.Error != "this storage has saved sessions but no recovery key object; choose another prefix" {
		t.Fatalf("test = %+v", got)
	}
	for _, create := range []bool{true, false} {
		setup := r.setup(t, s, newSyncKey(t).Reveal(), create)
		if setup.Code != ipc.SyncCodeKeyMissing || setup.Error == "" || setup.KeepKey {
			t.Fatalf("setup, create %v = %+v", create, setup)
		}
		if storedSyncKey(t, m) != nil {
			t.Fatal("a key was written over the sessions of another one")
		}
		wantNoSetup(t)
	}

	// With the key there, sessions are the normal case.
	key := newSyncKey(t)
	seedSyncKey(t, m, key)
	if got := r.test(t, s); got.Error != "" || !got.KeyExists {
		t.Fatalf("test with a key = %+v", got)
	}
	if got := r.setup(t, s, newSyncKey(t).Reveal(), true); got.Code != ipc.SyncCodeKeyExists {
		t.Fatalf("setup with a new key = %+v", got)
	}
	if got := r.setup(t, s, key.Reveal(), false); got.Error != "" {
		t.Fatalf("setup with the key = %+v", got)
	}
}

// Not knowing whether there are sessions is not "no sessions".
func TestSync_SessionListingFails(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	m.Fault = func(op, name string) error {
		if op == "list" && name == "v1/heads/" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	if got := r.test(t, s); got.Code != ipc.SyncCodeUnavailable || got.Error == "" || got.KeyExists {
		t.Fatalf("test = %+v", got)
	}
	got := r.setup(t, s, newSyncKey(t).Reveal(), true)
	if got.Code != ipc.SyncCodeUnavailable || got.KeepKey {
		t.Fatalf("setup = %+v", got)
	}
	if storedSyncKey(t, m) != nil {
		t.Fatal("a key was written")
	}
	wantNoSetup(t)
}

func TestSync_LogsTheCause(t *testing.T) {
	var buf safeBuffer
	t.Cleanup(logger.Save())
	logger.Init("debug", &buf)
	r := newSyncRig(t)
	s := syncStorageAt("a")
	r.store(s.Endpoint).Fault = func(op, _ string) error {
		if op == "put" {
			return objstore.ErrRegion
		}
		return nil
	}
	tested := r.test(t, s)
	set := r.setup(t, s, newSyncKey(t).Reveal(), true)
	if tested.Error == "" || set.Error == "" {
		t.Fatalf("test = %+v, setup = %+v", tested, set)
	}
	for what, text := range map[string]string{"storage test": tested.Error, "set-up": set.Error} {
		want := fmt.Sprintf("sync: %s failed: step \"write\", code \"region\": %q", what, text)
		// The logger may quote the line once more.
		if !strings.Contains(strings.ReplaceAll(buf.String(), `\`, ""), strings.ReplaceAll(want, `\`, "")) {
			t.Errorf("the log has no %s:\n%s", want, buf.String())
		}
	}
}

func TestSyncTest_Codes(t *testing.T) {
	r := newSyncRig(t)
	for name, tc := range map[string]struct {
		op   string
		err  error
		code string
		step string
	}{
		"denied":      {"put", objstore.ErrDenied, ipc.SyncCodeDenied, "write"},
		"clock":       {"put", objstore.ErrClock, ipc.SyncCodeClock, "write"},
		"bucket":      {"put", objstore.ErrNoBucket, ipc.SyncCodeNoBucket, "write"},
		"region":      {"put", objstore.ErrRegion, ipc.SyncCodeRegion, "write"},
		"not-s3":      {"put", objstore.ErrNotFound, ipc.SyncCodeNotS3, "write"},
		"unsupported": {"put", objstore.ErrUnsupported, ipc.SyncCodeUnsupported, "write"},
		"unavailable": {"put", objstore.ErrUnavailable, ipc.SyncCodeUnavailable, "write"},
		// An object written a moment before is not there.
		"unsuitable": {"get", objstore.ErrNotFound, ipc.SyncCodeUnsuitable, "read"},
	} {
		r.store(syncStorageAt(name).Endpoint).Fault = func(op, _ string) error {
			if op == tc.op {
				return tc.err
			}
			return nil
		}
		if got := r.test(t, syncStorageAt(name)); got.Code != tc.code || got.FailedStep != tc.step || got.Error == "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestSyncSetup_ChecksTheFields(t *testing.T) {
	r := newSyncRig(t)
	key := newSyncKey(t).Reveal()
	for name, change := range map[string]func(*ipc.SyncStorage){
		"no endpoint":      func(s *ipc.SyncStorage) { s.Endpoint = " " },
		"public http":      func(s *ipc.SyncStorage) { s.Endpoint = "http://TEST-host.invalid" },
		"bucket name":      func(s *ipc.SyncStorage) { s.Bucket = "test/bucket" },
		"no bucket":        func(s *ipc.SyncStorage) { s.Bucket = "" },
		"space in region":  func(s *ipc.SyncStorage) { s.Region = "test region" },
		"no access key":    func(s *ipc.SyncStorage) { s.AccessKey = "  " },
		"no secret key":    func(s *ipc.SyncStorage) { s.SecretKey = "" },
		"line in a secret": func(s *ipc.SyncStorage) { s.SecretKey = "CANARY\nSECRET" },
		"prefix up":        func(s *ipc.SyncStorage) { s.Prefix = "a/../b" },
		"prefix backslash": func(s *ipc.SyncStorage) { s.Prefix = `a\b` },
		"long prefix":      func(s *ipc.SyncStorage) { s.Prefix = strings.Repeat("a", 201) },
	} {
		s := syncStorageAt("a")
		change(&s)
		if got := r.test(t, s); got.Error == "" {
			t.Errorf("%s: test accepted it", name)
		}
		if got := r.setup(t, s, key, true); got.Error == "" {
			t.Errorf("%s: setup accepted it", name)
		}
	}
	send := func(interval string) ipc.SyncSetupRespPayload {
		return decodeInto[ipc.SyncSetupRespPayload](t, roundTrip(t, r.c, ipc.MsgSyncSetupReq, ipc.MsgSyncSetupResp,
			ipc.SyncSetupReqPayload{SyncStorage: syncStorageAt("a"), RecoveryKey: key, CreateKey: true, SessionInterval: interval}))
	}
	if got := send("29s"); !strings.Contains(got.Error, "session interval") {
		t.Fatalf("interval 29s = %+v", got)
	}
	if r.openedCount() != 0 {
		t.Fatalf("a refused request opened a storage %d times", r.openedCount())
	}
	wantNoSetup(t)

	if got := send(" 5m "); got.Error != "" {
		t.Fatalf("interval 5m = %+v", got)
	}
	if got := loadSyncConfig(t).SessionInterval; got != "5m" {
		t.Fatalf("session_interval = %q", got)
	}
	s := syncStorageAt("a")
	s.Endpoint, s.Prefix = "http://127.0.0.1:9000", "/team/quil/"
	// The warning about http is the client's, before it sends anything.
	if got := r.test(t, s); got.Error != "" || got.Warning != "" {
		t.Fatalf("http on this computer = %+v", got)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if got := r.opened[len(r.opened)-1].Prefix; got != "team/quil/" {
		t.Fatalf("prefix = %q", got)
	}
}

func TestSync_OneAtATime(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.store(s.Endpoint).Fault = func(string, string) error {
		once.Do(func() {
			close(started)
			<-release
		})
		return nil
	}
	first := r.h.local(t)
	sendWithID(t, first, ipc.MsgSyncTestReq, "first", ipc.SyncTestReqPayload{SyncStorage: s})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the test never reached the storage")
	}

	if got := r.test(t, s); got.Code != ipc.SyncCodeBusy || got.Error == "" {
		t.Errorf("second test = %+v", got)
	}
	if got := r.setup(t, s, "CANARY", true); got.Code != ipc.SyncCodeBusy {
		t.Errorf("setup = %+v", got)
	}
	off := decodeInto[ipc.SyncOffRespPayload](t, roundTrip(t, r.c, ipc.MsgSyncOffReq, ipc.MsgSyncOffResp, struct{}{}))
	if off.Code != ipc.SyncCodeBusy || off.Error == "" {
		t.Errorf("off = %+v", off)
	}
	// The conn that asked is still served: the work is not on its dispatch.
	roundTrip(t, first, ipc.MsgSyncStatusReq, ipc.MsgSyncStatusResp, struct{}{})

	close(release)
	got := decodeInto[ipc.SyncTestRespPayload](t, waitFrameWithID(t, first, "first", 10*time.Second))
	if got.Error != "" {
		t.Fatalf("first test = %+v", got)
	}
	if again := r.test(t, s); again.Error != "" {
		t.Fatalf("a test after it = %+v", again)
	}
}

// blockedStore never answers a write: only the caller's ctx ends it.
type blockedStore struct {
	objstore.Memory
	started chan time.Time
}

func (s *blockedStore) Put(ctx context.Context, _ string, _ []byte, _ objstore.Cond) (string, time.Time, error) {
	deadline, _ := ctx.Deadline()
	s.started <- deadline
	<-ctx.Done()
	return "", time.Time{}, ctx.Err()
}

func TestSync_EndsWithTheDaemon(t *testing.T) {
	r := newSyncRig(t)
	store := &blockedStore{started: make(chan time.Time, 1)}
	openStoreFn = func(objstore.Config) (objstore.Store, error) { return store, nil }
	before := time.Now()
	sendWithID(t, r.c, ipc.MsgSyncTestReq, "stopped", ipc.SyncTestReqPayload{SyncStorage: syncStorageAt("a")})
	select {
	case deadline := <-store.started:
		if deadline.IsZero() || deadline.Sub(before) > syncDeadline {
			t.Fatalf("deadline %v after the request", deadline.Sub(before))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the test never reached the storage")
	}
	r.h.d.shutdownOnce.Do(func() { close(r.h.d.shutdown) })
	got := decodeInto[ipc.SyncTestRespPayload](t, waitFrameWithID(t, r.c, "stopped", 10*time.Second))
	if got.Code != ipc.SyncCodeUnavailable {
		t.Fatalf("test = %+v", got)
	}
}

func TestSync_PanicIsAnsweredAndNotQuoted(t *testing.T) {
	var buf safeBuffer
	t.Cleanup(logger.Save())
	logger.Init("debug", &buf)
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	// Only the write: a panic in Probe's own cleanup goroutines cannot be caught.
	m.Fault = func(op, _ string) error {
		if op == "put" {
			panic("CANARY-PANIC " + syncTestSecret)
		}
		return nil
	}
	got := r.test(t, s)
	if got.Error == "" || strings.Contains(got.Error, "CANARY") {
		t.Fatalf("test = %+v", got)
	}
	if !strings.Contains(buf.String(), "panic (string)") {
		t.Fatalf("the panic is not logged:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "CANARY") {
		t.Fatalf("the log quotes the panic:\n%s", buf.String())
	}
	m.Fault = nil
	if again := r.test(t, s); again.Error != "" {
		t.Fatalf("a test after it = %+v", again)
	}
}

func TestSyncRequests_NeverLeak(t *testing.T) {
	var buf safeBuffer
	t.Cleanup(logger.Save())
	logger.Init("debug", &buf)
	r := newSyncRig(t)
	s := syncStorageAt("a")
	key, wrong := newSyncKey(t), newSyncKey(t)
	secrets := []string{syncTestAccess, syncTestSecret, key.Reveal(), wrong.Reveal(), "CANARY-NOT-A-KEY"}

	var answers []string
	send := func(typ, respType string, payload any) {
		t.Helper()
		answers = append(answers, string(roundTrip(t, r.c, typ, respType, payload).Payload))
	}
	setup := func(recovery string, create bool) {
		t.Helper()
		send(ipc.MsgSyncSetupReq, ipc.MsgSyncSetupResp,
			ipc.SyncSetupReqPayload{SyncStorage: s, RecoveryKey: recovery, CreateKey: create})
	}
	send(ipc.MsgSyncTestReq, ipc.MsgSyncTestResp, ipc.SyncTestReqPayload{SyncStorage: s})
	setup("CANARY-NOT-A-KEY", false)
	setup(key.Reveal(), true)
	setup(wrong.Reveal(), false)
	setup(wrong.Reveal(), true)
	saveSecretsFn = func(string, syncsecret.Secrets, *syncsecret.Secrets) error { return errors.New("TEST-secrets-failure") }
	setup(key.Reveal(), false)
	saveSecretsFn = syncsecret.Save
	send(ipc.MsgSyncStatusReq, ipc.MsgSyncStatusResp, struct{}{})
	send(ipc.MsgSyncOffReq, ipc.MsgSyncOffResp, struct{}{})
	// A payload that does not decode.
	send(ipc.MsgSyncSetupReq, ipc.MsgSyncSetupResp,
		json.RawMessage(`{"recovery_key":"`+key.Reveal()+`","secret_key":"`+syncTestSecret+`","bucket":7}`))

	// Over TCP the request is refused, and the refusal is audited.
	tcp, _ := r.h.login(t, r.h.mint(t, "remote-full", clientauth.LevelFull, nil))
	refused := roundTrip(t, tcp, ipc.MsgSyncSetupReq, ipc.MsgError,
		ipc.SyncSetupReqPayload{SyncStorage: s, RecoveryKey: key.Reveal()})
	answers = append(answers, string(refused.Payload))

	audit, err := os.ReadFile(filepath.Join(r.h.home, auditFile))
	if err != nil {
		t.Fatal(err)
	}
	// Both captures hold the requests, so their silence means something.
	if !strings.Contains(buf.String(), "ipc recv: sync_setup_req") || !strings.Contains(string(audit), "sync_setup_req") ||
		!strings.Contains(buf.String(), "sync: set-up failed: ") {
		t.Fatalf("the logs do not show the requests:\n%s\n%s", buf.String(), audit)
	}
	for where, text := range map[string]string{"quild.log": buf.String(), "audit.log": string(audit),
		"the answers": strings.Join(answers, "\n")} {
		for i, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Fatalf("%s carries secret %d", where, i)
			}
		}
	}
}

func TestSyncRequests_RefusedOverTCP(t *testing.T) {
	r := newSyncRig(t)
	c, _ := r.h.login(t, r.h.mint(t, "remote-full", clientauth.LevelFull, nil))
	for _, typ := range []string{ipc.MsgSyncTestReq, ipc.MsgSyncSetupReq, ipc.MsgSyncOffReq} {
		f := roundTrip(t, c, typ, ipc.MsgError, ipc.SyncTestReqPayload{SyncStorage: syncStorageAt("a")})
		if p := decodeInto[ipc.ErrorPayload](t, f); p.Code != ipc.ErrCodeRefused {
			t.Fatalf("%s over TCP got %+v, want refused", typ, p)
		}
	}
	if r.openedCount() != 0 {
		t.Fatal("a refused request opened the storage")
	}
}

func TestSyncStatus_BrowserSeesNoSecrets(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	key := newSyncKey(t)
	if got := r.setup(t, s, key.Reveal(), true); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}
	c, _ := r.h.login(t, r.h.mint(t, "viewer", clientauth.LevelReadOnly, nil))
	frame := roundTrip(t, c, ipc.MsgSyncStatusReq, ipc.MsgSyncStatusResp, struct{}{})
	raw := string(frame.Payload)
	for _, secret := range []string{syncTestAccess, syncTestSecret, key.Reveal()} {
		if strings.Contains(raw, secret) {
			t.Fatal("the status carries a secret")
		}
	}
	// The payload as sent: a decode into the struct would drop an extra field.
	var sent map[string]any
	if err := json.Unmarshal(frame.Payload, &sent); err != nil {
		t.Fatal(err)
	}
	var fields []string
	for field := range sent {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	if want := []string{"bucket", "enabled", "endpoint", "prefix", "region", "set_up"}; !slices.Equal(fields, want) {
		t.Fatalf("status fields = %v, want %v", fields, want)
	}
}
