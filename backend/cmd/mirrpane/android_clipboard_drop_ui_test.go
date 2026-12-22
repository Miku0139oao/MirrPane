package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
)

// TestSettingsClipboardSyncSwitchPersists guards the clipboard sync pref: a
// live switch in the Android settings card, persisted immediately and kept by
// resetPicturePrefs.
func TestSettingsClipboardSyncSwitchPersists(t *testing.T) {
	if !DefaultUIPrefs().AndroidClipboardSync {
		t.Fatal("AndroidClipboardSync must default to true")
	}
	if !UIPrefsFromMap(map[string]any{"appearance": "dark"}).AndroidClipboardSync {
		t.Fatal("a prefs file without androidClipboardSync must keep it on")
	}
	if UIPrefsFromMap(map[string]any{"androidClipboardSync": false}).AndroidClipboardSync {
		t.Fatal("saved androidClipboardSync=false was not loaded")
	}

	dir := t.TempDir()
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 0
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	sw, ok := view.AccessByRole(ui.RoleSwitch, "同步剪貼簿（電腦 ↔ 手機）")
	if !ok || sw.Bounds.H < 28 {
		t.Fatalf("clipboard sync switch missing or clipped: ok=%v bounds=%+v texts=%v", ok, sw.Bounds, view.Texts())
	}
	if sw.Bounds.Y < 0 || sw.Bounds.Y+sw.Bounds.H > 800 {
		t.Fatalf("clipboard sync switch is outside the window: %+v", sw.Bounds)
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if a.prefs.AndroidClipboardSync {
		t.Fatal("clicking the switch did not turn clipboard sync off")
	}
	waitFor(t, "the clipboard sync change to persist", func() bool {
		return !LoadUIPrefs(dir).AndroidClipboardSync
	})
	if a.settingsDirty() {
		t.Fatal("a live preference marked the receiver draft dirty")
	}

	// resetPicturePrefs owns only picture preferences; the Android prefs stay.
	a.resetPicturePrefs()
	if a.prefs.AndroidClipboardSync {
		t.Fatal("resetPicturePrefs silently re-enabled clipboard sync")
	}

	view.Frame()
	sw, ok = view.AccessByRole(ui.RoleSwitch, "同步剪貼簿（電腦 ↔ 手機）")
	if !ok {
		t.Fatalf("clipboard sync switch missing after reset: %v", view.Texts())
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if !a.prefs.AndroidClipboardSync {
		t.Fatal("clicking the switch again did not restore clipboard sync")
	}
	waitFor(t, "the restored clipboard sync preference to persist", func() bool {
		return LoadUIPrefs(dir).AndroidClipboardSync
	})
}

// The connect request must carry the user's clipboard sync choice, like the
// keep-awake flag.
func TestConnectAndroidCarriesClipboardSyncPref(t *testing.T) {
	var mu sync.Mutex
	var conn map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/android/connect" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			conn = body
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.sidecar.mu.Lock()
	a.sidecar.baseURL = srv.URL
	a.sidecar.mu.Unlock()
	next := a.prefs
	next.AndroidClipboardSync = false
	next.AndroidKeepAwake = true
	a.prefs = next

	a.connectAndroid("R58M12345")
	waitFor(t, "the connect request", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return conn != nil
	})
	mu.Lock()
	defer mu.Unlock()
	if conn["clipboardSync"] != false || conn["keepActive"] != true || conn["serial"] != "R58M12345" {
		t.Fatalf("connect body = %v, want serial, keepActive:true, clipboardSync:false", conn)
	}
}

// dropTestServer answers the Android push API and records the dropped paths.
func dropTestServer(t *testing.T, reply string) (*httptest.Server, func() [][]string) {
	t.Helper()
	var mu sync.Mutex
	var pushes [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/android/push" && r.Method == http.MethodPost {
			var body struct {
				Paths []string `json:"paths"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			pushes = append(pushes, body.Paths)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(reply))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		out := make([][]string, len(pushes))
		copy(out, pushes)
		return out
	}
}

// Dropping files on the live Android picture sends them to the receiver's push
// API and reports the outcome on the toast; dragging over shows the hint.
func TestAndroidDropFilesPushesThroughSidecar(t *testing.T) {
	srv, pushes := dropTestServer(t, `{"ok":true,"pushed":["a.txt","b.txt"],"failed":[]}`)
	a := androidRecordingApp(t, srv, false, false)
	drain := queueTestUI(a)
	view := ui.NewTester(a.view, 900, 540)
	view.Frame()

	// Dragging files over the picture is taken and shows the drop hint.
	if !view.DragFiles(450, 270) {
		t.Fatal("the live Android screen did not take dragged files")
	}
	view.Frame()
	if !view.HasText("放開即可傳送到手機") {
		t.Fatalf("dragging files over the Android picture did not show the hint: %v", view.Texts())
	}
	view.DragFilesOut()
	view.Frame()
	if view.HasText("放開即可傳送到手機") {
		t.Fatal("the drop hint stayed after the drag left the window")
	}

	if !view.DropFiles(450, 270, `C:\tmp\a.txt`, `C:\tmp\b.txt`) {
		t.Fatal("the live Android screen did not take the dropped files")
	}
	waitFor(t, "the push request", func() bool {
		drain()
		return len(pushes()) == 1
	})
	got := pushes()[0]
	if len(got) != 2 || got[0] != `C:\tmp\a.txt` || got[1] != `C:\tmp\b.txt` {
		t.Fatalf("pushed paths = %v, want the dropped files in order", got)
	}
	waitFor(t, "the push toast", func() bool {
		drain()
		return a.pendingToast != ""
	})
	if a.pendingToast != "已傳送到手機的 Download 資料夾：a.txt、b.txt" {
		t.Fatalf("push toast = %q", a.pendingToast)
	}
}

// Partial failures and empty results read differently on the toast.
func TestAndroidPushToastMessages(t *testing.T) {
	cases := []struct {
		res  AndroidPushResult
		want string
	}{
		{AndroidPushResult{}, "沒有可傳送的檔案"},
		{AndroidPushResult{Pushed: []string{"a.txt"}}, "已傳送到手機的 Download 資料夾：a.txt"},
		{AndroidPushResult{Pushed: []string{"a", "b", "c", "d"}}, "已傳送到手機的 Download 資料夾：a、b、c 等 4 個檔案"},
		{AndroidPushResult{Failed: []AndroidPushFailure{{Path: `C:\x\dir`, Error: "不支援資料夾，請拖曳檔案"}}},
			"傳送檔案失敗：dir（不支援資料夾，請拖曳檔案）"},
		{AndroidPushResult{Pushed: []string{"a.txt"}, Failed: []AndroidPushFailure{{Path: `C:\x\bad.bin`, Error: "adb push failed"}}},
			"已傳送 1 個檔案到手機；1 個失敗（bad.bin：adb push failed）"},
	}
	for _, tc := range cases {
		if got := androidPushToast(tc.res); got != tc.want {
			t.Errorf("androidPushToast(%+v) = %q, want %q", tc.res, got, tc.want)
		}
	}
}

// The AirPlay live screen takes no file drops, and demo mode answers on the
// toast instead of calling a receiver.
func TestDropFilesOnlyOnAndroidScreen(t *testing.T) {
	srv, pushes := dropTestServer(t, `{"ok":true,"pushed":["a.txt"],"failed":[]}`)

	// AirPlay live (non-demo): dropping files is not taken and nothing is sent.
	airplay := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(airplay.shutdown)
	airplay.audioSynced = true
	st := guardLiveState()
	airplay.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	airplay.prefs.BarHideSeconds = 0
	airplay.sidecar.mu.Lock()
	airplay.sidecar.baseURL = srv.URL
	airplay.sidecar.mu.Unlock()
	view := ui.NewTester(airplay.view, 900, 540)
	view.Frame()
	if view.DropFiles(450, 270, `C:\tmp\a.txt`) {
		t.Fatal("the AirPlay live screen took dropped files")
	}
	view.Frame()
	if len(pushes()) != 0 {
		t.Fatalf("dropping on AirPlay sent a push: %v", pushes())
	}

	// Demo Android: taken, but only a toast answers.
	_, demoView := androidLiveTestApp(t)
	if !demoView.DropFiles(450, 300, `C:\tmp\a.txt`) {
		t.Fatal("the demo Android screen did not take dropped files")
	}
	demoView.Frame()
	if !demoView.HasText("預覽模式無法傳送檔案到手機") {
		t.Fatalf("demo drop did not show the toast: %v", demoView.Texts())
	}
}
