//go:build windows

package setup

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		RemoveShortcuts(&log)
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
		key.Close()
		if name != AppName || ver != "0.0.0-test" {
			t.Fatalf("ARP DisplayName=%q DisplayVersion=%q", name, ver)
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
