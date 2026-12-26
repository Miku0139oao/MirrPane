//go:build !windows

package main

// watchUpdateQuit is a no-op outside Windows; only Setup signals the event.
func watchUpdateQuit(installDir string, quit func()) {}
