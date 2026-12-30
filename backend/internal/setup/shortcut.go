//go:build windows

package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Shell links (.lnk) are created with the shell's own IShellLinkW and
// IPersistFile COM interfaces, the same objects the Shell uses to open
// shortcuts, so the saved file is a regular shortcut with the target, working
// folder and icon the previous Inno Setup installer wrote.

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	clsidShellLink  = comGUID{0x00021401, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIShellLinkW  = comGUID{0x000214F9, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIPersistFile = comGUID{0x0000010B, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}

	procCoInitializeEx   = windows.NewLazySystemDLL("ole32.dll").NewProc("CoInitializeEx")
	procCoUninitialize   = windows.NewLazySystemDLL("ole32.dll").NewProc("CoUninitialize")
	procCoCreateInstance = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
)

// IShellLinkW vtable indexes (after the three IUnknown methods).
const (
	slSetDescription      = 7
	slSetWorkingDirectory = 9
	slSetIconLocation     = 17
	slSetPath             = 20
	slGetPath             = 3

	iunkQueryInterface = 0
	iunkRelease        = 2

	pfLoad = 5
	pfSave = 6
)

type comPtr = unsafe.Pointer

func hresultFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func comMethod(ptr comPtr, index int) uintptr {
	vtbl := *(*unsafe.Pointer)(ptr)
	return *(*uintptr)(unsafe.Add(vtbl, uintptr(index)*unsafe.Sizeof(uintptr(0))))
}

//go:uintptrescapes
func comCall(ptr comPtr, index int, args ...uintptr) uintptr {
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, uintptr(ptr))
	all = append(all, args...)
	r, _, _ := syscall.SyscallN(comMethod(ptr, index), all...)
	return r
}

func coInitialize() func() {
	const (
		coinitApartmentThreaded = 0x2
		sOK                     = 0
		sFalse                  = 1
	)
	r, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if r == sOK || r == sFalse {
		return func() { procCoUninitialize.Call() }
	}
	// Already initialized with another model (or RPC_E_CHANGED_MODE): COM is
	// usable on this thread either way; nothing to uninitialize.
	return func() {}
}

func newShellLink() (comPtr, error) {
	var link comPtr
	r, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidShellLink)),
		0,
		0x1, // CLSCTX_INPROC_SERVER
		uintptr(unsafe.Pointer(&iidIShellLinkW)),
		uintptr(unsafe.Pointer(&link)),
	)
	if hresultFailed(r) || link == nil {
		return nil, fmt.Errorf("CoCreateInstance(ShellLink): 0x%08x", uint32(r))
	}
	return link, nil
}

// createShortcut writes lnkPath pointing at target with workingDir and the
// target's icon.
func createShortcut(lnkPath, target, workingDir, description string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	uninit := coInitialize()
	defer uninit()
	link, err := newShellLink()
	if err != nil {
		return err
	}
	defer comCall(link, iunkRelease)

	targetW, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	if hr := comCall(link, slSetPath, uintptr(unsafe.Pointer(targetW))); hresultFailed(hr) {
		runtime.KeepAlive(targetW)
		return fmt.Errorf("IShellLink::SetPath: 0x%08x", uint32(hr))
	}
	runtime.KeepAlive(targetW)
	if workingDir != "" {
		dirW, err := windows.UTF16PtrFromString(workingDir)
		if err != nil {
			return err
		}
		hr := comCall(link, slSetWorkingDirectory, uintptr(unsafe.Pointer(dirW)))
		runtime.KeepAlive(dirW)
		if hresultFailed(hr) {
			return fmt.Errorf("IShellLink::SetWorkingDirectory: 0x%08x", uint32(hr))
		}
	}
	if description != "" {
		descW, err := windows.UTF16PtrFromString(description)
		if err != nil {
			return err
		}
		hr := comCall(link, slSetDescription, uintptr(unsafe.Pointer(descW)))
		runtime.KeepAlive(descW)
		if hresultFailed(hr) {
			return fmt.Errorf("IShellLink::SetDescription: 0x%08x", uint32(hr))
		}
	}
	hr := comCall(link, slSetIconLocation, uintptr(unsafe.Pointer(targetW)), 0)
	runtime.KeepAlive(targetW)
	if hresultFailed(hr) {
		return fmt.Errorf("IShellLink::SetIconLocation: 0x%08x", uint32(hr))
	}

	var persist comPtr
	if hr := comCall(link, iunkQueryInterface,
		uintptr(unsafe.Pointer(&iidIPersistFile)),
		uintptr(unsafe.Pointer(&persist))); hresultFailed(hr) || persist == nil {
		return fmt.Errorf("QueryInterface(IPersistFile): 0x%08x", uint32(hr))
	}
	defer comCall(persist, iunkRelease)

	lnkW, err := windows.UTF16PtrFromString(lnkPath)
	if err != nil {
		return err
	}
	hr = comCall(persist, pfSave, uintptr(unsafe.Pointer(lnkW)), 1)
	runtime.KeepAlive(lnkW)
	if hresultFailed(hr) {
		return fmt.Errorf("IPersistFile::Save: 0x%08x", uint32(hr))
	}
	return nil
}

