package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/claudehook"
)

// stubClaudeBinary makes the plugin's claude command resolve to a real file
// whose `--version` answers version. An empty version means no claude is
// installed. Returns a counter of the probes run.
func stubClaudeBinary(t *testing.T, dir, version string) *int {
	t.Helper()
	probes := new(int)
	origLook, origVer := claudeLookPathFn, claudeVersionFn
	t.Cleanup(func() { claudeLookPathFn, claudeVersionFn = origLook, origVer })
	if version == "" {
		claudeLookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
		claudeVersionFn = func(context.Context, string) (string, error) {
			*probes++
			return "", errors.New("no claude")
		}
		return probes
	}
	bin := filepath.Join(dir, "claude.exe")
	if err := os.WriteFile(bin, []byte("x"), 0o600); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	claudeLookPathFn = func(string) (string, error) { return bin, nil }
	claudeVersionFn = func(_ context.Context, got string) (string, error) {
		*probes++
		if got != bin {
			t.Errorf("probed %q, want the resolved binary %q", got, bin)
		}
		return version, nil
	}
	return probes
}

// TestClaudeHookForms_ProbesOncePerBinary: the probe runs on the spawn path,
// which during a restore runs before the daemon listens, so N claude panes
// must cost one `claude --version`, not N.
func TestClaudeHookForms_ProbesOncePerBinary(t *testing.T) {
	probes := stubClaudeBinary(t, t.TempDir(), "2.1.339 (Claude Code)\n")
	var f claudeHookForms
	for i := 0; i < 3; i++ {
		if !f.execForm("claude") {
			t.Fatalf("call %d: execForm = false, want true for 2.1.339", i)
		}
	}
	if *probes != 1 {
		t.Errorf("probes = %d, want 1", *probes)
	}
}

