package archive

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func renameNoReplaceAt(dirfd int, from, to string) error {
	return unix.Renameat2(dirfd, from, dirfd, to, unix.RENAME_NOREPLACE)
}

// openElsewhere reports whether anyone else has one of paths open. The kernel
// grants a write lease only on a file that nobody else has open, whatever
// account or container they are in. /proc cannot answer that: the open files of
// another account are hidden there. A filesystem without leases (a network
// disk) is an error, so the originals are kept.
func openElsewhere(ctx context.Context, paths []string) (bool, error) {
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		held, err := leaseRefused(p)
		if held || err != nil {
			return held, err
		}
	}
	return false, nil
}

func leaseRefused(path string) (bool, error) {
	// Without O_NONBLOCK the open waits, up to 45 s a file, for someone else's
	// lease to end.
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.EAGAIN) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	_, err = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK)
	if errors.Is(err, unix.EAGAIN) {
		return true, nil
	}
	if err != nil {
		return false, &os.PathError{Op: "lease", Path: path, Err: err}
	}
	_, err = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_UNLCK)
	return false, err
}
