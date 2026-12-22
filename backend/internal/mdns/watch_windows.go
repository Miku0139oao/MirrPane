//go:build windows

package mdns

import (
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                    = windows.NewLazySystemDLL("iphlpapi.dll")
	procNotifyIpInterfaceChange = iphlpapi.NewProc("NotifyIpInterfaceChange")
	procCancelMibChangeNotify2  = iphlpapi.NewProc("CancelMibChangeNotify2")

	// interfaceChangeCallback is registered once for the process lifetime:
	// syscall.NewCallback slots cannot be released.
	interfaceChangeCallback = syscall.NewCallback(func(context, _, _ uintptr) uintptr {
		interfaceTargetsMu.Lock()
		target := interfaceTargets[context]
		interfaceTargetsMu.Unlock()
		if target != nil {
			select {
			case target.changed <- struct{}{}:
			default:
			}
		}
		return 0
	})

	interfaceTargetsMu sync.Mutex
	interfaceTargets   = map[uintptr]*interfaceTarget{}
)

// interfaceTarget is the CallerContext handed to NotifyIpInterfaceChange. The
// map keeps it reachable for the lifetime of the registration.
type interfaceTarget struct {
	changed chan struct{}
}

// watchInterfaceChanges returns a channel signaled when an IP interface or
// address changes, and a function that cancels the registration. The channel
// is nil when the notification cannot be registered; the watchdog's ticker
// still covers that case.
func watchInterfaceChanges() (<-chan struct{}, func()) {
	target := &interfaceTarget{changed: make(chan struct{}, 1)}
	key := uintptr(unsafe.Pointer(target))
	interfaceTargetsMu.Lock()
	interfaceTargets[key] = target
	interfaceTargetsMu.Unlock()

	var handle windows.Handle
	r1, _, _ := procNotifyIpInterfaceChange.Call(
		uintptr(windows.AF_UNSPEC),
		interfaceChangeCallback,
		key,
		0, // initialNotification: false
		uintptr(unsafe.Pointer(&handle)),
	)
	if r1 != 0 {
		interfaceTargetsMu.Lock()
		delete(interfaceTargets, key)
		interfaceTargetsMu.Unlock()
		return nil, func() {}
	}
	var once sync.Once
	return target.changed, func() {
		once.Do(func() {
			if handle != 0 {
				procCancelMibChangeNotify2.Call(uintptr(handle))
			}
			interfaceTargetsMu.Lock()
			delete(interfaceTargets, key)
			interfaceTargetsMu.Unlock()
		})
	}
}
