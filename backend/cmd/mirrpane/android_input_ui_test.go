package main

import (
	"bytes"
	"encoding/json"
	"image"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/egoist/mygo/ui"
)

// androidLiveTestApp shows a live Android session in a tester window, the way
// the sidecar reports one.
func androidLiveTestApp(t *testing.T) (*mirrpaneApp, *ui.Tester) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1080, 2400))
	a := newMirrPaneApp(t.TempDir(), &stillPicture{img}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{
		Status: "live", Source: "android",
		Android: &AndroidState{Phase: "live", Serial: "emulator-5554", Audio: true},
	}})
	view := ui.NewTester(a.view, 900, 540)
	view.Frame()
	if !a.androidLive() {
		t.Fatal("the fixture does not present a live Android session")
	}
	return a, view
}

// The picture's handler must not take presses meant for the toolbar mygo draws
// over it: with the handler on the screen box, every down went to the phone
// and no toolbar control fired while Android mirrored.
func TestAndroidToolbarClicksWorkWhileMirroring(t *testing.T) {
	a, view := androidLiveTestApp(t)
	if err := view.Click("設定 (Ctrl+K)"); err != nil {
		t.Fatal(err)
	}
	if !a.showSettings {
		t.Fatal("clicking the settings button during Android mirroring did not open settings")
	}
}

// A press on the picture reaches the phone as a touch down, and the release
// lifts it; the press must be taken for mygo to deliver the release at all.
func TestAndroidPicturePressTakesAndReleases(t *testing.T) {
	a, view := androidLiveTestApp(t)
	view.Press(450, 300)
	if !a.androidPointer {
		t.Fatal("pressing the picture did not take the press, so the release would be lost")
	}
	view.Move(470, 320)
	view.Release(470, 320)
	if a.androidPointer {
		t.Fatal("releasing the picture left the phone's finger down")
	}
}

// A release must lift the phone's finger even when a panel opened while the
// button was held: mygo delivers the up only to the handler that took the
// down, and the panel guard must not drop it.
func TestAndroidReleaseAfterPanelOpensLiftsFinger(t *testing.T) {
	a, view := androidLiveTestApp(t)
	view.Press(450, 300)
	if !a.androidPointer {
		t.Fatal("pressing the picture did not take the press")
	}
	a.showSettings = true
	view.Frame()
	view.Release(450, 300)
	if a.androidPointer {
		t.Fatal("a release after the settings panel opened left the phone's finger down")
	}
}

// A release of another button mid-press must leave the press, and the phone's
// finger, held.
func TestAndroidRightReleaseKeepsThePress(t *testing.T) {
	a, view := androidLiveTestApp(t)
	view.PressButton(0, 450, 300)
	if !a.androidPointer {
		t.Fatal("pressing the picture did not take the press")
	}
	view.PressButton(1, 450, 300)
	view.ReleaseButton(1, 450, 300)
	if !a.androidPointer {
		t.Fatal("a right button release lifted the phone's finger mid-touch")
	}
	view.ReleaseButton(0, 450, 300)
	if a.androidPointer {
		t.Fatal("releasing the left button left the phone's finger down")
	}
}

// A wheel event over the Android picture is forwarded to the phone as a
// scroll input. (The handler deliberately does not report the scroll as
// handled, like a drag move, so mygo does not rebuild the whole view for it.)
func TestAndroidScrollReachesReceiver(t *testing.T) {
	var mu sync.Mutex
	var got []AndroidInput
	handler := func(method string, params json.RawMessage) (any, error) {
		if method != "android.input" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		events, err := decodeTestAndroidInputs(bytes.NewReader(params))
		if err != nil {
			return nil, airplayrpc.BadRequest("bad request")
		}
		mu.Lock()
		got = append(got, events...)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	}

	a := androidRecordingApp(t, handler, false, false)
	view := ui.NewTester(a.view, 900, 540)
	view.Frame()
	view.Scroll(450, 300, 0, -120)
	waitFor(t, "the scroll to reach the receiver", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, in := range got {
			if in.Kind == "scroll" {
				return true
			}
		}
		return false
	})
}

// A resting Android screen shows 靜止 rather than its change-driven one or
// two fps, which reads as a stalled mirror; real motion still shows the rate.
func TestAndroidStillScreenShowsStill(t *testing.T) {
	a, view := androidLiveTestApp(t)
	view.Frame()
	if !view.HasText("靜止") {
		t.Fatalf("a resting Android picture was not named still: %v", view.Texts())
	}
	st := *a.snap.State
	st.FPS = 42
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view.Frame()
	if !view.HasText("42 fps") {
		t.Fatalf("a moving Android picture hid its frame rate: %v", view.Texts())
	}
}

