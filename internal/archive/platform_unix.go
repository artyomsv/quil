//go:build linux || darwin

package archive

import (
	"os"
	"path/filepath"
)

// renameNoReplace renames inside one directory and fails when to exists. The
// directory is opened through r, so no link can lead the rename elsewhere.
func renameNoReplace(r *os.Root, _, from, to string) error {
	d, err := r.Open(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer d.Close()
	return renameNoReplaceAt(int(d.Fd()), filepath.Base(from), filepath.Base(to))
}
