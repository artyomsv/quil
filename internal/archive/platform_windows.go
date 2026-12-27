package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// renameNoReplace uses MoveFileEx without the replace flag. dir is the path r
// was opened at; from and to are in one directory below it, which the caller
// has reached through r.
func renameNoReplace(_ *os.Root, dir, from, to string) error {
	src, err := windows.UTF16PtrFromString(filepath.Join(dir, from))
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(filepath.Join(dir, to))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(src, dst, windows.MOVEFILE_WRITE_THROUGH)
}

// openElsewhere asks for each file with no sharing at all, which the system
// refuses while any handle to it is open.
func openElsewhere(ctx context.Context, paths []string) (bool, error) {
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return false, err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		_ = windows.CloseHandle(h)
	}
	return false, nil
}
