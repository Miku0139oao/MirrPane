//go:build windows

package main

import (
	"os"
	"sync"
	"sync/atomic"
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

// applyTitleBarColors paints the native caption in the app's ground colour so a
// Windows accent colour does not put a coloured bar over the warm UI. caption
// and text are 0x00BBGGRR words; dark flips the system's own dark-caption
// handling (close-button glyphs, hover fills). The window appears on the main
// loop's next turn, so it retries briefly.
var (
	titleBarColorGen atomic.Uint64
	titleBarColorMu  sync.Mutex
)

func applyTitleBarColors(caption, text uint32, dark bool) {
	gen := titleBarColorGen.Add(1)
	go func() {
		for range 40 {
			titleBarColorMu.Lock()
			if titleBarColorGen.Load() != gen {
				titleBarColorMu.Unlock()
				return
			}
			done := setTitleBarColorsOnce(caption, text, dark)
			titleBarColorMu.Unlock()
			if done {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
}

func setTitleBarColorsOnce(caption, text uint32, dark bool) bool {
	hwnd := findOwnWindow()
	if hwnd == 0 {
		return false
	}
	dwmSetColor(hwnd, dwmwaCaptionColor, caption)
	dwmSetColor(hwnd, dwmwaBorderColor, caption)
	dwmSetColor(hwnd, dwmwaTextColor, text)
	darkFlag := int32(0)
	if dark {
		darkFlag = 1
	}
	dwmSet(hwnd, dwmwaUseImmersiveDarkMode, unsafe.Pointer(&darkFlag), unsafe.Sizeof(darkFlag))
	return true
}

// findOwnWindow is this process's main window: the one titled windowTitle that
// belongs to our PID, so a demo instance never repaints a live receiver's
// caption. The EnumWindows callback is created once per process: the retry
// loop runs on every launch and syscall.NewCallback slots are limited.
func findOwnWindow() uintptr {
	findOwnWindowMu.Lock()
	defer findOwnWindowMu.Unlock()
	findOwnWindowPID = uint32(os.Getpid())
	findOwnWindowFound = 0
	procEnumWindows.Call(findOwnWindowCB, 0)
	return findOwnWindowFound
}

var (
	findOwnWindowMu    sync.Mutex
	findOwnWindowPID   uint32
	findOwnWindowFound uintptr
	findOwnWindowCB    = windows.NewCallback(enumOwnWindowProc)
)

func enumOwnWindowProc(hwnd, _ uintptr) uintptr {
	var wpid uint32
	procWindowProcessID.Call(hwnd, uintptr(unsafe.Pointer(&wpid)))
	if wpid != findOwnWindowPID {
		return 1
	}
	var buf [64]uint16
	n, _, _ := procWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n > 0 {
		title := windows.UTF16ToString(buf[:n])
		for _, want := range mainWindowTitles() {
			if title == want {
				findOwnWindowFound = hwnd
				return 0
			}
		}
	}
	return 1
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
