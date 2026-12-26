//go:build windows

// Package setup implements the MirrPane Windows installer and uninstaller
// engine: payload extraction, running-instance shutdown, virtual camera DLL
// handling, shortcuts, registry entries, uninstall records and the
// uninstaller's cleanup. The MyGo windows in cmd/mirrpane-setup and
// cmd/mirrpane-unsetup drive it.
package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows/registry"
)

// Identity values. Production builds use the defaults; installer/build-installer.ps1
// overrides them with -ldflags -X for isolated smoke-test builds so a test
// installer never touches a real MirrPane installation's registry keys,
// shortcuts or update events.
var (
	AppID                 = "{9F1B0C86-3C7A-4D2E-9A61-5B0F5D2C7E31}"
	AppName               = "鏡屏 MirrPane"
	AppExe                = "MirrPane.exe"
	RunValueName          = "MirrPane"
	VcamClsid             = "7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57"
	VcamInstanceClsid     = "860BB310-5D01-11d0-BD3B-00A0C911CE86"
	LegacyUpdateQuitEvent = `Local\MirrPane.UpdateQuit`
	// TestInstaller is "1" in isolated smoke-test builds: the uninstaller
	// then never probes HKLM or shows the UAC prompt for the machine-wide
	// virtual camera removal, so a test cannot remove a real installation's
	// machine registration.
	TestInstaller = "0"
)

// Publisher metadata written into the Add/Remove Programs entry. These match
// what the previous Inno Setup installer carried in [Setup].
const (
	Publisher    = "MirrPane"
	PublisherURL = "https://github.com/Miku0139oao/MirrPane"
	SupportURL   = "https://github.com/Miku0139oao/MirrPane/issues"
	UpdatesURL   = "https://github.com/Miku0139oao/MirrPane/releases"

	// UninstallerName is the uninstaller inside the install folder. The app's
	// in-app updater and the previous installer both use this name as the
	// "installed by Setup" marker.
	UninstallerName   = "unins000.exe"
	UninstallDataName = "unins000.dat"
)

// TestBuild reports whether this binary was compiled as an isolated test
// installer (scripts/test-installer.ps1).
func TestBuild() bool { return TestInstaller == "1" }

// UninstallKeyPath is the per-user Add/Remove Programs entry. The key name
// keeps the Inno Setup convention ({AppId}_is1) so upgrades from the previous
// installer replace the same entry.
func UninstallKeyPath() string {
	return `Software\Microsoft\Windows\CurrentVersion\Uninstall\` + ensureBraces(AppID) + `_is1`
}

// VcamClsidKeyPath is the per-user DirectShow virtual camera class key that
// the app's install button writes; the uninstaller removes it if present.
func VcamClsidKeyPath() string {
	return `Software\Classes\CLSID\` + ensureBraces(VcamClsid)
}

// VcamInstanceKeyPath is the per-user DirectShow instance key under the
// shared Instance parent; the uninstaller removes it if present.
func VcamInstanceKeyPath() string {
	return `Software\Classes\CLSID\` + ensureBraces(VcamInstanceClsid) + `\Instance\` + ensureBraces(VcamClsid)
}

func ensureBraces(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if !strings.HasPrefix(s, "{") {
		s = "{" + s
	}
	if !strings.HasSuffix(s, "}") {
		s += "}"
	}
	return s
}

// NormalizeDir converts slashes to backslashes and strips trailing
// backslashes while the path is longer than a drive root (3 characters),
// exactly as the previous installer and scripts/test-installer.ps1 do.
func NormalizeDir(dir string) string {
	s := strings.ReplaceAll(dir, "/", `\`)
	for len(s) > 3 && strings.HasSuffix(s, `\`) {
		s = strings.TrimSuffix(s, `\`)
	}
	return s
}

// CleanInstallDir is the canonical spelling of an install folder: trimmed,
// normalized like NormalizeDir and with "." and ".." components resolved.
// Validation and the engine both use it, so a path like C:\Apps\x\.. cannot
// pass the root check as written and then be joined into C:\Apps.
func CleanInstallDir(dir string) string {
	s := strings.TrimSpace(dir)
	if s == "" {
		return ""
	}
	return NormalizeDir(filepath.Clean(strings.ReplaceAll(s, "/", `\`)))
}

// PathsEqual compares two executable paths after normalization, ignoring
// case on Windows.
func PathsEqual(a, b string) bool {
	return strings.EqualFold(NormalizeDir(a), NormalizeDir(b))
}

// AppendPath joins leaf onto dir after normalizing dir.
func AppendPath(dir, leaf string) string {
	d := NormalizeDir(dir)
	if strings.HasSuffix(d, `\`) {
		return d + leaf
	}
	return d + `\` + leaf
}

// UpdateQuitEventName derives the per-install update event name with the
// exact algorithm the app (cmd/mirrpane/updatequit_windows.go) and
// scripts/test-installer.ps1 use: normalize the directory, lowercase ASCII
// A-Z only, encode UTF-16LE code units, FNV-1a 32-bit, lowercase 8 hex digits.
func UpdateQuitEventName(installDir string) string {
	s := NormalizeDir(installDir)
	var lower []rune
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		lower = append(lower, r)
	}
	units := utf16.Encode(lower)
	h := uint32(2166136261)
	for _, u := range units {
		for _, b := range [2]byte{byte(u), byte(u >> 8)} {
			h ^= uint32(b)
			h *= 16777619
		}
	}
	return fmt.Sprintf(`Local\MirrPane.UpdateQuit-%08x`, h)
}

// DefaultInstallDir is the folder used when /DIR is not given. Like Inno
// Setup's UsePreviousAppDir, an existing installation's recorded
// InstallLocation wins over the default folder, so the in-app updater (which
// launches the installer without /DIR) updates a custom-folder install in
// place.
func DefaultInstallDir() string {
	if prev := previousInstallDir(); prev != "" {
		return prev
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		return filepath.Join(local, "Programs", "MirrPane")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "AppData", "Local", "Programs", "MirrPane")
	}
	return `C:\Program Files\MirrPane`
}

func previousInstallDir() string {
	key, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	val, _, err := key.GetStringValue("InstallLocation")
	if err != nil {
		return ""
	}
	val = strings.TrimSpace(val)
	if val == "" || !filepath.IsAbs(val) {
		return ""
	}
	return NormalizeDir(val)
}

// UninstallerPath is the uninstaller inside appDir.
func UninstallerPath(appDir string) string {
	return AppendPath(appDir, UninstallerName)
}

// ManifestPath is the uninstall manifest inside appDir.
func ManifestPath(appDir string) string {
	return AppendPath(appDir, UninstallDataName)
}
