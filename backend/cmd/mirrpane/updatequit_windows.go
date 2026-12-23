//go:build windows

package main

import "golang.org/x/sys/windows"

// updateQuitEventName is created by the UI process and signalled by the
// installer before it replaces files. A plain window close only hides the
// window when close-to-tray is on; without this signal the installer would
// have to kill the process and lose an active recording or unsaved settings.
const updateQuitEventName = `Local\MirrPane.UpdateQuit`

// watchUpdateQuit calls quit when the installer signals the update event. The
// event lives in the logon session's Local namespace, the same scope as the
// single-instance mutex, so only this user's setup can reach it.
func watchUpdateQuit(quit func()) {
	name, err := windows.UTF16PtrFromString(updateQuitEventName)
	if err != nil {
		return
	}
	h, err := windows.CreateEvent(nil, 0, 0, name)
	if err != nil {
		return
	}
	go func() {
		defer windows.CloseHandle(h)
		if event, err := windows.WaitForSingleObject(h, windows.INFINITE); err == nil && event == windows.WAIT_OBJECT_0 {
			quit()
		}
	}()
}
