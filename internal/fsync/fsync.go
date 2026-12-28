// Package fsync forces a directory's names to the disk. Syncing a file saves
// its content; the name it was created or renamed to belongs to the directory,
// and a power cut can still lose that.
package fsync

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// Dir flushes the names in the directory at path. On a filesystem that has no
// such call the error satisfies errors.Is(err, errors.ErrUnsupported): the
// names may be on the disk or not, and nobody can say. fs.ErrPermission means
// that the directory did not open.
func Dir(path string) error {
	if err := syncDir(path); err != nil {
		return &fs.PathError{Op: "sync", Path: path, Err: err}
	}
	return nil
}

// Up flushes each directory and every one above it, because any of them can be
// new. Links are resolved first: a new name is where the link leads.
//
// A directory that this account may neither open, nor write to, nor own holds
// no name of ours and is skipped. Any other one that does not flush is an error;
// a real failure is returned before an errors.ErrUnsupported.
func Up(dirs ...string) error { return up(Dir, dirs) }

func up(flush func(string) error, dirs []string) error {
	seen := map[string]bool{}
	var unsupported error
	for _, dir := range dirs {
		dir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		for ; !seen[dir]; dir = filepath.Dir(dir) {
			seen[dir] = true
			err := flush(dir)
			if errors.Is(err, fs.ErrPermission) {
				if notOurs(dir) {
					continue
				}
				err = fmt.Errorf("%w (%v)", errors.ErrUnsupported, err)
			}
			if errors.Is(err, errors.ErrUnsupported) {
				unsupported = err
			} else if err != nil {
				return err
			}
		}
	}
	return unsupported
}
