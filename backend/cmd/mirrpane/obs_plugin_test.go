package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed/obsfeedtest"
	"github.com/egoist/mygo/ui"
)

func writeTestFileBytes(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	writeTestFileBytes(t, path, []byte(content))
}

// writeTestDLL writes a synthetic native DLL carrying the shared-memory
// protocol identity the app checks (obsfeedtest.BuildDLL). payload varies the
// bytes so two builds still compare unequal, like rebuilt components do.
func writeTestDLL(t *testing.T, path, payload string) {
	t.Helper()
	writeTestFileBytes(t, path, obsfeedtest.BuildDLL(obsfeed.Version, obsfeed.Magic, []byte(payload)))
}

// The install copies the bundled DLL to the OBS plugins folder under
// ProgramData, and the status follows the content: not installed, installed,
// outdated, and missing bundled file.
func TestOBSPluginDetectAndInstall(t *testing.T) {
	appdata := t.TempDir()
	t.Setenv("ProgramData", appdata)

	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "obs-plugin", "MirrPaneOBS.dll")
	target, err := obsPluginInstallPath()
	if err != nil {
		t.Fatalf("obsPluginInstallPath: %v", err)
	}
	wantTarget := filepath.Join(appdata, "obs-studio", "plugins", "MirrPaneOBS", "bin", "64bit", "MirrPaneOBS.dll")
	if target != wantTarget {
		t.Fatalf("install path = %q, want %q", target, wantTarget)
	}

	if got := detectOBSPluginState(bundled); got != obsPluginBundledMissing {
		t.Fatalf("without bundled DLL: state = %v, want bundled missing", got)
	}
	if err := installOBSPlugin(bundled); err == nil {
		t.Fatal("install succeeded without a bundled DLL")
	}

	writeTestDLL(t, bundled, "plugin v1")
	if got := detectOBSPluginState(bundled); got != obsPluginNotInstalled {
		t.Fatalf("fresh: state = %v, want not installed", got)
	}
	if err := installOBSPlugin(bundled); err != nil {
		t.Fatalf("install: %v", err)
	}
	got, err := os.ReadFile(target)
	want, _ := os.ReadFile(bundled)
	if err != nil || len(want) == 0 || string(got) != string(want) {
		t.Fatalf("installed file = %d bytes (%v), want the bundled DLL (%d bytes)", len(got), err, len(want))
	}
	if state := detectOBSPluginState(bundled); state != obsPluginInstalled {
		t.Fatalf("after install: state = %v, want installed", state)
	}

	writeTestDLL(t, bundled, "plugin v2 longer")
	if state := detectOBSPluginState(bundled); state != obsPluginOutdated {
		t.Fatalf("newer bundled DLL: state = %v, want outdated", state)
	}
	if err := installOBSPlugin(bundled); err != nil {
		t.Fatalf("update: %v", err)
	}
	if state := detectOBSPluginState(bundled); state != obsPluginInstalled {
		t.Fatalf("after update: state = %v, want installed", state)
	}

	if err := os.Remove(bundled); err != nil {
		t.Fatal(err)
	}
	if state := detectOBSPluginState(bundled); state != obsPluginBundledMissing {
		t.Fatalf("removed bundled DLL: state = %v, want bundled missing", state)
	}
}

