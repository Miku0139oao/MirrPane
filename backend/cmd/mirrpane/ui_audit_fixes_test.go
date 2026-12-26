package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/egoist/mygo/ui"
)

// sampleDarkest returns the darkest pixel inside r — the ink a text run drew
// with, antialiasing lightening the rest — so a test can measure the contrast
// the screen really shows.
func sampleDarkest(img *image.RGBA, r ui.Rect) ui.Color {
	best := ui.RGBA(255, 255, 255, 1)
	bestL := 2.0
	b := img.Bounds()
	for y := max(int(r.Y), b.Min.Y); y < min(int(r.Y+r.H+0.999), b.Max.Y); y++ {
		for x := max(int(r.X), b.Min.X); x < min(int(r.X+r.W+0.999), b.Max.X); x++ {
			c := img.RGBAAt(x, y)
			col := ui.RGBA(c.R, c.G, c.B, 1)
			if l := luminance(col); l < bestL {
				bestL, best = l, col
			}
		}
	}
	return best
}

// androidInputLog records the input messages the app forwarded to the
// receiver's Android API.
type androidInputLog struct {
	mu     sync.Mutex
	inputs []AndroidInput
}

func (l *androidInputLog) add(in AndroidInput) {
	l.mu.Lock()
	l.inputs = append(l.inputs, in)
	l.mu.Unlock()
}

func (l *androidInputLog) list() []AndroidInput {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]AndroidInput(nil), l.inputs...)
}

// recordingAndroidHandler answers the android.input method and records what
// reached it.
func recordingAndroidHandler(t *testing.T) (func(method string, params json.RawMessage) (any, error), *androidInputLog) {
	t.Helper()
	log := &androidInputLog{}
	handler := func(method string, params json.RawMessage) (any, error) {
		if method != "android.input" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		events, err := decodeTestAndroidInputs(bytes.NewReader(params))
		if err != nil {
			return nil, airplayrpc.BadRequest("bad request")
		}
		for _, in := range events {
			log.add(in)
		}
		return map[string]bool{"ok": true}, nil
	}
	return handler, log
}

// androidRecordingApp is a non-demo app in a live Android session whose
// sidecar talks to handler. There is no receiver process; skip the audio-sync
// preference hand-off so the background pref writer never talks to the fake.
func androidRecordingApp(t *testing.T, handler func(method string, params json.RawMessage) (any, error), audio, displayOff bool) *mirrpaneApp {
	t.Helper()
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1080, 2400
	st.FPS = 60
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: audio, DisplayOff: displayOff}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.prefs.BarHideSeconds = 0
	a.barVisible = true
	useFakeReceiver(a.sidecar, newFakeReceiver(t, handler))
	return a
}

// TestConnectionAnnouncements guards F9: connection-state changes and pairing
// requests are announced to screen readers, while the per-second age of a
// pending request stays silent.
func TestConnectionAnnouncements(t *testing.T) {
	live := &ReceiverState{Sender: "Miku 的 iPhone"}
	pending := &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77", Fingerprint: "fp1", AgeSeconds: 3}
	cases := []struct {
		name        string
		prevPhase   Phase
		prevPending *PendingSender
		snap        Snapshot
		want        string
	}{
		{"unchanged phase is silent", PhaseWaiting, nil, Snapshot{Phase: PhaseWaiting, State: &ReceiverState{}}, ""},
		{"live names the sender", PhaseConnecting, nil, Snapshot{Phase: PhaseLive, State: live}, "已連線：Miku 的 iPhone"},
		{"live without sender falls back", PhaseWaiting, nil, Snapshot{Phase: PhaseLive, State: &ReceiverState{}}, "已連線：AirPlay"},
		{"live without state falls back", PhaseWaiting, nil, Snapshot{Phase: PhaseLive}, "已連線：AirPlay"},
		{"interrupted", PhaseLive, nil, Snapshot{Phase: PhaseInterrupted}, "串流中斷"},
		{"startup failure", PhaseBooting, nil, Snapshot{Phase: PhaseFailed, Error: "接收器沒有回應"}, "接收器啟動失敗：接收器沒有回應"},
		{"runtime failure", PhaseLive, nil, Snapshot{Phase: PhaseFailed, Error: "接收器已停止回應，正在重新連線…", Runtime: true}, "接收器中斷：接收器已停止回應，正在重新連線…"},
		{"failure without detail", PhaseLive, nil, Snapshot{Phase: PhaseFailed}, "接收器啟動失敗：未知錯誤"},
		{"pending sender appears", PhaseConnecting, nil, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: pending}}, "新裝置配對請求：Miku 的 iPhone，等待核准"},
		{"pending age tick stays silent", PhaseConnecting, pending, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77", Fingerprint: "fp1", AgeSeconds: 4}}}, ""},
		{"pending fingerprint change announces", PhaseConnecting, pending, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77", Fingerprint: "fp2"}}}, "新裝置配對請求：Miku 的 iPhone，等待核准"},
		{"pending without label names the remote", PhaseConnecting, nil, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: &PendingSender{Remote: "192.168.1.77", Fingerprint: "fp3"}}}, "新裝置配對請求：192.168.1.77，等待核准"},
		{"pending without label or remote", PhaseConnecting, nil, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: &PendingSender{Fingerprint: "fp4"}}}, "新裝置配對請求：未知裝置，等待核准"},
	}
	for _, tc := range cases {
		if got := connectionAnnouncement(tc.prevPhase, tc.prevPending, tc.snap); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	view := ui.NewTester(a.view, 1000, 700)
	view.Frame()
	view.Announcements()

	waiting := guardWaitingState()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view.Frame()
	if got := view.Announcements(); len(got) != 0 {
		t.Fatalf("idle waiting state announced %v", got)
	}

	// A fresh copy each time: applySnapshot keeps the pointer it was given,
	// and mutating a state it already holds would hide the change.
	pendingState := waiting
	pendingState.PendingSender = &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77", Fingerprint: "fp1", AgeSeconds: 1}
	a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &pendingState})
	view.Frame()
	if got := view.Announcements(); len(got) != 1 || got[0] != "新裝置配對請求：Miku 的 iPhone，等待核准" {
		t.Fatalf("pending request announcement = %v", got)
	}
	tickState := pendingState
	tickState.PendingSender = &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77", Fingerprint: "fp1", AgeSeconds: 2}
	a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &tickState})
	view.Frame()
	if got := view.Announcements(); len(got) != 0 {
		t.Fatalf("the pending request's age tick re-announced: %v", got)
	}

	st := guardLiveState()
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view.Frame()
	if got := view.Announcements(); len(got) != 1 || got[0] != "已連線：Miku 的 iPhone" {
		t.Fatalf("connected announcement = %v", got)
	}

	interruptedState := st
	interruptedState.Status = "interrupted"
	a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &interruptedState})
	view.Frame()
	if got := view.Announcements(); len(got) != 1 || got[0] != "串流中斷" {
		t.Fatalf("interrupted announcement = %v", got)
	}

	a.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "接收器已停止回應，正在重新連線…", Runtime: true})
	view.Frame()
	if got := view.Announcements(); len(got) != 1 || got[0] != "接收器中斷：接收器已停止回應，正在重新連線…" {
		t.Fatalf("runtime failure announcement = %v", got)
	}
}

