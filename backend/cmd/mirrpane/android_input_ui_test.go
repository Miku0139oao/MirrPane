package main

import (
	"image"
	"testing"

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
