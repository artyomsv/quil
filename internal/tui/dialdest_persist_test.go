package tui

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/artyomsv/quil/internal/binswap"
	"github.com/artyomsv/quil/internal/config"
)

// TestPersistDestination_KeepsTheRecordedRemoteBinary is the regression for a
// silent config revert that made a successful install look like a failed one.
//
// The runtime-connect flow is: dial fails "no quil there" → install → the
// install records [remote.hosts.<dest>].binary, the absolute path that makes
// attaching work on a host whose non-interactive PATH cannot see ~/.local/bin
// → retry dial succeeds → adoptDest records the destination.
//
// That last step used to save the Model's LAUNCH-TIME config struct whole.
// config.Save serialises everything, so it reverted the binary path written
// seconds earlier — and the next launch dialled bare `quil`, got 127, and
// offered the install again. Forever, since each install ends by erasing its
// own result.
func TestPersistDestination_KeepsTheRecordedRemoteBinary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUIL_HOME", dir)
	path := config.ConfigPath()

	// The launch-time snapshot the Model holds: no remote hosts, because the
	// install has not happened yet when the TUI starts.
	launch := config.Default()
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}

	// The install, writing behind the Model's back exactly as runRemoteSetup
	// does — through a read-modify-write of the file, not the Model's copy.
	if err := config.Mutate(path, func(c *config.Config) {
		c.SetRemoteBinary("gpu01", "/home/artyom/.local/bin/quil")
	}); err != nil {
		t.Fatal(err)
	}

	m := &Model{cfg: launch}
	m.persistDestination("gpu01")

	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if bin := got.RemoteBinary("gpu01"); bin != "/home/artyom/.local/bin/quil" {
		t.Errorf("recorded remote binary = %q after persistDestination, want it "+
			"untouched.\nSaving the launch-time snapshot whole reverts every key "+
			"written since — the next attach dials bare quil, gets 127, and "+
			"offers the install it just finished.", bin)
	}
	if len(got.Destinations) != 1 || got.Destinations[0].Dest != "gpu01" {
		t.Errorf("Destinations = %v, want the host recorded", got.Destinations)
	}
}

// TestForgetDestination_KeepsTheRecordedRemoteBinary: disconnecting a host
// removes it from the attach list; it must not also forget where quil lives on
// it, or reconnecting later re-runs the whole install dance.
func TestForgetDestination_KeepsTheRecordedRemoteBinary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUIL_HOME", dir)
	path := config.ConfigPath()

	launch := config.Default()
	launch.Destinations = []config.Destination{{Dest: "gpu01"}, {Dest: "build02"}}
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}
	if err := config.Mutate(path, func(c *config.Config) {
		c.SetRemoteBinary("gpu01", "/opt/quil/bin/quil")
	}); err != nil {
		t.Fatal(err)
	}

	m := &Model{cfg: launch}
	m.forgetDestination("build02")

	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if bin := got.RemoteBinary("gpu01"); bin != "/opt/quil/bin/quil" {
		t.Errorf("recorded remote binary for the KEPT host = %q, want it "+
			"untouched by disconnecting a different one", bin)
	}
	if len(got.Destinations) != 1 || got.Destinations[0].Dest != "gpu01" {
		t.Errorf("Destinations = %v, want only gpu01 left", got.Destinations)
	}
}