// TestPopoversCloseWhenLeavingLive guards F8: the display and More popovers
// live only in the live bar, so a state change that tears the bar down clears
// their open flags instead of leaving a stale popover for the next live frame.
func TestPopoversCloseWhenLeavingLive(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := guardLiveState()
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.prefs.BarHideSeconds = 0
	view := ui.NewTester(a.view, 640, 420)
	view.Frame()

	a.displayMenuOpen = true
	view.Frame()
	if !a.displayMenuOpen {
		t.Fatal("precondition: the display menu did not stay open on a live frame")
	}
	interrupted := guardLiveState()
	interrupted.Status = "interrupted"
	a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &interrupted})
	view.Frame()
	if a.displayMenuOpen || a.moreMenuOpen {
		t.Fatalf("leaving live left a popover open: display=%v more=%v", a.displayMenuOpen, a.moreMenuOpen)
	}

	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view.Frame()
	a.moreMenuOpen = true
	view.Frame()
	if !a.moreMenuOpen {
		t.Fatal("precondition: the More menu did not stay open on a compact live frame")
	}
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view.Frame()
	if a.displayMenuOpen || a.moreMenuOpen {
		t.Fatalf("leaving live left the More popover open: display=%v more=%v", a.displayMenuOpen, a.moreMenuOpen)
	}
}

// TestAudioOnlyIgnoresPictureShortcuts guards F21: an audio-only session has
// no picture, so R/H/Z and Ctrl+S do nothing (and persist nothing into the
// next video session), while M and I still act.
func TestAudioOnlyIgnoresPictureShortcuts(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	st := guardLiveState()
	st.Reason = "audio"
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	for _, k := range []ui.Key{ui.KeyR, ui.KeyH, ui.KeyZ} {
		view.Key(0, k)
	}
	view.Key(ui.Ctrl, ui.KeyS)
	view.Frame()
	// A snapshot reports its failure on a worker goroutine; give a wrongly
	// started snapshot the chance to surface before judging.
	time.Sleep(50 * time.Millisecond)
	drain()
	view.Frame()

	if a.quarterTurns != 0 || a.prefs.FlipHorizontal || a.prefs.FillViewport {
		t.Fatalf("audio-only session accepted a picture shortcut: turns=%d flip=%v fill=%v",
			a.quarterTurns, a.prefs.FlipHorizontal, a.prefs.FillViewport)
	}
	for _, s := range view.Texts() {
		if strings.Contains(s, "截圖失敗") || strings.Contains(s, "畫面旋轉") {
			t.Fatalf("audio-only session ran a picture action: %q", s)
		}
	}

	view.Key(0, ui.KeyM)
	view.Key(0, ui.KeyI)
	view.Frame()
	if !a.prefs.Muted || !a.prefs.ShowHud {
		t.Fatalf("audio-only session ignored M/I: muted=%v hud=%v", a.prefs.Muted, a.prefs.ShowHud)
	}
}

