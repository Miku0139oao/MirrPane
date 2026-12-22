package main

import (
	"image"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// hideBarTestApp returns a live AirPlay demo app at 900×540 with the toolbar
// shown and auto-hide off, so the bar only leaves or returns through the
// explicit hide and reveal gestures under test.
func hideBarTestApp(t *testing.T) (*mirrpaneApp, *ui.Tester) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	a := newMirrPaneApp(t.TempDir(), &stillPicture{img}, true)
	t.Cleanup(a.shutdown)
	a.prefs.BarHideSeconds = 0
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Status: "live"}})
	view := ui.NewTester(a.view, 900, 540)
	view.Frame()
	return a, view
}

// The toolbar's hide button hides it in one click even when auto-hide is off.
// A manually hidden bar stays hidden while the pointer moves over the picture;
// it returns at the top edge of the window, on the B shortcut, on a click of
// the AirPlay picture, and on F10 (which also focuses its first control).
func TestToolbarHideButtonAndRevealGestures(t *testing.T) {
	a, view := hideBarTestApp(t)
	if _, ok := view.AccessByRole(ui.RoleButton, "隱藏工具列 (B)"); !ok {
		t.Fatalf("live toolbar lost its hide button: %v", view.Texts())
	}
	if err := view.Click("隱藏工具列 (B)"); err != nil {
		t.Fatalf("clicking the hide button: %v", err)
	}
	view.Frame()
	if a.barVisible || !a.barLocked {
		t.Fatalf("after hiding: barVisible=%v barLocked=%v, want hidden and locked", a.barVisible, a.barLocked)
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "靜音 (M)"); ok {
		t.Fatalf("toolbar still on screen after hiding: %v", view.Texts())
	}

	// Ordinary pointer movement over the picture must not bring it back.
	view.Move(450, 300)
	view.Frame()
	if a.barVisible {
		t.Fatal("pointer movement revealed a manually hidden toolbar")
	}

	// Reaching the top edge of the window reveals it.
	view.Move(450, 20)
	view.Frame()
	if !a.barVisible || a.barLocked {
		t.Fatalf("top-edge hover: barVisible=%v barLocked=%v, want shown", a.barVisible, a.barLocked)
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "靜音 (M)"); !ok {
		t.Fatalf("toolbar missing after top-edge hover: %v", view.Texts())
	}

	// B toggles: hides, then shows again.
	view.Move(450, 300)
	view.Frame()
	view.Key(0, ui.KeyB)
	view.Frame()
	if a.barVisible || !a.barLocked {
		t.Fatalf("B did not hide the toolbar: barVisible=%v barLocked=%v", a.barVisible, a.barLocked)
	}
	view.Key(0, ui.KeyB)
	view.Frame()
	if !a.barVisible || a.barLocked {
		t.Fatalf("B did not show the toolbar again: barVisible=%v barLocked=%v", a.barVisible, a.barLocked)
	}

	// A click on the AirPlay picture reveals a hidden toolbar.
	a.hideLiveBar()
	view.Frame()
	view.ClickAt(450, 300)
	view.Frame()
	if !a.barVisible || a.barLocked {
		t.Fatalf("clicking the picture: barVisible=%v barLocked=%v, want shown", a.barVisible, a.barLocked)
	}

	// F10 reveals a hidden toolbar and focuses its first control.
	a.hideLiveBar()
	view.Frame()
	view.Key(0, ui.KeyF10)
	view.Frame()
	if !a.barVisible || a.barLocked {
		t.Fatalf("F10: barVisible=%v barLocked=%v, want shown", a.barVisible, a.barLocked)
	}
	if !view.Focused("靜音 (M)") {
		t.Fatalf("F10 did not focus the toolbar's first control: %v", view.AccessAll())
	}
}

