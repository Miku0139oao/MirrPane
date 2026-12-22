package main

import (
	"encoding/json"
	"image"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestAudioDeviceHelpers(t *testing.T) {
	if got := audioDeviceLabel("", ""); got != "系統預設" {
		t.Fatalf("default label without a known default = %q", got)
	}
	if got := audioDeviceLabel("", "喇叭 (Realtek)"); got != "系統預設（喇叭 (Realtek)）" {
		t.Fatalf("default label = %q", got)
	}
	if got := audioDeviceLabel("耳機", "喇叭"); got != "耳機" {
		t.Fatalf("device label = %q", got)
	}
	opts := audioDeviceOptions([]string{"喇叭", "耳機"}, "", "喇叭")
	if len(opts) != 3 || opts[0] != "系統預設（喇叭）" || opts[1] != "喇叭" || opts[2] != "耳機" {
		t.Fatalf("options for default selection = %v", opts)
	}
	// A saved device that is no longer present stays selectable so the
	// selector keeps showing it instead of snapping to the default.
	opts = audioDeviceOptions([]string{"喇叭"}, "藍牙耳機", "喇叭")
	if len(opts) != 3 || opts[2] != "藍牙耳機" {
		t.Fatalf("options for an absent saved device = %v", opts)
	}
	if got := audioDeviceName("系統預設（喇叭）", "喇叭"); got != "" {
		t.Fatalf("default option mapped to %q, want empty", got)
	}
	if got := audioDeviceName("耳機", "喇叭"); got != "耳機" {
		t.Fatalf("device option mapped to %q", got)
	}
}

// The audio tab fetches the receiver's playback devices, shows the current
// selection, and switching a device posts it to the receiver and follows the
// receiver's answer.
func TestAudioDeviceSelectorLoadsAndSwitches(t *testing.T) {
	var mu sync.Mutex
	devices := []string{"喇叭 (Realtek)", "耳機"}
	selected := ""
	var posted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/audio/devices":
			_ = json.NewEncoder(w).Encode(AudioDeviceList{Selected: selected, Devices: devices, Default: devices[0]})
		case r.Method == http.MethodPost && r.URL.Path == "/api/audio/device":
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			posted = append(posted, body.Name)
			selected = body.Name
			_ = json.NewEncoder(w).Encode(AudioDeviceList{Selected: selected, Devices: devices, Default: devices[0]})
		default:
			// Other control endpoints (volume sync, poll triggers) succeed
			// quietly.
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	a.sidecar.mu.Lock()
	a.sidecar.baseURL = srv.URL
	a.sidecar.mu.Unlock()
	st := guardWaitingState()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	a.openSettings()
	a.settingsTab = 3
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	// The tab build starts the fetch; wait until the result reached the UI.
	waitFor(t, "the audio device list to load", func() bool {
		drain()
		return a.audioDevicesLoaded
	})
	view.Frame()
	if !view.HasText("播放裝置") {
		t.Fatalf("audio tab lost the output device row: %v", view.Texts())
	}
	if !view.HasText("系統預設（喇叭 (Realtek)）") {
		t.Fatalf("selector does not show the default device: %v", view.Texts())
	}

	a.selectAudioDevice("耳機")
	waitFor(t, "the device switch to finish", func() bool {
		drain()
		return a.audioDeviceChoice == "耳機" && !a.audioDeviceBusy
	})
	view.Frame()
	if len(posted) != 1 || posted[0] != "耳機" {
		t.Fatalf("receiver received device switches %v, want [耳機]", posted)
	}
	if !view.HasText("耳機") {
		t.Fatalf("selector does not show the switched device: %v", view.Texts())
	}

	a.selectAudioDevice("")
	waitFor(t, "the switch back to the default", func() bool {
		drain()
		return a.audioDeviceChoice == "" && !a.audioDeviceBusy
	})
	view.Frame()
	if len(posted) != 2 || posted[1] != "" {
		t.Fatalf("receiver received device switches %v, want the default as \"\"", posted)
	}
	if !view.HasText("系統預設（喇叭 (Realtek)）") {
		t.Fatalf("selector did not return to the default: %v", view.Texts())
	}
}

// When adb is missing the Android dialog offers the one-click download and
// shows its progress while it runs.
func TestAndroidModalOffersADBInstall(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	st := guardWaitingState()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	a.showAndroid = true
	a.androidErr = "adb: executable not found; set MIRRPANE_ADB or install Android platform-tools"
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "一鍵下載並安裝 adb"); !ok {
		t.Fatalf("missing the one-click adb download button: %v", view.Texts())
	}
	if !view.HasText("複製安裝指令") {
		t.Fatalf("manual winget instructions disappeared: %v", view.Texts())
	}
	a.adbInstallBusy = true
	a.adbInstallPct = 42
	view.Frame()
	if !view.HasText("正在下載並安裝 adb… 42%") {
		t.Fatalf("download progress is not shown: %v", view.Texts())
	}
	if view.HasText("複製安裝指令") && !strings.Contains(strings.Join(view.Texts(), "|"), "正在下載") {
		t.Fatal("progress row missing")
	}
}

// Demo sessions never download adb, touch the registry or own a tray icon.
func TestSystemActionsAreInertInDemo(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.installADB()
	if a.adbInstallBusy {
		t.Fatal("demo mode started an adb download")
	}
	a.prefs.CloseToTray = true
	a.syncTray()
	if a.tray != nil {
		t.Fatal("demo mode created a tray icon")
	}
	if !a.setLaunchAtStartup(true) {
		t.Fatal("demo mode reported an autostart failure")
	}
}

// The picture-only window renders the live surface without the main window's
// chrome, and closing it before it exists is harmless.
func TestCleanWindowViewRenders(t *testing.T) {
	src := &stillPicture{img: image.NewRGBA(image.Rect(0, 0, 320, 180))}
	a := newMirrPaneApp(t.TempDir(), src, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Status: "live", Width: 320, Height: 180}})
	if a.cleanWindowOpen() {
		t.Fatal("clean window reported open before it was created")
	}
	a.closeCleanWindow()
	view := ui.NewTester(a.cleanView, 640, 360)
	view.Frame()
	if a.bitmap == nil || a.videoPicture == nil {
		t.Fatal("clean window draw did not adopt the frame")
	}
	// Esc in the clean window closes it (no-op without a window) and keeps
	// rendering safely.
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.closed.Load() {
		t.Fatal("Esc in the clean window ended the app")
	}
}

// The 系統 tab carries the tray, startup and rotation switches plus the
// picture-only window action.
func TestSettingsSystemTab(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.openSettings()
	a.settingsTab = 5
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	for _, name := range []string{"關閉視窗時縮到系統匣", "開機時自動啟動", "旋轉時自動調整視窗比例"} {
		if _, ok := view.AccessByRole(ui.RoleSwitch, name); !ok {
			t.Fatalf("系統 tab is missing the switch %q: %v", name, view.Texts())
		}
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "開啟純畫面視窗"); !ok {
		t.Fatalf("系統 tab is missing the clean window button: %v", view.Texts())
	}
	// The setting row's text is not a hit target; click the switch itself.
	sw, ok := view.AccessByRole(ui.RoleSwitch, "旋轉時自動調整視窗比例")
	if !ok {
		t.Fatalf("rotation switch missing: %v", view.Texts())
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if a.prefs.AutoResizeOnRotate {
		t.Fatal("clicking the switch did not turn rotation auto-resize off")
	}
	waitFor(t, "the rotation preference to persist", func() bool {
		return !LoadUIPrefs(a.installDir).AutoResizeOnRotate
	})
}
