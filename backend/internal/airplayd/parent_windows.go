//go:build windows

package airplayd

import (
	"fmt"
	"math"

	"golang.org/x/sys/windows"
)

// hasConsole reports whether stderr is a real console a human can read.
//
// The UI starts this process with piped stdio. Nothing drains that pipe, so once
// its buffer fills, every write blocks — and because the write happens while the
// logger holds its mutex, the whole process stops: no accepts, no replies, the
// sender's handshake hangs mid-flight. So logging only goes to the console when
// there is an actual console.
func hasConsole() bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Stderr, &mode) == nil
}

// watchParent closes the returned channel when the process that started this
// one goes away.
//
// The UI starts the sidecar as a child process. Windows does not reap children,
// so a window that is force-closed would otherwise leave a receiver holding the
// AirPlay port and still accepting connections — with no window to show for it.
// The channel lets Main run the same orderly shutdown as a stop signal, so an
// active recording is finalized instead of being cut off by os.Exit.
func watchParent(pid int) (<-chan struct{}, error) {
	if pid == 0 {
		return nil, nil
	}
	if pid < 0 || uint64(pid) > math.MaxUint32 {
		return nil, fmt.Errorf("invalid parent PID %d", pid)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return nil, fmt.Errorf("open parent process %d: %w", pid, err)
	}
	// Detect an already-exited parent before touching settings or advertising.
	state, err := windows.WaitForSingleObject(handle, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		windows.CloseHandle(handle)
		return nil, fmt.Errorf("parent process %d is unavailable (wait %d, %v)", pid, state, err)
	}
	gone := make(chan struct{})
	go func() {
		defer windows.CloseHandle(handle)
		if _, err := windows.WaitForSingleObject(handle, windows.INFINITE); err != nil {
			note("parent process monitor failed: %v", err)
		} else {
			note("parent process exited; stopping")
		}
		close(gone)
	}()
	return gone, nil
}
