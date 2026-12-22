package main

import (
	"image"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// The screens the target-size and rest guards measure. Setups mirror the
// preview renders in preview_render_test.go; the live video surface keeps
// repainting by design, so live screens are measured for targets only, and a
// phase with its own spinner never stands still, so noRest skips those in the
// rest guard.
type guardScreen struct {
	name   string
	w, h   int
	live   bool // live video keeps asking for frames on purpose
	noRest bool // the phase itself animates (spinner), never at rest
	dark   bool
	setup  func(t *testing.T, a *mirrpaneApp)
}

func guardWaitingState() ReceiverState {
	st := defaultReceiverState()
	st.Status = "idle"
	st.Name = "鏡屏"
	st.IP, st.Port = "192.168.1.42", 7000
	st.TargetWidth, st.TargetHeight, st.MaxFPS = 2560, 1440, 60
	st.Decoder = "D3D11VA"
	st.Version = "220.68"
	st.ObsURL = "http://127.0.0.1:47821/live.flv"
	return st
}

func guardLiveState() ReceiverState {
	st := guardWaitingState()
	st.Status = "live"
	st.ObsClients = 1
	st.Sender = "Miku 的 iPhone"
	st.Width, st.Height = 2560, 1178
	st.FPS = 59.8
	return st
}

func guardScreens() []guardScreen {
	waiting := func(a *mirrpaneApp) {
		st := guardWaitingState()
		a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	}
	live := func(a *mirrpaneApp) {
		st := guardLiveState()
		a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	}
	androidLive := func(a *mirrpaneApp) {
		st := guardLiveState()
		st.Status = "live"
		st.Source = "android"
		st.Sender = "Pixel 9"
		st.Width, st.Height = 1080, 2400
		st.FPS = 60
		st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9",
			Width: 1080, Height: 2400, Audio: false, DisplayOff: true}
		a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	}
	settings := func(tab int) func(t *testing.T, a *mirrpaneApp) {
		return func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.openSettings()
			a.settingsTab = tab
		}
	}
	return []guardScreen{
		{name: "waiting-wide", w: 1000, h: 700, setup: func(t *testing.T, a *mirrpaneApp) { waiting(a) }},
		{name: "waiting-mid", w: 960, h: 640, setup: func(t *testing.T, a *mirrpaneApp) { waiting(a) }},
		{name: "waiting-narrow", w: 900, h: 620, setup: func(t *testing.T, a *mirrpaneApp) { waiting(a) }},
		{name: "waiting-compact", w: 640, h: 420, setup: func(t *testing.T, a *mirrpaneApp) { waiting(a) }},
		{name: "waiting-pending", w: 1000, h: 700, setup: func(t *testing.T, a *mirrpaneApp) {
			st := guardWaitingState()
			st.PendingSender = &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77",
				Fingerprint: "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90", AgeSeconds: 14}
			a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &st})
		}},
		{name: "booting", w: 1000, h: 700, noRest: true, setup: func(t *testing.T, a *mirrpaneApp) {
			a.applySnapshot(Snapshot{Phase: PhaseBooting, Message: "正在初始化 FFmpeg 執行環境…"})
		}},
		{name: "connecting", w: 1000, h: 700, noRest: true, setup: func(t *testing.T, a *mirrpaneApp) {
			st := guardLiveState()
			st.Status = "connecting"
			st.Reason = "配對與金鑰交換中"
			a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &st})
		}},
		{name: "failed", w: 1000, h: 700, setup: func(t *testing.T, a *mirrpaneApp) {
			a.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "接收器無法啟動：連接埠 7000 已被其他程式使用"})
		}},
		{name: "settings-general", w: 1280, h: 800, setup: settings(0)},
		{name: "settings-graphics", w: 1280, h: 800, setup: settings(1)},
		{name: "settings-picture", w: 1280, h: 800, setup: settings(2)},
		{name: "settings-audio", w: 1280, h: 800, setup: settings(3)},
		{name: "settings-narrow", w: 900, h: 620, setup: settings(0)},
		{name: "settings-compact-general", w: 640, h: 420, setup: settings(0)},
		{name: "settings-compact-graphics", w: 640, h: 420, setup: settings(1)},
		{name: "settings-compact-picture", w: 640, h: 420, setup: settings(2)},
		{name: "settings-compact-audio", w: 640, h: 420, setup: settings(3)},
		{name: "settings-dark", w: 1280, h: 800, dark: true, setup: settings(2)},
		{name: "logs", w: 1280, h: 800, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.showLogs = true
		}},
		// The Android dialog re-lists devices every 2 s while it is open, so its
		// screens are deliberately not at rest.
		{name: "android-modal", w: 1280, h: 800, noRest: true, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.showAndroid = true
			a.androidDevices = []AndroidDevice{
				{Serial: "R58M12345", State: "device", Model: "Pixel 9"},
				{Serial: "192.168.1.50:5555", State: "unauthorized", Model: "Galaxy S25"},
				{Serial: "emulator-5554", State: "offline", Model: "Pixel_7_API_34"},
			}
			a.androidMdns = []AndroidMdnsService{
				{Name: "adb-1", Type: mdnsPairingType, Address: "192.168.1.50:37235"},
				{Name: "adb-2", Type: mdnsConnectType, Address: "192.168.1.60:5555"},
			}
		}},
		{name: "android-modal-connect", w: 1280, h: 800, noRest: true, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.showAndroid = true
			a.androidWirelessTab = 1
			a.androidMdns = []AndroidMdnsService{
				{Name: "adb-2", Type: mdnsConnectType, Address: "192.168.1.60:5555"},
			}
		}},
		{name: "android-error", w: 1280, h: 800, noRest: true, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.showAndroid = true
			a.androidErr = "找不到 adb.exe：請安裝 Android Platform Tools"
		}},
		{name: "settings-confirm", w: 1280, h: 800, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.openSettings()
			a.settingsConfirm = "reset-id"
		}},
		{name: "shortcuts-wide", w: 1280, h: 800, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.openShortcuts()
		}},
		{name: "shortcuts-compact", w: 640, h: 420, setup: func(t *testing.T, a *mirrpaneApp) {
			waiting(a)
			a.openShortcuts()
		}},
		{name: "waiting-dark", w: 1000, h: 700, dark: true, setup: func(t *testing.T, a *mirrpaneApp) { waiting(a) }},
		{name: "live-wide", w: 1280, h: 800, live: true, setup: func(t *testing.T, a *mirrpaneApp) { live(a) }},
		{name: "live-mid", w: 960, h: 640, live: true, setup: func(t *testing.T, a *mirrpaneApp) { live(a) }},
		{name: "live-compact", w: 640, h: 420, live: true, setup: func(t *testing.T, a *mirrpaneApp) { live(a) }},
		{name: "live-compact-more", w: 640, h: 420, live: true, setup: func(t *testing.T, a *mirrpaneApp) {
			live(a)
			a.moreMenuOpen = true
		}},
		{name: "live-display-menu", w: 1280, h: 800, live: true, setup: func(t *testing.T, a *mirrpaneApp) {
			live(a)
			a.displayMenuOpen = true
		}},
		// Android live: the wide capsule with its five navigation buttons, the
		// narrow capsule that folds them into More (900 DIP: Pixel 9 and both
		// status tags fit the narrow layout, not the wide one) and the compact
		// capsule with its More popover open.
		{name: "android-live-wide", w: 1280, h: 800, live: true, setup: func(t *testing.T, a *mirrpaneApp) { androidLive(a) }},
		{name: "android-live-narrow", w: 900, h: 540, live: true, setup: func(t *testing.T, a *mirrpaneApp) { androidLive(a) }},
		{name: "android-live-compact-more", w: 640, h: 420, live: true, setup: func(t *testing.T, a *mirrpaneApp) {
			androidLive(a)
			a.moreMenuOpen = true
		}},
		{name: "live-audio", w: 1280, h: 800, setup: func(t *testing.T, a *mirrpaneApp) {
			st := guardLiveState()
			st.Reason = "audio"
			st.NowPlaying = demoNowPlaying()
			a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
			a.nowArtwork = demoCover(t)
		}},
		{name: "live-audio-hud", w: 1280, h: 800, setup: func(t *testing.T, a *mirrpaneApp) {
			st := guardLiveState()
			st.Reason = "audio"
			st.NowPlaying = demoNowPlaying()
			a.prefs.ShowHud = true
			a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
			a.nowArtwork = demoCover(t)
		}},
		{name: "toast-action", w: 1280, h: 800, live: true, setup: func(t *testing.T, a *mirrpaneApp) {
			live(a)
			a.pendingToastAction = &toastAction{msg: "已儲存截圖：snap.png", label: "開啟資料夾", folder: "C:\\temp"}
		}},
		{name: "interrupted", w: 1280, h: 800, setup: func(t *testing.T, a *mirrpaneApp) {
			st := guardLiveState()
			st.Status = "interrupted"
			st.Reason = "等待傳送端恢復串流或重新連線…"
			a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &st})
		}},
	}
}

