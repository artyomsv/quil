package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func stubLock(t *testing.T, err error) {
	t.Helper()
	prev := lockFileFn
	lockFileFn = func(string) (func(), error) { return nil, err }
	t.Cleanup(func() { lockFileFn = prev })
}

// On a disk without locks every overlapping change is kept too.
func TestUpdate_WithoutLocksOnTheDisk(t *testing.T) {
	stubLock(t, fmt.Errorf("TEST: %w", errors.ErrUnsupported))
	path := filepath.Join(t.TempDir(), "config.toml")
	const writers, saves = 4, 5
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range saves {
				err := MutateWithin(path, lockWait*10, func(c *Config) {
					c.Destinations = append(c.Destinations, Destination{Dest: fmt.Sprintf("TEST-%d-%d", w, n)})
				})
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	got, err := Load(path)
	if err != nil || len(got.Destinations) != writers*saves {
		t.Errorf("%d of %d changes in the file, %v", len(got.Destinations), writers*saves, err)
	}
}

// Any other failure of the lock writes nothing.
func TestUpdate_NeverWithoutTheLock(t *testing.T) {
	stubLock(t, syscall.ENOLCK)
	path := filepath.Join(t.TempDir(), "config.toml")
	err := Mutate(path, func(*Config) { t.Error("changed the config without the lock") })
	if !errors.Is(err, syscall.ENOLCK) || errors.Is(err, ErrLocked) {
		t.Errorf("got %v, want the lock's error", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("wrote the config: %v", err)
	}
}

// The flush happens under the lock and after the write, and a disk that does not
// confirm it is told apart from a change that was not made.
func TestUpdate_DurableOrNotConfirmed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	prev := flushFn
	t.Cleanup(func() { flushFn = prev })
	flushed := 0
	var answer error
	flushFn = func(p string) error {
		flushed++
		if got, err := Load(p); err != nil || got.Sync.Bucket != "TEST-bucket" {
			t.Errorf("flushed before the write: %+v, %v", got.Sync, err)
		}
		if _, err := lockConfig(p, 0); !errors.Is(err, ErrLocked) {
			t.Errorf("flushed without the lock: %v", err)
		}
		return answer
	}
	change := func(c *Config) { c.Sync.Bucket = "TEST-bucket" }
	if err := MutateDurable(path, change); err != nil {
		t.Error(err)
	}
	answer = errors.ErrUnsupported
	if err := MutateDurable(path, change); !errors.Is(err, ErrNotConfirmed) {
		t.Errorf("got %v, want ErrNotConfirmed", err)
	}
	if flushed != 2 {
		t.Errorf("%d flushes, want 2", flushed)
	}
	flushFn = prev
	if err := MutateDurable(path, change); err != nil {
		t.Errorf("on this disk: %v", err)
	}
}
