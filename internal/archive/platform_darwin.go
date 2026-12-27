package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func renameNoReplaceAt(dirfd int, from, to string) error {
	return unix.RenameatxNp(dirfd, from, dirfd, to, unix.RENAME_EXCL)
}

// openElsewhere reports whether another process has one of paths open. macOS has no
// /proc; lsof is part of the system. It exits with 1 when a file is not open,
// and says nothing then.
//
// It does not show the files of another account. So a file that another
// account may write to is an error, and the originals are kept. A process of
// root stays invisible.
func openElsewhere(ctx context.Context, paths []string) (bool, error) {
	for _, p := range paths {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return false, &os.PathError{Op: "lstat", Path: p, Err: err}
		}
		if int(st.Uid) != os.Getuid() || st.Mode&0o022 != 0 {
			return false, fmt.Errorf("%s: another account can write to it", p)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	const batch = 200                       // far below the argument limit
	self := "p" + strconv.Itoa(os.Getpid()) // Quil itself only reads these files
	for len(paths) > 0 {
		n := min(batch, len(paths))
		var out, errOut bytes.Buffer
		cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", append([]string{"-w", "-F", "p", "--"}, paths[:n]...)...)
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		for line := range strings.Lines(out.String()) {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "p") && line != self {
				return true, nil
			}
		}
		var exit *exec.ExitError
		if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1 || errOut.Len() > 0) {
			return false, fmt.Errorf("lsof: %w", err)
		}
		paths = paths[n:]
	}
	return false, nil
}
