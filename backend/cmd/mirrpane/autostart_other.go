//go:build !windows

package main

// autostartCommand returns the command line the startup entry would launch.
// Only Windows registers a startup entry.
func autostartCommand() string { return "" }

// setAutostart is a no-op outside Windows.
func setAutostart(bool, string) error { return nil }
