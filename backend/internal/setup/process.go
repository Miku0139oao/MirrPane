//go:build windows

package setup

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The running-instance handling mirrors the previous Inno Setup installer's
// [Code] (CloseRunningMirrPane): only same-session processes whose full image
// path equals the install folder's AppExe are considered, so a portable or
// demo MirrPane running from another folder is never asked to exit or killed.

const (
	maxTargetProcesses = 32
	createNoWindowFlag = 0x08000000
)

type targetProcess struct {
	pid uint32
	h   windows.Handle // query + synchronize handle, waited on for exit
	// kill is the terminate handle; 0 when the process rejects it (a MirrPane
	// started as administrator cannot be stopped by this user's Setup).
	kill windows.Handle
}

func (p targetProcess) close() {
	if p.kill != 0 {
		windows.CloseHandle(p.kill)
	}
	if p.h != 0 {
		windows.CloseHandle(p.h)
	}
}

// signalEvent opens the named event and sets it. Returning the OpenEvent error
// lets callers distinguish an absent event (ERROR_FILE_NOT_FOUND, older build)
// from an inaccessible one (ERROR_ACCESS_DENIED, elevated current build).
func signalEvent(name string) (bool, error) {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, n)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h)
	if err := windows.SetEvent(h); err != nil {
		return false, err
	}
	return true, nil
}

// canonicalPath resolves 8.3 short folder names and symlinks when p exists,
// falling back to p otherwise.
func canonicalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
		return resolved
	}
	return p
}

// sameImagePath compares two executable paths, also resolving 8.3 short
// folder names (temporary folders can be addressed as RUNNER~1) before giving
// up, because QueryFullProcessImageNameW may return the long spelling.
func sameImagePath(a, b string) bool {
	if PathsEqual(a, b) {
		return true
	}
	return PathsEqual(canonicalPath(a), canonicalPath(b))
}

func processImagePath(h windows.Handle) (string, error) {
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:size]), nil
}

// collectTargetProcesses collects this session's processes whose full image
// path equals targetExe. Handles are opened with SYNCHRONIZE so the caller
// can wait on process exit without PID-reuse races. ok is false when the
// process list could not be read.
func collectTargetProcesses(targetExe string, log *Logger) (procs []targetProcess, ok bool) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		log.Printf("CreateToolhelp32Snapshot failed: %v", err)
		return nil, false
	}
	defer windows.CloseHandle(snap)

	self := windows.GetCurrentProcessId()
	var setupSession uint32
	hasSetupSession := windows.ProcessIdToSessionId(self, &setupSession) == nil

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		log.Printf("Process32First failed: %v", err)
		return nil, false
	}
	for {
		pid := entry.ProcessID
		if pid != 0 && pid != self && strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), AppExe) {
			var session uint32
			if err := windows.ProcessIdToSessionId(pid, &session); err != nil {
				session = 0
			}
			if !hasSetupSession || session == setupSession {
				// Query and synchronize access is granted for elevated
				// processes too, while terminate access is not, so the
				// handles are opened separately. A MirrPane started as
				// administrator is still found (and reported as a blocker)
				// instead of being skipped silently and failing later with a
				// generic "could not write the program files".
				h, err := windows.OpenProcess(
					windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
				if err == nil {
					if wait, _ := windows.WaitForSingleObject(h, 0); wait == windows.WAIT_OBJECT_0 {
						windows.CloseHandle(h)
					} else if path, err := processImagePath(h); err == nil && sameImagePath(path, targetExe) {
						if len(procs) < maxTargetProcesses {
							kh, kerr := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
							if kerr != nil {
								kh = 0
								log.Printf("Process %d at %s cannot be terminated (it may be running as administrator).", pid, targetExe)
							}
							procs = append(procs, targetProcess{pid: pid, h: h, kill: kh})
						} else {
							log.Printf("More than %d processes at %s; ignoring the rest.", maxTargetProcesses, targetExe)
							windows.CloseHandle(h)
						}
					} else {
						windows.CloseHandle(h)
					}
				}
			}
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return procs, true
			}
			log.Printf("Process enumeration failed: %v", err)
			for _, p := range procs {
				p.close()
			}
			return nil, false
		}
	}
}

func remainingTargets(procs []targetProcess) int {
	n := 0
	for _, p := range procs {
		if p.pid == 0 {
			continue
		}
		if wait, _ := windows.WaitForSingleObject(p.h, 0); wait != windows.WAIT_OBJECT_0 {
			n++
		}
	}
	return n
}

func taskKill(force bool, pid uint32) int {
	var exe string
	if sysDir, err := windows.GetSystemDirectory(); err == nil && sysDir != "" {
		candidate := filepath.Join(sysDir, "taskkill.exe")
		if _, err := os.Stat(candidate); err == nil {
			exe = candidate
		}
	}
	if exe == "" {
		if root := os.Getenv("SystemRoot"); root != "" {
			candidate := filepath.Join(root, "System32", "taskkill.exe")
			if _, err := os.Stat(candidate); err == nil {
				exe = candidate
			}
		}
	}
	if exe == "" {
		return -1
	}
	args := []string{}
	if force {
		args = append(args, "/F")
	}
	args = append(args, "/PID", strconv.FormatUint(uint64(pid), 10))
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindowFlag}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return -1
	}
	return 0
}

