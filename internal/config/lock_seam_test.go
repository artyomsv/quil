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
