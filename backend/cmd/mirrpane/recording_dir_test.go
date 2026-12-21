package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// TestUIPrefsRecordDir guards the recordings folder preference: it is
// normalized on load and save, and anything that is not an absolute path is
// dropped back to the default folder.
func TestUIPrefsRecordDir(t *testing.T) {
	if got := DefaultUIPrefs().RecordDir; got != "" {
		t.Fatalf("default RecordDir = %q, want empty (default folder beside the program)", got)
	}

	chosen := t.TempDir()
	padded := "  " + chosen + string(filepath.Separator) + "  "
	if got := UIPrefsFromMap(map[string]any{"recordDir": padded}).RecordDir; got != filepath.Clean(chosen) {
		t.Fatalf("recordDir %q sanitized to %q, want %q", padded, got, filepath.Clean(chosen))
	}
	for _, bad := range []any{
		"recordings",
		filepath.Join("relative", "clips"),
		"   ",
		chosen + "\x00evil",
		chosen + string(filepath.Separator) + strings.Repeat("x", 1100),
		42,
		nil,
	} {
		if got := UIPrefsFromMap(map[string]any{"recordDir": bad}).RecordDir; got != "" {
			t.Fatalf("recordDir %v sanitized to %q, want empty", bad, got)
		}
	}
	if got := (UIPrefs{RecordDir: filepath.Join("relative", "dir")}).Sanitize().RecordDir; got != "" {
		t.Fatalf("Sanitize kept a relative recordDir: %q", got)
	}

	install := t.TempDir()
	if err := os.MkdirAll(filepath.Join(install, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	prefs := DefaultUIPrefs()
	prefs.RecordDir = chosen
	if err := prefs.Save(install); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := LoadUIPrefs(install).RecordDir; got != filepath.Clean(chosen) {
		t.Fatalf("reloaded RecordDir = %q, want %q", got, filepath.Clean(chosen))
	}
}

// TestSettingsRecordingFolder guards the recordings folder setting: the
// settings row shows the current folder, the native folder picker's choice is
// stored and persisted, cancelling leaves the setting alone, and both 恢復預設
// and picking the default folder return to the default folder beside the
// program.
func TestSettingsRecordingFolder(t *testing.T) {
	install := t.TempDir()
	a := newMirrPaneApp(install, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 4
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	defaultDir := filepath.Join(install, "recordings")
	if a.recordingsDir() != defaultDir {
		t.Fatalf("default recordingsDir = %q, want %q", a.recordingsDir(), defaultDir)
	}
	if !view.HasText(defaultDir + "（預設）") {
		t.Fatalf("settings does not show the default recordings folder: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "恢復預設"); ok {
		t.Fatal("the default folder offered 恢復預設")
	}

	origPick := pickFolder
	t.Cleanup(func() { pickFolder = origPick })
	var pickedTitle, pickedStart string
	pickResult, pickErr := "", error(nil)
	pickFolder = func(parent *mygo.Window, title, start string) (string, error) {
		pickedTitle, pickedStart = title, start
		return pickResult, pickErr
	}

	// Choosing a folder stores and persists it and updates the row.
	chosen := filepath.Join(t.TempDir(), "我的錄影")
	pickResult = chosen
	if err := view.Click("變更…"); err != nil {
		t.Fatalf("settings lost the folder picker button: %v", err)
	}
	if pickedTitle == "" || pickedStart != defaultDir {
		t.Fatalf("picker opened with title %q start %q, want a title and start %q", pickedTitle, pickedStart, defaultDir)
	}
	if a.prefs.RecordDir != chosen || a.recordingsDir() != chosen {
		t.Fatalf("chosen folder not applied: prefs=%q dir=%q", a.prefs.RecordDir, a.recordingsDir())
	}
	waitFor(t, "the chosen recordings folder to persist", func() bool {
		return LoadUIPrefs(install).RecordDir == chosen
	})
	view.Frame()
	if !view.HasText(chosen) {
		t.Fatalf("settings does not show the chosen folder %q: %v", chosen, view.Texts())
	}
	if !view.HasText("錄影將儲存到：" + chosen) {
		t.Fatalf("choosing a folder showed no confirmation: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "恢復預設"); !ok {
		t.Fatalf("a custom folder did not offer 恢復預設: %v", view.Texts())
	}

	// Cancelling the picker changes nothing.
	other := filepath.Join(t.TempDir(), "other")
	pickResult = ""
	if err := view.Click("變更…"); err != nil {
		t.Fatal(err)
	}
	if pickedStart != chosen {
		t.Fatalf("picker reopened at %q, want the current folder %q", pickedStart, chosen)
	}
	if a.prefs.RecordDir != chosen {
		t.Fatalf("cancelling the picker changed the folder to %q", a.prefs.RecordDir)
	}

	// A picker failure is reported instead of silently ignored.
	pickErr = errors.New("boom")
	a.pendingToast = ""
	view.Frame()
	if err := view.Click("變更…"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText("無法開啟資料夾選擇器：boom") {
		t.Fatalf("picker failure showed no toast: %v", view.Texts())
	}
	if a.prefs.RecordDir != chosen {
		t.Fatalf("picker failure changed the folder to %q", a.prefs.RecordDir)
	}
	pickErr = nil

	// 恢復預設 clears the stored folder.
	view.Frame()
	if err := view.Click("恢復預設"); err != nil {
		t.Fatalf("clicking 恢復預設: %v", err)
	}
	if a.prefs.RecordDir != "" || a.recordingsDir() != defaultDir {
		t.Fatalf("恢復預設 left prefs=%q dir=%q", a.prefs.RecordDir, a.recordingsDir())
	}
	waitFor(t, "the restored default folder to persist", func() bool {
		return LoadUIPrefs(install).RecordDir == ""
	})
	view.Frame()
	if !view.HasText(defaultDir + "（預設）") {
		t.Fatalf("settings did not return to the default folder: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "恢復預設"); ok {
		t.Fatal("恢復預設 stayed after resetting")
	}

	// Picking the default folder itself stores the empty value, so the
	// default keeps following the program folder.
	pickResult = other
	if err := view.Click("變更…"); err != nil {
		t.Fatal(err)
	}
	if a.prefs.RecordDir != other {
		t.Fatalf("second choice not applied: %q", a.prefs.RecordDir)
	}
	waitFor(t, "the second choice to persist", func() bool {
		return LoadUIPrefs(install).RecordDir == other
	})
	pickResult = defaultDir
	view.Frame()
	if err := view.Click("變更…"); err != nil {
		t.Fatal(err)
	}
	if a.prefs.RecordDir != "" {
		t.Fatalf("picking the default folder stored %q, want the empty default", a.prefs.RecordDir)
	}
	waitFor(t, "the default choice to persist", func() bool {
		return LoadUIPrefs(install).RecordDir == ""
	})
}

// TestSettingsOpenButtonOpensRecordingsFolder guards the row's 開啟 button:
// clicking it opens the currently configured recordings folder.
func TestSettingsOpenButtonOpensRecordingsFolder(t *testing.T) {
	origOpen := openFolder
	t.Cleanup(func() { openFolder = origOpen })
	var opened []string
	openFolder = func(dir string) error {
		opened = append(opened, dir)
		return nil
	}

	install := t.TempDir()
	chosen := filepath.Join(t.TempDir(), "clips")
	a := newMirrPaneApp(install, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	next := a.prefs
	next.RecordDir = chosen
	a.prefs = next
	a.settingsTab = 4
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if err := view.Click("開啟"); err != nil {
		t.Fatalf("settings lost the open-folder button: %v", err)
	}
	if len(opened) != 1 || opened[0] != chosen {
		t.Fatalf("開啟 opened %v, want [%q]", opened, chosen)
	}
	if fi, err := os.Stat(chosen); err != nil || !fi.IsDir() {
		t.Fatalf("chosen recordings folder was not created: %v", err)
	}
}

// TestSettingsGeneralFitsDefaultWindow guards the default 1280×800 window:
// with a receiver state populating the connection info, the whole general tab
// — 維護 and the Android switch included — stays on screen without scrolling,
// and the recordings tab keeps its folder row visible too.
func TestSettingsGeneralFitsDefaultWindow(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := guardWaitingState()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	for _, name := range []string{"截圖資料夾", "清除信任裝置", "重設配對身分"} {
		info, ok := view.AccessByRole(ui.RoleButton, name)
		if !ok || info.Bounds.H < 34 {
			t.Fatalf("%q is clipped in the default window: ok=%v bounds=%+v", name, ok, info.Bounds)
		}
	}
	sw, ok := view.AccessByRole(ui.RoleSwitch, "連線期間保持手機清醒")
	if !ok || sw.Bounds.H < 28 {
		t.Fatalf("the keep-awake switch is clipped in the default window: ok=%v bounds=%+v", ok, sw.Bounds)
	}
	if r, ok := view.Find("Android 鏡像"); !ok || r.H < 16 {
		t.Fatalf("the Android section header is clipped in the default window: ok=%v rect=%+v", ok, r)
	}
	a.settingsTab = 4
	view.Frame()
	for _, name := range []string{"開啟", "變更…"} {
		info, ok := view.AccessByRole(ui.RoleButton, name)
		if !ok || info.Bounds.H < 34 {
			t.Fatalf("%q is clipped in the recordings tab: ok=%v bounds=%+v", name, ok, info.Bounds)
		}
	}
}

// TestOpenRecordingsUsesChosenFolder guards the recording row's 開啟 button:
// it opens the chosen folder (creating it when missing) and reports failures
// instead of doing nothing.
func TestOpenRecordingsUsesChosenFolder(t *testing.T) {
	origOpen := openFolder
	t.Cleanup(func() { openFolder = origOpen })
	var opened []string
	openErr := error(nil)
	openFolder = func(dir string) error {
		opened = append(opened, dir)
		return openErr
	}

	install := t.TempDir()
	chosen := filepath.Join(t.TempDir(), "nested", "clips")
	a := &mirrpaneApp{installDir: install, prefs: UIPrefs{RecordDir: chosen}}
	a.openRecordings()
	if len(opened) != 1 || opened[0] != chosen {
		t.Fatalf("openRecordings opened %v, want [%q]", opened, chosen)
	}
	if fi, err := os.Stat(chosen); err != nil || !fi.IsDir() {
		t.Fatalf("chosen recordings folder was not created: %v", err)
	}

	// No custom folder: the default folder beside the program is created and
	// opened.
	a2 := &mirrpaneApp{installDir: install}
	opened = nil
	a2.openRecordings()
	want := filepath.Join(install, "recordings")
	if len(opened) != 1 || opened[0] != want {
		t.Fatalf("default openRecordings opened %v, want [%q]", opened, want)
	}
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() {
		t.Fatalf("default recordings folder was not created: %v", err)
	}

	// A file where the folder belongs is reported, not passed to Explorer.
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "recordings"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	opened = nil
	a3 := &mirrpaneApp{installDir: blocked}
	a3.openRecordings()
	if len(opened) != 0 {
		t.Fatalf("blocked folder was still opened: %v", opened)
	}
	if !strings.Contains(a3.pendingToast, "無法建立錄影資料夾") {
		t.Fatalf("uncreatable recordings folder went unreported: %q", a3.pendingToast)
	}

	// A failure from the file manager is reported too.
	openErr = errors.New("explorer missing")
	a4 := &mirrpaneApp{installDir: install}
	a4.openRecordings()
	if !strings.Contains(a4.pendingToast, "無法開啟錄影資料夾") || !strings.Contains(a4.pendingToast, "explorer missing") {
		t.Fatalf("open failure went unreported: %q", a4.pendingToast)
	}
}
