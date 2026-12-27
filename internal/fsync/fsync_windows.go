package fsync

import (
	"errors"
	"fmt"
	"io/fs"

	"golang.org/x/sys/windows"
)

// syncDir needs a handle that may add names, which os.Open does not ask for,
// and the backup flag, without which Windows opens no directory at all. An
// ordinary account may add folders to C:\ but no files, so that right alone is
// tried too.
func syncDir(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	for _, access := range []uint32{windows.GENERIC_WRITE, windows.FILE_APPEND_DATA | windows.SYNCHRONIZE} {
		var h windows.Handle
		h, err = windows.CreateFile(p, access,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			continue
		}
		err = windows.FlushFileBuffers(h)
		windows.CloseHandle(h)
		break
	}
	for _, no := range []error{windows.ERROR_INVALID_FUNCTION, windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_PARAMETER} {
		if errors.Is(err, no) {
			return fmt.Errorf("%w (%w)", errors.ErrUnsupported, err)
		}
	}
	return err
}

// writable reports whether this account can make names in path: syncDir asked
// for exactly that right.
func writable(_ string, err error) bool { return !errors.Is(err, fs.ErrPermission) }
