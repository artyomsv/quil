package config_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/binswap"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
)

// holdConfigLock keeps path's lock as another process would: the lock excludes
// two openings of the file, whoever made them.
func holdConfigLock(t *testing.T, path string) (release func()) {
	t.Helper()
	release, err := binswap.LockFile(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// Every overlapping change must be in the file at the end.
func TestUpdate_OverlappingSavesKeepEveryChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const writers, saves = 6, 5
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range saves {
				err := config.Mutate(path, func(c *config.Config) {
					c.Destinations = append(c.Destinations, config.Destination{Dest: fmt.Sprintf("TEST-%d-%d", w, n)})
				})
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Destinations) != writers*saves {
		t.Errorf("%d of %d changes in the file", len(got.Destinations), writers*saves)
	}
}

func TestUpdate_WaitsForTheHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	release := holdConfigLock(t, path)
	done := make(chan error, 1)
	go func() { done <- config.Mutate(path, func(c *config.Config) { c.UI.ScrollbackLines = 4321 }) }()
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, err := config.Load(path); err != nil || got.UI.ScrollbackLines != 4321 {
		t.Errorf("scrollback %d, %v", got.UI.ScrollbackLines, err)
	}
}

func TestUpdate_GivesUpOnAHeldLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	defer holdConfigLock(t, path)()
	start := time.Now()
	err := config.Mutate(path, func(*config.Config) { t.Error("changed the config without the lock") })
	if !errors.Is(err, config.ErrLocked) {
		t.Fatalf("got %v, want ErrLocked", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("gave up after %v", d)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("wrote the config: %v", err)
	}
}

func TestUpdate_ARefusedChangeWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	refused := errors.New("TEST refused")
	if _, err := config.Update(path, func(*config.Config) error { return refused }); err != refused {
		t.Fatalf("got %v, want the error of the change as it is", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("wrote the config: %v", err)
	}
	// The lock is free again.
	got, err := config.Update(path, func(c *config.Config) error { c.UI.ScrollbackLines = 4321; return nil })
	if err != nil || got.UI.ScrollbackLines != 4321 {
		t.Errorf("scrollback %d, %v", got.UI.ScrollbackLines, err)
	}
}

func TestUpdate_KeepsAFileThatDoesNotParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[ui\nbroken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.Mutate(path, func(*config.Config) {}); !errors.Is(err, config.ErrLoad) {
		t.Fatalf("got %v, want ErrLoad", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "[ui\nbroken" {
		t.Errorf("file is %q, %v", b, err)
	}
}

// Every file in the Quil home must be one the access-list check knows.
func TestUpdate_LeavesOnlyFilesOfTheQuilHome(t *testing.T) {
	dir := t.TempDir()
	if err := config.Mutate(filepath.Join(dir, "config.toml"), func(*config.Config) {}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("%d files, want the config and its lock", len(entries))
	}
	// The names on a disk without locks.
	for _, name := range []string{"config.toml.lock.12", "config.toml.lock.TESTTEXT.tmp"} {
		if !ipc.IsQuilHomeEntry(name) {
			t.Errorf("%s is not known as a file of quil", name)
		}
	}
	for _, e := range entries {
		if !ipc.IsQuilHomeEntry(e.Name()) {
			t.Errorf("%s is not known as a file of quil", e.Name())
		}
	}
}

// A save outside the lock brings the lost changes back.
func TestUpdate_IsTheOnlyWayToSave(t *testing.T) {
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p)
			if err == nil && strings.Contains(string(b), "config.Save(") {
				t.Errorf("%s calls config.Save: use config.Update or config.Mutate", p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
