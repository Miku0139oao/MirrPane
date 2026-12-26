//go:build windows

package airplayd

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The Windows clipboard is plain Win32 CF_UNICODETEXT: user32 for the
// clipboard itself and kernel32 for the movable global memory block the
// clipboard takes ownership of. Called through stdlib syscall so the receiver
// needs no extra dependency.

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")
	procGlobalAlloc                = kernel32.NewProc("GlobalAlloc")
	procGlobalLock                 = kernel32.NewProc("GlobalLock")
	procGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
	procGlobalFree                 = kernel32.NewProc("GlobalFree")
	procGlobalSize                 = kernel32.NewProc("GlobalSize")
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002

	// Another process may hold the clipboard open briefly; OpenClipboard
	// fails until it lets go, so retry for a short bounded time.
	clipboardOpenAttempts = 10
	clipboardOpenRetry    = 10 * time.Millisecond
)

// uintptrToPointer reinterprets an address returned by a Win32 call (global
// memory owned by the clipboard, never the Go heap) as an unsafe.Pointer.
func uintptrToPointer(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// Windows clipboard exclusion formats. Password managers and other apps set
// them to keep sensitive content out of clipboard history, cloud clipboard and
// monitor processing; the same intent should keep it off the phone.
var (
	clipboardExclusionOnce sync.Once
	clipboardExcludeFormat uintptr
	clipboardHistoryFormat uintptr
	clipboardCloudFormat   uintptr
)

func registerClipboardExclusionFormats() {
	for _, entry := range []struct {
		name string
		dst  *uintptr
	}{
		{"ExcludeClipboardContentFromMonitorProcessing", &clipboardExcludeFormat},
		{"CanIncludeInClipboardHistory", &clipboardHistoryFormat},
		{"CanUploadToCloudClipboard", &clipboardCloudFormat},
	} {
		p, err := syscall.UTF16PtrFromString(entry.name)
		if err != nil {
			continue
		}
		if r, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(p))); r != 0 {
			*entry.dst = r
		}
	}
}

func clipboardFormatDWORD(format uintptr) (uint32, bool) {
	h, _, _ := procGetClipboardData.Call(format)
	if h == 0 {
		return 0, false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return 0, false
	}
	defer procGlobalUnlock.Call(h)
	size, _, _ := procGlobalSize.Call(h)
	if size < 4 {
		return 0, false
	}
	return *(*uint32)(uintptrToPointer(p)), true
}

// clipboardContentExcluded reports whether the open clipboard carries a
// Windows exclusion flag. Missing data or a read error is treated as excluded
// so sensitive content fails closed.
func clipboardContentExcluded() bool {
	clipboardExclusionOnce.Do(registerClipboardExclusionFormats)
	if clipboardExcludeFormat != 0 {
		if r, _, _ := procIsClipboardFormatAvailable.Call(clipboardExcludeFormat); r != 0 {
			return true
		}
	}
	for _, format := range []uintptr{clipboardHistoryFormat, clipboardCloudFormat} {
		if format == 0 {
			continue
		}
		if r, _, _ := procIsClipboardFormatAvailable.Call(format); r == 0 {
			continue
		}
		v, ok := clipboardFormatDWORD(format)
		if !ok || v == 0 {
			return true
		}
	}
	return false
}

func openClipboard() bool {
	for i := 0; i < clipboardOpenAttempts; i++ {
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return true
		}
		time.Sleep(clipboardOpenRetry)
	}
	return false
}

// readPlatformClipboard returns the clipboard's Unicode text. ok is false when
// the clipboard holds no text (an image, files, or empty). CRLF line endings
// are normalized to LF so the text matches what Android expects.
func readPlatformClipboard() (string, bool) {
	// The clipboard is per-thread state: open and close on the same OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboard() {
		return "", false
	}
	defer procCloseClipboard.Call()

	if clipboardContentExcluded() {
		return "", false
	}
	if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
		return "", false
	}
	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return "", false
	}
	defer procGlobalUnlock.Call(h)

	size, _, _ := procGlobalSize.Call(h)
	if size < 2 {
		return "", false
	}
	units := unsafe.Slice((*uint16)(uintptrToPointer(p)), int(size/2))
	// The block is NUL-terminated; ignore anything after the terminator.
	end := 0
	for end < len(units) && units[end] != 0 {
		end++
	}
	if end == 0 {
		return "", false
	}
	text := syscall.UTF16ToString(units[:end])
	return strings.ReplaceAll(text, "\r\n", "\n"), true
}

// writePlatformClipboard replaces the clipboard with text. LF line endings are
// written as CRLF, the Windows convention for CF_UNICODETEXT.
func writePlatformClipboard(text string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	units, err := syscall.UTF16FromString(toCRLF(text))
	if err != nil {
		return err
	}
	if !openClipboard() {
		return errors.New("clipboard is busy")
	}
	defer procCloseClipboard.Call()

	if r, _, _ := procEmptyClipboard.Call(); r == 0 {
		return errors.New("EmptyClipboard failed")
	}
	size := uintptr(len(units) * 2)
	h, _, _ := procGlobalAlloc.Call(gmemMoveable, size)
	if h == 0 {
		return errors.New("GlobalAlloc failed")
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return errors.New("GlobalLock failed")
	}
	dst := unsafe.Slice((*uint16)(uintptrToPointer(p)), len(units))
	copy(dst, units)
	procGlobalUnlock.Call(h)
	// SetClipboardData takes ownership of the block on success; on failure it
	// is still ours to free.
	if r, _, _ := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		procGlobalFree.Call(h)
		return errors.New("SetClipboardData failed")
	}
	return nil
}

// toCRLF converts LF line endings to CRLF without doubling an existing CR.
func toCRLF(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' && (i == 0 || s[i-1] != '\r') {
			b.WriteByte('\r')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// platformClipboardSequence returns the system's clipboard change counter,
// which increases whenever any process modifies the clipboard.
func platformClipboardSequence() uint32 {
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(r)
}
