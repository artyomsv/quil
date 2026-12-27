// Package fsync forces a directory's names to the disk. Syncing a file saves
// its content; the name it was created or renamed to belongs to the directory,
// and a power cut can still lose that.
package fsync

import (
	"io/fs"
	"path/filepath"
)

// Dir flushes the names in the directory at path. On a filesystem that has no
// such call the error satisfies errors.Is(err, errors.ErrUnsupported): the
// names may be on the disk or not, and nobody can say.
func Dir(path string) error {
	if err := syncDir(path); err != nil {
		return &fs.PathError{Op: "sync", Path: path, Err: err}
	}
	return nil
}

// Up flushes each directory and every one above it, because any of them can be
// new. Links are resolved first: a new name is where the link leads. One that
// this account may not write to is skipped, since it holds no name of ours.
func Up(dirs ...string) error {
	seen := map[string]bool{}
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
			if err := Dir(dir); err != nil && writable(dir, err) {
				return err
			}
		}
	}
	return nil
}
