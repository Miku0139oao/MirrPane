//go:build windows

package setup

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateQuitEventMatchesApp pins the FNV-1a algorithm shared with the app
// (cmd/mirrpane/updatequit_windows.go) and scripts/test-installer.ps1.
func TestUpdateQuitEventMatchesApp(t *testing.T) {
	cases := map[string]string{
		`C:\Users\Example\AppData\Local\Programs\MirrPane`: `Local\MirrPane.UpdateQuit-9d6ecebb`,
		`D:\Tools\MirrPane\`: `Local\MirrPane.UpdateQuit-98dfafa6`,
		`C:/Users/Example/AppData/Local/Programs/MirrPane/`: `Local\MirrPane.UpdateQuit-9d6ecebb`,
	}
	for in, want := range cases {
		if got := UpdateQuitEventName(in); got != want {
			t.Errorf("UpdateQuitEventName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeDirAndPathsEqual(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\a\MirrPane\`: "C:\\Users\\a\\MirrPane",
		`C:/Users/a/MirrPane/`: "C:\\Users\\a\\MirrPane",
		`D:\`:                  `D:\`,
		`C:\`:                  `C:\`,
	} {
		if got := NormalizeDir(in); got != want {
			t.Errorf("NormalizeDir(%q) = %q, want %q", in, got, want)
		}
	}
	if !PathsEqual(`C:\Apps\MirrPane\`, `c:/apps/mirrpane`) {
		t.Fatal("PathsEqual should ignore case, slashes and a trailing backslash")
	}
	if PathsEqual(`C:\Apps\MirrPane`, `D:\Apps\MirrPane`) {
		t.Fatal("PathsEqual matched different drives")
	}
}

func TestParseOptions(t *testing.T) {
	opts := ParseOptions([]string{
		"/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART",
		`/DIR=C:\Program Files\MirrPane`,
		"/TASKS=desktopicon,other",
		`/LOG=C:\Temp\install.log`,
		"/LANG=English",
		"--uninstall-dir=D:\\Apps\\MirrPane",
	})
	if !opts.VerySilent || !opts.IsSilent() || !opts.SuppressMsgBoxes || !opts.NoRestart {
		t.Fatalf("flags = %+v", opts)
	}
	if opts.Dir != `C:\Program Files\MirrPane` {
		t.Fatalf("Dir = %q", opts.Dir)
	}
	if !opts.HasTask("desktopicon") || !opts.HasTask("OTHER") || opts.HasTask("nope") {
		t.Fatalf("Tasks = %v", opts.Tasks)
	}
	if opts.LogPath != `C:\Temp\install.log` || opts.Lang != "english" {
		t.Fatalf("log=%q lang=%q", opts.LogPath, opts.Lang)
	}
	if opts.UninstallDir != `D:\Apps\MirrPane` {
		t.Fatalf("UninstallDir = %q", opts.UninstallDir)
	}
}

func TestParseOptionsSilentAndUninstall(t *testing.T) {
	opts := ParseOptions([]string{"/silent", "/deleteuserdata"})
	if !opts.Silent || opts.VerySilent || !opts.IsSilent() {
		t.Fatalf("silent flags = %+v", opts)
	}
	if !opts.DeleteUserData {
		t.Fatal("/deleteuserdata not recognized case-insensitively")
	}
	quiet := ParseOptions([]string{"/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/DELETEUSERDATA"})
	if !quiet.DeleteUserData || !quiet.IsSilent() {
		t.Fatalf("uninstall flags = %+v", quiet)
	}
	bareLog := ParseOptions([]string{"/LOG"})
	if bareLog.LogPath == "" {
		t.Fatal("bare /LOG did not select a log file")
	}
}

func TestLanguageSelection(t *testing.T) {
	for in, want := range map[string]string{
		"english": "english", "en-US": "english", "chinesetraditional": "chinesetraditional",
		"zh-TW": "chinesetraditional", "zh-CN": "", "klingon": "",
	} {
		if got := NormalizeLanguage(in); got != want {
			t.Errorf("NormalizeLanguage(%q) = %q, want %q", in, got, want)
		}
	}
	if lang := ResolveLanguage("english"); lang != "english" {
		t.Fatalf("ResolveLanguage(english) = %q", lang)
	}
	if lang := ResolveLanguage(""); lang != "chinesetraditional" && lang != "english" {
		t.Fatalf("ResolveLanguage(\"\") = %q", lang)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	m := &Manifest{
		Version:    "1.2.3",
		InstallDir: `C:\Apps\MirrPane`,
		Files:      []string{"MirrPane.exe", "ffmpeg/avcodec-63.dll", "unins000.exe"},
		Dirs:       []string{"ffmpeg", "virtual-camera"},
		SizeKB:     42,
		Tasks:      []string{"desktopicon"},
		Language:   "chinesetraditional",
	}
	path := filepath.Join(dir, "unins000.dat")
	if err := m.Write(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != m.Version || got.SizeKB != m.SizeKB || len(got.Files) != len(m.Files) || got.Files[1] != m.Files[1] {
		t.Fatalf("manifest = %+v", got)
	}
	if _, err := LoadManifest(filepath.Join(dir, "missing.dat")); err == nil {
		t.Fatal("missing manifest loaded without error")
	}
}

func TestValidRelativePath(t *testing.T) {
	for _, good := range []string{"MirrPane.exe", "ffmpeg/avcodec-63.dll", `virtual-camera\MirrPaneVirtualCamera.dll`} {
		if !ValidRelativePath(good) {
			t.Errorf("ValidRelativePath(%q) = false", good)
		}
	}
	for _, bad := range []string{"", "../x", "a/../../b", `/abs`, `C:\abs`, "a\x00b"} {
		if ValidRelativePath(bad) {
			t.Errorf("ValidRelativePath(%q) = true", bad)
		}
	}
}

func TestExtractPayloadWritesFilesAndReportsProgress(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"MirrPane.exe":           "exe-bytes",
		"ffmpeg/avcodec-63.dll":  "dll-bytes",
		"virtual-camera/cam.dll": "cam-bytes",
		"unins000.exe":           "unsetup",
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
	dest := t.TempDir()
	var lastDone, lastTotal int64
	files, dirs, total, err := ExtractPayload(buf.Bytes(), dest, func(done, total int64, name string) {
		lastDone, lastTotal = done, total
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 || lastDone != total || lastTotal != total || total == 0 {
		t.Fatalf("files=%v progress=%d/%d total=%d", files, lastDone, lastTotal, total)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "ffmpeg", "avcodec-63.dll")); err != nil || string(data) != "dll-bytes" {
		t.Fatalf("extracted dll = %q, %v", data, err)
	}
	foundDir := false
	for _, d := range dirs {
		if d == "virtual-camera" {
			foundDir = true
		}
	}
	if !foundDir {
		t.Fatalf("dirs = %v", dirs)
	}
	// Overwriting an existing file replaces its bytes.
	if err := os.WriteFile(filepath.Join(dest, "MirrPane.exe"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ExtractPayload(buf.Bytes(), dest, nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dest, "MirrPane.exe")); string(data) != "exe-bytes" {
		t.Fatalf("overwritten exe = %q", data)
	}
}

func TestExtractPayloadRejectsTraversal(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("../escape.txt")
	_, _ = w.Write([]byte("bad"))
	_ = zw.Close()
	if _, _, _, err := ExtractPayload(buf.Bytes(), t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("traversal error = %v", err)
	}
}

func TestShortcutRoundTrip(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "MirrPane.exe")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	lnk := filepath.Join(dir, "Test.lnk")
	if err := createShortcut(lnk, target, dir, "MirrPane"); err != nil {
		t.Fatalf("createShortcut: %v", err)
	}
	got, err := resolveShortcutPath(lnk)
	if err != nil {
		t.Fatalf("resolveShortcutPath: %v", err)
	}
	// The Shell expands 8.3 short folder names (CI's runner ~1) to long paths
	// when reading the link back, so compare both through their final path.
	resolve := func(p string) string {
		if final, err := filepath.EvalSymlinks(p); err == nil {
			return final
		}
		return p
	}
	if !PathsEqual(resolve(got), resolve(target)) {
		t.Fatalf("shortcut target = %q, want %q", got, target)
	}
}

func TestPrepareVcamAsideAndRollback(t *testing.T) {
	appDir := t.TempDir()
	vcamDir := filepath.Join(appDir, "virtual-camera")
	if err := os.MkdirAll(vcamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(vcamDir, "MirrPaneVirtualCamera.dll")
	if err := os.WriteFile(live, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var log Logger
	aside, err := PrepareVcamAside(appDir, "1.0.0", &log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(live); !os.IsNotExist(err) {
		t.Fatalf("live DLL still present after aside: %v", err)
	}
	if !strings.HasSuffix(aside.OldPath, `MirrPaneVirtualCamera.dll.old-1.0.0`) {
		t.Fatalf("old path = %q", aside.OldPath)
	}
	// A partial new DLL is removed and the previous image restored.
	if err := os.WriteFile(live, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	aside.Rollback(&log)
	if data, err := os.ReadFile(live); err != nil || string(data) != "v1" {
		t.Fatalf("rollback live = %q, %v", data, err)
	}
	if _, err := os.Stat(aside.OldPath); !os.IsNotExist(err) {
		t.Fatalf("old image still present after rollback: %v", err)
	}

	// PostInstall removes an unlocked previous image; a second aside name gets
	// a numbered suffix when the first exists.
	aside2, err := PrepareVcamAside(appDir, "1.0.0", &log)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(live, []byte("v2"), 0o644)
	aside2.PostInstall(&log)
	if _, err := os.Stat(aside2.OldPath); !os.IsNotExist(err) {
		t.Fatalf("unlocked old image kept: %v", err)
	}
	_ = os.WriteFile(filepath.Join(vcamDir, "MirrPaneVirtualCamera.dll.old-1.0.0"), []byte("stale"), 0o644)
	aside3, err := PrepareVcamAside(appDir, "1.0.0", &log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(aside3.OldPath, ".old-1.0.0.2") {
		t.Fatalf("second aside = %q, want numbered suffix", aside3.OldPath)
	}
}

func TestCloseToTrayPreferenceScan(t *testing.T) {
	appDir := t.TempDir()
	cfg := filepath.Join(appDir, "config")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if closeToTrayEnabled(appDir) {
		t.Fatal("missing prefs reported close-to-tray")
	}
	if err := os.WriteFile(filepath.Join(cfg, "ui_prefs.json"), []byte(`{"closeToTray": true, "language": "chinesetraditional"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !closeToTrayEnabled(appDir) {
		t.Fatal("closeToTray true not detected")
	}
	if err := os.WriteFile(filepath.Join(cfg, "ui_prefs.json"), []byte(`{"closeToTray": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if closeToTrayEnabled(appDir) {
		t.Fatal("closeToTray false reported true")
	}
}
