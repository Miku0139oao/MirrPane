//go:build windows

package scrcpy

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// processAlive reports whether pid names a running process that is the same
// process that wrote a forward registry record at created. Comparing the
// process creation time against the record time makes a recycled PID read as
// dead, so a stale forward is still cleaned up.
func processAlive(pid int, created time.Time) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// Access denied still means the process exists; any other error (for
		// example ERROR_INVALID_PARAMETER) means there is no such process.
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)

	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true
	}
	const stillActive = 259 // STILL_ACTIVE
	if code != stillActive {
		return false
	}
	if !created.IsZero() {
		var creation, exit, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err == nil {
			startedAt := time.Unix(0, creation.Nanoseconds())
			// The record is written after the process starts, so a process
			// that started clearly later than the record must be a reused PID.
			if startedAt.After(created.Add(2 * time.Second)) {
				return false
			}
		}
	}
	return true
}