// closeToTrayEnabled reads the app's close-to-tray preference so the wait
// after a polite window close lasts 1 second (a close-to-tray build hides its
// window instead of exiting) rather than 12 seconds.
func closeToTrayEnabled(appDir string) bool {
	data, err := os.ReadFile(AppendPath(AppendPath(appDir, "config"), "ui_prefs.json"))
	if err != nil {
		return false
	}
	var prefs struct {
		CloseToTray bool `json:"closeToTray"`
	}
	if err := json.Unmarshal(data, &prefs); err != nil {
		return false
	}
	return prefs.CloseToTray
}

// CloseRunningMirrPane stops MirrPane processes running from this exact
// installation directory. Current builds listen to the path-scoped update
// event and exit through their normal shutdown path (settings flushed,
// recording finalized). Builds from before that event only listen to the
// legacy event; it is signalled only after a process of this installation has
// been found and the scoped event did not exist (never on ACCESS_DENIED, which
// indicates an elevated current build). Remaining processes get a polite
// window close (taskkill /PID without /F), then a forced stop via TerminateProcess.
func CloseRunningMirrPane(appDir string, log *Logger) bool {
	targetExe := AppendPath(appDir, AppExe)
	canonicalDir := canonicalPath(appDir)
	scopedEvent := UpdateQuitEventName(canonicalDir)
	// Safe even when nothing is running: the event only exists when a MirrPane
	// installed in this exact folder is running.
	scopedSignaled, scopedErr := signalEvent(scopedEvent)
	if !scopedSignaled && !PathsEqual(canonicalDir, appDir) && !errors.Is(scopedErr, windows.ERROR_ACCESS_DENIED) {
		altEvent := UpdateQuitEventName(appDir)
		scopedSignaled, scopedErr = signalEvent(altEvent)
		if scopedSignaled {
			scopedEvent = altEvent
		}
	}
	if scopedSignaled {
		log.Printf("Signalled path-scoped update event %s.", scopedEvent)
	}
	procs, ok := collectTargetProcesses(targetExe, log)
	if !ok {
		log.Printf("Could not enumerate running processes to check for MirrPane at %s.", targetExe)
		return false
	}
	if len(procs) == 0 {
		return true
	}
	log.Printf("Found %d running process(es) at %s.", len(procs), targetExe)
	if !scopedSignaled && !errors.Is(scopedErr, windows.ERROR_ACCESS_DENIED) {
		if legacyOK, _ := signalEvent(LegacyUpdateQuitEvent); legacyOK {
			log.Printf("Signalled legacy update event for an older MirrPane build.")
		}
	} else if !scopedSignaled && errors.Is(scopedErr, windows.ERROR_ACCESS_DENIED) {
		log.Printf("Path-scoped update event %s exists but access was denied (target may be elevated); skipping legacy event.", scopedEvent)
	}
	// Give a signalled build up to 15 seconds to flush settings and finalize a
	// recording.
	for i := 0; i < 150; i++ {
		if remainingTargets(procs) == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if remainingTargets(procs) > 0 {
		for _, p := range procs {
			if p.pid == 0 {
				continue
			}
			if wait, _ := windows.WaitForSingleObject(p.h, 0); wait != windows.WAIT_OBJECT_0 {
				code := taskKill(false, p.pid)
				log.Printf("Asked process %d to close its window (taskkill result %d).", p.pid, code)
			}
		}
		waits := 120 // 12 seconds: covers recording stop and an MP4 conversion
		if closeToTrayEnabled(appDir) {
			waits = 10 // 1 second: a close-to-tray build hides its window instead of exiting
		}
		for i := 0; i < waits; i++ {
			if remainingTargets(procs) == 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if remainingTargets(procs) > 0 {
		log.Printf("MirrPane did not exit gracefully; terminating the remaining process(es).")
		for _, p := range procs {
			if p.pid == 0 {
				continue
			}
			if wait, _ := windows.WaitForSingleObject(p.h, 0); wait != windows.WAIT_OBJECT_0 {
				if p.kill == 0 {
					log.Printf("Not terminating process %d: it was started with higher rights than Setup.", p.pid)
					continue
				}
				if err := windows.TerminateProcess(p.kill, 1); err != nil {
					log.Printf("TerminateProcess(%d) error: %v.", p.pid, err)
				}
				_, _ = windows.WaitForSingleObject(p.h, 2000)
			}
		}
		for i := 0; i < 30; i++ {
			if remainingTargets(procs) == 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	result := true
	for _, p := range procs {
		if wait, _ := windows.WaitForSingleObject(p.h, 0); wait != windows.WAIT_OBJECT_0 {
			result = false
			log.Printf("MirrPane process %d is still running.", p.pid)
		}
		p.close()
	}
	return result
}
