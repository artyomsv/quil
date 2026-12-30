//go:build !windows

package main

import "github.com/charmbracelet/x/term"

// hideSyncInput puts the terminal in raw mode: echo and line input are off, and
// Ctrl+C is a byte that the read sees, with no signal to race it.
func hideSyncInput(fd uintptr) error {
	_, err := term.MakeRaw(fd)
	return err
}
