package main

import (
	"image"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// TestTabMovesFocusDuringAirPlayAndInterrupted guards F1: bare Tab must move
// keyboard focus instead of being hijacked by the HUD shortcut on live AirPlay
// and interrupted screens, while KeyI toggles HUD across both AirPlay and Android.
func TestTabMovesFocusDuringAirPlayAndInterrupted(t *testing.T) {
	a, view := liveTestApp(t)
	a.barVisible = true
	a.barLastMove = view.Now()
	view.Frame()

	view.Key(0, ui.KeyTab)
	if a.prefs.ShowHud {
		t.Fatal("bare Tab toggled HUD instead of moving keyboard focus")
	}
	if !view.Focused("靜音 (M)") {
		t.Fatalf("Tab did not focus the first live toolbar button: %v", view.AccessAll())
	}

	view.Key(0, ui.KeyI)
	if !a.prefs.ShowHud {
		t.Fatal("KeyI did not toggle HUD on during AirPlay live stream")
	}

	// Interrupted screen: Tab moves focus across recovery actions rather than
	// toggling the HUD behind the scrim.
	a.prefs.ShowHud = false
	a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &ReceiverState{Status: "interrupted", Reason: "訊號中斷"}})
	view.Frame()
	view.Key(0, ui.KeyTab)
	if a.prefs.ShowHud {
		t.Fatal("bare Tab toggled HUD on the interrupted screen")
	}
	if !view.Focused("重啟接收器") {
		t.Fatalf("Tab did not focus the first interrupted recovery button")
	}
	view.Key(0, ui.KeyTab)
	if !view.Focused("返回等待畫面") {
		t.Fatalf("second Tab did not reach primary recovery button")
	}
}

// TestF10RevealsAndFocusesLiveBar guards F11: F10 brings back an auto-hidden
// toolbar and focuses its first control, while Ctrl+D invokes disconnect.
func TestF10RevealsAndFocusesLiveBar(t *testing.T) {
	a, view := liveTestApp(t)
	a.barVisible = false
	a.prefs.BarHideSeconds = 2
	view.Frame()

	if _, ok := view.AccessByRole(ui.RoleButton, "靜音 (M)"); ok {
		t.Fatal("hidden toolbar should not be in the tree before F10")
	}
	view.Key(0, ui.KeyF10)
	if !a.barVisible {
		t.Fatal("F10 did not reveal the hidden live toolbar")
	}
	if !view.Focused("靜音 (M)") {
		t.Fatal("F10 did not focus the live toolbar's first button")
	}

	// F10 on the interrupted screen must not arm the deferred focus: that
	// screen builds no toolbar, and a stale request would steal focus on a
	// later live frame, even out of an open dialog's text field.
	st := guardLiveState()
	st.Status = "interrupted"
	st.Reason = "訊號中斷"
	a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &st})
	view.Frame()
	view.Key(0, ui.KeyF10)
	if a.focusLiveBar {
		t.Fatal("F10 on the interrupted screen armed a deferred focus")
	}

	// Ctrl+D invokes disconnect; in demo mode the toast announces the preview
	// guard. Assert on the rendered toast: view() moves pendingToast into the
	// toast viewport during the Tester's settle frame.
	view.Key(ui.Ctrl, ui.KeyD)
	view.Frame()
	if !view.HasText("模擬訊號") {
		t.Fatalf("Ctrl+D did not run the demo disconnect: %v", view.Texts())
	}
}

// TestAndroidLiveWideBarDoesNotTruncateDeviceOrNoAudio guards F2: at 1280x800
// wide desktop size, an Android 10 (no-audio) bar fits both the device name
// and the no-audio status without truncation inside the 980px bar allowance.
func TestAndroidLiveWideBarDoesNotTruncateDeviceOrNoAudio(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.barVisible = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1920, 1080
	st.FPS = 60
	st.Android = &AndroidState{
		Phase: "live", Serial: "R58M12345", Device: "Pixel 9",
		Width: 1920, Height: 1080, Audio: false,
	}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	senderRect, ok := view.Find("Pixel 9")
	// "Pixel 9" lays out at ~40 DIP in the bar's weight; the old 790 DIP bar
	// squeezed it to ~36-37 DIP with an ellipsis, so 38.5 separates the two
	// with margin on both sides of font-metric wobble.
	if !ok || senderRect.W < 38.5 {
		t.Fatalf("Android sender label squeezed or missing: %+v", senderRect)
	}
	metaText := "1920x1080 · 60 fps · Android · 無音訊"
	metaRect, ok := view.Find(metaText)
	if !ok {
		t.Fatalf("Android no-audio meta missing: %v", view.Texts())
	}
	// The label lays out at its natural ~233 DIP width when it fits; any
	// squeeze clamps it narrower (the old bar showed ~217.5 DIP with an
	// ellipsis), so a low width — not a high one — is the truncation signal.
	if metaRect.W < 226 {
		t.Fatalf("Android no-audio meta (%.1f DIP wide) is squeezed below its natural width and truncates", metaRect.W)
	}
}

