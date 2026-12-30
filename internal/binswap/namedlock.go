package binswap

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LockByName is LockFile for a filesystem without locks. It needs only renames.
//
// The lock is the highest of the numbered folders path.1, path.2 and so on. It
// is held until its owner makes the file "free" in it, or until the owner, a
// process of this computer, is gone. To take it is to publish the next number,
// which one process alone can do; so of any number that find a dead owner, one
// takes over. No lock is judged first and removed after, which is what makes the
// usual takeover of a lock file unsafe.
//
// A number is a folder because of the rename that publishes it. The folder is
// complete before, with its owner in it, so a process that is killed at any
// moment leaves no number without an owner. And a folder never replaces one that
// has something in it, on any system: a file would, on Unix, and the hard link
// that would not is missing on just the disks this is for.
//
// A process can be slow: it finds n free, and by the time it publishes n+1
// others have used n+1 and n+2, and removed n+1. Therefore it lists the numbers
// again after that, and gives up when a higher one is there. For that the
// highest number is never removed, and the others only after keepNumbers: a
// listing that takes less time cannot miss all of them.
//
// Whether an owner on another computer is alive nobody can say, so its lock is
// never taken over. The error wraps ErrLockHeld and names the folder to delete.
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
	numberOwner = "owner" // the file with the owner's process id and computer
	numberFree  = "free"  // the empty file that ends the lock

	keepNumbers = 10 * time.Minute
)

func numbered(path string, n uint64) string { return path + "." + strconv.FormatUint(n, 10) }

// takeNumber takes the lock as number n.
func takeNumber(path string, n uint64) (release func(), err error) {
	tmp, err := prepareNumber(path)
	if err != nil {
		return nil, err
	}
	name := numbered(path, n)
	if err := publishNumber(tmp, name); err != nil {
		os.RemoveAll(tmp)
		return nil, err
	}
	release = func() {
		for range lockRemoveRetries {
			if os.WriteFile(filepath.Join(name, numberFree), nil, 0o600) == nil {
				return
			}
			time.Sleep(lockRemoveRetryDelay)
		}
	}
	top, err := topNumber(path)
	if err == nil && top != n {
		err = ErrLockHeld
	}
	if err != nil {
		// Freed, not removed: another process may have it in its listing.
		release()
		return nil, err
	}
	removeOldNumbers(path, n)
	return release, nil
}

// prepareNumber makes the folder of a number under a name that locks nothing.
func prepareNumber(path string) (tmp string, err error) {
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("name the owner of a lock: %w", err)
	}
	tmp = path + "." + rand.Text() + ".tmp"
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(tmp, numberOwner), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = fmt.Fprintf(f, "%d %s\n", os.Getpid(), host)
		_ = f.Sync() // for a power cut; not every disk of this kind can do it
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	return tmp, nil
}

// publishNumber gives tmp the name of a number, or returns ErrLockHeld when
// there is one. It tries again because on Windows a scanner that reads the new
// file holds up the rename.
func publishNumber(tmp, name string) error {
	for try := 1; ; try++ {
		err := os.Rename(tmp, name)
		if err == nil {
			return nil
		}
		if _, statErr := os.Lstat(name); statErr == nil {
			return ErrLockHeld
		}
		if try == lockRemoveRetries {
			return err
		}
		time.Sleep(lockRemoveRetryDelay)
	}
}

// numberTaken is nil when the lock with the folder name can be taken.
func numberTaken(name string) error {
	_, err := os.Stat(filepath.Join(name, numberFree))
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := os.ReadFile(filepath.Join(name, numberOwner))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		// Quil makes none like this. A damaged disk can.
		return fmt.Errorf("%w (%s names no owner; delete it if no Quil program runs)", ErrLockHeld, name)
	}
	pid, err := strconv.Atoi(fields[0])
	host, hostErr := os.Hostname()
	if err == nil && hostErr == nil && host == fields[1] && !processAlive(pid) {
		return nil
	}
	return fmt.Errorf("%w (process %s on %s; delete %s if no Quil program runs there)", ErrLockHeld, fields[0], fields[1], name)
}

// numberOf is the number that the name of a file beside path has, 0 for none.
func numberOf(path, name string) uint64 {
	text, ok := strings.CutPrefix(name, filepath.Base(path)+".")
	if !ok {
		return 0
	}
	n, err := strconv.ParseUint(text, 10, 63)
	if err != nil || strconv.FormatUint(n, 10) != text {
		return 0
	}
	return n
}

// topNumber is the highest number there is, 0 for none.
func topNumber(path string) (top uint64, err error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		top = max(top, numberOf(path, e.Name()))
	}
	return top, err
}

// removeOldNumbers also removes what a process that was killed in prepareNumber
// left. It compares times of the same disk, never this computer's clock.
func removeOldNumbers(path string, mine uint64) {
	own, err := os.Stat(numbered(path, mine))
	if err != nil {
		return
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return
	}
	for _, e := range entries {
		n := numberOf(path, e.Name())
		left := strings.HasPrefix(e.Name(), filepath.Base(path)+".") && strings.HasSuffix(e.Name(), ".tmp")
		if !e.IsDir() || n >= mine || n == 0 && !left {
			continue
		}
		if info, err := e.Info(); err == nil && own.ModTime().Sub(info.ModTime()) > keepNumbers {
			os.RemoveAll(filepath.Join(filepath.Dir(path), e.Name()))
		}
	}
}
