package main

import (
	"errors"
	"time"

	"github.com/artyomsv/quil/internal/config"
)

// exitSaveWait is how long an exit waits for another process that changes the
// config. Longer than the wait in a dialog, because there is no later moment to
// try again; a change takes milliseconds, so only a stuck disk uses it up. A
// variable for the tests.
var exitSaveWait = 5 * time.Second

// saveExitConfig writes, onto a fresh read of path, only the settings this
// TUI changed since launch (config.MergeChanged). The whole-struct save it
// replaces erased a change the browser or another TUI made meanwhile. ops are
// the changes of [[destinations]] that could not be saved when they were made.
func saveExitConfig(path string, launch, current config.Config, ops []config.DestinationOp) error {
	return config.MutateWithin(path, exitSaveWait, func(c *config.Config) {
		config.MergeChanged(c, launch, current, ops)
	})
}

// exitSaveFailed is the one line for the user after a failed exit save.
func exitSaveFailed(err error) string {
	if errors.Is(err, config.ErrLocked) {
		return "quil: your settings change was not saved, because another Quil program holds config.toml"
	}
	return "quil: your settings change was not saved: " + err.Error()
}
