package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/artyomsv/quil/internal/binswap"
)

// The daemon, every TUI, quil web and quil remote setup are separate processes
// that all change config.toml. Each reads the whole file, changes a part and
// writes the whole file back, so two at once would lose the change of the one
// that wrote first. They take one lock around those three steps.
const (
	// lockSuffix gives the lock a file of its own beside the config: every save
	// replaces config.toml, and a lock on a replaced file excludes nobody. The
	// file stays there, empty: removing it would let two processes hold it.
	lockSuffix = ".lock"

	// lockWait is far more than one holder needs, which only reads and writes a
	// small file, and short enough for a user who waits for a dialog.
	lockWait = 2 * time.Second
	lockPoll = 20 * time.Millisecond
)

var (
	// ErrLocked is a config that another process kept locked for all of the
	// wait. Nothing was changed.
	ErrLocked = errors.New("config.toml is being saved by another quil process; try again")
	// ErrLoad is a config.toml that exists and cannot be read or parsed. It is
	// never replaced.
	ErrLoad = errors.New("load config")
)

// lockFileFn is a seam: a test's disk has locks.
var lockFileFn = binswap.LockFile

// lockConfig takes the lock for the config at path. The system drops it when
// this process ends, also when it is killed. A disk without locks gets the lock
// that is made of file names; every process on that disk does the same. Any
// other failure is an error, because a save without the lock can undo another.
func lockConfig(path string, wait time.Duration) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	take := lockFileFn
	for end := time.Now().Add(wait); ; time.Sleep(lockPoll) {
		release, err := take(path + lockSuffix)
		switch {
		case err == nil:
			return release, nil
		case errors.Is(err, errors.ErrUnsupported):
			take = binswap.LockByName
		case !errors.Is(err, binswap.ErrLockHeld):
			return nil, fmt.Errorf("lock config.toml: %w", err)
		case time.Now().After(end):
			if err != binswap.ErrLockHeld { // it says which file is in the way
				return nil, fmt.Errorf("%w: %v", ErrLocked, err)
			}
			return nil, ErrLocked
		}
	}
}

// Update applies fn to the config ON DISK (load, change, save) under the lock
// that every writer of config.toml takes, and returns what it saved. It is the
// only correct way to write one section of a config another writer also owns.
//
// Save serialises the WHOLE struct, so saving a Config that was loaded at
// launch silently reverts every key written since. That is not hypothetical
// here: a remote install records the absolute path it installed to under
// [remote.hosts.<dest>], and the very next thing the TUI does is record the new
// destination — which, done from the launch-time snapshot, erased the path that
// makes attaching work at all. The symptom was a host that installed
// successfully and then offered to install again on the next launch, forever.
//
// A missing file is not an error: Load returns the defaults for one, which is
// exactly what a first write should be based on. An error of fn is returned as
// it is and nothing is written. fn must be quick, and must not call Update or
// Mutate itself: the lock excludes its own process too.
func Update(path string, fn func(*Config) error) (Config, error) {
	return update(path, lockWait, fn)
}

// Mutate is Update for a change that cannot fail.
func Mutate(path string, fn func(*Config)) error { return MutateWithin(path, lockWait, fn) }

// MutateWithin is Mutate with another limit for the wait for the lock.
func MutateWithin(path string, wait time.Duration, fn func(*Config)) error {
	_, err := update(path, wait, func(c *Config) error { fn(c); return nil })
	return err
}

func update(path string, wait time.Duration, fn func(*Config) error) (Config, error) {
	release, err := lockConfig(path, wait)
	if err != nil {
		return Config{}, err
	}
	defer release()
	cfg, err := Load(path)
	if err != nil && !os.IsNotExist(err) {
		return Config{}, fmt.Errorf("%w: %w", ErrLoad, err)
	}
	if err := fn(&cfg); err != nil {
		return Config{}, err
	}
	if err := Save(path, cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