// TestAudioOnlyDisplayMenuAndCompactMoreMenu guards F3 and F7: in audio-only
// mode the display popover remains openable to toggle the HUD while video-only
// options are disabled, and compact overflow disables snapshot without danger red.
func TestAudioOnlyDisplayMenuAndCompactMoreMenu(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.prefs.ShowHud = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Reason = "audio"
	st.Sender = "Miku 的 iPhone"
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	// Audio-only uses warm paper background rather than pitch-black void (F13).
	if got := view.Image().RGBAAt(12, 12); got.R < 200 {
		t.Fatalf("light audio-only canvas fell back to black instead of colGround: %v", got)
	}

	disp, ok := view.AccessByRole(ui.RoleMenuButton, "畫面調整")
	if !ok || disp.Disabled {
		t.Fatalf("display menu button disabled during audio-only, trapping HUD: %+v", disp)
	}
	if err := view.Click("畫面調整"); err != nil {
		t.Fatal(err)
	}
	for _, videoOpt := range []string{"旋轉 90°", "水平翻轉", "填滿視窗"} {
		role := ui.RoleMenuItemCheckBox
		if videoOpt == "旋轉 90°" {
			role = ui.RoleMenuItem
		}
		el, ok := view.AccessByRole(role, videoOpt)
		if !ok || !el.Disabled {
			t.Fatalf("video-only menu item %q should be disabled in audio-only mode: %+v", videoOpt, el)
		}
	}
	hudItem, ok := view.AccessByRole(ui.RoleMenuItemCheckBox, "效能 HUD")
	if !ok || hudItem.Disabled {
		t.Fatalf("HUD menu item should remain clickable in audio-only mode: %+v", hudItem)
	}
	view.ClickAt(hudItem.Bounds.X+hudItem.Bounds.W/2, hudItem.Bounds.Y+hudItem.Bounds.H/2)
	if a.prefs.ShowHud {
		t.Fatal("clicking HUD menu item in audio-only mode did not turn HUD off")
	}

	// Compact overflow menu disables snapshot properly and includes Ctrl+T hint.
	a.displayMenuOpen = false
	a.moreMenuOpen = true
	compact := ui.NewTester(a.view, 640, 420)
	compact.Frame()
	snapBtn, ok := compact.AccessByRole(ui.RoleMenuItem, "截圖")
	if !ok || !snapBtn.Disabled {
		t.Fatalf("compact audio-only snapshot item should be disabled: %+v", snapBtn)
	}
	if !compact.HasText("Ctrl+T") {
		t.Fatalf("compact More menu pin item lost Ctrl+T hint: %v", compact.Texts())
	}
}

