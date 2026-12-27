package fsync

import (
	"errors"
	"fmt"
	"io/fs"

	"golang.org/x/sys/windows"
)

// The two rights to make names in a directory: files and folders, or folders
// alone, which is what an ordinary account has on C:\.
const (
	addNames   = windows.GENERIC_WRITE
	addFolders = windows.FILE_APPEND_DATA | windows.SYNCHRONIZE
)

func syncDir(path string) error {
	err := flushWith(path, addNames)
	if errors.Is(err, fs.ErrPermission) {
		err = flushWith(path, addFolders)
	}
	return err
}

// flushWith fails with fs.ErrPermission only when the directory does not open
// with that right. A flush that the system refuses after that is "unsupported":
// this account can have made names there, and nobody can say where they are.
func flushWith(path string, access uint32) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Without the backup flag Windows opens no directory at all.
	h, err := windows.CreateFile(p, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return flushResult(windows.FlushFileBuffers(h))
}

func flushResult(err error) error {
	for _, no := range []error{
		windows.ERROR_ACCESS_DENIED, windows.ERROR_INVALID_FUNCTION,
		windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_PARAMETER,
	} {
		if errors.Is(err, no) {
			// %v: the cause must not read as a refused open.
			return fmt.Errorf("%w (%v)", errors.ErrUnsupported, err)
		}
	}
	return err
}

// writable reports whether this account can make names in path: syncDir asked
// for exactly that.
func writable(_ string, err error) bool { return !errors.Is(err, fs.ErrPermission) }
