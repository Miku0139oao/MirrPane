//go:build windows

package main

import (
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// autostartRunKey is the per-user Run key Windows executes at sign-in.
const autostartRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// autostartValueName is the value MirrPane owns in the Run key.
const autostartValueName = "MirrPane"

// autostartCommand is the command line the Run entry launches: this
// executable with -autostart, quoted for paths with spaces.
func autostartCommand() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return `"` + exe + `" -autostart`
}

// setAutostart adds, updates or removes MirrPane's entry in the per-user Run
// key. It never touches any other value.
func setAutostart(enabled bool, command string) error {
	return setAutostartValue(autostartRunKey, autostartValueName, enabled, command)
}

// setAutostartValue is setAutostart for an arbitrary key and value name, so
// tests can exercise it against a scratch key instead of the real Run key.
func setAutostartValue(keyPath, valueName string, enabled bool, command string) error {
	if !enabled {
		k, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
		if err != nil {
			if err == registry.ErrNotExist {
				return nil // nothing to remove
			}
			return err
		}
		defer k.Close()
		if err := k.DeleteValue(valueName); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	if strings.TrimSpace(command) == "" {
		return os.ErrInvalid
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(valueName, command)
}
