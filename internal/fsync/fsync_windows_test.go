package fsync

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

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