// TestSettingsHardeningAndResetAppearance guards F4: per-tab dirty indicators,
// destructive reset confirmations, the Esc discard guard, and
// resetPicturePrefs re-applying the system appearance immediately. The
// snapshot is the populated waiting state the receiver really reports (with a
// deliberately whitespace-padded name), so the dialog is tested at its true
// height — the destructive confirmation sits below the fold unless arming it
// scrolls it into view.
func TestSettingsHardeningAndResetAppearance(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	t.Cleanup(useLightPalette)
	st := guardWaitingState()
	st.Name = "鏡屏 "
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	a.setAppearanceSource("dark")
	a.openSettings()

	// A saved name with surrounding whitespace must not open the dialog dirty.
	if a.settingsDirty() || a.settingsTabDirty(0) {
		t.Fatal("a whitespace-padded receiver name opened the settings dirty")
	}

	// Changing resolution marks only Graphics tab (1) dirty, not General (0) or Audio (3).
	a.configDraft.resKey = "1920x1080"
	if a.settingsTabDirty(0) || !a.settingsTabDirty(1) || a.settingsTabDirty(3) {
		t.Fatalf("dirty flags leaked across tabs: general=%v graphics=%v audio=%v",
			a.settingsTabDirty(0), a.settingsTabDirty(1), a.settingsTabDirty(3))
	}

	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	// First Esc while dirty stays open and reveals discard confirmation.
	view.Key(0, ui.KeyEscape)
	if !a.showSettings || !a.settingsDiscardConfirm || !view.HasText("放棄並關閉") {
		t.Fatalf("first Esc with dirty settings did not show discard prompt: open=%v confirm=%v",
			a.showSettings, a.settingsDiscardConfirm)
	}
	if err := view.Click("繼續編輯"); err != nil {
		t.Fatal(err)
	}
	if !a.showSettings || a.settingsDiscardConfirm {
		t.Fatal("continuing edit did not clear discard prompt")
	}

	// Dismissals never confirm: a repeated Esc keeps the draft; only the
	// explicit button discards it (so a held-down Esc cannot drop the edits).
	view.Key(0, ui.KeyEscape)
	if !a.showSettings || !a.settingsDiscardConfirm {
		t.Fatal("a repeated Esc discarded the draft without the explicit button")
	}
	if err := view.Click("放棄並關閉"); err != nil {
		t.Fatal(err)
	}
	if a.showSettings || a.settingsDiscardConfirm {
		t.Fatal("放棄並關閉 did not discard and close")
	}

	// Destructive buttons require confirmation before acting; arming scrolls
	// the body so the confirmation is on screen even when the populated 一般
	// tab pushes it below the fold.
	a.openSettings()
	view.Frame()
	if err := view.Click("重設配對身分"); err != nil {
		t.Fatal(err)
	}
	view.Advance(700 * time.Millisecond)
	view.Frame()
	if a.settingsConfirm != "reset-id" || !a.showSettings || !view.HasText("確認重設並重啟") {
		t.Fatalf("reset identity did not ask for confirmation: confirm=%q open=%v", a.settingsConfirm, a.showSettings)
	}
	if err := view.Click("取消"); err != nil {
		t.Fatal(err)
	}
	if a.settingsConfirm != "" {
		t.Fatal("cancelling confirmation did not clear settingsConfirm")
	}

	// Tab navigation cancels a pending destructive confirmation, in the
	// compact tab bar as on the wide rail.
	a.settingsConfirm, a.settingsConfirmTab = "reset-id", 0
	a.settingsTab = 1
	view.Frame()
	if a.settingsConfirm != "" {
		t.Fatal("changing tabs left a destructive confirmation armed")
	}

	// resetPicturePrefs must immediately restore the palette when reverting Appearance.
	a.resetPicturePrefs()
	if a.prefs.Appearance != "system" || a.darkMode || colGround != lightPalette.ground {
		t.Fatalf("resetPicturePrefs left dark palette active: pref=%q dark=%v", a.prefs.Appearance, a.darkMode)
	}
}

// TestAndroidModalWirelessModesAndAdbMissingRecovery guards F5: segmented mode
// switch, mDNS auto-mode selection, and missing adb copyable winget command.
func TestAndroidModalWirelessModesAndAdbMissingRecovery(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	a.showAndroid = true
	a.androidMdns = []AndroidMdnsService{
		{Name: "adb-pair", Type: mdnsPairingType, Address: "192.168.1.50:37235"},
		{Name: "adb-conn", Type: mdnsConnectType, Address: "192.168.1.60:5555"},
	}
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	// Default mode is first-time pairing.
	if !view.HasText("配對並自動連線") || view.HasText("無線連線") {
		t.Fatalf("pairing tab did not separate pair from connect: %v", view.Texts())
	}
	// Clicking the connect mDNS service switches to connect mode and fills address.
	if err := view.Click("192.168.1.60:5555"); err != nil {
		t.Fatal(err)
	}
	if a.androidWirelessTab != 1 || a.androidAddress != "192.168.1.60:5555" || !view.HasText("無線連線") {
		t.Fatalf("clicking connect service did not switch tab/fill address: tab=%d addr=%q", a.androidWirelessTab, a.androidAddress)
	}

	// Missing adb surfaces copyable winget command and disables wireless actions.
	a.androidErr = "找不到 adb.exe：請安裝 Android Platform Tools"
	view.Frame()
	if !view.HasText("winget install --id Google.PlatformTools -e") || !view.HasText("複製安裝指令") {
		t.Fatalf("missing adb recovery lost winget command: %v", view.Texts())
	}
	connBtn, ok := view.AccessByRole(ui.RoleButton, "無線連線")
	if !ok || !connBtn.Disabled {
		t.Fatalf("wireless button should be disabled when adb is missing: %+v", connBtn)
	}

	// A non-missing adb failure (e.g. a busy server port) must not get the
	// install hint or disable the wireless flow.
	a.androidErr = "adb devices -l: exit status 1: could not install *smartsocket* listener"
	view.Frame()
	if view.HasText("winget install --id Google.PlatformTools -e") {
		t.Fatalf("a non-missing adb failure got the install hint: %v", view.Texts())
	}
	if btn, ok := view.AccessByRole(ui.RoleButton, "無線連線"); !ok || btn.Disabled {
		t.Fatalf("wireless connect disabled for a non-missing adb failure: %+v", btn)
	}
}

