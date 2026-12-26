//go:build windows

package setup

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SHELL32!SHGetKnownFolderPath known folder ids.
type knownFolderID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	folderIDPrograms = knownFolderID{0xA77F5D77, 0x2E2B, 0x44C3, [8]byte{0xA6, 0xA2, 0xAB, 0xA6, 0x01, 0x05, 0x4A, 0x51}}
	folderIDDesktop  = knownFolderID{0xB4BFCC3A, 0xDB2C, 0x424C, [8]byte{0xB0, 0x29, 0x7F, 0xE9, 0x9A, 0x87, 0xC6, 0x41}}

	procSHGetKnownFolderPath = windows.NewLazySystemDLL("shell32.dll").NewProc("SHGetKnownFolderPath")
	procCoTaskMemFree        = windows.NewLazySystemDLL("ole32.dll").NewProc("CoTaskMemFree")
)

// knownFolder returns the current user's folder for id, or "" on failure.
func knownFolder(id *knownFolderID) string {
	if err := procSHGetKnownFolderPath.Find(); err != nil {
		return ""
	}
	var p *uint16
	r, _, _ := procSHGetKnownFolderPath.Call(
		uintptr(unsafe.Pointer(id)),
		0, // dwFlags
		0, // hToken: current user
		uintptr(unsafe.Pointer(&p)),
	)
	if r != 0 || p == nil {
		return ""
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return windows.UTF16PtrToString(p)
}

// UserProgramsDir is the Start Menu "Programs" folder of the current user,
// where the Start Menu shortcut is created.
func UserProgramsDir() string {
	if dir := knownFolder(&folderIDPrograms); dir != "" {
		return dir
	}
	if appdata := os.Getenv("APPDATA"); appdata != "" {
		return filepath.Join(appdata, "Microsoft", "Windows", "Start Menu", "Programs")
	}
	return ""
}

// UserDesktopDir is the current user's Desktop folder.
func UserDesktopDir() string {
	if dir := knownFolder(&folderIDDesktop); dir != "" {
		return dir
	}
	if profile := os.Getenv("USERPROFILE"); profile != "" {
		return filepath.Join(profile, "Desktop")
	}
	return ""
}