// A blanked Android panel still names the live session and offers to light
// the screen again: from the toolbar when the capsule is wide, and from the
// More menu when the 900-DIP fixture folds the navigation controls.
func TestAndroidDisplayOffStillLiveAndReversible(t *testing.T) {
	a, view := androidLiveTestApp(t)
	// The toast waits below advance the frame clock past the auto-hide delay;
	// keep the toolbar up so its More fold and wake button stay clickable.
	a.prefs.BarHideSeconds = 0
	st := *a.snap.State
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Audio: true, DisplayOff: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view.Frame()
	if !a.androidLive() || !a.androidDisplayOff() {
		t.Fatal("a display-off session was not still live")
	}
	if !view.HasText("熄屏") {
		t.Fatalf("the toolbar did not name the blanked panel: %v", view.Texts())
	}

	// Ctrl+O drives the same toggle; the demo guard answers on the toast.
	view.Key(ui.Ctrl, ui.KeyO)
	view.Frame()
	if !view.HasText("預覽模式無法使用熄屏操控") {
		t.Fatalf("Ctrl+O did not reach the screen-off toggle: %v", view.Texts())
	}
	// Let the toast expire so each later check proves a fresh action.
	view.Advance(5 * time.Second)
	view.Frame()
	if view.HasText("預覽模式無法使用熄屏操控") {
		t.Fatalf("the toggle toast did not expire: %v", view.Texts())
	}

	// A narrower window folds the navigation controls into More; the wake
	// action must be wired there, not merely painted.
	view.SetSize(800, 540)
	view.Frame()
	if err := view.Click("更多"); err != nil {
		t.Fatalf("the narrow toolbar lost its More button: %v", err)
	}
	view.Frame()
	if err := view.Click("點亮手機螢幕"); err != nil {
		t.Fatalf("the wake control was not in the More menu: %v", err)
	}
	if !view.HasText("預覽模式無法使用熄屏操控") {
		t.Fatalf("the More row is not wired to the toggle: %v", view.Texts())
	}
	view.Advance(5 * time.Second)
	view.Frame()
	if view.HasText("預覽模式無法使用熄屏操控") {
		t.Fatalf("the toggle toast did not expire: %v", view.Texts())
	}

	// A wide window keeps the dedicated toolbar button; it must be wired too.
	view.SetSize(1280, 800)
	view.Frame()
	if err := view.Click("點亮手機螢幕 (Ctrl+O)"); err != nil {
		t.Fatalf("the wide toolbar lost its wake button: %v", err)
	}
	if !view.HasText("預覽模式無法使用熄屏操控") {
		t.Fatalf("the toolbar button is not wired to the toggle: %v", view.Texts())
	}
}

