package main

import (
	"errors"
	"log"

	"github.com/artyomsv/quil/internal/config"
)

// saveExitConfig writes, onto a fresh read of path, only the settings this
// TUI changed since launch (config.MergeChanged). The whole-struct save it
// replaces erased a change the browser or another TUI made meanwhile.
// [remote] needs no special case any more: the TUI never changes it, so
// MergeChanged never copies it.
//
// A process that keeps the config locked must neither hold up the exit nor cost
// the user the change, so after the bounded wait it is saved all the same.
func saveExitConfig(path string, launch, current config.Config) error {
	merge := func(c *config.Config) { config.MergeChanged(c, launch, current) }
	err := config.Mutate(path, merge)
	if errors.Is(err, config.ErrLocked) {
		log.Print("config: another process keeps config.toml locked; saving without the lock")
		return config.MutateWithoutLock(path, merge)
	}
	return err
}
