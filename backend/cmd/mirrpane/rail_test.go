package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func railWaiting(t *testing.T, w, h int) *ui.Tester {
	t.Helper()
	a := newMirrPaneApp(t.TempDir(), nil, true)
	t.Cleanup(a.shutdown)
	st := defaultReceiverState()
	st.Status = "idle"
	st.IP, st.Port = "192.168.1.42", 7000
	st.TargetWidth, st.TargetHeight, st.MaxFPS = 2560, 1440, 60
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view := ui.NewTester(a.view, w, h)
	view.Frame()
	return view
}

// The Console Rail and the three-column guide belong to windows of 920 DIPs
// and wider; narrower windows fall back to the masthead and the one-line
// instruction instead of squeezing the rail.
func TestConsoleRailBreakpoint(t *testing.T) {
	wide := railWaiting(t, 1000, 700)
	if !wide.HasText("端點摘要") || !wide.HasText("連線方式") {
		t.Fatalf("wide waiting screen lost the rail or the guide: %v", wide.Texts())
	}
	if wide.HasText("在 iPhone 控制中心") {
		t.Fatal("wide waiting screen still shows the compact one-liner")
	}

	narrow := railWaiting(t, 900, 620)
	if narrow.HasText("端點摘要") || narrow.HasText("連線方式") {
		t.Fatalf("narrow waiting screen kept the rail layout: %v", narrow.Texts())
	}
	for _, want := range []string{"鏡屏", "在 iPhone 控制中心", "重新廣播", "截圖資料夾"} {
		if !narrow.HasText(want) {
			t.Fatalf("narrow waiting screen lost %q: %v", want, narrow.Texts())
		}
	}
}

// The current input source is a status row, not a button that does nothing.
func TestRailCurrentSourceIsStatusNotButton(t *testing.T) {
	view := railWaiting(t, 1000, 700)
	if !view.HasText("AirPlay 無線鏡像") {
		t.Fatalf("rail lost the current source: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "AirPlay 無線鏡像"); ok {
		t.Fatal("the current source must not be a dead button")
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "Android 裝置"); !ok {
		t.Fatalf("the Android source entry is not reachable as a button: %v", view.Texts())
	}
}

// The endpoint appears once: the rail owns it at wide sizes, the card keeps it
// only when the rail is absent, and both offer the copy button.
func TestEndpointAppearsOnce(t *testing.T) {
	const addr = "192.168.1.42:7000"
	count := func(view *ui.Tester) int {
		n := 0
		for _, s := range view.Texts() {
			if s == addr {
				n++
			}
		}
		return n
	}

	wide := railWaiting(t, 1000, 700)
	if got := count(wide); got != 1 {
		t.Fatalf("wide waiting screen shows %s %d times: %v", addr, got, wide.Texts())
	}
	if _, ok := wide.AccessByRole(ui.RoleButton, "複製位址"); !ok {
		t.Fatalf("the rail's endpoint has no copy button: %v", wide.Texts())
	}

	narrow := railWaiting(t, 900, 620)
	if got := count(narrow); got != 1 {
		t.Fatalf("narrow waiting screen shows %s %d times: %v", addr, got, narrow.Texts())
	}
	if _, ok := narrow.AccessByRole(ui.RoleButton, "複製位址"); !ok {
		t.Fatalf("the compact card's endpoint has no copy button: %v", narrow.Texts())
	}
}

func androidLiveApp(t *testing.T) *mirrpaneApp {
	t.Helper()
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1920, 1080
	st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9",
		Width: 1920, Height: 1080}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	return a
}

// Android navigation rides in the wide capsule and moves into the More
// popover — still reachable — when the capsule narrows.
func TestAndroidNavigationStaysReachableWhenCapsuleNarrows(t *testing.T) {
	wide := androidLiveApp(t)
	vw := ui.NewTester(wide.view, 1280, 800)
	vw.Frame()
	if _, ok := vw.AccessByRole(ui.RoleButton, "返回鍵 (Esc)"); !ok {
		t.Fatalf("wide Android capsule lost its back button: %v", vw.Texts())
	}

	narrow := androidLiveApp(t)
	narrow.moreMenuOpen = true
	vn := ui.NewTester(narrow.view, 640, 420)
	vn.Frame()
	if _, ok := vn.AccessByRole(ui.RoleButton, "返回鍵 (Esc)"); ok {
		t.Fatal("narrow Android capsule kept the nav buttons instead of folding them")
	}
	for _, want := range []string{"返回鍵", "主畫面", "最近應用", "旋轉裝置"} {
		if !vn.HasText(want) {
			t.Fatalf("More popover lost %q: %v", want, vn.Texts())
		}
	}
}

// On a compact window the picture controls fold into the More popover too.
func TestCompactLiveFoldsPictureControlsIntoMore(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := defaultReceiverState()
	st.Status = "live"
	st.Sender = "Miku 的 iPhone"
	st.Width, st.Height = 2560, 1178
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.moreMenuOpen = true
	view := ui.NewTester(a.view, 640, 420)
	view.Frame()
	for _, want := range []string{"截圖", "日誌"} {
		if !view.HasText(want) {
			t.Fatalf("compact More popover lost %q: %v", want, view.Texts())
		}
	}
}

// The settings dialog shows the build version once — in the rail footer at
// wide sizes, in the header when the rail folds away. 900 DIPs keeps the
// dialog rail while the waiting screen behind it is compact, so the count
// sees only the dialog's own labels.
func TestSettingsShowsVersionOnce(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), nil, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.openSettings()
	view := ui.NewTester(a.view, 900, 620)
	view.Frame()
	count := 0
	for _, s := range view.Texts() {
		if s == "v"+appVersion {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("settings shows %d version labels: %v", count, view.Texts())
	}
}
