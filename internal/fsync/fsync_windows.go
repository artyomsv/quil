package fsync

import (
	"errors"
	"fmt"
	"io/fs"
	"time"

	"golang.org/x/sys/windows"
)

// The rights to make names in a directory. GENERIC_WRITE has both and more. An
// access list can give one alone: an ordinary account may add folders to C:\
// but no files.
const (
	addFiles   = windows.FILE_WRITE_DATA | windows.SYNCHRONIZE
	addFolders = windows.FILE_APPEND_DATA | windows.SYNCHRONIZE
)

// busyWait is how long a directory that another program holds is tried again.
const busyWait = time.Second

// syncDir waits a moment for a directory that another program (a virus scanner,
// an indexer) opened without sharing: any folder above ours can be held so. One
// that stays held is "unsupported", because its names may be on the disk or not.
func syncDir(path string) error {
	for end := time.Now().Add(busyWait); ; time.Sleep(25 * time.Millisecond) {
		err := syncOnce(path)
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		if time.Now().After(end) {
			return fmt.Errorf("%w (%v)", errors.ErrUnsupported, err)
		}
	}
}

func syncOnce(path string) error {
	var err error
	for _, access := range []uint32{windows.GENERIC_WRITE, addFiles, addFolders} {
		if err = flushWith(path, access); !errors.Is(err, fs.ErrPermission) {
			break
		}
	}
	return err
}

// flushWith fails with fs.ErrPermission only when the directory does not open
// with that right. A flush that the system refuses after that is "unsupported":
// this account can have made names there, and nobody can say where they are.
func flushWith(path string, access uint32) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Without the backup flag Windows opens no directory at all.
	h, err := windows.CreateFile(p, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return flushResult(windows.FlushFileBuffers(h))
}

func flushResult(err error) error {
	for _, no := range []error{
		windows.ERROR_ACCESS_DENIED, windows.ERROR_INVALID_FUNCTION,
		windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_PARAMETER,
	} {
		if errors.Is(err, no) {
			// %v: the cause must not read as a refused open.
			return fmt.Errorf("%w (%v)", errors.ErrUnsupported, err)
		}
	}
	return err
}

// notOurs reports whether another account owns path. syncDir was refused every
// right to make names there, but an owner can have changed that afterwards. What
// an administrator makes belongs to the Administrators group, so a group of this
// account counts too, also one that is switched off until the account elevates.
func notOurs(path string) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil || owner.Equals(user.User.Sid) {
		return false
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return false
	}
	for _, g := range groups.AllGroups() {
		if owner.Equals(g.Sid) {
			return false
		}
	}
	return true
}
