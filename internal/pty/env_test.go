package pty

import (
	"slices"
	"testing"
)

// Also a pane whose plugin adds nothing: a terminal.
func TestPaneEnv_MarksEveryPane(t *testing.T) {
	for _, extra := range [][]string{nil, {"TEST=1"}} {
		if got, want := paneEnv(extra), append([]string{"QUIL_PANE=1"}, extra...); !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}