// TestDismissPopoverClickDoesNotTouchAndroid guards G1: dismissing the 畫面調整
// or 更多 popover by clicking the picture closes the menu without sending a
// touch tap to the Android phone behind it.
func TestDismissPopoverClickDoesNotTouchAndroid(t *testing.T) {
	handler, log := recordingAndroidHandler(t)

	a := androidRecordingApp(t, handler, true, false)
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	disp, ok := view.AccessByRole(ui.RoleMenuButton, "畫面調整")
	if !ok || disp.HasPopup != ui.PopupMenu || disp.Expanded {
		t.Fatalf("display trigger semantics = %+v, want a collapsed menu button", disp)
	}
	if err := view.Click("畫面調整"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !a.displayMenuOpen {
		t.Fatal("clicking 畫面調整 did not open the display menu")
	}
	if disp, _ := view.AccessByRole(ui.RoleMenuButton, "畫面調整"); !disp.Expanded {
		t.Fatal("the open display menu did not mark its trigger expanded")
	}

	view.ClickAt(300, 400)
	view.Frame()
	if a.displayMenuOpen {
		t.Fatal("clicking the picture did not dismiss the display menu")
	}
	if a.androidPointer {
		t.Fatal("the dismissing click took the phone's finger")
	}
	time.Sleep(150 * time.Millisecond)
	if got := log.list(); len(got) != 0 {
		t.Fatalf("dismissing the display menu forwarded %d input events: %+v", len(got), got)
	}

	// The More popover in the narrow Android capsule: the same click must not
	// reach the phone either.
	narrow := androidRecordingApp(t, handler, false, true)
	view2 := ui.NewTester(narrow.view, 900, 540)
	view2.Frame()
	more, ok := view2.AccessByRole(ui.RoleMenuButton, "更多")
	if !ok || more.HasPopup != ui.PopupMenu || more.Expanded {
		t.Fatalf("More trigger semantics = %+v, want a collapsed menu button", more)
	}
	if err := view2.Click("更多"); err != nil {
		t.Fatal(err)
	}
	view2.Frame()
	if !narrow.moreMenuOpen {
		t.Fatal("clicking 更多 did not open the overflow menu")
	}
	view2.ClickAt(300, 400)
	view2.Frame()
	if narrow.moreMenuOpen {
		t.Fatal("clicking the picture did not dismiss the More menu")
	}
	if narrow.androidPointer {
		t.Fatal("the dismissing click took the phone's finger")
	}
	time.Sleep(150 * time.Millisecond)
	if got := log.list(); len(got) != 0 {
		t.Fatalf("dismissing the More menu forwarded %d input events: %+v", len(got), got)
	}
}

// TestHudAndAudioCardPassPointerThrough guards F4 and F22: the HUD card and
// the audio-only now-playing card are read-outs, so a double click on them
// still reaches the picture beneath and toggles fullscreen.
func TestHudAndAudioCardPassPointerThrough(t *testing.T) {
	a, view := liveTestApp(t)
	a.prefs.ShowHud = true
	a.prefs.HudCorner = "bottomLeft"
	a.prefs.BarHideSeconds = 0
	a.fullscreen = false
	view.Frame()
	hud, ok := view.Find("效能 HUD")
	if !ok {
		t.Fatalf("HUD card missing: %v", view.Texts())
	}
	hx, hy := hud.X+20, hud.Y+hud.H/2
	view.Move(hx, hy)
	view.ClickAt(hx, hy)
	view.ClickAt(hx, hy)
	if !a.fullscreen {
		t.Fatalf("double-clicking the HUD card at (%.0f,%.0f) did not toggle fullscreen", hx, hy)
	}

	// Audio-only now-playing card, centered over the canvas.
	audio := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(audio.shutdown)
	st := guardLiveState()
	st.Reason = "audio"
	st.NowPlaying = demoNowPlaying()
	audio.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	audio.prefs.BarHideSeconds = 0
	audio.barVisible = true
	aview := ui.NewTester(audio.view, 1280, 800)
	aview.Frame()
	title, ok := aview.Find("晴天")
	if !ok {
		t.Fatalf("now-playing title missing: %v", aview.Texts())
	}
	tx, ty := title.X+title.W/2, title.Y+title.H/2
	aview.Move(tx, ty)
	aview.ClickAt(tx, ty)
	aview.ClickAt(tx, ty)
	if !audio.fullscreen {
		t.Fatalf("double-clicking the audio card at (%.0f,%.0f) did not toggle fullscreen", tx, ty)
	}
}

// TestDisabledControlsKeepReadableInk guards F1: disabled controls keep their
// authored ink instead of being faded to half opacity, so the disabled
// display-menu row and the disabled primary action stay above 4.5:1.
func TestDisabledControlsKeepReadableInk(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := guardLiveState()
	st.Reason = "audio"
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if err := view.Click("畫面調整"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	rect, ok := view.Find("旋轉 90°")
	if !ok {
		t.Fatalf("disabled display-menu row missing: %v", view.Texts())
	}
	ink := sampleDarkest(view.Image(), rect)
	if got := contrast(ink, colMenuBg); got < 4.5 {
		t.Fatalf("disabled menu row ink %v on %v is %.2f:1, under 4.5:1", ink, colMenuBg, got)
	}

	// The disabled primary action of the Android dialog (adb missing).
	a2 := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a2.shutdown)
	a2.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a2.showAndroid = true
	a2.androidErr = "找不到 adb.exe：請安裝 Android Platform Tools"
	view2 := ui.NewTester(a2.view, 1280, 800)
	view2.Frame()
	btn, ok := view2.AccessByRole(ui.RoleButton, "配對並自動連線")
	if !ok || !btn.Disabled {
		t.Fatalf("expected a disabled 配對並自動連線 button: %+v", btn)
	}
	ink2 := sampleDarkest(view2.Image(), btn.Bounds)
	if got := contrast(ink2, colSurfaceSolid); got < 4.5 {
		t.Fatalf("disabled primary action ink %v on %v is %.2f:1, under 4.5:1", ink2, colSurfaceSolid, got)
	}
}

// TestSegmentedChosenSegmentIsDistinct guards F3: the chosen segment of the
// app's segmented control carries the accent tint and accent ink, so it reads
// apart from the unchosen segment instead of mygo's built-in face that barely
// differed from the track.
func TestSegmentedChosenSegmentIsDistinct(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.showAndroid = true
	a.androidWirelessTab = 0
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	img := view.Image()

	on, ok := view.AccessByRole(ui.RoleRadio, "首次配對")
	if !ok || !on.Checked {
		t.Fatalf("the chosen segment is not a checked radio: %+v", on)
	}
	off, ok := view.AccessByRole(ui.RoleRadio, "已配對連線")
	if !ok || off.Checked {
		t.Fatalf("the unchosen segment should be an unchecked radio: %+v", off)
	}
	faceOf := func(el ui.AccessInfo) color.RGBA {
		return img.RGBAAt(int(el.Bounds.X+el.Bounds.W-8), int(el.Bounds.Y+el.Bounds.H/2))
	}
	faceDiff := func(x, y color.RGBA) int {
		d := func(a, b uint8) int {
			if a > b {
				return int(a - b)
			}
			return int(b - a)
		}
		return max(d(x.R, y.R), d(x.G, y.G), d(x.B, y.B))
	}
	onFace, offFace := faceOf(on), faceOf(off)
	if faceDiff(onFace, offFace) < 16 {
		t.Fatalf("the chosen segment face %v is indistinguishable from the unchosen face %v", onFace, offFace)
	}

	onRect, ok1 := view.Find("首次配對")
	offRect, ok2 := view.Find("已配對連線")
	if !ok1 || !ok2 {
		t.Fatalf("segment labels missing: %v", view.Texts())
	}
	onInk, offInk := sampleDarkest(img, onRect), sampleDarkest(img, offRect)
	if int(onInk.R)-int(onInk.G) < 60 {
		t.Fatalf("the chosen segment ink %v is not the accent text colour", onInk)
	}
	if int(offInk.R)-int(offInk.G) > 30 {
		t.Fatalf("the unchosen segment ink %v took the accent colour", offInk)
	}
	if got := contrast(onInk, ui.RGBA(onFace.R, onFace.G, onFace.B, 1)); got < 4.5 {
		t.Fatalf("chosen segment ink %v on %v is %.2f:1, under 4.5:1", onInk, onFace, got)
	}
}

// TestLongTokensStayInsideTheirCards guards F7, F25 and F26: an unbreakable
// token in a title, sender name, interruption reason or startup error wraps
// inside its card instead of spilling across the border and off the window.
func TestLongTokensStayInsideTheirCards(t *testing.T) {
	// Audio-only now-playing card: 430 wide, centered, 24 DIP padding.
	audio := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(audio.shutdown)
	ast := guardLiveState()
	ast.Reason = "audio"
	token := strings.Repeat("W", 48)
	ast.NowPlaying = &NowPlayingState{Title: token, Artist: "Artist", Album: "Album"}
	audio.applySnapshot(Snapshot{Phase: PhaseLive, State: &ast})
	audio.barVisible = true
	audio.prefs.BarHideSeconds = 0
	aview := ui.NewTester(audio.view, 640, 420)
	aview.Frame()
	tr, ok := aview.Find(token)
	if !ok {
		t.Fatalf("audio title missing: %v", aview.Texts())
	}
	cardLeft, cardRight := float32((640-430)/2), float32((640-430)/2+430)
	if tr.X < cardLeft || tr.X+tr.W > cardRight-24+1 {
		t.Fatalf("audio title spills out of its card: rect=%+v, card %.0f..%.0f", tr, cardLeft, cardRight)
	}

	// Connecting card: sender bounded by cardW-56 (cardW = 480 at 1000x700).
	conn := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(conn.shutdown)
	cst := guardLiveState()
	cst.Status = "connecting"
	sender := strings.Repeat("M", 60)
	cst.Sender = sender
	conn.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &cst})
	cview := ui.NewTester(conn.view, 1000, 700)
	cview.Frame()
	sr, ok := cview.Find(sender)
	if !ok {
		t.Fatalf("connecting sender missing: %v", cview.Texts())
	}
	if sr.W > 480-56+0.5 {
		t.Fatalf("connecting sender %.1f DIP wide overflows the card content (424)", sr.W)
	}

	// Interrupted card: reason bounded by 430-52.
	inter := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(inter.shutdown)
	ist := guardLiveState()
	ist.Status = "interrupted"
	reason := strings.Repeat("X", 80)
	ist.Reason = reason
	inter.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &ist})
	iview := ui.NewTester(inter.view, 1280, 800)
	iview.Frame()
	rr, ok := iview.Find(reason)
	if !ok {
		t.Fatalf("interrupted reason missing: %v", iview.Texts())
	}
	if rr.W > 430-52+0.5 {
		t.Fatalf("interrupted reason %.1f DIP wide overflows the card content (378)", rr.W)
	}

	// Failed screen: the header column is bounded by the card (660 wide at
	// 1000x700), so the error token wraps inside it.
	fail := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(fail.shutdown)
	errToken := strings.Repeat("E", 120)
	fail.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "無法啟動接收器：" + errToken})
	fview := ui.NewTester(fail.view, 1000, 700)
	fview.Frame()
	er, ok := fview.Find(errToken)
	if !ok {
		t.Fatalf("failed error text missing: %v", fview.Texts())
	}
	const (
		availW  = float32(1000)
		railW   = float32(248)
		pad     = float32(32)
		innerW  = availW - railW - 2*pad
		cardW   = float32(660)
		cardX   = railW + pad + (innerW-cardW)/2
		cardR   = cardX + cardW
		lineGap = float32(1)
	)
	if er.X < cardX-0.5 || er.X+er.W > cardR+1 {
		t.Fatalf("failed error text spills out of the card: rect=%+v, card %.0f..%.0f", er, cardX, cardR)
	}
	if er.H < 2*12.5-lineGap {
		t.Fatalf("failed error token did not wrap: height=%.1f", er.H)
	}
}

