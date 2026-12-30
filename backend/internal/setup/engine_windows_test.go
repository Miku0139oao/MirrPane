//go:build windows

package setup

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// syntheticPayload builds a payload zip shaped like the real installer's:
// program files plus unins000.exe.
func syntheticPayload(t *testing.T, vcamBody string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"MirrPane.exe":                             "mirrpane-exe",
		"ffmpeg/avcodec-63.dll":                    "codec-dll",
		"obs-plugin/MirrPaneOBS.dll":               "obs-dll",
		"virtual-camera/MirrPaneVirtualCamera.dll": vcamBody,
		"LICENSE":      "license text",
		"README.txt":   "readme",
		"unins000.exe": "unsetup-exe",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// isolateIdentity replaces every registry/shortcut/event identity with random
// test-only values and restores the production values, plus removes every
// test artifact, when the test ends.
func isolateIdentity(t *testing.T) {
	t.Helper()
	orig := []string{AppID, AppName, RunValueName, VcamClsid, VcamInstanceClsid, LegacyUpdateQuitEvent, TestInstaller}
	suffix := randomHex(t, 6)
	up := func(raw string) string {
		// Uppercase hex to look like a GUID.
		return strings.ToUpper(raw[:8] + "-" + raw[8:12] + "-" + raw[12:16] + "-" + raw[16:20] + "-" + raw[20:32])
	}
	guid := randomHex(t, 16)
	AppID = "{" + up(guid) + "}"
	AppName = "MirrPaneEngineTest-" + suffix
	RunValueName = "MirrPaneEngineTest-" + suffix
	vcam := randomHex(t, 16)
	VcamClsid = up(vcam)
	VcamInstanceClsid = "860BB310-5D01-11d0-BD3B-00A0C911CE86"
	LegacyUpdateQuitEvent = `Local\MirrPaneEngineTest.UpdateQuit.` + suffix
	TestInstaller = "1"
	// t.Cleanup runs LIFO: register the restore first so the cleanup below runs
	// with the test identity still installed, then the production values return.
	t.Cleanup(func() {
		AppID, AppName, RunValueName, VcamClsid, VcamInstanceClsid, LegacyUpdateQuitEvent, TestInstaller =
			orig[0], orig[1], orig[2], orig[3], orig[4], orig[5], orig[6]
	})
	t.Cleanup(func() {
		var log Logger
		RemoveShortcuts(true, &log)
		DeleteUninstallEntry(&log)
		DeleteVcamUserKeys(&log)
		DeleteRunValue(&log)
	})
}

func TestInstallUpgradeUninstallEngine(t *testing.T) {
	isolateIdentity(t)
	appDir := filepath.Join(t.TempDir(), "app")
	opts := ParseOptions([]string{"/VERYSILENT", "/DIR=" + appDir})
	v1 := syntheticPayload(t, "vcam-v1")

	if err := Install(opts, "0.0.0-test", "english", v1, nil, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	for _, rel := range []string{"MirrPane.exe", "ffmpeg/avcodec-63.dll", "virtual-camera/MirrPaneVirtualCamera.dll", "unins000.exe", "unins000.dat"} {
		if _, err := os.Stat(filepath.Join(appDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("installed %s missing: %v", rel, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(appDir, "MirrPane.exe"))
	if err != nil || string(data) != "mirrpane-exe" {
		t.Fatalf("installed exe = %q, %v", data, err)
	}
	if m, err := LoadManifest(ManifestPath(appDir)); err != nil || m.Version != "0.0.0-test" || m.Language != "english" {
		t.Fatalf("manifest = %+v, %v", m, err)
	}
	if key, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE); err != nil {
		t.Fatalf("uninstall entry missing: %v", err)
	} else {
		name, _, _ := key.GetStringValue("DisplayName")
		ver, _, _ := key.GetStringValue("DisplayVersion")
		quiet, _, _ := key.GetStringValue("QuietUninstallString")
		key.Close()
		if name != AppName || ver != "0.0.0-test" {
			t.Fatalf("ARP DisplayName=%q DisplayVersion=%q", name, ver)
		}
		if !strings.HasSuffix(quiet, "/VERYSILENT /SUPPRESSMSGBOXES") {
			t.Fatalf("ARP QuietUninstallString=%q, want /VERYSILENT /SUPPRESSMSGBOXES", quiet)
		}
	}
	startMenu := filepath.Join(UserProgramsDir(), AppName+".lnk")
	if _, err := os.Stat(startMenu); err != nil {
		t.Fatalf("Start Menu shortcut missing: %v", err)
	}

	// User data that upgrades and default uninstalls must preserve.
	write := func(rel, body string) {
		full := filepath.Join(appDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config/config.json", `{"device":"keep"}`)
	write("logs/airplayd.log", "log")
	write("screenshots/shot.png", "png")
	write("recordings/capture.mp4", "mp4")
	write("custom-user-file.txt", "user")

	// Upgrade replaces the DLL and keeps user data; a stale .old image from a
	// previous upgrade is removed after install.
	write("virtual-camera/MirrPaneVirtualCamera.dll.old-0.0.0-test", "stale")
	v2 := syntheticPayload(t, "vcam-v2")
	if err := Install(opts, "0.0.0-test", "english", v2, nil, nil); err != nil {
		t.Fatalf("upgrade Install: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(appDir, "virtual-camera", "MirrPaneVirtualCamera.dll")); string(data) != "vcam-v2" {
		t.Fatalf("upgraded DLL = %q, want vcam-v2", data)
	}
	if _, err := os.Stat(filepath.Join(appDir, "config", "config.json")); err != nil {
		t.Fatalf("upgrade lost config: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDir, "recordings", "capture.mp4")); err != nil {
		t.Fatalf("upgrade lost recordings: %v", err)
	}

	// Default uninstall (no /DELETEUSERDATA) removes the release files, the
	// shortcut, the ARP entry and the class keys, keeping all user data.
	if err := Uninstall(appDir, "0.0.0-test", opts, false, nil, nil); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	for _, rel := range []string{"MirrPane.exe", "unins000.exe", "unins000.dat", "ffmpeg", "obs-plugin", "virtual-camera"} {
		if _, err := os.Stat(filepath.Join(appDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after uninstall (err=%v)", rel, err)
		}
	}
	if _, err := os.Stat(startMenu); !os.IsNotExist(err) {
		t.Fatalf("shortcut still exists after uninstall")
	}
	if _, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE); err == nil {
		t.Fatalf("ARP entry still exists after uninstall")
	}
	for _, rel := range []string{"config/config.json", "logs/airplayd.log", "screenshots/shot.png", "recordings/capture.mp4", "custom-user-file.txt"} {
		if _, err := os.Stat(filepath.Join(appDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("default uninstall removed user data %s: %v", rel, err)
		}
	}

	// Reinstall and uninstall with deleteUserData: config, logs and
	// screenshots go; recordings and unknown files stay.
	if err := Install(opts, "0.0.0-test", "english", v1, nil, nil); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if err := Uninstall(appDir, "0.0.0-test", opts, true, nil, nil); err != nil {
		t.Fatalf("delete-data Uninstall: %v", err)
	}
	for _, rel := range []string{"config", "logs", "screenshots"} {
		if _, err := os.Stat(filepath.Join(appDir, rel)); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after delete-data uninstall", rel)
		}
	}
	for _, rel := range []string{"recordings/capture.mp4", "custom-user-file.txt"} {
		if _, err := os.Stat(filepath.Join(appDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("delete-data uninstall removed %s: %v", rel, err)
		}
	}

	// A real installer needs a payload.
	if err := Install(opts, "0.0.0-test", "english", nil, nil, nil); err == nil {
		t.Fatal("Install with empty payload succeeded")
	}
	invalid := ParseOptions([]string{"/DIR=relative\\dir"})
	if err := Install(invalid, "0.0.0-test", "english", v1, nil, nil); err == nil {
		t.Fatal("Install into a relative folder succeeded")
	}
	_ = fmt.Sprint()
}

// A fresh install over a seeded Inno Setup 0.10.13 layout inherits the
// desktopicon task from Inno's "Inno Setup: Selected Tasks" (no /TASKS= is
// given), creates the desktop shortcut, records it in the manifest, writes the
// cleaned install location and removes every value the old Inno Setup
// installer left in the Add/Remove Programs entry (including the four
// unprefixed version DWORDs). Uninstall removes both shortcuts.
func TestInstallDesktopTaskAndInnoARPUpgrade(t *testing.T) {
	isolateIdentity(t)
	appDir := filepath.Join(t.TempDir(), "MirrPane")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(appDir, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A 0.10.13 Inno Setup install: ARP entry with Inno values, a trailing
	// backslash on InstallLocation, and the old uninstaller files.
	key, _, err := registry.CreateKey(registry.CURRENT_USER, UninstallKeyPath(), registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{
		"Inno Setup: Setup Version":  "6.7.3",
		"Inno Setup: Selected Tasks": "desktopicon",
		"Inno Setup: App Path":       appDir + `\`,
		"InstallLocation":            appDir + `\`,
		"DisplayName":                "old name",
	} {
		if err := key.SetStringValue(name, val); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"MajorVersion", "MinorVersion", "VersionMajor", "VersionMinor"} {
		if err := key.SetDWordValue(name, 6); err != nil {
			t.Fatal(err)
		}
	}
	key.Close()
	writeFile("unins000.msg", "old msg")
	writeFile("unins000.dat", "old binary uninstall data")
	writeFile("unins000.exe", "old inno uninstaller")
	writeFile("MirrPane.exe", "old exe")

	opts := ParseOptions([]string{"/VERYSILENT", "/DIR=" + appDir})
	if err := Install(opts, "0.10.14-test", "english", syntheticPayload(t, "vcam-v1"), nil, nil); err != nil {
		t.Fatalf("Install over Inno layout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDir, "unins000.msg")); !os.IsNotExist(err) {
		t.Fatalf("Inno unins000.msg left behind (err %v)", err)
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("ARP entry missing: %v", err)
	}
	names, _ := k.ReadValueNames(-1)
	for _, name := range names {
		if strings.HasPrefix(name, "Inno Setup:") || name == "MajorVersion" || name == "MinorVersion" || name == "VersionMajor" || name == "VersionMinor" {
			t.Errorf("stale Inno value %q remained", name)
		}
	}
	loc, _, _ := k.GetStringValue("InstallLocation")
	ver, _, _ := k.GetStringValue("DisplayVersion")
	name, _, _ := k.GetStringValue("DisplayName")
	k.Close()
	if loc != appDir || ver != "0.10.14-test" || name != AppName {
		t.Errorf("ARP values: InstallLocation=%q DisplayVersion=%q DisplayName=%q", loc, ver, name)
	}

	m, err := LoadManifest(ManifestPath(appDir))
	if err != nil {
		t.Fatal(err)
	}
	if !m.HasTask("desktopicon") {
		t.Errorf("manifest tasks = %v, want desktopicon", m.Tasks)
	}
	desk := filepath.Join(UserDesktopDir(), AppName+".lnk")
	startMenu := filepath.Join(UserProgramsDir(), AppName+".lnk")
	if _, err := os.Stat(desk); err != nil {
		t.Fatalf("desktop shortcut missing: %v", err)
	}
	if _, err := os.Stat(startMenu); err != nil {
		t.Fatalf("Start Menu shortcut missing: %v", err)
	}

	if err := Uninstall(appDir, "0.10.14-test", opts, false, nil, nil); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	for _, lnk := range []string{desk, startMenu} {
		if _, err := os.Stat(lnk); !os.IsNotExist(err) {
			t.Errorf("shortcut %s still exists after uninstall (err %v)", lnk, err)
		}
	}
}

// An install without the desktopicon task records no tasks, so the uninstaller
// leaves a desktop shortcut of the same name alone.
func TestInstallWithoutDesktopTaskLeavesDesktopAlone(t *testing.T) {
	isolateIdentity(t)
	appDir := filepath.Join(t.TempDir(), "app")
	opts := ParseOptions([]string{"/VERYSILENT", "/DIR=" + appDir})
	if err := Install(opts, "0.10.14-test", "english", syntheticPayload(t, "vcam-v1"), nil, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	desk := filepath.Join(UserDesktopDir(), AppName+".lnk")
	if err := os.WriteFile(desk, []byte("user-made"), 0o644); err != nil {
		t.Skipf("cannot place a desktop file: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(desk) })
	if err := Uninstall(appDir, "0.10.14-test", opts, false, nil, nil); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if data, err := os.ReadFile(desk); err != nil || string(data) != "user-made" {
		t.Errorf("uninstall removed a desktop shortcut it did not create (data %q, err %v)", data, err)
	}
}

// An upgrade without /TASKS= keeps the desktopicon task recorded by the
// previous installation, so the desktop shortcut stays recorded for the
// uninstaller. An explicit !desktopicon (the wizard's unchecked box) is an
// opt-out and is not carried forward.
func TestUpgradeKeepsDesktopTask(t *testing.T) {
	isolateIdentity(t)
	appDir := filepath.Join(t.TempDir(), "app")
	install := func(extra ...string) {
		t.Helper()
		args := append([]string{"/VERYSILENT", "/DIR=" + appDir}, extra...)
		if err := Install(ParseOptions(args), "0.10.14-test", "english", syntheticPayload(t, "vcam-v1"), nil, nil); err != nil {
			t.Fatalf("Install(%v): %v", extra, err)
		}
	}
	desk := filepath.Join(UserDesktopDir(), AppName+".lnk")
	install("/TASKS=desktopicon")
	if _, err := os.Stat(desk); err != nil {
		t.Fatalf("desktop shortcut missing: %v", err)
	}
	// The in-app updater upgrades without /TASKS=.
	install()
	if m, err := LoadManifest(ManifestPath(appDir)); err != nil || !m.HasTask("desktopicon") {
		t.Fatalf("upgrade dropped the desktopicon task: %+v, %v", m, err)
	}
	if _, err := os.Stat(desk); err != nil {
		t.Fatalf("desktop shortcut gone after upgrade: %v", err)
	}
	// The interactive wizard's unchecked box passes !desktopicon.
	install("/TASKS=!desktopicon")
	if m, err := LoadManifest(ManifestPath(appDir)); err != nil || m.HasTask("desktopicon") {
		t.Fatalf("explicit !desktopicon was not honoured: %+v, %v", m, err)
	}
	if err := Uninstall(appDir, "0.10.14-test", ParseOptions([]string{"/VERYSILENT", "/DIR=" + appDir}), false, nil, nil); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(desk); err != nil {
		t.Fatalf("explicit opt-out should leave the desktop shortcut for the user: %v", err)
	}
	_ = os.Remove(desk)
}

// When a release file cannot be removed the uninstall reports deleteFailed
// and keeps the Add/Remove Programs entry (with it the uninstaller path) so
// the uninstall can be retried once the file is free.
func TestUninstallKeepsEntryWhenFileLocked(t *testing.T) {
	isolateIdentity(t)
	appDir := filepath.Join(t.TempDir(), "app")
	installOpts := ParseOptions([]string{"/VERYSILENT", "/DIR=" + appDir})
	if err := Install(installOpts, "0.10.14-test", "english", syntheticPayload(t, "vcam-v1"), nil, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "config", "config.json"), []byte(`{"keep":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	exePath := filepath.Join(appDir, AppExe)
	p, err := windows.UTF16PtrFromString(exePath)
	if err != nil {
		t.Fatal(err)
	}
	// The temp copy's options: --uninstall-handoff leaves unins000.exe to the
	// original process, as in a real uninstall.
	opts := ParseOptions([]string{"/VERYSILENT", "--uninstall-handoff", "/DIR=" + appDir})
	// A handle with no sharing keeps MirrPane.exe undeletable, standing in for
	// a MirrPane running elevated (which Setup cannot close) or another
	// process holding a release file.
	locked, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("lock %s: %v", exePath, err)
	}
	defer windows.CloseHandle(locked)

	err = Uninstall(appDir, "0.10.14-test", opts, true, nil, nil)
	var userErr *UserError
	if !errors.As(err, &userErr) || userErr.Key != ErrKeyDeleteFailed || !strings.Contains(userErr.Arg, AppExe) {
		t.Fatalf("Uninstall with locked exe = %v, want deleteFailed naming %s", err, AppExe)
	}
	if _, err := os.Stat(filepath.Join(appDir, "config")); err != nil {
		t.Fatalf("user data deleted despite failed uninstall: %v", err)
	}
	if _, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE); err != nil {
		t.Fatalf("uninstall entry removed despite leftover files: %v", err)
	}
	if _, err := os.Stat(UninstallerPath(appDir)); err != nil {
		t.Fatalf("uninstaller removed despite failure: %v", err)
	}

	// With the lock gone the retry completes and removes the entry.
	windows.CloseHandle(locked)
	locked = 0
	if err := Uninstall(appDir, "0.10.14-test", opts, false, nil, nil); err != nil {
		t.Fatalf("retry Uninstall: %v", err)
	}
	if _, err := registry.OpenKey(registry.CURRENT_USER, UninstallKeyPath(), registry.QUERY_VALUE); err == nil {
		t.Fatal("uninstall entry still present after successful retry")
	}
}