// resolveShortcutPath reads a shortcut's target back through IShellLinkW. It
// exists so tests can verify the saved .lnk round-trips.
func resolveShortcutPath(lnkPath string) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	uninit := coInitialize()
	defer uninit()
	link, err := newShellLink()
	if err != nil {
		return "", err
	}
	defer comCall(link, iunkRelease)
	var persist comPtr
	if hr := comCall(link, iunkQueryInterface,
		uintptr(unsafe.Pointer(&iidIPersistFile)),
		uintptr(unsafe.Pointer(&persist))); hresultFailed(hr) || persist == nil {
		return "", fmt.Errorf("QueryInterface(IPersistFile): 0x%08x", uint32(hr))
	}
	defer comCall(persist, iunkRelease)
	lnkW, err := windows.UTF16PtrFromString(lnkPath)
	if err != nil {
		return "", err
	}
	hr := comCall(persist, pfLoad, uintptr(unsafe.Pointer(lnkW)), 0 /* STGM_READ */)
	runtime.KeepAlive(lnkW)
	if hresultFailed(hr) {
		return "", fmt.Errorf("IPersistFile::Load: 0x%08x", uint32(hr))
	}
	buf := make([]uint16, 1024)
	hr = comCall(link, slGetPath, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	runtime.KeepAlive(buf)
	if hresultFailed(hr) {
		return "", fmt.Errorf("IShellLink::GetPath: 0x%08x", uint32(hr))
	}
	return windows.UTF16ToString(buf), nil
}

// CreateShortcuts creates the Start Menu shortcut and, when desktop is true,
// the desktop shortcut. Shortcut name is AppName; the target is
// appDir\AppExe with the app folder as working directory. It reports whether
// the desktop shortcut was written so the manifest records the task that was
// actually carried out. A failing desktop shortcut is logged and skipped (the
// optional task must not abort an otherwise complete install); a failing
// Start Menu shortcut is an error.
func CreateShortcuts(appDir string, desktop bool, log *Logger) (desktopCreated bool, err error) {
	target := AppendPath(appDir, AppExe)
	programs := UserProgramsDir()
	if programs == "" {
		return false, userErr(ErrKeyShortcut, "", "Could not locate the Start Menu Programs folder.")
	}
	if err := os.MkdirAll(programs, 0o755); err != nil {
		return false, userErr(ErrKeyShortcut, programs, "Could not create the Start Menu shortcut: %s", err.Error())
	}
	startMenu := filepath.Join(programs, AppName+".lnk")
	if err := createShortcut(startMenu, target, appDir, AppName); err != nil {
		log.Printf("Could not create Start Menu shortcut %s: %v", startMenu, err)
		return false, userErr(ErrKeyShortcut, startMenu, "Could not create the Start Menu shortcut: %s", err.Error())
	}
	log.Printf("Created Start Menu shortcut %s", startMenu)
	if desktop {
		desk := UserDesktopDir()
		if desk == "" {
			log.Printf("Could not locate the Desktop folder; skipping the desktop shortcut.")
			return false, nil
		}
		if err := os.MkdirAll(desk, 0o755); err != nil {
			log.Printf("Could not create the Desktop folder %s: %v; skipping the desktop shortcut.", desk, err)
			return false, nil
		}
		desktopLnk := filepath.Join(desk, AppName+".lnk")
		if err := createShortcut(desktopLnk, target, appDir, AppName); err != nil {
			log.Printf("Could not create desktop shortcut %s: %v; continuing without it.", desktopLnk, err)
			return false, nil
		}
		log.Printf("Created desktop shortcut %s", desktopLnk)
		return true, nil
	}
	return false, nil
}

// RemoveShortcuts removes the Start Menu shortcut and, when desktop is true,
// the desktop shortcut. desktop is the choice recorded in the uninstall
// manifest (the installer creates the desktop link only when its task was
// selected), so a shortcut the user made under the same name is left alone.
func RemoveShortcuts(desktop bool, log *Logger) {
	var dirs []string
	if programs := UserProgramsDir(); programs != "" {
		dirs = append(dirs, programs)
	}
	if desktop {
		if desk := UserDesktopDir(); desk != "" {
			dirs = append(dirs, desk)
		}
	}
	for _, dir := range dirs {
		lnk := filepath.Join(dir, AppName+".lnk")
		if err := os.Remove(lnk); err == nil {
			log.Printf("Removed shortcut %s", lnk)
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Printf("Could not remove shortcut %s: %v", lnk, err)
		}
	}
}
