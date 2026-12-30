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
	if err := up(flush(errors.ErrUnsupported, failed), &flushed{}, []string{a, b}); !errors.Is(err, failed) {
		t.Errorf("err = %v, want the real failure", err)
	}
	if err := up(flush(errors.ErrUnsupported, nil), &flushed{}, []string{a, b}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
	if err := up(flush(fs.ErrPermission, nil), &flushed{}, []string{a}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("our own closed directory: %v, want ErrUnsupported", err)
	}
}

// A flush of the top directory can take many seconds on Windows, so it happens
// once for each directory in it, and again only when that one is a new one.
func TestUp_TopDirectoryOnce(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	top := dir
	child := ""
	for filepath.Dir(top) != top {
		child, top = top, filepath.Dir(top)
	}
	var known flushed
	var result error
	tops, others := 0, 0
	run := func(want int, what string) {
		t.Helper()
		tops, others = 0, 0
		err := up(func(d string) error {
			if d == top {
				tops++
				return result
			}
			others++
			return nil
		}, &known, []string{dir})
		if !errors.Is(err, result) || tops != want || others == 0 {
			t.Errorf("%s: err = %v, %d flushes of the top directory (want %d), %d of others", what, err, tops, want, others)
		}
	}
	result = errors.ErrUnsupported
	run(1, "no answer")
	result = nil
	run(1, "no answer is not remembered")
	run(0, "known")
	known.add(child, identify(dir)) // another directory had the name then
	run(1, "a new directory with that name")
}

func TestFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST-file")
	if err := File(path); !os.IsNotExist(err) {
		t.Errorf("a missing file: %v", err)
	}
	if err := os.WriteFile(path, []byte("TEST"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := File(path); err != nil {
		t.Errorf("a file: %v", err)
	}
}
