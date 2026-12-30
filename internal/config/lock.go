package config

import (
	"errors"
	"fmt"
	"log"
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
	// small file, and short enough for a user who waits for a dialog or an exit.
	lockWait = 2 * time.Second
	lockPoll = 20 * time.Millisecond
)

var (
	// ErrLocked is a config that another process kept locked for all of
	// lockWait. Nothing was changed.
	ErrLocked = errors.New("config.toml is being saved by another quil process; try again")
	// ErrLoad is a config.toml that exists and cannot be read or parsed. It is
	// never replaced.
	ErrLoad = errors.New("load config")
)

// lockConfig takes the lock for the config at path. The system drops it when
// this process ends, also when it is killed.
func lockConfig(path string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	for end := time.Now().Add(lockWait); ; time.Sleep(lockPoll) {
		release, err := binswap.LockFile(path + lockSuffix)
		if err == nil {
			return release, nil
		}
		if !errors.Is(err, binswap.ErrLockHeld) {
			// Some network disks have no locks. A save without one is what
			// everybody had before; no save at all would be worse.
			log.Printf("config: saving without a lock: %v", err)
			return func() {}, nil
		}
		if time.Now().After(end) {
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
	release, err := lockConfig(path)
	if err != nil {
		return Config{}, err
	}
	defer release()
	return updateUnlocked(path, fn)
}

// Mutate is Update for a change that cannot fail.
func Mutate(path string, fn func(*Config)) error {
	_, err := Update(path, func(c *Config) error { fn(c); return nil })
	return err
}

// MutateWithoutLock is Mutate for the one caller that has no later moment to
// try again: a TUI that exits while another process keeps the lock. A change
// saved at the same moment may be lost; its own would be lost for certain.
func MutateWithoutLock(path string, fn func(*Config)) error {
	_, err := updateUnlocked(path, func(c *Config) error { fn(c); return nil })
	return err
}

func updateUnlocked(path string, fn func(*Config) error) (Config, error) {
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
