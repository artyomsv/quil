//go:build !linux && !darwin && !windows

package archive

import (
	"context"
	"errors"
	"os"
)

// Quil has no way here to rename without replacing, or to ask who has a file
// open. publish then works only with hard links, and RemoveOriginals keeps the
// originals.
func renameNoReplace(_ *os.Root, _, _, _ string) error { return errors.ErrUnsupported }

func openElsewhere(context.Context, []string) (bool, error) { return false, errors.ErrUnsupported }