// interactiveRoles are the roles a pointer or the keyboard can operate: the
// skill's 28 DIP rule covers every one of them. Text fields and pop-up
// buttons are interactive too even though they are not buttons.
var interactiveRoles = map[ui.Role]bool{
	ui.RoleButton: true, ui.RoleToggleButton: true, ui.RoleMenuButton: true,
	ui.RoleMenuItem: true, ui.RoleMenuItemCheckBox: true, ui.RoleCheckBox: true,
	ui.RoleLink: true, ui.RoleRadio: true,
	ui.RoleSwitch: true, ui.RoleTextField: true, ui.RolePopUpButton: true,
	ui.RoleDisclosure: true, ui.RoleSlider: true, ui.RoleTab: true,
}

// screenTester builds one guard screen and counts view builds. The live
// toolbar's auto-hide timer is disabled so a rest screen stays still long
// enough to be measured, and a dark screen restores the light palette after
// the test so the package-level appearance does not leak into shuffled tests.
func screenTester(t *testing.T, sc guardScreen) (*ui.Tester, *int) {
	t.Helper()
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.demo = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	sc.setup(t, a)
	if sc.dark {
		a.applyAppearance(true)
		t.Cleanup(useLightPalette)
	}
	a.barLastMove = time.Now()
	builds := 0
	view := ui.NewTester(func(c *ui.Context) {
		builds++
		a.view(c)
	}, sc.w, sc.h)
	view.Frame()
	view.Advance(400 * time.Millisecond)
	view.Frame()
	return view, &builds
}

