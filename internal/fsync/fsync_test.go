package fsync

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestDirAndUp(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	for name, f := range map[string]func(string) error{"Dir": Dir, "Up": func(d string) error { return Up(d) }} {
		if err := f(dir); err != nil {
			t.Errorf("%s = %v", name, err)
		}
		if err := f(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s of a missing directory: %v, want ErrNotExist", name, err)
		}
	}
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Up(sub, dir); err != nil {
		t.Errorf("Up = %v", err)
	}
}
