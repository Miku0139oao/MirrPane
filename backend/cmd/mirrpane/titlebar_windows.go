//go:build windows

package main

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	dwmapi                    = windows.NewLazySystemDLL("dwmapi.dll")
	procDwmSetWindowAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
	procEnumWindows           = user32.NewProc("EnumWindows")
	procWindowProcessID       = user32.NewProc("GetWindowThreadProcessId")
	procWindowTextW           = user32.NewProc("GetWindowTextW")
)

// Windows 11 lets an app paint its caption; earlier releases ignore these.
const (
	dwmwaUseImmersiveDarkMode = 20
	dwmwaBorderColor          = 34
	dwmwaCaptionColor         = 35
	dwmwaTextColor            = 36
)

// applyTitleBarColors paints the native caption in the app's paper ground so a
// Windows accent colour does not put a coloured bar over the warm UI. The
// window appears on the main loop's next turn, so it retries briefly.
func applyTitleBarColors() {
	go func() {
		for range 40 {
			if setTitleBarColorsOnce() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
}

func setTitleBarColorsOnce() bool {
	hwnd := findOwnWindow()
	if hwnd == 0 {
		return false
	}
	dwmSetColor(hwnd, dwmwaCaptionColor, 0xE7EFF2) // #F2EFE7 as 0x00BBGGRR
	dwmSetColor(hwnd, dwmwaBorderColor, 0xE7EFF2)
	dwmSetColor(hwnd, dwmwaTextColor, 0x1A1F22) // #221F1A
	dark := int32(0)
	dwmSet(hwnd, dwmwaUseImmersiveDarkMode, unsafe.Pointer(&dark), unsafe.Sizeof(dark))
	return true
}

// findOwnWindow is this process's main window: the one titled windowTitle that
// belongs to our PID, so a demo instance never repaints a live receiver's
// caption.
func findOwnWindow() uintptr {
	var found uintptr
	pid := uint32(os.Getpid())
	cb := windows.NewCallback(func(hwnd, _ uintptr) uintptr {
		var wpid uint32
		procWindowProcessID.Call(hwnd, uintptr(unsafe.Pointer(&wpid)))
		if wpid != pid {
			return 1
		}
		var buf [64]uint16
		n, _, _ := procWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n > 0 && windows.UTF16ToString(buf[:n]) == windowTitle {
			found = hwnd
			return 0
		}
		return 1
	})
	procEnumWindows.Call(cb, 0)
	return found
}

func dwmSetColor(hwnd uintptr, attr uint32, rgb uint32) {
	dwmSet(hwnd, attr, unsafe.Pointer(&rgb), unsafe.Sizeof(rgb))
}

func dwmSet(hwnd uintptr, attr uint32, data unsafe.Pointer, size uintptr) {
	if procDwmSetWindowAttribute.Find() != nil {
		return
	}
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, uintptr(attr), uintptr(data), size)
}
