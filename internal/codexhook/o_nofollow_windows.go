//go:build windows

package codexhook

// oNoFollow is unavailable on Windows; symlink creation there requires
// elevated privilege, so the practical surface is narrower. The regular-file
// check in ReadPersistedSession still refuses anything that is not a file.
// Mirrors internal/opencodehook.
const oNoFollow = 0

// oNonBlock has no use on Windows: a named pipe is no file in a directory.
const oNonBlock = 0
