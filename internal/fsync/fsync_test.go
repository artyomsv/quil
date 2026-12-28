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

// "Unknown" on one disk must not hide a real failure on another, and a refused
// open of our own directory is not "no names of ours".
func TestUp_WhatCounts(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	failed := errors.New("TEST")
	flush := func(first, second error) func(string) error {
		n := 0
		return func(string) error {
			n++
			switch n {
			case 1:
				return first
			case 2:
				return second
			}
			return nil
		}
	}
	if err := up(flush(errors.ErrUnsupported, failed), []string{a, b}); !errors.Is(err, failed) {
		t.Errorf("err = %v, want the real failure", err)
	}
	if err := up(flush(errors.ErrUnsupported, nil), []string{a, b}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
	if err := up(flush(fs.ErrPermission, nil), []string{a}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("our own closed directory: %v, want ErrUnsupported", err)
	}
}
