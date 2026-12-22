//go:build !windows

package mdns

// watchInterfaceChanges is only implemented on Windows; other platforms rely on
// the watchdog's periodic refresh.
func watchInterfaceChanges() (<-chan struct{}, func()) {
	return nil, func() {}
}