// The Android capsule's fold is content-driven: the wide layout (five
// navigation buttons, recording and the meta line) is used only while the
// capped device name and the full meta line fit inside the viewW-28 capsule
// cap; below that the navigation and recording fold into More, and below the
// narrow layout's requirement the compact layout drops the meta line and the
// window controls. Audio=false (Android 10 and older) adds "· 無音訊" and a
// blanked panel adds "· 熄屏", the widest meta line; neither tag may ever be
// squeezed out.
func TestAndroidBarFoldsNavFromContent(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.barVisible = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9 Pro XL"
	st.Width, st.Height = 1080, 2400
	st.FPS = 60
	// Keep the bar up through the width sweep even on a slow (race) run.
	a.prefs.BarHideSeconds = 0
	st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9 Pro XL",
		Width: 1080, Height: 2400, Audio: false, DisplayOff: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})

	meta := "1080x2400 · 60 fps · Android · 無音訊 · 熄屏"
	measure := func(text, font string, size float32, weight int) float32 {
		var w float32
		mv := ui.NewTester(func(c *ui.Context) {
			w, _ = c.MeasureText(0, ui.Span{Text: text, Font: font, Size: size, Weight: weight})
			ui.Text(c, "x")
		}, 400, 300)
		mv.Frame()
		return w
	}
	senderNat := measure(st.Sender, fontText, 13.5, 600)
	metaNat := measure(meta, fontMono, 12.5, 0)
	sepW := measure("·", fontText, 12.5, 0) + 6 // + the separator's MarginStart
	// needed is the capsule width without its 28 DIP of window margins.
	needed := func(rest, senderCap float32) float32 {
		return rest + min(senderNat, senderCap) + sepW + 6 + min(metaNat, 340)
	}
	wideMin := int(needed(barRestWideAndroid, 160)) + 29
	narrowMin := int(needed(barRestNarrowAndroid, 120)) + 29
	if narrowMin <= 720 || wideMin <= narrowMin || wideMin >= 1280 {
		t.Fatalf("unexpected content thresholds: narrow from %d, wide from %d", narrowMin, wideMin)
	}

	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	natural, ok := view.Find(meta)
	if !ok {
		t.Fatalf("the wide meta line lost its tags: %v", view.Texts())
	}
	checkNatural := func(w int) {
		t.Helper()
		rect, ok := view.Find(meta)
		if !ok {
			t.Fatalf("%d DIP: the meta line is missing: %v", w, view.Texts())
		}
		if rect.W < min(metaNat, 340)-1 || rect.W < natural.W-1 {
			t.Fatalf("%d DIP: the meta line squeezed to %.1f DIP from %.1f natural", w, rect.W, metaNat)
		}
		sender, ok := view.Find(st.Sender)
		if !ok || sender.W < min(senderNat, 120)-1 {
			t.Fatalf("%d DIP: the sender squeezed to %.1f DIP from %.1f natural", w, sender.W, senderNat)
		}
	}

	// Wide: the dedicated navigation and screen-off buttons fit beside the
	// natural meta line.
	for _, w := range []int{wideMin, wideMin + 8, 1280} {
		view.SetSize(w, 800)
		view.Frame()
		if _, ok := view.AccessByRole(ui.RoleButton, "點亮手機螢幕 (Ctrl+O)"); !ok {
			t.Fatalf("%d DIP: the wide capsule lost the screen-off button: %v", w, view.Texts())
		}
		if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); !ok {
			t.Fatalf("%d DIP: the wide capsule lost the record button: %v", w, view.Texts())
		}
		checkNatural(w)
	}
	// Narrow: the navigation folds into More, the meta line keeps its width.
	for _, w := range []int{narrowMin, narrowMin + 20, wideMin - 1} {
		view.SetSize(w, 800)
		view.Frame()
		if _, ok := view.AccessByRole(ui.RoleButton, "點亮手機螢幕 (Ctrl+O)"); ok {
			t.Fatalf("%d DIP: the capsule kept the screen-off button below the wide requirement %d", w, wideMin)
		}
		if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); ok {
			t.Fatalf("%d DIP: the narrow capsule kept a dedicated record button below the wide requirement %d", w, wideMin)
		}
		if _, ok := view.AccessByRole(ui.RoleMenuButton, "更多"); !ok {
			t.Fatalf("%d DIP: the narrow Android capsule lost its More button: %v", w, view.Texts())
		}
		checkNatural(w)
	}
	// Compact: below the narrow requirement the meta line and window controls
	// fold into More, so neither the device name nor the tags can truncate.
	for _, w := range []int{720, 800, narrowMin - 1} {
		view.SetSize(w, 800)
		view.Frame()
		if _, ok := view.AccessByRole(ui.RoleButton, "點亮手機螢幕 (Ctrl+O)"); ok {
			t.Fatalf("%d DIP: the compact capsule kept the screen-off button", w)
		}
		if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); ok {
			t.Fatalf("%d DIP: the compact capsule kept a dedicated record button", w)
		}
		if _, ok := view.AccessByRole(ui.RoleMenuButton, "更多"); !ok {
			t.Fatalf("%d DIP: the compact Android capsule lost its More button: %v", w, view.Texts())
		}
		if view.HasText(meta) {
			t.Fatalf("%d DIP: the compact capsule kept the meta line: %v", w, view.Texts())
		}
	}
}

// At the smallest window the app allows (656x459), every row of the compact
// Android More menu — eleven rows once a recording is active — is inside the
// view, and the last one is clickable.
func TestCompactAndroidMoreMenuFitsMinimumWindow(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1080, 2400
	st.FPS = 60
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: true}
	st.Recording = &RecordingState{Active: true, Path: filepath.Join(t.TempDir(), "recordings", "r.mkv"), ElapsedMs: 5000}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view := ui.NewTester(a.view, 656, 459)
	view.Frame()
	if err := view.Click("更多"); err != nil {
		t.Fatalf("the compact Android bar lost its More button: %v", err)
	}
	view.Frame()
	rows := []string{"返回鍵", "主畫面", "最近應用", "旋轉裝置", "熄屏操控", "停止錄影", "截圖", "視窗置頂", "日誌", "快捷鍵一覽"}
	for _, row := range rows {
		r, ok := view.Find(row)
		if !ok {
			t.Fatalf("the compact Android More menu lost %q: %v", row, view.Texts())
		}
		if r.Y < 0 || r.Y+r.H > 459 {
			t.Fatalf("the %q row at %.0f..%.0f is outside the 459 DIP window", row, r.Y, r.Y+r.H)
		}
	}
	if err := view.Click("快捷鍵一覽"); err != nil {
		t.Fatalf("the last More row is not clickable: %v", err)
	}
	view.Frame()
	if !a.showShortcuts {
		t.Fatal("clicking the last More row did not open the shortcuts reference")
	}
}

