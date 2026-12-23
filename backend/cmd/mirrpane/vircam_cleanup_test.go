package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCleanupStaleVirtualCameraImages(t *testing.T) {
	installDir := t.TempDir()
	dir := filepath.Join(installDir, "virtual-camera")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := []string{
		filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-0.10.14"),
		filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-0.10.14.2"),
	}
	staleDir := filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-directory")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := []string{
		filepath.Join(dir, "MirrPaneVirtualCamera.dll"),
		filepath.Join(dir, "MirrPaneVirtualCamera.dll.bak"),
		filepath.Join(installDir, "MirrPaneVirtualCamera.dll.old-0.10.14"),
	}
	for _, p := range append(append([]string{}, stale...), keep...) {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cleanupStaleVirtualCameraImages(installDir)
	for _, p := range stale {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale image %s still exists (err=%v)", p, err)
		}
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unrelated file %s was removed: %v", p, err)
		}
	}
	if info, err := os.Stat(staleDir); err != nil || !info.IsDir() {
		t.Errorf("matching directory %s must not be removed (err=%v)", staleDir, err)
	}
}

// An update interrupted after the old DLL was moved aside leaves no live DLL;
// the cleanup puts a saved image back instead of deleting the only copy.
func TestCleanupStaleVirtualCameraImagesRestoresMissingLiveDLL(t *testing.T) {
	installDir := t.TempDir()
	dir := filepath.Join(installDir, "virtual-camera")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-0.10.14")
	second := filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-0.10.14.2")
	live := filepath.Join(dir, "MirrPaneVirtualCamera.dll")
	if err := os.WriteFile(first, []byte("previous image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte("older image"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupStaleVirtualCameraImages(installDir)
	got, err := os.ReadFile(live)
	if err != nil {
		t.Fatalf("live DLL was not restored: %v", err)
	}
	if string(got) != "previous image" {
		t.Fatalf("live DLL has %q, want the saved previous image", got)
	}
	for _, p := range []string{first, second} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale image %s still exists after restore (err=%v)", p, err)
		}
	}
}
