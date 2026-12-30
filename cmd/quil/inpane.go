package main

import (
	"log"
	"os"
	"strings"

	"github.com/artyomsv/quil/internal/proctree"
	"github.com/artyomsv/quil/internal/pty"
)

// insideQuilPane reports whether this process runs in a pane of any Quil on this
// computer: production, dev or debug, with any QUIL_HOME.
//
// Two signals, because each can be missing. Every pane's program gets
// pty.PaneEnv, but a daemon from before that variable does not set it, and
// `env -i` or sudo takes it away. A daemon among this process's parents is there
// in all of these cases, but not once a parent has ended, as in a tmux server
// that was started in a pane; that one has kept the variable.
//
// What stays undetected: a session on another computer (ssh from a pane, also
// back to this one), a WSL or container shell that did not get the variable, and
// a process that has lost both signals.
func insideQuilPane() bool {
	if inPaneByEnv(os.Getenv) {
		return true
	}
	parents, err := proctree.Ancestors(os.Getpid())
	if err != nil {
		// Not a refusal: there would be no way to set sync up on such a system.
		log.Printf("look for a Quil daemon among the parent processes: %v", err)
	}
	return inPaneByParents(parents)
}

// inPaneByEnv: QUIL_PANE_ID is what an older daemon gives its AI panes, and what
// a sandbox pane's container gets.
func inPaneByEnv(getenv func(string) string) bool {
	return getenv(pty.PaneEnv) != "" || getenv("QUIL_PANE_ID") != ""
}

// inPaneByParents finds quild, quild.exe, quild-dev, quild-debug, and the
// quild.exe.old that an update leaves running.
func inPaneByParents(parents []proctree.ProcessEntry) bool {
	for _, p := range parents {
		name := strings.ToLower(p.Name[strings.LastIndexAny(p.Name, `/\`)+1:])
		if rest, ok := strings.CutPrefix(name, "quild"); ok && (rest == "" || rest[0] == '.' || rest[0] == '-') {
			return true
		}
	}
	return false
}