// A stream that ends by itself must reach the user as an error, not a silent
// return to the waiting screen: the receiver keeps phase=error (and the error
// text) after the snapshot, and the UI toasts it once when live → error.
func TestAndroidMidStreamFailureSurfacesError(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1080, 2400
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})

	const reason = "Android 串流結束：EOF"
	ended := st
	ended.Status = "idle"
	ended.Source = "android"
	ended.Reason = reason
	ended.Android = &AndroidState{Phase: "error", Serial: "emulator-5554", Device: "Pixel 9", Error: reason}
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &ended})
	if !strings.Contains(a.pendingToast, reason) {
		t.Fatalf("mid-stream Android failure was not surfaced: toast = %q", a.pendingToast)
	}

	// The error phase persists across polls; it must not re-toast each poll.
	a.pendingToast = ""
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &ended})
	if a.pendingToast != "" {
		t.Fatalf("a repeated error poll re-toasted: %q", a.pendingToast)
	}
}

// androidToggleTestApp returns a non-demo app showing a live Android session
// whose sidecar talks to the fake receiver on handler. There is no receiver
// process here; skip the audio-sync preference hand-off so the background
// pref writer never talks to the fake receiver.
func androidToggleTestApp(t *testing.T, handler func(method string, params json.RawMessage) (any, error)) *mirrpaneApp {
	t.Helper()
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1080, 2400
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	useFakeReceiver(a.sidecar, newFakeReceiver(t, handler))
	return a
}

// displayPowerReceiver answers the android.display method, decodes each
// request's on flag into requests and lets respond decide the answer (a nil
// error answers {"ok":true}), so tests can stall or fail individual requests.
func displayPowerReceiver(t *testing.T, requests chan<- bool, respond func(n int) error) func(method string, params json.RawMessage) (any, error) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	return func(method string, params json.RawMessage) (any, error) {
		if method != "android.display" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		var body struct {
			On *bool `json:"on"`
		}
		if err := json.Unmarshal(params, &body); err != nil || body.On == nil {
			return nil, airplayrpc.BadRequest("bad request")
		}
		requests <- *body.On
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if err := respond(n); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	}
}

// Two rapid 熄屏 presses must alternate instead of both targeting the stale
// polled snapshot, and the requests must reach the receiver in press order.
func TestAndroidDisplayToggleRapidPressesAlternate(t *testing.T) {
	requests := make(chan bool, 4)
	firstArrived := make(chan struct{})
	releaseFirst := make(chan struct{})
	handler := displayPowerReceiver(t, requests, func(n int) error {
		if n == 1 {
			close(firstArrived)
			<-releaseFirst
		}
		return nil
	})
	a := androidToggleTestApp(t, handler)

	// Panel on (displayOff false): the first press asks to blank it.
	a.toggleAndroidDisplay()
	<-firstArrived
	// A second press before the request completes or the poll arrives must
	// flip back to lighting the panel instead of sending "off" twice.
	a.toggleAndroidDisplay()
	close(releaseFirst)

	got := make([]bool, 0, 2)
	for i := 0; i < 2; i++ {
		select {
		case on := <-requests:
			got = append(got, on)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d display request(s) arrived, want 2", len(got))
		}
	}
	if got[0] || !got[1] {
		t.Fatalf("rapid presses requested on=%v, want [false true]", got)
	}
	waitFor(t, "the toggle worker to settle on the last press", func() bool {
		return a.androidDisplaySettled.Load() >= 1
	})
	if a.pendingToast != "手機螢幕已點亮" {
		t.Fatalf("final toggle toast = %q, want the lit-screen confirmation", a.pendingToast)
	}
	if a.androidDisplayBusy || a.androidDisplayHaveWant {
		t.Fatalf("settled toggle left pending state: busy=%v haveWant=%v", a.androidDisplayBusy, a.androidDisplayHaveWant)
	}
}

