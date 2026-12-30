package pty

// PaneEnv is set in the environment of every program that starts in a Quil
// pane, of any kind. `quil sync setup` refuses to show a key there. QUIL_PANE_ID
// is something else: only AI panes have it, and their hooks act on it.
const PaneEnv = "QUIL_PANE"

// paneEnv is what a session adds to the daemon's environment. extra comes last,
// so it wins.
func paneEnv(extra []string) []string {
	return append([]string{PaneEnv + "=1"}, extra...)
}
