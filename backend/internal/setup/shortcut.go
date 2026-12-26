//go:build windows

package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		return fmt.Errorf("IShellLink::SetPath: 0x%08x", uint32(hr))
	}
	if workingDir != "" {
		dirW, err := windows.UTF16PtrFromString(workingDir)
		if err != nil {
			return err
		}
		if hr := comCall(link, slSetWorkingDirectory, uintptr(unsafe.Pointer(dirW))); hresultFailed(hr) {
			return fmt.Errorf("IShellLink::SetWorkingDirectory: 0x%08x", uint32(hr))
		}
	}
	if description != "" {
		descW, err := windows.UTF16PtrFromString(description)
		if err != nil {
			return err
		}
		if hr := comCall(link, slSetDescription, uintptr(unsafe.Pointer(descW))); hresultFailed(hr) {
			return fmt.Errorf("IShellLink::SetDescription: 0x%08x", uint32(hr))
		}
	}
	if hr := comCall(link, slSetIconLocation, uintptr(unsafe.Pointer(targetW)), 0); hresultFailed(hr) {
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
	if hr := comCall(persist, pfSave, uintptr(unsafe.Pointer(lnkW)), 1); hresultFailed(hr) {
		return fmt.Errorf("IPersistFile::Save: 0x%08x", uint32(hr))
	}
	return nil
}

// resolveShortcutPath reads a shortcut's target back through IShellLinkW. It
// exists so tests can verify the saved .lnk round-trips.
func resolveShortcutPath(lnkPath string) (string, error) {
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
	if hr := comCall(persist, pfLoad, uintptr(unsafe.Pointer(lnkW)), 0 /* STGM_READ */); hresultFailed(hr) {
		return "", fmt.Errorf("IPersistFile::Load: 0x%08x", uint32(hr))
	}
	buf := make([]uint16, 1024)
	if hr := comCall(link, slGetPath, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0); hresultFailed(hr) {
		return "", fmt.Errorf("IShellLink::GetPath: 0x%08x", uint32(hr))
	}
	return windows.UTF16ToString(buf), nil
}

// CreateShortcuts creates the Start Menu shortcut and, when desktop is true,
// the desktop shortcut. Shortcut name is AppName; the target is
// appDir\AppExe with the app folder as working directory.
func CreateShortcuts(appDir string, desktop bool, log *Logger) error {
	target := AppendPath(appDir, AppExe)
	programs := UserProgramsDir()
	if programs == "" {
		return userErr(ErrKeyShortcut, "", "Could not locate the Start Menu Programs folder.")
	}
	if err := os.MkdirAll(programs, 0o755); err != nil {
		return userErr(ErrKeyShortcut, programs, "Could not create the Start Menu shortcut: %s", err.Error())
	}
	startMenu := filepath.Join(programs, AppName+".lnk")
	if err := createShortcut(startMenu, target, appDir, AppName); err != nil {
		log.Printf("Could not create Start Menu shortcut %s: %v", startMenu, err)
		return userErr(ErrKeyShortcut, startMenu, "Could not create the Start Menu shortcut: %s", err.Error())
	}
	log.Printf("Created Start Menu shortcut %s", startMenu)
	if desktop {
		desk := UserDesktopDir()
		if desk == "" {
			return userErr(ErrKeyShortcut, "", "Could not locate the Desktop folder.")
		}
		desktopLnk := filepath.Join(desk, AppName+".lnk")
		if err := createShortcut(desktopLnk, target, appDir, AppName); err != nil {
			log.Printf("Could not create desktop shortcut %s: %v", desktopLnk, err)
			return userErr(ErrKeyShortcut, desktopLnk, "Could not create the desktop shortcut: %s", err.Error())
		}
		log.Printf("Created desktop shortcut %s", desktopLnk)
	}
	return nil
}

// RemoveShortcuts removes the Start Menu and desktop shortcuts if present.
func RemoveShortcuts(log *Logger) {
	for _, dir := range []string{UserProgramsDir(), UserDesktopDir()} {
		if dir == "" {
			continue
		}
		lnk := filepath.Join(dir, AppName+".lnk")
		if err := os.Remove(lnk); err == nil {
			log.Printf("Removed shortcut %s", lnk)
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Printf("Could not remove shortcut %s: %v", lnk, err)
		}
	}
}
