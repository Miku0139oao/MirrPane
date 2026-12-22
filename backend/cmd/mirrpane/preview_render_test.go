package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// demoCover paints a record-sleeve-like diagonal wash (seal red into ochre)
// and decodes it the way the app decodes a sender's artwork.
func demoCover(t *testing.T) ui.ImageSource {
	t.Helper()
	const n = 240
	img := image.NewRGBA(image.Rect(0, 0, n, n))
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			f := float64(x+y) / (2 * n)
			img.Set(x, y, color.RGBA{
				R: uint8(122 + 90*f),
				G: uint8(48 + 44*f),
				B: uint8(36 + 26*f),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	src, err := ui.DecodeImage(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// demoNowPlaying is the track the audio-only previews announce.
func demoNowPlaying() *NowPlayingState {
	return &NowPlayingState{
		Title:       "晴天",
		Artist:      "周杰倫",
		Album:       "葉惠美",
		AlbumArtist: "周杰倫",
		ArtworkID:   "demo-cover-1",
		ArtworkType: "image/png",
	}
}

// TestRenderUIPreviews draws the app's screens to PNG files without opening a
// window, for design review. Set MIRRPANE_UI_PREVIEW to an output directory
// to run it; ordinary test runs skip it.
func TestRenderUIPreviews(t *testing.T) {
	dir := os.Getenv("MIRRPANE_UI_PREVIEW")
	if dir == "" {
		t.Skip("set MIRRPANE_UI_PREVIEW=<dir> to render UI previews")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	liveState := func() ReceiverState {
		st := defaultReceiverState()
		st.Status = "live"
		st.Name = "鏡屏"
		st.IP = "192.168.1.42"
		st.Port = 7000
		st.Sender = "Miku 的 iPhone"
		st.Width, st.Height = 2560, 1178
		st.TargetWidth, st.TargetHeight, st.MaxFPS = 2560, 1440, 60
		st.Decoder = "D3D11VA"
		st.DecoderMode = "auto"
		st.Version = "220.68"
		st.FPS = 59.8
		st.DecodeAvgMs, st.DecodeP95Ms = 2.4, 4.1
		st.LagFrames, st.Dropped = 1, 0
		st.AudioOccupancy = 38.5
		st.Pictures = 12873
		st.AudioFrames = 170284
		return st
	}
	waitingState := func() ReceiverState {
		st := defaultReceiverState()
		st.Status = "idle"
		st.Name = "鏡屏"
		st.IP = "192.168.1.42"
		st.Port = 7000
		st.TargetWidth, st.TargetHeight, st.MaxFPS = 2560, 1440, 60
		st.Decoder = "D3D11VA"
		st.Version = "220.68"
		return st
	}

	render := func(name string, w, h int, setup func(a *mirrpaneApp)) {
		t.Helper()
		// A dark scene rendered earlier leaves the dark palette active until
		// its cleanup runs; light scenes always start from the light palette.
		useLightPalette()
		a := newMirrPaneApp(t.TempDir(), NewSyntheticFrameSource(1920, 1080), true)
		a.demo = true
		a.barVisible = true
		setup(a)
		savePreview(t, a, name, w, h)
	}
	// renderBlank keeps the video surface empty, so overlays are visible in
	// the headless compositor.
	renderBlank := func(name string, w, h int, setup func(a *mirrpaneApp)) {
		t.Helper()
		useLightPalette()
		a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
		a.demo = true
		a.barVisible = true
		setup(a)
		savePreview(t, a, name, w, h)
	}

	render("01-waiting", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
	})
	render("02-waiting-pending", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		st.PendingSender = &PendingSender{Label: "Miku 的 iPhone", Remote: "192.168.1.77",
			Fingerprint: "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90", AgeSeconds: 14}
		a.snap = Snapshot{Phase: PhaseConnecting, State: &st}
	})
	render("03-booting", 1280, 800, func(a *mirrpaneApp) {
		a.snap = Snapshot{Phase: PhaseBooting, Message: "正在初始化 FFmpeg 執行環境…"}
	})
	render("04-connecting", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		st.Reason = "配對與金鑰交換中"
		a.snap = Snapshot{Phase: PhaseConnecting, State: &st}
	})
	render("05-live", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	render("06-live-audio-only", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		st.Reason = "audio"
		st.NowPlaying = demoNowPlaying()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
		a.nowArtwork = demoCover(t)
	})
	render("07-interrupted", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		st.Reason = "等待傳送端恢復串流或重新連線…"
		a.snap = Snapshot{Phase: PhaseInterrupted, State: &st}
	})
	render("08-failed", 1280, 800, func(a *mirrpaneApp) {
		a.snap = Snapshot{Phase: PhaseFailed, Error: "接收器無法啟動：連接埠 7000 已被其他程式使用"}
	})
	render("09-settings", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
	})
	render("10-logs", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
		a.showLogs = true
	})
	render("11-hud", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		st.Reason = "audio"
		st.NowPlaying = demoNowPlaying()
		a.prefs.ShowHud = true
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
		a.nowArtwork = demoCover(t)
	})
	render("12-settings-graphics", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 1
	})
	render("13-settings-picture", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 2
	})
	render("14-android-modal", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.showAndroid = true
		a.androidDevices = []AndroidDevice{
			{Serial: "R58M12345", State: "device", Model: "Pixel 9"},
			{Serial: "192.168.1.50:5555", State: "unauthorized", Model: "Galaxy S25"},
			{Serial: "emulator-5554", State: "offline", Model: "Pixel_7_API_34"},
		}
	})
	renderBlank("15-android-live", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		st.Source = "android"
		st.Sender = "Pixel 9"
		st.Width, st.Height = 1920, 1080
		st.Decoder = "ADB"
		st.Android = &AndroidState{
			Phase: "live", Serial: "R58M12345", Device: "Pixel 9", Width: 1920, Height: 1080,
		}
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	render("16-android-error", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.showAndroid = true
		a.androidErr = "找不到 adb.exe：請安裝 Android Platform Tools"
	})
	render("17-display-menu", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
		a.displayMenuOpen = true
	})
	render("18-toast", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		a.pendingToast = "已複製 192.168.1.42:7000"
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	render("19-waiting-compact", 640, 420, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
	})
	render("20-waiting-mid", 960, 640, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
	})
	render("21-live-compact", 640, 420, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	renderBlank("22-android-compact-live", 640, 420, func(a *mirrpaneApp) {
		st := liveState()
		st.Source = "android"
		st.Sender = "Pixel 9"
		st.Width, st.Height = 1920, 1080
		st.Decoder = "ADB"
		st.Android = &AndroidState{
			Phase: "live", Serial: "R58M12345", Device: "Pixel 9", Width: 1920, Height: 1080,
		}
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
		a.moreMenuOpen = true
	})
	render("23-live-mid", 960, 640, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})

	// The dark appearance: the same screens on charcoal.
	renderDark := func(name string, w, h int, setup func(a *mirrpaneApp)) {
		t.Helper()
		a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
		a.demo = true
		a.barVisible = true
		setup(a)
		a.applyAppearance(true)
		// applyAppearance writes the package-level palette; put the light one
		// back so a shuffled run's later previews do not inherit dark tokens.
		t.Cleanup(useLightPalette)
		savePreview(t, a, name, w, h)
	}
	renderDark("24-waiting-dark", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
	})
	renderDark("25-live-dark", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	renderDark("26-audio-dark", 1280, 800, func(a *mirrpaneApp) {
		st := liveState()
		st.Reason = "audio"
		st.NowPlaying = demoNowPlaying()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
		a.nowArtwork = demoCover(t)
	})
	renderDark("27-settings-dark", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 2
	})
	renderDark("28-live-dark-mid", 960, 640, func(a *mirrpaneApp) {
		st := liveState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	recState := func() ReceiverState {
		st := liveState()
		st.Recording = &RecordingState{
			Active: true, Path: `C:\Users\mirrpane\Videos\MirrPane\MirrPane-20261222-043228.mp4`,
			ElapsedMs: 12_400, Bytes: 48 << 20,
		}
		return st
	}
	render("29-recording", 1280, 800, func(a *mirrpaneApp) {
		st := recState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	renderDark("30-recording-dark", 1280, 800, func(a *mirrpaneApp) {
		st := recState()
		a.snap = Snapshot{Phase: PhaseLive, State: &st}
	})
	render("31-settings-recording", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		st.ObsURL = "http://127.0.0.1:47821/live.flv"
		st.ObsClients = 1
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 4
	})
	renderDark("32-settings-recording-dark", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		st.ObsURL = "http://127.0.0.1:47821/live.flv"
		st.ObsClients = 1
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 4
	})
	render("33-settings-graphics", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 1
	})
	render("34-settings-audio", 1280, 800, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
		a.settingsTab = 3
	})
	render("35-settings-compact", 640, 420, func(a *mirrpaneApp) {
		st := waitingState()
		a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
		a.openSettings()
	})
}

// savePreview renders one screen to <dir>/<name>.png.
func savePreview(t *testing.T, a *mirrpaneApp, name string, w, h int) {
	t.Helper()
	// The live toolbar hides itself after a few seconds without pointer
	// activity; a preview frame starts the auto-hide clock on its first
	// frame, so the bar is on screen for the capture.
	view := ui.NewTester(a.view, w, h)
	// The first frame flushes one-shot overlays (toasts) into the view; the
	// clock then moves on so their fade-in finishes before the captured frame.
	view.Frame()
	view.Advance(300 * time.Millisecond)
	view.Frame()
	img := view.Image()
	if img == nil {
		t.Fatalf("%s: Render returned nil", name)
	}
	dir := os.Getenv("MIRRPANE_UI_PREVIEW")
	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	a.shutdown()
}
