package fsync

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

// The right to add folders alone must be enough for a flush, or no archive on
// an ordinary C:\ could ever be confirmed.
func TestFlushWith_EitherRightIsEnough(t *testing.T) {
	for name, access := range map[string]uint32{"names": addNames, "folders": addFolders} {
		if err := flushWith(t.TempDir(), access); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A refused flush is not a directory without names of ours.
func TestFlushResult_ARefusedFlushIsReported(t *testing.T) {
	err := flushResult(windows.ERROR_ACCESS_DENIED)
	if !errors.Is(err, errors.ErrUnsupported) || !writable("", err) {
		t.Errorf("err = %v: Up would skip it", err)
	}
	if err := flushResult(nil); err != nil {
		t.Errorf("a good flush = %v", err)
	}
}
