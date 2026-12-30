package binswap

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LockByName is LockFile for a filesystem without locks. It needs only that one
// of several exclusive creates of a name wins.
//
// The lock is the highest of the numbered files path.1, path.2 and so on. It is
// held until its file says "free", or until its owner, a process of this
// computer, is gone. To take it is to create the next number, which one process
// alone can do; so of any number that find a dead owner, one takes over. No file
// is judged first and removed after, which is what makes the usual takeover of
// a lock file unsafe.
//
// A process can be slow: it finds n free, and by the time it creates n+1 others
// have used n+1 and n+2, and removed n+1. Therefore it lists the numbers again
// after the create, and gives up when a higher one is there. For that the
// highest number is never removed by anyone but a creator that did not get the
// lock, and the others only after keepNumbers: a listing that takes less time
// cannot miss all of them.
//
// Whether an owner on another computer is alive nobody can say, so its lock is
// never taken over. The error wraps ErrLockHeld and names the file to delete.
func LockByName(path string) (release func(), err error) {
	top, err := topNumber(path)
	if err != nil {
		return nil, err
	}
	if top > 0 {
		if err := numberTaken(numbered(path, top)); err != nil {
			return nil, err
		}
	}
	return takeNumber(path, top+1)
}

const (
	numberHeld = "held"
	numberFree = "free" // as long as numberHeld, so one write replaces it

	keepNumbers = 10 * time.Minute
)

func numbered(path string, n uint64) string { return path + "." + strconv.FormatUint(n, 10) }

// takeNumber takes the lock as number n.
func takeNumber(path string, n uint64) (release func(), err error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("name the owner of a lock: %w", err)
	}
	name := numbered(path, n)
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil, ErrLockHeld
	}
	if err != nil {
		return nil, err
	}
	giveUp := func(err error) (func(), error) {
		f.Close()
		removeLock(name)
		return nil, err
	}
	if _, err := fmt.Fprintf(f, "%s %d %s\n", numberHeld, os.Getpid(), host); err != nil {
		return giveUp(err)
	}
	top, err := topNumber(path)
	if err != nil {
		return giveUp(err)
	}
	if top != n {
		return giveUp(ErrLockHeld)
	}
	removeOldNumbers(path, n)
	return func() {
		for range lockRemoveRetries {
			if _, err := f.WriteAt([]byte(numberFree), 0); err == nil {
				break
			}
			time.Sleep(lockRemoveRetryDelay)
		}
		f.Close()
	}, nil
}

// numberTaken is nil when the lock in the file name can be taken.
func numberTaken(name string) error {
	data, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrLockHeld // it changed since the listing
	}
	if err != nil {
		return err
	}
	fields := strings.Fields(string(data))
	if len(fields) > 0 && fields[0] == numberFree {
		return nil
	}
	if len(fields) != 3 || fields[0] != numberHeld {
		// Its creator is about to write the owner, or ended before it could.
		return fmt.Errorf("%w (%s names no owner; delete it if no Quil program runs)", ErrLockHeld, name)
	}
	pid, err := strconv.Atoi(fields[1])
	host, hostErr := os.Hostname()
	if err == nil && hostErr == nil && host == fields[2] && !processAlive(pid) {
		return nil
	}
	return fmt.Errorf("%w (process %s on %s; delete %s if no Quil program runs there)", ErrLockHeld, fields[1], fields[2], name)
}

// numbers calls each for every numbered file of path.
func numbers(path string, each func(n uint64, e fs.DirEntry)) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	prefix := filepath.Base(path) + "."
	for _, e := range entries {
		text, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok {
			continue
		}
		if n, err := strconv.ParseUint(text, 10, 63); err == nil && n > 0 && strconv.FormatUint(n, 10) == text {
			each(n, e)
		}
	}
	return nil
}

// topNumber is the highest number there is, 0 for none.
func topNumber(path string) (top uint64, err error) {
	err = numbers(path, func(n uint64, _ fs.DirEntry) { top = max(top, n) })
	return top, err
}

// removeOldNumbers compares times of the same disk, never this computer's clock.
func removeOldNumbers(path string, mine uint64) {
	own, err := os.Stat(numbered(path, mine))
	if err != nil {
		return
	}
	_ = numbers(path, func(n uint64, e fs.DirEntry) {
		if n >= mine {
			return
		}
		if info, err := e.Info(); err == nil && own.ModTime().Sub(info.ModTime()) > keepNumbers {
			os.Remove(numbered(path, n))
		}
	})
}
