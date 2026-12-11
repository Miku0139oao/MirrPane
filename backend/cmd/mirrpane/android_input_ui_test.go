package main

import (
	"image"
	"testing"
	"time"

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

	// The compact bar folds the navigation controls; the wake action must be
	// wired there, not merely painted.
	if err := view.Click("更多"); err != nil {
		t.Fatalf("the compact toolbar lost its More button: %v", err)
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

// The Android capsule's five navigation controls need ~940 DIP; below that
// they fold into More so the meta line keeps its full text. Before the fold
// threshold was raised, the dedicated screen-off button squeezed the "· 熄屏"
// tag out of the 860–940 band's meta line.
func TestAndroidBarFoldsNavBelow940(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.barVisible = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9 Pro XL"
	st.Width, st.Height = 1080, 2400
	st.FPS = 60
	st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9 Pro XL",
		Width: 1080, Height: 2400, Audio: true, DisplayOff: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})

	meta := "1080x2400 · 60 fps · Android · 熄屏"
	view := ui.NewTester(a.view, 939, 540)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "點亮手機螢幕 (Ctrl+O)"); ok {
		t.Fatal("the capsule kept the screen-off button below 940 DIP")
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "更多"); !ok {
		t.Fatalf("the compact Android capsule lost its More button: %v", view.Texts())
	}
	compactRect, ok := view.Find(meta)
	if !ok {
		t.Fatalf("the meta line lost the screen-off tag: %v", view.Texts())
	}

	view.SetSize(1280, 800)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "點亮手機螢幕 (Ctrl+O)"); !ok {
		t.Fatalf("the wide capsule lost its screen-off button: %v", view.Texts())
	}
	wideRect, ok := view.Find(meta)
	if !ok {
		t.Fatalf("the wide meta line lost the screen-off tag: %v", view.Texts())
	}
	// The wide capsule has room to spare, so its width is the line's natural
	// width; the folded layout must not lay the tag out any narrower.
	if compactRect.W < wideRect.W-1 {
		t.Fatalf("the meta line squeezes the screen-off tag below 940 DIP: %.1f DIP compact vs %.1f DIP natural",
			compactRect.W, wideRect.W)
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
