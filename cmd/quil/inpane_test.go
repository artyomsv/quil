package main

import (
	"testing"

	"github.com/artyomsv/quil/internal/proctree"
)

func TestInPaneByEnv(t *testing.T) {
	for name, want := range map[string]bool{"QUIL_PANE": true, "QUIL_PANE_ID": true, "QUIL_HOME": false} {
		got := inPaneByEnv(func(v string) string {
			if v == name {
				return "1"
			}
			return ""
		})
		if got != want {
			t.Errorf("%s set: %v, want %v", name, got, want)
		}
	}
}

func TestInPaneByParents(t *testing.T) {
	for name, want := range map[string]bool{
		"quild": true, "quild.exe": true, "Quild.EXE": true, "quild-dev": true, "quild-debug.exe": true,
		"quild.exe.old": true, "quild.exe.old.2": true, "/opt/my tools/quild": true, `C:\q\quild.exe`: true,
		"quil": false, "quil.exe": false, "quilding": false, "bash": false, "": false,
	} {
		parents := []proctree.ProcessEntry{{Name: "bash"}, {Name: name}, {Name: "init"}}
		if got := inPaneByParents(parents); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	if inPaneByParents(nil) {
		t.Error("no parents known: reported a pane")
	}
}

// Nothing is asked, sent or changed before the refusal. The other two commands
// show no secret and stay.
func TestSyncSetup_RefusedInAPane(t *testing.T) {
	r := newSyncRig(t)
	syncInPaneFn = func() bool { return true }
	if code := runSyncCommand([]string{"quil", "sync", "setup"}, &r.out, &r.errOut); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	assertSays(t, r.errOut.String(), "normal terminal window", "all connected clients", "saved on disk")
	if r.out.Len() != 0 || len(r.sent) != 0 || len(r.lines) != 4 || len(r.secrets) != 2 {
		t.Errorf("printed %q, sent %v, %d lines and %d secrets left", r.out.String(), r.sent, len(r.lines), len(r.secrets))
	}
	for _, sub := range []string{"status", "off"} {
		if code := runSyncCommand([]string{"quil", "sync", sub}, &r.out, &r.errOut); code != 0 {
			t.Errorf("%s: exit %d: %s", sub, code, r.errOut.String())
		}
	}
}

func TestSyncSetup_TheVariableAloneRefuses(t *testing.T) {
	r := newSyncRig(t)
	syncInPaneFn = insideQuilPane
	t.Setenv("QUIL_PANE", "1")
	if code := r.run(); code != 1 || len(r.sent) != 0 {
		t.Errorf("exit %d, sent %v", code, r.sent)
	}
	assertSays(t, r.errOut.String(), syncNotInPane)
}

func TestSyncOff_ShowsTheWarning(t *testing.T) {
	r := newSyncRig(t)
	r.off.Warning = "CANARY not confirmed"
	if code := runSyncCommand([]string{"quil", "sync", "off"}, &r.out, &r.errOut); code != 0 {
		t.Errorf("exit %d", code)
	}
	assertSays(t, r.out.String(), "Sync is off.", "Warning: CANARY not confirmed.")
}
