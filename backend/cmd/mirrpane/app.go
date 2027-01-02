package main

import (
	"image"
	"math"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
	"github.com/Miku0139oao/MirrPane/backend/internal/updatecheck"
	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type mirrpaneApp struct {
	installDir   string
	sidecar      *Sidecar
	controlSrv   *http.Server
	controlPath  string
	frameSrc     FrameSource
	bitmap       *ui.Bitmap
	videoPicture image.Image // the frame currently held for display
	// videoYUV is the NV12 picture the surface currently shows through
	// ui.Bitmap.UpdateYUV (nil while videoPicture is an RGBA frame).
	videoYUV *ui.YUVImage
	// rawRGBA or rawNV12 is the source picture behind the one on screen, before
	// brightness, contrast and saturation, and shownColor the values applied
	// to it. They let a slider change repaint a picture that is not followed
	// by another frame. The pixels belong to the frame source, as above.
	rawRGBA    *image.RGBA
	rawNV12    *NV12Frame
	shownColor colorSettings
	// nv12Conv caches the NV12 converter (coefficients and per-column chroma
	// weights) of the last presented frame layout, so a steady stream of one
	// size and colour does not rebuild its tables for every frame.
	nv12Conv    *yuv.NV12Converter
	nv12ConvKey nv12ConvLayout
	// colorBuf holds the display-adjusted copy of the current picture while
	// brightness, contrast or saturation is off its default (coloradjust.go).
	colorBuf   []byte
	videoSharp bool
	theme      *ui.Theme
	// darkMode is the resolved appearance the palette and theme currently
	// follow (mygo.Theme.IsDark, or the 外觀 setting in demo builds).
	darkMode bool

	// nowArtwork is the cover picture an audio sender announced, loaded from
	// the receiver when NowPlaying.ArtworkID changes. UI-thread only.
	nowArtwork         ui.ImageSource
	nowArtworkID       string
	nowArtworkLoad     string
	nowArtworkAttempts int
	// Retry only the current ID, forgetting failures as soon as the track
	// changes. The sequence rejects results and timers from superseded loads.
	nowArtworkLast    string
	nowArtworkRetry   time.Time
	nowArtworkSeq     uint64
	artworkRetryDelay time.Duration

	win *mygo.Window
	// cleanWin is the optional frameless picture-only window for OBS Window
	// Capture (see cleanwin.go); nil when closed.
	cleanWin *mygo.Window
	// tray is the notification-area icon while 關閉視窗時縮到系統匣 is on.
	tray    *mygo.Tray
	traySig string
	// projectorWin is the optional borderless full-screen presentation window.
	projectorWin         *mygo.Window
	projectorDisplayName string
	// notifiedUpdate is the latest release already announced with a native
	// notification, so the periodic background check does not repeat it.
	notifiedUpdate    string
	globalShortcutsOn bool
	// quitting is set when the app is really ending (tray 結束), so the
	// close handler lets the window go instead of hiding it to the tray.
	quitting bool
	// orient tracks the displayed picture's effective orientation (after the
	// view rotation) so the window's proportions can follow when it flips
	// (see notePictureOrientation).
	orient orientationTracker
	// Optional UI dispatcher for headless tests, set before any workers start.
	dispatchOverride func(func())

	// demo renders a synthetic picture and skips the sidecar, for UI testing
	// without a phone attached (`-demo`).
	demo bool
	// demoAndroid presents the demo session as an Android (scrcpy) session, so
	// its toolbar and input states can be reviewed without a device.
	demoAndroid bool
	// demoWaiting starts the demo on the waiting screen instead of a live one,
	// and demoDevices opens the Android device dialog over it with sample
	// devices, for documentation captures.
	demoWaiting bool
	demoDevices bool

	// Main-thread UI state (mutated inside view or win.Update / RunOnMain).
	snap          Snapshot
	prefs         UIPrefs
	alwaysOnTop   bool
	fullscreen    bool
	audioSynced   bool
	showSettings  bool
	showLogs      bool
	showShortcuts bool
	logLines      []string
	uiFPS         float64
	fpsStart      time.Time
	fpsFrames     int
	// lastNewFrame is the frame clock time the latest picture was adopted.
	// The video surface keeps repainting at display refresh only shortly after
	// a new picture; a static stream falls back to occasional repaint polls.
	lastNewFrame           time.Time
	restarting             bool
	settingsConfirm        string
	settingsConfirmTab     int
	settingsDiscardConfirm bool
	settingsScroll         ui.ScrollState
	// logsScroll and failLogScroll follow the end of their log wells: the
	// newest lines are at the bottom, so opening, refreshing or receiving a
	// new failure jumps to the end unless the user scrolled up.
	logsScroll        ui.ScrollState
	failLogScroll     ui.ScrollState
	failRepairConfirm bool
	// obsPluginStatusAt and obsPluginStatusCache cache the installed OBS plugin
	// check (see obs_plugin.go); UI-thread only.
	obsPluginStatusAt    time.Time
	obsPluginStatusCache obsPluginState
	obsPluginStatusSig   obsPluginSignature
	obsPluginStatusValid bool
	// vircamStatusAt and friends cache the installed virtual camera check (see
	// vircam.go). vircamClassesPath and vircamMachineClassesPath override the
	// per-user and machine-wide class roots in tests, vircamElevate replaces
	// the UAC helper launcher in tests, and vircamBusy is set while an
	// elevated install or removal is in flight (UI thread only).
	vircamStatusAt           time.Time
	vircamStatusCache        vircamState
	vircamStatusSig          vircamStatusSignature
	vircamStatusValid        bool
	vircamDetectCache        vircamDetection
	vircamClassesPath        string
	vircamMachineClassesPath string
	vircamElevate            func(machineInstall bool, dll string) error
	vircamBusy               bool

	// Live-view presentation state.
	quarterTurns int
	barVisible   bool
	// barLastMove is the frame time of the last pointer activity on the live
	// screen, on the frame clock (Context.Now) the auto-hide timer runs on so
	// the Tester's virtual clock and a slow first frame agree. Zero means the
	// clock starts on the next frame that draws the bar.
	barLastMove  time.Time
	focusLiveBar bool
	// barLocked is set when the user hid the toolbar with its hide button or
	// the B shortcut: pointer movement over the picture no longer reveals it.
	// Hovering the top edge, clicking an AirPlay picture, B, F10 or the next
	// session bring it back.
	barLocked bool
	// barHovered pauses auto-hide while the pointer is over the top bar, so a
	// button cannot disappear under the cursor before it is clicked;
	// barFocused does the same while one of its controls has the keyboard
	// focus. A pointer click also focuses a button in mygo, but that focus is
	// not keyboard-visible and must not pin the bar open.
	barHovered      bool
	barFocused      bool
	barKeyboardHold bool
	// lastInputWasKey remembers whether the most recent input was keyboard or
	// pointer, so returning focus to the bar from a keyboard menu keeps it up
	// while a pointer-focused button still lets it auto-hide.
	lastInputWasKey bool
	// autoRecorded reports that the active recording was started by the
	// auto-record preference, so elapsed-time limits and cleanup apply.
	autoRecorded bool
	// replayBusy is true while a replay save request is in flight.
	replayBusy bool
	// obsPluginBusy is true while an OBS plugin install/remove worker runs.
	obsPluginBusy bool
	// Android auto-reconnect loop and manual-disconnect suppression.
	androidReconnectStop chan struct{}
	androidSuppressAuto  bool

	// configDraft collects the restart-required settings from the settings UI.
	configDraft   configDraft
	initialConfig configDraft
	settingsTab   int
	// settingsRailFocus tracks the last focused settings rail row so arrow-key
	// focus movement selects the tab, while programmatic settingsTab changes
	// (tests, shortcuts) are not overridden by the existing pointer focus.
	settingsRailFocus int
	recAdvancedOpen   bool
	// Trusted-device management in the System tab (collapsed until opened).
	showTrusted      bool
	trustedSenders   []TrustedSender
	trustedLoaded    bool
	trustedLoading   bool
	trustedErr       string
	trustedConfirmFP string
	// SRT advanced options in the recording/OBS tab.
	srtOptionsOpen bool
	srtPassDraft   string
	srtMaxChoice   int
	srtBindDraft   string
	srtEncrypted   bool
	srtMaxClients  int
	srtBindAddress string
	srtLoaded      bool
	srtOptionBusy  bool
	// Read-only environment self-check shown in the System tab.
	selfCheckBusy   bool
	selfCheckReport *airplayd.SelfCheckReport
	// Audio output device selector (settings → 音訊). The list is fetched
	// from the receiver each time the settings dialog opens or the audio tab
	// is shown; audioDeviceChoice is the device name the receiver reported as
	// selected ("" = system default).
	audioDevices        []string
	audioDeviceDefault  string
	audioDeviceChoice   string
	audioDevicesLoaded  bool
	audioDevicesLoading bool
	audioDevicesErr     string
	audioDeviceBusy     bool
	// recordNameDraft is the file name template shown in the settings input.
	// It holds the default template text while the preference is empty and is
	// committed to the preference as it is edited.
	recordNameDraft string
	// Expandable reference panels inside the 錄影與 OBS settings tab.
	recNameHelpOpen bool
	obsHelpOpen     bool

	// Popover menus of the live bar and idle chrome.
	displayMenuOpen bool
	moreMenuOpen    bool

	// Android (scrcpy) session UI. The receiver owns the adb session; these
	// fields only mirror its phase and the device list dialog.
	showAndroid      bool
	showAndroidText  bool
	androidTextDraft string
	androidDevices   []AndroidDevice
	androidErr       string
	androidLoading   bool
	// androidConnectErr is the last scrcpy connection/session failure, kept	// visible in the device dialog instead of surviving only as a one-shot
	// toast that disappears before the user can read it. The target fields
	// let the dialog retry the same attempt.
	androidConnectErr      string
	androidConnectSerial   string
	androidConnectWireless bool
	// androidPolledAt is the frame time of the last device-list refresh the
	// open Android dialog scheduled; zero arms the first 2-second timer. The
	// dialog re-lists adb devices and mDNS services while it is open, so
	// plugging in a phone or allowing USB debugging shows up without pressing
	// refresh.
	androidPolledAt time.Time
	// androidPollFastUntil bounds the initial fast poll (2 s) after the dialog
	// opens or is refreshed; after that polling backs off to 8 s.
	androidPollFastUntil time.Time
	androidBGLoading     bool
	androidAddress       string
	// androidAddressAuto is the last address the app itself wrote into
	// androidAddress (auto-fill or auto-connect). While the field equals it
	// the address is app-managed and may be refreshed to the current pairing
	// service; once the user edits the field it no longer matches and the
	// app stops overwriting it.
	androidAddressAuto string
	androidPairCode    string
	androidMdns        []AndroidMdnsService
	androidWirelessTab int
	// androidActionBusy is the label of the wireless pairing or connecting
	// request in flight ("正在配對…" / "正在連線…"); empty when idle. The
	// request can take seconds, so the dialog shows a spinner and disables
	// both actions while it runs.
	androidActionBusy string
	// androidPushBusy is true while dropped files are being copied to the
	// phone (AndroidPushFiles blocks until the receiver answers); the live
	// screen shows a transfer badge with the snapshot's push progress and
	// further drops are refused until it finishes.
	androidPushBusy  bool
	androidPushNames []string
	// adbInstallBusy and adbInstallPct track the one-click platform-tools
	// download started from the Android dialog when adb is missing
	// (installADB); the percentage is -1 while the size is unknown.
	adbInstallBusy bool
	adbInstallPct  int
	// inputQ is the Android input queue. A mutex-protected slice instead of a
	// channel lets forwardInput coalesce queued pointer moves and shed older
	// moves when the receiver is slow, without ever dropping down/up/key events
	// (which would leave a finger or key stuck down on the phone).
	inputMu        sync.Mutex
	inputQ         []AndroidInput
	inputWake      chan struct{}
	inputClosed    bool
	androidPointer bool
	// androidHeldKeys tracks the navigation/editing keys whose key-down was
	// forwarded to the phone, so key-up and auto-repeat reach it too.
	androidHeldKeys  map[ui.Key]bool
	androidKeyRepeat map[ui.Key]int
	// androidDisplay* track the panel state the user last asked for while a
	// toggle request or the 350ms snapshot poll is in flight, so rapid Ctrl+O
	// presses alternate instead of resending the stale snapshot's target.
	// androidDisplayBusy is true while the single worker sends the queued
	// targets in press order; a non-live snapshot bumps androidDisplayEpoch
	// so answers for the ended session are ignored. androidDisplayPresses
	// counts presses so a failed request still carries the chain on to a
	// press that landed while it was in flight. UI-thread only.
	androidDisplayWantOff  bool
	androidDisplayHaveWant bool
	androidDisplayBusy     bool
	androidDisplayEpoch    uint64
	androidDisplayPresses  uint64
	// androidDisplaySettled counts the worker's returns to idle; it lets
	// tests without a window wait for the completion without racing the UI
	// writes that precede it.
	androidDisplaySettled atomic.Uint64
	// viewW and viewH are the live screen's content size as the last build
	// saw it; event handlers map pointer coordinates with it because the
	// build context reports 0×0 once the frame is over.
	viewW, viewH float32

	// Pending async feedback to show as toasts on the next build pass.
	pendingToast       string
	pendingToastAction *toastAction
	// pendingAnnounce is one screen-reader announcement queued by a state
	// change that does not move focus (connected, interrupted, failed, a
	// sender asking for approval); view drains it next to the toasts.
	pendingAnnounce string

	prefChanges chan prefChange
	workers     sync.WaitGroup
	closed      atomic.Bool

	snapMu             sync.Mutex
	attachedWin        *mygo.Window
	pendingSnap        *Snapshot
	lastSidecarSnap    Snapshot
	hasLastSidecarSnap bool
	hudVisible         atomic.Bool
	// updateCheckOn mirrors prefs.CheckUpdates for the background checker,
	// which cannot read the UI thread's copy.
	updateCheckOn atomic.Bool
	// updateBeta mirrors prefs.BetaUpdates for the same reason.
	updateBeta atomic.Bool
	// updateSeq orders overlapping checks: only the most recently started
	// check may apply its result, so a slow failure cannot clobber a newer
	// success (and vice versa).
	updateSeq atomic.Int64

	// Update-check results, written and read on the UI thread only (the
	// background checker hands them over through dispatchUI).
	updateLatest string // newest release version seen, without the v
	updateURL    string // that release's page
	updateAssets []updatecheck.Asset
	updateBody   string
	// updateDownloading and updateDownloadPct describe the optional in-app
	// installer download and SHA-256 verification.
	updateDownloading bool
	updateDownloadPct int
	updateCheckedAt   time.Time
	updateErr         bool
	// updateChecking is true while a manual check (or the immediate check
	// after turning automatic checks on) is in flight; the settings row shows
	// a spinner instead of the check button meanwhile.
	updateChecking bool
}

type prefChange struct {
	prefs UIPrefs
	save  bool
	audio bool
}

// configDraft holds the config.json values edited in the settings modal, which
// take effect only after the sidecar restarts.
type configDraft struct {
	name               string
	resKey             string
	maxFps             int
	decoderMode        string
	colorRange         string
	scaleFilter        string
	audioBuffer        string
	requireApproval    bool
	broadcastInterface string
}

// toastAction is a queued toast with one action button that opens a folder.
type toastAction struct {
	msg    string
	label  string
	folder string
}

func newMirrPaneApp(installDir string, frameSrc FrameSource, demo bool) *mirrpaneApp {
	prefs := LoadUIPrefs(installDir)
	// Apply the saved interface language before any string (including the
	// booting snapshot below) is composed and before the window exists.
	setLanguage(prefs.Language)
	a := &mirrpaneApp{
		installDir:  installDir,
		frameSrc:    frameSrc,
		bitmap:      ui.NewBitmap(opaqueBlank()),
		theme:       mirrpaneTheme(false),
		prefs:       prefs,
		demo:        demo,
		snap:        Snapshot{Phase: PhaseBooting, Message: tr("正在啟動接收器…")},
		prefChanges: make(chan prefChange, 1),
	}
	a.sidecar = NewSidecar(installDir, a.onSidecarSnapshot)
	a.androidAddress = prefs.AndroidLastAddress
	a.androidAddressAuto = prefs.AndroidLastAddress
	a.hudVisible.Store(prefs.ShowHud)
	a.updateCheckOn.Store(prefs.CheckUpdates)
	a.updateBeta.Store(prefs.BetaUpdates)
	a.inputWake = make(chan struct{}, 1)
	a.workers.Add(2)
	go a.writePreferences()
	go a.writeAndroidInput()
	return a
}

func (a *mirrpaneApp) attachWindow(win *mygo.Window) {
	a.snapMu.Lock()
	a.attachedWin = win
	a.snapMu.Unlock()
	a.win = win

	win.OnEnterFullScreen(func() {
		a.fullscreen = true
		win.Invalidate()
	})
	win.OnLeaveFullScreen(func() {
		a.fullscreen = false
		win.Invalidate()
	})
	// StateKey may have restored fullscreen before the callbacks existed.
	a.fullscreen = win.IsFullScreen()
	win.OnClose(func(e *mygo.CloseEvent) {
		if a.quitting || a.closed.Load() {
			a.shutdown()
			return
		}
		if a.prefs.CloseToTray && a.tray != nil {
			// Keep the receiver and any recording running in the tray.
			e.PreventDefault()
			win.Hide()
			return
		}
		a.shutdown()
	})

	a.barVisible = true
	a.barLastMove = time.Time{}

	if a.demo {
		// No sidecar: fabricate the screen being reviewed so every state can be
		// exercised without a phone. -demo-waiting / -demo-devices show the idle
		// screen for documentation captures; the default is a synthetic live
		// session so the video surface and its overlays are exercised.
		st := defaultReceiverState()
		st.Name = tr("鏡屏")
		st.ObsURL = "http://127.0.0.1:47821/live.flv"
		switch {
		case a.demoWaiting || a.demoDevices:
			st.Status = "idle"
			st.IP, st.Port = "192.168.1.42", 7000
			st.TargetWidth, st.TargetHeight, st.MaxFPS = 2560, 1440, 60
			st.Decoder = "D3D11VA"
			st.Version = "220.68"
			a.snap = Snapshot{Phase: PhaseWaiting, State: &st}
			if a.demoDevices {
				a.showAndroid = true
				a.androidDevices = []AndroidDevice{
					{Serial: "R58M12345", State: "device", Model: "Pixel 9"},
					{Serial: "192.168.1.50:5555", State: "unauthorized", Model: "Galaxy S25"},
					{Serial: "emulator-5554", State: "offline", Model: "Pixel_7_API_34"},
				}
			}
		case a.demoAndroid:
			st.Status = "live"
			st.ObsClients = 1
			st.Source = "android"
			st.Sender = "Pixel 9"
			st.Width, st.Height = 1920, 1080
			st.Decoder = "ADB"
			st.Android = &AndroidState{
				Phase: "live", Serial: "DEMO-ADB", Device: "Pixel 9",
				Width: 1920, Height: 1080, Audio: true,
			}
			a.snap = Snapshot{Phase: PhaseLive, State: &st}
		default:
			st.Status = "live"
			st.ObsClients = 1
			st.Name = tr("鏡屏 (Demo 預覽)")
			st.Sender = tr("Demo 訊號源")
			st.Width, st.Height = 2560, 1178
			st.Decoder = "synthetic"
			a.snap = Snapshot{Phase: PhaseLive, State: &st}
		}
	} else {
		if pending, ok := a.attachPendingWindow(win); ok {
			a.applySnapshot(pending)
			win.Invalidate()
		}
	}
	if a.demo {
		a.attachPendingWindow(win)
	}
	a.applyAppearance(a.appearanceDark())
	a.watchAppearance()
	a.startUpdateChecks()
	a.syncTray()
	a.syncAutostart()
	a.syncGlobalShortcuts()
	a.startControlServer()
	a.syncAndroidAutoReconnect()
	if !a.demo {
		go func() {
			switch detectOBSPluginState(a.obsPluginBundledPath()) {
			case obsPluginOutdated, obsPluginIncompatible:
				a.dispatchUI(func() {
					if a.pendingToast == "" {
						a.pendingToast = tr("OBS 外掛有新版本，請到「設定 → 錄影與 OBS」更新")
					}
				})
			}
		}()
	}
}

func (a *mirrpaneApp) shutdown() {
	if a.closed.Swap(true) {
		return
	}
	a.stopControlServer()
	a.closeProjectorWindow()
	a.stopAndroidAutoReconnect()
	if a.cleanWin != nil && !a.cleanWin.IsDestroyed() {
		a.cleanWin.Destroy()
	}
	a.cleanWin = nil
	if a.tray != nil {
		a.tray.Destroy()
		a.tray = nil
	}
	if a.globalShortcutsOn {
		mygo.GlobalShortcut.UnregisterAll()
		a.globalShortcutsOn = false
	}
	close(a.prefChanges)
	a.inputMu.Lock()
	a.inputClosed = true
	a.inputMu.Unlock()
	a.notifyAndroidInput()
	a.workers.Wait()
	// The sidecar is killed, not asked to quit, so a recording in progress
	// would lose its pending blocks and its final index. Ask the receiver to
	// finish it first — whether or not the last poll already showed it active:
	// a recording started a moment ago may not be in the snapshot yet. The
	// call is bounded so a wedged receiver cannot hold the window open. An MP4
	// conversion gets a few seconds to finish; if it is still running when the
	// receiver is killed, the complete Matroska capture stays and only the
	// partial MP4 is removed.
	if !a.demo {
		_ = a.sidecar.stopRecording(1500 * time.Millisecond)
		partial := ""
		if rec, err := a.sidecar.RecordingResult(); err == nil && rec != nil && rec.Converting {
			if settled := a.sidecar.waitRecordingSettled(shutdownConvertWait, nil); settled != nil && settled.Converting {
				partial = settled.Path + ".partial"
			}
		}
		a.sidecar.Close()
		if partial != "" {
			_ = os.Remove(partial)
		}
	} else {
		a.sidecar.Close()
	}
	a.clearVideoPicture()
	if a.frameSrc != nil {
		_ = a.frameSrc.Close()
	}
}

func (a *mirrpaneApp) uiWindow() *mygo.Window {
	a.snapMu.Lock()
	win := a.attachedWin
	a.snapMu.Unlock()
	return win
}

func (a *mirrpaneApp) attachPendingWindow(win *mygo.Window) (Snapshot, bool) {
	a.snapMu.Lock()
	defer a.snapMu.Unlock()
	a.attachedWin = win
	pending := a.pendingSnap
	a.pendingSnap = nil
	if pending == nil {
		return Snapshot{}, false
	}
	if a.hasLastSidecarSnap && !snapshotUIChanged(a.lastSidecarSnap, *pending, a.hudVisible.Load()) {
		return Snapshot{}, false
	}
	a.lastSidecarSnap = *pending
	a.hasLastSidecarSnap = true
	return *pending, true
}

func (a *mirrpaneApp) onSidecarSnapshot(snap Snapshot) {
	a.snapMu.Lock()
	win := a.attachedWin
	if win == nil {
		cp := snap
		a.pendingSnap = &cp
		a.snapMu.Unlock()
		return
	}
	a.snapMu.Unlock()
	if win.IsDestroyed() {
		return
	}
	if !a.acceptSidecarSnapshot(snap) {
		return
	}
	win.Update(func() { a.applySnapshot(snap) })
}

func (a *mirrpaneApp) acceptSidecarSnapshot(snap Snapshot) bool {
	a.snapMu.Lock()
	defer a.snapMu.Unlock()
	if a.hasLastSidecarSnap && !snapshotUIChanged(a.lastSidecarSnap, snap, a.hudVisible.Load()) {
		return false
	}
	a.lastSidecarSnap = snap
	a.hasLastSidecarSnap = true
	return true
}

// snapshotUIChanged reports whether next alters any state read by the UI or
// applySnapshot compared to prev. Inherently ticking fields (uptime, packet and
// frame counters, consumer age, and hidden HUD metrics) are ignored so steady
// 350ms polling does not trigger window rebuilds when nothing visible changed.
func snapshotUIChanged(prev, next Snapshot, hudVisible bool) bool {
	if prev.Phase != next.Phase || prev.Error != next.Error || prev.Message != next.Message || prev.Runtime != next.Runtime {
		return true
	}
	if (prev.State == nil) != (next.State == nil) {
		return true
	}
	if prev.State == nil {
		return false
	}
	a, b := prev.State, next.State
	if a.Status != b.Status ||
		a.Reason != b.Reason ||
		a.Source != b.Source ||
		a.Name != b.Name ||
		a.IP != b.IP ||
		a.Port != b.Port ||
		a.Sender != b.Sender ||
		a.Width != b.Width ||
		a.Height != b.Height ||
		a.Decoder != b.Decoder ||
		a.Version != b.Version ||
		a.TargetWidth != b.TargetWidth ||
		a.TargetHeight != b.TargetHeight ||
		a.MaxFPS != b.MaxFPS ||
		a.DecoderMode != b.DecoderMode ||
		a.ColorRange != b.ColorRange ||
		a.ScaleFilter != b.ScaleFilter ||
		a.AudioBuffer != b.AudioBuffer ||
		a.RequireApproval != b.RequireApproval ||
		!equalPendingSender(a.PendingSender, b.PendingSender) ||
		!equalPendingSenders(a.PendingSenders, b.PendingSenders) ||
		!equalAndroidState(a.Android, b.Android) ||
		!equalRecordingState(a.Recording, b.Recording) ||
		a.ObsURL != b.ObsURL ||
		a.ObsClients != b.ObsClients ||
		a.ObsPlugin != b.ObsPlugin ||
		a.VirtualCamera != b.VirtualCamera ||
		a.SRTURL != b.SRTURL ||
		a.SRTPort != b.SRTPort ||
		a.SRTClients != b.SRTClients ||
		a.SRTError != b.SRTError ||
		a.SRTEncrypted != b.SRTEncrypted ||
		a.SRTMaxClients != b.SRTMaxClients ||
		a.SRTBindAddress != b.SRTBindAddress ||
		a.ReplayEnabled != b.ReplayEnabled ||
		a.ReplayAvailable != b.ReplayAvailable ||
		// The settings show an approximate length; five-second steps keep it
		// current without rebuilding on every poll while the buffer fills.
		int(a.ReplayBufferedSeconds)/5 != int(b.ReplayBufferedSeconds)/5 ||
		a.MDNSAdvertising != b.MDNSAdvertising ||
		a.MDNSRetrying != b.MDNSRetrying ||
		a.MDNSInterface != b.MDNSInterface ||
		a.MDNSLastError != b.MDNSLastError ||
		!equalNowPlaying(a.NowPlaying, b.NowPlaying) {
		return true
	}
	if next.Phase != PhaseLive && next.Phase != PhaseInterrupted {
		return false
	}
	if (displayedFPS(a) > 0) != (displayedFPS(b) > 0) {
		return true
	}
	if hudVisible {
		return roundTenths(a.FPS) != roundTenths(b.FPS) ||
			roundTenths(a.DecodeAvgMs) != roundTenths(b.DecodeAvgMs) ||
			roundTenths(a.DecodeP95Ms) != roundTenths(b.DecodeP95Ms) ||
			meterBand(a.DecodeP95Ms, 12, 16.7) != meterBand(b.DecodeP95Ms, 12, 16.7) ||
			roundWhole(a.AudioOccupancy) != roundWhole(b.AudioOccupancy) ||
			meterBand(a.AudioOccupancy, 140, 180) != meterBand(b.AudioOccupancy, 140, 180) ||
			a.AudioUnderruns != b.AudioUnderruns ||
			a.LagFrames != b.LagFrames ||
			a.Dropped != b.Dropped
	}
	return roundWhole(displayedFPS(a)) != roundWhole(displayedFPS(b))
}

// displayedFPS is the frame rate the live bar shows: the receiver's rate,
// except that an Android picture below androidStillFPS shows as 靜止, so its
// wobbling one-or-two fps must not rebuild windows as if it changed.
func displayedFPS(st *ReceiverState) float64 {
	if st == nil {
		return 0
	}
	if st.Source == "android" && st.FPS < androidStillFPS {
		return 0
	}
	return st.FPS
}

func equalPendingSender(a, b *PendingSender) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalPendingSenders(a, b []PendingSender) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalAndroidState(a, b *AndroidState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// equalRecordingState compares the recording state the live bar draws. The
// elapsed clock only matters to the visible second, so a recording rebuilds
// once a second rather than on every poll.
func equalRecordingState(a, b *RecordingState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Active == b.Active &&
		a.Converting == b.Converting &&
		a.Path == b.Path &&
		formatRecordBytes(a.Bytes) == formatRecordBytes(b.Bytes) &&
		a.Note == b.Note &&
		a.Seq == b.Seq &&
		a.ElapsedMs/1000 == b.ElapsedMs/1000
}

func equalNowPlaying(a, b *NowPlayingState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func roundWhole(v float64) int64 { return int64(math.Round(v)) }

func roundTenths(v float64) int64 { return int64(math.Round(v * 10)) }

// meterBand classifies v against a HUD meter's warning/critical levels the way
// ui.Meter colors its fill: 0 normal, 1 warning, 2 critical. snapshotUIChanged
// compares rounded display values, but a raw value can cross a threshold inside
// one rounding bucket (139.7 -> 140.3 ms), and only the meter's colour shows
// that. Comparing the band too keeps the colour current without rebuilding on
// every poll.
func meterBand(v, warning, critical float64) int {
	switch {
	case v >= critical:
		return 2
	case v >= warning:
		return 1
	default:
		return 0
	}
}

func pendingSenderOf(st *ReceiverState) *PendingSender {
	if st == nil {
		return nil
	}
	return st.PendingSender
}

// connectionAnnouncement returns the screen-reader announcement for a state
// change that moves no focus: a stream starting, breaking or failing, or a
// sender asking for approval. It is empty when nothing news-worthy changed;
// the per-second age of a pending request never re-announces.
func connectionAnnouncement(prevPhase Phase, prevPending *PendingSender, snap Snapshot) string {
	curPending := pendingSenderOf(snap.State)
	if curPending != nil && (prevPending == nil ||
		prevPending.Label != curPending.Label || prevPending.Fingerprint != curPending.Fingerprint) {
		return tr("新裝置配對請求：") + nonEmpty(curPending.Label, nonEmpty(curPending.Remote, tr("未知裝置"))) + tr("，等待核准")
	}
	if snap.Phase == prevPhase {
		return ""
	}
	switch snap.Phase {
	case PhaseLive:
		sender := "AirPlay"
		if snap.State != nil {
			sender = nonEmpty(snap.State.Sender, sender)
		}
		return tr("已連線：") + sender
	case PhaseInterrupted:
		return tr("串流中斷")
	case PhaseFailed:
		if snap.Runtime {
			return tr("接收器中斷：") + translateMessage(nonEmpty(snap.Error, tr("未知錯誤")))
		}
		return tr("接收器啟動失敗：") + translateMessage(nonEmpty(snap.Error, tr("未知錯誤")))
	}
	return ""
}

func (a *mirrpaneApp) applySnapshot(snap Snapshot) {
	if a.closed.Load() {
		return
	}
	if snap.Phase == PhaseLive && a.snap.Phase != PhaseLive {
		a.showLiveBar()
		a.fpsStart, a.fpsFrames, a.uiFPS = time.Now(), 0, 0
		a.lastNewFrame = time.Time{}
	}
	if a.streaming() && snap.Phase != PhaseLive && snap.Phase != PhaseInterrupted {
		// Stop showing the prior sender when another session starts.
		a.clearVideoPicture()
	}
	if audioOnly(snap.State) && !audioOnly(a.snap.State) {
		// An audio-only session carries no picture; do not leave the previous
		// session's last frame behind its "僅音訊" card.
		a.clearVideoPicture()
	}
	prevAndroid := a.androidState()
	prevRecording := a.recordingState()
	prevState := a.snap.State
	prevPhase, prevPending := a.snap.Phase, pendingSenderOf(a.snap.State)
	a.snap = snap
	if snap.Phase != PhaseLive {
		// The popovers live only in the live bar; leaving live tears that bar
		// down, so a stale open flag would leave no anchor for the next frame.
		a.displayMenuOpen, a.moreMenuOpen = false, false
	}
	if prevState == nil && snap.State != nil && a.showSettings && !a.settingsDirty() {
		// Settings was opened while the receiver was booting or failed, so it
		// was seeded from config.json; the receiver now reports its live
		// state and the untouched draft follows it.
		draft := configDraftFromState(snap.State)
		a.configDraft, a.initialConfig = draft, draft
	}
	if msg := connectionAnnouncement(prevPhase, prevPending, snap); msg != "" {
		a.pendingAnnounce = msg
	}
	if pending := pendingSenderOf(snap.State); pending != nil &&
		(prevPending == nil || prevPending.Fingerprint != pending.Fingerprint) {
		label := nonEmpty(pending.Label, tr("未知裝置"))
		a.notifyDesktop("mirrpane-approval", tr("有裝置要求連線"),
			label+tr("（")+shortFingerprint(pending.Fingerprint)+tr("）"), func() {
				a.showMainWindow()
			})
	}
	a.reconcileAndroidDisplay()
	a.syncNowArtwork(snap)
	if st := snap.State; st != nil {
		a.srtEncrypted = st.SRTEncrypted
		a.srtMaxClients = st.SRTMaxClients
		a.srtBindAddress = st.SRTBindAddress
		if !a.srtLoaded {
			a.srtMaxChoice = st.SRTMaxClients
			a.srtBindDraft = st.SRTBindAddress
			a.srtLoaded = true
		}
	}
	if prevRecording != nil && snap.State != nil && snap.State.Recording != nil {
		cur := snap.State.Recording
		if cur.Converting && !prevRecording.Converting {
			a.pendingToast = tr("正在轉換為 MP4…")
		}
		if cur.Seq > prevRecording.Seq && !cur.Active {
			a.recordingEndedToast(cur)
		}
	}
	// Auto-record: start once when a session becomes live, stop after the
	// configured limit, and forget the automatic flag when the session ends.
	if !a.demo && snap.Phase == PhaseLive && prevPhase != PhaseLive {
		if a.prefs.AutoRecord && !a.recordingActive() && !a.recordingConverting() {
			a.autoRecorded = true
			a.toggleRecording()
		} else {
			a.autoRecorded = false
		}
	}
	if a.autoRecorded && snap.State != nil && snap.State.Recording != nil {
		rec := snap.State.Recording
		if rec.Active && a.prefs.AutoRecordMaxMinutes > 0 && rec.ElapsedMs >= int64(a.prefs.AutoRecordMaxMinutes)*60*1000 {
			a.autoRecorded = false
			a.toggleRecording()
		}
	}
	if a.autoRecorded && snap.Phase != PhaseLive && !a.recordingActive() && !a.recordingConverting() {
		a.autoRecorded = false
	}
	if snap.State != nil && snap.State.Android != nil {
		switch snap.State.Android.Phase {
		case "connecting":
			a.androidConnectErr = ""
		case "live":
			a.androidConnectErr = ""
			a.androidConnectSerial = ""
			a.showAndroid = false
			// Say once, when the picture starts, that the device's audio
			// cannot be captured (Android 10 and older). Silence alongside a
			// picture is otherwise indistinguishable from a bug.
			if (prevAndroid == nil || prevAndroid.Phase != "live") && !snap.State.Android.Audio {
				a.pendingToast = tr("此裝置無法擷取系統音訊（需 Android 11 以上），畫面鏡像不受影響")
			}
		case "error":
			if snap.State.Android.Error != "" && (prevAndroid == nil || prevAndroid.Phase != "error" || prevAndroid.Error != snap.State.Android.Error) {
				a.androidConnectErr = translateMessage(snap.State.Android.Error)
				if snap.State.Android.Serial != "" {
					a.androidConnectSerial = snap.State.Android.Serial
				}
				title := tr("Android 鏡像中斷")
				if prevAndroid == nil || prevAndroid.Phase == "connecting" {
					title = tr("Android 連線失敗")
				}
				a.notifyDesktop("mirrpane-android", title, translateMessage(snap.State.Android.Error), func() {
					a.showMainWindow()
					a.openAndroid()
				})
			}
			if prevAndroid != nil && prevAndroid.Phase == "connecting" {
				a.pendingToast = tr("Android 連線失敗：") + translateMessage(snap.State.Android.Error)
			} else if prevAndroid != nil && prevAndroid.Phase == "live" {
				// The session ended on its own mid-stream; the receiver's
				// message already names the failure ("Android 串流結束：…").
				a.pendingToast = translateMessage(snap.State.Android.Error)
			}
		}
	}
	if snap.Phase == PhaseBooting || snap.Phase == PhaseFailed {
		a.audioSynced = false
	}
	if snap.Phase == PhaseFailed {
		a.logLines = a.sidecar.LogTail(24)
		a.failLogScroll = ui.ScrollState{Y: math.MaxFloat32}
	}
	if !a.audioSynced && snap.Phase != PhaseBooting && snap.Phase != PhaseFailed {
		a.audioSynced = true
		// The receiver is answering now: apply the saved audio settings and
		// let the audio settings tab list the output devices again (its
		// earlier attempt may have failed while the receiver was starting).
		a.queuePrefs(prefChange{prefs: a.prefs, audio: true})
		a.audioDevicesLoaded = false
		a.audioDevicesErr = ""
		a.syncRecordQuality()
		a.syncReplayEnabled()
	}
	a.updateTray()
}

func (a *mirrpaneApp) toggleAlwaysOnTop() {
	a.alwaysOnTop = !a.alwaysOnTop
	if a.win != nil {
		a.win.SetAlwaysOnTop(a.alwaysOnTop)
	}
}

func (a *mirrpaneApp) setFullScreen(v bool) {
	a.fullscreen = v
	if a.win == nil {
		return
	}
	a.win.SetFullScreen(v)
}

func (a *mirrpaneApp) toggleFullScreen() {
	a.setFullScreen(!a.fullscreen)
}

// disconnect asks the receiver to drop the session. Only an acknowledged
// disconnect returns to the waiting screen; a receiver that cannot be reached
// leaves the window as it was and the failure is shown to the user.
func (a *mirrpaneApp) disconnect() {
	if a.demo {
		a.pendingToast = tr("預覽模式使用模擬訊號")
		return
	}
	go func() { a.applyDisconnect(a.sidecar.Disconnect()) }()
}

// applyDisconnect turns one disconnect attempt into what the user sees. A
// failure is reported and leaves fullscreen alone, so a still-live picture is
// not silently windowed.
func (a *mirrpaneApp) applyDisconnect(err error) bool {
	if err != nil {
		a.toastAsync(tr("中斷連線失敗：") + translateMessage(err.Error()))
		return false
	}
	a.afterDisconnect()
	return true
}

// afterDisconnect leaves fullscreen and shows the waiting screen, matching the
// old UI's behaviour on a successful disconnect.
func (a *mirrpaneApp) afterDisconnect() {
	if a.closed.Load() {
		return
	}
	a.dispatchUI(func() {
		a.setFullScreen(false)
		a.pendingToast = tr("已中斷連線，等待重新連接")
	})
}

func (a *mirrpaneApp) streaming() bool {
	return a.snap.Phase == PhaseLive || a.snap.Phase == PhaseInterrupted
}

// audioOnly reports a live session that carries sound but no picture, which
// the receiver marks with the "audio" reason.
func audioOnly(st *ReceiverState) bool {
	return st != nil && st.Reason == "audio"
}

// dispatchUI runs fn on the window's UI thread, or here when the app runs
// without a window (tests, or the moment after teardown). Inside the window it
// goes through Update so UI state is never mutated from a worker goroutine.
func (a *mirrpaneApp) dispatchUI(fn func()) {
	if a.closed.Load() {
		return
	}
	if a.dispatchOverride != nil {
		a.dispatchOverride(fn)
		return
	}
	win := a.uiWindow()
	if win == nil || win.IsDestroyed() {
		fn()
		return
	}
	win.Update(fn)
}

// dispatchControlUI schedules fn on the UI thread for external control
// commands and reports whether it was scheduled. Unlike dispatchUI, it never
// executes fn synchronously off the UI thread when no live window exists.
func (a *mirrpaneApp) dispatchControlUI(fn func()) bool {
	if a.closed.Load() {
		return false
	}
	if a.dispatchOverride != nil {
		a.dispatchOverride(fn)
		return true
	}
	win := a.uiWindow()
	if win == nil || win.IsDestroyed() {
		return false
	}
	win.Update(fn)
	return true
}

func (a *mirrpaneApp) toastAsync(msg string) {
	if a.closed.Load() {
		return
	}
	a.dispatchUI(func() { a.pendingToast = msg })
}
