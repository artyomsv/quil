//go:build !windows

package fsync

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	err = d.Sync()
	if errors.Is(err, syscall.EROFS) {
		return nil // nobody makes a name on a read-only disk
	}
	for _, no := range []error{syscall.EINVAL, syscall.ENOTSUP, syscall.EACCES, syscall.EPERM} {
		if errors.Is(err, no) {
			// %v: the cause must not read as a refused open.
			return fmt.Errorf("%w (%v)", errors.ErrUnsupported, err)
		}
	}
	return err
}

// notOurs reports whether this account can neither make names in path now nor
// have made some before it changed the mode.
func notOurs(path string) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil || int(st.Uid) == os.Geteuid() {
		return false
	}
	err := unix.Access(path, unix.W_OK)
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EROFS)
}
