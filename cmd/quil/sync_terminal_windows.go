//go:build windows

package main

import "golang.org/x/sys/windows"

// hideSyncInput turns off the console's echo and line input, and nothing else.
// term.MakeRaw also turns processed input off, and the old Windows console then
// no longer pastes with Ctrl+V: a control byte lands in the key. With processed
// input on, Ctrl+C and Ctrl+Break stay signals.
func hideSyncInput(fd uintptr) error {
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(fd), &mode); err != nil {
		return err
	}
	mode &^= windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT
	mode |= windows.ENABLE_PROCESSED_INPUT
	return windows.SetConsoleMode(windows.Handle(fd), mode)
}
