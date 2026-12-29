package fsync

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// One right alone must be enough for a flush, or no archive on
// an ordinary C:\ could ever be confirmed.
func TestFlushWith_OneRightIsEnough(t *testing.T) {
	for name, access := range map[string]uint32{"files": addFiles, "folders": addFolders} {
		if err := flushWith(t.TempDir(), access); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Another program can hold any folder above ours for a moment.
func TestDir_WaitsForAHeldDirectory(t *testing.T) {
	dir := t.TempDir()
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	hold := func() windows.Handle {
		t.Helper()
		h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := hold()
	if err := syncOnce(dir); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Errorf("a held directory = %v", err)
	}
	time.AfterFunc(100*time.Millisecond, func() { _ = windows.CloseHandle(h) })
	if err := Dir(dir); err != nil {
		t.Errorf("held for a moment: %v", err)
	}
	h = hold()
	defer windows.CloseHandle(h)
	if err := Dir(dir); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("held all the time = %v, want ErrUnsupported", err)
	}
}

// A refused flush is not a directory without names of ours.
func TestFlushResult_ARefusedFlushIsReported(t *testing.T) {
	err := flushResult(windows.ERROR_ACCESS_DENIED)
	if !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v: Up could skip it", err)
	}
	if err := flushResult(nil); err != nil {
		t.Errorf("a good flush = %v", err)
	}
}

func TestNotOurs(t *testing.T) {
	windir, err := windows.GetWindowsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if !notOurs(windir) {
		t.Errorf("%s belongs to the system", windir)
	}
	if notOurs(t.TempDir()) {
		t.Error("our own directory, maybe through a group")
	}
	if notOurs(filepath.Join(t.TempDir(), "missing")) {
		t.Error("an unknown owner must not be skipped")
	}
}
