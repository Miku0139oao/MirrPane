//go:build windows

package setup

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// isReparsePoint reports whether path is a symlink, junction, or other NTFS
// reparse point.
func isReparsePoint(path string) (bool, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return false, err
	}
	return attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// RemoveMachineVirtualCamera removes the machine-wide (HKLM) virtual camera
// registration through the app's elevated hidden helper
// (MirrPane.exe --mirrpane-vircam-remove). Best effort: an absent executable,
// a reparse point, a declined UAC prompt or a failed run is logged and the
// uninstall continues.
func RemoveMachineVirtualCamera(appDir string, log *Logger) {
	if !MachineVcamRegistered() {
		return
	}
	exe := AppendPath(appDir, AppExe)
	if _, err := os.Lstat(exe); err != nil {
		log.Printf("Machine-wide virtual camera registration exists but %s is missing; skipping elevated removal.", exe)
		return
	}
	if reparse, err := isReparsePoint(exe); err != nil || reparse {
		log.Printf("Refusing to elevate %s (reparse check: %v, err: %v).", exe, reparse, err)
		return
	}
	code, err := runElevatedHidden(exe, "--mirrpane-vircam-remove", appDir)
	if err != nil {
		log.Printf("Could not run the elevated virtual camera removal helper (error %v); the HKLM registration may remain.", err)
		return
	}
	log.Printf("Ran the elevated virtual camera removal helper (exit code %d).", code)
}

var (
	procShellExecuteExW = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")
)

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskFlagNoUI       = 0x00000400
	seeMaskNoAsync        = 0x00000100
	swHide                = 0
)

// shellExecuteInfo mirrors SHELLEXECUTEINFOW (shellapi.h).
type shellExecuteInfo struct {
	cbSize         uint32
	fMask          uint32
	hwnd           windows.Handle
	lpVerb         *uint16
	lpFile         *uint16
	lpParameters   *uint16
	lpDirectory    *uint16
	nShow          int32
	hInstApp       windows.Handle
	lpIDList       uintptr
	lpClass        *uint16
	hkeyClass      windows.Handle
	dwHotKey       uint32
	hIconOrMonitor windows.Handle
	hProcess       windows.Handle
}

// runElevatedHidden runs file with the "runas" verb (UAC prompt), hidden,
// and waits for it to exit, returning its exit code.
func runElevatedHidden(file, params, dir string) (uint32, error) {
	verb, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return 0, err
	}
	fileW, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return 0, err
	}
	paramsW, err := windows.UTF16PtrFromString(params)
	if err != nil {
		return 0, err
	}
	dirW, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	info := shellExecuteInfo{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		fMask:        seeMaskNoCloseProcess | seeMaskFlagNoUI | seeMaskNoAsync,
		lpVerb:       verb,
		lpFile:       fileW,
		lpParameters: paramsW,
		lpDirectory:  dirW,
		nShow:        swHide,
	}
	r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		if errors.Is(callErr, windows.ERROR_CANCELLED) {
			return 0, errors.New("cancelled")
		}
		return 0, callErr
	}
	if info.hProcess == 0 {
		return 0, errors.New("no process handle")
	}
	defer windows.CloseHandle(info.hProcess)
	wait, err := windows.WaitForSingleObject(info.hProcess, 120000)
	if err != nil {
		return 0, err
	}
	if wait == uint32(windows.WAIT_TIMEOUT) {
		return 0, errors.New("timed out")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.hProcess, &code); err != nil {
		return 0, err
	}
	if code != 0 {
		return code, fmt.Errorf("helper exited with code %d", code)
	}
	return code, nil
}
