//go:build !windows

package scrcpy

import (
	"errors"
	"syscall"
	"time"
)

// processAlive reports whether pid names a running process. The record time is
// not consulted on non-Windows builds.
func processAlive(pid int, _ time.Time) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
