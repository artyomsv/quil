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
		if err := Save(dir, testSecrets(name)); err != nil {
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
	got, err := Load(dir)
	if err != nil || got != testSecrets("B") {
		t.Fatalf("Load: equal %v, error %v", got == testSecrets("B"), err)
	}
}

func TestSecrets_Load(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no file: %v, want fs.ErrNotExist", err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("CANARY-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(dir)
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
	if err := Save(dir, testSecrets("A")); err != nil {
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
	if err := Save(dir, testSecrets("B")); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("got %q, error %v", got, err)
	}
}