// TestToastFadesAndHoldsWhileHovered guards F5: a toast fades in, rests
// opaque without asking for frames, holds its clock while hovered, fades out
// and then leaves.
func TestToastFadesAndHoldsWhileHovered(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.pendingToast = "測試訊息"
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	tr, ok := view.Find("測試訊息")
	if !ok {
		t.Fatalf("toast missing: %v", view.Texts())
	}
	sx, sy := int(tr.X)-7, int(tr.Y+tr.H/2)
	near := func(got color.RGBA, want color.RGBA) bool {
		d := func(x, y uint8) int {
			if x > y {
				return int(x - y)
			}
			return int(y - x)
		}
		return d(got.R, want.R) <= 2 && d(got.G, want.G) <= 2 && d(got.B, want.B) <= 2
	}
	ink := lightPalette.ink
	opaque := color.RGBA{ink.R, ink.G, ink.B, 255} // colInk

	if got := view.Image().RGBAAt(sx, sy); near(got, opaque) {
		t.Fatalf("the toast popped in opaque on its first frame: %v", got)
	}
	view.Advance(100 * time.Millisecond)
	mid := view.Image().RGBAAt(sx, sy)
	if mid.R < 70 || mid.R > 220 {
		t.Fatalf("toast at 100 ms is not partway through its fade-in: %v", mid)
	}
	view.Advance(200 * time.Millisecond)
	if got := view.Image().RGBAAt(sx, sy); !near(got, opaque) {
		t.Fatalf("toast at 300 ms is not opaque: %v", got)
	}
	if view.FramePending() {
		t.Fatal("an opaque, unhovered toast still asks for frames")
	}

	// Hovering the toast freezes its clock: it stays opaque and idle even
	// past the moment it would otherwise have faded out.
	view.Move(tr.X+tr.W/2, tr.Y+tr.H/2)
	view.Frame()
	if view.FramePending() {
		t.Fatal("a hovered toast asks for frames")
	}
	view.Advance(3600 * time.Millisecond)
	if !view.HasText("測試訊息") {
		t.Fatal("a hovered toast expired while the pointer rested on it")
	}
	if got := view.Image().RGBAAt(sx, sy); !near(got, opaque) {
		t.Fatalf("a hovered toast faded while the pointer rested on it: %v", got)
	}
	if view.FramePending() {
		t.Fatal("a hovered toast asks for frames after time passes")
	}

	// Leaving lets the clock run again: the toast holds, then fades out.
	view.Move(10, 10)
	view.Frame()
	view.Advance(3500 * time.Millisecond)
	if !view.HasText("測試訊息") {
		t.Fatal("the toast expired before its fade-out")
	}
	if got := view.Image().RGBAAt(sx, sy); !near(got, opaque) {
		t.Fatalf("the toast faded before its last 200 ms: %v", got)
	}
	view.Advance(120 * time.Millisecond)
	fading := view.Image().RGBAAt(sx, sy)
	if fading.R < 60 || fading.R > 225 {
		t.Fatalf("the toast is not partway through its fade-out: %v", fading)
	}
	view.Advance(400 * time.Millisecond)
	if view.HasText("測試訊息") {
		t.Fatal("the toast did not leave after its timeout")
	}
	if view.FramePending() {
		t.Fatal("frames still pending after the toast left")
	}

	// A toast that appears under the pointer is shown whole at once: its
	// clock is held from its first frame, so it must not fade in from zero.
	a.pendingToast = "第二次提示"
	view.Frame()
	tr2, ok := view.Find("第二次提示")
	if !ok {
		t.Fatalf("second toast missing: %v", view.Texts())
	}
	view.Move(tr2.X+tr2.W/2, tr2.Y+tr2.H/2)
	view.Frame()
	if got := view.Image().RGBAAt(int(tr2.X)-7, int(tr2.Y+tr2.H/2)); !near(got, opaque) {
		t.Fatalf("a toast hovered from its first frame is not shown whole: %v", got)
	}
	if view.FramePending() {
		t.Fatal("a toast hovered from its first frame asks for frames")
	}
}

// An action toast must expose an operable button and invoke its callback, and
// losing window focus must release the toast's paused lifetime.
func TestActionToastInvokesActionAndExpiresWhenInactive(t *testing.T) {
	show, invoked := true, false
	view := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(mirrpaneTheme(false))
		ui.Box(c).Fill().Background(colGround)
		if show {
			show = false
			c.ToastAction("已儲存截圖", "開啟資料夾", func() { invoked = true })
		}
		mirrpaneToastViewport(c)
	}, 640, 420)
	view.Advance(300 * time.Millisecond)
	button, ok := view.AccessByRole(ui.RoleButton, "開啟資料夾")
	if !ok || button.Bounds.W < 28 || button.Bounds.H < 28 {
		t.Fatalf("toast action is missing or undersized: %+v", button)
	}
	view.Key(0, ui.KeyTab)
	if !view.Focused("開啟資料夾") {
		t.Fatal("Tab could not reach the toast action")
	}
	view.Key(0, ui.KeyEnter)
	if !invoked || view.HasText("已儲存截圖") {
		t.Fatal("the toast action did not run and dismiss the toast")
	}
	show = true
	view.Frame()
	view.Advance(300 * time.Millisecond)
	view.Key(0, ui.KeyTab)
	if !view.Focused("開啟資料夾") {
		t.Fatal("Tab could not reach the second toast action")
	}
	view.Advance(9 * time.Second)
	if !view.HasText("已儲存截圖") {
		t.Fatal("focused toast expired while the window was active")
	}
	view.SetFocused(false)
	view.SetWindowActive(false)
	view.Frame()
	view.Advance(9 * time.Second)
	if view.HasText("已儲存截圖") {
		t.Fatal("toast did not expire in the background")
	}
}

// TestCompactMoreMenuLogsReturnFocus guards F24: closing 日誌 or 快捷鍵一覽
// opened from the compact More menu returns the keyboard focus to 更多.
func TestCompactMoreMenuLogsReturnFocus(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := guardLiveState()
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	view := ui.NewTester(a.view, 640, 420)
	view.Frame()

	for _, item := range []struct {
		label string
		open  func() bool
	}{
		{"日誌", func() bool { return a.showLogs }},
		{"快捷鍵一覽", func() bool { return a.showShortcuts }},
	} {
		if err := view.Click("更多"); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if !a.moreMenuOpen {
			t.Fatalf("clicking 更多 did not open the overflow menu before %s", item.label)
		}
		if err := view.Click(item.label); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if !item.open() || a.moreMenuOpen {
			t.Fatalf("%s from the More menu: open=%v more=%v", item.label, item.open(), a.moreMenuOpen)
		}
		view.Key(0, ui.KeyEscape)
		view.Frame()
		if item.open() {
			t.Fatalf("Esc did not close the %s dialog", item.label)
		}
		if !view.Focused("更多") {
			t.Fatalf("closing %s did not return focus to 更多", item.label)
		}
	}
}