// The OBS card reports the plugin connection over the FLV one, shows the
// install state and installs the bundled DLL with one click.
func TestSettingsOBSPluginInstallAndStatus(t *testing.T) {
	appdata := t.TempDir()
	t.Setenv("ProgramData", appdata)

	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "obs-plugin", "MirrPaneOBS.dll")
	writeTestDLL(t, bundled, "plugin bytes")

	a := newMirrPaneApp(installDir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	a.settingsTab = 4
	a.openSettings()
	// Keep the virtual camera card out of this machine's real per-user and
	// machine-wide registrations so its buttons never leak into the OBS
	// card's assertions.
	vircamUser, vircamMachine := newTestVircamRoots(t)
	a.vircamClassesPath = vircamUser.path
	a.vircamMachineClassesPath = vircamMachine.path
	a.invalidateVircamStatus()

	// Not installed: the card offers the install button.
	waiting := guardWaitingState()
	waiting.ObsURL = "http://127.0.0.1:47821/live.flv"
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("OBS 外掛（低延遲）") || !hasExactText(view, "未安裝") {
		t.Fatalf("not-installed state missing: %v", view.Texts())
	}
	btn, ok := view.AccessByRole(ui.RoleButton, "安裝 OBS 外掛")
	if !ok || btn.Bounds.H < 30 {
		t.Fatalf("安裝 OBS 外掛 button missing or clipped: ok=%v bounds=%+v", ok, btn.Bounds)
	}

	// One click installs into the per-user OBS plugins folder.
	if err := view.Click("安裝 OBS 外掛"); err != nil {
		t.Fatalf("clicking 安裝 OBS 外掛: %v", err)
	}
	waitFor(t, "OBS plugin install to finish", func() bool { drain(); return !a.obsPluginBusy })
	target, err := obsPluginInstallPath()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(obsfeedtest.BuildDLL(obsfeed.Version, obsfeed.Magic, []byte("plugin bytes"))) {
		t.Fatalf("installed DLL = %d bytes (%v), want the bundled DLL", len(got), err)
	}
	view.Frame()
	if !view.HasText("已安裝 OBS 外掛，重新啟動 OBS 後在來源新增「鏡屏 MirrPane（低延遲）」") {
		t.Fatalf("install toast missing: %v", view.Texts())
	}
	if !hasExactText(view, "已安裝") {
		t.Fatalf("installed status missing: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "重新安裝"); !ok {
		t.Fatalf("installed state does not offer 重新安裝: %v", view.Texts())
	}

	// A newer bundled DLL shows as outdated.
	writeTestDLL(t, bundled, "plugin bytes v2")
	a.invalidateOBSPluginStatus()
	view.Frame()
	if !hasExactText(view, "有新版可更新") {
		t.Fatalf("outdated status missing: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "更新外掛"); !ok {
		t.Fatalf("outdated state does not offer 更新外掛: %v", view.Texts())
	}

	// The plugin connection is reported over the FLV status.
	live := guardLiveState()
	live.ObsURL = "http://127.0.0.1:47821/live.flv"
	live.ObsClients = 1
	live.ObsPlugin = true
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &live})
	view.Frame()
	if !hasExactText(view, "OBS 外掛已連線") {
		t.Fatalf("connected plugin status missing: %v", view.Texts())
	}
	if hasExactText(view, "OBS 已連線") {
		t.Fatalf("FLV status shown while the plugin is connected: %v", view.Texts())
	}

	idle := guardWaitingState()
	idle.ObsURL = "http://127.0.0.1:47821/live.flv"
	idle.ObsPlugin = true
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &idle})
	view.Frame()
	if !hasExactText(view, "OBS 外掛已連線・等待鏡像") {
		t.Fatalf("idle plugin status missing: %v", view.Texts())
	}

	// A build without the bundled DLL explains it and offers no install.
	if err := os.Remove(bundled); err != nil {
		t.Fatal(err)
	}
	a.invalidateOBSPluginStatus()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view.Frame()
	if !hasExactText(view, "此建置未隨附外掛檔") {
		t.Fatalf("missing bundled DLL status missing: %v", view.Texts())
	}
	for _, label := range []string{"安裝 OBS 外掛", "重新安裝", "更新外掛"} {
		if _, ok := view.AccessByRole(ui.RoleButton, label); ok {
			t.Fatalf("missing bundled DLL still offered %q: %v", label, view.Texts())
		}
	}
}

// The receiver's obsPlugin flag must reach the settings card: a change alone
// rebuilds the window.
func TestSnapshotUIChangedTracksObsPlugin(t *testing.T) {
	baseState := guardWaitingState()
	baseState.ObsURL = "http://127.0.0.1:47821/live.flv"
	base := Snapshot{Phase: PhaseWaiting, State: &baseState}

	sameState := baseState
	if snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &sameState}, false) {
		t.Fatal("unchanged obsPlugin rebuilt the window")
	}
	pluginState := baseState
	pluginState.ObsPlugin = true
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &pluginState}, false) {
		t.Fatal("obsPlugin false -> true did not count as a UI change")
	}
	if !snapshotUIChanged(Snapshot{Phase: PhaseWaiting, State: &pluginState}, base, false) {
		t.Fatal("obsPlugin true -> false did not count as a UI change")
	}

	// JSON from the receiver sets the flag; older receivers omit it.
	var st ReceiverState
	if err := json.Unmarshal([]byte(`{"status":"live","obsPlugin":true}`), &st); err != nil || !st.ObsPlugin {
		t.Fatalf("unmarshal obsPlugin: %v %+v", err, st)
	}
	var omitted ReceiverState
	if err := json.Unmarshal([]byte(`{"status":"live"}`), &omitted); err != nil || omitted.ObsPlugin {
		t.Fatalf("unmarshal without obsPlugin: %v %+v", err, omitted)
	}
}

