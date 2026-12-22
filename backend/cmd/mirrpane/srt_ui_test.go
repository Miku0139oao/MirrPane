package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
)

// The SRT card in the Recording & OBS tab shows the receiver's SRT state and
// its switch posts the new choice to the receiver.
func TestSRTSettingsTogglesThroughSidecar(t *testing.T) {
	var mu sync.Mutex
	var posted []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == "/api/srt" {
			var body struct {
				Enabled bool `json:"enabled"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			posted = append(posted, body.Enabled)
			if body.Enabled {
				_ = json.NewEncoder(w).Encode(SRTState{Enabled: true, Port: 47822, URL: "srt://192.168.1.20:47822"})
			} else {
				_ = json.NewEncoder(w).Encode(SRTState{})
			}
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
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
	a.settingsTab = 4
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("SRT 輸出") || !view.HasText("SRT 輸出未啟用") {
		t.Fatalf("recording tab lost the SRT card: %v", view.Texts())
	}
	if !view.HasText("UDP 47822・未加密，請僅在可信任區網開啟") {
		t.Fatalf("SRT row lost concise description: %v", view.Texts())
	}
	const srtDetail = "以 MPEG-TS 透過 SRT 監聽（UDP 47822），OBS、VLC 等播放器可用 srt:// 網址連線。監聽所有網路介面且未加密，請只在可信任的區域網路開啟。"
	foundSRTTip := false
	for _, info := range view.AccessAll() {
		if info.Description == srtDetail {
			foundSRTTip = true
			break
		}
	}
	if !foundSRTTip {
		t.Fatalf("SRT row lost full warning tooltip: %q", srtDetail)
	}
	// The card sits below the recording and OBS cards; scroll it into view.
	view.Scroll(900, 400, 0, 1000)
	view.Frame()
	sw, ok := view.AccessByRole(ui.RoleSwitch, "啟用 SRT 輸出（實驗性）")
	if !ok {
		t.Fatalf("SRT switch missing: %v", view.Texts())
	}
	if sw.Bounds.Y < 0 || sw.Bounds.Y+sw.Bounds.H > 800 {
		t.Fatalf("SRT switch is outside the window after scrolling: %+v", sw.Bounds)
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	waitFor(t, "the SRT enable request", func() bool {
		drain()
		mu.Lock()
		defer mu.Unlock()
		return len(posted) == 1
	})
	if posted[0] != true {
		t.Fatalf("enabling posted %v, want true", posted)
	}

	// The polled receiver state then shows the URL and the waiting status.
	on := guardWaitingState()
	on.SRTPort = 47822
	on.SRTURL = "srt://192.168.1.20:47822"
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &on})
	view.Frame()
	if !view.HasText("等待 SRT 連線") {
		t.Fatalf("enabled SRT card does not show the waiting state: %v", view.Texts())
	}
	if !view.HasText("srt://192.168.1.20:47822") {
		t.Fatalf("enabled SRT card does not show the URL: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "複製網址"); !ok {
		t.Fatalf("SRT card is missing the copy button: %v", view.Texts())
	}

	sw, ok = view.AccessByRole(ui.RoleSwitch, "啟用 SRT 輸出（實驗性）")
	if !ok {
		t.Fatalf("SRT switch missing when enabled: %v", view.Texts())
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	waitFor(t, "the SRT disable request", func() bool {
		drain()
		mu.Lock()
		defer mu.Unlock()
		return len(posted) == 2
	})
	if posted[1] != false {
		t.Fatalf("disabling posted %v, want false", posted)
	}
}

// Demo mode never reaches a receiver, so toggling SRT answers on the toast.
func TestSRTToggleIsInertInDemo(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.openSettings()
	a.settingsTab = 4
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	view.Scroll(900, 400, 0, 1000)
	view.Frame()
	sw, ok := view.AccessByRole(ui.RoleSwitch, "啟用 SRT 輸出（實驗性）")
	if !ok {
		t.Fatalf("SRT switch missing in demo: %v", view.Texts())
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if !view.HasText("預覽模式無法啟用 SRT 輸出") {
		t.Fatalf("demo SRT toggle did not answer on the toast: %v", view.Texts())
	}
}
