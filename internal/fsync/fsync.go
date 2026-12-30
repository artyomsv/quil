// Package fsync forces a directory's names to the disk. Syncing a file saves
// its content; the name it was created or renamed to belongs to the directory,
// and a power cut can still lose that.
package fsync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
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

// File flushes the content of the file at path and its name, and with it a
// rename to that name. It does not look further up: use it when the directory
// was there before. The error is errors.ErrUnsupported as for Dir.
func File(path string) error {
	// Opened for writing because Windows refuses to flush a read-only handle.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return Dir(filepath.Dir(path))
}

// Up flushes each directory and every one above it, because any of them can be
// new. Links are resolved first: a new name is where the link leads.
//
// A directory that this account may neither open, nor write to, nor own holds
// no name of ours and is skipped. Any other one that does not flush is an error;
// a real failure is returned before an errors.ErrUnsupported.
//
// The top directory of a disk is flushed once for each directory of ours in it:
// Windows writes out the whole disk for that, which can take many seconds, and
// a name that is on the disk stays there.
func Up(dirs ...string) error { return up(Dir, &topNames, dirs) }

var topNames flushed

// flushed remembers the directories whose name in the top directory of a disk
// is known to be on the disk.
type flushed struct {
	mu sync.Mutex
	at map[string]fs.FileInfo
}

// has reports whether path is still the directory that add was called for.
func (f *flushed) has(path string, now fs.FileInfo) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	was := f.at[path]
	return was != nil && now != nil && os.SameFile(was, now)
}

func (f *flushed) add(path string, fi fs.FileInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.at == nil {
		f.at = map[string]fs.FileInfo{}
	}
	f.at[path] = fi
}

// identify returns what os.SameFile compares, read now: on Windows it would
// otherwise read the identity later, from whatever has the name by then.
func identify(path string) fs.FileInfo {
	fi, err := os.Lstat(path)
	if err != nil || !os.SameFile(fi, fi) {
		return nil
	}
	return fi
}

func up(flush func(string) error, known *flushed, dirs []string) error {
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
		for child := ""; ; child, dir = dir, filepath.Dir(dir) {
			top := filepath.Dir(dir) == dir
			var id fs.FileInfo
			if top && child != "" {
				// Read before the flush, which covers only what is there then.
				if id = identify(child); known.has(child, id) {
					break
				}
			} else if seen[dir] {
				break
			}
			seen[dir] = true
			err := flush(dir)
			if errors.Is(err, fs.ErrPermission) {
				if notOurs(dir) {
					err = nil
				} else {
					err = fmt.Errorf("%w (%v)", errors.ErrUnsupported, err)
				}
			}
			if errors.Is(err, errors.ErrUnsupported) {
				unsupported = err
			} else if err != nil {
				return err
			} else if id != nil {
				known.add(child, id)
			}
			if top {
				break
			}
		}
	}
	return unsupported
}
