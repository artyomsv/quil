package daemon

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/objstore"
	"github.com/artyomsv/quil/internal/syncsecret"
)

const keepKeyText = "the storage may now use this recovery key; keep it and run quil sync setup again"

func wantKeepKey(t *testing.T, got ipc.SyncSetupRespPayload, keep bool) {
	t.Helper()
	if got.Error == "" || got.KeepKey != keep || strings.Contains(got.Error, keepKeyText) != keep {
		t.Fatalf("setup = %+v, want keep_key %v", got, keep)
	}
}

func TestSyncSetup_KeepKeyAfterAFailedSave(t *testing.T) {
	r := newSyncRig(t)
	key := newSyncKey(t)

	a := syncStorageAt("a")
	saveSecretsFn = func(string, syncsecret.Secrets, []syncsecret.Secrets) error { return os.ErrPermission }
	wantKeepKey(t, r.setup(t, a, key.Reveal(), true), true)
	// Joining the key that exists wrote nothing, so there is nothing to keep.
	wantKeepKey(t, r.setup(t, a, key.Reveal(), false), false)
	saveSecretsFn = syncsecret.Save

	b := syncStorageAt("b")
	mutateConfigFn = func(string, func(*config.Config)) error { return os.ErrPermission }
	wantKeepKey(t, r.setup(t, b, key.Reveal(), true), true)
	if storedSyncKey(t, r.store(b.Endpoint)) == nil {
		t.Fatal("setup: the key object was not written")
	}
}

func TestSyncSetup_KeepKeyWhenTheWriteIsUnknown(t *testing.T) {
	r := newSyncRig(t)
	s := syncStorageAt("a")
	m := r.store(s.Endpoint)
	m.LoseAnswer = func(_, name string) bool { return name == "v1/key" }
	m.Fault = func(op, name string) error {
		if op == "get" && name == "v1/key" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	wantKeepKey(t, r.setup(t, s, newSyncKey(t).Reveal(), true), true)
}

func TestSyncSetup_NothingToKeep(t *testing.T) {
	r := newSyncRig(t)
	key := newSyncKey(t).Reveal()

	// Another PC's key, found by the refused write.
	a := syncStorageAt("a")
	seedSyncKey(t, r.store(a.Endpoint), newSyncKey(t))
	wantKeepKey(t, r.setup(t, a, key, true), false)

	// Another PC's key, found by the read after a lost answer.
	b := syncStorageAt("b")
	mb := r.store(b.Endpoint)
	seedSyncKey(t, mb, newSyncKey(t))
	// Refused: the storage certainly did not take the key.
	c := syncStorageAt("c")
	r.store(c.Endpoint).Fault = func(op, name string) error {
		if op == "put" && name == "v1/key" {
			return objstore.ErrDenied
		}
		return nil
	}
	mb.Fault = func(op, name string) error {
		if op == "put" && name == "v1/key" {
			return objstore.ErrUnavailable
		}
		return nil
	}
	wantKeepKey(t, r.setup(t, b, key, true), false)
	wantKeepKey(t, r.setup(t, c, key, true), false)
}

// What can fail on this computer fails before the storage gets a key.
func TestSyncSetup_LocalProblemsComeFirst(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T){
		"sync folder": func(t *testing.T) {
			if err := os.WriteFile(config.SyncDir(), []byte("TEST-not-a-folder"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"config.toml": func(t *testing.T) {
			if err := os.WriteFile(config.ConfigPath(), []byte("TEST not toml ["), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSyncRig(t)
			s := syncStorageAt("a")
			damage(t)
			wantKeepKey(t, r.setup(t, s, newSyncKey(t).Reveal(), true), false)
			if storedSyncKey(t, r.store(s.Endpoint)) != nil {
				t.Fatal("the storage got a key")
			}
		})
	}
}

func TestSyncSetup_PanicBetweenTheSaves(t *testing.T) {
	r := newSyncRig(t)
	if got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup A = %+v", got)
	}
	secretsA, cfgA := syncFiles(t)
	mutateConfigFn = func(string, func(*config.Config)) error { panic("CANARY-PANIC") }
	got := r.setup(t, syncStorageAt("b"), newSyncKey(t).Reveal(), true)
	wantKeepKey(t, got, true)
	if strings.Contains(got.Error, "CANARY") {
		t.Fatalf("setup = %+v", got)
	}
	secrets, cfg := syncFiles(t)
	if !bytes.Equal(secrets, secretsA) || !bytes.Equal(cfg, cfgA) {
		t.Fatal("A's set-up changed")
	}
}

// stopAfterKey stops the daemon once it has taken the key object, and answers
// only when the work has seen the stop.
type stopAfterKey struct {
	objstore.Memory
	stop func()
}

func (s *stopAfterKey) Put(ctx context.Context, name string, data []byte, c objstore.Cond) (string, time.Time, error) {
	etag, at, err := s.Memory.Put(ctx, name, data, c)
	if name == "v1/key" {
		s.stop()
		<-ctx.Done()
	}
	return etag, at, err
}

func TestSyncSetup_StoppedDaemonSavesNothing(t *testing.T) {
	r := newSyncRig(t)
	store := &stopAfterKey{stop: func() { r.h.d.shutdownOnce.Do(func() { close(r.h.d.shutdown) }) }}
	openStoreFn = func(objstore.Config) (objstore.Store, error) { return store, nil }
	got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true)
	wantKeepKey(t, got, true)
	if got.Code != ipc.SyncCodeUnavailable {
		t.Fatalf("setup = %+v", got)
	}
	wantNoSetup(t)
}

func TestSyncStatus_KeysThatCannotBeUsed(t *testing.T) {
	r := newSyncRig(t)
	if got := r.setup(t, syncStorageAt("a"), newSyncKey(t).Reveal(), true); got.Error != "" {
		t.Fatalf("setup = %+v", got)
	}
	good, err := syncsecret.Load(config.SyncDir(), syncStorageOf(loadSyncConfig(t)))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(config.SyncDir(), "quil-secrets.json")
	wantUnusable := func(what string) {
		t.Helper()
		st := r.status(t)
		if st.SetUp || !st.Enabled || !strings.Contains(st.Error, "run `quil sync setup` again") {
			t.Fatalf("%s: status = %+v", what, st)
		}
		if strings.Contains(st.Error, r.h.home) || strings.Contains(st.Error, "quil-secrets") {
			t.Fatalf("%s: the status names a local path: %s", what, st.Error)
		}
	}
	for what, change := range map[string]func(*syncsecret.Secrets){
		"no access key":   func(s *syncsecret.Secrets) { s.AccessKey = "" },
		"no secret key":   func(s *syncsecret.Secrets) { s.SecretKey = "" },
		"no recovery key": func(s *syncsecret.Secrets) { s.RecoveryKey = "" },
		"bad recovery":    func(s *syncsecret.Secrets) { s.RecoveryKey = "CANARY-NOT-A-KEY" },
	} {
		s := good
		change(&s)
		if err := syncsecret.Save(config.SyncDir(), s, nil); err != nil {
			t.Fatal(err)
		}
		wantUnusable(what)
	}

	// A folder where the file belongs: the read's own error holds the path.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	wantUnusable("no file")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	wantUnusable("unreadable file")
}
