package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/binswap"
	"github.com/artyomsv/quil/internal/config"
)

// AC-3: a browser change written between launch and exit survives a TUI exit
// that changed a different setting; the TUI's change lands too.
func TestSaveExitConfig_KeepsAConcurrentChange(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	path := config.ConfigPath()
	launch := config.Default()
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}
	// The browser saves while the TUI runs.
	if err := config.Mutate(path, func(c *config.Config) { c.UI.ScrollbackLines = 4242 }); err != nil {
		t.Fatal(err)
	}
	current := config.Clone(launch)
	current.Logging.Level = "debug"
	if err := saveExitConfig(path, launch, current, nil); err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.UI.ScrollbackLines != 4242 || got.Logging.Level != "debug" {
		t.Fatalf("scrollback %d, level %q", got.UI.ScrollbackLines, got.Logging.Level)
	}
}

// A destination connected at runtime (written by dialdest.go at once)
// survives the exit save when the browser changed an unrelated row.
func TestSaveExitConfig_RuntimeDestinationSurvives(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	path := config.ConfigPath()
	launch := config.Default()
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}
	current := config.Clone(launch)
	current.Destinations = []config.Destination{{Name: "gpu", Dest: "u@gpu"}}
	if err := config.Mutate(path, func(c *config.Config) { c.Destinations = current.Destinations }); err != nil {
		t.Fatal(err)
	}
	if err := config.Mutate(path, func(c *config.Config) { c.Update.Check = !c.Update.Check }); err != nil {
		t.Fatal(err)
	}
	if err := saveExitConfig(path, launch, current, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := config.Load(path)
	if len(got.Destinations) != 1 || got.Destinations[0].Dest != "u@gpu" || got.Update.Check == launch.Update.Check {
		t.Fatalf("destinations %v, check %v", got.Destinations, got.Update.Check)
	}
}

// The daemon writes [sync] at set-up, while a TUI that started before it holds a
// config without one: its exit save must not put that back.
func TestSaveExitConfig_KeepsSyncSetUpMeanwhile(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	path := config.ConfigPath()
	launch := config.Default()
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}
	want := config.SyncConfig{
		Enabled: true, Endpoint: "https://TEST-storage", Region: "test-region",
		Bucket: "test-bucket", Prefix: "test-prefix", SessionInterval: "5m",
	}
	if err := config.Mutate(path, func(c *config.Config) { c.Sync = want }); err != nil {
		t.Fatal(err)
	}
	current := config.Clone(launch)
	current.Logging.Level = "debug"
	if err := saveExitConfig(path, launch, current, nil); err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Sync != want || got.Logging.Level != "debug" {
		t.Fatalf("sync %+v, level %q", got.Sync, got.Logging.Level)
	}
}

// The exit comes while the set-up of sync is between its read and its write of
// the file, for longer than a dialog waits: both changes are there at the end.
func TestSaveExitConfig_OverlapsTheSetUpsCommit(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	path := config.ConfigPath()
	launch := config.Default()
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}
	inside, setUp := make(chan struct{}), make(chan error, 1)
	go func() {
		setUp <- config.Mutate(path, func(c *config.Config) {
			close(inside)
			time.Sleep(2500 * time.Millisecond)
			c.Sync.Enabled, c.Sync.Bucket = true, "test-bucket"
		})
	}()
	<-inside
	current := config.Clone(launch)
	current.Logging.Level = "debug"
	if err := saveExitConfig(path, launch, current, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-setUp; err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(path)
	if err != nil || !got.Sync.Enabled || got.Sync.Bucket != "test-bucket" || got.Logging.Level != "debug" {
		t.Fatalf("sync %+v, level %q, %v", got.Sync, got.Logging.Level, err)
	}
}

// A lock that stays held: nothing is written past it, and the user is told.
func TestSaveExitConfig_NeverPastAHeldLock(t *testing.T) {
	t.Setenv("QUIL_HOME", t.TempDir())
	prev := exitSaveWait
	exitSaveWait = 100 * time.Millisecond
	t.Cleanup(func() { exitSaveWait = prev })
	path := config.ConfigPath()
	release, err := binswap.LockFile(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	launch := config.Default()
	current := config.Clone(launch)
	current.Logging.Level = "debug"
	err = saveExitConfig(path, launch, current, nil)
	if !errors.Is(err, config.ErrLocked) {
		t.Fatalf("got %v, want ErrLocked", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("wrote config.toml: %v", err)
	}
	if text := exitSaveFailed(err); !strings.Contains(text, "was not saved") || strings.Contains(text, "\n") {
		t.Errorf("the user reads %q", text)
	}
}
