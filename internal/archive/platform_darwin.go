package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func renameNoReplaceAt(dirfd int, from, to string) error {
	return unix.RenameatxNp(dirfd, from, dirfd, to, unix.RENAME_EXCL)
}

const batch = 200 // paths for one command, far below the argument limit

// openElsewhere reports whether another process has one of paths open. macOS has no
// /proc; lsof is part of the system. It exits with 1 when a file is not open,
// and says nothing then.
//
// It does not show what another account has open, and the lease that answers this
// on Linux needs an entitlement here. So othersCanWrite rules those out first.
func openElsewhere(ctx context.Context, paths []string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := othersCanWrite(ctx, paths); err != nil {
		return false, err
	}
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

var (
	aclLine   = regexp.MustCompile(`(?m)^ \d+: `)
	agentLine = regexp.MustCompile(`(?mi)^ *(\d+) .*(claude|codex)`)
)

// othersCanWrite is an error when another account may write to one of paths, by
// its mode or an access list. Root always may, so an agent that another account
// runs now (sudo keeps HOME on macOS) is an error too.
func othersCanWrite(ctx context.Context, paths []string) error {
	for _, p := range paths {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return &os.PathError{Op: "lstat", Path: p, Err: err}
		}
		if int(st.Uid) != os.Getuid() || st.Mode&0o022 != 0 {
			return fmt.Errorf("%s: another account can write to it", p)
		}
	}
	for part := range slices.Chunk(paths, batch) {
		out, err := exec.CommandContext(ctx, "/bin/ls", append([]string{"-led", "--"}, part...)...).Output()
		if err != nil {
			return fmt.Errorf("ls: %w", err)
		}
		if aclLine.Match(out) {
			return errors.New("a session file has an access list")
		}
	}
	out, err := exec.CommandContext(ctx, "/bin/ps", "-axww", "-o", "uid=,command=").Output()
	if err != nil {
		return fmt.Errorf("ps: %w", err)
	}
	if uid := foreignAgent(out, os.Getuid()); uid != "" {
		return fmt.Errorf("account %s runs an agent", uid)
	}
	return nil
}

// foreignAgent returns the account, other than self, that runs an agent.
func foreignAgent(ps []byte, self int) string {
	for _, m := range agentLine.FindAllSubmatch(ps, -1) {
		if uid := string(m[1]); uid != strconv.Itoa(self) {
			return uid
		}
	}
	return ""
}