// On Android the pointer is the phone's finger: a hidden toolbar ignores both
// hovering and tapping the picture (the tap belongs to the phone) and only
// comes back at the top edge, on B or on F10. A drag that ends at the top edge
// does not reveal it either.
func TestToolbarHideOnAndroidLeavesTouchesToThePhone(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.prefs.BarHideSeconds = 0
	base := recordTestBase()
	a.applySnapshot(recordSnap(base, &RecordingState{}))
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	if err := view.Click("隱藏工具列 (B)"); err != nil {
		t.Fatalf("clicking the hide button: %v", err)
	}
	view.Frame()
	if a.barVisible || !a.barLocked {
		t.Fatalf("after hiding: barVisible=%v barLocked=%v", a.barVisible, a.barLocked)
	}
	view.Move(600, 400)
	view.Frame()
	if a.barVisible {
		t.Fatal("hovering the Android picture revealed a manually hidden toolbar")
	}
	view.ClickAt(600, 400)
	view.Frame()
	if a.barVisible {
		t.Fatal("tapping the Android picture revealed a manually hidden toolbar")
	}

	// Dragging on the phone from the picture up to the top edge must not pop
	// the toolbar up mid-drag.
	view.Press(600, 400)
	view.Move(600, 20)
	view.Frame()
	if a.barVisible {
		t.Fatal("an Android drag reaching the top edge revealed the toolbar")
	}
	view.Release(600, 20)
	view.Frame()
	if a.barVisible {
		t.Fatal("releasing the Android drag revealed the toolbar")
	}

	// Hovering the top edge (no button held) reveals it.
	view.Move(600, 10)
	view.Frame()
	if !a.barVisible || a.barLocked {
		t.Fatalf("top-edge hover on Android: barVisible=%v barLocked=%v", a.barVisible, a.barLocked)
	}
}

// Auto-hide is unchanged: a bar hidden by the timer (not manually) still
// returns on any pointer movement.
func TestToolbarAutoHideStillRevealsOnPointerMove(t *testing.T) {
	a, view := liveTestApp(t)
	a.prefs.BarHideSeconds = 2
	a.barVisible = false
	a.barLocked = false
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "靜音 (M)"); ok {
		t.Fatal("auto-hidden toolbar was still drawn")
	}
	view.Move(450, 300)
	view.Frame()
	if !a.barVisible {
		t.Fatal("pointer movement did not reveal the auto-hidden toolbar")
	}
}

// Hiding the toolbar does not outlive its session: the next live session
// starts with the bar visible again.
func TestToolbarHideResetsOnNextSession(t *testing.T) {
	a, view := hideBarTestApp(t)
	a.hideLiveBar()
	view.Frame()
	if a.barVisible {
		t.Fatal("toolbar still visible after hiding")
	}
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &ReceiverState{Status: "idle"}})
	view.Frame()
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Status: "live"}})
	view.Frame()
	if !a.barVisible || a.barLocked {
		t.Fatalf("next session: barVisible=%v barLocked=%v, want the bar back", a.barVisible, a.barLocked)
	}
}

// Choosing 不隱藏 in the settings brings a manually hidden toolbar back at
// once, so the setting never appears to do nothing.
func TestToolbarNoAutoHideSettingRevealsHiddenBar(t *testing.T) {
	a, view := hideBarTestApp(t)
	a.prefs.BarHideSeconds = 2
	a.hideLiveBar()
	view.Frame()
	a.openSettings()
	a.settingsTab = 2
	view.Frame()
	// The picture tab scrolls at 540 DIP window height; bring the toolbar
	// controls into view before clicking.
	view.Scroll(450, 270, 0, 400)
	view.Advance(300 * time.Millisecond)
	view.Frame()
	if err := view.Click("不隱藏"); err != nil {
		t.Fatalf("settings lost the 工具列自動隱藏 control: %v", err)
	}
	if a.prefs.BarHideSeconds != 0 {
		t.Fatalf("BarHideSeconds = %d, want 0", a.prefs.BarHideSeconds)
	}
	if !a.barVisible || a.barLocked {
		t.Fatalf("choosing 不隱藏 left the bar hidden: barVisible=%v barLocked=%v", a.barVisible, a.barLocked)
	}
}

// The auto-hide timer runs on the frame clock, not the wall clock: a first
// frame that takes longer than the hide delay to build (a loaded CI runner)
// must not hide a toolbar the user has not seen yet, and the bar still leaves
// once the frame clock passes the delay.
func TestToolbarSurvivesSlowFirstFrame(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	a := newMirrPaneApp(t.TempDir(), &stillPicture{img}, true)
	t.Cleanup(a.shutdown)
	a.prefs.BarHideSeconds = 1
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Status: "live"}})
	builds := 0
	view := ui.NewTester(func(c *ui.Context) {
		builds++
		if builds == 1 {
			// Wall time passes while the tester's clock stands still.
			time.Sleep(1200 * time.Millisecond)
		}
		a.view(c)
	}, 900, 540)
	view.Frame()
	if !a.barVisible {
		t.Fatal("the toolbar hid during a slow first frame")
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "靜音 (M)"); !ok {
		t.Fatalf("toolbar missing after a slow first frame: %v", view.Texts())
	}
	view.Advance(1100 * time.Millisecond)
	view.Frame()
	if a.barVisible {
		t.Fatal("the toolbar did not auto-hide after the delay on the frame clock")
	}
}
