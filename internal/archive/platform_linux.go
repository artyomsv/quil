package archive

import (
	"context"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

func renameNoReplaceAt(dirfd int, from, to string) error {
	return unix.Renameat2(dirfd, from, dirfd, to, unix.RENAME_NOREPLACE)
}

// openElsewhere reports whether another process has one of paths open. The
// names are matched by their last element, which is unique (asideName), so a
// process that sees the file under another mount is found too. A process of
// another user cannot be inspected and is skipped.
func openElsewhere(ctx context.Context, paths []string) (bool, error) {
	names := make(map[string]bool, len(paths))
	for _, p := range paths {
		names[filepath.Base(p)] = true
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	if _, err := os.ReadDir("/proc/self/fd"); err != nil {
		return false, err // without it every process would look innocent
	}
	for _, p := range procs {
		if pid, err := strconv.Atoi(p.Name()); err != nil || pid == os.Getpid() {
			continue // Quil itself only reads these files
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		dir := filepath.Join("/proc", p.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // it exited, or it is another user's
		}
		for _, fd := range fds {
			if target, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && names[filepath.Base(target)] {
				return true, nil
			}
		}
	}
	return false, nil
}