// TestInteractiveTargetsAreAtLeast28 is the smallTargets guard: every
// control the pointer or keyboard can operate is at least 28x28 DIP on the
// representative screens (offscreen and fully clipped ones excepted), and
// every one carries an accessible name. Controls inside a scroll body are
// measured with the body at its top and at its bottom, keeping the larger
// of the two, so a row split by the viewport edge is not misread as small.
// Custom toast action buttons through mirrpaneToastViewport are covered too.
func TestInteractiveTargetsAreAtLeast28(t *testing.T) {
	for _, sc := range guardScreens() {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			view, _ := screenTester(t, sc)
			type key struct {
				role ui.Role
				name string
			}
			seen := map[key]ui.Rect{}
			nameless := map[key]bool{}
			unfocusable := map[key]bool{}
			measure := func() {
				for _, el := range view.AccessAll() {
					if !interactiveRoles[el.Role] {
						continue
					}
					if el.Offscreen || el.Bounds.W == 0 || el.Bounds.H == 0 {
						continue
					}
					k := key{el.Role, el.Name}
					if el.Name == "" {
						nameless[k] = true
					}
					// Everything the pointer can operate must take the keyboard
					// focus too; disabled controls take neither.
					if !el.Disabled && !el.Focusable {
						unfocusable[k] = true
					}
					r := seen[k]
					if el.Bounds.W > r.W {
						r.W = el.Bounds.W
					}
					if el.Bounds.H > r.H {
						r.H = el.Bounds.H
					}
					seen[k] = r
				}
			}
			measure()
			// Sweep any scroll body in 100 DIP steps so rows in the middle of a
			// short viewport are seen whole instead of split at the viewport
			// edge, then at the body's end so a deep body's bottom rows are
			// measured too.
			for range 8 {
				view.Scroll(float32(sc.w)/2, float32(sc.h)/2, 0, 100)
				view.Advance(300 * time.Millisecond)
				view.Frame()
				measure()
			}
			view.Scroll(float32(sc.w)/2, float32(sc.h)/2, 0, 8000)
			view.Advance(300 * time.Millisecond)
			view.Frame()
			measure()
			for k, r := range seen {
				if r.W < 28 || r.H < 28 {
					t.Errorf("%v %q is %.1fx%.1f, under 28x28", k.role, k.name, r.W, r.H)
				}
				if nameless[k] {
					t.Errorf("a %v has no accessible name", k.role)
				}
				if unfocusable[k] {
					t.Errorf("%v %q cannot take the keyboard focus", k.role, k.name)
				}
			}
		})
	}
}