// TestClaudeHookForms_UpgradeInPlaceIsProbedAgain: the native installer
// rewrites the binary in place, so a cached answer must not outlive the file
// it was asked of.
func TestClaudeHookForms_UpgradeInPlaceIsProbedAgain(t *testing.T) {
	dir := t.TempDir()
	probes := stubClaudeBinary(t, dir, "2.1.120 (Claude Code)")
	var f claudeHookForms
	if f.execForm("claude") {
		t.Fatal("execForm = true for 2.1.120, which predates the exec form")
	}
	bin := filepath.Join(dir, "claude.exe")
	if err := os.WriteFile(bin, []byte("upgraded"), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(bin, later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	claudeVersionFn = func(context.Context, string) (string, error) {
		*probes++
		return "2.1.339 (Claude Code)", nil
	}
	if !f.execForm("claude") {
		t.Error("execForm = false after an upgrade to 2.1.339")
	}
	if *probes != 2 {
		t.Errorf("probes = %d, want 2", *probes)
	}
}

// TestClaudeHookForms_FailuresKeepTheShellForm: every failure answers the
// shell form, the form every pane got before; a failed probe is remembered so
// later spawns do not each pay the timeout.
func TestClaudeHookForms_FailuresKeepTheShellForm(t *testing.T) {
	t.Run("not installed", func(t *testing.T) {
		probes := stubClaudeBinary(t, "", "")
		var f claudeHookForms
		if f.execForm("claude") {
			t.Error("execForm = true with no claude on PATH")
		}
		if *probes != 0 {
			t.Errorf("probes = %d, want 0 when nothing resolved", *probes)
		}
	})
	t.Run("probe fails", func(t *testing.T) {
		probes := stubClaudeBinary(t, t.TempDir(), "2.1.339 (Claude Code)")
		claudeVersionFn = func(context.Context, string) (string, error) {
			*probes++
			return "", context.DeadlineExceeded
		}
		var f claudeHookForms
		for i := 0; i < 2; i++ {
			if f.execForm("claude") {
				t.Error("execForm = true although the probe failed")
			}
		}
		if *probes != 1 {
			t.Errorf("probes = %d, want 1: a failed probe is remembered", *probes)
		}
	})
}

// TestClaudeHookForms_HungLookupFallsBackInTime: the lookup and stat run
// before the cache can answer, so a claude on a dead network mount must not
// park the spawn. The answer is the shell form, nothing is probed, and nothing
// is cached, so a later spawn asks again.
func TestClaudeHookForms_HungLookupFallsBackInTime(t *testing.T) {
	probes := stubClaudeBinary(t, t.TempDir(), "2.1.339 (Claude Code)")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	claudeLookPathFn = func(string) (string, error) {
		<-release
		return "", exec.ErrNotFound
	}
	origTimeout := claudeLocateTimeout
	claudeLocateTimeout = 50 * time.Millisecond
	t.Cleanup(func() { claudeLocateTimeout = origTimeout })

	var f claudeHookForms
	done := make(chan bool, 1)
	go func() { done <- f.execForm("claude") }()
	select {
	case got := <-done:
		if got {
			t.Error("execForm = true although the lookup never answered")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execForm waited on a lookup that never answers")
	}
	if *probes != 0 {
		t.Errorf("probes = %d, want 0", *probes)
	}
	if len(f.known) != 0 {
		t.Errorf("cached %v for a lookup that never answered", f.known)
	}
}

// TestRunClaudeVersion_ReadsTheBinarysAnswer runs the real probe (every other
// test replaces it) against a script standing in for claude.
func TestRunClaudeVersion_ReadsTheBinarysAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as the fake claude")
	}
	bin := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\n[ \"$1\" = --version ] && echo '2.1.339 (Claude Code)'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeVersionTimeout)
	defer cancel()
	out, err := runClaudeVersion(ctx, bin)
	if err != nil {
		t.Fatalf("runClaudeVersion: %v", err)
	}
	if !claudehook.SupportsExecForm(out) {
		t.Errorf("output %q did not read as 2.1.339", out)
	}
}

// spawnedHook spawns a fresh claude pane through spawnPane and returns the
// hook entry its --settings file registers for SessionStart.
func spawnedHook(t *testing.T, version string) hookEntryJSON {
	t.Helper()
	d := newTestDaemon(t)
	withClaudePlugin(t, d)
	stubResumeSeams(t, claudehook.SessionRecord{}, probeNothing)
	stubClaudeBinary(t, t.TempDir(), version)
	origExe := quildExeFn
	t.Cleanup(func() { quildExeFn = origExe })
	exe := filepath.Join(t.TempDir(), "quil dir", "quild.exe")
	quildExeFn = func() (string, error) { return exe, nil }

	pane := &Pane{ID: "pane-0000c1a1", Type: "claude-code", PluginState: map[string]string{}}
	fs := &fakeSession{}
	if err := d.spawnPane(pane, fs, false); err != nil {
		t.Fatalf("spawnPane: %v", err)
	}
	var settings string
	for i, a := range fs.startArgs {
		if a == "--settings" && i+1 < len(fs.startArgs) {
			settings = fs.startArgs[i+1]
		}
	}
	if settings == "" {
		t.Fatalf("start args = %q, want --settings <file>", fs.startArgs)
	}
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []hookEntryJSON `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(body, &s); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	ms := s.Hooks["SessionStart"]
	if len(ms) != 1 || len(ms[0].Hooks) != 1 {
		t.Fatalf("SessionStart = %+v, want one hook", ms)
	}
	got := ms[0].Hooks[0]
	got.exe = exe
	return got
}

type hookEntryJSON struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
	exe     string
}

// TestSpawnPane_ClaudeHookFormFollowsTheVersion drives the decision through
// the spawn, because the version helper and the settings builder each pass on
// their own while the spawn could still hand the old form to every pane.
// Issue #296: a shell-form hook never runs under PowerShell.
func TestSpawnPane_ClaudeHookFormFollowsTheVersion(t *testing.T) {
	t.Run("new claude gets the exec form", func(t *testing.T) {
		h := spawnedHook(t, "2.1.339 (Claude Code)")
		if h.Command != h.exe || len(h.Args) != 1 || h.Args[0] != "claude-hook" {
			t.Errorf("hook = %q %q, want %q [claude-hook]", h.Command, h.Args, h.exe)
		}
	})
	t.Run("old claude keeps the shell form", func(t *testing.T) {
		h := spawnedHook(t, "2.1.138 (Claude Code)")
		if want := `"` + h.exe + `" claude-hook`; h.Command != want || len(h.Args) != 0 {
			t.Errorf("hook = %q %q, want %q with no args", h.Command, h.Args, want)
		}
	})
}
