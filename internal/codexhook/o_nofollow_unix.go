//go:build !windows

package codexhook

import "syscall"

// oNoFollow makes os.OpenFile refuse a symlink atomically (no Lstat+Open
// TOCTOU window). Mirrors internal/opencodehook.
const oNoFollow = syscall.O_NOFOLLOW

// oNonBlock makes the open of a named pipe return at once instead of waiting
// for a writer. It changes nothing for a regular file.
const oNonBlock = syscall.O_NONBLOCK