// TestIdleScreensRestWithoutFrames is the rest guard: once an idle screen
// has settled, nothing moves, no frame is requested, and no pending timer
// rebuilds the view. The live video surface repaints at the sender's rate by
// design and spinner phases animate on purpose, so those screens are
// excluded.
func TestIdleScreensRestWithoutFrames(t *testing.T) {
	for _, sc := range guardScreens() {
		if sc.live || sc.noRest {
			continue
		}
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			view, builds := screenTester(t, sc)
			view.Advance(2500 * time.Millisecond)
			view.Frame()
			if view.FramePending() {
				t.Fatal("the screen is still asking for frames at rest")
			}
			// The pixels must hold too: a spinner- or pulse-like animation drawn
			// on the runtime's clock without asking this view for frames would
			// slip past FramePending.
			rest := view.Image()
			// FramePending misses a rebuild scheduled through Context.After:
			// let any such timer fire and require the resting view to hold.
			settled := *builds
			view.Advance(3 * time.Second)
			if *builds != settled {
				t.Fatalf("a scheduled timer rebuilt the resting screen %d times", *builds-settled)
			}
			if view.FramePending() {
				t.Fatal("the screen asks for frames again after its timers")
			}
			view.Frame()
			if !sameFrame(rest, view.Image()) {
				t.Fatal("the resting screen changed pixels over time")
			}
		})
	}
}

// hoverTarget returns the box of the named button on the waiting screen.
func hoverTarget(t *testing.T, view *ui.Tester, name string) ui.Rect {
	t.Helper()
	el, ok := view.AccessByRole(ui.RoleButton, name)
	if !ok {
		t.Fatalf("no button %q: %v", name, view.Texts())
	}
	return el.Bounds
}

// sameFrame reports whether two frames are pixel-identical.
func sameFrame(a, b *image.RGBA) bool {
	if a == nil || b == nil || a.Bounds() != b.Bounds() {
		return false
	}
	pa, pb := a.Pix, b.Pix
	for i := 0; i < len(pa); i++ {
		if pa[i] != pb[i] {
			return false
		}
	}
	return true
}

// TestHoverAndPressFadeThenRest shows the motion contract on the rail: the
// hover wash fades in over several frames instead of snapping, a held
// press keeps a pose animation pending until it settles, and once the
// pointer leaves the screen is pixel-identical to its rest frame and asks
// for no frames.
func TestHoverAndPressFadeThenRest(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.demo = true
	a.barVisible = true
	st := guardWaitingState()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view := ui.NewTester(a.view, 1000, 700)
	view.Frame()
	view.Advance(500 * time.Millisecond)
	view.Frame()
	rest := view.Image()

	row := hoverTarget(t, view, "Android 裝置")
	cx, cy := row.X+row.W/2, row.Y+row.H/2

	view.Move(cx, cy)
	view.Frame()
	if !view.FramePending() {
		t.Fatal("the hover wash did not start a fade")
	}
	view.Advance(40 * time.Millisecond)
	view.Frame()
	mid := view.Image()
	if sameFrame(rest, mid) {
		t.Fatal("the hover fade shows nothing mid-way")
	}
	if !view.FramePending() {
		t.Fatal("the hover fade settled within 40ms; it is not fading")
	}
	view.Advance(200 * time.Millisecond)
	view.Frame()
	if view.FramePending() {
		t.Fatal("the hover fade is still running after 240ms; motion is bounded at 240ms")
	}
	hovered := view.Image()
	if sameFrame(mid, hovered) {
		t.Fatal("the hover fade jumped straight to its end value")
	}

	// A held press keeps the pose animation pending until it settles; the
	// release happens away from the row so no click fires.
	view.Press(cx, cy)
	view.Frame()
	if !view.FramePending() {
		t.Fatal("the press pose did not start an animation")
	}
	view.Advance(100 * time.Millisecond)
	view.Frame()
	if view.FramePending() {
		t.Fatal("the press pose is still running after it should have settled")
	}
	pressed := view.Image()
	if sameFrame(hovered, pressed) {
		t.Fatal("the press pose drew nothing")
	}
	// The 0.98 press pose shrinks the row a couple of DIPs per side: measure
	// the drawn extent along the row's centre line. A runaway scale (say 0.3)
	// would pass a mere "changed" check.
	extent := func(img *image.RGBA, y int) (int, int) {
		bg := img.RGBAAt(int(row.X)-12, y)
		first, last := -1, -1
		for x := int(row.X) - 8; x <= int(row.X+row.W)+8; x++ {
			if img.RGBAAt(x, y) != bg {
				if first < 0 {
					first = x
				}
				last = x
			}
		}
		return first, last
	}
	y := int(cy)
	h0, h1 := extent(hovered, y)
	p0, p1 := extent(pressed, y)
	if h0 < 0 || p0 < 0 {
		t.Fatalf("could not find the row's drawn extent (hovered %d..%d, pressed %d..%d)", h0, h1, p0, p1)
	}
	shrink := (p0 - h0) + (h1 - p1)
	if shrink <= 0 {
		t.Fatalf("the pressed row did not shrink (hovered %d..%d, pressed %d..%d)", h0, h1, p0, p1)
	}
	if width := h1 - h0 + 1; shrink > int(0.06*float32(width))+2 {
		t.Fatalf("the pressed row shrank by %d px of %d, beyond the 2%% pose", shrink, width)
	}
	view.Move(4, 4)
	view.Release(4, 4)
	view.Frame()

	view.Advance(600 * time.Millisecond)
	view.Frame()
	if view.FramePending() {
		t.Fatal("the screen still asks for frames after the pointer left")
	}
	after := view.Image()
	if !sameFrame(rest, after) {
		t.Fatal("the rest frame did not come back pixel-identical after hover")
	}
	if sameFrame(rest, hovered) {
		t.Fatal("the hovered frame matches the rest frame; the fade never showed")
	}
}

