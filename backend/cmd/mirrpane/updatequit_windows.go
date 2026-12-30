//go:build windows

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// legacyUpdateQuitEventName is signalled by installers from before the
// path-scoped event existed. Current builds still create it so an older
// installer doing an upgrade can ask for a graceful exit; the current
// installer only falls back to it for old builds at the install path.
const legacyUpdateQuitEventName = `Local\MirrPane.UpdateQuit`

// scopedUpdateQuitEventName derives the per-install update event name with
// the exact algorithm the installer uses: normalize slashes, trim trailing
// backslashes (keeping a drive root), ASCII-lowercase, UTF-16LE, FNV-1a 32-bit.
// It keeps a portable copy in another folder from reacting to this install's
// update.
func scopedUpdateQuitEventName(installDir string) string {
	if resolved, err := filepath.EvalSymlinks(installDir); err == nil && resolved != "" {
		installDir = resolved
	}
	s := strings.ReplaceAll(installDir, "/", `\`)
	for len(s) > 3 && strings.HasSuffix(s, `\`) {
		s = strings.TrimSuffix(s, `\`)
	}
	var lower []rune
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		lower = append(lower, r)
	}
	units := utf16.Encode(lower)
	h := uint32(2166136261)
	for _, u := range units {
		for _, b := range [2]byte{byte(u), byte(u >> 8)} {
			h ^= uint32(b)
			h *= 16777619
		}
	}
	return fmt.Sprintf(`Local\MirrPane.UpdateQuit-%08x`, h)
}

// watchUpdateQuit creates the install-path-scoped update event and the legacy
// event, and calls quit when either is signalled. A plain window close only
// hides the window when close-to-tray is on; without these signals the
// installer would have to kill the process and lose an active recording or
// unsaved settings. The events live in the logon session's Local namespace,
// the same scope as the single-instance mutex.
func watchUpdateQuit(installDir string, quit func()) {
	var once sync.Once
	stop := func() { once.Do(quit) }
	for _, eventName := range []string{scopedUpdateQuitEventName(installDir), legacyUpdateQuitEventName} {
		name, err := windows.UTF16PtrFromString(eventName)
		if err != nil {
			continue
		}
		h, err := windows.CreateEvent(nil, 0, 0, name)
		if err != nil {
			continue
		}
		go func(h windows.Handle) {
			defer windows.CloseHandle(h)
			if event, err := windows.WaitForSingleObject(h, windows.INFINITE); err == nil && event == windows.WAIT_OBJECT_0 {
				stop()
			}
		}(h)
	}
}