// TestShortcutsModalAndEmptyLogCopyGuard guards F11 and F12: F1 opens the
// shortcuts reference modal, Esc closes it, and copying empty logs does not
// falsely report success.
func TestShortcutsModalAndEmptyLogCopyGuard(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{image.NewRGBA(image.Rect(0, 0, 64, 36))}, true)
	t.Cleanup(a.shutdown)
	a.applySnapshot(Snapshot{Phase: PhaseWaiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	view.Key(0, ui.KeyF1)
	if !a.showShortcuts || !view.HasText("快捷鍵一覽") || !view.HasText("F10") {
		t.Fatalf("F1 did not open shortcuts modal: %v", view.Texts())
	}
	view.Key(0, ui.KeyEscape)
	if a.showShortcuts {
		t.Fatal("Esc did not close shortcuts modal")
	}

	// Empty log copy guard.
	a.openLogs()
	a.logLines = nil
	view.Frame()
	if err := view.Click("複製全部"); err != nil {
		t.Fatal(err)
	}
	if view.HasText("已複製日誌內容") {
		t.Fatal("copying empty logs falsely reported success")
	}
}

// TestAndroidKeyIAndPopoverFocus guards the Android half of F1: I toggles the
// HUD on Android live, and once the bar or one of its popovers holds the
// keyboard focus, Tab traverses the controls instead of being forwarded to
// the phone.
func TestAndroidKeyIAndPopoverFocus(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1920, 1080
	st.FPS = 60
	st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9", Width: 1920, Height: 1080, Audio: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	view.Key(0, ui.KeyI)
	if !a.prefs.ShowHud {
		t.Fatal("KeyI did not toggle the HUD on Android live")
	}
	view.Key(0, ui.KeyI)
	if a.prefs.ShowHud {
		t.Fatal("KeyI did not toggle the HUD back off on Android live")
	}

	// F10 focuses the bar. Opening a popover moves the focus to its first
	// enabled item, where the arrow keys walk the items instead of being
	// forwarded to the phone, and Tab closes the menu and gives the focus back
	// to its trigger.
	view.Key(0, ui.KeyF10)
	if !view.Focused("靜音 (M)") {
		t.Fatalf("F10 did not focus the Android live toolbar: %v", view.AccessAll())
	}
	if err := view.Click("畫面調整"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !a.displayMenuOpen || !view.Focused("旋轉 90°") {
		t.Fatalf("opening the display menu did not focus its first enabled item: %v", view.AccessAll())
	}
	view.Key(0, ui.KeyDown)
	if !view.Focused("水平翻轉") {
		t.Fatal("Down did not move to the next display-menu item")
	}
	view.Key(0, ui.KeyTab)
	if a.displayMenuOpen {
		t.Fatal("Tab did not close the display menu")
	}
	if !view.Focused("畫面調整") {
		t.Fatalf("closing the display menu did not give the focus back to its trigger: %v", view.AccessAll())
	}
	view.Key(0, ui.KeyDown)
	view.Frame()
	if !a.displayMenuOpen || !view.Focused("旋轉 90°") {
		t.Fatalf("Down on the focused trigger did not open the display menu on its first item: open=%v", a.displayMenuOpen)
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.displayMenuOpen || !view.Focused("畫面調整") {
		t.Fatalf("Escape did not close the display menu back to its trigger: open=%v", a.displayMenuOpen)
	}
}

// TestSettingsKeepAwakeSwitchPersists guards the keep-awake preference: the
// settings switch is a live pref that persists immediately, outside the
// draft-and-restart flow.
func TestSettingsKeepAwakeSwitchPersists(t *testing.T) {
	dir := t.TempDir()
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 0
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	// The setting row's own text is not a hit target; click the switch.
	sw, ok := view.AccessByRole(ui.RoleSwitch, "連線期間保持手機清醒")
	if !ok {
		t.Fatalf("the keep-awake switch is missing from settings: %v", view.Texts())
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if a.prefs.AndroidKeepAwake {
		t.Fatal("clicking the switch did not turn keep-awake off")
	}
	// savePrefs writes through the background pref writer; wait for the disk
	// write instead of racing it (an immediate read flaked on a single CPU).
	waitFor(t, "the keep-awake change to persist", func() bool {
		return !LoadUIPrefs(dir).AndroidKeepAwake
	})
	if a.settingsDirty() {
		t.Fatal("a live preference marked the receiver draft dirty")
	}
	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if !a.prefs.AndroidKeepAwake {
		t.Fatal("clicking the switch again did not restore keep-awake")
	}
	waitFor(t, "the restored keep-awake preference to persist", func() bool {
		return LoadUIPrefs(dir).AndroidKeepAwake
	})
}

// resetPicturePrefs owns only the picture preferences; every other setting
// (audio, update, Android, recording, tray and startup) must survive it, and
// the picture fields must go back to their defaults.
func TestResetPicturePrefsKeepsKeepAwake(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	next := a.prefs
	next.AndroidKeepAwake = false
	next.AndroidClipboardSync = false
	next.Muted = true
	next.CheckUpdates = false
	next.SkippedUpdate = "0.9.9"
	next.RecordDir = `D:\Recordings`
	next.RecordFormat = "mkv"
	next.RecordQuality = "small"
	next.RecordNameTemplate = "clip-{date}"
	next.CloseToTray = true
	next.LaunchAtStartup = true
	next.AutoResizeOnRotate = false
	next.Appearance = "dark"
	next.FilterQuality = "high"
	next.Brightness = 0.2
	next.Contrast = 1.2
	next.Saturation = 1.3
	next.FlipHorizontal = true
	next.FillViewport = true
	next.ShowHud = true
	next.HudCorner = "topRight"
	next.BarHideSeconds = 4
	a.savePrefs(next)

	a.resetPicturePrefs()
	def := DefaultUIPrefs()
	got := a.prefs
	if got.Appearance != def.Appearance || got.FilterQuality != def.FilterQuality ||
		got.Brightness != def.Brightness || got.Contrast != def.Contrast || got.Saturation != def.Saturation ||
		got.FlipHorizontal != def.FlipHorizontal || got.FillViewport != def.FillViewport ||
		got.ShowHud != def.ShowHud || got.HudCorner != def.HudCorner || got.BarHideSeconds != def.BarHideSeconds {
		t.Fatalf("resetPicturePrefs did not restore the picture fields: %+v", got)
	}
	if got.AndroidKeepAwake || got.AndroidClipboardSync {
		t.Fatalf("resetPicturePrefs silently re-enabled Android preferences: %+v", got)
	}
	if !got.Muted || got.CheckUpdates || got.SkippedUpdate != "0.9.9" {
		t.Fatalf("resetPicturePrefs dropped audio/update preferences: %+v", got)
	}
	if got.RecordDir != `D:\Recordings` || got.RecordFormat != "mkv" || got.RecordQuality != "small" ||
		got.RecordNameTemplate != "clip-{date}" || !got.CloseToTray || !got.LaunchAtStartup || got.AutoResizeOnRotate {
		t.Fatalf("resetPicturePrefs dropped recording/tray/startup preferences: %+v", got)
	}
}

// The receiver's internal reason tokens are translated for the Chinese UI;
// empty reasons fall back to the screen's default and other text (such as the
// Android manager's own Chinese messages) passes through unchanged.
func TestReasonText(t *testing.T) {
	cases := []struct {
		reason, fallback, want string
	}{
		{"", "預設", "預設"},
		{"  ", "預設", "預設"},
		{"fairplay setup", "預設", "正在進行 FairPlay 驗證…"},
		{"pair-setup", "預設", "正在進行裝置配對…"},
		{"sender closed the stream", "預設", "傳送端已中斷串流"},
		{"正在啟動 Android 連線…", "預設", "正在啟動 Android 連線…"},
		{"audio", "預設", "audio"},
	}
	for _, tc := range cases {
		if got := reasonText(tc.reason, tc.fallback); got != tc.want {
			t.Errorf("reasonText(%q, %q) = %q, want %q", tc.reason, tc.fallback, got, tc.want)
		}
	}
}

// TestLiveMoreMenuSurvivesWidthCrossing guards the overflow popover: opening
// 更多 in a compact window and then widening past the threshold removes the
// More button, and the open menu must close instead of dereferencing the
// missing anchor (which panicked before).
func TestLiveMoreMenuSurvivesWidthCrossing(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1920, 1080
	st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9", Width: 1920, Height: 1080, Audio: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	view := ui.NewTester(a.view, 640, 420)
	view.Frame()
	if err := view.Click("更多"); err != nil {
		t.Fatal(err)
	}
	if !a.moreMenuOpen {
		t.Fatal("clicking 更多 did not open the overflow menu")
	}
	view.SetSize(1280, 800)
	view.Frame()
	if a.moreMenuOpen {
		t.Fatal("the overflow menu stayed open after its anchor disappeared")
	}
}

// TestPictureTabFitsAboveFoldAndConnectingRailNoTrunc guards against the three
// visual regressions caught during polish review: picture sliders clipped below
// the 1280x800 scroll fold and rail status pills truncating "AirPlay 無線鏡像".
func TestPictureTabFitsAboveFoldAndConnectingRailNoTrunc(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	t.Cleanup(useLightPalette)

	a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &ReceiverState{Status: "connecting", IP: "192.168.0.10", Port: 7000, TargetWidth: 1920, TargetHeight: 1080, MaxFPS: 60}})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("配對中") || view.HasText("配對連線中") {
		t.Fatalf("connecting rail pill should use compact label 配對中: %v", view.Texts())
	}

	a.openSettings()
	a.settingsTab = 2
	view.Frame()

	resetBtn, ok := view.AccessByRole(ui.RoleButton, "重設畫面偏好")
	if !ok {
		t.Fatal("missing reset picture button in footer")
	}
	for _, label := range []string{"亮度", "對比", "飽和度"} {
		sl, ok := view.AccessByRole(ui.RoleSlider, label)
		if !ok {
			t.Fatalf("missing slider %q", label)
		}
		if sl.Offscreen || sl.Bounds.H < 28 {
			t.Fatalf("slider %q offscreen or undersized: %+v", label, sl)
		}
		if sl.Bounds.Y+sl.Bounds.H > resetBtn.Bounds.Y-20 {
			t.Fatalf("slider %q track clips near/under footer fold: slider=%+v resetBtn=%+v", label, sl.Bounds, resetBtn.Bounds)
		}
	}
}

// The Android dialog opens on what it is for: the devices come before the
// quality choices, and each choice sits on its own labelled row.
func TestAndroidDialogPutsDevicesFirst(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.showAndroid = true
	a.androidDevices = []AndroidDevice{{Serial: "R58M12345", State: "device", Model: "Pixel 9"}}
	view := ui.NewTester(a.view, 1280, 1000)
	view.Frame()
	top := func(text string) float32 {
		t.Helper()
		r, ok := view.Find(text)
		if !ok {
			t.Fatalf("%q is missing: %v", text, view.Texts())
		}
		return r.Y
	}
	if !(top("Pixel 9") < top("無線偵錯") && top("無線偵錯") < top("鏡像品質（下次連線生效）")) {
		t.Fatal("the dialog order is not devices, wireless debugging, quality")
	}
	for label, option := range map[string]string{"解析度": "1080p", "影格率": "最高 60", "位元率": "8 Mbps"} {
		l, _ := view.Find(label)
		o, ok := view.Find(option)
		if !ok || o.X <= l.X || o.Y+o.H/2 < l.Y || o.Y+o.H/2 > l.Y+l.H {
			t.Errorf("%s (%v) and %s (%v) are not on one row", label, l, option, o)
		}
	}
}

// The replay length shown in the settings follows the receiver, in steps.
func TestSnapshotUIChangedTracksReplay(t *testing.T) {
	at := func(seconds float64, available bool) Snapshot {
		st := defaultReceiverState()
		st.ReplayEnabled, st.ReplayAvailable, st.ReplayBufferedSeconds = true, available, seconds
		return Snapshot{Phase: PhaseLive, State: &st}
	}
	if !snapshotUIChanged(at(0, false), at(0, true), false) {
		t.Error("the replay becoming available was ignored")
	}
	if !snapshotUIChanged(at(4, true), at(12, true), false) {
		t.Error("a longer replay buffer was ignored")
	}
	if snapshotUIChanged(at(11, true), at(11.35, true), false) {
		t.Error("one poll of a filling buffer rebuilt the window")
	}
}
