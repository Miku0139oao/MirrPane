//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// An image that another process still has mapped cannot be deleted; cleanup
// must leave it alone without failing and remove it once the process is gone.
func TestCleanupStaleVirtualCameraImagesRetriesWhenUnlocked(t *testing.T) {
	installDir := t.TempDir()
	dir := filepath.Join(installDir, "virtual-camera")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "MirrPaneVirtualCamera.dll"), []byte("new image"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-0.10.14")
	if err := os.WriteFile(path, []byte("old image"), 0o644); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// Read-only sharing without FILE_SHARE_DELETE reproduces the mapping lock.
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	closeHandle := func() {
		if !closed {
			closed = true
			_ = windows.CloseHandle(h)
		}
	}
	defer closeHandle()

	cleanupStaleVirtualCameraImages(installDir)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("locked stale image must survive cleanup: %v", err)
	}

	closeHandle()
	cleanupStaleVirtualCameraImages(installDir)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale image was not removed after unlocking: %v", err)
	}
}
