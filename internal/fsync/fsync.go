// Package fsync forces a directory's names to the disk. Syncing a file saves
// its content; the name it was created or renamed to belongs to the directory,
// and a power cut can still lose that.
package fsync

import "io/fs"

// Dir flushes the names in the directory at path. A filesystem that has no
// such call is not an error. A directory this account may not open is, and
// satisfies errors.Is(err, fs.ErrPermission).
func Dir(path string) error {
	if err := syncDir(path); err != nil {
		return &fs.PathError{Op: "sync", Path: path, Err: err}
	}
	return nil
}