// installOBSPlugin reports a readable reason when the bundled file is gone.
func TestInstallOBSPluginMissingBundledMessage(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	err := installOBSPlugin(filepath.Join(t.TempDir(), "missing.dll"))
	if err == nil || !strings.Contains(err.Error(), "找不到隨附的外掛檔") {
		t.Fatalf("err = %v, want the missing-bundled-file message", err)
	}
}

// When the installed DLL cannot be replaced (OBS still running, or the file
// was installed by an elevated run or another Windows account), the error
// names the file to delete by hand and no temporary file is left behind.
func TestInstallOBSPluginReplaceFailureMessage(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	bundled := filepath.Join(t.TempDir(), "obs-plugin", "MirrPaneOBS.dll")
	writeTestDLL(t, bundled, "plugin bytes")
	target, err := obsPluginInstallPath()
	if err != nil {
		t.Fatal(err)
	}
	// A directory where the DLL belongs makes the replace fail.
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	err = installOBSPlugin(bundled)
	if err == nil {
		t.Fatal("install succeeded over a directory")
	}
	if !strings.Contains(err.Error(), "請先關閉 OBS") || !strings.Contains(err.Error(), target) {
		t.Fatalf("err = %v, want the close-OBS hint and the file to delete (%s)", err, target)
	}
	if _, statErr := os.Stat(target + ".tmp"); !os.IsNotExist(statErr) {
		t.Fatalf("temporary file left behind: %v", statErr)
	}
}

// obsPluginStatus revalidates its cached verdict by file metadata only: a
// content change that keeps size and modification time is not re-read, while a
// new size or modification time is noticed on the next revalidation.
func TestOBSPluginStatusCachesByMetadata(t *testing.T) {
	appdata := t.TempDir()
	t.Setenv("ProgramData", appdata)
	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "obs-plugin", "MirrPaneOBS.dll")
	writeTestDLL(t, bundled, "plugin v1")
	if err := installOBSPlugin(bundled); err != nil {
		t.Fatalf("install: %v", err)
	}
	a := newMirrPaneApp(installDir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	if got := a.obsPluginStatus(); got != obsPluginInstalled {
		t.Fatalf("status = %v, want installed", got)
	}
	info, err := os.Stat(bundled)
	if err != nil {
		t.Fatal(err)
	}
	writeTestDLL(t, bundled, "plugin v2") // same size, different bytes
	if err := os.Chtimes(bundled, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	a.obsPluginStatusAt = time.Time{} // let the one-second cache lapse
	if got := a.obsPluginStatus(); got != obsPluginInstalled {
		t.Fatalf("status after an invisible change = %v, want the cached installed", got)
	}
	writeTestDLL(t, bundled, "plugin v3 longer")
	a.obsPluginStatusAt = time.Time{}
	if got := a.obsPluginStatus(); got != obsPluginOutdated {
		t.Fatalf("status after a changed DLL = %v, want outdated", got)
	}
}

// A bundled plugin built for another shared-memory protocol (or not a PE DLL)
// is reported as incompatible and never copied over the installed plugin.
func TestOBSPluginRejectsIncompatibleDLL(t *testing.T) {
	appdata := t.TempDir()
	t.Setenv("ProgramData", appdata)
	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "obs-plugin", "MirrPaneOBS.dll")
	target, err := obsPluginInstallPath()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		bytes []byte
	}{
		{"foreign protocol", obsfeedtest.BuildDLL(obsfeed.Version+1, obsfeed.Magic, nil)},
		{"foreign magic", obsfeedtest.BuildDLL(obsfeed.Version, obsfeed.Magic^1, nil)},
		{"not a PE file", []byte("plugin bytes")},
	} {
		writeTestFileBytes(t, bundled, tc.bytes)
		if got := detectOBSPluginState(bundled); got != obsPluginIncompatible {
			t.Fatalf("%s: state = %v, want incompatible", tc.name, got)
		}
		if err := installOBSPlugin(bundled); err == nil || !strings.Contains(err.Error(), "版本不相容") {
			t.Fatalf("%s: install err = %v, want 版本不相容", tc.name, err)
		}
		if _, err := os.Stat(target); err == nil {
			t.Fatalf("%s: incompatible plugin was copied to %s", tc.name, target)
		}
	}
}
