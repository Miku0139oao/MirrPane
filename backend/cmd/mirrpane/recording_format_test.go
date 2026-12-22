package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// TestUIPrefsRecordFormat guards the recording format preference: MP4 is the
// default, MKV is the only other choice, and anything else falls back to MP4.
func TestUIPrefsRecordFormat(t *testing.T) {
	if got := DefaultUIPrefs().RecordFormat; got != "mp4" {
		t.Fatalf("default RecordFormat = %q, want mp4", got)
	}
	if got := UIPrefsFromMap(nil).RecordFormat; got != "mp4" {
		t.Fatalf("missing recordFormat = %q, want mp4", got)
	}
	if got := UIPrefsFromMap(map[string]any{"recordFormat": "mkv"}).RecordFormat; got != "mkv" {
		t.Fatalf("recordFormat mkv = %q", got)
	}
	if got := UIPrefsFromMap(map[string]any{"recordFormat": " MKV "}).RecordFormat; got != "mkv" {
		t.Fatalf("recordFormat padded MKV = %q, want mkv", got)
	}
	if got := UIPrefsFromMap(map[string]any{"recordFormat": "mp4"}).RecordFormat; got != "mp4" {
		t.Fatalf("recordFormat mp4 = %q", got)
	}
	for _, bad := range []any{"avi", "webm", "", "m kv", 3, nil, true} {
		if got := UIPrefsFromMap(map[string]any{"recordFormat": bad}).RecordFormat; got != "mp4" {
			t.Fatalf("recordFormat %v sanitized to %q, want mp4", bad, got)
		}
	}
	if got := (UIPrefs{}).Sanitize().RecordFormat; got != "mp4" {
		t.Fatalf("Sanitize of empty RecordFormat = %q, want mp4", got)
	}
	if got := (UIPrefs{RecordFormat: "MKV"}).Sanitize().RecordFormat; got != "mkv" {
		t.Fatalf("Sanitize of MKV = %q, want mkv", got)
	}

	install := t.TempDir()
	if err := os.MkdirAll(filepath.Join(install, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	prefs := DefaultUIPrefs()
	prefs.RecordFormat = "mkv"
	if err := prefs.Save(install); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := LoadUIPrefs(install).RecordFormat; got != "mkv" {
		t.Fatalf("reloaded RecordFormat = %q, want mkv", got)
	}
	data, err := os.ReadFile(UIPrefsPath(install))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"recordFormat": "mkv"`) {
		t.Fatalf("saved preferences lack recordFormat: %s", data)
	}
}

// TestSettingsRecordFormatRow guards the 格式 row in the recordings section:
// MP4 is preselected, choosing MKV stores and persists it immediately, and
// choosing MP4 switches back.
func TestSettingsRecordFormatRow(t *testing.T) {
	install := t.TempDir()
	a := newMirrPaneApp(install, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 4
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	if !view.HasText("格式") {
		t.Fatalf("settings lost the 格式 row: %v", view.Texts())
	}
	if !view.HasText("MP4 通用・MKV 無損音訊") {
		t.Fatalf("settings lost the concise format description: %v", view.Texts())
	}
	const formatDetail = "MP4：通用格式，音訊 AAC；MKV：音訊無損 PCM（Windows 內建播放器不支援，請用 VLC／MPV）"
	foundFormatDetail := false
	for _, info := range view.AccessAll() {
		if info.Description == formatDetail {
			foundFormatDetail = true
			break
		}
	}
	if !foundFormatDetail {
		t.Fatalf("settings lost the full format tooltip description: %q", formatDetail)
	}
	mp4, ok := view.AccessByRole(ui.RoleRadio, "MP4")
	if !ok || !mp4.Checked {
		t.Fatalf("MP4 is not the preselected format: ok=%v info=%+v", ok, mp4)
	}
	mkv, ok := view.AccessByRole(ui.RoleRadio, "MKV")
	if !ok || mkv.Checked {
		t.Fatalf("MKV should be an unchecked option: ok=%v info=%+v", ok, mkv)
	}

	if err := view.Click("MKV"); err != nil {
		t.Fatalf("clicking MKV: %v", err)
	}
	if a.prefs.RecordFormat != "mkv" {
		t.Fatalf("clicking MKV set RecordFormat = %q", a.prefs.RecordFormat)
	}
	waitFor(t, "the MKV format to persist", func() bool {
		return LoadUIPrefs(install).RecordFormat == "mkv"
	})
	view.Frame()
	if mkv, ok := view.AccessByRole(ui.RoleRadio, "MKV"); !ok || !mkv.Checked {
		t.Fatalf("MKV is not checked after choosing it: ok=%v info=%+v", ok, mkv)
	}
	if mp4, _ := view.AccessByRole(ui.RoleRadio, "MP4"); mp4.Checked {
		t.Fatal("MP4 stayed checked after choosing MKV")
	}

	if err := view.Click("MP4"); err != nil {
		t.Fatalf("clicking MP4: %v", err)
	}
	if a.prefs.RecordFormat != "mp4" {
		t.Fatalf("clicking MP4 set RecordFormat = %q", a.prefs.RecordFormat)
	}
	waitFor(t, "the MP4 format to persist", func() bool {
		return LoadUIPrefs(install).RecordFormat == "mp4"
	})
}

// TestToggleRecordingPassesFormat guards that the toolbar toggle sends the
// chosen format (MP4 when unset) with the folder to the receiver.
func TestToggleRecordingPassesFormat(t *testing.T) {
	type call struct{ method, path, body string }
	var mu sync.Mutex
	var calls []call
	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261222-120000.mp4")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.Path, string(body)})
		mu.Unlock()
		if r.URL.Path == "/api/record/start" {
			resp, _ := json.Marshal(map[string]string{"path": recPath})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(resp)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	for _, tc := range []struct{ pref, want string }{
		{"", "mp4"},
		{"mp4", "mp4"},
		{"mkv", "mkv"},
	} {
		t.Run("pref="+tc.pref, func(t *testing.T) {
			a := androidToggleTestApp(t, srv)
			drain := queueTestUI(a)
			a.prefs.RecordFormat = tc.pref
			dir := filepath.Join(t.TempDir(), "clips")
			a.prefs.RecordDir = dir
			mu.Lock()
			calls = nil
			mu.Unlock()
			a.toggleRecording()
			waitFor(t, "the start recording request", func() bool {
				drain()
				mu.Lock()
				defer mu.Unlock()
				return len(calls) >= 1
			})
			mu.Lock()
			got := calls[0]
			mu.Unlock()
			wantBody, _ := json.Marshal(map[string]string{"dir": dir, "format": tc.want, "quality": "high"})
			if got.method != http.MethodPost || got.path != "/api/record/start" || got.body != string(wantBody) {
				t.Fatalf("record start call = %+v, want POST /api/record/start %s", got, wantBody)
			}
		})
	}
}

// TestUIPrefsRecordQuality guards the recording quality preference: high is
// the default, standard and small are the other choices, and anything else
// falls back to high.
func TestUIPrefsRecordQuality(t *testing.T) {
	if got := DefaultUIPrefs().RecordQuality; got != "high" {
		t.Fatalf("default RecordQuality = %q, want high", got)
	}
	if got := UIPrefsFromMap(nil).RecordQuality; got != "high" {
		t.Fatalf("missing recordQuality = %q, want high", got)
	}
	for _, tc := range []struct{ raw, want string }{
		{"high", "high"},
		{"standard", "standard"},
		{"small", "small"},
		{" STANDARD ", "standard"},
		{"Small", "small"},
	} {
		if got := UIPrefsFromMap(map[string]any{"recordQuality": tc.raw}).RecordQuality; got != tc.want {
			t.Fatalf("recordQuality %q = %q, want %q", tc.raw, got, tc.want)
		}
	}
	for _, bad := range []any{"ultra", "low", "", "s mall", 3, nil, true} {
		if got := UIPrefsFromMap(map[string]any{"recordQuality": bad}).RecordQuality; got != "high" {
			t.Fatalf("recordQuality %v sanitized to %q, want high", bad, got)
		}
	}
	if got := (UIPrefs{}).Sanitize().RecordQuality; got != "high" {
		t.Fatalf("Sanitize of empty RecordQuality = %q, want high", got)
	}
	if got := (UIPrefs{RecordQuality: " STANDARD "}).Sanitize().RecordQuality; got != "standard" {
		t.Fatalf("Sanitize of padded STANDARD = %q, want standard", got)
	}

	install := t.TempDir()
	if err := os.MkdirAll(filepath.Join(install, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	prefs := DefaultUIPrefs()
	prefs.RecordQuality = "small"
	if err := prefs.Save(install); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := LoadUIPrefs(install).RecordQuality; got != "small" {
		t.Fatalf("reloaded RecordQuality = %q, want small", got)
	}
	data, err := os.ReadFile(UIPrefsPath(install))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"recordQuality": "small"`) {
		t.Fatalf("saved preferences lack recordQuality: %s", data)
	}
}

// TestSettingsRecordQualityRow guards the 品質 row in the recordings section:
// 高 is preselected, choosing 標準 or 精簡 stores and persists it immediately,
// and choosing 高 switches back.
func TestSettingsRecordQualityRow(t *testing.T) {
	install := t.TempDir()
	a := newMirrPaneApp(install, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 4
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	if !view.HasText("品質") {
		t.Fatalf("settings lost the 品質 row: %v", view.Texts())
	}
	const qualityDetail = "僅影響重編碼（AirPlay 中途開始）的 H.264 品質；Android 與串流前直通錄影保留原始位元流"
	if view.HasText("僅影響重編碼品質；直通錄影保留原始位元流") {
		t.Fatalf("quality row should keep its description inside the tooltip: %v", view.Texts())
	}
	foundDetail := false
	for _, info := range view.AccessAll() {
		if info.Description == qualityDetail {
			foundDetail = true
			break
		}
	}
	if !foundDetail {
		t.Fatalf("settings lost the full quality tooltip description: %q", qualityDetail)
	}
	high, ok := view.AccessByRole(ui.RoleRadio, "高")
	if !ok || !high.Checked {
		t.Fatalf("高 is not the preselected quality: ok=%v info=%+v", ok, high)
	}
	for _, label := range []string{"標準", "精簡"} {
		opt, ok := view.AccessByRole(ui.RoleRadio, label)
		if !ok || opt.Checked {
			t.Fatalf("%s should be an unchecked option: ok=%v info=%+v", label, ok, opt)
		}
	}

	for _, tc := range []struct{ label, want string }{
		{"標準", "standard"},
		{"精簡", "small"},
		{"高", "high"},
	} {
		if err := view.Click(tc.label); err != nil {
			t.Fatalf("clicking %s: %v", tc.label, err)
		}
		if a.prefs.RecordQuality != tc.want {
			t.Fatalf("clicking %s set RecordQuality = %q, want %q", tc.label, a.prefs.RecordQuality, tc.want)
		}
		waitFor(t, "the "+tc.want+" quality to persist", func() bool {
			return LoadUIPrefs(install).RecordQuality == tc.want
		})
		view.Frame()
		if chosen, ok := view.AccessByRole(ui.RoleRadio, tc.label); !ok || !chosen.Checked {
			t.Fatalf("%s is not checked after choosing it: ok=%v info=%+v", tc.label, ok, chosen)
		}
	}
}

// TestToggleRecordingPassesQuality guards that the toolbar toggle sends the
// chosen quality (high when unset or invalid) with folder and format.
func TestToggleRecordingPassesQuality(t *testing.T) {
	type call struct{ method, path, body string }
	var mu sync.Mutex
	var calls []call
	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261222-120000.mp4")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.Path, string(body)})
		mu.Unlock()
		if r.URL.Path == "/api/record/start" {
			resp, _ := json.Marshal(map[string]string{"path": recPath})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(resp)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	for _, tc := range []struct{ pref, want string }{
		{"", "high"},
		{"high", "high"},
		{"standard", "standard"},
		{"small", "small"},
		{"invalid", "high"},
	} {
		t.Run("pref="+tc.pref, func(t *testing.T) {
			a := androidToggleTestApp(t, srv)
			drain := queueTestUI(a)
			a.prefs.RecordFormat = "mp4"
			a.prefs.RecordQuality = tc.pref
			dir := filepath.Join(t.TempDir(), "clips")
			a.prefs.RecordDir = dir
			mu.Lock()
			calls = nil
			mu.Unlock()
			a.toggleRecording()
			waitFor(t, "the start recording request", func() bool {
				drain()
				mu.Lock()
				defer mu.Unlock()
				return len(calls) >= 1
			})
			mu.Lock()
			got := calls[0]
			mu.Unlock()
			wantBody, _ := json.Marshal(map[string]string{"dir": dir, "format": "mp4", "quality": tc.want})
			if got.method != http.MethodPost || got.path != "/api/record/start" || got.body != string(wantBody) {
				t.Fatalf("record start call = %+v, want POST /api/record/start %s", got, wantBody)
			}
		})
	}
}

// TestConvertingStateToastBadgeAndToolbar guards the UI while a stopped MP4
// recording converts in the background: a one-time toast, a persistent badge
// reading 轉換為 MP4…, a toolbar button that explains it cannot start yet, and
// the usual saved-file toast once the conversion finishes.
func TestConvertingStateToastBadgeAndToolbar(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	base := recordTestBase()
	dir := filepath.Join(t.TempDir(), "recordings")
	name := "MirrPane-20261222-120000.mp4"
	mp4Path := filepath.Join(dir, name)
	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: mp4Path, ElapsedMs: 5000, Bytes: 2048}))
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("REC 0:05") {
		t.Fatalf("active recording lost its REC clock: %v", view.Texts())
	}

	// Stopping enters the converting state: a toast announces it once.
	a.applySnapshot(recordSnap(base, &RecordingState{Converting: true, Path: mp4Path, ElapsedMs: 5000, Bytes: 2048}))
	if a.pendingToast != "正在轉換為 MP4…" {
		t.Fatalf("entering the converting state toasted %q", a.pendingToast)
	}
	view.Frame()
	if _, ok := view.Find("轉換為 MP4…"); !ok {
		t.Fatalf("converting state painted no 轉換為 MP4… badge: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "正在轉換為 MP4…"); !ok {
		t.Fatalf("converting state toolbar lacks the converting button: %v", view.Texts())
	}
	if !view.HasText("轉換中") {
		t.Fatalf("converting state toolbar lost its 轉換中 label: %v", view.Texts())
	}
	if !view.HasText("2 KiB") || !view.HasText(name) {
		t.Fatalf("converting state badge lost size or filename: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "停止錄影 (Ctrl+R)"); ok {
		t.Fatalf("converting state still offered stop: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); ok {
		t.Fatalf("converting state still offered start: %v", view.Texts())
	}
	if view.HasText("REC 0:05") {
		t.Fatalf("converting state kept the REC clock: %v", view.Texts())
	}

	// Further polls with the same converting state do not toast again.
	a.pendingToast = ""
	a.applySnapshot(recordSnap(base, &RecordingState{Converting: true, Path: mp4Path, ElapsedMs: 5000, Bytes: 2048}))
	if a.pendingToast != "" {
		t.Fatalf("repeated converting polls toasted %q", a.pendingToast)
	}

	// Conversion finished: Seq advances, the saved MP4 is announced and the
	// badge clears.
	a.applySnapshot(recordSnap(base, &RecordingState{Path: mp4Path, ElapsedMs: 5000, Bytes: 4096, Seq: 1}))
	ta := a.pendingToastAction
	if ta == nil {
		t.Fatalf("finished conversion set no action toast (pending=%q)", a.pendingToast)
	}
	if want := "已儲存錄影：" + name + "（0:05 · 4 KiB）"; ta.msg != want {
		t.Fatalf("finished conversion toast = %q, want %q", ta.msg, want)
	}
	if ta.label != "開啟資料夾" || ta.folder != dir {
		t.Fatalf("finished conversion toast action = %+v, want folder %q", ta, dir)
	}
	view.Frame()
	if _, ok := view.Find("轉換為 MP4…"); ok {
		t.Fatalf("badge stayed after the conversion finished: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); !ok {
		t.Fatalf("toolbar did not return to start after the conversion: %v", view.Texts())
	}
}

// TestToggleRecordingRefusesWhileConverting guards the toggle while a
// conversion runs: it explains the wait on the toast and never contacts the
// receiver.
func TestToggleRecordingRefusesWhileConverting(t *testing.T) {
	var contacted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacted.Store(true)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer srv.Close()
	a := androidToggleTestApp(t, srv)
	a.prefs.RecordFormat = "mp4"
	mp4Path := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261222-120000.mp4")
	a.applySnapshot(recordSnap(*a.snap.State, &RecordingState{Converting: true, Path: mp4Path, ElapsedMs: 5000, Bytes: 2048}))
	a.pendingToast = ""
	a.toggleRecording()
	if a.pendingToast != "正在轉換為 MP4，請稍候" {
		t.Fatalf("toggle during conversion toasted %q", a.pendingToast)
	}
	time.Sleep(50 * time.Millisecond)
	if contacted.Load() {
		t.Fatal("toggle during conversion contacted the receiver")
	}
}

func TestMKVPathFor(t *testing.T) {
	for in, want := range map[string]string{
		`C:\rec\MirrPane-20261222-120000.mp4`: `C:\rec\MirrPane-20261222-120000.mkv`,
		`C:\rec\clip.mp4`:                     `C:\rec\clip.mkv`,
		`C:\rec\noext`:                        `C:\rec\noext.mkv`,
		"":                                    "",
	} {
		if got := mkvPathFor(in); got != want {
			t.Errorf("mkvPathFor(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRestartReceiverWaitsForMP4Conversion guards that a receiver restart
// waits for a running MP4 conversion instead of killing the receiver
// mid-conversion, then announces the converted MP4.
func TestRestartReceiverWaitsForMP4Conversion(t *testing.T) {
	dir := newFakeInstallDir(t)
	f := installFakeSidecar(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, "recordings"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "convert")
	if err := os.WriteFile(marker, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newMirrPaneApp(dir, &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	a.sidecar.Start()
	waitFor(t, "the fake receiver API", func() bool {
		drain()
		a.sidecar.mu.Lock()
		defer a.sidecar.mu.Unlock()
		return a.sidecar.baseURL != ""
	})
	if !a.restartReceiver(nil, "已套用設定") {
		t.Fatal("restartReceiver refused to start")
	}
	// The conversion is still marked running: the restart must wait for it.
	time.Sleep(400 * time.Millisecond)
	if !a.restarting {
		t.Fatal("restart finished while the MP4 conversion was still running")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the restart to finish", func() bool {
		drain()
		return !a.restarting
	})
	ta := a.pendingToastAction
	if ta == nil {
		t.Fatalf("restart after a converted recording produced no saved-file toast (pending=%q)", a.pendingToast)
	}
	if want := "已儲存錄影：MirrPane-fake.mp4（0:05 · 2 KiB）"; ta.msg != want {
		t.Fatalf("restart toast = %q, want %q", ta.msg, want)
	}
	if want := filepath.Join(dir, "recordings"); ta.folder != want {
		t.Fatalf("restart toast folder = %q, want %q", ta.folder, want)
	}
	if n := f.launchesCount(); n != 2 {
		t.Fatalf("fake sidecar launched %d times, want 2 (start + restart)", n)
	}
}

// TestRestartReceiverStuckMP4ConversionKeepsMKV guards the restart deadline:
// a conversion that does not finish in time is cut off, the partial MP4 is
// removed, the complete Matroska capture stays and the toast names it.
func TestRestartReceiverStuckMP4ConversionKeepsMKV(t *testing.T) {
	orig := restartConvertWait
	restartConvertWait = 200 * time.Millisecond
	t.Cleanup(func() { restartConvertWait = orig })
	dir := newFakeInstallDir(t)
	f := installFakeSidecar(t, dir)
	recDir := filepath.Join(dir, "recordings")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "convert")
	if err := os.WriteFile(marker, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mp4 := filepath.Join(recDir, "MirrPane-fake.mp4")
	partial := mp4 + ".partial"
	if err := os.WriteFile(partial, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkv := filepath.Join(recDir, "MirrPane-fake.mkv")
	if err := os.WriteFile(mkv, []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newMirrPaneApp(dir, &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	a.sidecar.Start()
	waitFor(t, "the fake receiver API", func() bool {
		drain()
		a.sidecar.mu.Lock()
		defer a.sidecar.mu.Unlock()
		return a.sidecar.baseURL != ""
	})
	if !a.restartReceiver(nil, "已套用設定") {
		t.Fatal("restartReceiver refused to start")
	}
	waitFor(t, "the restart to finish", func() bool {
		drain()
		return !a.restarting
	})
	// Let the fresh receiver report a settled state so cleanup does not wait
	// on the still-present conversion marker.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	ta := a.pendingToastAction
	if ta == nil {
		t.Fatalf("stuck conversion restart produced no toast action (pending=%q)", a.pendingToast)
	}
	if want := "MP4 轉換尚未完成，已保留 MirrPane-fake.mkv"; ta.msg != want {
		t.Fatalf("stuck conversion toast = %q, want %q", ta.msg, want)
	}
	if ta.label != "開啟資料夾" || ta.folder != recDir {
		t.Fatalf("stuck conversion toast action = %+v, want folder %q", ta, recDir)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial MP4 left behind after the restart: %v", err)
	}
	if _, err := os.Stat(mkv); err != nil {
		t.Fatalf("Matroska capture removed by the restart: %v", err)
	}
	if n := f.launchesCount(); n != 2 {
		t.Fatalf("fake sidecar launched %d times, want 2 (start + restart)", n)
	}
}

// TestShutdownRemovesPartialMP4WhenConversionUnfinished guards window close
// during a conversion: shutdown waits a bounded time, then kills the receiver
// and removes the incomplete .partial MP4 while the Matroska capture stays.
func TestShutdownRemovesPartialMP4WhenConversionUnfinished(t *testing.T) {
	orig := shutdownConvertWait
	shutdownConvertWait = 150 * time.Millisecond
	t.Cleanup(func() { shutdownConvertWait = orig })
	dir := t.TempDir()
	mp4 := filepath.Join(dir, "MirrPane-20261222-120000.mp4")
	partial := mp4 + ".partial"
	if err := os.WriteFile(partial, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	stops, states := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/record/stop":
			mu.Lock()
			stops++
			mu.Unlock()
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/api/state":
			mu.Lock()
			states++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			resp, _ := json.Marshal(map[string]any{
				"status":    "idle",
				"recording": map[string]any{"converting": true, "path": mp4, "elapsedMs": 5000, "bytes": 2048},
			})
			_, _ = w.Write(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	a.audioSynced = true
	st := defaultReceiverState()
	st.Status = "live"
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.sidecar.mu.Lock()
	a.sidecar.baseURL = srv.URL
	a.sidecar.mu.Unlock()
	start := time.Now()
	a.shutdown()
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("shutdown returned after %v without waiting for the conversion", elapsed)
	}
	mu.Lock()
	gotStops, gotStates := stops, states
	mu.Unlock()
	if gotStops != 1 || gotStates < 2 {
		t.Fatalf("shutdown sent %d stops and %d state polls, want 1 stop and repeated polls", gotStops, gotStates)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial MP4 left behind: %v", err)
	}
	if _, err := os.Stat(mp4); !os.IsNotExist(err) {
		t.Fatalf("shutdown created an MP4: %v", err)
	}
}
