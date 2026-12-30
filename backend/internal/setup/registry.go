//go:build windows

package setup

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
)

// The installer only writes the per-user Add/Remove Programs entry. It never
// creates or modifies the HKCU Run value (the app's own autostart setting owns
// it) or the HKCU virtual camera class keys (the app's install button owns
// them); the uninstaller removes those if present, like the previous Inno
// Setup [Registry] dontcreatekey/uninsdelete values did.

// WriteUninstallEntry writes the HKCU Add/Remove Programs entry for appDir.
func WriteUninstallEntry(appDir, version string, sizeKB uint64, lang string, log *Logger) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, UninstallKeyPath(), registry.ALL_ACCESS)
	if err != nil {
		return err
	}
	defer key.Close()
	uninstaller := UninstallerPath(appDir)
	values := map[string]string{
		"DisplayName":          AppName,
		"DisplayVersion":       version,
		"Publisher":            Publisher,
		"DisplayIcon":          AppendPath(appDir, AppExe) + ",0",
		"InstallLocation":      appDir,
		"UninstallString":      `"` + uninstaller + `"`,
		"QuietUninstallString": `"` + uninstaller + `" /VERYSILENT /SUPPRESSMSGBOXES`,
		"URLInfoAbout":         PublisherURL,
		"URLUpdateInfo":        UpdatesURL,
		"HelpLink":             SupportURL,
		"InstallDate":          time.Now().Format("20060102"),
		"Comments":             AppName + " " + version,
	}
	// Drop the values the old Inno Setup installer wrote; they are meaningless
	// to this installer and would otherwise linger after an upgrade. Besides
	// the "Inno Setup: ..." strings, Inno 6 writes the four whole-number
	// MajorVersion/MinorVersion/VersionMajor/VersionMinor values without that
	// prefix (they carry Inno's own version numbers).
	if names, err := key.ReadValueNames(-1); err == nil {
		for _, name := range names {
			if strings.HasPrefix(name, "Inno Setup:") {
				_ = key.DeleteValue(name)
			}
		}
	}
	for _, name := range []string{"MajorVersion", "MinorVersion", "VersionMajor", "VersionMinor"} {
		_ = key.DeleteValue(name)
	}
	for name, value := range values {
		if err := key.SetStringValue(name, value); err != nil {
			return err
		}
	}
	if err := key.SetDWordValue("NoModify", 1); err != nil {
		return err
	}
	if err := key.SetDWordValue("NoRepair", 1); err != nil {
		return err
	}
	kb := sizeKB
	if kb == 0 {
		kb = 1
	}
	if err := key.SetDWordValue("EstimatedSize", uint32(kb)); err != nil {
		return err
	}
	log.Printf("Wrote uninstall entry HKCU\\%s", UninstallKeyPath())
	return nil
}

// DeleteUninstallEntry removes the HKCU Add/Remove Programs entry.
func DeleteUninstallEntry(log *Logger) {
	if err := registry.DeleteKey(registry.CURRENT_USER, UninstallKeyPath()); err != nil && !errors.Is(err, registry.ErrNotExist) {
		log.Printf("Could not remove uninstall entry: %v", err)
	}
}

// DeleteRunValue removes the HKCU Run value the app's autostart setting may
// have written, without touching the Run key itself or other values.
func DeleteRunValue(log *Logger) {
	const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer key.Close()
	if err := key.DeleteValue(RunValueName); err == nil {
		log.Printf("Removed HKCU Run value %s", RunValueName)
	} else if !errors.Is(err, registry.ErrNotExist) {
		log.Printf("Could not remove HKCU Run value %s: %v", RunValueName, err)
	}
}

// DeleteVcamUserKeys removes the per-user virtual camera class keys if
// present. The shared Instance parent is left alone because other cameras
// live under it.
func DeleteVcamUserKeys(log *Logger) {
	for _, path := range []string{VcamClsidKeyPath(), VcamInstanceKeyPath()} {
		if err := deleteKeyTree(registry.CURRENT_USER, path); err != nil && !errors.Is(err, registry.ErrNotExist) {
			log.Printf("Could not remove HKCU\\%s: %v", path, err)
		} else if err == nil {
			log.Printf("Removed HKCU\\%s", path)
		}
	}
}

// deleteKeyTree deletes path and its subkeys recursively (registry.DeleteKey
// refuses non-empty keys).
func deleteKeyTree(root registry.Key, path string) error {
	key, err := registry.OpenKey(root, path, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	names, _ := key.ReadSubKeyNames(-1)
	key.Close()
	for _, name := range names {
		if err := deleteKeyTree(root, path+`\`+name); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
	}
	return registry.DeleteKey(root, path)
}

// HasPreviousDesktopTask reports whether the installation already in appDir
// had the desktop shortcut task: the previous manifest recorded desktopicon,
// or (for a folder installed by the Inno Setup 0.10.13 installer, before its
// Add/Remove Programs values are rewritten) Inno's "Inno Setup: Selected
// Tasks" lists desktopicon and appDir is the recorded install location.
func HasPreviousDesktopTask(appDir string) bool {
	if m, err := LoadManifest(ManifestPath(appDir)); err == nil && m.HasTask("desktopicon") {
		return true
	}
	if !sameImagePath(appDir, previousInstallDir()) {
		return false
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	val, _, err := key.GetStringValue("Inno Setup: Selected Tasks")
	if err != nil {
		return false
	}
	for _, part := range strings.Split(val, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "desktopicon") {
			return true
		}
	}
	return false
}

// MachineVcamRegistered reports whether the machine-wide (HKLM) virtual
// camera registration exists. Isolated test builds never probe it.
func MachineVcamRegistered() bool {
	if TestBuild() {
		return false
	}
	for _, path := range []string{VcamClsidKeyPath(), VcamInstanceKeyPath()} {
		if key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE); err == nil {
			key.Close()
			return true
		}
	}
	return false
}

var _ = filepath.Join