// TestCustomSwitchAndSliderShowFocusRing: the switch and slider are drawn by
// the app's own painters, so their focus rings can be dropped without any
// other test noticing. Tabbing to each must change the pixels inside its box.
func TestCustomSwitchAndSliderShowFocusRing(t *testing.T) {
	t.Cleanup(useLightPalette)
	for _, tc := range []struct {
		name  string
		tab   int
		role  ui.Role
		label string
	}{
		{"switch", 0, ui.RoleSwitch, "首次連線需人工核准"},
		{"slider", 2, ui.RoleSlider, "亮度"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
			t.Cleanup(a.shutdown)
			st := guardWaitingState()
			a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
			a.openSettings()
			a.settingsTab = tc.tab
			view := ui.NewTester(a.view, 1280, 800)
			view.Frame()
			view.Advance(400 * time.Millisecond)
			view.Frame()
			before := view.Image()
			el, ok := view.AccessByRole(tc.role, tc.label)
			if !ok {
				t.Fatalf("no %v %q in settings tab %d: %v", tc.role, tc.label, tc.tab, view.AccessAll())
			}
			r := el.Bounds
			reached := false
			for range 40 {
				view.Key(0, ui.KeyTab)
				view.Frame()
				if cur, ok := view.AccessByRole(tc.role, tc.label); ok && cur.Focused {
					reached = true
					break
				}
			}
			if !reached {
				t.Fatalf("Tab never reached the %s", tc.name)
			}
			view.Advance(400 * time.Millisecond)
			view.Frame()
			after := view.Image()
			// Compare pixels inside the control's box, grown 2 DIP for the ring.
			diff := 0
			for y := int(r.Y) - 2; y < int(r.Y+r.H)+2; y++ {
				for x := int(r.X) - 2; x < int(r.X+r.W)+2; x++ {
					if before.RGBAAt(x, y) != after.RGBAAt(x, y) {
						diff++
					}
				}
			}
			if diff == 0 {
				t.Fatalf("focusing the %s changed no pixels inside its %.0fx%.0f box: the focus ring is missing", tc.name, r.W, r.H)
			}
		})
	}
}

// TestMotionDurationsStayWithinBound keeps every shared motion at or under
// 240 ms, the playbook's ceiling: a hover fade slowed past it must fail.
func TestMotionDurationsStayWithinBound(t *testing.T) {
	for name, m := range map[string]ui.Animation{
		"press": pressMotion, "fade": fadeMotion, "quick": quickMotion, "switch": switchMotion,
	} {
		if m.Duration <= 0 || m.Duration > 240*time.Millisecond {
			t.Errorf("%s motion lasts %v, outside (0, 240ms]", name, m.Duration)
		}
	}
}

// TestReducedMotionSkipsFades: with reduced motion the hover goes to its
// end value at once and nothing keeps asking for frames.
func TestReducedMotionSkipsFades(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.demo = true
	a.barVisible = true
	st := guardWaitingState()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view := ui.NewTester(a.view, 1000, 700)
	view.SetPreferences(ui.Preferences{ReduceMotion: true, TextScale: 1})
	view.Frame()
	rest := view.Image()

	row := hoverTarget(t, view, "Android 裝置")
	view.Move(row.X+row.W/2, row.Y+row.H/2)
	view.Frame()
	if view.FramePending() {
		t.Fatal("a reduced-motion hover is still animating")
	}
	if sameFrame(rest, view.Image()) {
		t.Fatal("the reduced-motion hover shows no wash at all")
	}
}