// TestKeyboardOpenedDialogClosesOnFirstEscape guards F23: a dialog opened
// from the keyboard closes on the first Esc even after Tab reaches its close
// button (the close buttons carry a description, not a focus tooltip that
// would swallow the first Esc).
func TestKeyboardOpenedDialogClosesOnFirstEscape(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	view.Key(0, ui.KeyF1)
	view.Frame()
	if !a.showShortcuts {
		t.Fatal("F1 did not open the shortcuts dialog")
	}
	reached := false
	for i := 0; i < 16; i++ {
		if view.Focused("關閉 (Esc)") {
			reached = true
			break
		}
		view.Key(0, ui.KeyTab)
		view.Frame()
	}
	if !reached {
		t.Fatalf("Tab never reached the close button: %v", view.AccessAll())
	}
	// Rest the pointer on the focused close button long enough for a hover
	// tooltip to appear: a tooltip would swallow the first Esc (mygo closes
	// the tooltip before the dialog sees the key), so the close button carries
	// a description instead of a tooltip.
	btn, ok := view.AccessByRole(ui.RoleButton, "關閉 (Esc)")
	if !ok {
		t.Fatalf("close button missing: %v", view.AccessAll())
	}
	view.Move(btn.Bounds.X+btn.Bounds.W/2, btn.Bounds.Y+btn.Bounds.H/2)
	view.Advance(800 * time.Millisecond)
	view.Frame()
	if _, tip := view.AccessByRole(ui.RoleTooltip, ""); tip {
		t.Fatal("the close button grew a tooltip that would swallow the first Esc")
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.showShortcuts {
		t.Fatal("the first Esc on the focused close button did not close the shortcuts dialog")
	}

	// The Android dialog's close button: opened by pointer, then reached by Tab.
	view2 := ui.NewTester(a.view, 1280, 800)
	view2.Frame()
	if err := view2.Click("Android 裝置"); err != nil {
		t.Fatal(err)
	}
	view2.Frame()
	if !a.showAndroid {
		t.Fatal("the Android button did not open the device dialog")
	}
	reached = false
	for i := 0; i < 24; i++ {
		if view2.Focused("關閉 (Esc)") {
			reached = true
			break
		}
		view2.Key(0, ui.KeyTab)
		view2.Frame()
	}
	if !reached {
		t.Fatalf("Tab never reached the Android dialog's close button: %v", view2.AccessAll())
	}
	abtn, ok := view2.AccessByRole(ui.RoleButton, "關閉 (Esc)")
	if !ok {
		t.Fatalf("Android dialog close button missing: %v", view2.AccessAll())
	}
	view2.Move(abtn.Bounds.X+abtn.Bounds.W/2, abtn.Bounds.Y+abtn.Bounds.H/2)
	view2.Advance(800 * time.Millisecond)
	view2.Frame()
	if _, tip := view2.AccessByRole(ui.RoleTooltip, ""); tip {
		t.Fatal("the Android dialog's close button grew a tooltip that would swallow the first Esc")
	}
	view2.Key(0, ui.KeyEscape)
	view2.Frame()
	if a.showAndroid {
		t.Fatal("the first Esc on the Android dialog's focused close button did not close it")
	}
}

// TestSettingsShowsSavedConfigWhileReceiverOffline guards G2: settings opened
// before the receiver reports state shows the saved config.json, and an
// untouched draft follows the receiver once it reports; a dirty draft is kept.
func TestSettingsShowsSavedConfigWhileReceiverOffline(t *testing.T) {
	saved := `{"name":"書房接收器","width":2560,"height":1440,"maxFps":30,"decoderMode":"software",` +
		`"colorRange":"full","scaleFilter":"bicubic","audioBuffer":"stable","requireApproval":true}`
	writeSaved := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(ConfigPath(dir)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ConfigPath(dir), []byte(saved), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// LoadConfigDraft: the saved values load, damaged or missing files fall
	// back to the defaults.
	dir := t.TempDir()
	if got := LoadConfigDraft(dir); got != defaultConfigDraft() {
		t.Fatalf("missing config.json did not fall back to defaults: %+v", got)
	}
	writeSaved(t, dir)
	want := configDraft{name: "書房接收器", resKey: "2560x1440", maxFps: 30, decoderMode: "software",
		colorRange: "full", scaleFilter: "bicubic", audioBuffer: "stable", requireApproval: true}
	if got := LoadConfigDraft(dir); got != want {
		t.Fatalf("LoadConfigDraft = %+v, want %+v", got, want)
	}
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"name":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfigDraft(dir); got != defaultConfigDraft() {
		t.Fatalf("damaged config.json did not fall back to defaults: %+v", got)
	}
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"name":"  ","width":1920,"decoderMode":"bogus","colorRange":"weird"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfigDraft(dir); got != defaultConfigDraft() {
		t.Fatalf("out-of-range values were accepted: %+v", got)
	}
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"width":9999,"height":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfigDraft(dir); got.resKey != "4096x480" {
		t.Fatalf("offline dimensions differ from the receiver's clamps: %s", got.resKey)
	}

	// Settings opened while the receiver is booting shows the saved file.
	dir = t.TempDir()
	writeSaved(t, dir)
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.openSettings()
	if a.configDraft != want {
		t.Fatalf("offline settings showed %+v, want the saved config %+v", a.configDraft, want)
	}
	if a.settingsDirty() {
		t.Fatal("the saved config opened settings already dirty")
	}
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if tf, ok := view.AccessByRole(ui.RoleTextField, "接收名稱"); !ok || tf.Value != "書房接收器" {
		t.Fatalf("name field = %+v, want the saved name", tf)
	}

	// The receiver reports its live state: the untouched draft follows it.
	st := guardWaitingState()
	st.Name = "客廳"
	st.TargetWidth, st.TargetHeight, st.MaxFPS = 1920, 1080, 60
	st.DecoderMode, st.ColorRange, st.ScaleFilter, st.AudioBuffer = "auto", "auto", "fast", "balanced"
	st.RequireApproval = false
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view.Frame()
	if a.configDraft != configDraftFromState(&st) {
		t.Fatalf("the untouched draft did not follow the receiver state: %+v", a.configDraft)
	}
	if a.settingsDirty() {
		t.Fatal("re-seeding the draft marked it dirty")
	}
	if tf, ok := view.AccessByRole(ui.RoleTextField, "接收名稱"); !ok || tf.Value != "客廳" {
		t.Fatalf("name field after the receiver reported = %+v, want the receiver's name", tf)
	}

	// A draft the user already edited is never overwritten.
	a2 := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a2.shutdown)
	a2.openSettings()
	a2.configDraft.name = "手動名稱"
	a2.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	if a2.configDraft.name != "手動名稱" || !a2.settingsDirty() {
		t.Fatalf("a dirty draft was overwritten by the receiver state: %+v", a2.configDraft)
	}
}

// TestRuntimeFailureNamesInterruptedReceiver guards G3: a receiver that dies
// after it was serving is titled 接收器中斷, not 啟動失敗.
func TestRuntimeFailureNamesInterruptedReceiver(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "接收器已停止回應，正在重新連線…", Runtime: true})
	view := ui.NewTester(a.view, 1000, 700)
	view.Frame()
	if !view.HasText("接收器中斷") || !view.HasText("已中斷") || view.HasText("啟動失敗") {
		t.Fatalf("runtime failure screen is mislabeled: %v", view.Texts())
	}
	rail, ok := view.Find("AirPlay 無線鏡像")
	var naturalWidth float32
	ui.NewTester(func(c *ui.Context) {
		naturalWidth, _ = c.MeasureText(0, ui.Span{Text: "AirPlay 無線鏡像", Font: fontText, Size: 12.5, Weight: 600})
	}, 400, 300).Frame()
	if !ok || rail.W < naturalWidth-1 {
		t.Fatalf("runtime failure truncated the receiver's name: %.1f vs %.1f DIP", rail.W, naturalWidth)
	}
	startup := Snapshot{Phase: PhaseFailed, Error: "same error"}
	runtimeFailure := startup
	runtimeFailure.Runtime = true
	if !snapshotUIChanged(startup, runtimeFailure, false) {
		t.Fatal("a change in failure kind must invalidate the UI")
	}

	a2 := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a2.shutdown)
	a2.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "接收器沒有回應"})
	view2 := ui.NewTester(a2.view, 1000, 700)
	view2.Frame()
	if !view2.HasText("啟動失敗") || view2.HasText("接收器中斷") {
		t.Fatalf("startup failure screen is mislabeled: %v", view2.Texts())
	}
}

