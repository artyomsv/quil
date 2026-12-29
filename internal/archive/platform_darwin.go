package archive

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

func renameNoReplaceAt(dirfd int, from, to string) error {
	return unix.RenameatxNp(dirfd, from, dirfd, to, unix.RENAME_EXCL)
}

// openElsewhere has no answer on macOS, so the originals are always kept. lsof
// shows only what this account has open, root can write to any file under any
// process name, and the lease that answers this on Linux needs an entitlement.
func openElsewhere(context.Context, []string) (bool, error) { return false, errors.ErrUnsupported }
