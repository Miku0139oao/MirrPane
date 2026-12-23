package obsfeed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed/obsfeedtest"
)

func writeTempDLL(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "MirrPaneTest.dll")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestInspectSyntheticDLL(t *testing.T) {
	path := writeTempDLL(t, obsfeedtest.BuildDLL(Version, Magic, []byte("payload")))
	info, err := InspectDLL(path)
	if err != nil {
		t.Fatalf("InspectDLL: %v", err)
	}
	if info.Protocol != Version || info.Magic != Magic {
		t.Fatalf("InspectDLL = %+v, want protocol %d magic %#x", info, Version, Magic)
	}
}

// A DLL built for another protocol (or another magic) still parses, and the
// caller can compare it against this package's constants.
func TestInspectDLLReportsForeignProtocol(t *testing.T) {
	path := writeTempDLL(t, obsfeedtest.BuildDLL(Version+1, Magic, nil))
	info, err := InspectDLL(path)
	if err != nil {
		t.Fatalf("InspectDLL: %v", err)
	}
	if info.Protocol != Version+1 || info.Magic != Magic {
		t.Fatalf("InspectDLL = %+v, want protocol %d", info, Version+1)
	}
	path = writeTempDLL(t, obsfeedtest.BuildDLL(Version, Magic^1, nil))
	info, err = InspectDLL(path)
	if err != nil {
		t.Fatalf("InspectDLL: %v", err)
	}
	if info.Magic != Magic^1 {
		t.Fatalf("InspectDLL magic = %#x, want %#x", info.Magic, Magic^1)
	}
}

func TestInspectDLLRejectsGarbage(t *testing.T) {
	path := writeTempDLL(t, []byte("this is not a PE file"))
	if _, err := InspectDLL(path); err == nil {
		t.Fatal("InspectDLL accepted a non-PE file")
	}
	if _, err := InspectDLL(filepath.Join(t.TempDir(), "missing.dll")); err == nil {
		t.Fatal("InspectDLL accepted a missing file")
	}
}

// A PE file without the protocol symbols (any system DLL) is rejected with a
// message naming the missing symbol.
func TestInspectDLLRejectsForeignPE(t *testing.T) {
	systemRoot := os.Getenv("SystemRoot")
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}
	kernel32 := filepath.Join(systemRoot, "System32", "kernel32.dll")
	if _, err := os.Stat(kernel32); err != nil {
		t.Skip("kernel32.dll not available")
	}
	_, err := InspectDLL(kernel32)
	if err == nil || !strings.Contains(err.Error(), dllProtocolSymbol) {
		t.Fatalf("InspectDLL(kernel32) err = %v, want missing %s", err, dllProtocolSymbol)
	}
}

// When the native DLLs have been built or fetched into the tree, their export
// tables must carry the protocol this package speaks: that is the contract the
// app relies on when it refuses an old component.
func TestBuiltNativeDLLsExportProtocol(t *testing.T) {
	var candidates []string
	if dir := os.Getenv("MIRRPANE_NATIVE_DIR"); dir != "" {
		candidates = append(candidates,
			filepath.Join(dir, "MirrPaneOBS.dll"),
			filepath.Join(dir, "MirrPaneVirtualCamera.dll"))
	}
	root := filepath.Join("..", "..", "..")
	candidates = append(candidates,
		filepath.Join(root, "obs-plugin", "build", "MirrPaneOBS.dll"),
		filepath.Join(root, "virtual-camera", "build", "MirrPaneVirtualCamera.dll"))
	// Prebuilt archives extracted by scripts/native-dlls.ps1.
	if entries, err := os.ReadDir(filepath.Join(root, "third_party", "native-dlls")); err == nil {
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), "runtime-") {
				candidates = append(candidates,
					filepath.Join(root, "third_party", "native-dlls", e.Name(), "MirrPaneOBS.dll"),
					filepath.Join(root, "third_party", "native-dlls", e.Name(), "MirrPaneVirtualCamera.dll"))
			}
		}
	}
	checked := 0
	seen := map[string]bool{}
	for _, path := range candidates {
		if seen[path] {
			continue
		}
		seen[path] = true
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			continue
		}
		checked++
		info, err := InspectDLL(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if info.Protocol != Version || info.Magic != Magic {
			t.Errorf("%s: protocol %d magic %#x, want %d / %#x", path, info.Protocol, info.Magic, Version, Magic)
		}
	}
	if checked == 0 {
		t.Skip("no built or fetched native DLLs found")
	}
}