// TestMutate_ReadsFromDiskNotFromTheCaller pins the property the two tests
// above depend on, so a future "simplify" back to load-less Save is caught
// here rather than in the install flow six steps away.
func TestMutate_ReadsFromDiskNotFromTheCaller(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUIL_HOME", dir)
	path := filepath.Join(dir, "config.toml")

	if err := config.Mutate(path, func(c *config.Config) {
		c.SetRemoteBinary("host", "/first")
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.Mutate(path, func(c *config.Config) {
		c.Destinations = append(c.Destinations, config.Destination{Dest: "host"})
	}); err != nil {
		t.Fatal(err)
	}

	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.RemoteBinary("host") != "/first" {
		t.Errorf("second Mutate lost the first's write: RemoteBinary = %q",
			got.RemoteBinary("host"))
	}
	if len(got.Destinations) != 1 {
		t.Errorf("Destinations = %v, want the second Mutate's write", got.Destinations)
	}
}

// Two TUIs start with the same hosts. One cannot save its change, because the
// other holds the file; the other then saves its own. When the first one exits,
// both changes are in the file.
func TestDeferredDestinationChange_KeepsTheOtherTUIsChange(t *testing.T) {
	a, b := config.Destination{Dest: "a"}, config.Destination{Dest: "b"}
	for _, c := range []struct {
		name     string
		launch   []config.Destination
		deferred func(*Model)
		other    func(*Model)
		want     []config.Destination
	}{
		{"add and add", nil,
			func(m *Model) { m.persistDestination("b") }, func(m *Model) { m.persistDestination("a") },
			[]config.Destination{a, b}},
		{"remove and add", []config.Destination{a},
			func(m *Model) { m.forgetDestination("a") }, func(m *Model) { m.persistDestination("b") },
			[]config.Destination{b}},
		{"pause and remove", []config.Destination{a, b},
			func(m *Model) { m.persistDestPaused("a", true) }, func(m *Model) { m.forgetDestination("b") },
			[]config.Destination{{Dest: "a", Paused: true}}},
		{"resume and pause of another", []config.Destination{{Dest: "a", Paused: true}, b},
			func(m *Model) { m.persistDestPaused("a", false) }, func(m *Model) { m.persistDestPaused("b", true) },
			[]config.Destination{a, {Dest: "b", Paused: true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := config.Default()
			home.Destinations = c.launch
			first, second, path := twoTUIs(t, home)
			release := holdConfig(t, path)
			c.deferred(first)
			release()
			c.other(second)
			exitSave(t, path, home, first)
			got, err := config.Load(path)
			if err != nil || !slices.Equal(got.Destinations, c.want) {
				t.Errorf("destinations %+v, %v; want %+v", got.Destinations, err, c.want)
			}
		})
	}
}

// A change that waits goes before a later one, or the old add would bring back
// the host that was removed after it.
func TestDeferredDestinationChange_KeepsTheOrder(t *testing.T) {
	home := config.Default()
	m, _, path := twoTUIs(t, home)
	release := holdConfig(t, path)
	m.persistDestination("gpu01")
	if !m.ConfigChanged() || len(m.PendingDestinations()) != 1 {
		t.Fatalf("waiting: %+v; the exit saves nothing", m.PendingDestinations())
	}
	release()
	m.forgetDestination("gpu01")
	if m.ConfigChanged() {
		t.Errorf("still waiting after a save: %+v", m.PendingDestinations())
	}
	exitSave(t, path, home, m)
	if got, err := config.Load(path); err != nil || len(got.Destinations) != 0 {
		t.Errorf("destinations %+v, %v; want none", got.Destinations, err)
	}
}

func twoTUIs(t *testing.T, launch config.Config) (first, second *Model, path string) {
	t.Helper()
	t.Setenv("QUIL_HOME", t.TempDir())
	path = config.ConfigPath()
	if err := config.Save(path, launch); err != nil {
		t.Fatal(err)
	}
	// "TEST-home" is no host of the list: a pause of the home host is not saved.
	return &Model{cfg: config.Clone(launch), homeDest: "TEST-home"}, &Model{cfg: config.Clone(launch), homeDest: "TEST-home"}, path
}

func holdConfig(t *testing.T, path string) (release func()) {
	t.Helper()
	release, err := binswap.LockFile(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// exitSave is what cmd/quil does with the final Model.
func exitSave(t *testing.T, path string, launch config.Config, m *Model) {
	t.Helper()
	err := config.Mutate(path, func(c *config.Config) {
		config.MergeChanged(c, launch, m.Config(), m.PendingDestinations())
	})
	if err != nil {
		t.Fatal(err)
	}
}
