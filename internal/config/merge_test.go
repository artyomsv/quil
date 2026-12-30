package config_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/artyomsv/quil/internal/config"
)

func TestMergeChanged(t *testing.T) {
	launch := config.Default()
	current := config.Clone(launch)
	current.UI.SidebarWidth = 40                                               // outside the table's dialogs' usual path: still carries
	current.UI.UnfocusedDim = 0.35                                             // a float64 leaf
	current.Remote.Hosts = map[string]config.RemoteHost{"box": {Binary: "/q"}} // a map is never copied

	fresh := config.Default()
	fresh.UI.ScrollbackLines = 777 // the browser's change, untouched by the TUI
	fresh.Remote.Hosts = map[string]config.RemoteHost{"other": {Binary: "/o"}}

	config.MergeChanged(&fresh, launch, current, nil)
	if fresh.UI.SidebarWidth != 40 || fresh.UI.UnfocusedDim != 0.35 {
		t.Fatalf("TUI changes lost: %+v", fresh.UI)
	}
	if fresh.UI.ScrollbackLines != 777 {
		t.Fatal("an untouched field overwrote the fresh value")
	}
	if len(fresh.Remote.Hosts) != 1 || fresh.Remote.Hosts["other"].Binary != "/o" {
		t.Fatalf("another writer's map was replaced: %v", fresh.Remote.Hosts)
	}
}

func TestMergeChanged_ToggleBackKeepsFresh(t *testing.T) {
	launch := config.Default()
	current := config.Clone(launch) // the TUI flipped a value and flipped it back
	fresh := config.Default()
	fresh.Update.Auto = !launch.Update.Auto
	config.MergeChanged(&fresh, launch, current, nil)
	if fresh.Update.Auto == launch.Update.Auto {
		t.Fatal("a toggle-back overwrote the browser's value")
	}
}

// The sign-in row writes Auth and SharedClaudeConfig as one choice, so the
// exit save carries them as one leaf: the browser's "token" plus this TUI's
// "shared" must not land as the forbidden token + shared pair.
func TestMergeChanged_SignInFieldsMoveTogether(t *testing.T) {
	launch := config.Default()
	launch.Sandbox.Auth = string(config.SandboxAuthBrowser) // browser sign-in, own directory
	current := config.Clone(launch)
	current.Sandbox.SharedClaudeConfig = true // the TUI chose "shared": Auth stays browser
	fresh := config.Clone(launch)
	fresh.Sandbox.Auth = string(config.SandboxAuthToken) // the browser chose "token" meanwhile
	config.MergeChanged(&fresh, launch, current, nil)
	if got := fresh.Sandbox.DefaultSignIn(); got != "shared" {
		t.Fatalf("sign-in = %q (auth=%q shared=%v): the pair split", got, fresh.Sandbox.Auth, fresh.Sandbox.SharedClaudeConfig)
	}
}

func TestMergeChanged_UntouchedRemoteSurvives(t *testing.T) {
	launch := config.Default()
	current := config.Clone(launch)
	current.UI.ScrollbackLines = 5000
	fresh := config.Default()
	fresh.Remote.Hosts = map[string]config.RemoteHost{"gpu": {Binary: "/home/u/.local/bin/quil"}}
	config.MergeChanged(&fresh, launch, current, nil)
	if fresh.Remote.Hosts["gpu"].Binary == "" {
		t.Fatal("[remote] recorded behind the TUI's back was erased")
	}
}

// The list of another writer stays, and the changes of this TUI are done on it.
func TestMergeChanged_ListsChangeByOperation(t *testing.T) {
	launch := config.Default()
	launch.Destinations = []config.Destination{{Dest: "a"}, {Dest: "b"}}
	current := config.Clone(launch)
	current.Destinations = []config.Destination{{Dest: "a", Paused: true}, {Dest: "c"}}
	fresh := config.Clone(launch)
	fresh.Destinations = append(fresh.Destinations, config.Destination{Dest: "d", Name: "TEST"})
	config.MergeChanged(&fresh, launch, current, []config.DestinationOp{
		{Dest: "c", Kind: config.DestinationAdd},
		{Dest: "b", Kind: config.DestinationRemove},
		{Dest: "a", Kind: config.DestinationPause},
		{Dest: "d", Kind: config.DestinationAdd}, // there already: it keeps its name
	})
	want := []config.Destination{{Dest: "a", Paused: true}, {Dest: "d", Name: "TEST"}, {Dest: "c"}}
	if !slices.Equal(fresh.Destinations, want) {
		t.Errorf("destinations %+v, want %+v", fresh.Destinations, want)
	}
}

// MergeChanged leaves a list as it is on the disk. A new one in Config needs
// operations of its own, as [[destinations]] has, if the TUI can change it.
func TestMergeChanged_KnowsEveryList(t *testing.T) {
	known := map[string]bool{"Config.Destinations": true, "Config.Remote.Hosts": true} // the TUI never changes Hosts
	var walk func(path string, v reflect.Type)
	walk = func(path string, v reflect.Type) {
		switch v.Kind() {
		case reflect.Struct:
			for i := range v.NumField() {
				walk(path+"."+v.Field(i).Name, v.Field(i).Type)
			}
		case reflect.Slice, reflect.Map, reflect.Pointer:
			if !known[path] {
				t.Errorf("%s: a change by the TUI would be lost at exit", path)
			}
		}
	}
	walk("Config", reflect.TypeFor[config.Config]())
}

func TestClone_DoesNotShareReferences(t *testing.T) {
	c := config.Default()
	c.Destinations = []config.Destination{{Dest: "a"}}
	c.Remote.Hosts = map[string]config.RemoteHost{"a": {Binary: "/a"}}
	d := config.Clone(c)
	c.Destinations[0].Dest = "x"
	c.Remote.Hosts["a"] = config.RemoteHost{Binary: "/x"}
	if d.Destinations[0].Dest != "a" || d.Remote.Hosts["a"].Binary != "/a" {
		t.Fatal("Clone shares memory")
	}
}
