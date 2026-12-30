package syncsecret

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/artyomsv/quil/internal/ipc"
)

func testSecrets(name string) Secrets {
	return Secrets{
		RecoveryKey: "CANARY-RECOVERY-" + name,
		AccessKey:   "CANARY-ACCESS-" + name,
		SecretKey:   "CANARY-SECRET-" + name,
		Storage:     Storage{Endpoint: "https://TEST-" + name, Bucket: "test-bucket", Prefix: "quil"},
	}
}

func TestSecrets_OwnerOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	// Twice: the second save meets a folder that already holds the file.
	for _, name := range []string{"A", "B"} {
		if err := Save(dir, testSecrets(name), nil); err != nil {
			t.Fatalf("Save %s: %v", name, err)
		}
	}
	path := filepath.Join(dir, fileName)
	for _, p := range []string{dir, path} {
		if warning, err := ipc.DirAccessWarning(p); err != nil || warning != "" {
			t.Errorf("%s: warning %q, error %v", p, warning, err)
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("mode %04o, want 0600", perm)
		}
	}
	if !ipc.IsQuilHomeEntry(fileName) {
		t.Errorf("ProtectDir would refuse a folder that holds %s", fileName)
	}
	got, err := Load(dir, testSecrets("B").Storage)
	if err != nil || got != testSecrets("B") {
		t.Fatalf("Load: equal %v, error %v", got == testSecrets("B"), err)
	}
}

// A folder that others can reach is not made private on Unix, so it is refused.
func TestSecrets_RefusesAnOpenFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows makes the folder private instead")
	}
	dir := filepath.Join(t.TempDir(), "sync")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // the umask narrows Mkdir
		t.Fatal(err)
	}
	for name, try := range map[string]func() error{
		"Save":  func() error { return Save(dir, testSecrets("A"), nil) },
		"Check": func() error { return Check(dir) },
	} {
		if err := try(); err == nil || !strings.Contains(err.Error(), "open to other accounts") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the folder holds %d entries, error %v", len(entries), err)
	}
}

func TestSecrets_Check(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("Check left %d entries, error %v", len(entries), err)
	}
	// A mode does not stop root, nor a Windows account that owns the folder.
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := Check(dir); err == nil {
		t.Fatal("a folder that takes no write passed")
	}
}

func TestSecrets_Load(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir, Storage{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no file: %v, want fs.ErrNotExist", err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("CANARY-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(dir, Storage{})
	if err == nil || errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "CANARY") {
		t.Fatalf("damaged file: %v", err)
	}
}

func TestSecrets_PrintNothing(t *testing.T) {
	s := testSecrets("A")
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, v := range []any{s, &s, struct{ S Secrets }{s}} {
			if out := fmt.Sprintf(format, v); strings.Contains(out, "CANARY") {
				t.Errorf("%s shows a secret: %s", format, out)
			}
		}
	}
}

func TestSecrets_Backup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	path := filepath.Join(dir, fileName)

	// None before: the new file goes.
	restore, err := Backup(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatalf("restore with nothing to do: %v", err)
	}
	if err := Save(dir, testSecrets("A"), nil); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the file is still there: %v", err)
	}

	// Bytes that Save would not write itself, to show they come back as they were.
	before := []byte(`{"secret_key":"CANARY-OLD"}`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if restore, err = Backup(dir); err != nil {
		t.Fatal(err)
	}
	if err := Save(dir, testSecrets("B"), nil); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("got %q, error %v", got, err)
	}
}

// While a set-up changes the storage, the secrets of all can be read, each by
// its own storage. The next save removes the old ones.
func TestSecrets_KeepsTheOtherStorages(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	a, b := testSecrets("A"), testSecrets("B")
	if err := Save(dir, b, []Secrets{a, testSecrets("C")}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []Secrets{a, b, testSecrets("C")} {
		if got, err := Load(dir, want.Storage); err != nil || got != want {
			t.Errorf("%s: equal %v, error %v", want.Storage.Endpoint, got == want, err)
		}
	}
	if _, err := Load(dir, testSecrets("D").Storage); !errors.Is(err, ErrOtherStorage) {
		t.Errorf("an unknown storage: %v, want ErrOtherStorage", err)
	}
	if err := Save(dir, b, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, a.Storage); !errors.Is(err, ErrOtherStorage) {
		t.Errorf("the old storage after the next save: %v, want ErrOtherStorage", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, fileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "CANARY-SECRET-A") {
		t.Error("the old secrets are still in the file")
	}
}

// Every step before the last leaves the old secrets or the new ones, each file
// is private from its first moment, and what a kill left is gone.
func TestSecrets_WriteTemp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	if err := Save(dir, testSecrets("A"), nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fileName)
	tmp, err := writeTemp(path, []byte("CANARY"))
	if err != nil {
		t.Fatal(err)
	}
	if warning, err := ipc.DirAccessWarning(tmp); err != nil || warning != "" {
		t.Errorf("the new file: warning %q, error %v", warning, err)
	}
	if !ipc.IsQuilHomeEntry(filepath.Base(tmp)) {
		t.Errorf("ProtectDir would refuse a folder that holds %s", filepath.Base(tmp))
	}
	if err := Save(dir, testSecrets("B"), nil); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("the folder holds %d entries, want 1; error %v", len(entries), err)
	}
}

// A disk that cannot confirm a write is refused, before and at the save. An undo
// on it is no failure: the bytes are back.
func TestSecrets_ADiskThatCannotConfirm(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sync")
	a := testSecrets("A")
	if err := Save(dir, a, nil); err != nil {
		t.Fatal(err)
	}
	restore, err := Backup(dir)
	if err != nil {
		t.Fatal(err)
	}
	prev := flushDirFn
	t.Cleanup(func() { flushDirFn = prev })
	for _, failing := range []string{dir, filepath.Dir(dir)} {
		flushDirFn = func(d string) error {
			if d == failing {
				return fmt.Errorf("TEST: %w", errors.ErrUnsupported)
			}
			return prev(d)
		}
		for name, try := range map[string]func() error{
			"Check": func() error { return Check(dir) },
			"Save":  func() error { return Save(dir, testSecrets("B"), []Secrets{a}) },
		} {
			if err := try(); err == nil || !strings.Contains(err.Error(), "cannot confirm") {
				t.Errorf("%s: %v, want a refusal", name, err)
			}
		}
		if err := restore(); err != nil {
			t.Errorf("restore: %v", err)
		}
		if got, err := Load(dir, a.Storage); err != nil || got != a {
			t.Errorf("after the undo: equal %v, error %v", got == a, err)
		}
	}
}