// A request that fails after newer presses were queued must not drop them:
// two further presses while the first request is in flight leave the target
// back at "off" (the same target the failed request never applied), and the
// worker must send it again instead of settling on the error.
func TestAndroidDisplayToggleFailureContinuesQueuedPress(t *testing.T) {
	requests := make(chan bool, 4)
	firstArrived := make(chan struct{})
	releaseFirst := make(chan struct{})
	handler := displayPowerReceiver(t, requests, func(n int) error {
		if n == 1 {
			close(firstArrived)
			<-releaseFirst
			return airplayrpc.Internal("control write failed")
		}
		return nil
	})
	a := androidToggleTestApp(t, handler)

	// Panel on: press 1 asks to blank it (on=false).
	a.toggleAndroidDisplay()
	<-firstArrived
	// Two more presses while request 1 is in flight: the last press asks for
	// the same "off" target again, which still has not reached the receiver.
	a.toggleAndroidDisplay()
	a.toggleAndroidDisplay()
	close(releaseFirst)

	got := make([]bool, 0, 2)
	for i := 0; i < 2; i++ {
		select {
		case on := <-requests:
			got = append(got, on)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d display request(s) arrived, want 2", len(got))
		}
	}
	if got[0] || got[1] {
		t.Fatalf("requests after a failed first toggle = on=%v, want [false false] so the last press is applied", got)
	}
	waitFor(t, "the toggle worker to settle on the last press", func() bool {
		return a.androidDisplaySettled.Load() >= 1
	})
	if a.pendingToast != "手機螢幕已熄滅，畫面與操作不中斷" {
		t.Fatalf("final toggle toast = %q, want the blanked-screen confirmation", a.pendingToast)
	}
	if a.androidDisplayBusy {
		t.Fatal("settled toggle left the worker busy")
	}
	// The polled state confirming the last press clears the pending target.
	st := *a.snap.State
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: true, DisplayOff: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	if a.androidDisplayHaveWant {
		t.Fatal("a poll confirming the blanked panel did not clear the pending target")
	}
}

// A request that fails while a single newer press is queued must send that
// press's target, not settle on the failed request.
func TestAndroidDisplayToggleFailureAppliesLatestPress(t *testing.T) {
	requests := make(chan bool, 4)
	firstArrived := make(chan struct{})
	releaseFirst := make(chan struct{})
	handler := displayPowerReceiver(t, requests, func(n int) error {
		if n == 1 {
			close(firstArrived)
			<-releaseFirst
			return airplayrpc.Internal("control write failed")
		}
		return nil
	})
	a := androidToggleTestApp(t, handler)

	a.toggleAndroidDisplay()
	<-firstArrived
	a.toggleAndroidDisplay() // flips the target back to lighting the panel
	close(releaseFirst)

	got := make([]bool, 0, 2)
	for i := 0; i < 2; i++ {
		select {
		case on := <-requests:
			got = append(got, on)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d display request(s) arrived, want 2", len(got))
		}
	}
	if got[0] || !got[1] {
		t.Fatalf("requests after a failed first toggle = on=%v, want [false true]", got)
	}
	waitFor(t, "the toggle worker to settle on the last press", func() bool {
		return a.androidDisplaySettled.Load() >= 1
	})
	if a.pendingToast != "手機螢幕已點亮" {
		t.Fatalf("final toggle toast = %q, want the lit-screen confirmation", a.pendingToast)
	}
	if a.androidDisplayBusy || a.androidDisplayHaveWant {
		t.Fatalf("settled toggle left pending state: busy=%v haveWant=%v", a.androidDisplayBusy, a.androidDisplayHaveWant)
	}
}

// Event handlers map coordinates with the size the last build recorded: the
// build context reports 0×0 once the frame is over, and the window's page
// area would include the inspector pane a development build shows.
func TestAndroidPointFallsBackToBuildSize(t *testing.T) {
	a, _ := androidLiveTestApp(t)
	if a.viewW <= 0 || a.viewH <= 0 {
		t.Fatalf("the build recorded no content size: %v×%v", a.viewW, a.viewH)
	}
	x, y, ok := a.androidPoint(450, 270, &ui.Context{})
	if !ok {
		t.Fatal("mapping with the recorded build size failed")
	}
	// The 1080×2400 picture letterboxes into 900×540 at 243×540, so the
	// screen centre is the picture's centre.
	if x < 539 || x > 541 || y < 1199 || y > 1201 {
		t.Fatalf("centre of the picture mapped to %d,%d, want about 540,1200", x, y)
	}
}