// TestCopyAllCopiesWholeLogTail guards G4: 複製全部 copies the whole recent
// log tail, not only the 40 lines the dialog displays.
func TestCopyAllCopiesWholeLogTail(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	if err := os.MkdirAll(filepath.Dir(a.sidecar.LogPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for i := 1; i <= 200; i++ {
		lines = append(lines, fmt.Sprintf("line-%03d", i))
	}
	if err := os.WriteFile(a.sidecar.LogPath(), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	a.openLogs()
	view.Frame()
	if len(a.logLines) != 40 {
		t.Fatalf("the dialog shows %d lines, want the last 40", len(a.logLines))
	}
	if err := view.Click("複製全部"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText("已複製日誌內容") {
		t.Fatalf("copy-all did not confirm: %v", view.Texts())
	}
	got := view.Clipboard()
	if !strings.Contains(got, "line-001") || !strings.Contains(got, "line-200") {
		t.Fatalf("copied log does not cover the whole file: %d bytes", len(got))
	}
	if n := len(strings.Split(got, "\r\n")); n != 200 {
		t.Fatalf("copied %d lines, want 200", n)
	}
}

// queueTestUI models Window.Update: workers post callbacks, and only the
// goroutine building the Tester applies them. This avoids racing headless
// app state against RPC completion or retry timers.
func queueTestUI(a *mirrpaneApp) func() {
	var mu sync.Mutex
	var pending []func()
	a.dispatchOverride = func(fn func()) {
		mu.Lock()
		pending = append(pending, fn)
		mu.Unlock()
	}
	return func() {
		mu.Lock()
		batch := pending
		pending = nil
		mu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

// TestArtworkRetryRecoversAndIsBounded guards F30: a failed cover download is
// retried on its own after the pause until it succeeds, and a permanently
// failing cover stops after artworkMaxAttempts.
func TestArtworkRetryRecoversAndIsBounded(t *testing.T) {
	const retryDelay = 30 * time.Millisecond

	// A valid 8x8 PNG.
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	var buf strings.Builder
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	validPNG := []byte(buf.String())

	newApp := func(t *testing.T, handler func(method string, params json.RawMessage) (any, error)) (*mirrpaneApp, func()) {
		t.Helper()
		a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
		t.Cleanup(a.shutdown)
		drain := queueTestUI(a)
		a.artworkRetryDelay = retryDelay
		a.audioSynced = true
		useFakeReceiver(a.sidecar, newFakeReceiver(t, handler))
		return a, drain
	}

	// First answer fails, the retry succeeds.
	var mu sync.Mutex
	requests := 0
	a, drain := newApp(t, func(method string, params json.RawMessage) (any, error) {
		if method != "artwork" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n == 1 {
			return nil, airplayrpc.Internal("boom")
		}
		return map[string]string{
			"data": base64.StdEncoding.EncodeToString(validPNG),
			"mime": "image/png",
		}, nil
	})
	st := guardLiveState()
	st.NowPlaying = &NowPlayingState{Title: "Track", ArtworkID: "cover-1"}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	waitFor(t, "the cover to load on retry", func() bool {
		drain()
		mu.Lock()
		defer mu.Unlock()
		return a.nowArtwork != nil && requests == 2
	})
	if a.nowArtworkID != "cover-1" {
		t.Fatalf("installed cover id = %q", a.nowArtworkID)
	}

	// A cover that always fails is tried artworkMaxAttempts times and dropped.
	requests = 0
	a2, drain2 := newApp(t, func(method string, params json.RawMessage) (any, error) {
		if method != "artwork" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		mu.Lock()
		requests++
		mu.Unlock()
		return nil, airplayrpc.Internal("boom")
	})
	st2 := guardLiveState()
	st2.NowPlaying = &NowPlayingState{Title: "Track", ArtworkID: "cover-2"}
	a2.applySnapshot(Snapshot{Phase: PhaseLive, State: &st2})
	waitFor(t, "the bounded retries to run out", func() bool {
		drain2()
		return a2.nowArtworkAttempts == artworkMaxAttempts
	})
	deadline := time.Now().Add(4 * retryDelay)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		drain2()
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != artworkMaxAttempts {
		t.Fatalf("a permanently failing cover was requested %d times, want %d", got, artworkMaxAttempts)
	}
	if a2.nowArtwork != nil {
		t.Fatal("a failed cover installed an artwork")
	}
}

// TestUpdateOfferAndDestructiveConfirm guards F16: the update offer's skip
// action persists, the destructive confirmations only act on the second
// click, and approving or rejecting a sender reaches the receiver.
func TestUpdateOfferAndDestructiveConfirm(t *testing.T) {
	oldVersion := appVersion
	appVersion = "0.8.1"
	t.Cleanup(func() { appVersion = oldVersion })

	// (1) Update offer: 略過此版本 persists the skip and clears the offer.
	dir := t.TempDir()
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.updateLatest = "0.9.0"
	a.updateCheckedAt = time.Now()
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("有新版本 v0.9.0 可用") {
		t.Fatalf("the update offer is missing: %v", view.Texts())
	}
	if err := view.Click("略過此版本"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if view.HasText("有新版本 v0.9.0 可用") || !view.HasText("已略過 v0.9.0") {
		t.Fatalf("skipping the version did not clear the offer: %v", view.Texts())
	}
	waitFor(t, "the skipped version to persist", func() bool {
		return LoadUIPrefs(dir).SkippedUpdate == "0.9.0"
	})

	// (2) Trust reset, approve and reject hit the receiver's trust methods.
	type call struct {
		method string
		fp     string
	}
	calls := make(chan call, 8)
	handler := func(method string, params json.RawMessage) (any, error) {
		var body struct {
			Fingerprint string `json:"fingerprint"`
		}
		if len(params) > 0 {
			_ = json.Unmarshal(params, &body)
		}
		calls <- call{method, body.Fingerprint}
		return map[string]bool{"ok": true}, nil
	}
	waitCall := func(what string) call {
		t.Helper()
		select {
		case c := <-calls:
			return c
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
			return call{}
		}
	}

	dir2 := t.TempDir()
	a2 := newMirrPaneApp(dir2, &stillPicture{}, false)
	t.Cleanup(a2.shutdown)
	drain2 := queueTestUI(a2)
	a2.audioSynced = true
	useFakeReceiver(a2.sidecar, newFakeReceiver(t, handler))
	a2.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a2.openSettings()
	view2 := ui.NewTester(a2.view, 1280, 800)
	view2.Frame()
	if err := view2.Click("清除信任裝置"); err != nil {
		t.Fatal(err)
	}
	view2.Frame()
	if a2.settingsConfirm != "reset-trust" || !view2.HasText("確認清除") {
		t.Fatalf("清除信任裝置 did not ask for confirmation: confirm=%q", a2.settingsConfirm)
	}
	if err := view2.Click("確認清除"); err != nil {
		t.Fatal(err)
	}
	if c := waitCall("the trust reset request"); c.method != "trust.reset" {
		t.Fatalf("trust reset called %q", c.method)
	}
	waitFor(t, "the trust reset confirmation toast", func() bool {
		drain2()
		view2.Frame()
		return view2.HasText("已清除所有信任裝置")
	})
	view2.Key(0, ui.KeyEscape)
	view2.Frame()
	if a2.showSettings {
		t.Fatal("Esc did not close the untouched settings dialog")
	}

	// Pending sender: reject and approve carry the fingerprint.
	pst := guardWaitingState()
	pst.Status = "connecting"
	pst.PendingSender = &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77",
		Fingerprint: "a1b2c3d4e5f60718293a4b5c6d7e8f90", AgeSeconds: 3}
	a2.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &pst})
	view2.Frame()
	if !view2.HasText("新裝置配對請求") {
		t.Fatalf("the pending request card is missing: %v", view2.Texts())
	}
	if err := view2.Click("拒絕"); err != nil {
		t.Fatal(err)
	}
	if c := waitCall("the reject request"); c.method != "trust.reject" || c.fp != pst.PendingSender.Fingerprint {
		t.Fatalf("reject request = %+v", c)
	}
	waitFor(t, "the reject confirmation toast", func() bool {
		drain2()
		view2.Frame()
		return view2.HasText("已拒絕連線請求")
	})
	if err := view2.Click("允許連線"); err != nil {
		t.Fatal(err)
	}
	if c := waitCall("the approve request"); c.method != "trust.approve" || c.fp != pst.PendingSender.Fingerprint {
		t.Fatalf("approve request = %+v", c)
	}
	waitFor(t, "the approve confirmation toast", func() bool {
		drain2()
		view2.Frame()
		return view2.HasText("已核准，請在裝置上再次選取接收器")
	})

	// (3) Reset identity removes config.json, restarts the receiver and closes
	// the dialog. A fake sidecar stands in for the receiver process.
	dir3 := t.TempDir()
	fake := installFakeSidecar(t, dir3)
	a3 := newMirrPaneApp(dir3, &stillPicture{}, false)
	t.Cleanup(a3.shutdown)
	drain3 := queueTestUI(a3)
	a3.audioSynced = true
	if err := os.MkdirAll(filepath.Dir(ConfigPath(dir3)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ConfigPath(dir3), []byte(`{"name":"舊身分"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a3.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a3.openSettings()
	view3 := ui.NewTester(a3.view, 1280, 800)
	view3.Frame()
	if err := view3.Click("重設配對身分"); err != nil {
		t.Fatal(err)
	}
	view3.Frame()
	if a3.settingsConfirm != "reset-id" || !view3.HasText("確認重設並重啟") {
		t.Fatalf("重設配對身分 did not ask for confirmation: confirm=%q", a3.settingsConfirm)
	}
	if _, err := os.Stat(ConfigPath(dir3)); err != nil {
		t.Fatalf("merely arming the reset already removed config.json: %v", err)
	}
	if err := view3.Click("確認重設並重啟"); err != nil {
		t.Fatal(err)
	}
	if a3.showSettings {
		t.Fatal("confirming the identity reset did not close settings")
	}
	waitFor(t, "config.json to be removed", func() bool {
		_, err := os.Stat(ConfigPath(dir3))
		return os.IsNotExist(err)
	})
	waitFor(t, "the restart to finish", func() bool {
		drain3()
		view3.Frame()
		return !a3.restarting && view3.HasText("接收器已重設配對身分")
	})
	if n := fake.launchesCount(); n != 1 {
		t.Fatalf("identity reset launched the receiver %d times, want 1", n)
	}
}

// TestShortcutsReferenceAndGlobalShortcuts guards F18: every documented
// global shortcut acts, and the in-app reference lists them all.
func TestShortcutsReferenceAndGlobalShortcuts(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	view.Key(0, ui.KeyF11)
	if !a.fullscreen {
		t.Fatal("F11 did not enter fullscreen")
	}
	view.Key(0, ui.KeyF11)
	if a.fullscreen {
		t.Fatal("F11 did not leave fullscreen")
	}

	view.Key(ui.Ctrl, ui.KeyT)
	view.Frame()
	if !a.alwaysOnTop || !view.HasText("視窗已置頂") {
		t.Fatalf("Ctrl+T did not pin the window: %v", view.Texts())
	}
	view.Key(ui.Ctrl, ui.KeyT)
	view.Frame()
	if a.alwaysOnTop || !view.HasText("已取消視窗置頂") {
		t.Fatalf("Ctrl+T did not unpin the window: %v", view.Texts())
	}

	view.Key(ui.Ctrl, ui.KeyL)
	view.Frame()
	if !a.showLogs {
		t.Fatal("Ctrl+L did not open the logs")
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.showLogs {
		t.Fatal("Esc did not close the logs")
	}

	for _, chord := range []struct {
		name string
		mods ui.Modifiers
		key  ui.Key
	}{
		{"Ctrl+,", ui.Ctrl, ui.KeyComma},
		{"Ctrl+K", ui.Ctrl, ui.KeyK},
	} {
		view.Key(chord.mods, chord.key)
		view.Frame()
		if !a.showSettings {
			t.Fatalf("%s did not open settings", chord.name)
		}
		view.Key(0, ui.KeyEscape)
		view.Frame()
		if a.showSettings {
			t.Fatal("Esc did not close the untouched settings")
		}
	}

	view.Key(ui.Shift, ui.KeySlash)
	view.Frame()
	if !a.showShortcuts {
		t.Fatal("Shift+/ did not open the shortcuts reference")
	}
	for _, want := range []string{
		"F1 / ?", "F10", "F11", "Esc", "Ctrl+T", "Ctrl+K / Ctrl+,", "Ctrl+L",
		"Ctrl+S", "Ctrl+D", "Ctrl+O", "R", "H", "Z", "M", "I",
		"方向鍵 / Enter / Tab / Backspace / Delete",
	} {
		if !view.HasText(want) {
			t.Errorf("the shortcuts reference does not list %q: %v", want, view.Texts())
		}
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.showShortcuts {
		t.Fatal("Esc did not close the shortcuts reference")
	}

	// Live video: the picture, sound and telemetry keys.
	live, lview := liveTestApp(t)
	drainLive := queueTestUI(live)
	live.barVisible = true
	live.prefs.BarHideSeconds = 0
	lview.Frame()
	lview.Key(0, ui.KeyZ)
	if !live.prefs.FillViewport {
		t.Fatal("Z did not toggle fill")
	}
	lview.Key(0, ui.KeyH)
	if !live.prefs.FlipHorizontal {
		t.Fatal("H did not toggle the horizontal flip")
	}
	lview.Key(0, ui.KeyR)
	if live.quarterTurns != 1 {
		t.Fatalf("R turned the picture %d quarter turns", live.quarterTurns)
	}
	lview.Key(0, ui.KeyI)
	if !live.prefs.ShowHud {
		t.Fatal("I did not toggle the HUD")
	}
	lview.Key(0, ui.KeyF10)
	lview.Frame()
	if !lview.Focused("靜音 (M)") {
		t.Fatalf("F10 did not focus the live bar: %v", lview.AccessAll())
	}
	lview.Key(0, ui.KeyM)
	if !live.prefs.Muted {
		t.Fatal("M did not mute")
	}
	lview.Key(ui.Ctrl, ui.KeyS)
	waitFor(t, "Ctrl+S to attempt a snapshot", func() bool {
		drainLive()
		lview.Frame()
		for _, s := range lview.Texts() {
			if strings.Contains(s, "截圖失敗") {
				return true
			}
		}
		return false
	})
	lview.Key(ui.Ctrl, ui.KeyD)
	lview.Frame()
	if !lview.HasText("預覽模式使用模擬訊號") {
		t.Fatalf("Ctrl+D did not run disconnect: %v", lview.Texts())
	}
}

// TestAndroidKeyboardForwardingAndDoubleClick guards F41: the Android
// keyboard and pointer promises of the guide — Esc is Back, editing and
// navigation keys reach the phone while the bar is unfocused, double-click
// does not leave fullscreen (it would tap the phone twice) and F11 still does.
func TestAndroidKeyboardForwardingAndDoubleClick(t *testing.T) {
	handler, log := recordingAndroidHandler(t)
	a := androidRecordingApp(t, handler, true, false)
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	view.Key(0, ui.KeyEscape)
	waitFor(t, "Esc to reach the phone as Back", func() bool {
		return len(log.list()) == 1
	})
	if got := log.list()[0]; got.Kind != "back" {
		t.Fatalf("Esc forwarded %+v, want back", got)
	}

	keys := []struct {
		key  ui.Key
		code int
	}{
		{ui.KeyLeft, 21}, {ui.KeyRight, 22}, {ui.KeyUp, 19}, {ui.KeyDown, 20},
		{ui.KeyTab, 61}, {ui.KeyEnter, 66}, {ui.KeyBackspace, 67}, {ui.KeyDelete, 112},
	}
	for _, k := range keys {
		view.Key(0, k.key)
	}
	waitFor(t, "the navigation and editing keys to reach the phone", func() bool {
		return len(log.list()) == 1+2*len(keys)
	})
	got := log.list()[1:]
	for i, k := range keys {
		down, up := got[2*i], got[2*i+1]
		if down.Kind != "key" || down.Action != "down" || down.Keycode != k.code ||
			up.Kind != "key" || up.Action != "up" || up.Keycode != k.code {
			t.Fatalf("key %d forwarded %+v / %+v, want keycode %d down/up", i, down, up, k.code)
		}
	}
	before := len(log.list())

	// With the bar focused (F10), Tab moves through its controls instead of
	// typing into the phone.
	view.Key(0, ui.KeyF10)
	view.Frame()
	if !view.Focused("靜音 (M)") {
		t.Fatalf("F10 did not focus the Android bar: %v", view.AccessAll())
	}
	view.Key(0, ui.KeyTab)
	view.Frame()
	// An open display menu holds the focus on its first item: Tab closes the
	// menu and returns to its trigger, still without reaching the phone.
	if err := view.Click("畫面調整"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !a.displayMenuOpen {
		t.Fatal("the display menu did not open")
	}
	view.Key(0, ui.KeyTab)
	view.Frame()
	if a.displayMenuOpen {
		t.Fatal("Tab did not close the display menu")
	}
	view.Key(0, ui.KeyTab)
	view.Frame()
	time.Sleep(150 * time.Millisecond)
	if after := len(log.list()); after != before {
		t.Fatalf("Tab while the bar or a menu held focus forwarded %d key events: %+v", after-before, log.list()[before:])
	}

	// Double-clicking the Android picture is two taps, not fullscreen; F11
	// remains the way to fullscreen.
	a.fullscreen = false
	view.Move(450, 300)
	view.ClickAt(450, 300)
	view.ClickAt(450, 300)
	view.Frame()
	if a.fullscreen {
		t.Fatal("double-clicking the Android picture entered fullscreen")
	}
	waitFor(t, "the two taps to reach the phone", func() bool {
		return len(log.list()) == before+4
	})
	taps := log.list()[before:]
	for i, want := range []string{"down", "up", "down", "up"} {
		if taps[i].Kind != "touch" || taps[i].Action != want {
			t.Fatalf("tap %d forwarded %+v, want touch %s", i, taps[i], want)
		}
	}
	view.Key(0, ui.KeyF11)
	if !a.fullscreen {
		t.Fatal("F11 did not enter fullscreen on Android")
	}
}

// TestHudGeometryAndMenuAvoidance guards F43 and F28: bottom-corner HUD cards
// sit 14 DIP from the window edge whatever their content height, and an open
// menu never covers the HUD (the top-right HUD steps below the display menu,
// or stands down when the window is too short; the compact More popover makes
// the other corners stand down).
func TestHudGeometryAndMenuAvoidance(t *testing.T) {
	hudApp := func(t *testing.T, corner string, w, h int) (*mirrpaneApp, *ui.Tester) {
		t.Helper()
		a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
		t.Cleanup(a.shutdown)
		st := guardLiveState()
		a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
		a.prefs.ShowHud = true
		a.prefs.HudCorner = corner
		a.barVisible = true
		a.prefs.BarHideSeconds = 0
		view := ui.NewTester(a.view, w, h)
		view.Frame()
		return a, view
	}
	nonBlack := func(c color.RGBA) bool { return c.R > 12 || c.G > 12 || c.B > 12 }
	// bottomGap scans up the column x and returns how many DIPs separate the
	// bottom-most drawn pixel from the window's bottom edge.
	bottomGap := func(img *image.RGBA, x, h int) int {
		for y := h - 1; y >= 0; y-- {
			if nonBlack(img.RGBAAt(x, y)) {
				return h - 1 - y
			}
		}
		return -1
	}

	for _, tc := range []struct {
		corner string
		w, h   int
	}{
		{"bottomLeft", 1280, 800}, {"bottomRight", 1280, 800},
		{"bottomLeft", 640, 420}, {"bottomRight", 640, 420},
	} {
		_, view := hudApp(t, tc.corner, tc.w, tc.h)
		x := 114
		if tc.corner == "bottomRight" {
			x = tc.w - 114
		}
		if gap := bottomGap(view.Image(), x, tc.h); gap < 13 || gap > 15 {
			t.Errorf("%s at %dx%d: HUD bottom is %d DIP from the edge, want 14", tc.corner, tc.w, tc.h, gap)
		}
	}

	// topRight: the open display menu owns the corner; the HUD steps below it.
	{
		a, view := hudApp(t, "topRight", 1280, 800)
		a.displayMenuOpen = true
		view.Frame()
		last, ok := view.AccessByRole(ui.RoleMenuItemCheckBox, "效能 HUD")
		if !ok {
			t.Fatalf("the display menu did not build: %v", view.Texts())
		}
		menuBottom := last.Bounds.Y + last.Bounds.H
		img := view.Image()
		hudTop := -1
		for y := 0; y < 800; y++ {
			if nonBlack(img.RGBAAt(1280-14-144, y)) {
				hudTop = y
				break
			}
		}
		if !view.HasText("解碼延遲") || hudTop < 0 {
			t.Fatalf("the top-right HUD did not step below the menu: hasHUD=%v top=%d", view.HasText("解碼延遲"), hudTop)
		}
		if float32(hudTop) < menuBottom {
			t.Fatalf("the top-right HUD at y=%d overlaps the menu ending at %.1f", hudTop, menuBottom)
		}
	}

	// Too short for both: the top-right HUD stands down while the menu is open.
	{
		a, view := hudApp(t, "topRight", 640, 420)
		if !view.HasText("解碼延遲") {
			t.Fatal("precondition: the top-right HUD is missing before the menu opens")
		}
		a.displayMenuOpen = true
		view.Frame()
		if view.HasText("解碼延遲") {
			t.Fatal("the top-right HUD stayed up under the display menu in a 640x420 window")
		}
		a.displayMenuOpen = false
		a.moreMenuOpen = true
		view.Frame()
		if view.HasText("解碼延遲") {
			t.Fatal("the top-right HUD stayed up under the More menu in a 640x420 window")
		}
	}

	// Compact More popover over a bottom or left HUD: the HUD stands down.
	for _, corner := range []string{"bottomLeft", "topLeft"} {
		a, view := hudApp(t, corner, 640, 420)
		if !view.HasText("解碼延遲") {
			t.Fatalf("precondition: the %s HUD is missing before the More menu opens", corner)
		}
		a.moreMenuOpen = true
		view.Frame()
		if view.HasText("解碼延遲") {
			t.Fatalf("the %s HUD stayed up under the compact More menu", corner)
		}
		a.moreMenuOpen = false
		view.Frame()
		if !view.HasText("解碼延遲") {
			t.Fatalf("the %s HUD did not come back after the More menu closed", corner)
		}
	}
}
